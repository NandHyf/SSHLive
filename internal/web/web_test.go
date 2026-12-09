package web

import (
	"io/fs"
	"testing"
)

// 防止 dist 路径或构建顺序断裂:embed 为空会让 WebUI 整体 404。
func TestDistContainsWebUIEntrypoint(t *testing.T) {
	d := Dist()
	for _, name := range []string{"index.html", "assets"} {
		if _, err := fs.Stat(d, name); err != nil {
			t.Fatalf("嵌入产物缺少 %s: %v", name, err)
		}
	}
	data, err := fs.ReadFile(d, "index.html")
	if err != nil {
		t.Fatalf("读取 index.html: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("index.html 为空")
	}
}
