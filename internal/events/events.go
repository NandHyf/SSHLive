// Package events 实现 req §13.2 的 Event Manager:统一事件发布/订阅。
//
// 每个订阅者持有独立有界队列(buffered channel);Publish 在锁内按序非阻塞投递,
// 队列满时丢弃新事件并计数(ADR-0009)——发布方(Host Actor/状态写入者)永远不会
// 被慢消费者阻塞。关键状态变化不依赖临时事件,消费方以状态快照为兜底真相(§13.2)。
package events

import (
	"sync"
	"time"
)

// Event 是总线上的统一信封。
// Type 沿用 §6 日志 event_type 词表(领域事件的常量与其生产方同包定义,
// 如 connections 的 attempt_failed/retry/dead;本包只定义总线级事件);
// Data 为生产方自定义载荷(如 logging.Record、心跳时刻),消费方按需类型断言。
type Event struct {
	Seq       uint64    // 总线内单调递增,用于排序与诊断
	Time      time.Time // 发布时刻
	Type      string    // 事件类型(§6 event_type 词表)
	DeviceKey string    // 设备级事件的 "host:port";全局事件为空
	Data      any       // 生产方载荷;可为 nil
}

// 总线级事件类型常量(领域事件常量在各生产方包内,取值一致共享同一词表)。
const (
	TypeLogAppended  = "log_appended"  // 新日志已落库;Data=logging.Record
	TypeHeartbeat    = "heartbeat"     // 心跳节拍;Data=time.Time(本次节拍时刻)
	TypeManagerState = "manager_state" // Manager 生命周期状态变化;Data=新状态字符串
	TypeAliasChanged = "alias_changed" // 备注写入/清除;Data=新备注(空串=清除);触发 devices-snapshot
	TypeAppNotify    = "app_notify"    // 应用级通知快照(ADR-0051);Data=notify.Snapshot
	TypeHostsChanged = "hosts_changed" // 运行时主机重发现命中(ADR-0053);无载荷,触发 devices-snapshot
)

// DefaultQueueSize 是 Subscribe 传入 size<=0 时的队列长度。
// 事件产生以 30s 心跳节拍为主,突发为日志批量写入,256 足够;满则丢新(ADR-0009)。
const DefaultQueueSize = 256

// Bus 是进程内事件总线;并发安全。
// 单一互斥锁串行化发布与订阅变更:v0.1 规模(本机、30s 节拍)下无竞争热点,
// 且锁内投递才能保证每个订阅者按发布顺序收到事件。
type Bus struct {
	mu      sync.Mutex
	nextSeq uint64
	subs    map[*Subscription]struct{}
}

// New 创建空总线。
func New() *Bus {
	return &Bus{subs: make(map[*Subscription]struct{})}
}

// Subscription 是一个订阅者的句柄:C 为其独立有界队列,Dropped 为丢弃计数。
// 消费方用 `for ev := range sub.C()` 消费——Unsubscribe 会关闭 C 以结束循环。
// 全部字段与操作由 Bus.mu 保护。
type Subscription struct {
	bus     *Bus
	ch      chan Event
	dropped uint64
}

// Subscribe 注册一个队列长度为 size 的订阅者;size<=0 取 DefaultQueueSize。
func (b *Bus) Subscribe(size int) *Subscription {
	if size <= 0 {
		size = DefaultQueueSize
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	sub := &Subscription{bus: b, ch: make(chan Event, size)}
	b.subs[sub] = struct{}{}
	return sub
}

// Unsubscribe 注销订阅者并关闭其队列(消费循环随之结束);可安全重复调用。
func (sub *Subscription) Unsubscribe() {
	sub.bus.mu.Lock()
	defer sub.bus.mu.Unlock()
	if _, ok := sub.bus.subs[sub]; !ok {
		return
	}
	delete(sub.bus.subs, sub)
	close(sub.ch)
}

// C 返回该订阅者的事件队列。
func (sub *Subscription) C() <-chan Event { return sub.ch }

// Dropped 返回因队列满而被丢弃的事件数(该订阅者独有的丢失,不影响他人)。
func (sub *Subscription) Dropped() uint64 {
	sub.bus.mu.Lock()
	defer sub.bus.mu.Unlock()
	return sub.dropped
}

// Publish 构造信封并向全部订阅者投递;对任一订阅者满队列时丢弃该事件(仅计其数)。
// 持锁投递保证订阅者收到的 Seq 严格递增(发布顺序即消费顺序)。
func (b *Bus) Publish(typ, deviceKey string, data any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextSeq++
	ev := Event{Seq: b.nextSeq, Time: time.Now(), Type: typ, DeviceKey: deviceKey, Data: data}
	for sub := range b.subs {
		select {
		case sub.ch <- ev:
		default:
			sub.dropped++
		}
	}
}
