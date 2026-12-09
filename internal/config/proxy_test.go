package config

import "testing"

func TestNormalizeBasePath(t *testing.T) {
	cases := map[string]string{
		"":           "",
		"/":          "",
		"alice":      "/alice",
		"/alice/":    "/alice",
		"/a/../b":    "",
		"/alice?x=1": "",
	}
	for in, want := range cases {
		if got := normalizeBasePath(in); got != want {
			t.Errorf("normalizeBasePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// ADR-0066:启动自检——警告与致命组合的边界。
func TestProxyDiagnostics(t *testing.T) {
	cfg := Default()
	cfg.AuthEnabled = true
	warnings, fatal := cfg.ProxyDiagnostics()
	if fatal != "" || len(warnings) == 0 {
		t.Fatalf("auth_enabled 但无 trusted_proxies 应告警: %v / %q", warnings, fatal)
	}

	cfg2 := Default()
	cfg2.TrustedProxyNoToken = true
	if _, fatal := cfg2.ProxyDiagnostics(); fatal == "" {
		t.Fatal("免 token 但无 trusted_proxies/reverse_proxy 应致命")
	}

	cfg3 := Default()
	cfg3.ReverseProxy = true
	cfg3.TrustedProxyNoToken = true
	cfg3.DisableBuiltinLogin = true
	if warnings, fatal := cfg3.ProxyDiagnostics(); fatal != "" || len(warnings) != 0 {
		t.Fatalf("预设组合应合法: %v / %q", warnings, fatal)
	}
}
