package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"sshlive/internal/auth"
	"sshlive/internal/config"
	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/hosts"
	"sshlive/internal/logging"
	"sshlive/internal/state"
)

// 非回环 + auth 的测试服务器(httptest 仍监听回环,但 ListenOverride 让中间件按非回环处理)。
func newAuthHarness(t *testing.T) (*httptest.Server, *auth.Manager) {
	t.Helper()
	dir := t.TempDir()
	bus := events.New()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.APIToken = "test-bearer-token"
	am, err := auth.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pool := connections.New("C:/fake/ssh.exe", 30, 3)
	cfgMgr := config.NewManager(cfg, dir)
	st := state.New(bus, pool, cfgMgr)
	st.SetDevices([]hosts.Device{})
	srv := New(Deps{
		Version: "test", Dir: dir, Config: cfgMgr, Store: store, State: st, Bus: bus,
		ListenOverride: "192.168.1.5:8534", // 非回环,触发鉴权
		Auth:           am,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); srv.hub.stop(); store.Close() })
	return ts, am
}

func TestAuthStatusAndSetupFlow(t *testing.T) {
	ts, am := newAuthHarness(t)

	// auth/status 免鉴权,初始 UNINITIALIZED
	resp, m := doJSON(t, "GET", ts.URL+"/api/auth/status", nil, nil)
	expectStatus(t, resp, 200, m)
	if m["state"] != "UNINITIALIZED" || m["loopback"] != false {
		t.Fatalf("auth/status 不符: %+v", m)
	}

	// 未登录访问设备列表 → 401
	resp, m = doJSON(t, "GET", ts.URL+"/api/devices", nil, nil)
	expectStatus(t, resp, 401, m)

	// setup 两次不一致 → 400
	resp, m = doJSON(t, "POST", ts.URL+"/api/setup",
		map[string]any{"password": "p1", "confirm": "p2"}, nil)
	expectStatus(t, resp, 400, m)

	// setup 成功(免鉴权),返回 Set-Cookie
	resp, m = doJSON(t, "POST", ts.URL+"/api/setup",
		map[string]any{"password": "mypassword", "confirm": "mypassword"}, nil)
	expectStatus(t, resp, 200, m)
	if am.Status() != auth.Ready {
		t.Fatal("setup 后应 READY")
	}

	// 用 Bearer 仍可访问(agent 兼容)
	resp, m = doJSON(t, "GET", ts.URL+"/api/devices", nil,
		map[string]string{"Authorization": "Bearer test-bearer-token"})
	expectStatus(t, resp, 200, m)

	// 无凭证访问 → 401
	resp, m = doJSON(t, "GET", ts.URL+"/api/devices", nil, nil)
	expectStatus(t, resp, 401, m)

	// login 错误密码 → 401
	resp, m = doJSON(t, "POST", ts.URL+"/api/login", map[string]any{"password": "wrong"}, nil)
	expectStatus(t, resp, 401, m)

	// login 正确 → 200 + cookie
	resp, m = doJSON(t, "POST", ts.URL+"/api/login", map[string]any{"password": "mypassword"}, nil)
	expectStatus(t, resp, 200, m)
	cookies := resp.Cookies()
	found := false
	for _, c := range cookies {
		if c.Name == "sshlive_session" && c.Value != "" {
			found = true
		}
	}
	if !found {
		t.Fatal("login 应下发 sshlive_session cookie")
	}

	// cookie 访问设备列表 → 200
	resp, m = doJSON(t, "GET", ts.URL+"/api/devices", nil,
		map[string]string{"Cookie": cookies[0].Name + "=" + cookies[0].Value})
	expectStatus(t, resp, 200, m)
}

func TestPasswdInvalidatesOldCookie(t *testing.T) {
	ts, am := newAuthHarness(t)
	_ = am.Setup("oldpw")
	// 登录拿 cookie
	resp, m := doJSON(t, "POST", ts.URL+"/api/login", map[string]any{"password": "oldpw"}, nil)
	expectStatus(t, resp, 200, m)
	cookie := resp.Cookies()[0]

	// 改密码(带 cookie)
	resp, m = doJSON(t, "POST", ts.URL+"/api/passwd",
		map[string]any{"old": "oldpw", "new": "newpw", "confirm": "newpw"},
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	expectStatus(t, resp, 200, m)

	// 旧 cookie 失效
	resp, m = doJSON(t, "GET", ts.URL+"/api/devices", nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	expectStatus(t, resp, 401, m)

	// 新密码可登录
	resp, m = doJSON(t, "POST", ts.URL+"/api/login", map[string]any{"password": "newpw"}, nil)
	expectStatus(t, resp, 200, m)
}

// ADR-0058:非回环下静态资源免 token,API 仍强制凭证。
func TestStaticAssetsSkipTokenOnNonLoopback(t *testing.T) {
	dir := t.TempDir()
	bus := events.New()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.APIToken = "test-bearer-token"
	srv := New(Deps{
		Version: "test", Dir: dir, Config: config.NewManager(cfg, dir), Store: store, Bus: bus,
		ListenOverride: "192.168.1.5:8534",
		WebFS:          fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("WEBUI_OK")}},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); srv.hub.stop(); store.Close() })

	get := func(path, host string) (*http.Response, string) {
		req, err := http.NewRequest("GET", ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(body)
	}

	resp, body := get("/", "192.168.1.5:8534")
	if resp.StatusCode != 200 || !strings.Contains(body, "WEBUI_OK") {
		t.Fatalf("静态首页应免 token 返回 200, got %d %q", resp.StatusCode, body)
	}
	resp, _ = get("/api/devices", "192.168.1.5:8534")
	if resp.StatusCode != 401 {
		t.Fatalf("API 无凭证应 401, got %d", resp.StatusCode)
	}
}

// ADR-0057:非回环直连时,trusted-hosts 显式放行 Host/Origin,不改变 token 要求。
func TestTrustedHostsAllowlist(t *testing.T) {
	dir := t.TempDir()
	bus := events.New()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.APIToken = "test-bearer-token"
	cfg.TrustedHosts = []string{"sshlive.example.com"}
	am, err := auth.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pool := connections.New("C:/fake/ssh.exe", 30, 3)
	cfgMgr := config.NewManager(cfg, dir)
	st := state.New(bus, pool, cfgMgr)
	st.SetDevices([]hosts.Device{})
	srv := New(Deps{
		Version: "test", Dir: dir, Config: cfgMgr, Store: store, State: st, Bus: bus,
		ListenOverride: "192.168.1.5:8534", Auth: am,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); srv.hub.stop(); store.Close() })

	requestWithHost := func(host string) (*http.Response, map[string]any) {
		req, err := http.NewRequest("GET", ts.URL+"/api/devices", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host // Header["Host"] 不会覆盖 Request.Host
		req.Header.Set("Authorization", "Bearer test-bearer-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return resp, m
	}

	resp, m := requestWithHost("other.example.com:8534")
	expectStatus(t, resp, 403, m)

	resp, m = requestWithHost("sshlive.example.com:8534")
	expectStatus(t, resp, 200, m)
}

// ADR-0056:新密码与旧密码相同必须被拒绝(前后端同规则)。
func TestPasswdRejectsSamePassword(t *testing.T) {
	ts, am := newAuthHarness(t)
	_ = am.Setup("samepw")
	resp, m := doJSON(t, "POST", ts.URL+"/api/login", map[string]any{"password": "samepw"}, nil)
	expectStatus(t, resp, 200, m)
	cookie := resp.Cookies()[0]

	resp, m = doJSON(t, "POST", ts.URL+"/api/passwd",
		map[string]any{"old": "samepw", "new": "samepw", "confirm": "samepw"},
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	expectStatus(t, resp, 400, m)
	if m["code"] != "E_PASSWORD_MISMATCH" {
		t.Fatalf("同密码应 E_PASSWORD_MISMATCH, got %+v", m)
	}
}

func TestLoopbackSkipsPasswordAuth(t *testing.T) {
	// 默认回环 harness:即使 Auth 有密码,也不要求凭证(回环零交互)。
	h := newHarness(t)
	resp, m := doJSON(t, "GET", h.ts.URL+"/api/devices", nil, nil)
	expectStatus(t, resp, 200, m)
}

// 确认 strings 包被用到(避免未使用 import);保留一个 smoke 断言。
var _ = strings.TrimSpace

// ADR-0072 ②/HOST-01:hostOnly/isLoopbackHost 与 valid.NormalizeHost 同口径。
func TestHostOnlyNormalizesCaseAndTrailingDot(t *testing.T) {
	for in, want := range map[string]string{
		"LOCALHOST:8534":  "localhost",
		"localhost.:8534": "localhost",
		"[::1]:8534":      "::1",
		"10.0.0.7:22":     "10.0.0.7",
		"LOCALHOST":       "localhost",
	} {
		if got := hostOnly(in); got != want {
			t.Errorf("hostOnly(%q)=%q, 期望 %q", in, got, want)
		}
	}
	for _, h := range []string{"LOCALHOST", "localhost.", "LOCALHOST."} {
		if !isLoopbackHost(h) {
			t.Errorf("isLoopbackHost(%q) 应为 true", h)
		}
	}
	if isLoopbackHost("example.com") {
		t.Error("isLoopbackHost(example.com) 应为 false")
	}
}
