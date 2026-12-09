package logging

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"sshlive/internal/events"
)

// ADR-0071 ④:改密轮换 cookie_secret 后,logging.Sink 必须在写入时取当前秘密,
// 不能沿用启动期静态集合。WebUI 与 shell 两条改密路径都由 provider 覆盖。
func TestSinkRedactsRotatedSecrets(t *testing.T) {
	store, _ := openTemp(t)
	s := NewSink(store, events.New(), []string{"startup-secret"})
	current := []string{"rotated-secret"}
	s.SetSecretsProvider(func() []string { return current })

	rec := Record{
		Source:    SourceBackend,
		Category:  CategoryApp,
		Level:     LevelInfo,
		EventType: "command_executed",
		Summary:   "run rotated-secret",
		Args:      map[string]any{"argv": []any{"-token", "rotated-secret"}},
		Ref:       `{"session_id":"rotated-secret"}`,
	}
	if _, err := s.EmitSync(rec); err != nil {
		t.Fatalf("EmitSync: %v", err)
	}

	got, err := store.Query(Query{Limit: 10})
	if err != nil || len(got) != 1 {
		t.Fatalf("Query: %v, rows=%d", err, len(got))
	}
	row := got[0]
	if strings.Contains(row.Args["argv"].([]any)[1].(string), "rotated-secret") {
		t.Fatalf("args 未脱敏轮换后的秘密: %v", row.Args)
	}
	if strings.Contains(row.Ref, "rotated-secret") {
		t.Fatalf("ref 未脱敏轮换后的秘密: %s", row.Ref)
	}
	if strings.Contains(row.Summary, "rotated-secret") {
		t.Fatalf("summary 未脱敏轮换后的秘密: %s", row.Summary)
	}

	// 静态集合仍作为 provider 未注入时的回退。
	s2 := NewSink(store, events.New(), []string{"static-secret"})
	r2 := Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
		EventType: "app", Summary: "static-secret"}
	if _, err := s2.EmitSync(r2); err != nil {
		t.Fatalf("EmitSync fallback: %v", err)
	}
	all, err := store.Query(Query{Limit: 10})
	if err != nil || len(all) != 2 {
		t.Fatalf("Query fallback: %v, rows=%d", err, len(all))
	}
	if strings.Contains(all[0].Summary, "static-secret") {
		t.Fatalf("静态集合未脱敏: %s", all[0].Summary)
	}
}

// ref 里的嵌套 map/[]any 必须像 args 一样全递归脱敏(redact.Any/Values)。
func TestSinkRedactsNestedRef(t *testing.T) {
	store, _ := openTemp(t)
	s := NewSink(store, events.New(), []string{"nested-secret"})
	rec := Record{
		Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
		EventType: "command_executed", Summary: "run",
		Ref: `{"outer":{"inner":["nested-secret",{"k":"nested-secret"}]}}`,
	}
	if _, err := s.EmitSync(rec); err != nil {
		t.Fatal(err)
	}
	got, err := store.Query(Query{Limit: 10})
	if err != nil || len(got) != 1 {
		t.Fatalf("Query: %v, rows=%d", err, len(got))
	}
	if strings.Contains(got[0].Ref, "nested-secret") {
		t.Fatalf("ref 深层结构未脱敏: %s", got[0].Ref)
	}
}

// Stop 之后 Emit 既不 panic 也不丢日志(同步写);重复 Stop 同样安全。
func TestEmitAfterStopStillWrites(t *testing.T) {
	store, _ := openTemp(t)
	s := NewSink(store, events.New(), nil)
	s.Start()
	s.Stop()
	s.Emit(Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
		EventType: "app", Summary: "after-stop"})
	s.Stop()

	got, err := store.Query(Query{Limit: 10})
	if err != nil || len(got) != 1 || got[0].Summary != "after-stop" {
		t.Fatalf("Stop 后 Emit 应同步落库: err=%v rows=%+v", err, got)
	}
	// 未 Start 的路径同样走同步写。
	s2 := NewSink(store, events.New(), nil)
	s2.Emit(Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
		EventType: "app", Summary: "never-started"})
	all, err := store.Query(Query{Limit: 10})
	if err != nil || len(all) != 2 {
		t.Fatalf("未 Start 的 Emit 也应落库: err=%v rows=%d", err, len(all))
	}
}

// ADR-0072 ③:失败批次有界重试(最多 3 次尝试),超限丢弃+计数并经 app_notify 告警。
func TestSinkFlushRetriesThenDropsWithNotify(t *testing.T) {
	store, _ := openTemp(t)
	bus := events.New()
	sub := bus.Subscribe(16)
	defer sub.Unsubscribe()
	s := NewSink(store, bus, nil)
	s.batch = 1
	s.interval = time.Hour // 只靠 batch=1 触发,避免 ticker 导致尝试次数不确定
	attempts := make(chan struct{}, maxFlushAttempts+1)
	s.appendBatch = func([]Record) ([]int64, error) {
		attempts <- struct{}{}
		return nil, fmt.Errorf("注入的批量写失败")
	}
	s.Start()
	s.Emit(Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
		EventType: "app", Summary: "drop-me"})
	for i := 0; i < maxFlushAttempts; i++ {
		select {
		case <-attempts:
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 次写入尝试未发生", i+1)
		}
	}
	s.Stop()

	if got := s.requeued.Load(); got != maxFlushAttempts-1 {
		t.Errorf("重入队次数应 %d, 得 %d", maxFlushAttempts-1, got)
	}
	if got := s.dropped.Load(); got != 1 {
		t.Errorf("丢弃数应为 1, 得 %d", got)
	}
	st, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Dropped != 1 || st.Requeued != maxFlushAttempts-1 {
		t.Errorf("Stats 未叠加审计计数: %+v", st)
	}
	// 重入队不能无限循环:总尝试数恰好 maxFlushAttempts。
	select {
	case <-attempts:
		t.Fatal("超过最大写入尝试次数")
	default:
	}
	found := false
	for {
		select {
		case ev := <-sub.C():
			if ev.Type == events.TypeAppNotify {
				found = true
			}
		default:
			if !found {
				t.Fatal("失败丢弃应发布 app_notify 告警")
			}
			return
		}
	}
}

// 关键审计(command_executed)在异步失败后同步回退落库,不计丢弃。
func TestSinkCriticalFallbackWritesSync(t *testing.T) {
	store, _ := openTemp(t)
	s := NewSink(store, events.New(), nil)
	s.batch = 1
	s.interval = time.Hour
	attempts := make(chan struct{}, maxFlushAttempts+1)
	s.appendBatch = func([]Record) ([]int64, error) {
		attempts <- struct{}{}
		return nil, fmt.Errorf("注入的批量写失败")
	}
	s.Start()
	s.Emit(Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
		EventType: "command_executed", Summary: "Command executed"})
	for i := 0; i < maxFlushAttempts; i++ {
		select {
		case <-attempts:
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 次写入尝试未发生", i+1)
		}
	}
	s.Stop()

	got, err := store.Query(Query{Limit: 10})
	if err != nil || len(got) != 1 || got[0].Summary != "Command executed" {
		t.Fatalf("关键记录应同步回退落库: err=%v rows=%+v", err, got)
	}
	if s.dropped.Load() != 0 {
		t.Errorf("同步回退成功不应计丢弃: %d", s.dropped.Load())
	}
}

// 队列满时丢弃+计数,不再阻塞审计入口。
func TestSinkQueueFullDropsWithoutBlocking(t *testing.T) {
	store, _ := openTemp(t)
	s := NewSink(store, nil, nil)
	s.queue = make(chan Record, 1)
	s.started = true // 白盒:不启动 loop,构造确定性满队列
	newRec := func(summary string) Record {
		return Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
			EventType: "app", Summary: summary}
	}
	s.Emit(newRec("first"))
	done := make(chan struct{})
	go func() { s.Emit(newRec("second")); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("队列满时 Emit 不应阻塞")
	}
	if got := s.dropped.Load(); got != 1 {
		t.Errorf("队列满应丢弃 1 条, 得 %d", got)
	}
}

// ADR-0075/SINK-01:并发 Emit 与 Stop 不得形成递归读锁死锁。
func TestSinkConcurrentEmitAndStop(t *testing.T) {
	store, _ := openTemp(t)
	s := NewSink(store, events.New(), []string{"secret"})
	s.Start()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				s.Emit(Record{Source: SourceBackend, Category: CategoryApp,
					Level: LevelInfo, EventType: "concurrent", Summary: "emit"})
			}
		}()
	}
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop 在并发 Emit 下挂住(疑似递归读锁死锁)")
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("并发 Emit 未全部返回")
	}
}

// ADR-0075/SINK-02:批量写失败时 Stop 不得在 stopped 判定与重入队之间关闭队列。
func TestSinkFlushFailureConcurrentStop(t *testing.T) {
	store, _ := openTemp(t)
	s := NewSink(store, events.New(), nil)
	s.interval = time.Millisecond
	s.appendBatch = func([]Record) ([]int64, error) { return nil, fmt.Errorf("注入的批量写失败") }
	s.Start()
	for i := 0; i < 200; i++ {
		s.Emit(Record{Source: SourceBackend, Category: CategoryApp,
			Level: LevelInfo, EventType: "flush", Summary: "rec"})
	}
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("批量写失败时 Stop 挂住")
	}
}
