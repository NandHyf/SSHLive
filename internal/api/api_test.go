package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"sshlive/internal/config"
	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/hosts"
	"sshlive/internal/logging"
	"sshlive/internal/notify"
	"sshlive/internal/state"
)

// ---- 测试假件(与 state/connections 测试同型,独立小实现) ----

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

// queueProber 依序返回预设结果;队列为空视为成功。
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

// ---- 测试装配 ----

type harness struct {
	ts       *httptest.Server
	cfg      *config.Config
	cfgMgr   *config.Manager
	dir      string
	pool     *connections.Pool
	launch   *stubLauncher
	prober   *queueProber
	bus      *events.Bus
	store    *logging.Store
	sink     *logging.Sink
	st       *state.Manager
	srv      *Server
	shutdown atomic.Bool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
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
	pool := connections.New("C:/fake/ssh.exe", 30, 3,
		connections.WithLauncher(launch),
		connections.WithProber(prober.probe),
		connections.WithEmitter(LogBridge(sink, bus)))
	cfgMgr := config.NewManager(cfg, dir)
	st := state.New(bus, pool, cfgMgr)
	st.SetDevices([]hosts.Device{
		{Name: "zcode-host", Host: "192.168.3.2", Port: 9901, Source: "known_hosts"},
	})

	h := &harness{cfg: cfg, cfgMgr: cfgMgr, dir: dir, pool: pool, launch: launch, sink: sink,
		prober: prober, bus: bus, store: store, st: st}
	deps := Deps{
		Version: "0.1.0-test", Dir: dir, Config: cfgMgr, Store: store, Sink: sink,
		State: st, Pool: pool, Bus: bus,
		OnShutdown: func() { h.shutdown.Store(true) },
	}
	srv := New(deps)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); srv.hub.stop(); store.Close() })
	h.ts = ts
	h.srv = srv
	return h
}

// ---- 请求助手 ----

func doJSON(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	var rd *strings.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = strings.NewReader(string(b))
	} else {
		rd = strings.NewReader("")
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	resp.Body.Close()
	return resp, m
}

func expectStatus(t *testing.T, resp *http.Response, want int, m map[string]any) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("状态码应为 %d, 得 %d: %v", want, resp.StatusCode, m)
	}
}

// getArray 请求顶层数组响应(/api/logs、/api/tunnels 为数组形状,§4.5/§4.2)。
func getArray(t *testing.T, url string) []any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s 状态码 %d", url, resp.StatusCode)
	}
	var arr []any
	if err := json.NewDecoder(resp.Body).Decode(&arr); err != nil {
		t.Fatalf("GET %s 应返回数组: %v", url, err)
	}
	return arr
}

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

func deviceOf(t *testing.T, h *harness, id string) map[string]any {
	t.Helper()
	resp, m := doJSON(t, "GET", h.ts.URL+"/api/devices", nil, nil)
	expectStatus(t, resp, 200, m)
	devices := m["devices"].([]any)
	for _, d := range devices {
		if dv := d.(map[string]any); dv["id"] == id {
			return dv
		}
	}
	t.Fatalf("设备 %s 不在视图: %v", id, devices)
	return nil
}

// ---- 路由元数据(§4.10 单一事实源,Q10.2) ----

func TestRoutesConsistent(t *testing.T) {
	h := newHarness(t)

	// meta.api_count = 路由表长度(§8 主题自检的比对基准)
	resp, m := doJSON(t, "GET", h.ts.URL+"/api/meta", nil, nil)
	expectStatus(t, resp, 200, m)
	if int(m["api_count"].(float64)) != len(routeTable) {
		t.Errorf("api_count 应为 %d, 得 %v", len(routeTable), m["api_count"])
	}
	if int(m["api_version"].(float64)) != APIVersion {
		t.Errorf("api_version 应为 %d, 得 %v", APIVersion, m["api_version"])
	}
	if m["version"] != "0.1.0-test" || m["heartbeat_interval"].(float64) != 30 {
		t.Errorf("meta 字段不符: %v", m)
	}

	// -l TSV 输出:行数与首行格式
	var buf bytes.Buffer
	if err := PrintRoutes(&buf); err != nil {
		t.Fatalf("PrintRoutes: %v", err)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != len(routeTable) {
		t.Errorf("TSV 行数应为 %d, 得 %d", len(routeTable), len(lines))
	}
	if !strings.HasPrefix(lines[0], "GET\t/api/health\t") {
		t.Errorf("首行应为 GET /api/health, 得 %q", lines[0])
	}
}

// ---- §4.1 健康(免鉴权) ----

func TestHealthExempt(t *testing.T) {
	h := newHarness(t)
	resp, m := doJSON(t, "GET", h.ts.URL+"/api/health", nil, nil)
	expectStatus(t, resp, 200, m)
	if m["ok"] != true || m["version"] != "0.1.0-test" {
		t.Errorf("health 响应不符: %v", m)
	}
}

// ADR-0055:health 暴露 instance_id 供 CLI 核对"是否本用户实例"。
func TestHealthInstanceID(t *testing.T) {
	h := newHarness(t)
	h.srv.deps.InstanceID = "inst-abc123"
	resp, m := doJSON(t, "GET", h.ts.URL+"/api/health", nil, nil)
	expectStatus(t, resp, 200, m)
	if m["instance_id"] != "inst-abc123" {
		t.Errorf("health 应带 instance_id: %v", m)
	}
}

// ---- D1 鉴权:Host 白名单 / Origin / Sec-Fetch-Site ----

func TestAuthHostOriginFetch(t *testing.T) {
	h := newHarness(t)

	// 伪造 Host → 403
	req, _ := http.NewRequest("GET", h.ts.URL+"/api/meta", nil)
	req.Host = "evil.example"
	r1, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	r1.Body.Close()
	if r1.StatusCode != http.StatusForbidden {
		t.Errorf("伪造 Host 应 403, 得 %d", r1.StatusCode)
	}

	// 跨源 Origin → 403
	resp2, _ := doJSON(t, "GET", h.ts.URL+"/api/meta", nil,
		map[string]string{"Origin": "https://evil.example"})
	if resp2.StatusCode != http.StatusForbidden {
		t.Errorf("跨源 Origin 应 403, 得 %d", resp2.StatusCode)
	}

	// Sec-Fetch-Site 跨站 → 403
	resp3, _ := doJSON(t, "GET", h.ts.URL+"/api/meta", nil,
		map[string]string{"Sec-Fetch-Site": "cross-site"})
	if resp3.StatusCode != http.StatusForbidden {
		t.Errorf("Sec-Fetch-Site cross-site 应 403, 得 %d", resp3.StatusCode)
	}

	// 无浏览器头的普通请求(同主机进程/agent)→ 200
	resp4, _ := doJSON(t, "GET", h.ts.URL+"/api/meta", nil, nil)
	expectStatus(t, resp4, 200, nil)
}

// D1 非回环监听:强制 Bearer token(ADR-0014);token 未配置一律拒绝。
func TestAuthTokenOnNonLoopback(t *testing.T) {
	h := newHarness(t)
	_ = h.cfgMgr.Update(func(s *config.Snapshot) error {
		s.Listen = "192.168.1.10:8534"
		s.APIToken = "test-token-123"
		return nil
	}) // Server 每请求动态读取

	resp, m := doJSON(t, "GET", h.ts.URL+"/api/meta", nil, nil)
	expectStatus(t, resp, http.StatusUnauthorized, m)
	if m["code"] != "E_UNAUTHORIZED" {
		t.Errorf("错误码应为 E_UNAUTHORIZED, 得 %v", m["code"])
	}

	resp2, _ := doJSON(t, "GET", h.ts.URL+"/api/meta", nil,
		map[string]string{"Authorization": "Bearer " + h.cfgMgr.Snapshot().APIToken})
	expectStatus(t, resp2, 200, nil)

	resp3, _ := doJSON(t, "GET", h.ts.URL+"/api/meta", nil,
		map[string]string{"Authorization": "Bearer wrong-token"})
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Errorf("错误 token 应 401, 得 %d", resp3.StatusCode)
	}
}

// ---- §4.2 设备:start → ensure → stop 全链路 ----

func TestDeviceStartEnsureStopFlow(t *testing.T) {
	h := newHarness(t)
	id := "192.168.3.2:9901"
	enc := "192.168.3.2%3A9901"

	// start:建立空闲连接(不占槽位)
	h.prober.push(nil)
	resp, m := doJSON(t, "POST", h.ts.URL+"/api/devices/"+enc+"/start", nil, nil)
	expectStatus(t, resp, 200, m)
	waitPoolState(t, h.pool, id, "active")

	dev := deviceOf(t, h, id)
	if dev["state"] != "idle" || dev["name"] != "zcode-host" {
		t.Errorf("start 后设备应为 idle: %v", dev)
	}
	conns := dev["connections"].(map[string]any)
	if conns["used"].(float64) != 1 {
		t.Errorf("连接数应为 1: %v", conns)
	}

	// ensure:agent 入口,占用槽位 → in-use
	respT, mt := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "192.168.3.2", "port": 9901, "agent_name": "ZCode",
			"task_name": "重构", "session_id": "s-1"}, nil)
	expectStatus(t, respT, 200, mt)
	if mt["error"] != nil {
		t.Fatalf("ensure 不应报错: %v", mt)
	}
	if mt["local_port"].(float64) <= 0 {
		t.Errorf("通道应带本地端口: %v", mt)
	}

	dev = deviceOf(t, h, id)
	if dev["state"] != "in-use" {
		t.Errorf("占用后设备应为 in-use: %v", dev)
	}
	if len(dev["tasks"].([]any)) != 1 {
		t.Errorf("任务行应为 1: %v", dev["tasks"])
	}

	// tasks 接口(顶层数组,§4.3)
	tasks := getArray(t, h.ts.URL+"/api/devices/"+enc+"/tasks")
	if len(tasks) != 1 {
		t.Fatalf("tasks 应为 1 条, 得 %d", len(tasks))
	}
	tv := tasks[0].(map[string]any)
	if tv["agent_name"] != "ZCode" || tv["task_name"] != "重构" || tv["session_id"] != "s-1" {
		t.Errorf("任务三元组不符: %v", tv)
	}

	// stop:幂等停止 → stopped
	respS, ms := doJSON(t, "POST", h.ts.URL+"/api/devices/"+enc+"/stop", nil, nil)
	expectStatus(t, respS, 200, ms)
	dev = deviceOf(t, h, id)
	if dev["state"] != "stopped" {
		t.Errorf("stop 后设备应为 stopped: %v", dev)
	}
	_, m2 := doJSON(t, "POST", h.ts.URL+"/api/devices/"+enc+"/stop", nil, nil) // 重复停止幂等
	if m2 == nil {
		t.Fatal("重复 stop 应成功")
	}
}

// task_name 编码防护:Windows 下 curl -d 里直接写中文常被按 ANSI/GBK 编码,
// Go 的 json 解码器会把非法 UTF-8 静默替换为 U+FFFD。服务端须在解码前拒绝原始
// 字节,并接受合法的 \uXXXX 转义。
func TestTunnelTaskNameEncoding(t *testing.T) {
	h := newHarness(t)

	postRaw := func(raw []byte) (*http.Response, map[string]any) {
		t.Helper()
		req, err := http.NewRequest("POST", h.ts.URL+"/api/tunnels", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post raw: %v", err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp, m
	}

	// 1) GBK 字节的"联调"(c1 aa b5 f7)须被拒绝,不能静默变成问号。
	gbkBody := append([]byte(`{"host":"192.168.3.9","port":9901,"agent_name":"ZCode","task_name":"`),
		0xc1, 0xaa, 0xb5, 0xf7)
	gbkBody = append(gbkBody, []byte(`"}`)...)
	resp, m := postRaw(gbkBody)
	expectStatus(t, resp, 400, m)
	if m["code"] != "E_INVALID_PARAMS" {
		t.Fatalf("非法 UTF-8 应返回 E_INVALID_PARAMS: %v", m)
	}

	// 2) 显式 U+FFFD 也须拒绝(解码后的兜底校验)。
	resp, m = postRaw([]byte(`{"host":"192.168.3.9","port":9901,"task_name":"` + string(utf8.RuneError) + `"}`))
	expectStatus(t, resp, 400, m)

	// 3) \uXXXX 转义(纯 ASCII)须正确还原为中文。
	resp, m = postRaw([]byte(`{"host":"192.168.3.9","port":9901,"agent_name":"ZCode","task_name":"\u8054\u8c03"}`))
	expectStatus(t, resp, 200, m)
	if got := m["task"].(map[string]any)["task_name"]; got != "联调" {
		t.Errorf("unicode 转义应还原为联调,得 %v", got)
	}
}

// E_LIMIT_REACHED:2×5 满载(§4.0/§4.2,D3)。
func TestTunnelsLimit(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 10; i++ {
		resp, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
			map[string]any{"host": "192.168.3.2", "port": 9901,
				"agent_name": fmt.Sprintf("agent-%d", i)}, nil)
		expectStatus(t, resp, 200, m)
		if m["error"] != nil {
			t.Fatalf("第 %d 次 ensure 不应受限: %v", i+1, m["error"])
		}
	}
	resp, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "192.168.3.2", "port": 9901, "agent_name": "x"}, nil)
	expectStatus(t, resp, 200, m) // 幂等失败类:200 + error 对象
	e := m["error"].(map[string]any)
	if e["code"] != "E_LIMIT_REACHED" {
		t.Errorf("错误码应为 E_LIMIT_REACHED, 得 %v", e)
	}

	// 参数错误 → 400
	respBad, mb := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "", "port": 0}, nil)
	expectStatus(t, respBad, 400, mb)
}

// §4.2 tunnels/{id}/stop 与 devices/stop 同实现;GET /api/tunnels 快照。
func TestTunnelStopAndList(t *testing.T) {
	h := newHarness(t)
	h.prober.push(nil)
	_, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "192.168.3.2", "port": 9901, "agent_name": "a"}, nil)
	if m["error"] != nil {
		t.Fatalf("ensure: %v", m)
	}
	waitPoolState(t, h.pool, "192.168.3.2:9901", "active")

	respL, errL := http.Get(h.ts.URL + "/api/tunnels")
	if errL != nil {
		t.Fatalf("GET tunnels: %v", errL)
	}
	defer respL.Body.Close()
	var tunnels []any
	if err := json.NewDecoder(respL.Body).Decode(&tunnels); err != nil {
		t.Fatalf("GET /api/tunnels 应返回数组: %v", err)
	}
	if len(tunnels) != 1 {
		t.Errorf("通道快照应 1 条, 得 %d", len(tunnels))
	}

	respS, ms := doJSON(t, "POST", h.ts.URL+"/api/tunnels/192.168.3.2%3A9901/stop", nil, nil)
	expectStatus(t, respS, 200, ms)
	if ms["final"] != "stopped" {
		t.Errorf("stop 终态应为 stopped: %v", ms)
	}
}

// ---- §4.4 备注(Q4.3:key=ip,空串=清除) ----

func TestAliasPutAndPersist(t *testing.T) {
	h := newHarness(t)
	enc := "192.168.3.2%3A9901"

	sub := h.bus.Subscribe(8)
	defer sub.Unsubscribe()

	resp, m := doJSON(t, "PUT", h.ts.URL+"/api/devices/"+enc+"/alias",
		map[string]any{"alias": "工作机"}, nil)
	expectStatus(t, resp, 200, m)
	if m["alias"] != "工作机" || m["name"] != "工作机" {
		t.Errorf("别名应生效: %v", m)
	}

	// F1:备注写入必须发布 alias_changed,供 SSE 推全量快照
	select {
	case ev := <-sub.C():
		if ev.Type != events.TypeAliasChanged {
			t.Errorf("应发布 alias_changed, 得 %s", ev.Type)
		}
		if ev.DeviceKey != "192.168.3.2:9901" {
			t.Errorf("DeviceKey 应为设备 id, 得 %s", ev.DeviceKey)
		}
	case <-time.After(time.Second):
		t.Fatal("备注写入后未收到 alias_changed 事件")
	}

	// 已持久化
	got, err := config.Load(h.dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.HostsAlias["192.168.3.2:9901"] != "工作机" {
		t.Errorf("hosts-alias 应持久化: %v", got.HostsAlias)
	}

	// 空串清除
	resp2, m2 := doJSON(t, "PUT", h.ts.URL+"/api/devices/"+enc+"/alias",
		map[string]any{"alias": ""}, nil)
	expectStatus(t, resp2, 200, m2)
	got2, _ := config.Load(h.dir)
	if _, ok := got2.HostsAlias["192.168.3.2:9901"]; ok {
		t.Errorf("空串应清除备注: %v", got2.HostsAlias)
	}
}

// ---- §4.8 设置(v0.1 仅语言,Q7.1) ----

func TestSettingsLanguage(t *testing.T) {
	h := newHarness(t)

	resp, m := doJSON(t, "GET", h.ts.URL+"/api/settings", nil, nil)
	expectStatus(t, resp, 200, m)
	if m["language"] != "en-us" {
		t.Errorf("默认语言应 en-us, 得 %v", m["language"])
	}

	resp2, m2 := doJSON(t, "PUT", h.ts.URL+"/api/settings",
		map[string]any{"language": "zh-hant"}, nil)
	expectStatus(t, resp2, 200, m2)
	got, _ := config.Load(h.dir)
	if got.Language != "zh-hant" {
		t.Errorf("语言应持久化, 得 %q", got.Language)
	}

	resp3, m3 := doJSON(t, "PUT", h.ts.URL+"/api/settings",
		map[string]any{"language": "fr"}, nil)
	expectStatus(t, resp3, 400, m3)
}

// 日志占用统计与手动清空(ADR-0031/0032/0033/0074:physical_bytes 物理口径)。
func TestLogStatsAndClear(t *testing.T) {
	h := newHarness(t)
	for _, summary := range []string{"old-1", "old-2"} {
		if _, err := h.store.Append(logging.Record{
			Source: logging.SourceBackend, Category: logging.CategoryApp,
			Level: logging.LevelInfo, EventType: "test", Summary: summary,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	_, m := doJSON(t, "GET", h.ts.URL+"/api/logs/stats", nil, nil)
	if m["count"] != float64(2) || m["db_bytes"] == nil {
		t.Fatalf("stats 初始不符: %v", m)
	}

	_, cleared := doJSON(t, "POST", h.ts.URL+"/api/logs/clear", map[string]any{}, nil)
	if cleared["deleted"] != float64(2) {
		t.Fatalf("应删 2 条: %v", cleared)
	}
	_, after := doJSON(t, "GET", h.ts.URL+"/api/logs/stats", nil, nil)
	if after["count"] != float64(1) { // 清空后写入一条审计日志
		t.Fatalf("清空后应剩 1 条审计日志: %v", after)
	}
	if after["last_deleted"] != float64(2) || after["last_cleanup_at"] == nil {
		t.Fatalf("清理状态未记录: %v", after)
	}
}

// 保留天数与 ADR-0074 体积配置经 PUT /api/settings 持久化;-1 表示禁用,0 非法。
func TestSettingsLogCleanup(t *testing.T) {
	h := newHarness(t)
	resp, m := doJSON(t, "PUT", h.ts.URL+"/api/settings",
		map[string]any{"log-retention-days": -1}, nil)
	expectStatus(t, resp, 200, m)
	got, err := config.Load(h.dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.LogRetentionDays != -1 {
		t.Fatalf("未持久化 -1: %+v", got)
	}

	resp, m = doJSON(t, "PUT", h.ts.URL+"/api/settings",
		map[string]any{
			"log-size-limit-mib":         256,
			"log-size-keep-ratio":        0,
			"log-size-trim-notice-shown": true,
		}, nil)
	expectStatus(t, resp, 200, m)
	got, err = config.Load(h.dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.LogSizeLimitMiB != 256 || got.LogSizeKeepRatio != 0 || !got.LogSizeTrimNoticeShown {
		t.Fatalf("体积配置未持久化: %+v", got)
	}

	for _, body := range []map[string]any{
		{"log-retention-days": 0},
		{"log-size-limit-mib": 0},
		{"log-size-keep-ratio": 100},
		{"log-size-limit-mib": -2},
	} {
		resp, m := doJSON(t, "PUT", h.ts.URL+"/api/settings", body, nil)
		expectStatus(t, resp, 400, m)
	}
}

// POST /api/logs/trim 用当前配置立即削减超限日志(ADR-0074),并验证成功后置位 notice(ADR-0075)。
func TestLogTrimEndpoint(t *testing.T) {
	h := newHarness(t)
	resp, m := doJSON(t, "PUT", h.ts.URL+"/api/settings",
		map[string]any{"log-size-limit-mib": 1, "log-size-keep-ratio": 0}, nil)
	expectStatus(t, resp, 200, m)

	bulk := strings.Repeat("x", 8192)
	now := time.Now().UnixMilli()
	for i := 0; i < 200; i++ {
		if _, err := h.store.Append(logging.Record{
			TS: now - int64(200-i), Source: logging.SourceBackend, Category: logging.CategoryApp,
			Level: logging.LevelInfo, EventType: "trim_test", Summary: "bulk", Raw: bulk,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	st, _ := h.store.Stats()
	if st.PhysicalBytes <= 1024*1024 {
		t.Fatalf("测试数据应超过 1 MiB: physical=%d", st.PhysicalBytes)
	}

	resp, m = doJSON(t, "POST", h.ts.URL+"/api/logs/trim", map[string]any{}, nil)
	expectStatus(t, resp, 200, m)
	if m["deleted"].(float64) <= 0 {
		t.Fatalf("应削减日志: %v", m)
	}
	after, _ := h.store.Stats()
	if after.Count >= st.Count {
		t.Fatalf("削减后条数应下降: before=%d after=%d", st.Count, after.Count)
	}
	saved, err := config.Load(h.dir)
	if err != nil || !saved.LogSizeTrimNoticeShown {
		t.Fatalf("削减成功后应置位确认标记: %+v err=%v", saved, err)
	}
}

// ---- §4.5 日志查询与 JSONL 导出(D5 口径经 LogBridge) ----

func TestLogsQueryAndJSONLExport(t *testing.T) {
	h := newHarness(t)

	// 主机连接成功 → idle/info;任务登记不再写日志(ADR-0069)
	h.prober.push(nil)
	_, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "192.168.3.2", "port": 9901, "agent_name": "ZCode"}, nil)
	if m["error"] != nil {
		t.Fatalf("ensure: %v", m)
	}
	// 探活失败 → attempt_failed(error/failed) + retry(warning/retrying)
	h.prober.push(errors.New("ssh: connect to host 10.0.0.5 port 22: Connection refused"))
	_, me := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "10.0.0.5", "port": 22}, nil)
	if me["error"] != nil {
		t.Fatalf("ensure dev2: %v", me)
	}
	waitPoolState(t, h.pool, "10.0.0.5:22", "retrying")
	// 状态在池内先变、日志由 LogBridge 锁外异步落库;等日志可见再断言。
	// ADR-0069 移除 task_registered 的库写入后该窗口变短,显式等待避免偶发 0 条。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		// ADR-0071 ④:审计经 Sink 异步批量写,failed 与 retrying 两条日志可能
		// 先后可见;两类都出现再断言,避免只等其中一类造成偶发失败。
		if len(getArray(t, h.ts.URL+"/api/logs?category=failed")) >= 1 &&
			len(getArray(t, h.ts.URL+"/api/logs?category=retrying")) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 分类查询
	failed := getArray(t, h.ts.URL+"/api/logs?category=failed")
	if len(failed) != 1 { // attempt_failed 1 条(dead 尚未发生)
		t.Fatalf("failed 类应 1 条, 得 %d: %v", len(failed), failed)
	}
	f0 := failed[0].(map[string]any)
	if f0["level"] != "error" || f0["event_type"] != "attempt_failed" {
		t.Errorf("失败记录口径不符: %v", f0)
	}
	if f0["code"] != "E_REMOTE_UNREACHABLE" {
		t.Errorf("错误码应分类: %v", f0)
	}

	retrying := getArray(t, h.ts.URL+"/api/logs?category=retrying")
	if len(retrying) != 1 || retrying[0].(map[string]any)["level"] != "warning" {
		t.Errorf("retrying 类应为 1 条 warning: %v", retrying)
	}

	// JSONL 导出(D8)
	respJ, err := http.Get(h.ts.URL + "/api/logs?format=jsonl")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	defer respJ.Body.Close()
	if !strings.HasPrefix(respJ.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("JSONL 导出 Content-Type 应 text/plain, 得 %q", respJ.Header.Get("Content-Type"))
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(respJ.Body); err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("JSONL 应 ≥2 行(failed+retrying), 得 %d", len(lines))
	}
	// ADR-0069:通道级任务登记不写日志,不应出现在导出中
	for _, line := range lines {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("JSONL 行应可解析: %v", err)
		}
		if r["event_type"] == "task_registered" {
			t.Fatalf("ADR-0069:task_registered 不应进 JSONL: %v", r)
		}
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("JSONL 首行应可解析: %v", err)
	}
}

// ---- ADR-0019:POST /api/logs 前端事件写入 ----

func TestFrontendLogAppend(t *testing.T) {
	h := newHarness(t)

	// 合法写入:source 强制 frontend,客户端传什么都不改
	_, m := doJSON(t, "POST", h.ts.URL+"/api/logs",
		map[string]any{"summary": "SSE 中断 3 个周期", "source": "backend", "level": "caution"}, nil)
	if m["ok"] != true {
		t.Fatalf("写入应成功: %v", m)
	}
	logs := getArray(t, h.ts.URL+"/api/logs?category=app")
	if len(logs) != 1 {
		t.Fatalf("app 类应 1 条, 得 %d: %v", len(logs), logs)
	}
	rec := logs[0].(map[string]any)
	if rec["source"] != "frontend" {
		t.Errorf("source 应强制 frontend, 得 %v", rec["source"])
	}
	if rec["level"] != "caution" || rec["event_type"] != "frontend_stale" {
		t.Errorf("口径不符: %v", rec)
	}

	// 缺 summary → 400
	_, m = doJSON(t, "POST", h.ts.URL+"/api/logs", map[string]any{"category": "app"}, nil)
	if m["code"] != "E_INVALID_PARAMS" {
		t.Errorf("缺 summary 应 E_INVALID_PARAMS: %v", m)
	}

	// 非法 category / level → 400
	_, m = doJSON(t, "POST", h.ts.URL+"/api/logs", map[string]any{"summary": "x", "category": "bogus"}, nil)
	if m["code"] != "E_INVALID_PARAMS" {
		t.Errorf("非法 category 应 E_INVALID_PARAMS: %v", m)
	}
	// ADR-0069:in-use 日志分类已关闭,POST 也应拒绝
	_, m = doJSON(t, "POST", h.ts.URL+"/api/logs", map[string]any{"summary": "x", "category": "in-use"}, nil)
	if m["code"] != "E_INVALID_PARAMS" {
		t.Errorf("已关闭的 in-use category 应 E_INVALID_PARAMS: %v", m)
	}
	_, m = doJSON(t, "POST", h.ts.URL+"/api/logs", map[string]any{"summary": "x", "level": "bogus"}, nil)
	if m["code"] != "E_INVALID_PARAMS" {
		t.Errorf("非法 level 应 E_INVALID_PARAMS: %v", m)
	}
}

// ADR-0072 ②/API-01:event_type 白名单 + addr/code 限长统一在边界校验。
func TestFrontendLogFieldValidation(t *testing.T) {
	h := newHarness(t)

	// req §6 词表 + 前端兜底自报类型均放行。
	for _, et := range []string{"frontend_stale", "connected", "attempt_failed", "dead",
		"channel_released", "command_executed", "frontend_sse_retry", "frontend_sse_dead"} {
		_, m := doJSON(t, "POST", h.ts.URL+"/api/logs",
			map[string]any{"summary": "probe", "event_type": et}, nil)
		if m["ok"] != true {
			t.Errorf("event_type=%q 应放行: %v", et, m)
		}
	}

	// 非词表内的类型 → 400。
	_, m := doJSON(t, "POST", h.ts.URL+"/api/logs",
		map[string]any{"summary": "probe", "event_type": "evil<script>"}, nil)
	if m["code"] != "E_INVALID_PARAMS" {
		t.Errorf("非法 event_type 应 E_INVALID_PARAMS: %v", m)
	}

	// addr/code 超长 → 400;边界值恰好合法。
	for _, tc := range []struct {
		name  string
		field string
		value string
	}{
		{"addr 超长", "addr", strings.Repeat("a", maxLogAddrBytes+1)},
		{"code 超长", "code", strings.Repeat("b", maxLogCodeBytes+1)},
	} {
		_, m := doJSON(t, "POST", h.ts.URL+"/api/logs",
			map[string]any{"summary": "probe", tc.field: tc.value}, nil)
		if m["code"] != "E_INVALID_PARAMS" {
			t.Errorf("%s 应 E_INVALID_PARAMS: %v", tc.name, m)
		}
	}
	_, m = doJSON(t, "POST", h.ts.URL+"/api/logs", map[string]any{
		"summary": "probe", "addr": strings.Repeat("a", maxLogAddrBytes),
		"code": strings.Repeat("b", maxLogCodeBytes),
	}, nil)
	if m["ok"] != true {
		t.Errorf("addr/code 取上限值应放行: %v", m)
	}
}

// ADR-0072 ②/BODY-01:/api/ 写请求体统一 1 MiB 上限,超限 413;GET 不受限。
func TestRequestBodyLimit(t *testing.T) {
	h := newHarness(t)
	big := strings.Repeat("x", 2<<20) // 2 MiB

	postBig := func(target string, chunked bool) (*http.Response, map[string]any) {
		t.Helper()
		req, err := http.NewRequest("POST", target, strings.NewReader(big))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if chunked {
			req.ContentLength = -1 // 强制走 MaxBytesReader 的读阶段检测
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post big: %v", err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp, m
	}

	// Content-Length 已知:边界直接 413。
	resp, m := postBig(h.ts.URL+"/api/logs", false)
	expectStatus(t, resp, http.StatusRequestEntityTooLarge, m)
	if m["code"] != "E_BODY_TOO_LARGE" {
		t.Errorf("超限应 E_BODY_TOO_LARGE: %v", m)
	}

	// 分块(长度未知):handler 读取时由 MaxBytesReader 触发,仍 413。
	resp, m = postBig(h.ts.URL+"/api/logs", true)
	expectStatus(t, resp, http.StatusRequestEntityTooLarge, m)
	if m["code"] != "E_BODY_TOO_LARGE" {
		t.Errorf("分块超限应 E_BODY_TOO_LARGE: %v", m)
	}

	// PUT 写请求同样受限。
	req, err := http.NewRequest("PUT", h.ts.URL+"/api/devices/192.168.3.2:9901/alias", strings.NewReader(big))
	if err != nil {
		t.Fatalf("new PUT request: %v", err)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("put big: %v", err)
	}
	var pm map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&pm)
	resp.Body.Close()
	expectStatus(t, resp, http.StatusRequestEntityTooLarge, pm)

	// GET(含 SSE /api/stream)不受体长限制,也不写出错误。
	b := h.srv.boundary()
	for _, path := range []string{"/api/stream", "/api/health"} {
		r := httptest.NewRequest("GET", path, nil)
		r.ContentLength = 2 << 20
		w := httptest.NewRecorder()
		if !b.limitRequestBody(w, r) {
			t.Errorf("GET %s 不应被限长", path)
		}
		if w.Code != http.StatusOK {
			t.Errorf("GET %s 不应写错误响应: %d", path, w.Code)
		}
	}
}

// ADR-0072 ②/HOST-01:api 侧暴露的 host 归一化出口与 valid.NormalizeHost 同口径。
func TestNormalizeHostBoundary(t *testing.T) {
	for in, want := range map[string]string{
		" My.Nas. ": "my.nas", "MY_HOST_01": "my_host_01", "[::1]": "[::1]",
	} {
		if got := normalizeHost(in); got != want {
			t.Errorf("normalizeHost(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

// ---- §4.9 生命周期 ----

func TestShutdownAndExitSummary(t *testing.T) {
	h := newHarness(t)

	h.prober.push(nil)
	_, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "192.168.3.2", "port": 9901, "agent_name": "a"}, nil)
	if m["error"] != nil {
		t.Fatalf("ensure: %v", m)
	}
	waitPoolState(t, h.pool, "192.168.3.2:9901", "active")

	respE, me := doJSON(t, "GET", h.ts.URL+"/api/exit-summary", nil, nil)
	expectStatus(t, respE, 200, me)
	if me["active_conns"].(float64) != 1 {
		t.Errorf("active_conns 应 1, 得 %v", me)
	}

	respS, ms := doJSON(t, "POST", h.ts.URL+"/api/shutdown", nil, nil)
	expectStatus(t, respS, 200, ms)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !h.shutdown.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !h.shutdown.Load() {
		t.Error("shutdown 回调应被触发")
	}
}

// 池中未发现设备经 ensure 出现在视图(合并兜底,ADR-0013)。
func TestPoolOnlyDeviceInView(t *testing.T) {
	h := newHarness(t)
	h.prober.push(nil)
	_, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels",
		map[string]any{"host": "172.16.9.9", "port": 2222, "agent_name": "a"}, nil)
	if m["error"] != nil {
		t.Fatalf("ensure: %v", m)
	}
	waitPoolState(t, h.pool, "172.16.9.9:2222", "active")

	dev := deviceOf(t, h, "172.16.9.9:2222")
	if dev["state"] != "in-use" { // ensure 带任务登记 → in-use(D4:空占位也计数)
		t.Errorf("池中未发现设备应为 in-use: %v", dev)
	}
}

// ID 解析防御:非法 id → 400。
func TestParseDeviceIDRejected(t *testing.T) {
	h := newHarness(t)
	resp, m := doJSON(t, "POST", h.ts.URL+"/api/devices/notanid/start", nil, nil)
	expectStatus(t, resp, 400, m)
	if m["code"] != "E_INVALID_PARAMS" {
		t.Errorf("错误码不符: %v", m)
	}
}

// 非空 session_id 命中会话级复用:同会话同设备、task_name 变化仍返回同一通道。
func TestSessionKeyReusesChannel(t *testing.T) {
	h := newHarness(t)
	h.prober.push(nil) // 首连接探活成功
	var firstID string
	for _, name := range []string{"日志分析", "代码审查"} {
		resp, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels", map[string]any{
			"host": "10.9.8.7", "port": 2222, "agent_name": "ZCode",
			"task_name": name, "session_id": "sess-shared",
		}, nil)
		expectStatus(t, resp, 200, m)
		if m["error"] != nil {
			t.Fatalf("ensure 不应报错: %v", m)
		}
		id := fmt.Sprint(m["id"])
		if firstID == "" {
			firstID = id
		} else if id != firstID {
			t.Fatalf("同 session 应复用同一通道: %s vs %s", firstID, id)
		}
	}
	tasks := getArray(t, h.ts.URL+"/api/devices/10.9.8.7%3A2222/tasks")
	if len(tasks) != 1 {
		t.Fatalf("同会话复用后应只有一条任务行, 得 %d", len(tasks))
	}
	tv := tasks[0].(map[string]any)
	if tv["task_name"] != "日志分析" {
		t.Errorf("复用保留首次登记的 task_name, 得 %v", tv["task_name"])
	}
}

// 空 session_id 不参与去重:每次调用仍各占一条通道。
func TestEmptySessionDoesNotDedup(t *testing.T) {
	h := newHarness(t)
	h.prober.push(nil)
	for _, name := range []string{"日志分析", "代码审查"} {
		resp, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels", map[string]any{
			"host": "10.9.8.7", "port": 2222, "agent_name": "ZCode", "task_name": name,
		}, nil)
		expectStatus(t, resp, 200, m)
		if m["error"] != nil {
			t.Fatalf("ensure 不应报错: %v", m)
		}
	}
	tasks := getArray(t, h.ts.URL+"/api/devices/10.9.8.7%3A2222/tasks")
	if len(tasks) != 2 {
		t.Fatalf("空 session 不应去重, 应有两条任务行, 得 %d", len(tasks))
	}
}

// POST /api/tunnels/release:单通道释放、保留连接、幂等与参数校验。
func TestTunnelRelease(t *testing.T) {
	h := newHarness(t)
	h.prober.push(nil)
	_, m := doJSON(t, "POST", h.ts.URL+"/api/tunnels", map[string]any{
		"host": "10.9.8.7", "port": 2222, "session_id": "sess-release",
	}, nil)
	if m["error"] != nil {
		t.Fatalf("ensure: %v", m)
	}
	id := int64(m["id"].(float64))

	resp, mr := doJSON(t, "POST", h.ts.URL+"/api/tunnels/release", map[string]any{
		"channel_id": id,
	}, nil)
	expectStatus(t, resp, 200, mr)
	if mr["ok"] != true || mr["released"] != true {
		t.Fatalf("首次释放应 ok/released=true: %v", mr)
	}
	if tunnels := getArray(t, h.ts.URL+"/api/tunnels"); len(tunnels) != 0 {
		t.Errorf("释放后通道应清空, 得 %d", len(tunnels))
	}

	resp2, mr2 := doJSON(t, "POST", h.ts.URL+"/api/tunnels/release", map[string]any{
		"channel_id": id,
	}, nil)
	expectStatus(t, resp2, 200, mr2)
	if mr2["released"] != false {
		t.Errorf("重复释放应 released=false: %v", mr2)
	}

	respBad, mb := doJSON(t, "POST", h.ts.URL+"/api/tunnels/release", map[string]any{
		"channel_id": 0,
	}, nil)
	expectStatus(t, respBad, 400, mb)
	if mb["code"] != "E_INVALID_PARAMS" {
		t.Errorf("非法 id 错误码不符: %v", mb)
	}
}

// 展示层过滤:本地转发端点的历史日志不出现在列表与 JSONL 导出(原数据保留)。
func TestLogsHideLocalForwardEndpoints(t *testing.T) {
	h := newHarness(t)
	for _, addr := range []string{"192.168.1.51:7003", "127.0.0.1:12223", "[::1]:2222"} {
		resp, m := doJSON(t, "POST", h.ts.URL+"/api/logs", map[string]any{
			"addr": addr, "summary": "probe " + addr, "category": "app", "level": "info",
		}, nil)
		expectStatus(t, resp, 200, m)
	}

	logs := getArray(t, h.ts.URL+"/api/logs?category=app&q=probe")
	if len(logs) != 1 {
		t.Fatalf("只应返回真实主机日志, 得 %d: %v", len(logs), logs)
	}
	if logs[0].(map[string]any)["addr"] != "192.168.1.51:7003" {
		t.Errorf("返回记录不符: %v", logs[0])
	}

	respJ, err := http.Get(h.ts.URL + "/api/logs?category=app&q=probe&format=jsonl")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	defer respJ.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(respJ.Body); err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(buf.String(), "127.0.0.1") || strings.Contains(buf.String(), "::1") {
		t.Errorf("JSONL 导出不应含转发端点: %s", buf.String())
	}
}

// ---- ADR-0051 应用级通知 ----

func TestNotificationsPeek(t *testing.T) {
	h := newHarness(t)
	h.srv.deps.Notify = notify.New()
	h.srv.PublishNotify("discover_failed", notify.Warning, "探测不到 .ssh/", time.Time{})

	call := func() ([]any, float64) {
		resp, body := doJSON(t, "GET", h.ts.URL+"/api/notifications", nil, nil)
		expectStatus(t, resp, 200, body)
		notices, _ := body["notices"].([]any)
		unread, _ := body["unread"].(float64)
		return notices, unread
	}
	n1, u1 := call()
	if len(n1) != 1 || u1 != 1 {
		t.Fatalf("first peek: len=%d unread=%v", len(n1), u1)
	}
	n2, u2 := call()
	if len(n2) != 1 || u2 != 1 {
		t.Fatalf("peek consumed state: len=%d unread=%v", len(n2), u2)
	}
}
