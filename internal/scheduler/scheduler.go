// Package scheduler 实现 req §13.2 的 Scheduler:进程内统一节拍源(ADR-0011)。
//
// 每个 server-alive-interval 周期按固定顺序执行回调链:
//  1. 发布 heartbeat 事件(§4.6 SSE「heartbeat」消息的源头);
//  2. OnTick 回调——supervisor 注入 connections.Pool.Tick(),完成探活与重试(ADR-0008);
//  3. 空闲检查——连续空闲超过 idle-timeout(§13.6,ADR-0010)时触发一次 OnIdleExpired。
//
// 任何 Activity() 调用重置空闲倒计时(api 每个请求、SSE 活跃会话、conduit 申请/重连时调用);
// 理想设计:连接池每次变更也上报 Activity。
// 实际实现:connections.Pool 未注入 Activity 回调,续命仅来自上述入口及空闲回调发现活动通道。
// OnIdleExpired 只在每个空闲周期触发一次,触发后重新收到活动即重新武装。
package scheduler

import (
	"sync"
	"sync/atomic"
	"time"

	"sshlive/internal/events"
)

// Scheduler 是单一 goroutine 的节拍循环;并发安全(活动标记与回调字段受 mu 保护)。
type Scheduler struct {
	interval     time.Duration // 心跳周期(server-alive-interval)
	idleAfter    time.Duration // 空闲自动退出阈值(idle-timeout);<=0 表示禁用
	idleDisabled bool          // ADR-0041:idleAfter<=0 时禁用空闲检查(常驻)
	bus          *events.Bus

	onTick    func() // 心跳节拍回调(探活/重试)
	onIdleEnd func() // 空闲超时回调(触发 Manager 退出流程)

	mu         sync.Mutex
	lastActive time.Time // 最近一次活动时刻
	idleFired  bool      // 当前空闲周期是否已触发过回调

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	started  atomic.Bool
}

// New 构造调度器。interval 非法(≤0)回落 30s;idleAfter≤0 表示禁用空闲退出(ADR-0041 常驻)。
func New(interval, idleAfter time.Duration, bus *events.Bus) *Scheduler {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &Scheduler{
		interval:     interval,
		idleAfter:    idleAfter,
		idleDisabled: idleAfter <= 0,
		bus:          bus,
		lastActive:   time.Now(), // 启动即视为一次活动,给首个请求留满额空闲窗口
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
}

// SetOnTick 注册心跳节拍回调(探活/重试);必须在 Start 前调用。
func (s *Scheduler) SetOnTick(f func()) { s.onTick = f }

// SetOnIdleExpired 注册空闲超时回调(Manager 退出入口);必须在 Start 前调用。
func (s *Scheduler) SetOnIdleExpired(f func()) { s.onIdleEnd = f }

// Start 启动节拍循环。
func (s *Scheduler) Start() {
	s.started.Store(true)
	go s.loop()
}

// Stop 停止节拍循环并等待 goroutine 退出;幂等(未 Start 时仅登记停止,不等待)。
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	if s.started.Load() {
		<-s.done
	}
}

// Activity 上报一次活动:重置空闲倒计时;若空闲回调已触发过则重新武装
// (§13.6「新请求到达取消倒计时」)。是否真正取消退出由 supervisor 决策。
func (s *Scheduler) Activity() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActive = time.Now()
	s.idleFired = false
}

// IdleFor 报告当前连续空闲时长(诊断用)。
func (s *Scheduler) IdleFor() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.lastActive)
}

func (s *Scheduler) loop() {
	defer close(s.done)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.tick()
		}
	}
}

// tick 是一个心跳周期:发布 heartbeat 事件 → OnTick → 空闲检查(顺序固定,ADR-0011)。
func (s *Scheduler) tick() {
	now := time.Now()
	s.bus.Publish(events.TypeHeartbeat, "", now)
	if s.onTick != nil {
		s.onTick()
	}
	s.checkIdle(now)
}

func (s *Scheduler) checkIdle(now time.Time) {
	if s.idleDisabled { // ADR-0041:常驻模式,从不触发空闲退出
		return
	}
	s.mu.Lock()
	shouldFire := !s.idleFired && now.Sub(s.lastActive) >= s.idleAfter
	if shouldFire {
		s.idleFired = true
	}
	s.mu.Unlock()
	if shouldFire && s.onIdleEnd != nil {
		s.onIdleEnd() // 锁外回调,避免回调内 Activity() 死锁
	}
}
