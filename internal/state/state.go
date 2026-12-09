// Package state 实现 req §13.8 的 state:Manager 生命周期状态机(§13.6,ADR-0012)
// 与设备视图聚合(ADR-0013)——发现主机 ∪ 连接池快照 ∪ 备注,合并为 §4.2 设备数组,
// 是 webui(/api/devices)、CLI(-s/-p)与 agent 的统一数据源。
// D16 定案:Manager 退出/重启不自动恢复,本包不做任何落盘,状态由运行时重建。
package state

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"sshlive/internal/config"
	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/hosts"
	"sshlive/internal/session"
)

// Lifecycle 是 Manager 生命周期状态(§13.6 状态机)。
type Lifecycle string

const (
	LifecycleStopped       Lifecycle = "STOPPED"
	LifecycleBootstrapping Lifecycle = "BOOTSTRAPPING"
	LifecycleInitializing  Lifecycle = "INITIALIZING"
	LifecycleReady         Lifecycle = "READY"
	LifecycleDegraded      Lifecycle = "DEGRADED" // SSH 后端不可用:查询可用,业务拒绝
	LifecycleIdle          Lifecycle = "IDLE"     // 全空闲倒计时中
	LifecycleStopping      Lifecycle = "STOPPING"
	LifecycleFailed        Lifecycle = "FAILED"
)

// allowedTransitions 合法迁移表(§13.6;未列出的迁移一律拒绝)。
var allowedTransitions = map[Lifecycle][]Lifecycle{
	LifecycleStopped:       {LifecycleBootstrapping},
	LifecycleBootstrapping: {LifecycleInitializing, LifecycleFailed},
	LifecycleInitializing:  {LifecycleReady, LifecycleDegraded, LifecycleFailed},
	LifecycleReady:         {LifecycleDegraded, LifecycleIdle, LifecycleStopping, LifecycleFailed},
	LifecycleDegraded:      {LifecycleReady, LifecycleIdle, LifecycleStopping, LifecycleFailed},
	LifecycleIdle:          {LifecycleReady, LifecycleStopping, LifecycleFailed},
	LifecycleStopping:      {LifecycleStopped, LifecycleFailed},
	LifecycleFailed:        {LifecycleStopping},
}

// DeviceView 是 §4.2 的设备数组元素(JSON 形状与 req 字段名一致)。
type DeviceView struct {
	ID            string     `json:"id"` // "ip:port"(sshd 端点,URL 编码后作路径段)
	Name          string     `json:"name"`
	Addr          string     `json:"addr"`
	State         string     `json:"state"`        // in-use/idle/retrying/failed/stopped(§2.1)
	Establishing  bool       `json:"establishing"` // launching 显示为已 stopped 色条+「连接建立中…」(§2.1)
	Tasks         []TaskView `json:"tasks"`
	Channels      UsedTotal  `json:"channels"`
	Connections   UsedTotal  `json:"connections"`
	LastHeartbeat string     `json:"last_heartbeat"` // RFC3339;从未探活成功为空串
	ConnectedFor  string     `json:"connected_for"`  // 已连接锚点 RFC3339(前端换算 HH:MM:SS);无 active 连接为空串
	Alias         string     `json:"alias"`
	Error         *ErrorView `json:"error,omitempty"`
	// properStopped 仅供 stopped 档内排序细分,由 DeviceViews 从 Manager 的进程内标记填入。
	// 不导出字段不参与 JSON,API 形状不变。
	properStopped bool
}

// TaskView 是 §4.3 的任务行。
type TaskView struct {
	AgentName string `json:"agent_name"`
	TaskName  string `json:"task_name"`
	SessionID string `json:"session_id"`
	Since     string `json:"since"` // RFC3339
}

// UsedTotal 的 total 为字符串(§4.2 原文 total:"10"/total:"2")。
type UsedTotal struct {
	Used  int    `json:"used"`
	Total string `json:"total"`
}

// ErrorView 是设备级最近错误(retrying/failed 设备);v0.1 摘要与原文同源
// (完整 stderr),截断由前端摘要行处理。
type ErrorView struct {
	Code      string         `json:"code"`
	Summary   string         `json:"summary"` // 英文原文
	Raw       string         `json:"raw"`
	EventType string         `json:"event_type,omitempty"` // i18n 模板 key
	Args      map[string]any `json:"args,omitempty"`
}

// Manager 持有生命周期状态并聚合设备视图(ADR-0012:互斥锁 + 显式转移表)。
type Manager struct {
	mu        sync.Mutex
	lifecycle Lifecycle
	startedAt time.Time
	devices   []hosts.Device // 启动时只读发现的结果(§13.4 步骤 12;v0.1 不做运行时重发现)

	pool        *connections.Pool
	cfg         *config.Manager // ADR-0071 ②:不可变快照源,取代返回活 map 的闭包
	bus         *events.Bus
	properStops map[string]bool // 曾正常停止的设备(device_key → true);进程内,不落盘(D16)
}

// New 创建状态管理器;起始态 STOPPED,Uptime 以构造时刻为锚。
// cfg 提供不可变配置快照;DeviceViews 无锁读取快照中的备注表,消除 SEC-01 并发 fatal。
func New(bus *events.Bus, pool *connections.Pool, cfg *config.Manager) *Manager {
	return &Manager{
		lifecycle:   LifecycleStopped,
		startedAt:   time.Now(),
		pool:        pool,
		cfg:         cfg,
		bus:         bus,
		properStops: make(map[string]bool),
	}
}

// SetDevices 注入发现结果(启动期调用一次)。
func (m *Manager) SetDevices(devices []hosts.Device) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devices = devices
}

// MarkProperStop 记录设备曾正常停止,供 stopped 档内细分排序(权重 31)。
// 由组合根包装 connections.WithEmitter 在 EvDropped 时同步调用:必须在 SSE
// 拉全量快照之前写入,避免先按未标记权重(40)排一次、再重排的中间帧。
// 进程内状态,Manager 重启即丢失,与 D16 一致。
func (m *Manager) MarkProperStop(deviceKey string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.properStops == nil {
		m.properStops = make(map[string]bool)
	}
	m.properStops[deviceKey] = true
}

// Lifecycle 返回当前生命周期状态。
func (m *Manager) Lifecycle() Lifecycle {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lifecycle
}

// SetLifecycle 迁移生命周期状态:未在转移表中的迁移报错且不生效;
// 成功后发布 manager_state 事件到总线。
// 理想设计:该事件供 SSE/诊断消费。
// 实际实现:当前 SSE dispatch 不推送 manager_state(无 UI 落点),仅有总线订阅者可消费。
func (m *Manager) SetLifecycle(next Lifecycle) error {
	m.mu.Lock()
	allowed := false
	for _, cand := range allowedTransitions[m.lifecycle] {
		if cand == next {
			allowed = true
			break
		}
	}
	if !allowed {
		cur := m.lifecycle
		m.mu.Unlock()
		return fmt.Errorf("生命周期不允许 %s → %s 的迁移", cur, next)
	}
	m.lifecycle = next
	m.mu.Unlock()

	m.bus.Publish(events.TypeManagerState, "", string(next))
	return nil
}

// Uptime 返回进程运行时长(health/meta 接口用)。
func (m *Manager) Uptime() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Since(m.startedAt)
}

// DeviceViews 聚合设备视图(ADR-0013):发现集为骨架,池快照覆盖运行态;
// 池中存在但不在发现集的设备也纳入(防御 agent 直接 ensure 未发现主机)。
// known_hosts 中的本地转发端点残留被过滤,不进视图与计数;
// 返回按 (状态权重, id) 排序的视图数组与五状态计数(§2.1 全状态零值保留)。
func (m *Manager) DeviceViews() ([]DeviceView, map[string]int) {
	m.mu.Lock()
	devices := m.devices
	properStops := make(map[string]bool, len(m.properStops))
	for key, marked := range m.properStops {
		properStops[key] = marked
	}
	m.mu.Unlock()
	// ADR-0071 ②:读别名无锁,但读到的是不可变快照;写路径克隆后原子替换,
	// 因此这里遍历 map 永远不会与写入竞态(SEC-01)。
	aliasMap := map[string]string{}
	if m.cfg != nil {
		aliasMap = m.cfg.Snapshot().HostsAlias
	}
	snapshots := m.pool.AllSnapshots()

	byKey := make(map[string]*DeviceView)
	views := make([]*DeviceView, 0, len(devices)+len(snapshots))
	for _, dev := range devices {
		if dev.Transient {
			continue // known_hosts 中的本地转发端点残留,不进入展示视图
		}
		key := session.DeviceKey(dev.Host, dev.Port)
		v := &DeviceView{
			ID:            key,
			Name:          hosts.DisplayName(dev, aliasMap),
			Addr:          key,
			State:         "stopped",
			Alias:         aliasMap[key],
			Tasks:         []TaskView{}, // 空任务序列化为 [] 而非 null(前端 null.length 会崩)
			Channels:      UsedTotal{Total: "10"},
			Connections:   UsedTotal{Total: "2"},
			properStopped: properStops[key],
		}
		byKey[key] = v
		views = append(views, v)
	}
	for _, snap := range snapshots {
		if _, ok := byKey[snap.DeviceKey]; ok {
			continue
		}
		if hosts.IsLocalForwardEndpoint(snap.DeviceKey) {
			continue // agent 直接 ensure 回环转发口时同样不污染列表
		}
		v := &DeviceView{
			ID:            snap.DeviceKey,
			Name:          snap.DeviceKey,
			Addr:          snap.DeviceKey,
			State:         "stopped",
			Tasks:         []TaskView{},
			Channels:      UsedTotal{Total: "10"},
			Connections:   UsedTotal{Total: "2"},
			properStopped: properStops[snap.DeviceKey],
		}
		byKey[snap.DeviceKey] = v
		views = append(views, v)
	}
	for _, snap := range snapshots {
		applySnapshot(byKey[snap.DeviceKey], snap)
	}

	// 同名重复(典型:同 IP 不同端口共用备注)时展示名追加 :port 以区分(Q4.3 配套)。
	// 用户为某端口单独设备注后,该行名称不再与其它行重复,自然不再追加。
	nameCount := make(map[string]int, len(views))
	for _, v := range views {
		nameCount[v.Name]++
	}
	for _, v := range views {
		if nameCount[v.Name] > 1 {
			if i := strings.LastIndex(v.ID, ":"); i > 0 && i < len(v.ID)-1 {
				v.Name += v.ID[i:]
			}
		}
	}

	// 权重排序:异常优先浮顶,同权重按 ID 稳定排序。SSE 推全量快照,状态变化即时重排。
	sort.Slice(views, func(i, j int) bool {
		wi, wj := stateWeight(views[i]), stateWeight(views[j])
		if wi != wj {
			return wi < wj
		}
		return views[i].ID < views[j].ID
	})
	out := make([]DeviceView, len(views))
	for i, v := range views {
		out[i] = *v
	}
	counts := map[string]int{"in-use": 0, "idle": 0, "retrying": 0, "failed": 0, "stopped": 0}
	for _, v := range out {
		counts[v.State]++
	}
	return out, counts
}

// stateWeight 是列表排序权重(异常 > 重试 > 建立中 > 进行中 > 空闲 > 曾正常停止 > 已停止)。
// 间隔取值便于后续插入新状态而不重编号;switch 内联避免比较函数里做 map 查找。
// stopped 档内细分:曾正常停止=31(紧随空闲档),从未使用/发现即停止=40。
func stateWeight(v *DeviceView) int {
	if v.Establishing {
		return 15
	}
	switch v.State {
	case "failed":
		return 1
	case "retrying":
		return 10
	case "in-use":
		return 20
	case "idle":
		return 30
	case "stopped":
		if v.properStopped {
			return 31 // 曾正常使用后停止:稳定停在空闲档之后、未使用设备之前
		}
		return 40
	default:
		return 50
	}
}

// applySnapshot 把连接池快照映射进设备视图(§2.1 状态映射)。
func applySnapshot(v *DeviceView, snap connections.DeviceSnapshot) {
	switch snap.State {
	case "active":
		if len(snap.Tasks) > 0 {
			v.State = "in-use"
		} else {
			v.State = "idle"
		}
	case "retrying":
		v.State = "retrying"
	case "launching":
		v.State = "stopped"
		v.Establishing = true
	case "dead":
		v.State = "failed"
	default:
		v.State = "stopped"
	}
	v.Connections.Used = snap.Connections
	v.Channels.Used = snap.Channels
	if !snap.LastHeartbeat.IsZero() {
		v.LastHeartbeat = snap.LastHeartbeat.Format(time.RFC3339)
	}
	if !snap.ActiveSince.IsZero() {
		v.ConnectedFor = snap.ActiveSince.Format(time.RFC3339)
	}
	if len(snap.Tasks) > 0 {
		v.Tasks = make([]TaskView, 0, len(snap.Tasks))
		for _, ch := range snap.Tasks {
			v.Tasks = append(v.Tasks, TaskView{
				AgentName: ch.Task.AgentName,
				TaskName:  ch.Task.TaskName,
				SessionID: ch.Task.SessionID,
				Since:     ch.Since.Format(time.RFC3339),
			})
		}
	}
	if snap.LastErrCode != "" || snap.LastErrMsg != "" {
		v.Error = &ErrorView{Code: snap.LastErrCode, Summary: snap.LastErrMsg, Raw: snap.LastErrMsg,
			EventType: snap.LastErrEventType, Args: snap.LastErrArgs}
	}
}

// ExitSummary 计算 §4.9 退出页统计:
// activeConns=active 连接的设备数(in-use/idle);
// runningChannels=retrying+active 的连接进程总数(launching 未计入——尚未建立)。
func (m *Manager) ExitSummary() (activeConns, runningChannels int) {
	views, _ := m.DeviceViews()
	return SummaryOfViews(views)
}

// SummaryOfViews 是退出/面板统计的唯一口径(ADR-0071 ④/CQ-07):
// CLI renderPanel 与 /api/exit-summary 共用,不再各写一遍聚合。
func SummaryOfViews(views []DeviceView) (activeConns, runningChannels int) {
	for _, v := range views {
		switch v.State {
		case "in-use", "idle":
			activeConns++
			runningChannels += v.Connections.Used
		case "retrying":
			runningChannels += v.Connections.Used
		}
	}
	return activeConns, runningChannels
}
