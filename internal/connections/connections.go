// Package connections 实现 D3 容量模型的连接池与 Host Actor(req §13.2/§2.4a):
// 单主机 ≤2 条 SSH 传输连接 × 每连接 5 个静态转发槽(ADR-0006);
// Host 状态的串行化以互斥锁实现——全部变更收敛到 Pool 方法内(ADR-0007);
// 失败重试 2 次,节拍复用 30s 心跳(ADR-0008);错误码见 internal/ssh。
//
// 事件纪律:锁内完成槽位/端口分配、ssh 进程启动与状态变更并收集事件,解锁后统一回调
// (回调可能反过来读池,避免死锁);D5 日志口径由 api.LogBridge 交 logging.Sink 落地(本包只发事件)。
package connections

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"sshlive/internal/channels"
	"sshlive/internal/session"
	"sshlive/internal/ssh"
)

// 容量与节奏常量(D3/ADR-0008)。
const (
	SlotsPerConnection    = 5
	MaxConnectionsPerHost = 2
	MaxAttempts           = 3 // 初试 + 2 次重试
	ProbeTimeout          = 12 * time.Second
)

// ConnState 是连接级状态;设备级五状态由快照状态推导(见 DeviceSnapshot)。
type ConnState string

const (
	ConnLaunching ConnState = "launching" // 建立中(设备显示为已停止+「连接建立中…」)
	ConnActive    ConnState = "active"
	ConnRetrying  ConnState = "retrying"
	ConnDead      ConnState = "dead" // 重试 2 次失败/主动放弃;记录保留至重建或设备重建
)

// Proc 是一条 ssh 子进程的抽象(测试注入 fake 实现)。
type Proc interface {
	PID() int
	Done() <-chan struct{} // 进程退出时关闭
	ExitErr() error        // Done 后有效
	Stderr() string        // Done 后有效
	Kill() error
}

// Launcher 启动 ssh 子进程(测试注入 fake 实现)。
type Launcher interface {
	Launch(bin string, args []string) (Proc, error)
}

// ExecLauncher 是 Launcher 的 os/exec 实现(每连接一进程)。
type ExecLauncher struct{ Bin string }

func (l ExecLauncher) Launch(bin string, args []string) (Proc, error) {
	cmd := exec.Command(bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execProc{cmd: cmd, pid: cmd.Process.Pid, done: make(chan struct{}), stderr: &stderr}
	go func() {
		p.exitErr = cmd.Wait()
		p.stderrText = stderr.String()
		close(p.done)
	}()
	return p, nil
}

type execProc struct {
	cmd        *exec.Cmd
	pid        int
	done       chan struct{}
	exitErr    error
	stderr     *bytes.Buffer
	stderrText string
}

func (p *execProc) PID() int              { return p.pid }
func (p *execProc) Done() <-chan struct{} { return p.done }
func (p *execProc) ExitErr() error        { return p.exitErr }
func (p *execProc) Stderr() string {
	if p.stderrText != "" {
		return p.stderrText
	}
	return p.stderr.String()
}
func (p *execProc) Kill() error { return p.cmd.Process.Kill() }

// Event 是池内状态迁移事件;api.LogBridge 按 D5 映射到 logging.Record 并交 logging.Sink:
// attempt_failed/dead → error+failed;retry → warning+retrying;
// active(仅状态切换) → info+idle;channel_released → info+idle;
// task_registered 不落日志(ADR-0069),仅作事件驱动设备状态;dropped → info+stopped。
type Event struct {
	Type         string
	DeviceKey    string
	ConnID       string
	ChannelID    int64
	Code         string
	Message      string         // 英文原文(由英文模板 + Args 渲染)
	Args         map[string]any // 与 i18n 模板共享的插值参数
	LogEventType string         // 覆盖 recordOf 默认映射的 i18n key(可选)
}

// 事件类型常量。
const (
	EvAttemptFailed   = "attempt_failed"
	EvRetry           = "retry"
	EvDead            = "dead"
	EvActive          = "active"
	EvTaskRegistered  = "task_registered"
	EvDropped         = "dropped"
	EvChannelReleased = "channel_released" // 单通道显式释放(清槽、保留连接)
)

// ErrLimitReached 主机满载(D3:2 连接 × 5 槽全占用)。
var ErrLimitReached = errors.New("目前禁止/无可用连接 请稍后重试")

// Dev 是 ensure 的目标设备信息(来自 hosts.Discover 的合并结果)。
type Dev struct {
	Host    string
	SSHPort int
}

// connection 是一条 SSH 传输连接 + 5 个槽位的运行记录。
// 死连接记录保留(供设备异常终止状态与错误展示),直到重建或设备重建(Q3.3)。
type connection struct {
	id            string
	deviceKey     string
	host          string
	sshPort       int
	localPorts    [SlotsPerConnection]int
	state         ConnState
	retries       int // 已失败尝试次数;active 成功后清零
	lastCode      string
	lastMsg       string // 英文原文
	lastEventType string // i18n 模板 key(设备错误摘要用)
	lastArgs      map[string]any
	proc          Proc
	killed        bool // 主动 Kill 标记:watcher 据此忽略进程退出事件
	slots         [SlotsPerConnection]int64
	activeSince   time.Time // 最近一次进入 active 的时刻(§2.1「已连接」锚点)
	lastHealthy   time.Time // 最近一次探活成功时刻(§2.1「最近心跳」)
}

// hostPool 是一台主机的全部连接记录(Actor 语义载体,ADR-0007)。
type hostPool struct {
	deviceKey string
	host      string
	sshPort   int
	conns     []*connection
}

// Pool 管理全部主机的连接与通道。
type Pool struct {
	mu            sync.Mutex
	sshBin        string
	aliveInterval int
	aliveCountMax int
	launcher      Launcher
	prober        func(endpoint string, timeout time.Duration, alive func() bool) (string, error)
	emit          func(Event)
	hosts         map[string]*hostPool
	channels      map[int64]*channels.Channel
	matches       map[session.Key]int64 // 会话级复用索引 → channel ID(仅内存)
	// nextConnGen 是 Pool 级单调递增世代号(CQ-08):StopDevice 删除 hostPool 后
	// 旧 watcher/probe 不能因世代号归零而命中新连接(即这里递增的 nextConnGen)。
	nextConnGen uint64
}

// Option 是 Pool 的构造选项。
type Option func(*Pool)

// WithLauncher 注入进程启动器(测试用)。
func WithLauncher(l Launcher) Option { return func(p *Pool) { p.launcher = l } }

// WithProber 注入探活函数(测试用);默认 ssh.BannerProbe。
func WithProber(f func(endpoint string, timeout time.Duration, alive func() bool) (string, error)) Option {
	return func(p *Pool) { p.prober = f }
}

// WithEmitter 注入事件回调(锁外触发);默认丢弃。
func WithEmitter(f func(Event)) Option { return func(p *Pool) { p.emit = f } }

// New 创建连接池。
func New(sshBin string, aliveInterval, aliveCountMax int, opts ...Option) *Pool {
	p := &Pool{
		sshBin:        sshBin,
		aliveInterval: aliveInterval,
		aliveCountMax: aliveCountMax,
		launcher:      ExecLauncher{Bin: sshBin},
		prober:        ssh.BannerProbe,
		emit:          func(Event) {},
		hosts:         map[string]*hostPool{},
		channels:      map[int64]*channels.Channel{},
		matches:       map[session.Key]int64{},
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Ensure 为设备申请一个逻辑转发槽(§13.5 幂等语义;D3 分配顺序):
// ① 活跃连接空闲槽(Pack-first 优先)→ ② 建立中/重试中连接的空闲槽(RESERVED,
// 健康确认后转 running)→ ③ 连接数 <2 时新建连接 → ④ 满载 E_LIMIT_REACHED。
// 设备存在死连接时先清除记录,按「全新连接」处理(Q3.3)。
func (p *Pool) Ensure(dev Dev, task channels.Task) (channels.Channel, error) {
	key := session.DeviceKey(dev.Host, dev.SSHPort)

	p.mu.Lock()
	hp := p.hosts[key]
	if hp == nil {
		hp = &hostPool{deviceKey: key, host: dev.Host, sshPort: dev.SSHPort}
		p.hosts[key] = hp
	}
	// Q3.3:死连接不留任——ensure 即全新连接
	var dead []*connection
	for _, c := range hp.conns {
		if c.state == ConnDead {
			dead = append(dead, c)
		}
	}
	for _, c := range dead {
		p.removeConnLocked(hp, c)
	}

	// 会话级复用:非空 session_id 命中有效通道时直接返回既有 channel(不占新槽、不发
	// task_registered)。命中项失效则清索引,继续走原来的 ①–④ 分配路径。
	if mk, ok := session.KeyOf(key, task.SessionID); ok {
		if id := p.matches[mk]; id != 0 {
			if ch := p.channels[id]; ch != nil && ch.DeviceKey == key {
				if c := p.connLocked(ch.ConnID); c != nil && c.state != ConnDead && !c.killed && c.slots[ch.SlotIdx] == id {
					p.mu.Unlock()
					return *ch, nil
				}
			}
			delete(p.matches, mk)
		}
	}

	// ①②③ Pack-first:先填满已有连接
	var events []Event
	for _, c := range hp.conns {
		if c.state == ConnDead {
			continue
		}
		idx := freeSlot(c)
		if idx < 0 {
			continue
		}
		ch := p.claimLocked(hp, c, idx, task)
		events = append(events, p.registeredEvent(ch))
		p.mu.Unlock()
		p.emitEvents(events)
		return ch, nil
	}

	// ④ 新建连接(RESERVED 语义:槽位随连接创建即登记,健康确认后通道转 running)
	if len(liveConns(hp)) >= MaxConnectionsPerHost {
		p.mu.Unlock()
		return channels.Channel{}, ErrLimitReached
	}
	c, err := p.newConnLocked(hp, &events)
	if err != nil {
		p.mu.Unlock()
		p.emitEvents(events)
		return channels.Channel{}, err
	}
	ch := p.claimLocked(hp, c, 0, task)
	events = append(events, p.registeredEvent(ch))
	p.mu.Unlock()
	p.emitEvents(events)
	return ch, nil
}

// WaitChannelReady 等待通道所属连接进入 ConnActive(ADR-0052)。
// 只观察后台 probe 的状态翻转,不额外发探测包;warm 通道立即返回。
// retrying/dead/通道消失即返回明确错误——不跟随 3×30s 重试链路,那是连接状态机的职责。
func (p *Pool) WaitChannelReady(ctx context.Context, channelID int64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.mu.Lock()
		ch := p.channels[channelID]
		var state ConnState
		var code, msg string
		connMissing := false
		if ch != nil {
			if c := p.connLocked(ch.ConnID); c != nil {
				state, code, msg = c.state, c.lastCode, c.lastMsg
			} else {
				connMissing = true
			}
		}
		p.mu.Unlock()

		if ch == nil {
			return fmt.Errorf("通道 %d 已释放", channelID)
		}
		if connMissing {
			return fmt.Errorf("通道 %d 所属连接已不存在", channelID)
		}
		if state == ConnActive {
			return nil
		}
		if state == ConnRetrying || state == ConnDead {
			if code != "" {
				return fmt.Errorf("连接异常终止(%s: %s)", code, msg)
			}
			return fmt.Errorf("连接处于 %s 状态", state)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待通道 %d 就绪超时(%s)", channelID, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// StartDevice 为设备建立空闲连接(§4.2 start/重新连接,ADR-0015):
// 无任务占用、不占槽位——设备健康后显示空闲中;已 launching/active/retrying 时幂等
// 返回(连接已在建立/健康/重试流程中);设备无连接或仅有死记录时新建(Q3.3)。
// 健康后,后续 Ensure 将 Pack-first 复用其空闲槽位(D3 分配序)。
func (p *Pool) StartDevice(dev Dev) error {
	key := session.DeviceKey(dev.Host, dev.SSHPort)

	p.mu.Lock()
	hp := p.hosts[key]
	if hp == nil {
		hp = &hostPool{deviceKey: key, host: dev.Host, sshPort: dev.SSHPort}
		p.hosts[key] = hp
	}
	for _, c := range hp.conns {
		if c.state == ConnLaunching || c.state == ConnActive || c.state == ConnRetrying {
			p.mu.Unlock()
			return nil // 幂等:连接已在建立/健康/重试流程中
		}
	}
	// Q3.3:启动/重新连接=全新连接,先清死记录(上次错误与重试计数随之消失)
	var dead []*connection
	for _, c := range hp.conns {
		if c.state == ConnDead {
			dead = append(dead, c)
		}
	}
	for _, c := range dead {
		p.removeConnLocked(hp, c)
	}
	var events []Event
	_, err := p.newConnLocked(hp, &events)
	p.mu.Unlock()
	p.emitEvents(events)
	return err
}

// Release 释放一个通道:槽位空闲、连接保留供复用(D3 释放策略)。
// 通道不存在返回 false;成功时锁外发 channel_released 事件(重复释放不发)。
func (p *Pool) Release(channelID int64) bool {
	p.mu.Lock()
	ch, ok := p.channels[channelID]
	if !ok {
		p.mu.Unlock()
		return false
	}
	delete(p.channels, channelID)
	p.deleteMatchLocked(channelID)
	hp := p.hosts[ch.DeviceKey]
	if hp != nil {
		for _, c := range hp.conns {
			if c.id == ch.ConnID && c.slots[ch.SlotIdx] == channelID {
				c.slots[ch.SlotIdx] = 0
			}
		}
	}
	ev := Event{Type: EvChannelReleased, DeviceKey: ch.DeviceKey, ConnID: ch.ConnID,
		ChannelID: channelID, Message: "Channel released"}
	p.mu.Unlock()
	p.emitEvents([]Event{ev})
	return true
}

// HasChannels 报告是否仍有通道占用(空闲退出判定用;req §13.6)。
func (p *Pool) HasChannels() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.channels) > 0
}

// deleteMatchLocked 删除指向 channelID 的会话复用索引(要求持有 p.mu)。
func (p *Pool) deleteMatchLocked(channelID int64) {
	for k, id := range p.matches {
		if id == channelID {
			delete(p.matches, k)
		}
	}
}

// StopDevice 停止一台设备的全部连接(Q5.1/D6):
// 活跃/建立中连接 → 终止并移除,发 dropped(已停止语义);
// 重试中连接 → 放弃剩余重试,保留 dead 记录(设备停在异常终止),发 dead;
// 死连接记录保留(设备异常终止态可见),直到下次 ensure 重建(Q3.3)。
// 返回设备停止后的终态:"stopped" 或 "failed"。
func (p *Pool) StopDevice(deviceKey string) string {
	p.mu.Lock()
	var events []Event
	final := "stopped"
	hp := p.hosts[deviceKey]
	if hp != nil {
		var remaining []*connection
		for _, c := range hp.conns {
			c.killed = true
			if c.proc != nil {
				_ = c.proc.Kill()
			}
			p.dropChannelsLocked(c)
			switch c.state {
			case ConnRetrying:
				// D6:放弃剩余重试 → 异常终止(不进入已停止);保留 dead 记录
				c.state = ConnDead
				final = "failed"
				remaining = append(remaining, c)
				events = append(events, Event{Type: EvDead, DeviceKey: deviceKey,
					ConnID: c.id, Code: c.lastCode, Message: "Remaining retries abandoned",
					LogEventType: "retry_abandoned"})
			case ConnDead:
				final = "failed"
				remaining = append(remaining, c)
			default:
				events = append(events, Event{Type: EvDropped, DeviceKey: deviceKey,
					ConnID: c.id, Message: "Device stopped by request"})
			}
		}
		if len(remaining) == 0 {
			delete(p.hosts, deviceKey) // 全部干净移除 → 设备回到「已停止」(none)
		} else {
			hp.conns = remaining
		}
	}
	p.mu.Unlock()
	p.emitEvents(events)
	return final
}

// Tick 是 Scheduler 的 30s 节拍入口(ADR-0008):
// 对每条 launching/active 连接做 banner 健康探测(Q1.4);
// 对每条 retrying 连接发起下一次重试尝试(初试+重试共 3 次,MaxAttempts)。
func (p *Pool) Tick() {
	p.mu.Lock()
	var probes []*connection
	var retried []*connection
	for _, hp := range p.hosts {
		for _, c := range hp.conns {
			switch c.state {
			case ConnLaunching, ConnActive:
				probes = append(probes, c)
			case ConnRetrying:
				retried = append(retried, c)
			}
		}
	}
	// 重试尝试:先回到 launching 再启动(与初试同一路径)
	for _, c := range retried {
		p.startAttemptLocked(c, nil)
	}
	p.mu.Unlock()

	// 探活并发执行(不持锁;结果经 handleProbe 回来)
	for _, c := range probes {
		cProbe := c
		endpoint := fmt.Sprintf("127.0.0.1:%d", cProbe.localPorts[0])
		alive := func() bool { return p.connAlive(cProbe.id) }
		go func() {
			_, perr := p.prober(endpoint, ProbeTimeout, alive)
			p.handleProbe(cProbe.id, perr)
		}()
	}
}

// Snapshot 返回设备快照(M8 合并 hosts.Discover 的发现集后即 /api/devices 数据源)。
// 仅覆盖池内有连接记录的设备;从未启动的设备由上层以「已停止」状态补齐。
type DeviceSnapshot struct {
	DeviceKey        string
	State            string // none/launching/active/retrying/dead(连接级推导,优先级见 deviceStateLocked)
	Connections      int    // 非 dead 连接数
	Channels         int    // 占用槽位数(=通道数)
	Tasks            []channels.Channel
	LastErrCode      string
	LastErrMsg       string // 英文原文
	LastErrEventType string // i18n 模板 key
	LastErrArgs      map[string]any
	ActiveSince      time.Time // 最早一条 active 连接的建立时刻;无 active 连接为零值
	LastHeartbeat    time.Time // 全部连接中最近一次探活成功;从未成功为零值
}

func (p *Pool) Snapshot(deviceKey string) (DeviceSnapshot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotLocked(deviceKey)
}

// AllSnapshots 返回全部有连接记录的设备快照。
func (p *Pool) AllSnapshots() []DeviceSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	keys := make([]string, 0, len(p.hosts))
	for k := range p.hosts {
		keys = append(keys, k)
	}
	out := make([]DeviceSnapshot, 0, len(keys))
	for _, k := range keys {
		snap, _ := p.snapshotLocked(k)
		out = append(out, snap)
	}
	return out
}

// ---- 内部:以下方法均要求持有 p.mu ----

func (p *Pool) snapshotLocked(deviceKey string) (DeviceSnapshot, bool) {
	hp := p.hosts[deviceKey]
	if hp == nil {
		return DeviceSnapshot{DeviceKey: deviceKey, State: "none"}, false
	}
	snap := DeviceSnapshot{DeviceKey: deviceKey, State: "none"}
	for _, c := range hp.conns {
		if c.state != ConnDead {
			snap.Connections++
		}
		if (c.state == ConnDead || c.state == ConnRetrying) && snap.LastErrCode == "" {
			// 重试中/异常终止都带最近错误(§2.1 摘要行);同主机多条时取先创建的
			snap.LastErrCode, snap.LastErrMsg = c.lastCode, c.lastMsg
			snap.LastErrEventType, snap.LastErrArgs = c.lastEventType, c.lastArgs
		}
		if c.state == ConnActive && !c.activeSince.IsZero() &&
			(snap.ActiveSince.IsZero() || c.activeSince.Before(snap.ActiveSince)) {
			snap.ActiveSince = c.activeSince
		}
		if c.lastHealthy.After(snap.LastHeartbeat) {
			snap.LastHeartbeat = c.lastHealthy
		}
		for _, cid := range c.slots {
			if cid == 0 {
				continue
			}
			snap.Channels++
			if ch, ok := p.channels[cid]; ok {
				snap.Tasks = append(snap.Tasks, *ch)
			}
		}
	}
	snap.State = deviceStateLocked(hp)
	return snap, true
}

// deviceStateLocked 推导设备状态(§2.1):重试中优先于活跃展示?不——
// 活跃说明已有健康连接,重试中的是另一条;推导顺序:active > retrying > launching > dead。
// (同主机两条连接,一条活跃一条重试:设备可用,展示活跃;重试条目在摘要中独立可见。)
func deviceStateLocked(hp *hostPool) string {
	states := map[ConnState]bool{}
	for _, c := range hp.conns {
		states[c.state] = true
	}
	switch {
	case states[ConnActive]:
		return "active"
	case states[ConnRetrying]:
		return "retrying"
	case states[ConnLaunching]:
		return "launching"
	case states[ConnDead]:
		return "dead"
	}
	return "none"
}

func (p *Pool) snapshotChLocked(c *connection) channels.State {
	if c.state == ConnActive {
		return channels.StateRunning
	}
	return channels.StateLaunching
}

func freeSlot(c *connection) int {
	for i, cid := range c.slots {
		if cid == 0 {
			return i
		}
	}
	return -1
}

func liveConns(hp *hostPool) []*connection {
	var out []*connection
	for _, c := range hp.conns {
		if c.state != ConnDead {
			out = append(out, c)
		}
	}
	return out
}

func (p *Pool) claimLocked(hp *hostPool, c *connection, idx int, task channels.Task) channels.Channel {
	ch := channels.Channel{
		ID:        channels.NextID(),
		DeviceKey: hp.deviceKey,
		ConnID:    c.id,
		SlotIdx:   idx,
		LocalPort: c.localPorts[idx],
		Task:      task,
		State:     p.snapshotChLocked(c),
		Since:     time.Now(),
	}
	c.slots[idx] = ch.ID
	p.channels[ch.ID] = &ch
	if mk, ok := session.KeyOf(hp.deviceKey, task.SessionID); ok {
		p.matches[mk] = ch.ID
	}
	return ch
}

func (p *Pool) registeredEvent(ch channels.Channel) Event {
	label := ch.Task.Label()
	return Event{Type: EvTaskRegistered, DeviceKey: ch.DeviceKey, ConnID: ch.ConnID,
		ChannelID: ch.ID, Message: "Task registered: " + label, Args: map[string]any{"task": label}}
}

// newConnLocked 创建连接记录并发起第 1 次尝试(启动 + 异步探活)。
func (p *Pool) newConnLocked(hp *hostPool, events *[]Event) (*connection, error) {
	// CQ-08:Pool 级单调世代号,删除 hostPool 也不复用旧 id(旧 watcher/probe 不会命中新连接)。
	p.nextConnGen++
	c := &connection{
		id:        fmt.Sprintf("%s#%d", hp.deviceKey, p.nextConnGen),
		deviceKey: hp.deviceKey,
		host:      hp.host,
		sshPort:   hp.sshPort,
		state:     ConnLaunching,
	}
	for i := 0; i < SlotsPerConnection; i++ {
		port, err := ssh.FreePort()
		if err != nil {
			return nil, fmt.Errorf("分配本地转发端口: %w", err)
		}
		c.localPorts[i] = port
	}
	hp.conns = append(hp.conns, c)
	p.startAttemptLocked(c, events)
	return c, nil
}

// startAttemptLocked 发起一次连接尝试(初试或重试):启动 ssh 进程;
// 启动失败计一次尝试失败;成功则挂 watcher 并异步探活(ADR-0006/0008)。
func (p *Pool) startAttemptLocked(c *connection, events *[]Event) {
	c.killed = false // 新尝试的新进程:上一代的主动 Kill 标记不再适用
	fwds := make([]ssh.Forward, SlotsPerConnection)
	for i, lp := range c.localPorts {
		fwds[i] = ssh.Forward{LocalPort: lp, RemotePort: c.sshPort}
	}
	args := ssh.ConnectionArgs(c.host, c.sshPort, fwds, p.aliveInterval, p.aliveCountMax)
	proc, err := p.launcher.Launch(p.sshBin, args)
	if err != nil {
		p.failAttemptLocked(c, "E_LAUNCH_FAILED", err.Error(), events)
		return
	}
	c.proc = proc
	c.state = ConnLaunching
	go p.watchProc(c.id, proc)
	go p.probeConn(c.id)
}

// watchProc 等待进程退出(非主动 Kill 时计一次尝试失败)。
func (p *Pool) watchProc(connID string, proc Proc) {
	<-proc.Done()
	p.handleProcExit(connID, proc)
}

func (p *Pool) probeConn(connID string) {
	p.mu.Lock()
	c := p.connLocked(connID)
	var endpoint string
	if c != nil {
		endpoint = fmt.Sprintf("127.0.0.1:%d", c.localPorts[0])
	}
	p.mu.Unlock()
	if c == nil {
		return
	}
	alive := func() bool { return p.connAlive(connID) }
	_, err := p.prober(endpoint, ProbeTimeout, alive)
	p.handleProbe(connID, err)
}

// handleProbe 处理异步探活结果(成功 → active;失败 → 计一次尝试失败)。
func (p *Pool) handleProbe(connID string, perr error) {
	p.mu.Lock()
	var events []Event
	c := p.connLocked(connID)
	if c == nil || c.state == ConnDead || c.killed {
		p.mu.Unlock()
		return
	}
	if perr == nil {
		now := time.Now()
		wasActive := c.state == ConnActive // ADR-0069:30s 复确认不产生日志/快照,仅状态切换才 emit
		if !wasActive {
			c.activeSince = now // 首次转健康或重试恢复:重置已连接锚点
		}
		c.state = ConnActive
		c.lastHealthy = now
		c.retries = 0
		c.lastCode, c.lastMsg, c.lastEventType, c.lastArgs = "", "", "", nil
		p.setChannelsStateLocked(c, channels.StateRunning)
		if !wasActive {
			events = append(events, Event{Type: EvActive, DeviceKey: c.deviceKey, ConnID: c.id})
		}
	} else {
		p.failAttemptLocked(c, classifyErr(perr), perr.Error(), &events)
	}
	p.mu.Unlock()
	p.emitEvents(events)
}

// handleProcExit 处理进程退出:主动 Kill(killed)忽略;否则计一次尝试失败。
func (p *Pool) handleProcExit(connID string, proc Proc) {
	p.mu.Lock()
	var events []Event
	c := p.connLocked(connID)
	if c == nil || c.killed || c.state == ConnDead {
		p.mu.Unlock()
		return
	}
	p.failAttemptLocked(c, ssh.Classify(proc.Stderr()), proc.Stderr(), &events)
	p.mu.Unlock()
	p.emitEvents(events)
}

// failAttemptLocked 计一次尝试失败(D5 口径):
// 尝试失败 <3 次 → 重试中(记 error+warning);达到 3 次(初试+2 重试)→ dead,
// 通道全部移除(D16 任务清空),死连接记录保留。
func (p *Pool) failAttemptLocked(c *connection, code, msg string, events *[]Event) {
	c.retries++
	c.lastCode = code
	c.lastEventType, c.lastArgs = "attempt_failed", map[string]any{"err": msg}
	c.lastMsg = "Connection attempt failed: " + msg
	if c.proc != nil && c.state != ConnDead {
		_ = c.proc.Kill()
		c.proc = nil
		c.killed = true // watcher 忽略这次主动退出
	}
	if events != nil {
		*events = append(*events, Event{Type: EvAttemptFailed, DeviceKey: c.deviceKey,
			ConnID: c.id, Code: code, Message: c.lastMsg, Args: c.lastArgs})
	}
	if c.retries >= MaxAttempts {
		c.state = ConnDead
		p.dropChannelsLocked(c)
		c.lastEventType, c.lastArgs = "dead", map[string]any{"err": msg}
		c.lastMsg = "Connection dead: " + msg
		if events != nil {
			*events = append(*events, Event{Type: EvDead, DeviceKey: c.deviceKey,
				ConnID: c.id, Code: code, Message: c.lastMsg, Args: c.lastArgs})
		}
		return
	}
	c.state = ConnRetrying
	if events != nil {
		*events = append(*events, Event{Type: EvRetry, DeviceKey: c.deviceKey,
			ConnID: c.id, Code: code,
			Message: fmt.Sprintf("Attempt %d failed, waiting for retry (interval 30s)", c.retries),
			Args:    map[string]any{"attempt": c.retries}})
	}
}

// removeConnLocked 从主机记录中移除一条连接(含其通道)。
func (p *Pool) removeConnLocked(hp *hostPool, c *connection) {
	p.dropChannelsLocked(c)
	for i, cc := range hp.conns {
		if cc == c {
			hp.conns = append(hp.conns[:i], hp.conns[i+1:]...)
			break
		}
	}
}

// dropChannelsLocked 移除连接上的全部通道(槽位清零)。
func (p *Pool) dropChannelsLocked(c *connection) {
	for i, cid := range c.slots {
		if cid != 0 {
			delete(p.channels, cid)
			p.deleteMatchLocked(cid)
			c.slots[i] = 0
		}
	}
}

func (p *Pool) setChannelsStateLocked(c *connection, st channels.State) {
	for _, cid := range c.slots {
		if cid != 0 {
			if ch, ok := p.channels[cid]; ok {
				ch.State = st
			}
		}
	}
}

func (p *Pool) connLocked(connID string) *connection {
	for _, hp := range p.hosts {
		for _, c := range hp.conns {
			if c.id == connID {
				return c
			}
		}
	}
	return nil
}

// connAlive 供探活 alive 回调:进程退出/连接已死立即中止探测。
func (p *Pool) connAlive(connID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.connLocked(connID)
	if c == nil || c.killed || c.state == ConnDead {
		return false
	}
	return true
}

func (p *Pool) emitEvents(events []Event) {
	for _, ev := range events {
		p.emit(ev)
	}
}

// classifyErr 把探活错误归入稳定错误码(与 ssh.Classify 同语义;文本层判断)。
func classifyErr(err error) string {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	return ssh.Classify(msg)
}
