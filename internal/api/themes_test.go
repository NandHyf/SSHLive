package api

import (
	"os"
	"path/filepath"
	"testing"

	"sshlive/internal/config"
)

// 写入用户主题文件(§8:themes/*.json 放入即列出)。
func seedTheme(t *testing.T, dir, filename, content string) {
	t.Helper()
	themesDir := filepath.Join(dir, "themes")
	if err := os.MkdirAll(themesDir, 0o755); err != nil {
		t.Fatalf("mkdir themes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(themesDir, filename), []byte(content), 0o600); err != nil {
		t.Fatalf("seed theme: %v", err)
	}
}

func themeIndex(t *testing.T, h *harness, name string) map[string]any {
	t.Helper()
	list := getArray(t, h.ts.URL+"/api/themes")
	for _, it := range list {
		if tm := it.(map[string]any); tm["name"] == name {
			return tm
		}
	}
	t.Fatalf("主题 %s 不在列表: %v", name, list)
	return nil
}

// 列表:内置 2 项 + 用户主题(ok/partial/fatal 三态)+ vars 增补(ADR-0016)。
func TestThemesList(t *testing.T) {
	h := newHarness(t)
	seedTheme(t, h.dir, "ocean.json", `{"name":"ocean","display":{"en-us":"Ocean"},
		"version":1,"vars":{"bg":"#001"},"requires":{"api_count":5}}`)
	seedTheme(t, h.dir, "heavy.json", `{"name":"heavy","display":{"en-us":"Heavy"},
		"requires":{"api_count":999}}`)
	seedTheme(t, h.dir, "broken.json", `{oops`)

	light := themeIndex(t, h, "default-light")
	if light["active"] != true || light["compatibility"].(map[string]any)["level"] != "ok" {
		t.Errorf("默认主题应为 active+ok: %v", light)
	}

	ocean := themeIndex(t, h, "ocean")
	if ocean["compatibility"].(map[string]any)["level"] != "ok" {
		t.Errorf("api_count 5<18 应 ok: %v", ocean)
	}
	if ocean["vars"].(map[string]any)["bg"] != "#001" {
		t.Errorf("用户主题 vars 应在列表项中: %v", ocean)
	}

	heavy := themeIndex(t, h, "heavy")
	comp := heavy["compatibility"].(map[string]any)
	if comp["level"] != "partial" || int(comp["count"].(float64)) != 999-len(routeTable) {
		t.Errorf("heavy 应 partial(差值): %v", comp)
	}

	broken := themeIndex(t, h, "broken")
	bc := broken["compatibility"].(map[string]any)
	if bc["level"] != "fatal" || bc["count"].(float64) != -1 {
		t.Errorf("解析失败应 fatal/-1: %v", bc)
	}
}

// 应用流程(Q6.3):部分兼容立即生效并持久化;致命仅报错不切换;内置切换。
func TestThemesApply(t *testing.T) {
	h := newHarness(t)
	seedTheme(t, h.dir, "ocean.json", `{"name":"ocean","display":{"en-us":"Ocean"},
		"vars":{"bg":"#001"},"requires":{"api_count":5}}`)
	seedTheme(t, h.dir, "broken.json", `{oops`)

	// partial → 立即生效
	resp, m := doJSON(t, "POST", h.ts.URL+"/api/themes/ocean/apply", nil, nil)
	expectStatus(t, resp, 200, m)
	if m["active"] != true || m["compatibility"].(map[string]any)["level"] != "ok" {
		t.Errorf("应用 ocean 应成功: %v", m)
	}
	got, _ := config.Load(h.dir)
	if got.Theme != "ocean" || got.ThemeCompatibility != 0 {
		t.Errorf("主题应持久化: theme=%q compat=%d", got.Theme, got.ThemeCompatibility)
	}

	// fatal → 200 + error,不切换
	respB, mb := doJSON(t, "POST", h.ts.URL+"/api/themes/broken/apply", nil, nil)
	expectStatus(t, respB, 200, mb)
	e := mb["error"].(map[string]any)
	if e["code"] != "E_THEME_FATAL" {
		t.Errorf("错误码应为 E_THEME_FATAL: %v", e)
	}
	got2, _ := config.Load(h.dir)
	if got2.Theme != "ocean" {
		t.Errorf("致命主题不应切换, 得 %q", got2.Theme)
	}

	// 内置切换 → active 移动
	respD, md := doJSON(t, "POST", h.ts.URL+"/api/themes/default-dark/apply", nil, nil)
	expectStatus(t, respD, 200, md)
	light := themeIndex(t, h, "default-light")
	if light["active"] != false {
		t.Errorf("切换后 default-light 不应再 active: %v", light)
	}

	// 不存在 → E_THEME_FATAL(无法解析)
	respX, mx := doJSON(t, "POST", h.ts.URL+"/api/themes/nope/apply", nil, nil)
	expectStatus(t, respX, 200, mx)
	if mx["error"].(map[string]any)["code"] != "E_THEME_FATAL" {
		t.Errorf("不存在主题应报 E_THEME_FATAL: %v", mx)
	}

	// 路径穿越防御 → 400
	respP, mp := doJSON(t, "POST", h.ts.URL+"/api/themes/..%2Fevil/apply", nil, nil)
	expectStatus(t, respP, 400, mp)
}
