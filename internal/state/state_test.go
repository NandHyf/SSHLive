package state

import (
	"errors"
	"sync"
	"testing"
	"time"

	"sshlive/internal/channels"
	"sshlive/internal/config"
	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/hosts"
)

// ---- 连接池测试假件(与 connections 测试同型,独立小实现) ----

type stubProc struct {
	once sync.Once
	done chan struct{}
}

func newStubProc() *stubProc              { return &stubProc{done: make(chan struct{})} }
func (p *stubProc) PID() int              { return 1 }
func (p *stubProc) Done() <-chan struct{} { return p.done }
func (p *stubProc) ExitErr() error        { return errors.New("stub") }
func (p *stubProc) Stderr() string        { return "" }
func (p *stubProc) Kill() error {
	p.once.Do(func() { close(p.done) })
	return nil
}

type stubLauncher struct {
	mu    sync.Mutex
	procs []*stubProc
}

func (l *stubLauncher) Launch(bin string, args []string) (connections.Proc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	p := newStubProc()
	l.procs = append(l.procs, p)
	return p, nil
}

func (l *stubLauncher) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.procs)
}

// queueProber 依序返回预设结果;nil=成功。
type queueProber struct {
	mu      sync.Mutex
	results []error
}

func (q *queueProber) probe(endpoint string, timeout time.Duration, alive func() bool) (string, error) {
	q.mu.Lock()
	var r error
	if len(q.results) > 0 {
		r = q.results[0]
		q.results = q.results[1:]
	}
	q.mu.Unlock()
	if r != nil {
		return "", r
	}
	return "SSH-2.0-OpenSSH_10.3", nil
}

func (q *queueProber) push(errs ...error) {
	q.mu.Lock()
	q.results = append(q.results, errs...)
	q.mu.Unlock()
}

// ---- 场景装配 ----

type fixture struct {
	mgr    *Manager
	pool   *connections.Pool
	prober *queueProber
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	bus := events.New()
	pr := &queueProber{}
	launch := &stubLauncher{}
	pool := connections.New("C:/fake/ssh.exe", 30, 3,
		connections.WithLauncher(launch),
		connections.WithProber(pr.probe))
	alias := map[string]string{"192.168.3.2:9901": "工作机"}
	mgr := New(bus, pool, config.NewManager(&config.Config{HostsAlias: alias}, ""))
	mgr.SetDevices([]hosts.Device{
		{Name: "zcode-host", Host: "192.168.3.2", Port: 9901, Source: "known_hosts"},
		{Name: "10.0.0.5", Host: "10.0.0.5", Port: 22, Source: "known_hosts"},
	})
	return &fixture{mgr: mgr, pool: pool, prober: pr}
}

// 轮询直到池设备快照达到期望状态。
func waitPoolState(t *testing.T, pool *connections.Pool, key, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if snap, _ := pool.Snapshot(key); snap.State == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, _ := pool.Snapshot(key)
	t.Fatalf("等待池状态 %s 超时, 实际 %s", want, snap.State)
}

func findView(views []DeviceView, id string) *DeviceView {
	for i := range views {
		if views[i].ID == id {
			return &views[i]
		}
	}
	return nil
}

// ---- 生命周期状态机(ADR-0012) ----

func TestLifecycleTransitions(t *testing.T) {
	bus := events.New()
	m := New(bus, nil, nil)

	if m.Lifecycle() != LifecycleStopped {
		t.Fatalf("初始应为 STOPPED, 得 %s", m.Lifecycle())
	}
	path := []Lifecycle{
		LifecycleBootstrapping, LifecycleInitializing, LifecycleReady,
		LifecycleIdle, LifecycleReady, LifecycleStopping, LifecycleStopped,
	}
	for i, next := range path {
		if err := m.SetLifecycle(next); err != nil {
			t.Fatalf("第 %d 步迁移 %s: %v", i+1, next, err)
		}
		if m.Lifecycle() != next {
			t.Fatalf("迁移后应为 %s, 得 %s", next, m.Lifecycle())
		}
	}

	// 非法迁移:拒绝且不生效
	if err := m.SetLifecycle(LifecycleReady); err == nil {
		t.Error("STOPPED → READY 应被拒绝")
	}
	if m.Lifecycle() != LifecycleStopped {
		t.Errorf("非法迁移不应生效, 得 %s", m.Lifecycle())
	}

	// DEGRADED 往返
	for _, next := range []Lifecycle{LifecycleBootstrapping, LifecycleInitializing, LifecycleDegraded, LifecycleReady} {
		if err := m.SetLifecycle(next); err != nil {
			t.Fatalf("DEGRADED 路径 %s: %v", next, err)
		}
	}
}

func TestLifecycleEmitsManagerStateEvents(t *testing.T) {
	bus := events.New()
	sub := bus.Subscribe(16)
	m := New(bus, nil, nil)

	_ = m.SetLifecycle(LifecycleBootstrapping)
	_ = m.SetLifecycle(LifecycleInitializing)

	var got int
	for ev := range sub.C() {
		if ev.Type != events.TypeManagerState {
			t.Fatalf("应发布 manager_state 事件, 得 %s", ev.Type)
		}
		got++
		if got >= 2 {
			break
		}
	}
}

func TestUptimePositive(t *testing.T) {
	m := New(events.New(), nil, nil)
	time.Sleep(5 * time.Millisecond)
	if m.Uptime() <= 0 {
		t.Error("Uptime 应为正")
	}
}

// ---- 设备视图聚合(ADR-0013) ----

// 活跃设备 → in-use(有任务)/idle(无任务);未连接设备 → stopped;备注与显示名生效。
func TestDeviceViewsMapping(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)
	key := "192.168.3.2:9901"
	dev := connections.Dev{Host: "192.168.3.2", SSHPort: 9901}

	if _, err := f.pool.Ensure(dev, channelsTask("ZCode", "重构", "s-1")); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if _, err := f.pool.Ensure(dev, channelsTask("DeepSeek Harness", "", "")); err != nil {
		t.Fatalf("ensure#2: %v", err)
	}
	waitPoolState(t, f.pool, key, "active")

	views, counts := f.mgr.DeviceViews()
	a := findView(views, key)
	if a == nil {
		t.Fatal("活跃设备应出现在视图")
	}
	if a.State != "in-use" || a.Name != "工作机" || a.Alias != "工作机" {
		t.Errorf("视图字段不符: %+v", a)
	}
	if len(a.Tasks) != 2 || a.Tasks[0].AgentName != "ZCode" {
		t.Errorf("任务行不符: %+v", a.Tasks)
	}
	if a.Tasks[0].Since == "" {
		t.Error("任务 since 应为 RFC3339")
	}
	if a.Channels.Used != 2 || a.Channels.Total != "10" || a.Connections.Used != 1 || a.Connections.Total != "2" {
		t.Errorf("容量字段不符: %+v %+v", a.Channels, a.Connections)
	}
	if a.LastHeartbeat == "" || a.ConnectedFor == "" {
		t.Errorf("active 设备应带心跳/已连接锚点: %+v", a)
	}
	if a.Establishing {
		t.Error("active 设备不应是建立中")
	}

	b := findView(views, "10.0.0.5:22")
	if b == nil || b.State != "stopped" || b.Name != "10.0.0.5" {
		t.Errorf("未连接设备应为 stopped: %+v", b)
	}
	if counts["in-use"] != 1 || counts["stopped"] != 1 || counts["idle"] != 0 {
		t.Errorf("计数不符: %v", counts)
	}
}

// 重试中/异常终止的状态映射与错误对象;全空任务占位计数(D4)。
func TestDeviceViewsRetryAndFailed(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("ssh: connect to host 10.0.0.5 port 22: Connection refused")
	f.prober.push(boom, boom, boom)
	key := "10.0.0.5:22"
	dev := connections.Dev{Host: "10.0.0.5", SSHPort: 22}

	if _, err := f.pool.Ensure(dev, channelsTask("", "", "")); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitPoolState(t, f.pool, key, "retrying")

	views, _ := f.mgr.DeviceViews()
	if v := findView(views, key); v.State != "retrying" || v.Error == nil || v.Error.Code != "E_REMOTE_UNREACHABLE" {
		t.Errorf("retrying 视图不符: %+v", v)
	}

	f.pool.Tick() // 第 2 次尝试(仍失败)
	waitPoolState(t, f.pool, key, "retrying")
	f.pool.Tick() // 第 3 次尝试(仍失败)→ dead
	waitPoolState(t, f.pool, key, "dead")

	views, counts := f.mgr.DeviceViews()
	v := findView(views, key)
	if v.State != "failed" || v.Error == nil {
		t.Errorf("dead 应映射为 failed 并带错误: %+v", v)
	}
	// D4:全空任务在失败前已随 dead 清空(§13.7/D16),失败设备任务行应为空
	if len(v.Tasks) != 0 {
		t.Errorf("failed 设备任务应清空: %+v", v.Tasks)
	}
	if counts["failed"] != 1 {
		t.Errorf("计数不符: %v", counts)
	}
}

// launching → stopped + establishing 标记(§2.1「连接建立中…」)。
func TestDeviceViewsLaunching(t *testing.T) {
	bus := events.New()
	pool := connections.New("C:/fake/ssh.exe", 30, 3,
		connections.WithLauncher(&stubLauncher{}),
		connections.WithProber(func(endpoint string, timeout time.Duration, alive func() bool) (string, error) {
			time.Sleep(300 * time.Millisecond) // 模拟慢探测:连接停留在 launching
			return "", nil
		}))
	mgr := New(bus, pool, nil)

	pool.Ensure(connections.Dev{Host: "10.0.0.5", SSHPort: 22}, channelsTask("a", "", ""))
	time.Sleep(50 * time.Millisecond)

	views, _ := mgr.DeviceViews()
	v := findView(views, "10.0.0.5:22")
	if v == nil || v.State != "stopped" || !v.Establishing {
		t.Errorf("launching 应映射 stopped+establishing: %+v", v)
	}
}

// 池中存在但不在发现集的设备也纳入视图(防御 agent ensure 未发现主机)。
func TestPoolOnlyDeviceIncluded(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil)
	dev := connections.Dev{Host: "172.16.9.9", SSHPort: 2222}
	if _, err := f.pool.Ensure(dev, channelsTask("a", "", "")); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitPoolState(t, f.pool, "172.16.9.9:2222", "active")

	views, _ := f.mgr.DeviceViews()
	if findView(views, "172.16.9.9:2222") == nil {
		t.Error("池中未发现设备应出现在视图")
	}
}

// §4.9 退出统计:in-use/idle 计入 activeConns 与 runningChannels;retrying 只计入后者。
func TestExitSummary(t *testing.T) {
	f := newFixture(t)
	f.prober.push(nil, nil) // 两台设备探活成功
	a := connections.Dev{Host: "192.168.3.2", SSHPort: 9901}
	b := connections.Dev{Host: "10.0.0.5", SSHPort: 22}

	if _, err := f.pool.Ensure(a, channelsTask("a", "", "")); err != nil {
		t.Fatalf("ensure a: %v", err)
	}
	if _, err := f.pool.Ensure(b, channelsTask("b", "", "")); err != nil {
		t.Fatalf("ensure b: %v", err)
	}
	waitPoolState(t, f.pool, "192.168.3.2:9901", "active")
	waitPoolState(t, f.pool, "10.0.0.5:22", "active")

	f.pool.StopDevice("10.0.0.5:22") // b → 已停止(none)

	// 再制造一台 retrying:探活失败进入重试
	f.prober.push(errors.New("connection refused"))
	c := connections.Dev{Host: "172.16.9.9", SSHPort: 22}
	if _, err := f.pool.Ensure(c, channelsTask("c", "", "")); err != nil {
		t.Fatalf("ensure c: %v", err)
	}
	waitPoolState(t, f.pool, "172.16.9.9:22", "retrying")

	activeConns, runningChannels := f.mgr.ExitSummary()
	if activeConns != 1 {
		t.Errorf("activeConns 应为 1(仅 a), 得 %d", activeConns)
	}
	if runningChannels != 2 { // a 的 1 条连接 + c 重试中的 1 条连接
		t.Errorf("runningChannels 应为 2, 得 %d", runningChannels)
	}
}

func channelsTask(agent, taskName, sessionID string) channels.Task {
	return channels.Task{AgentName: agent, TaskName: taskName, SessionID: sessionID}
}

// 同 IP 不同端口共用备注时展示名追加 :port 区分;用户为某端口单独设备注后自然不再追加。
func TestDeviceViewsDisambiguateDuplicateNames(t *testing.T) {
	aliases := map[string]string{
		"203.0.113.10:7003": "VPS-Dev",
		"203.0.113.10:8004": "VPS-Dev",
	}
	cfg := config.Default()
	cfg.HostsAlias = aliases
	cfgMgr := config.NewManager(cfg, "")
	mgr := New(events.New(), connections.New("C:/fake/ssh.exe", 30, 3), cfgMgr)
	mgr.SetDevices([]hosts.Device{
		{Host: "203.0.113.10", Port: 7003, Source: "known_hosts"},
		{Host: "203.0.113.10", Port: 8004, Source: "known_hosts"},
	})

	views, _ := mgr.DeviceViews()
	a, b := findView(views, "203.0.113.10:7003"), findView(views, "203.0.113.10:8004")
	if a == nil || b == nil {
		t.Fatal("两台设备都应出现在视图")
	}
	if a.Name != "VPS-Dev:7003" || b.Name != "VPS-Dev:8004" {
		t.Errorf("同名重复应追加端口: %q / %q", a.Name, b.Name)
	}

	_ = cfgMgr.Update(func(s *config.Snapshot) error {
		s.HostsAlias["203.0.113.10:8004"] = "VPS-Alt"
		return nil
	})
	views, _ = mgr.DeviceViews()
	a, b = findView(views, "203.0.113.10:7003"), findView(views, "203.0.113.10:8004")
	if a.Name != "VPS-Dev" || b.Name != "VPS-Alt" {
		t.Errorf("改名后不再重复,不应追加端口: %q / %q", a.Name, b.Name)
	}
}

// 列表权重:异常 > 重试 > 建立中 > 进行中 > 空闲 > 已停止,间隔取值便于插入新状态。
func TestStateWeightOrder(t *testing.T) {
	cases := []struct {
		v    DeviceView
		want int
	}{
		{DeviceView{State: "failed"}, 1},
		{DeviceView{State: "retrying"}, 10},
		{DeviceView{State: "stopped", Establishing: true}, 15},
		{DeviceView{State: "in-use"}, 20},
		{DeviceView{State: "idle"}, 30},
		{DeviceView{State: "stopped", properStopped: true}, 31},
		{DeviceView{State: "stopped"}, 40},
		{DeviceView{State: "unknown"}, 50},
	}
	prev := -1
	for _, c := range cases {
		if got := stateWeight(&c.v); got != c.want {
			t.Errorf("stateWeight(%+v)=%d, 期望 %d", c.v, got, c.want)
		} else if got <= prev {
			t.Errorf("权重未严格递增: %d 后是 %d", prev, got)
		}
		prev = c.want
	}
}

// 曾正常停止的设备在 stopped 档内排到从未使用之前,不受 ID 字典序影响。
func TestMarkProperStopWeightSort(t *testing.T) {
	f := newFixture(t)
	key := "192.168.3.2:9901" // 字典序大于 10.0.0.5:22
	f.mgr.MarkProperStop(key)

	views, _ := f.mgr.DeviceViews()
	if len(views) != 2 || views[0].ID != key || views[1].ID != "10.0.0.5:22" {
		t.Fatalf("曾正常停止的设备应排在未使用设备之前, 得 %v", views)
	}
	if !views[0].properStopped || views[1].properStopped {
		t.Errorf("打标未正确填入视图: %+v / %+v", views[0], views[1])
	}
}

// 转发端点不进视图与计数;活跃项即使 ID 字典序靠后也排在停止项之前。
func TestDeviceViewsFilterAndWeightSort(t *testing.T) {
	pr := &queueProber{}
	pool := connections.New("C:/fake/ssh.exe", 30, 3,
		connections.WithLauncher(&stubLauncher{}), connections.WithProber(pr.probe))
	mgr := New(events.New(), pool, nil)
	mgr.SetDevices([]hosts.Device{
		{Host: "10.0.0.9", Port: 22, Source: "known_hosts"},
		{Host: "127.0.0.1", Port: 12223, Source: "known_hosts", Transient: true},
		{Host: "192.168.3.2", Port: 9901, Source: "known_hosts"},
	})
	pr.push(nil)
	if _, err := pool.Ensure(connections.Dev{Host: "192.168.3.2", SSHPort: 9901}, channels.Task{}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	waitPoolState(t, pool, "192.168.3.2:9901", "active")

	views, counts := mgr.DeviceViews()
	if len(views) != 2 {
		t.Fatalf("转发端点应被过滤, 得 %v", views)
	}
	if views[0].ID != "192.168.3.2:9901" || views[1].ID != "10.0.0.9:22" {
		t.Fatalf("活跃项应优先于停止项, 得 %s / %s", views[0].ID, views[1].ID)
	}
	if counts["in-use"] != 1 || counts["stopped"] != 1 || counts["failed"] != 0 {
		t.Errorf("计数不符: %+v", counts)
	}
}
