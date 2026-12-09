package conduit

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"sshlive/internal/session"
)

// DefaultBufferTTL 是结束码后的缓冲期(用户确认 30s):窗口内同一 key 重连即清零时间戳。
// ADR-0044:生产值由 config.conduit-buffer-seconds 注入;此常量仅为 ttl<=0 时的代码兜底。
const DefaultBufferTTL = 30 * time.Second

// Manager 管理 conduit 端点上的会话与缓冲期。
type Manager struct {
	mu      sync.Mutex
	buf     map[session.Key]*lease
	ttl     time.Duration
	exec    *Executor
	onWake  func() // 有活动(申请/重连)时通知 scheduler.Activity()
	onEvent func(kind string, channelID int64, code int)
	warn    func(string) // 可观测告警(如流式输出冲刷失败)→ 应用日志
}

// NewManager 创建 Manager。ttl<=0 取 DefaultBufferTTL。
func NewManager(exec *Executor, ttl time.Duration, onWake func(), onEvent func(string, int64, int)) *Manager {
	if ttl <= 0 {
		ttl = DefaultBufferTTL
	}
	return &Manager{buf: map[session.Key]*lease{}, ttl: ttl, exec: exec, onWake: onWake, onEvent: onEvent}
}

// SetWarnHandler 设置告警回调;流式输出冲刷失败时调用,只记日志不改变 agent 的退出码契约。
func (m *Manager) SetWarnHandler(fn func(string)) { m.warn = fn }

// HandleConn 处理一条 agent 连接:读申请 → 执行 → 流式回传 → 进入缓冲。
// 每条连接只处理一个申请;agent 重连即新连接。
func (m *Manager) HandleConn(ctx context.Context, r io.Reader, w io.Writer) error {
	br := NewReader(r)
	var req Request
	if err := ReadFrame(br, &req); err != nil {
		return err
	}
	if err := req.Validate(); err != nil {
		_ = WriteFrame(w, Response{Type: "error", Message: err.Error()})
		return err
	}

	// 活动唤醒(空闲退出保护)。
	if m.onWake != nil {
		m.onWake()
	}

	key, bufferedOK := session.KeyOf(session.DeviceKey(req.Host, req.Port), req.SessionID)
	if bufferedOK {
		m.acquire(key) // 租约 +1:在途命令持有通道,任何 timer 到期都不得释放
	}

	so := NewStreamWriter(w, "stdout")
	se := NewStreamWriter(w, "stderr")
	ch, code, err, audit := m.exec.RunWithAudit(ctx, req, so, se)
	m.flushStreams(so, se)

	if err != nil {
		// ADR-0047:错误路径是纯清理(不做惩罚计数、不拒绝任何 key),但归还必须走
		// 租约唯一出口:同 key 还有在途命令时不得把共享通道从池里抹掉(ADR-0072 LEASE-01)。
		m.releaseHold(key, ch.ID)
		_ = WriteFrame(w, Response{Type: "error", Message: err.Error(), CodeErr: classify(err)})
		if audit != nil {
			m.exec.emitAudit(*audit) // 内层 ssh 已执行:错误也留 command_executed
		}
		return err
	}

	// 退出码帧(先冲刷 stdout/stderr 再发 exit)。
	if ew := WriteFrame(w, Response{Type: "exit", Code: code}); ew != nil {
		// ADR-0047:exit 帧写失败意味着结果投递不到 agent,归还同样走租约唯一出口。
		m.releaseHold(key, ch.ID)
		if audit != nil {
			m.exec.emitAudit(*audit)
		}
		return ew
	}

	// PERF-03:结果帧已写出才触发审计。回调只把记录投给 logging.Sink 的异步队列,
	// 不再把写库耗时挂在 agent 的返回路径上;载荷与字段不变。
	if audit != nil {
		m.exec.emitAudit(*audit)
	}

	if bufferedOK {
		m.bufferChannel(key, ch.ID) // 在途占用转为/并入缓冲占用,启动/重置 timer(见 bufferChannel)
	} else {
		// ADR-0047:空 session 不缓冲、无同 key 重连语义;无租约可查,releaseHold 直接归还。
		m.releaseHold(key, ch.ID)
	}
	if m.onEvent != nil {
		m.onEvent("exit", ch.ID, code)
	}
	return nil
}

// flushStreams 冲刷两路输出;失败只记告警,不改变退出码、不追加错误帧,
// 以免 agent 收到「exit 0 但输出截断」后无从发现,又避免升级为 rc 1 破坏契约。
func (m *Manager) flushStreams(so, se *StreamWriter) {
	var problems []string
	if err := so.Close(); err != nil {
		problems = append(problems, "stdout: "+err.Error())
	}
	if err := se.Close(); err != nil {
		problems = append(problems, "stderr: "+err.Error())
	}
	if len(problems) == 0 || m.warn == nil {
		return
	}
	m.warn("Conduit output flush failed (see ~/.sshlive/logs.db app events): " + strings.Join(problems, "; "))
}

// acquire 命令开始时申请租约,停掉旧 timer(缓冲期被新命令打断)。
// 缓冲窗口内到达的新命令接管已有的 buffered 占用(refs 不变,running +1);
// 其余情况新增一个 running 占用(refs/running 同时 +1)。维持 refs == running + buffered。
func (m *Manager) acquire(key session.Key) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.buf[key]
	if l == nil {
		l = &lease{}
		m.buf[key] = l
	}
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	if l.buffered {
		l.buffered = false // 缓冲占用被在途命令接管,不再单独计数
	} else {
		l.refs++
	}
	l.running++
}

// bufferChannel 命令成功后把在途占用转为缓冲占用:重记通道 id 与 deadline,重置 timer。
// 并发命令下以最后一次成功完成的 deadline 为准:
//   - 首个完成者把 running 占用转成 buffered 占用(refs 不变);
//   - 后续完成者只释放自己的 running 占用(已有 buffered 占用时 refs -1)。
func (m *Manager) bufferChannel(key session.Key, channelID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.buf[key]
	if l == nil {
		l = &lease{}
		m.buf[key] = l
	}
	l.channelID = channelID // 同 key 共享通道(id 一致),取最新成功者
	if l.running > 0 {
		l.running--
	}
	if l.buffered {
		l.refs-- // 已有缓冲占用:本次只结束一个 running 占用
	} else {
		l.buffered = true // running 占用转为唯一的 buffered 占用
	}
	l.deadline = time.Now().Add(m.ttl)
	if l.timer != nil {
		l.timer.Stop()
	}
	l.timer = time.AfterFunc(m.ttl, func() { m.expire(key) })
}

// releaseChannelLocked 是通道归还的唯一出口,调用方必须持有 m.mu(CQ-01:
// 若先解锁再归还,窗口内同 key 新命令可 acquire 并复用这条尚未归还的通道,
// 随后被这里的 Release 抹掉在途簿记,槽位可被第三方占用)。
// 返回的闭包在解锁后调用,把事件投递移出临界区(ADR-0072 QUEUE-01):
// sink 卡住只拖慢事件投递,不再阻塞新命令。只有池确认真正归还才发事件——
// 通道可能已被 StopDevice/失败回收,重复归还不应伪装成一次新的释放。
func (m *Manager) releaseChannelLocked(channelID int64) func() {
	if channelID == 0 || !m.exec.Pool.Release(channelID) || m.onEvent == nil {
		return func() {}
	}
	return func() { m.onEvent("released", channelID, 0) }
}

// releaseHold 撤销一次在途占用(错误/写帧失败/成功无缓冲统一走这里)。
// 有租约时只在 refs 归零(即无其它在途命令、缓冲占用也已撤)时归还通道;
// 无租约(空 session)直接归还,保持既有语义。归还与事件投递分两段:
// m.mu 内完成池归还并收集事件,解锁后再投递(QUEUE-01)。
func (m *Manager) releaseHold(key session.Key, channelID int64) {
	emit := func() {}
	m.mu.Lock()
	l := m.buf[key]
	if l == nil {
		emit = m.releaseChannelLocked(channelID)
	} else {
		l.dropRunningHold()
		if l.refs <= 0 {
			if l.timer != nil {
				l.timer.Stop()
			}
			delete(m.buf, key)
			emit = m.releaseChannelLocked(channelID)
		}
	}
	m.mu.Unlock()
	emit()
}

// expire 缓冲期到点:撤销缓冲占用;仅当无在途命令(running==0)时归还通道。
// 与 releaseHold 共用 releaseChannelLocked,保证归还/事件投递口径一致。
func (m *Manager) expire(key session.Key) {
	emit := func() {}
	m.mu.Lock()
	cur := m.buf[key]
	if cur == nil {
		m.mu.Unlock()
		return
	}
	if !cur.dropBufferedHold() {
		// 在途命令仍持有租约:只撤销 buffered 占用,不回收共享通道(CQ-01)。
		// timer 可能已被 acquire 停掉却仍走到这里(Stop 与已触发竞态),
		// dropBufferedHold 只在 buffered 仍为真时扣减,避免重复扣减破坏不变量。
		cur.timer = nil
		m.mu.Unlock()
		return
	}
	delete(m.buf, key)
	emit = m.releaseChannelLocked(cur.channelID)
	m.mu.Unlock()
	emit()
}

// Snapshot 返回当前缓冲态(诊断/测试用)。
type BufferView struct {
	DeviceKey string
	SessionID string
	ChannelID int64
	Deadline  time.Time
}

func (m *Manager) Snapshot() []BufferView {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]BufferView, 0, len(m.buf))
	for k, l := range m.buf {
		out = append(out, BufferView{DeviceKey: k.DeviceKey, SessionID: k.SessionID, ChannelID: l.channelID, Deadline: l.deadline})
	}
	return out
}

// Stop 清空全部缓冲(Manager 关停时调用,避免残留 timer 在退出后触发)。
func (m *Manager) Stop() {
	m.mu.Lock()
	for k, l := range m.buf {
		if l.timer != nil {
			l.timer.Stop()
		}
		delete(m.buf, k)
	}
	m.mu.Unlock()
}

func classify(err error) string {
	switch {
	case errors.Is(err, ErrFrameTooLarge):
		return "E_FRAME_TOO_LARGE"
	case errors.Is(err, ErrBadOp), errors.Is(err, ErrBadRequest):
		return "E_INVALID_PARAMS"
	case errors.Is(err, ErrChannelNotReady): // ADR-0052:命令执行前的通道就绪等待失败
		return "E_TUNNEL_NOT_READY"
	default:
		return "E_INTERNAL"
	}
}
