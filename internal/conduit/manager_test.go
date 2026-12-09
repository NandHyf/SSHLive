package conduit

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"sshlive/internal/session"
)

// fakeProvider 记录 Release / WaitReady 调用。
type fakeProvider struct {
	mu        sync.Mutex
	released  []int64
	channel   LeasedChannel
	releaseOK bool  // 模拟池已提前回收通道时 Release 返回 false
	readyErr  error // ADR-0052:模拟通道就绪等待失败
	readyIDs  []int64
	ensureN   int
	onRelease func(id int64) // CQ-01:在 Release 内阻塞,构造到期与新命令并发窗口
}

func (f *fakeProvider) Ensure(dev Dev, task Task) (LeasedChannel, error) {
	f.mu.Lock()
	f.ensureN++
	f.mu.Unlock()
	return f.channel, nil
}
func (f *fakeProvider) EnsureCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ensureN
}
func (f *fakeProvider) WaitReady(ctx context.Context, id int64, timeout time.Duration) error {
	f.mu.Lock()
	f.readyIDs = append(f.readyIDs, id)
	f.mu.Unlock()
	return f.readyErr
}
func (f *fakeProvider) Release(id int64) bool {
	f.mu.Lock()
	f.released = append(f.released, id)
	f.mu.Unlock()
	if f.onRelease != nil {
		f.onRelease(id)
	}
	return f.releaseOK
}
func (f *fakeProvider) Released() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.released...)
}

type fakeRunner struct{ code int }

func (f fakeRunner) Run(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) (int, error) {
	_, _ = stdout.Write([]byte("ok"))
	_, _ = stderr.Write([]byte("warn"))
	return f.code, nil
}

// errRunner 模拟内层 ssh 启动失败(exec.Run 返回 err)。
type errRunner struct{}

func (errRunner) Run(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) (int, error) {
	return -1, fmt.Errorf("ssh spawn failed")
}

func newTestManager(t *testing.T, ttl time.Duration) (*Manager, *fakeProvider) {
	t.Helper()
	p := &fakeProvider{channel: LeasedChannel{ID: 42, LocalPort: 2975}, releaseOK: true}
	ex := &Executor{Pool: p, SSHBin: "ssh", AliveInt: 30, AliveMax: 3, Runner: fakeRunner{code: 7}}
	m := NewManager(ex, ttl, nil, nil)
	t.Cleanup(m.Stop)
	return m, p
}

func applyRequest(host, session string) Request {
	return Request{Op: OpApply, Host: host, Port: 22, SessionID: session, Argv: []string{"echo", "hi"}}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("write failed") }

func collectResponses(t *testing.T, data []byte) []Response {
	t.Helper()
	r := bytes.NewReader(data)
	var out []Response
	for r.Len() > 0 {
		var resp Response
		if err := ReadFrame(r, &resp); err != nil {
			t.Fatal(err)
		}
		out = append(out, resp)
	}
	return out
}

func TestHandleConnEmitsStreamAndExit(t *testing.T) {
	m, _ := newTestManager(t, time.Hour)
	var out bytes.Buffer
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", ""))), &out); err != nil {
		t.Fatal(err)
	}
	rs := collectResponses(t, out.Bytes())
	if len(rs) < 3 {
		t.Fatalf("want stdout+stderr+exit, got %d frames", len(rs))
	}
	var exit *Response
	for i := range rs {
		if rs[i].Type == "exit" {
			exit = &rs[i]
		}
	}
	if exit == nil || exit.Code != 7 {
		t.Fatalf("bad exit: %+v", exit)
	}
}

// PERF-03:审计回调只在结果帧写出后触发;回调仍拿到原始载荷(脱敏由 Sink 负责)。
func TestAuditCallbackAfterExitFrame(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 55, LocalPort: 2975}, releaseOK: true}
	var buf bytes.Buffer
	w := &passthroughWriter{buf: &buf}
	called := 0
	ex := &Executor{Pool: p, SSHBin: "ssh", AliveInt: 30, AliveMax: 3,
		Runner: fakeRunner{code: 3},
		OnAudit: func(a AuditRecord) {
			called++
			if a.ExitCode != 3 || len(a.Argv) != 2 {
				t.Errorf("审计载荷不符: %+v", a)
			}
			for _, r := range collectResponses(t, buf.Bytes()) {
				if r.Type == "exit" && r.Code == 3 {
					return
				}
			}
			t.Error("审计回调在 exit 帧写出前触发")
		},
	}
	m := NewManager(ex, time.Hour, nil, nil)
	t.Cleanup(m.Stop)
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", "s-audit"))), w); err != nil {
		t.Fatal(err)
	}
	if called != 1 {
		t.Fatalf("want one audit callback, got %d", called)
	}
}

type passthroughWriter struct{ buf *bytes.Buffer }

func (w *passthroughWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func TestBufferExpiresAndReleases(t *testing.T) {
	m, p := newTestManager(t, 60*time.Millisecond)
	var out bytes.Buffer
	req := applyRequest("h", "s-1")
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, req)), &out); err != nil {
		t.Fatal(err)
	}
	if got := m.Snapshot(); len(got) != 1 || got[0].ChannelID != 42 {
		t.Fatalf("buffer not started: %+v", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(p.Released()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	rel := p.Released()
	if len(rel) != 1 || rel[0] != 42 {
		t.Fatalf("want release(42), got %v", rel)
	}
	if len(m.Snapshot()) != 0 {
		t.Fatal("buffer entry not cleared after expire")
	}
}

// 池已提前回收通道时,归还失败不得伪装成一次新的 released 事件。
func TestExpireSuppressesReleasedEventOnFailedRelease(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 9, LocalPort: 2975}, releaseOK: false}
	ex := &Executor{Pool: p, SSHBin: "ssh", AliveInt: 30, AliveMax: 3, Runner: fakeRunner{code: 0}}
	var mu sync.Mutex
	var events []string
	m := NewManager(ex, 30*time.Millisecond, nil, func(kind string, _ int64, _ int) {
		mu.Lock()
		events = append(events, kind)
		mu.Unlock()
	})
	t.Cleanup(m.Stop)

	var out bytes.Buffer
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", "s-false-release"))), &out); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(p.Released()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if rel := p.Released(); len(rel) != 1 || rel[0] != 9 {
		t.Fatalf("want one release attempt of 9, got %v", rel)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, e := range events {
		if e == "released" {
			t.Fatalf("failed release must not emit released event: %v", events)
		}
	}
}

// CQ-01:到期释放与同 key 新命令并发时,新命令不得在旧 expire 的 Release 窗口内
// 抢到同一通道后被随后归还抹掉在途簿记。修复后 Release 在 m.mu 临界区内完成,
// 新命令只能等它结束再 acquire/Ensure。
func TestExpireDoesNotRaceWithNewCommand(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 42, LocalPort: 2975}, releaseOK: true}
	entered, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.onRelease = func(int64) {
		once.Do(func() { close(entered) })
		<-proceed // 卡在 Release 内,模拟旧代码的释放窗口
	}
	ex := &Executor{Pool: p, SSHBin: "ssh", AliveInt: 30, AliveMax: 3, Runner: fakeRunner{code: 0}}
	m := NewManager(ex, 200*time.Millisecond, nil, nil)
	t.Cleanup(m.Stop)

	reqFrame := mustFrame(t, applyRequest("h", "s-race"))
	var out bytes.Buffer
	if err := m.HandleConn(context.Background(), bytes.NewReader(reqFrame), &out); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("expire Release 未触发")
	}

	started := make(chan error, 1)
	go func() {
		var b bytes.Buffer
		started <- m.HandleConn(context.Background(), bytes.NewReader(reqFrame), &b)
	}()
	time.Sleep(80 * time.Millisecond)
	if n := p.EnsureCalls(); n != 1 {
		t.Fatalf("Release 窗口内新命令不应已进入 Ensure(应阻塞在 acquire), got %d", n)
	}

	close(proceed)
	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("second HandleConn: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second HandleConn 超时")
	}
	if n := p.EnsureCalls(); n != 2 {
		t.Fatalf("want 2 Ensure calls after release, got %d", n)
	}
	if rel := p.Released(); len(rel) != 1 || rel[0] != 42 {
		t.Fatalf("want exactly one release(42), got %v", rel)
	}
	if snap := m.Snapshot(); len(snap) != 1 || snap[0].ChannelID != 42 {
		t.Fatalf("second command should own the buffer entry: %+v", snap)
	}
}

func TestReconnectClearsBuffer(t *testing.T) {
	m, p := newTestManager(t, 200*time.Millisecond)
	req := applyRequest("h", "s-2")
	for i := 0; i < 3; i++ {
		var out bytes.Buffer
		if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, req)), &out); err != nil {
			t.Fatal(err)
		}
		time.Sleep(120 * time.Millisecond) // < ttl,每次重连应清零
	}
	if rel := p.Released(); len(rel) != 0 {
		t.Fatalf("unexpected release during reconnect: %v", rel)
	}
	// 停止重连,等缓冲到期。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(p.Released()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(p.Released()) != 1 {
		t.Fatalf("want exactly one release after last reconnect, got %v", p.Released())
	}
}

func TestEmptySessionNoBuffer(t *testing.T) {
	m, p := newTestManager(t, time.Hour)
	var out bytes.Buffer
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", ""))), &out); err != nil {
		t.Fatal(err)
	}
	if len(m.Snapshot()) != 0 {
		t.Fatal("empty session should not buffer")
	}
	// ADR-0047:空 session 不缓冲、无同 key 重连语义,命令成功后立即归还通道。
	if len(p.Released()) != 1 {
		t.Fatalf("empty session should release channel immediately, got %v", p.Released())
	}
}

// 输出冲刷失败只告警,不改变 agent 的退出码契约。
func TestHandleConnWarnsOnStreamFlushFailure(t *testing.T) {
	m, _ := newTestManager(t, time.Hour)
	var warns []string
	m.SetWarnHandler(func(msg string) { warns = append(warns, msg) })
	// exit 帧也会写失败,HandleConn 返回错误是预期的;这里只关心告警。
	_ = m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", ""))), failingWriter{})
	if len(warns) != 1 {
		t.Fatalf("want 1 warn, got %v", warns)
	}
	if !strings.Contains(warns[0], "stdout") || !strings.Contains(warns[0], "stderr") {
		t.Errorf("告警应含两路输出错误,实际 %q", warns[0])
	}
}

// ADR-0047:exit 帧写失败(结果投递不到 agent)时无条件归还通道,不进缓冲。
func TestExitWriteFailureReleasesChannel(t *testing.T) {
	m, p := newTestManager(t, time.Hour)
	// 非空 session:若走缓冲分支就不会 Release,借此验证失败路径确实归还。
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", "s1"))), failingWriter{}); err == nil {
		t.Fatal("want write error on failing writer")
	}
	if len(m.Snapshot()) != 0 {
		t.Fatal("failed exit write must not leave a buffer entry")
	}
	if rel := p.Released(); len(rel) != 1 || rel[0] != 42 {
		t.Fatalf("want channel 42 released once on exit write failure, got %v", rel)
	}
}

// ADR-0047:exec.Run 失败(内层 ssh 起不来)时无条件归还通道。
func TestExecFailureReleasesChannel(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 42, LocalPort: 2975}, releaseOK: true}
	ex := &Executor{Pool: p, SSHBin: "ssh", Runner: errRunner{}}
	m := NewManager(ex, time.Hour, nil, nil)
	t.Cleanup(m.Stop)
	var out bytes.Buffer
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", "s1"))), &out); err == nil {
		t.Fatal("want exec error")
	}
	if rel := p.Released(); len(rel) != 1 || rel[0] != 42 {
		t.Fatalf("want channel 42 released once on exec failure, got %v", rel)
	}
}

// ADR-0052:通道就绪等待失败复用既有 error 帧,带 E_TUNNEL_NOT_READY 并回收通道。
func TestReadyFailureReportsCodeAndReleases(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 42, LocalPort: 2975}, releaseOK: true,
		readyErr: fmt.Errorf("banner 未就绪")}
	ex := &Executor{Pool: p, SSHBin: "ssh", Runner: fakeRunner{code: 0}}
	m := NewManager(ex, time.Hour, nil, nil)
	t.Cleanup(m.Stop)
	var out bytes.Buffer
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", "s1"))), &out); err == nil {
		t.Fatal("want ready error")
	}
	var got *Response
	for _, r := range collectResponses(t, out.Bytes()) {
		if r.Type == "error" {
			got = &r
		}
	}
	if got == nil || got.CodeErr != "E_TUNNEL_NOT_READY" {
		t.Fatalf("want E_TUNNEL_NOT_READY error frame, got %+v", got)
	}
	if !strings.Contains(got.Message, "未就绪") {
		t.Fatalf("error message should carry reason, got %q", got.Message)
	}
	if rel := p.Released(); len(rel) != 1 || rel[0] != 42 {
		t.Fatalf("want channel 42 released once on ready failure, got %v", rel)
	}
}

func mustFrame(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := WriteFrame(&buf, v); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// keyedRunner 按远端命令里的标记分流:fail 立即失败,block 等到 ctx 取消。
// 用于构造同 key 并发命令,验证错误路径不会越过租约归还共享通道。
type keyedRunner struct {
	blocked chan struct{}
	once    sync.Once
}

func (r *keyedRunner) Run(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) (int, error) {
	cmd := ""
	if len(args) > 0 {
		cmd = args[len(args)-1] // remoteCommand 把 argv 收敛为最后一个参数
	}
	switch {
	case strings.Contains(cmd, "fail"):
		return -1, fmt.Errorf("ssh spawn failed")
	case strings.Contains(cmd, "block"):
		r.once.Do(func() { close(r.blocked) })
		<-ctx.Done()
		return -1, ctx.Err()
	default:
		return 0, nil
	}
}

// ADR-0072 LEASE-01:错误路径必须走租约唯一出口。同 key 还有在途命令时,
// 失败命令只撤销自己的占用,共享通道保留到最后一方归还。
func TestErrorPathRespectsConcurrentLease(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 42, LocalPort: 2975}, releaseOK: true}
	runner := &keyedRunner{blocked: make(chan struct{})}
	ex := &Executor{Pool: p, SSHBin: "ssh", AliveInt: 30, AliveMax: 3, Runner: runner}
	m := NewManager(ex, time.Hour, nil, nil)
	t.Cleanup(m.Stop)

	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	reqB := applyRequest("h", "s-lease")
	reqB.Argv = []string{"echo block"}
	frameB := mustFrame(t, reqB)
	doneB := make(chan error, 1)
	go func() {
		var b bytes.Buffer
		doneB <- m.HandleConn(ctxB, bytes.NewReader(frameB), &b)
	}()
	select {
	case <-runner.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("阻塞命令未启动")
	}

	reqA := applyRequest("h", "s-lease")
	reqA.Argv = []string{"echo fail"}
	var out bytes.Buffer
	if err := m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, reqA)), &out); err == nil {
		t.Fatal("失败命令应返回 error")
	}
	if rel := p.Released(); len(rel) != 0 {
		t.Fatalf("同 key 仍有在途命令,错误路径不得归还通道: %v", rel)
	}
	if snap := m.Snapshot(); len(snap) != 1 {
		t.Fatalf("租约条目应保留: %+v", snap)
	}

	// 最后一方(阻塞命令被取消)走错误路径时才真正归还,且只归还一次。
	cancelB()
	select {
	case <-doneB:
	case <-time.After(2 * time.Second):
		t.Fatal("阻塞命令未退出")
	}
	if rel := p.Released(); len(rel) != 1 || rel[0] != 42 {
		t.Fatalf("want exactly one release(42), got %v", rel)
	}
}

// releaseHold 引用计数:最后一个占用撤销时才归还通道并清条目。
func TestReleaseHoldRefcount(t *testing.T) {
	m, p := newTestManager(t, time.Hour)
	key, _ := session.KeyOf("h:22", "s-refcount")

	m.acquire(key)
	m.acquire(key)
	m.releaseHold(key, 42)
	if rel := p.Released(); len(rel) != 0 {
		t.Fatalf("仍有占用时不应归还通道: %v", rel)
	}
	if snap := m.Snapshot(); len(snap) != 1 {
		t.Fatalf("租约条目应保留: %+v", snap)
	}
	m.releaseHold(key, 42)
	if rel := p.Released(); len(rel) != 1 || rel[0] != 42 {
		t.Fatalf("最后一次归还应释放通道: %v", rel)
	}
	if len(m.Snapshot()) != 0 {
		t.Fatal("租约条目应清除")
	}
}

// ADR-0072 QUEUE-01:通道归还事件必须在 m.mu 之外投递。
// 若回调仍在锁内,回调里的 Snapshot 会自锁死;用超时检测。
func TestReleaseEventOutsideManagerLock(t *testing.T) {
	p := &fakeProvider{channel: LeasedChannel{ID: 7, LocalPort: 2975}, releaseOK: true}
	ex := &Executor{Pool: p, SSHBin: "ssh", AliveInt: 30, AliveMax: 3, Runner: errRunner{}}
	emitted := make(chan struct{})
	var once sync.Once
	var m *Manager
	m = NewManager(ex, time.Hour, nil, func(kind string, id int64, code int) {
		if kind == "released" {
			_ = m.Snapshot() // 锁内投递会自锁死
			once.Do(func() { close(emitted) })
		}
	})
	t.Cleanup(m.Stop)
	var out bytes.Buffer
	_ = m.HandleConn(context.Background(), bytes.NewReader(mustFrame(t, applyRequest("h", "s-lock"))), &out)
	select {
	case <-emitted:
	case <-time.After(2 * time.Second):
		t.Fatal("released 事件在 m.mu 内投递或错误路径未走统一归还入口")
	}
}
