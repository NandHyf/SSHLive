// logging.Sink(ADR-0071 ④ / 0072 ③ / 0074 / 0075):所有日志写入的唯一入口。
// A 层脱敏覆盖 args 与 ref,异步批量事务写,SSE log-append 从同一入口广播;
// 清理/削减统计与 logclean 共用 Store.CleanupWithStats 与 Store.TrimToSize,写侧由 cleanupMu 串行。
// 写失败不再静默丢:有界重入队 + 丢弃计数 + app_notify 告警,关键审计同步回退。
// ADR-0075: secrets 为 atomic.Pointer 快照,s.mu 只守 started/stopped/queue,
// 两类状态分离后消除递归读锁与关停重入队竞态。
package logging

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"sshlive/internal/events"
	"sshlive/internal/notify"
	"sshlive/internal/redact"
)

// maxFlushAttempts 是单批写入的最大尝试次数(用户确认值 3:首次 + 2 次重入队)。
// 超过后按条丢弃并计数;关键记录先走同步回退(ADR-0072 ③)。
const maxFlushAttempts = 3

// secretSnapshot 是脱敏秘密的不可变快照(ADR-0075):与生命周期状态分离,
// 读侧无锁取用,避免 Emit 持读锁时嵌套再取读锁。
type secretSnapshot struct {
	fixed    []string
	provider func() []string
}

// Sink 统一审计入口。Emit 异步批量写入,EmitSync 同步写入(需要回 id 的 API 路径)。
type Sink struct {
	store *Store
	bus   *events.Bus
	// mu 只守生命周期(started/stopped/queue),不再守 secrets(ADR-0075)。
	mu sync.RWMutex
	// cleanupMu 串行化多步清理流程(Stats→DELETE 分批→VACUUM→记账),避免手动清空、
	// 自动 Check 与 Trim 交错(ADR-0074);Emit/flush 不取 cleanupMu,由 dbW 单写连接串行。
	cleanupMu sync.Mutex
	// secrets 为 atomic.Pointer[secretSnapshot]:fixed 与 provider 同处一份,
	// SetSecrets/SetSecretsProvider 各自 CAS 只替换自己那份;读取无锁(ADR-0075)。
	secrets atomic.Pointer[secretSnapshot]

	queue    chan Record
	batch    int
	interval time.Duration
	done     chan struct{}
	started  bool
	stopped  bool // Stop 已关闭 queue;此后 Emit 改走同步写,避免向已关闭 channel 发送

	// appendBatch 是批量写入注入点:默认 store.AppendBatch;单测替换为失败写以验证重试。
	appendBatch func([]Record) ([]int64, error)
	dropped     atomic.Int64 // 最终丢弃的记录数(含队列满)
	requeued    atomic.Int64 // 失败批次重新入队的记录数
}

// SinkStats 在 Store 统计之上叠加审计写入可靠性计数(ADR-0072 ③)。
// 匿名嵌入 Stats 让 /api/logs/stats 的 JSON 保持扁平。
type SinkStats struct {
	Stats
	Dropped  int64 `json:"dropped"`
	Requeued int64 `json:"requeued"`
}

// NewSink 构造 Sink。secrets 为 A 层已知秘密集合(api_token + cookie_secret);
// bootstrap 随后用 SetSecretsProvider 注入运行期来源,静态集合仅作 provider 空结果时的回落。
func NewSink(store *Store, bus *events.Bus, secrets []string) *Sink {
	s := &Sink{
		store: store, bus: bus,
		queue: make(chan Record, 1024), batch: 32, interval: 40 * time.Millisecond,
		done: make(chan struct{}),
	}
	s.secrets.Store(&secretSnapshot{fixed: append([]string(nil), secrets...)})
	if store != nil {
		s.appendBatch = store.AppendBatch
	}
	return s
}

// SetSecrets 更新静态秘密集合(兼容静态注入路径):只替换 fixed,保留已注入的 provider,
// 以 CAS 更新原子快照(ADR-0075)。
func (s *Sink) SetSecrets(secrets []string) {
	next := append([]string(nil), secrets...)
	for {
		old := s.secrets.Load()
		if old == nil {
			old = &secretSnapshot{}
		}
		if s.secrets.CompareAndSwap(old, &secretSnapshot{fixed: next, provider: old.provider}) {
			return
		}
	}
}

// SetSecretsProvider 注入"当前秘密集合"的提供者(ADR-0071 ④/ADR-0075)。
// 以 CAS 替换快照中的 provider;返回空切片时回落 fixed,未注入时沿用静态集合。
func (s *Sink) SetSecretsProvider(fn func() []string) {
	for {
		old := s.secrets.Load()
		if old == nil {
			old = &secretSnapshot{}
		}
		if s.secrets.CompareAndSwap(old, &secretSnapshot{fixed: old.fixed, provider: fn}) {
			return
		}
	}
}

// currentSecrets 取本次写入应使用的秘密集合;无锁,不调用 reload、不取 s.mu(ADR-0075)。
// provider 返回非空结果优先,否则回落 fixed。
func (s *Sink) currentSecrets() []string {
	snap := s.secrets.Load()
	if snap == nil {
		return nil
	}
	if snap.provider != nil {
		if got := snap.provider(); len(got) > 0 {
			return got
		}
	}
	return snap.fixed
}

// Start 启动异步批量写协程。
func (s *Sink) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.loop()
}

// Stop 停止并冲刷队列(幂等)。stopped 与 close(queue) 在同一写锁内完成,
// 杜绝 Emit 检查通过后再向已关闭 channel 发送而 panic。
func (s *Sink) Stop() {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.queue)
	}
	started := s.started
	s.mu.Unlock()
	if started {
		<-s.done
	}
}

// Emit 把一条记录交给异步批量写。队列满时丢弃+计数而非阻塞(ADR-0072 ③);
// 关键记录(命令审计/失败类)在队列满时同步回退。Stop 之后(或未 Start)直接同步写。
// ADR-0075:脱敏在取 RLock 之前完成,发送仍在读锁内,与 Stop 的写锁互斥。
func (s *Sink) Emit(rec Record) {
	// 脱敏在生命周期锁外完成:currentSecrets 已无锁,不在读锁内嵌套取锁(ADR-0075)。
	redacted := s.redact(rec)
	// 读锁必须覆盖发送:Stop 取写锁才能关 queue,二者不会交错。
	s.mu.RLock()
	if s.stopped || !s.started {
		s.mu.RUnlock()
		_, _ = s.EmitSync(redacted)
		return
	}
	select {
	case s.queue <- redacted:
		s.mu.RUnlock()
	default:
		s.mu.RUnlock()
		if isCriticalRecord(rec) {
			if _, err := s.EmitSync(redacted); err == nil {
				return
			}
		}
		s.drop(1, "queue-full")
	}
}

// EmitSync 同步写入并返回自增 id;API POST /api/logs 需要回 id 时使用。
func (s *Sink) EmitSync(rec Record) (int64, error) {
	return s.emitSyncRedacted(s.redact(rec))
}

// emitSyncRedacted 供已经脱敏过的记录(异步失败回退)复用,避免二次脱敏。
func (s *Sink) emitSyncRedacted(rec Record) (int64, error) {
	id, err := s.store.Append(rec)
	if err != nil {
		return 0, err
	}
	rec.ID = id
	s.publish(rec)
	return id, nil
}

// isCriticalRecord 判定失败时不能静默丢弃的记录:命令审计与失败/错误类事件。
func isCriticalRecord(rec Record) bool {
	return rec.EventType == "command_executed" || rec.Category == CategoryFailed || rec.Level == LevelError
}

// drop 计入丢弃数并发布一条 app_notify 告警;无 bus 时只计数与 stderr 留痕。
func (s *Sink) drop(n int, reason string) {
	if n <= 0 {
		return
	}
	s.dropped.Add(int64(n))
	fmt.Fprintf(os.Stderr, "sshlive: 审计日志丢弃 %d 条(%s)\n", n, reason)
	if s.bus == nil {
		return
	}
	nm := notify.New()
	nm.Publish("audit_log_dropped", notify.Warning,
		fmt.Sprintf("审计日志写入失败,已丢弃 %d 条", n), time.Now(),
		map[string]string{"n": strconv.Itoa(n), "reason": reason})
	s.bus.Publish(events.TypeAppNotify, "", nm.Snapshot())
}

// Stats 在 Store 统计之上叠加丢弃/重入队计数(ADR-0072 ③)。
func (s *Sink) Stats() (SinkStats, error) {
	st, err := s.store.Stats()
	if err != nil {
		return SinkStats{}, err
	}
	return SinkStats{Stats: st, Dropped: s.dropped.Load(), Requeued: s.requeued.Load()}, nil
}

// Cleanup 统一从 Store 取统计,供 api 与 logclean 共用(CQ-07);
// 在 cleanupMu 内串行化,避免与 TrimToSize/手动清空交错(ADR-0074)。
func (s *Sink) Cleanup(beforeTS int64, now time.Time) (CleanupResult, error) {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	return s.store.CleanupWithStats(beforeTS, now)
}

// TrimToSize 以物理超限触发、按逻辑大小 target 折算保留行数(ADR-0074);
// 与 Cleanup 共用 cleanupMu;不保证削减后物理占用降到 target。
func (s *Sink) TrimToSize(limitMiB, keepRatio int64, now time.Time) (CleanupResult, error) {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	return s.store.TrimToSize(limitMiB, keepRatio, now)
}

func (s *Sink) redact(rec Record) Record {
	secrets := s.currentSecrets()
	rec.Args = redact.Values(rec.Args, secrets)
	rec.Ref = redactRef(rec.Ref, secrets)
	rec.Summary = redact.Strings(rec.Summary, secrets)
	rec.Raw = redact.Strings(rec.Raw, secrets)
	rec.Addr = redact.Strings(rec.Addr, secrets)
	return rec
}

// redactRef 对关联标识 JSON 的值做 A 层脱敏(SEC-22):原先只覆盖 args,
// ref 里的 session/device 字面值会原样落库。直接复用 redact.Any/Values 的
// 全递归实现,覆盖嵌套 map/[]any/[]string,避免这里漏掉深层结构。
func redactRef(ref string, secrets []string) string {
	if ref == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(ref), &obj); err != nil || obj == nil {
		return redact.Strings(ref, secrets)
	}
	b, err := json.Marshal(redact.Values(obj, secrets))
	if err != nil {
		return redact.Strings(ref, secrets)
	}
	return string(b)
}

// publish 是 SSE log-append 的唯一广播点。
func (s *Sink) publish(rec Record) {
	if s.bus == nil {
		return
	}
	s.bus.Publish(events.TypeLogAppended, rec.Addr, rec)
}

func (s *Sink) loop() {
	defer close(s.done)
	var batch []Record
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	// flush 把当前批次提交落库。失败按记录尝试次数有界重入队(最多 3 次尝试),
	// 超限则关键记录同步回退、其余计数丢弃并经 app_notify 告警;成功则回填 id 并广播。
	flush := func() {
		if len(batch) == 0 {
			return
		}
		appendBatch := s.appendBatch
		if appendBatch == nil {
			appendBatch = func([]Record) ([]int64, error) { return nil, fmt.Errorf("未配置审计存储") }
		}
		ids, err := appendBatch(batch)
		if err == nil {
			for i := range batch {
				batch[i].ID = ids[i]
				batch[i].flushAttempts = 0
				s.publish(batch[i])
			}
			batch = batch[:0]
			return
		}
		fmt.Fprintf(os.Stderr, "sshlive: 审计批量写入失败(第 %d 次): %v\n", batch[0].flushAttempts+1, err)
		for i := range batch {
			batch[i].flushAttempts++
		}
		// ADR-0075:stopped 判定与重入队发送必须在同一把生命周期读锁内;
		// Stop 无法在两步之间 close(queue),杜绝 send on closed channel。
		// emitSyncRedacted/publish 都不取 s.mu,不会形成嵌套读锁。
		s.mu.RLock()
		stopped := s.stopped // Stop 已关 queue:不能再入队,直接走回退/丢弃
		// 逐条按自身尝试次数决定:未超限且队列有空间就重入队(已脱敏,不再重复脱敏);
		// 否则关键记录同步回退,其余计数丢弃。
		dropped, requeued := 0, 0
		for _, rec := range batch {
			if !stopped && rec.flushAttempts < maxFlushAttempts {
				select {
				case s.queue <- rec:
					requeued++
					continue
				default:
				}
			}
			if isCriticalRecord(rec) {
				if _, err := s.emitSyncRedacted(rec); err == nil {
					continue
				}
			}
			dropped++
		}
		s.mu.RUnlock()
		s.requeued.Add(int64(requeued))
		batch = batch[:0]
		s.drop(dropped, "batch-write-failed")
	}
	for {
		select {
		case rec, ok := <-s.queue:
			if !ok {
				flush()
				return
			}
			batch = append(batch, rec)
			if len(batch) >= s.batch {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}
