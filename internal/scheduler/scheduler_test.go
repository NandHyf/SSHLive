package scheduler

import (
	"sync/atomic"
	"testing"
	"time"

	"sshlive/internal/events"
)

// 等待原子计数达到目标值;超时失败。
func waitFor(t *testing.T, name string, target int32, get func() int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if get() >= target {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待 %s 达到 %d 超时, 实际 %d", name, target, get())
}

// 心跳节拍:每周期发布一条 heartbeat 事件并调用 OnTick。
func TestTickPublishesHeartbeatAndCallsOnTick(t *testing.T) {
	bus := events.New()
	sub := bus.Subscribe(16)
	var ticks atomic.Int32

	s := New(30*time.Millisecond, time.Hour, bus)
	s.SetOnTick(func() { ticks.Add(1) })
	s.Start()
	defer s.Stop()

	waitFor(t, "OnTick 次数", 3, ticks.Load)

	// heartbeat 事件与 OnTick 同步出现,事件载荷为节拍时刻
	var beats int
	for ev := range sub.C() {
		if ev.Type != events.TypeHeartbeat {
			t.Fatalf("应只发布 heartbeat 事件, 得 %s", ev.Type)
		}
		if _, ok := ev.Data.(time.Time); !ok {
			t.Errorf("heartbeat 载荷应为 time.Time, 得 %T", ev.Data)
		}
		beats++
		if beats >= 3 {
			break
		}
	}
	if beats < 3 {
		t.Fatalf("heartbeat 事件应 ≥3 条, 得 %d", beats)
	}
}

// 持续活动期间空闲回调不触发;停止活动后一个空闲周期内触发恰好一次。
func TestActivityResetsIdleCountdown(t *testing.T) {
	bus := events.New()
	var fires atomic.Int32

	s := New(30*time.Millisecond, 150*time.Millisecond, bus)
	s.SetOnIdleExpired(func() { fires.Add(1) })
	s.Start()
	defer s.Stop()

	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		s.Activity()
		time.Sleep(30 * time.Millisecond)
	}
	if n := fires.Load(); n != 0 {
		t.Fatalf("持续活动期间不应触发空闲退出, 得 %d 次", n)
	}

	waitFor(t, "空闲退出触发", 1, fires.Load)
	time.Sleep(120 * time.Millisecond) // 已触发过,无新活动不应重复触发
	if n := fires.Load(); n != 1 {
		t.Errorf("同一空闲周期应只触发一次, 得 %d", n)
	}
}

// 触发后重新 Activity() 会重新武装倒计时(§13.6 新请求取消倒计时)。
func TestActivityRearmsAfterFire(t *testing.T) {
	bus := events.New()
	var fires atomic.Int32

	s := New(20*time.Millisecond, 80*time.Millisecond, bus)
	s.SetOnIdleExpired(func() { fires.Add(1) })
	s.Start()
	defer s.Stop()

	waitFor(t, "第一次空闲触发", 1, fires.Load)
	s.Activity() // 模拟新请求到达
	waitFor(t, "重新武装后的第二次触发", 2, fires.Load)
}

// Stop 确定性地结束循环:此后 OnTick 不再被调用。
func TestStopEndsLoop(t *testing.T) {
	bus := events.New()
	var ticks atomic.Int32

	s := New(20*time.Millisecond, time.Hour, bus)
	s.SetOnTick(func() { ticks.Add(1) })
	s.Start()
	waitFor(t, "循环已运行", 2, ticks.Load)

	s.Stop()
	s.Stop() // 幂等

	stopped := ticks.Load()
	time.Sleep(100 * time.Millisecond)
	if ticks.Load() != stopped {
		t.Errorf("Stop 后 OnTick 不应再被调用: %d → %d", stopped, ticks.Load())
	}
}

// interval 非法回落 30s;idleAfter<=0 不再回落 5min,而是禁用空闲退出(ADR-0041)。
func TestInvalidDurationsFallBack(t *testing.T) {
	s := New(0, -1, events.New())
	if s.interval != 30*time.Second || !s.idleDisabled {
		t.Errorf("interval 应回落 30s 且 idleAfter<=0 应禁用空闲, 得 %v/disabled=%v", s.interval, s.idleDisabled)
	}
}

// ADR-0041:idleAfter<=0 表示禁用空闲退出,onIdleEnd 永不触发(常驻)。
func TestIdleDisabledNeverFires(t *testing.T) {
	bus := events.New()
	var fires atomic.Int32

	s := New(20*time.Millisecond, 0, bus) // 0 → 禁用
	s.SetOnIdleExpired(func() { fires.Add(1) })
	s.Start()
	defer s.Stop()

	time.Sleep(200 * time.Millisecond) // 远超 idleAfter,含多个节拍
	if got := fires.Load(); got != 0 {
		t.Fatalf("禁用空闲退出后 onIdleEnd 不应触发,实际 %d 次", got)
	}
}
