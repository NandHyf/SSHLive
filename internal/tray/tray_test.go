package tray

import (
	"errors"
	"strings"
	"testing"
)

func TestShouldConfirm(t *testing.T) {
	cases := []struct {
		active, channels int
		want             bool
	}{
		{0, 0, false},
		{1, 0, true},
		{0, 1, true},
		{3, 5, true},
	}
	for _, c := range cases {
		if got := shouldConfirm(c.active, c.channels); got != c.want {
			t.Errorf("shouldConfirm(%d, %d) = %v, want %v", c.active, c.channels, got, c.want)
		}
	}
}

func TestExitDialogKeepsWebUIText(t *testing.T) {
	title, body := exitDialog("zh-hans", 2, 7)
	if title != "退出程序" {
		t.Fatalf("title = %q", title)
	}
	for _, want := range []string{
		"退出程序将关闭所有SSH连接",
		"当前仍有  2  个活跃连接和  7  个通道正在运行",
		"强行退出将导致所有后台任务与 SSH 会话中断",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body 缺少 %q:\n%s", want, body)
		}
	}
}

func TestExitDialogFallbackLanguage(t *testing.T) {
	title, body := exitDialog("unknown", 1, 0)
	if title != "Exit" || !strings.Contains(body, "  1  active connections") {
		t.Fatalf("未知语言应回落英文, 得 %q / %q", title, body)
	}
}

func TestBrowseError(t *testing.T) {
	got := browseError("zh-hans", errors.New("boom"))
	if !strings.Contains(got, "boom") || !strings.HasPrefix(got, "无法打开浏览器") {
		t.Fatalf("browseError = %q", got)
	}
}

func TestTextForMenuLabels(t *testing.T) {
	zh := textFor("zh-hans")
	if zh.openPanel != "打开面板" || zh.exit != "退出程序" {
		t.Fatalf("简中菜单文案错误: %+v", zh)
	}
	tw := textFor("zh-hant")
	if tw.openPanel != "開啟面板" || tw.exit != "退出程式" {
		t.Fatalf("繁中菜单文案错误: %+v", tw)
	}
}
