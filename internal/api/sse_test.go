package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sshlive/internal/config"
	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/logging"
	"sshlive/internal/state"
)

// sseEvent 是从流中解析出的一条 SSE 消息。
type sseEvent struct {
	name string
	data string
}

// pump 在后台解析 SSE 流,消息发入 channel(断流由读取方超时控制)。
func pump(t *testing.T, body *bufio.Reader) <-chan sseEvent {
	t.Helper()
	ch := make(chan sseEvent, 64)
	go func() {
		for {
			line, err := body.ReadString('\n')
			if err != nil {
				close(ch)
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if !strings.HasPrefix(line, "event: ") {
				continue
			}
			name := strings.TrimPrefix(line, "event: ")
			dataLine, err := body.ReadString('\n')
			if err != nil {
				close(ch)
				return
			}
			dataLine = strings.TrimRight(dataLine, "\r\n")
			ch <- sseEvent{name: name, data: strings.TrimPrefix(dataLine, "data: ")}
		}
	}()
	return ch
}

func waitEvent(t *testing.T, ch <-chan sseEvent, name string) sseEvent {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("SSE 流在等到 %s 前断开", name)
			}
			if ev.name == name {
				return ev
			}
		case <-deadline:
			t.Fatalf("等待 SSE 事件 %s 超时", name)
		}
	}
}

// §4.6 /api/stream:初始快照 → 设备事件触发快照 → heartbeat → log-append。
func TestSSEStream(t *testing.T) {
	h := newHarness(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect stream: %v", err)
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Content-Type 应 text/event-stream, 得 %q", resp.Header.Get("Content-Type"))
	}

	ch := pump(t, bufio.NewReader(resp.Body))

	// 1) 连接即收到全量快照(1 台发现设备)
	ev := waitEvent(t, ch, "devices-snapshot")
	var snap struct {
		Devices []map[string]any `json:"devices"`
		Counts  map[string]any   `json:"counts"`
	}
	if err := json.Unmarshal([]byte(ev.data), &snap); err != nil {
		t.Fatalf("快照解析: %v", err)
	}
	if len(snap.Devices) != 1 {
		t.Errorf("初始快照应 1 台设备, 得 %d", len(snap.Devices))
	}

	// 2) 设备状态变化 → 新快照(in-use)
	h.prober.push(nil)
	_, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "192.168.3.2", "port": 9901, "agent_name": "ZCode"}, nil)
	if m["error"] != nil {
		t.Fatalf("ensure: %v", m)
	}
	waitPoolState(t, h.pool, "192.168.3.2:9901", "active")
	ev2 := waitEvent(t, ch, "devices-snapshot")
	if err := json.Unmarshal([]byte(ev2.data), &snap); err != nil {
		t.Fatalf("快照2解析: %v", err)
	}
	if snap.Counts["in-use"].(float64) != 1 {
		t.Errorf("快照2 计数应为 in-use=1: %v", snap.Counts)
	}

	// 3) 心跳事件直通
	h.bus.Publish(events.TypeHeartbeat, "", time.Now())
	ev3 := waitEvent(t, ch, "heartbeat")
	if !strings.Contains(ev3.data, `"ts"`) {
		t.Errorf("heartbeat 应带 ts: %q", ev3.data)
	}

	// 4) 再登记一个任务 → in-use=2 的设备快照;task_registered 事件仍在但不写日志(ADR-0069)
	h.prober.push(nil)
	_, m2 := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "10.0.0.5", "port": 22, "agent_name": "DeepSeek Harness"}, nil)
	if m2["error"] != nil {
		t.Fatalf("ensure dev2: %v", m2)
	}
	waitPoolState(t, h.pool, "10.0.0.5:22", "active")

	deadline := time.Now().Add(3 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("等待 in-use=2 的 devices-snapshot 超时")
		}
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("SSE 流断开")
			}
			if ev.name == "log-append" {
				var rec map[string]any
				if err := json.Unmarshal([]byte(ev.data), &rec); err != nil {
					t.Fatalf("log-append 解析: %v", err)
				}
				if rec["event_type"] == "task_registered" {
					t.Fatalf("ADR-0069:task_registered 不应写日志: %v", rec)
				}
				continue
			}
			if ev.name != "devices-snapshot" {
				continue
			}
			if err := json.Unmarshal([]byte(ev.data), &snap); err != nil {
				t.Fatalf("快照解析: %v", err)
			}
			if v, ok := snap.Counts["in-use"].(float64); ok && v == 2 {
				return
			}
		case <-time.After(100 * time.Millisecond):
			// 继续外层计时
		}
	}
}

// 单通道释放经 LogBridge 落为 channel_released 并推 log-append。
func TestSSEReleaseLogAppend(t *testing.T) {
	h := newHarness(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect stream: %v", err)
	}
	defer resp.Body.Close()
	ch := pump(t, bufio.NewReader(resp.Body))

	h.prober.push(nil)
	_, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels", map[string]any{
		"host": "192.168.3.2", "port": 9901, "session_id": "sess-sse",
	}, nil)
	if m["error"] != nil {
		t.Fatalf("ensure: %v", m)
	}
	id := int64(m["id"].(float64))
	_, mr := doJSON(t, "POST", h.ts.URL+"/api/tunnels/release", map[string]any{
		"channel_id": id,
	}, nil)
	if mr["released"] != true {
		t.Fatalf("release: %v", mr)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("SSE 流断开")
			}
			if ev.name != "log-append" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(ev.data), &rec); err != nil {
				t.Fatalf("log-append 解析: %v", err)
			}
			if rec["event_type"] == "channel_released" {
				if rec["source"] != "backend" || rec["category"] != "idle" {
					t.Errorf("channel_released 日志口径不符: %v", rec)
				}
				return
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatal("等待 channel_released 的 log-append 超时")
}

// C4-b:关停前广播 backend-stopping,两个在线客户端都收到事件;阻塞确认返回后
// 数据已写出(由 readEvent 实际读到证明)。无在线客户端时立即返回 (0,0)。
func TestBroadcastStopping(t *testing.T) {
	h := newHarness(t)
	connect := func() (*http.Response, <-chan sseEvent) {
		req, _ := http.NewRequestWithContext(context.Background(), "GET", h.ts.URL+"/api/stream", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		ch := pump(t, bufio.NewReader(resp.Body))
		waitEvent(t, ch, "devices-snapshot")
		return resp, ch
	}
	resp1, ch1 := connect()
	defer resp1.Body.Close()
	resp2, ch2 := connect()
	defer resp2.Body.Close()

	start := time.Now()
	confirmed, online := h.srv.NotifyStopping("api", 2*time.Second)
	elapsed := time.Since(start)
	if online != 2 || confirmed != 2 {
		t.Errorf("广播应确认 2/2, 得 %d/%d (耗时 %v)", confirmed, online, elapsed)
	}
	if elapsed > time.Second {
		t.Errorf("已全部确认时应快速返回, 耗时 %v", elapsed)
	}

	for _, ch := range []<-chan sseEvent{ch1, ch2} {
		ev := waitEvent(t, ch, "backend-stopping")
		var data struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(ev.data), &data); err != nil {
			t.Fatalf("关停广播解析: %v", err)
		}
		if data.Reason != "api" {
			t.Errorf("reason 应为 api, 得 %q", data.Reason)
		}
	}
}

// 关停终态回归:广播后 StopDevice 回收连接会发 dropped/dead 事件,若仍推
// devices-snapshot,前端会把刚置位的终态清掉、退回带侧栏的设备列表。
// 同时覆盖关停窗口内刷新/新开的标签:首条事件必须是 backend-stopping。
func TestStoppingTerminalIsStickyOnStream(t *testing.T) {
	h := newHarness(t)
	connect := func() (*http.Response, <-chan sseEvent) {
		req, _ := http.NewRequestWithContext(context.Background(), "GET", h.ts.URL+"/api/stream", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		return resp, pump(t, bufio.NewReader(resp.Body))
	}

	resp, ch := connect()
	defer resp.Body.Close()
	waitEvent(t, ch, "devices-snapshot") // 正常连接:初始全量快照

	if _, online := h.srv.NotifyStopping("tray", time.Second); online != 1 {
		t.Fatalf("应确认 1 个在线会话, 得 %d", online)
	}
	waitEvent(t, ch, "backend-stopping")

	// 连接回收事件(含 STOPPED 阶段排队的事件)不得再推快照。
	for _, typ := range []string{connections.EvDropped, connections.EvDead} {
		h.bus.Publish(typ, "zcode-host", connections.Event{Type: typ, DeviceKey: "zcode-host"})
	}
	select {
	case ev := <-ch:
		t.Fatalf("关停后不应再推设备快照, 却收到 %s", ev.name)
	case <-time.After(500 * time.Millisecond):
	}

	// 关停窗口内新建的连接:首条必须是终态,不能是 devices-snapshot。
	resp2, ch2 := connect()
	defer resp2.Body.Close()
	select {
	case ev := <-ch2:
		if ev.name != "backend-stopping" {
			t.Fatalf("关停中新建连接首条应为 backend-stopping, 得 %s", ev.name)
		}
		var data struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(ev.data), &data); err != nil || data.Reason != "tray" {
			t.Fatalf("终态事件 reason 应为 tray, 得 %q (err=%v)", data.Reason, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待关停中新连接的终态事件超时")
	}
}

// 无在线客户端时广播也要置关停标志,之后新建的连接同样直接收到终态。
func TestStoppingFlagWithoutOnlineClients(t *testing.T) {
	h := newHarness(t)
	if confirmed, online := h.srv.NotifyStopping("idle", time.Second); confirmed != 0 || online != 0 {
		t.Fatalf("无在线客户端应返回 (0,0), 得 (%d,%d)", confirmed, online)
	}

	req, _ := http.NewRequestWithContext(context.Background(), "GET", h.ts.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer resp.Body.Close()
	ch := pump(t, bufio.NewReader(resp.Body))
	ev := waitEvent(t, ch, "backend-stopping")
	if !strings.Contains(ev.data, "idle") {
		t.Fatalf("终态 reason 应含 idle, 得 %q", ev.data)
	}
}

// ADR-0025:达到 max-webui-sessions 时新 SSE 会话被拒(429 E_SESSION_LIMIT);
// 释放一个已连接会话后名额回收,新连接可建立。
func TestSSESessionLimit(t *testing.T) {
	dir := t.TempDir()
	bus := events.New()
	prober := &queueProber{}
	launch := &stubLauncher{}
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatalf("logging.Open: %v", err)
	}
	sink := logging.NewSink(store, bus, nil)
	cfg := config.Default()
	cfg.MaxWebUISessions = 1
	pool := connections.New("C:/fake/ssh.exe", 30, 3,
		connections.WithLauncher(launch), connections.WithProber(prober.probe),
		connections.WithEmitter(LogBridge(sink, bus)))
	cfgMgr := config.NewManager(cfg, dir)
	st := state.New(bus, pool, cfgMgr)
	srv := New(Deps{
		Version: "0.1.0-test", Dir: dir, Config: cfgMgr, Store: store, Sink: sink, State: st,
		Pool: pool, Bus: bus, MaxWebUISessions: 1,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); srv.hub.stop(); store.Close() })

	// 第一个连接:成功,拿到初始快照
	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, _ := http.NewRequestWithContext(ctx1, "GET", ts.URL+"/api/stream", nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("connect#1: %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("connect#1 应 200, 得 %d", resp1.StatusCode)
	}
	ch1 := pump(t, bufio.NewReader(resp1.Body))
	waitEvent(t, ch1, "devices-snapshot")

	// 第二个连接:名额已满 → 429 + E_SESSION_LIMIT,且不是 SSE 流
	resp2, err := http.Get(ts.URL + "/api/stream")
	if err != nil {
		t.Fatalf("connect#2: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("connect#2 应 429, 得 %d", resp2.StatusCode)
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&body); err != nil {
		t.Fatalf("429 响应解析: %v", err)
	}
	if body.Code != "E_SESSION_LIMIT" {
		t.Errorf("429 code 应 E_SESSION_LIMIT, 得 %q", body.Code)
	}
	if ct := resp2.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("被拒响应应 JSON(非 SSE), 得 %q", ct)
	}

	// 释放第一个 → 名额回收,新连接成功
	cancel1()
	resp1.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && srv.hub.clientCount() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	resp3, err := http.Get(ts.URL + "/api/stream")
	if err != nil {
		t.Fatalf("connect#3: %v", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("释放后 connect#3 应 200, 得 %d", resp3.StatusCode)
	}
}

// 断开客户端后 hub 不泄漏;再次连接可用。
func TestSSEReconnect(t *testing.T) {
	h := newHarness(t)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// 服务端感知断开需要一点时间
	time.Sleep(50 * time.Millisecond)
	cancel()
	resp.Body.Close()
	time.Sleep(100 * time.Millisecond)

	// 重新连接:hub 仍可用,快照正常
	req2, _ := http.NewRequestWithContext(context.Background(), "GET", h.ts.URL+"/api/stream", nil)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	defer resp2.Body.Close()
	ch := pump(t, bufio.NewReader(resp2.Body))
	ev := waitEvent(t, ch, "devices-snapshot")
	if !strings.Contains(ev.data, "devices") {
		t.Errorf("重连快照不符: %q", ev.data)
	}
}

// F1:备注写入经 alias_changed 触发 devices-snapshot,快照中 name/alias 立即更新。
func TestAliasTriggersSSESnapshot(t *testing.T) {
	h := newHarness(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect stream: %v", err)
	}
	defer resp.Body.Close()
	ch := pump(t, bufio.NewReader(resp.Body))
	waitEvent(t, ch, "devices-snapshot") // 初始快照

	enc := "192.168.3.2%3A9901"
	respPut, m := doJSON(t, "PUT", h.ts.URL+"/api/devices/"+enc+"/alias",
		map[string]any{"alias": "工作机"}, nil)
	expectStatus(t, respPut, 200, m)

	ev := waitEvent(t, ch, "devices-snapshot")
	var snap struct {
		Devices []map[string]any `json:"devices"`
	}
	if err := json.Unmarshal([]byte(ev.data), &snap); err != nil {
		t.Fatalf("快照解析: %v", err)
	}
	found := false
	for _, d := range snap.Devices {
		if d["id"] == "192.168.3.2:9901" {
			found = true
			if d["alias"] != "工作机" || d["name"] != "工作机" {
				t.Errorf("快照别名未更新: %v", d)
			}
		}
	}
	if !found {
		t.Errorf("快照未含目标设备: %v", snap.Devices)
	}
}

// ADR-0072 SSE-01:150ms 窗口内多条设备事件只广播一次 devices-snapshot;
// 心跳仍即时直通,不被合并。
func TestSSEDebouncesDevicesSnapshot(t *testing.T) {
	h := newHarness(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer resp.Body.Close()
	ch := pump(t, bufio.NewReader(resp.Body))
	waitEvent(t, ch, "devices-snapshot") // serve() 初始快照即时,不进合并窗口

	start := time.Now()
	for i := 0; i < 3; i++ {
		typ := connections.EvActive
		h.bus.Publish(typ, "x", connections.Event{Type: typ, DeviceKey: "x"})
	}
	h.bus.Publish(events.TypeHeartbeat, "", time.Now())
	waitEvent(t, ch, "heartbeat") // 心跳即时,不受 150ms 窗口影响

	// 窗口到点前不应出现快照。
	if remain := time.Until(start.Add(120 * time.Millisecond)); remain > 0 {
		select {
		case ev := <-ch:
			if ev.name == "devices-snapshot" {
				t.Fatal("设备事件未合并:150ms 内就推了快照")
			}
		case <-time.After(remain):
		}
	}

	// 窗口到点:恰好一条快照。
	waitEvent(t, ch, "devices-snapshot")
	select {
	case ev := <-ch:
		if ev.name == "devices-snapshot" {
			t.Fatal("窗口内多条设备事件应只推一条快照")
		}
	case <-time.After(250 * time.Millisecond):
	}
}

// 本地转发端点的日志只落库,不推 SSE;实时日志列表与 GET 过滤口径一致。
func TestSSESkipsLocalForwardLogs(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect stream: %v", err)
	}
	defer resp.Body.Close()
	ch := pump(t, bufio.NewReader(resp.Body))
	waitEvent(t, ch, "devices-snapshot")

	for _, addr := range []string{"127.0.0.1:12223", "192.168.1.51:7003"} {
		respLog, m := doJSON(t, "POST", h.ts.URL+"/api/logs", map[string]any{
			"addr": addr, "summary": "sse " + addr, "category": "app", "level": "info",
		}, nil)
		expectStatus(t, respLog, 200, m)
	}
	ev := waitEvent(t, ch, "log-append")
	var rec struct {
		Addr string `json:"addr"`
	}
	if err := json.Unmarshal([]byte(ev.data), &rec); err != nil {
		t.Fatalf("日志事件解析: %v", err)
	}
	if rec.Addr != "192.168.1.51:7003" {
		t.Errorf("首条推送应为真实主机日志, 得 %q", rec.Addr)
	}
}
