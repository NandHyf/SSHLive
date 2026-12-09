package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"sshlive/internal/config"
	"sshlive/internal/events"
)

// ADR-0063:第 3 次失败起返回 423 + E_LOCKED + 固定解锁时间戳,正确密码也被拒。
func TestLoginLockoutResponse(t *testing.T) {
	ts, _ := newAuthHarness(t)
	resp, _ := doJSON(t, "POST", ts.URL+"/api/setup",
		map[string]any{"password": "secret", "confirm": "secret"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup 应成功,得 %d", resp.StatusCode)
	}

	for i := 1; i <= 3; i++ {
		resp, body := doJSON(t, "POST", ts.URL+"/api/login",
			map[string]any{"password": "wrong"}, nil)
		if i < 3 {
			if resp.StatusCode != http.StatusUnauthorized || body["code"] != "E_BAD_PASSWORD" {
				t.Fatalf("第 %d 次失败应 401/E_BAD_PASSWORD,得 %d/%v", i, resp.StatusCode, body["code"])
			}
			continue
		}
		if resp.StatusCode != http.StatusLocked || body["code"] != "E_LOCKED" {
			t.Fatalf("第 3 次失败应 423/E_LOCKED,得 %d/%v", resp.StatusCode, body["code"])
		}
		if _, ok := body["locked_until"].(string); !ok {
			t.Fatalf("锁定响应应带 locked_until 字符串,得 %v", body)
		}
	}

	resp, body := doJSON(t, "POST", ts.URL+"/api/login",
		map[string]any{"password": "secret"}, nil)
	if resp.StatusCode != http.StatusLocked || body["code"] != "E_LOCKED" {
		t.Fatalf("锁定期正确密码也应被拒,得 %d/%v", resp.StatusCode, body["code"])
	}
}

// ADR-0064:auth_enabled 开启后,回环监听也必须校验静态 token。
func TestAuthEnabledRequiresTokenOnLoopback(t *testing.T) {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:8534"
	cfg.APIToken = "token-a"
	cfg.AuthEnabled = true
	srv := &Server{deps: Deps{Config: config.NewManager(cfg, "")}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := srv.authMiddleware(next)

	req := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	req.Host = "127.0.0.1:8534"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401,得 %d", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	req2.Host = "127.0.0.1:8534"
	req2.Header.Set("Authorization", "Bearer token-a")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("带正确 token 应 200,得 %d", rec2.Code)
	}
}

// ADR-0064:只有 trusted_proxies 内的来源才采纳 X-Forwarded-Host。
func TestTrustedProxyForwardedHost(t *testing.T) {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:8534"
	cfg.TrustedHosts = []string{"alice.example.com"}
	cfg.TrustedProxies = []string{"127.0.0.1"}
	srv := &Server{deps: Deps{Config: config.NewManager(cfg, "")}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := srv.authMiddleware(next)

	req := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	req.Host = "127.0.0.1:8534"
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Forwarded-Host", "alice.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("可信代理 + 白名单域名应 200,得 %d", rec.Code)
	}

	// ADR-0066:可信代理的 X-Forwarded-Host 自动学习,无需先写进 trusted-hosts。
	learned := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	learned.Host = "127.0.0.1:8534"
	learned.RemoteAddr = "127.0.0.1:12345"
	learned.Header.Set("X-Forwarded-Host", "new.example.com")
	recLearned := httptest.NewRecorder()
	h.ServeHTTP(recLearned, learned)
	if recLearned.Code != http.StatusOK {
		t.Fatalf("可信代理应自动学习 X-Forwarded-Host,得 %d", recLearned.Code)
	}

	// 非可信来源伪造 X-Forwarded-Host 不生效,仍按 r.Host 校验。
	forged := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	forged.Host = "evil.example.com"
	forged.RemoteAddr = "8.8.8.8:12345"
	forged.Header.Set("X-Forwarded-Host", "alice.example.com")
	recForged := httptest.NewRecorder()
	h.ServeHTTP(recForged, forged)
	if recForged.Code != http.StatusForbidden {
		t.Fatalf("非可信来源伪造转发头应被拒,得 %d", recForged.Code)
	}

	// 不配置 trusted_proxies 时转发头被忽略,仍按 r.Host 校验。
	cfg2 := config.Default()
	cfg2.Listen = "127.0.0.1:8534"
	srv2 := &Server{deps: Deps{Config: config.NewManager(cfg2, "")}}
	ignored := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	ignored.Host = "127.0.0.1:8534"
	ignored.RemoteAddr = "127.0.0.1:12345"
	ignored.Header.Set("X-Forwarded-Host", "evil.example.com")
	recIgnored := httptest.NewRecorder()
	srv2.authMiddleware(next).ServeHTTP(recIgnored, ignored)
	if recIgnored.Code != http.StatusOK {
		t.Fatalf("未信任代理应忽略 X-Forwarded-Host,得 %d", recIgnored.Code)
	}
}

// ADR-0064:Secure cookie 依可信代理的 X-Forwarded-Proto,而非 r.TLS。
func TestEffectiveSecureFromForwardedProto(t *testing.T) {
	cfg := config.Default()
	cfg.TrustedProxies = []string{"127.0.0.1"}
	srv := &Server{deps: Deps{Config: config.NewManager(cfg, "")}}

	trusted := httptest.NewRequest(http.MethodGet, "/", nil)
	trusted.RemoteAddr = "127.0.0.1:12345"
	trusted.Header.Set("X-Forwarded-Proto", "https")
	if !srv.effectiveSecure(trusted) {
		t.Fatal("可信代理 + X-Forwarded-Proto: https 应判为 Secure")
	}

	untrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	untrusted.RemoteAddr = "8.8.8.8:12345"
	untrusted.Header.Set("X-Forwarded-Proto", "https")
	if srv.effectiveSecure(untrusted) {
		t.Fatal("非可信代理的 X-Forwarded-Proto 不应被采纳")
	}
}

// ADR-0066:reverse_proxy 预设 + 可信代理免 token;非可信来源仍需 token。
func TestReverseProxyPresetAndNoToken(t *testing.T) {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:8534"
	cfg.APIToken = "token-a"
	cfg.ReverseProxy = true
	cfg.DisableBuiltinLogin = true
	cfg.TrustedProxyNoToken = true
	srv := &Server{deps: Deps{Config: config.NewManager(cfg, "")}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := srv.authMiddleware(next)

	trusted := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	trusted.Host = "127.0.0.1:8534"
	trusted.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, trusted)
	if rec.Code != http.StatusOK {
		t.Fatalf("可信代理来源应免 token 通过,得 %d", rec.Code)
	}

	untrusted := httptest.NewRequest(http.MethodGet, "/api/devices", nil)
	untrusted.Host = "127.0.0.1:8534"
	untrusted.RemoteAddr = "8.8.8.8:12345"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, untrusted)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("非可信来源仍需 token,得 %d", rec2.Code)
	}
}

// ADR-0066:子路径部署注入前端基址、改写静态资源 URL,cookie Path 跟随 base_path。
func TestBasePathInjectionAndCookiePath(t *testing.T) {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:8534"
	cfg.BasePath = "/alice"
	fsys := fstest.MapFS{"index.html": &fstest.MapFile{
		Data: []byte("<html><head></head><body><script src=\"./assets/a.js\"></script></body></html>"), // Vite base:'./'(ADR-0071/CQ-11)
	}}
	srv := New(Deps{Version: "test", Dir: t.TempDir(), Config: config.NewManager(cfg, ""), WebFS: fsys, Bus: events.New()})
	defer srv.hub.stop()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "127.0.0.1:8534"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, `window.__SSHLIVE_BASE__="/alice"`) {
		t.Fatalf("index.html 应注入基址: %s", body)
	}
	// ADR-0071/CQ-11:死分支已删除。产物是相对路径 ./assets/*,后端只注入基址,
	// 前缀由前端读 window.__SSHLIVE_BASE__ 处理,不再对 "/assets/" 做 ReplaceAll。
	if !strings.Contains(body, `src="./assets/a.js"`) {
		t.Fatalf("相对资源 URL 应保持不变: %s", body)
	}
	if got := srv.cookiePath(); got != "/alice" {
		t.Fatalf("cookie Path 应为 /alice,得 %q", got)
	}
}

// ADR-0067:仅 reverse_proxy 预设下放行 same-site,cross-site 始终拒绝。
func TestSecFetchSiteSameSiteOnlyUnderReverseProxy(t *testing.T) {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:8534"
	cfgMgr := config.NewManager(cfg, "")
	srv := &Server{deps: Deps{Config: cfgMgr}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	request := func(sfs string) int {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "127.0.0.1:8534"
		req.Header.Set("Sec-Fetch-Site", sfs)
		rec := httptest.NewRecorder()
		srv.authMiddleware(next).ServeHTTP(rec, req)
		return rec.Code
	}

	if code := request("same-site"); code != http.StatusForbidden {
		t.Fatalf("非反代模式下 same-site 应 403,得 %d", code)
	}
	_ = cfgMgr.Update(func(s *config.Snapshot) error { s.ReverseProxy = true; return nil })
	if code := request("same-site"); code != http.StatusOK {
		t.Fatalf("反代模式下 same-site 应放行,得 %d", code)
	}
	if code := request("cross-site"); code != http.StatusForbidden {
		t.Fatalf("cross-site 应始终 403,得 %d", code)
	}
	if code := request("same-origin"); code != http.StatusOK {
		t.Fatalf("same-origin 应始终放行,得 %d", code)
	}
}

// 锁定期只约束登录,不约束改密码;改密码的旧密码错误也不计入失败计数。
func TestPasswdUnaffectedByLoginLockout(t *testing.T) {
	ts, _ := newAuthHarness(t)
	resp, _ := doJSON(t, "POST", ts.URL+"/api/setup",
		map[string]any{"password": "secret", "confirm": "secret"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup 应成功,得 %d", resp.StatusCode)
	}

	// 先登录拿 cookie,再触发登录锁定(锁定期 cookie 仍有效,但登录接口会拒绝)。
	resp, _ = doJSON(t, "POST", ts.URL+"/api/login",
		map[string]any{"password": "secret"}, nil)
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) == 0 {
		t.Fatalf("登录应成功并下发 cookie,得 %d", resp.StatusCode)
	}
	cookie := resp.Cookies()[0]
	for i := 1; i <= 3; i++ {
		resp, _ = doJSON(t, "POST", ts.URL+"/api/login",
			map[string]any{"password": "wrong"}, nil)
		if i == 3 && resp.StatusCode != http.StatusLocked {
			t.Fatalf("第 3 次登录失败应锁定,得 %d", resp.StatusCode)
		}
	}

	// 锁定期改密码仍应成功(登录锁定只约束登录接口)。
	headers := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}
	resp, body := doJSON(t, "POST", ts.URL+"/api/passwd",
		map[string]any{"old": "secret", "new": "fresh", "confirm": "fresh"}, headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("锁定期改密码应成功,得 %d/%v", resp.StatusCode, body)
	}

	// 旧 cookie 因 Generation+1 失效;用新密码重新登录拿新 cookie。
	resp, _ = doJSON(t, "POST", ts.URL+"/api/login",
		map[string]any{"password": "fresh"}, nil)
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) == 0 {
		t.Fatalf("新密码登录应成功,得 %d", resp.StatusCode)
	}
	newCookie := resp.Cookies()[0]
	headers = map[string]string{"Cookie": newCookie.Name + "=" + newCookie.Value}

	// 改密码的旧密码错误只返回 401,不返回 423,且不会加深登录锁定。
	resp, body = doJSON(t, "POST", ts.URL+"/api/passwd",
		map[string]any{"old": "wrong", "new": "fresh2", "confirm": "fresh2"}, headers)
	if resp.StatusCode != http.StatusUnauthorized || body["code"] != "E_BAD_PASSWORD" {
		t.Fatalf("改密码旧密码错误应 401/E_BAD_PASSWORD,得 %d/%v", resp.StatusCode, body)
	}
}
