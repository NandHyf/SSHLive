package hostdisc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sshlive/internal/hosts"
)

func TestCheckOnlyOnFileChange(t *testing.T) {
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls, changes := 0, 0
	c := New(dir, time.Hour, func(string) (*hosts.Result, error) {
		calls++
		return &hosts.Result{Devices: []hosts.Device{{Host: "h", Port: 22}}}, nil
	}, func([]hosts.Device) { changes++ }, nil)

	if c.Check() {
		t.Fatal("启动基线不应触发发现")
	}
	// 内容长度也变了,保证跨平台即使 mtime 精度粗也能识别。
	if err := os.WriteFile(kh, []byte("new-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.Check() {
		t.Fatal("文件变化后应触发发现")
	}
	if calls != 1 || changes != 1 {
		t.Fatalf("want 1 discover + 1 change, got %d / %d", calls, changes)
	}
	if c.Check() {
		t.Fatal("签名未再变化不应重复发现")
	}
	if calls != 1 {
		t.Fatalf("重复 Check 不应调用 discover, got %d", calls)
	}
}

func TestCheckOnCreateAndDelete(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	c := New(dir, time.Hour, func(string) (*hosts.Result, error) {
		calls++
		return &hosts.Result{Devices: []hosts.Device{}}, nil
	}, nil, nil)
	if c.Check() {
		t.Fatal("空目录基线不应触发")
	}
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(cfg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.Check() || calls != 1 {
		t.Fatalf("文件从无到有应触发, calls=%d", calls)
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if !c.Check() || calls != 2 {
		t.Fatalf("文件从有到无应触发, calls=%d", calls)
	}
}

func TestCheckFailureRollsBackAndRetries(t *testing.T) {
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls, applied, errs := 0, 0, 0
	c := New(dir, time.Hour, func(string) (*hosts.Result, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("read failed")
		}
		return &hosts.Result{Devices: []hosts.Device{}}, nil
	}, func([]hosts.Device) { applied++ }, func(error) { errs++ })

	if err := os.WriteFile(kh, []byte("bb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c.Check() {
		t.Fatal("发现失败不应报告成功")
	}
	if errs != 1 || applied != 0 {
		t.Fatalf("失败应只回调 onError: errs=%d applied=%d", errs, applied)
	}
	// 失败后签名回滚,下一 tick 应对同一变化重试。
	if !c.Check() {
		t.Fatal("回滚签名后应重试")
	}
	if applied != 1 || calls != 2 {
		t.Fatalf("重试成功应应用一次: calls=%d applied=%d", calls, applied)
	}
}

func TestStartStopIdempotent(t *testing.T) {
	c := New(t.TempDir(), 50*time.Millisecond,
		func(string) (*hosts.Result, error) { return &hosts.Result{}, nil }, nil, nil)
	c.Start()
	c.Stop()
	c.Stop() // 幂等
}
