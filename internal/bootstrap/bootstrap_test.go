package bootstrap

import (
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"sshlive/internal/api"
	"sshlive/internal/connections"
	"sshlive/internal/instance"
	"sshlive/internal/ipc"
)

// EvDropped 在 emit 内先打标再交下游;异常终止(EvDead)不打标。
func TestProperStopEmitter(t *testing.T) {
	var order []string
	emitter := properStopEmitter(
		func(ev connections.Event) { order = append(order, "emit:"+ev.Type) },
		func(key string) { order = append(order, "mark:"+key) },
	)
	emitter(connections.Event{Type: connections.EvDropped, DeviceKey: "1.2.3.4:22"})
	emitter(connections.Event{Type: connections.EvDead, DeviceKey: "5.6.7.8:22"})

	want := []string{"mark:1.2.3.4:22", "emit:dropped", "emit:dead"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("emit 顺序不符: got %v, want %v", order, want)
	}
}

// 组合根集成测试(进程内):Run 阻塞 → OnReady → 健康探测 → shutdown → Run 返回。
func TestRunReadyAndShutdown(t *testing.T) {
	dir := t.TempDir()
	ready := make(chan string, 1)
	done := make(chan error, 1)

	go func() {
		done <- Run(Options{
			Dir:     dir,
			Port:    -1, // 内核临时端口
			Version: "test",
			// 定位注入:绕开真实 ssh 二进制(组合根 DI 点)
			LocateSSH: func() (string, error) { return "C:/fake/ssh.exe", nil },
			OnReady:   func(listen string) { ready <- listen },
		})
	}()

	var listen string
	select {
	case listen = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("等待 OnReady 超时")
	}

	cli := ipc.NewClient("http://"+listen, "", 3*time.Second)

	// READY:健康与生命周期可见
	var meta struct {
		Lifecycle  string `json:"lifecycle"`
		Version    string `json:"version"`
		APIVersion int    `json:"api_version"`
		APICount   int    `json:"api_count"`
	}
	if err := cli.Get("/api/meta", &meta); err != nil {
		t.Fatalf("meta: %v", err)
	}
	if meta.Lifecycle != "READY" || meta.Version != "test" {
		t.Errorf("生命周期应为 READY, 得 %q;version %q", meta.Lifecycle, meta.Version)
	}
	if meta.APIVersion != api.APIVersion {
		t.Errorf("api_version 应为 %d, 得 %d", api.APIVersion, meta.APIVersion)
	}

	// ADR-0055:READY 后写本用户运行时实例文件,内容与 health/meta 一致
	info, err := instance.Read(dir)
	if err != nil {
		t.Fatalf("runtime instance file: %v", err)
	}
	if info.Listen != listen || info.DataDir != dir || info.InstanceID == "" {
		t.Errorf("实例文件内容不符: %+v (listen=%s)", info, listen)
	}
	var health struct {
		InstanceID string `json:"instance_id"`
	}
	if err := cli.Get("/api/health", &health); err != nil || health.InstanceID != info.InstanceID {
		t.Errorf("health instance_id 与实例文件不符: %+v err=%v", health, err)
	}
	if meta.APICount != 29 { // 19 基础 + ADR-0027 四条 + tunnels/release + logs/stats + logs/clear + ADR-0051 notifications + ADR-0073 logs/view + ADR-0074 logs/trim
		t.Errorf("api_count 应为 29, 得 %d", meta.APICount)
	}

	// ADR-0020:WebUI 产物挂根路径,/ 返回 index.html
	resp, err := http.Get("http://" + listen + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" ||
		!strings.Contains(string(body), "<div id=\"root\">") {
		t.Errorf("根路径应返回前端 index.html, 得 %d %q", resp.StatusCode, string(body[:min(len(body), 120)]))
	}

	// POST /api/shutdown → Run 返回(退出流程含连接回收与组件关停)
	var out struct {
		OK bool `json:"ok"`
	}
	if err := cli.Post("/api/shutdown", nil, &out); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run 返回错误: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("等待 Run 退出超时")
	}

	// 关停后端口不再服务(健康探测失败)
	if cli.Healthy() {
		t.Error("shutdown 后 Manager 应不再响应")
	}
	// ADR-0055:正常关停删除运行时实例文件
	if _, err := instance.Read(dir); !os.IsNotExist(err) {
		t.Errorf("shutdown 后实例文件应删除: %v", err)
	}
}

// SSH 定位失败 → DEGRADED:健康/查询可用,SSH 业务被拒(§13.4)。
func TestRunDegradedWhenSSHMissing(t *testing.T) {
	dir := t.TempDir()
	ready := make(chan string, 1)
	done := make(chan error, 1)

	go func() {
		done <- Run(Options{
			Dir:     dir,
			Port:    -1,
			Version: "test",
			LocateSSH: func() (string, error) {
				return "", errors.New("未找到 OpenSSH")
			},
			OnReady: func(listen string) { ready <- listen },
		})
	}()

	var listen string
	select {
	case listen = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("等待 OnReady 超时")
	}

	cli := ipc.NewClient("http://"+listen, "", 3*time.Second)

	var meta struct {
		Lifecycle string `json:"lifecycle"`
	}
	if err := cli.Get("/api/meta", &meta); err != nil {
		t.Fatalf("meta: %v", err)
	}
	if meta.Lifecycle != "DEGRADED" {
		t.Errorf("生命周期应为 DEGRADED, 得 %q", meta.Lifecycle)
	}

	// 查询可用
	if err := cli.Get("/api/devices", nil); err != nil {
		t.Errorf("DEGRADED 下查询应可用: %v", err)
	}

	// SSH 业务被拒(E_DEGRADED 软错误)
	var errResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := cli.Post("/api/tunnels",
		map[string]any{"host": "10.0.0.1", "port": 22}, &errResp); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if errResp.Error.Code != "E_DEGRADED" {
		t.Errorf("错误码应为 E_DEGRADED, 得 %q", errResp.Error.Code)
	}

	_ = cli.Post("/api/shutdown", nil, nil)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("等待 Run 退出超时")
	}
}

// 空闲超时自动退出(§13.6;IdleAfterOverride/TickIntervalOverride 注入短阈值与短节拍)。
func TestRunIdleAutoExit(t *testing.T) {
	dir := t.TempDir()
	done := make(chan error, 1)

	go func() {
		done <- Run(Options{
			Dir:                  dir,
			Port:                 -1,
			Version:              "test",
			LocateSSH:            func() (string, error) { return "C:/fake/ssh.exe", nil },
			IdleAfterOverride:    300 * time.Millisecond,
			TickIntervalOverride: 50 * time.Millisecond,
		})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run 返回错误: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("空闲退出未发生")
	}
}
