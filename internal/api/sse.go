// SSE 实时推送(§4.6/D12 定案):/api/stream 推送五类事件
// app_notify(应用通知)/ devices-snapshot(全量快照)/ backend-stopping(关停终态)/
// log-append(新日志)/ heartbeat(心跳时刻)。
// hosts_changed 是总线事件类型,由 dispatch 转成 devices-snapshot,不是 SSE 事件名。
// 前端兜底规则见 §2.3(1 周期无推送→橙,3 周期→红,恢复后回滚)。
//
// 实现:单个 bus 订阅者装配消息后扇出至每客户端独立队列;慢客户端只丢自己的
// 消息(ADR-0009),收到下一条快照即自愈。快照为全量真相——§13.2「关键状态
// 变化必须经状态快照恢复,不依赖可能丢失的临时事件」。
package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/hosts"
	"sshlive/internal/logging"
	"sshlive/internal/notify"
	"sshlive/internal/scheduler"
	"sshlive/internal/state"
)

// snapshotDebounce 是 devices-snapshot 的合并窗口(ADR-0072 SSE-01,用户确认 150ms)。
// 窗口内多条设备事件只广播一次全量快照;心跳/日志/通知/关停终态不合并。
const snapshotDebounce = 150 * time.Millisecond

// deviceEvents 是触发 devices-snapshot 的总线事件类型(池状态变化 + alias/hosts 变更)。
var deviceEvents = map[string]bool{
	connections.EvAttemptFailed:   true,
	connections.EvRetry:           true,
	connections.EvDead:            true,
	connections.EvActive:          true,
	connections.EvTaskRegistered:  true,
	connections.EvChannelReleased: true,
	connections.EvDropped:         true,
	events.TypeAliasChanged:       true, // 备注变更也要推全量快照(F1)
	events.TypeHostsChanged:       true, // ADR-0053:运行时重发现命中→刷新设备清单
}

// ack 仅关停广播设置:serve() 写出并 Flush 后投递信号,广播方据此确认送达。
// 普通事件 ack 为 nil,保持 ADR-0009 的慢客户端丢消息行为。
type sseMsg struct {
	event, data string
	ack         chan<- struct{}
}

// backendStoppingData 是关停广播的事件数据(JSON)。
func backendStoppingData(reason string) string {
	b, _ := json.Marshal(map[string]string{"reason": reason})
	return string(b)
}

// sseHub 管理全部 SSE 客户端与消息装配;并发安全。
type sseHub struct {
	bus   *events.Bus
	state *state.Manager
	sched *scheduler.Scheduler // 心跳转发时为活跃会话续命(§13.6 活动 WebUI 会话保持运行)

	maxSessions int // 同时在线的 SSE 会话上限(ADR-0025);<=0 表示不限制
	mu          sync.Mutex
	clients     map[chan sseMsg]struct{}
	sub         *events.Subscription

	// 关停标志:由 broadcastStopping 置位,此后不再推 devices-snapshot,
	// 新连接直接收到 backend-stopping。用 atomic 而非复用 lifecycle:
	// 进程在 STOPPING/STOPPED 的短暂窗口内仍可能排空事件队列或接受新连接。
	stopping   atomic.Bool
	stopReason atomic.Value // string,关停原因
}

func newSSEHub(bus *events.Bus, st *state.Manager, sched *scheduler.Scheduler, maxSessions int) *sseHub {
	return &sseHub{bus: bus, state: st, sched: sched, maxSessions: maxSessions,
		clients: map[chan sseMsg]struct{}{}}
}

// tryAdd 在锁内原子地登记一个客户端;达到上限时返回 false 且不登记(ADR-0025)。
func (h *sseHub) tryAdd(q chan sseMsg) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.maxSessions > 0 && len(h.clients) >= h.maxSessions {
		return false
	}
	h.clients[q] = struct{}{}
	return true
}

// start 订阅事件总线并启动装配 goroutine(随 Server 生命周期;stop 退订)。
func (h *sseHub) start() {
	h.sub = h.bus.Subscribe(0)
	go h.dispatch()
}

func (h *sseHub) stop() {
	if h.sub != nil {
		h.sub.Unsubscribe() // 关闭订阅队列,dispatch 循环随之结束
	}
}

func (h *sseHub) clientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

// dispatch 消费总线事件并装配 SSE 消息。manager_state 事件不推送(无 UI 落点)。
// devices-snapshot 走固定 150ms 合并窗口:首个设备事件启动 timer,窗口内后续事件
// 不再重置(避免连续事件无限推迟),窗口末统一构造快照,天然取到最新状态。
// 其余事件(心跳/日志/app_notify)仍即时扇出,关停终态由 broadcastStopping 单独投递。
func (h *sseHub) dispatch() {
	var snapTimer *time.Timer
	var snapCh <-chan time.Time
	defer func() {
		if snapTimer != nil {
			snapTimer.Stop()
		}
	}()
	for {
		select {
		case ev, ok := <-h.sub.C():
			if !ok {
				return
			}
			var msg *sseMsg
			switch {
			case ev.Type == events.TypeHeartbeat:
				// 在线 SSE 客户端 = 活动 WebUI 会话,持续为空闲退出倒计时续命
				if h.clientCount() > 0 && h.sched != nil {
					h.sched.Activity()
				}
				msg = &sseMsg{event: "heartbeat", data: `{"ts":"` + ev.Time.Format(time.RFC3339) + `"}`}
			case ev.Type == events.TypeLogAppended:
				if rec, ok := ev.Data.(logging.Record); ok && !hosts.IsLocalForwardEndpoint(rec.Addr) {
					if b, err := json.Marshal(rec); err == nil {
						msg = &sseMsg{event: "log-append", data: string(b)}
					}
				}
			case ev.Type == events.TypeAppNotify:
				if snap, ok := ev.Data.(notify.Snapshot); ok {
					if b, err := json.Marshal(snap); err == nil {
						msg = &sseMsg{event: "app_notify", data: string(b)}
					}
				}
			case deviceEvents[ev.Type]:
				// 关停期间的连接回收(dropped/dead 等)不再推全量快照:任何快照都会让
				// 前端把刚置位的 backend-stopping 终态清掉,退回带侧栏的设备列表。
				if h.stopping.Load() {
					continue
				}
				if snapTimer == nil {
					snapTimer = time.NewTimer(snapshotDebounce)
					snapCh = snapTimer.C
				}
				continue
			}
			if msg != nil {
				h.fanout(*msg)
			}
		case <-snapCh:
			snapTimer = nil
			snapCh = nil
			// 等待窗口期间可能进入关停;此时快照会把刚置位的终态清掉,直接丢弃。
			if h.stopping.Load() {
				continue
			}
			if b, err := h.snapshot(); err == nil {
				h.fanout(sseMsg{event: "devices-snapshot", data: string(b)})
			}
		}
	}
}

// snapshot 构造与 GET /api/devices 相同形状的全量快照(前端同一解析路径)。
func (h *sseHub) snapshot() ([]byte, error) {
	views, counts := h.state.DeviceViews()
	return json.Marshal(map[string]any{"devices": views, "counts": counts})
}

func (h *sseHub) fanout(m sseMsg) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for q := range h.clients {
		select {
		case q <- m:
		default: // 该客户端消费慢:仅丢弃其消息
		}
	}
}

// broadcastStopping 在关停前广播 backend-stopping,阻塞等待所有在线客户端写出确认,
// 最长等 timeout;返回 (已确认数, 在线数)。写入客户端队列时也带上限,防止慢客户端
// 长时间持锁。仅关停广播使用 ack,普通事件仍走 fanout 的丢弃策略(ADR-0009)。
func (h *sseHub) broadcastStopping(reason string, timeout time.Duration) (int, int) {
	// 先置关停标志:此后不再推任何 devices-snapshot,新连接直接收到终态事件。
	// 即使当前无在线客户端也要置位——关停窗口内刷新/新开的标签页必须看到终态。
	h.stopReason.Store(reason)
	h.stopping.Store(true)

	ack := make(chan struct{}, 64)
	m := sseMsg{event: "backend-stopping", data: backendStoppingData(reason), ack: ack}

	h.mu.Lock()
	total := len(h.clients)
	if total == 0 {
		h.mu.Unlock()
		return 0, 0
	}
	if total > cap(ack) {
		ack = make(chan struct{}, total)
		m.ack = ack
	}
	// 队列写入用短超时,避免慢客户端卡住持锁;未被写入的客户端由超时兜底。
	writeTimeout := time.NewTimer(500 * time.Millisecond)
	written := 0
	for q := range h.clients {
		select {
		case q <- m:
			written++
		case <-writeTimeout.C:
			// 该客户端队列满,放弃写入(连接将随进程退出断开,前端走降级兜底)
		}
	}
	writeTimeout.Stop()
	h.mu.Unlock()

	if written == 0 {
		return 0, total
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	confirmed := 0
	for confirmed < written {
		select {
		case <-ack:
			confirmed++
		case <-deadline.C:
			return confirmed, total
		}
	}
	return confirmed, total
}

// serve 处理一个 SSE 连接:先发初始全量快照(关停中则直接发终态),再泵送队列直至断开。
func (h *sseHub) serve(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "当前连接不支持流式响应")
		return
	}
	q := make(chan sseMsg, 32)
	if !h.tryAdd(q) { // 达到会话上限:拒绝新会话,不写 SSE 头(ADR-0025)
		writeErr(w, http.StatusTooManyRequests, "E_SESSION_LIMIT", "WebUI 会话数已达上限")
		return
	}
	defer func() {
		h.mu.Lock()
		delete(h.clients, q)
		h.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // ADR-0064:禁止 nginx 缓冲,避免心跳兜底被掐断
	w.WriteHeader(http.StatusOK)

	if h.sched != nil {
		h.sched.Activity() // 新 SSE 会话即一次活动
	}
	if h.stopping.Load() {
		// 关停窗口内新建的连接(刷新/新标签)拿不到已广播过的 backend-stopping,
		// 直接补发终态事件,绝不能先发全量快照把它变成带侧栏的设备列表。
		reason, _ := h.stopReason.Load().(string)
		fmt.Fprintf(w, "event: backend-stopping\ndata: %s\n\n", backendStoppingData(reason))
	} else if snap, err := h.snapshot(); err == nil {
		fmt.Fprintf(w, "event: devices-snapshot\ndata: %s\n\n", snap)
	}
	fl.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case m, ok := <-q:
			if !ok {
				return
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.event, m.data)
			fl.Flush()
			if m.ack != nil { // 关停广播:写出确认,广播方据此判定送达
				select {
				case m.ack <- struct{}{}:
				default: // ack 缓冲满(不应发生):不阻塞 SSE 泵送
				}
			}
		}
	}
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	s.hub.serve(w, r)
}
