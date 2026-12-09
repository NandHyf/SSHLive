package connections

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"sshlive/internal/channels"
)

// ---- 测试假件 ----

type fakeProc struct {
	mu      sync.Mutex
	pid     int
	done    chan struct{}
	exitErr error
	stderr  string
}

func (p *fakeProc) PID() int              { return p.pid }
func (p *fakeProc) Done() <-chan struct{} { return p.done }
func (p *fakeProc) ExitErr() error        { p.mu.Lock(); defer p.mu.Unlock(); return p.exitErr }
func (p *fakeProc) Stderr() string        { p.mu.Lock(); defer p.mu.Unlock(); return p.stderr }
func (p *fakeProc) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.doExit("killed by Kill", "")
	return nil
}

// exit 模拟进程自行退出(带退出原因与 stderr)。
func (p *fakeProc) exit(errMsg, stderr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.doExit(errMsg, stderr)
}

func (p *fakeProc) doExit(errMsg, stderr string) {
	select {
	case <-p.done:
		return // 已退出
	default:
	}
	if errMsg != "" {
		p.exitErr = errors.New(errMsg)
	}
	p.stderr = stderr
	close(p.done)
}

type fakeLauncher struct {
	mu        sync.Mutex
	procs     []*fakeProc
	launchErr error // 置位后下一次 Launch 失败一次
	args      [][]string
}

func (l *fakeLauncher) Launch(bin string, args []string) (Proc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.launchErr != nil {
		e := l.launchErr
		l.launchErr = nil
		return nil, e
	}
	p := &fakeProc{pid: 1000 + len(l.procs), done: make(chan struct{})}
	l.procs = append(l.procs, p)
	l.args = append(l.args, append([]string{bin}, args...))
	return p, nil
}

func (l *fakeLauncher) count() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.procs) }
func (l *fakeLauncher) proc(i int) *fakeProc {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.procs[i]
}
func (l *fakeLauncher) failNextLaunch(msg string) {
	l.mu.Lock()
	l.launchErr = errors.New(msg)
	l.mu.Unlock()
}

type fakeProber struct {
	mu      sync.Mutex
	results []error // 每次探测消费一个;nil=成功
	calls   []string
}

func (f *fakeProber) probe(endpoint string, timeout time.Duration, alive func() bool) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, endpoint)
	var r error
	if len(f.results) > 0 {
		r = f.results[0]
		f.results = f.results[1:]
	}
	f.mu.Unlock()
	if r != nil {
		return "", r
	}
	return "SSH-2.0-OpenSSH_10.3", nil
}

func (f *fakeProber) push(err error) { f.mu.Lock(); f.results = append(f.results, err); f.mu.Unlock() }
func (f *fakeProber) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) record(ev Event) { l.mu.Lock(); l.events = append(l.events, ev); l.mu.Unlock() }
func (l *eventLog) count(typ string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, ev := range l.events {
		if ev.Type == typ {
			n++
		}
	}
	return n
}
func (l *eventLog) waitFor(typ string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if l.count(typ) > 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// ---- 场景装配 ----

const testDevKey = "192.168.3.2:9901"

var testDev = Dev{Host: "192.168.3.2", SSHPort: 9901}

type fixture struct {
	pool   *Pool
	launch *fakeLauncher
	prober *fakeProber
	events *eventLog
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	l := &fakeLauncher{}
	pr := &fakeProber{}
	el := &eventLog{}
	pool := New("C:/fake/ssh.exe", 30, 3,
		WithLauncher(l), WithProber(pr.probe), WithEmitter(el.record))
	t.Cleanup(func() {})
	return &fixture{pool: pool, launch: l, prober: pr, events: el}
}

func waitState(t *testing.T, f *fixture, key, state string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap, _ := f.pool.Snapshot(key)
		if snap.State == state {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, _ := f.pool.Snapshot(key)
	t.Fatalf("等待设备状态 %s 超时, 实际 %s", state, snap.State)
}

// ADR-0052:通道在 launching 时等待会超时;probe 成功后立即返回。
func TestWaitChannelReady(t *testing.T) {
	gate := make(chan struct{})
	prober := func(endpoint string, timeout time.Duration, alive func() bool) (string, error) {
		<-gate
		return "SSH-2.0-OpenSSH_10.3", nil
	}
	pool := New("C:/fake/ssh.exe", 30, 3, WithLauncher(&fakeLauncher{}), WithProber(prober))
	ch, err := pool.Ensure(testDev, channels.Task{AgentName: "a", TaskName: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.WaitChannelReady(context.Background(), ch.ID, 100*time.Millisecond); err == nil {
		t.Fatal("launching 连接应等待超时")
	}
	close(gate)
	if err := pool.WaitChannelReady(context.Background(), ch.ID, 2*time.Second); err != nil {
		t.Fatalf("active 后应立即返回, 得 %v", err)
	}
}

// 确认:探活成功的连接上,其通道全部转 running。
func channelsRunning(f *fixture) int {
	n := 0
	for _, snap := range f.pool.AllSnapshots() {
		for _, t := range snap.Tasks {
			if t.State == channels.StateRunning {
				n++
			}
		}
	}
	return n
}

// ---- 用例 ----

// D3 分配:Pack-first 先填满第 1 条连接的 5 槽,再开第 2 条;满 10 槽后 E_LIMIT_REACHED。
func TestEnsureCapacityAndLimit(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil) // 探活成功

	var ids []int64
	for i := 0; i < 10; i++ {
		ch, err := f.pool.Ensure(testDev, channels.Task{AgentName: fmt.Sprintf("agent%d", i)})
		if err != nil {
			t.Fatalf("第 %d 次 ensure 不应受限: %v", i+1, err)
		}
		ids = append(ids, ch.ID)
	}
	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "x"}); !errors.Is(err, ErrLimitReached) {
		t.Fatalf("第 11 次 ensure 应 E_LIMIT_REACHED, 得 %v", err)
	}

	// 连接数 = 2,槽位分布 5+5
	snap, _ := f.pool.Snapshot(testDevKey)
	if snap.Channels != 10 {
		t.Errorf("占用槽位应为 10, 得 %d", snap.Channels)
	}
	// ID 唯一
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Errorf("通道 ID 重复: %d", id)
		}
		seen[id] = true
	}
}

// RESERVED:建立中连接的槽位可被并发 ensure 预占(Pack-first 不开新连接)。
func TestEnsureReservesDuringLaunching(t *testing.T) {
	f := newFixture(t)

	ch1, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"})
	if err != nil {
		t.Fatalf("ensure#1: %v", err)
	}
	if ch1.State != channels.StateLaunching {
		t.Errorf("连接未健康前通道应为 launching, 得 %s", ch1.State)
	}
	ch2, err := f.pool.Ensure(testDev, channels.Task{AgentName: "b"})
	if err != nil {
		t.Fatalf("ensure#2: %v", err)
	}
	if ch1.ConnID != ch2.ConnID {
		t.Errorf("两次 ensure 应 Pack-first 复用同一连接: %s vs %s", ch1.ConnID, ch2.ConnID)
	}
	if f.launch.count() != 1 {
		t.Errorf("应只启动 1 个 ssh 进程, 得 %d", f.launch.count())
	}
	if ch1.LocalPort == ch2.LocalPort {
		t.Error("两个槽位应占用不同本地端口")
	}
}

// 健康链路:探活成功 → active + 通道 running;事件含 active 与 task_registered。
func TestProbeSuccessActivates(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)

	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "DeepSeek Harness",
		TaskName: "代码审查", SessionID: "session-1"}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitState(t, f, testDevKey, "active")

	if channelsRunning(f) != 1 {
		t.Errorf("健康后通道应 running")
	}
	if f.events.count(EvActive) != 1 {
		t.Errorf("应有 1 条 active 事件, 得 %d", f.events.count(EvActive))
	}
	if f.events.count(EvTaskRegistered) != 1 {
		t.Errorf("应有 1 条 task_registered 事件, 得 %d", f.events.count(EvTaskRegistered))
	}
}

// ADR-0069:主机连接成功后,每 30s 探活复确认不应再 emit EvActive(否则会刷日志与设备快照)。
func TestRepeatedProbeDoesNotEmitActive(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)

	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "ZCode",
		TaskName: "代码审查", SessionID: "session-1"}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitState(t, f, testDevKey, "active")
	if got := f.events.count(EvActive); got != 1 {
		t.Fatalf("首次连接成功应 1 条 active 事件, 得 %d", got)
	}

	beforeCalls := f.prober.callCount()
	f.pool.Tick() // 下一拍探活:连接已 active,应只刷新健康状态、不再 emit
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && f.prober.callCount() <= beforeCalls {
		time.Sleep(10 * time.Millisecond)
	}
	if f.prober.callCount() <= beforeCalls {
		t.Fatal("第二次探活未执行")
	}
	time.Sleep(20 * time.Millisecond) // 等 handleProbe 的 emit 落定

	if got := f.events.count(EvActive); got != 1 {
		t.Errorf("ADR-0069:复确认不应再 emit active, 期望仍 1 条, 得 %d", got)
	}
	if got := f.events.count(EvTaskRegistered); got != 1 {
		t.Errorf("task_registered 事件应保留, 得 %d", got)
	}
}

// 快照时间戳:探活成功后 ActiveSince/LastHeartbeat 就绪(M9 设备视图「已连接/最近心跳」)。
func TestSnapshotTimeFields(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)

	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitState(t, f, testDevKey, "active")

	snap, _ := f.pool.Snapshot(testDevKey)
	if snap.ActiveSince.IsZero() || snap.LastHeartbeat.IsZero() {
		t.Errorf("active 设备快照应带 ActiveSince/LastHeartbeat: %+v", snap)
	}
}

// StartDevice(ADR-0015):建立空闲连接不占槽位;幂等;健康后 Ensure 复用其槽位。
func TestStartDeviceIdleConnection(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)

	if err := f.pool.StartDevice(testDev); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitState(t, f, testDevKey, "active")

	snap, _ := f.pool.Snapshot(testDevKey)
	if snap.Connections != 1 || snap.Channels != 0 || len(snap.Tasks) != 0 {
		t.Errorf("start 应建立 0 槽位空闲连接: %+v", snap)
	}
	if err := f.pool.StartDevice(testDev); err != nil {
		t.Fatalf("start 幂等: %v", err)
	}
	if f.launch.count() != 1 {
		t.Errorf("重复 start 不应新建连接, 得 %d 个进程", f.launch.count())
	}

	// 健康空闲连接上的 ensure:Pack-first 复用,不新建进程
	f.prober.push(nil)
	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"}); err != nil {
		t.Fatalf("ensure on idle: %v", err)
	}
	if f.launch.count() != 1 {
		t.Errorf("ensure 应复用空闲连接, 得 %d 个进程", f.launch.count())
	}
}

// D5/D3.2 全失败链路:初试+2 重试共 3 次失败(3 error)与 2 次进入重试(2 warning),
// 第 3 次失败后 dead,通道清空,设备快照 dead。
func TestFailureRetryThenDead(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("ssh: connect to host 192.168.3.2 port 9901: Connection refused")
	for i := 0; i < 3; i++ {
		f.prober.push(boom) // 三次尝试全部失败
	}

	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// 失败#1(初试)→ 重试中;节拍驱动重试 1、2(ADR-0008:30s 节拍,测试手动 Tick)
	waitState(t, f, testDevKey, "retrying")
	f.pool.Tick()
	waitState(t, f, testDevKey, "retrying")
	f.pool.Tick()
	waitState(t, f, testDevKey, "dead")

	if got := f.events.count(EvAttemptFailed); got != 3 {
		t.Errorf("D5 解读 1: 应 3 条 attempt_failed, 得 %d", got)
	}
	if got := f.events.count(EvRetry); got != 2 {
		t.Errorf("应 2 条 retry(进入重试), 得 %d", got)
	}
	snap, _ := f.pool.Snapshot(testDevKey)
	if snap.State != "dead" {
		t.Errorf("终态应为 dead, 得 %s", snap.State)
	}
	if snap.Channels != 0 || len(snap.Tasks) != 0 {
		t.Errorf("dead 后通道应清空(D16): %+v", snap)
	}
	if snap.LastErrCode != "E_REMOTE_UNREACHABLE" {
		t.Errorf("错误码应分类为 E_REMOTE_UNREACHABLE, 得 %q", snap.LastErrCode)
	}
}

// 活跃连接进程自行退出 → 计一次失败进入重试;节拍重试成功 → 回到 active。
func TestProcExitThenRecover(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil) // 初次探活成功

	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitState(t, f, testDevKey, "active")

	f.prober.push(nil) // 重试成功
	f.launch.proc(0).exit("Connection refused", "ssh: connect ... Connection refused")
	waitState(t, f, testDevKey, "retrying")
	if got := f.events.count(EvAttemptFailed); got != 1 {
		t.Errorf("进程退出应计一次失败, 得 %d", got)
	}

	f.pool.Tick() // 30s 节拍:重试尝试
	waitState(t, f, testDevKey, "active")
	if f.launch.count() != 2 {
		t.Errorf("重试应启动第 2 个 ssh 进程, 得 %d", f.launch.count())
	}
}

// Release:释放槽位后可被再次占用;连接保留复用(D3)。
func TestReleaseKeepsConnection(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)

	ch, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitState(t, f, testDevKey, "active")

	if !f.pool.Release(ch.ID) {
		t.Fatal("释放存在的通道应返回 true")
	}
	if !f.events.waitFor(EvChannelReleased, time.Second) {
		t.Fatal("首次释放应发 channel_released 事件")
	}
	releasedEvents := f.events.count(EvChannelReleased)
	if f.pool.Release(ch.ID) {
		t.Fatal("重复释放应返回 false")
	}
	if got := f.events.count(EvChannelReleased); got != releasedEvents {
		t.Fatalf("重复释放不应再发事件, 得 %d", got)
	}

	ch2, err := f.pool.Ensure(testDev, channels.Task{AgentName: "b"})
	if err != nil {
		t.Fatalf("re-ensure: %v", err)
	}
	if ch2.ConnID != ch.ConnID {
		t.Errorf("释放后应复用同一连接: %s vs %s", ch2.ConnID, ch.ConnID)
	}
	if ch2.SlotIdx != ch.SlotIdx {
		t.Errorf("应复用刚释放的槽位: %d vs %d", ch2.SlotIdx, ch.SlotIdx)
	}
}

// HasChannels 反映是否仍有占用(空闲退出判定用)。
func TestHasChannels(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)
	if f.pool.HasChannels() {
		t.Fatal("初始不应有通道")
	}
	ch, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !f.pool.HasChannels() {
		t.Fatal("ensure 后应有通道")
	}
	f.pool.Release(ch.ID)
	if f.pool.HasChannels() {
		t.Fatal("释放后不应有通道")
	}
}

// 停止语义:活跃设备 → 已停止(dropped,快照 none);重试中设备 → 异常终止(D6)。
func TestStopDeviceSemantics(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)
	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitState(t, f, testDevKey, "active")

	if got := f.pool.StopDevice(testDevKey); got != "stopped" {
		t.Errorf("活跃设备停止应终态 stopped, 得 %s", got)
	}
	if snap, _ := f.pool.Snapshot(testDevKey); snap.State != "none" {
		t.Errorf("已停止设备快照应为 none, 得 %s", snap.State)
	}
	if f.events.count(EvDropped) != 1 {
		t.Errorf("应 1 条 dropped 事件, 得 %d", f.events.count(EvDropped))
	}

	// 重试中设备:主动放弃 → 异常终止(保留 dead 记录)
	boom := errors.New("connection refused")
	f.prober.push(boom)
	f2key := "10.0.0.9:22"
	dev2 := Dev{Host: "10.0.0.9", SSHPort: 22}
	if _, err := f.pool.Ensure(dev2, channels.Task{AgentName: "b"}); err != nil {
		t.Fatalf("ensure dev2: %v", err)
	}
	waitState(t, f, f2key, "retrying")

	if got := f.pool.StopDevice(f2key); got != "failed" {
		t.Errorf("重试中设备停止应终态 failed, 得 %s", got)
	}
	if snap, _ := f.pool.Snapshot(f2key); snap.State != "dead" {
		t.Errorf("D6: 放弃重试后设备应停在 dead(异常终止), 得 %s", snap.State)
	}
	if !f.events.waitFor(EvDead, time.Second) {
		t.Error("应有 dead 事件")
	}
}

// Q3.3:异常终止设备 ensure = 全新连接(死记录清除、计数清零)。
func TestEnsureAfterDeadReplacesConn(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("connection refused")
	for i := 0; i < 3; i++ {
		f.prober.push(boom)
	}
	if _, err := f.pool.Ensure(testDev, channels.Task{AgentName: "a"}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// 节拍驱动 3 次尝试直至 dead(同 TestFailureRetryThenDead)
	waitState(t, f, testDevKey, "retrying")
	f.pool.Tick()
	waitState(t, f, testDevKey, "retrying")
	f.pool.Tick()
	waitState(t, f, testDevKey, "dead")

	f.prober.push(nil)
	ch, err := f.pool.Ensure(testDev, channels.Task{AgentName: "b"})
	if err != nil {
		t.Fatalf("ensure after dead: %v", err)
	}
	if !strings.Contains(ch.ConnID, "#") || ch.ConnID == "" {
		t.Fatalf("新连接应有独立 ID: %q", ch.ConnID)
	}
	snap, _ := f.pool.Snapshot(testDevKey)
	if snap.State != "launching" {
		t.Errorf("新连接应为建立中, 得 %s", snap.State)
	}
}

// D4:三参数全空 → 任务行英文占位文案。
func TestUnknownTaskLabel(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)
	el := &eventLog{}
	f2 := New("C:/fake/ssh.exe", 30, 3,
		WithLauncher(f.launch), WithProber(f.prober.probe), WithEmitter(el.record))
	if _, err := f2.Ensure(testDev, channels.Task{}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && el.count(EvTaskRegistered) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	el.mu.Lock()
	defer el.mu.Unlock()
	if len(el.events) == 0 || el.events[0].Message != "Task registered: Unknown task (not reported)" {
		t.Errorf("空任务登记事件应显示占位文案, 得 %+v", el.events)
	}
}
