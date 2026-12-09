package instance

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWriteReadRemove(t *testing.T) {
	dir := t.TempDir()
	info := Info{InstanceID: "abc123", Listen: "127.0.0.1:8535", DataDir: dir, StartedAt: 1234}
	if err := Write(dir, info); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got != info {
		t.Fatalf("round trip: got %+v, want %+v", got, info)
	}
	st, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		t.Fatalf("实例文件权限过宽: %v", st.Mode().Perm())
	}
	if err := Write(dir, Info{InstanceID: "next", Listen: "127.0.0.1:8536"}); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	got, _ = Read(dir)
	if got.InstanceID != "next" {
		t.Fatalf("rewrite 未生效: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".tmp")); !os.IsNotExist(err) {
		t.Fatalf("残留临时文件: %v", err)
	}
	if err := Remove(dir); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := Remove(dir); err != nil {
		t.Fatalf("Remove 幂等: %v", err)
	}
	if _, err := Read(dir); !os.IsNotExist(err) {
		t.Fatalf("删除后 Read 应 not exist: %v", err)
	}
}

func TestNewIDUnique(t *testing.T) {
	a, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	if a == "" || b == "" || a == b {
		t.Fatalf("实例 id 应非空且不同: %q %q", a, b)
	}
}
