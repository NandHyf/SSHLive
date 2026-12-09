package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sshlive/internal/config"
	"sshlive/internal/instance"
)

// -w/--webui 端口值可空(§4.10):裸 flag → -webui=0;紧跟合法端口 → -webui=<port>。
func TestNormalizeWebuiFlag(t *testing.T) {
	// 期望输出用字符串比较,便于一眼看清归一化结果。
	check := func(args []string, want ...string) {
		t.Helper()
		got := normalizeWebuiFlag(args)
		if len(got) != len(want) {
			t.Errorf("normalizeWebuiFlag(%v) = %v, 期望 %v", args, got, want)
			return
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("normalizeWebuiFlag(%v) = %v, 期望 %v", args, got, want)
				return
			}
		}
	}
	check([]string{"-w"}, "-webui=0")
	check([]string{"--webui"}, "-webui=0")
	check([]string{"-w", "9000"}, "-webui=9000")            // 空格写法(本次修复)
	check([]string{"--webui", "9000"}, "-webui=9000")       // 长 flag 空格写法
	check([]string{"-w=9000"}, "-w=9000")                   // 等号写法原样保留
	check([]string{"-w", "0"}, "-webui=0")                  // 0=用配置/默认
	check([]string{"-w", "65535"}, "-webui=65535")          // 端口上界
	check([]string{"-w", "65536"}, "-webui=0", "65536")     // 越界值留给 flag 包报错
	check([]string{"-w", "abc"}, "-webui=0", "abc")         // 非法值保留可见
	check([]string{"-w", "--panel"}, "-webui=0", "--panel") // 后接 flag 不吞
	check([]string{"-webui", "9000"}, "-webui", "9000")     // 长形式不带等号:flag 包原生解析
}

// 端口优先级(help 承诺):CLI 显式 > cfg.WebUIPort > 8534;主机取 cfg.Listen。
func TestListenBase(t *testing.T) {
	cfg := config.Default() // Listen 127.0.0.1:8534, WebUIPort 8534
	if got := listenBase(cfg, 9000); got != "http://127.0.0.1:9000" {
		t.Errorf("CLI 显式端口应生效, 得 %q", got)
	}
	if got := listenBase(cfg, 0); got != "http://127.0.0.1:8534" {
		t.Errorf("未显式时应取配置端口, 得 %q", got)
	}
	// C1-a:主机来自 Listen,端口来自 WebUIPort(不读 Listen 自带的端口)。
	cfg.Listen = "192.168.1.5:7001"
	cfg.WebUIPort = 8534
	if got := listenBase(cfg, 0); got != "http://192.168.1.5:8534" {
		t.Errorf("端口应取 WebUIPort 而非 Listen 里的端口, 得 %q", got)
	}
	cfg.WebUIPort = 9000
	if got := listenBase(cfg, 0); got != "http://192.168.1.5:9000" {
		t.Errorf("显式配置的 WebUIPort 应生效, 得 %q", got)
	}
}

// 展示文案用 localhost 代替回环 IP;非回环监听原样显示。
func TestDisplayBase(t *testing.T) {
	if got := displayBase("http://127.0.0.1:8534"); got != "http://localhost:8534" {
		t.Errorf("回环应显示为 localhost, 得 %q", got)
	}
	if got := displayBase("http://192.168.1.5:7001"); got != "http://192.168.1.5:7001" {
		t.Errorf("非回环应原样显示, 得 %q", got)
	}
}

// usage 覆盖 ADR-0026/0070 完整外部面:五个子命令 + 六个 flag(flag token 在三语言 help 中一致)。
func TestUsageCoversAllCommands(t *testing.T) {
	var buf bytes.Buffer
	usage(&buf)
	data := buf.String()
	for _, token := range []string{
		"start", "shutdown", "set-passwd", "change-passwd",
		"-b/--browse", "-s/--status", "-p/--panel", "-v/--version", "-h/--help", "-l/--list-api",
	} {
		if !strings.Contains(data, token) {
			t.Errorf("usage 缺少 %s 说明", token)
		}
	}
	if strings.Contains(data, "-w/--webui") {
		t.Error("usage 不应再出现根 -w/--webui(ADR-0026 已移除)")
	}
}

// 三语言 help 与文案齐备(cliTexts 每个语种字段非空)。
func TestCliTextsComplete(t *testing.T) {
	for lang, text := range cliTexts {
		if text.Help == "" || text.ErrRootWebui == "" || text.ErrExtraArg == "" || text.ErrBackendDown == "" ||
			text.ErrShutdownTimeout == "" || text.ErrConfigLoad == "" || text.MsgShutdownOK == "" || text.MsgBrowseOK == "" {
			t.Errorf("语种 %s 文案字段缺失", lang)
		}
		for _, token := range []string{"start", "shutdown", "set-passwd", "change-passwd", "-b/--browse", "-s/--status", "-p/--panel"} {
			if !strings.Contains(text.Help, token) {
				t.Errorf("语种 %s help 缺少 %s", lang, token)
			}
		}
	}
}

// 根 -w/--webui 被拒绝(ADR-0026),含 -w=<port> 形式。
func TestRootWebuiRejected(t *testing.T) {
	cases := [][]string{
		{"-w"},
		{"--webui"},
		{"-w=9000"},
		{"--webui=9000"},
		{"-s", "-w"}, // 与其他 flag 共存也应被拦截
	}
	for _, args := range cases {
		if !hasRootWebuiFlag(args) {
			t.Errorf("hasRootWebuiFlag(%v) 应为 true", args)
		}
	}
	// run() 在子命令分派之后才调用本函数,start -w 不会走到这里(由 runStart 归一化处理)。
	for _, args := range [][]string{{"-s"}, {"-b"}, {}, {"-panel"}} {
		if hasRootWebuiFlag(args) {
			t.Errorf("hasRootWebuiFlag(%v) 应为 false", args)
		}
	}
}

// 未知子命令不应被解析为 flag:run 对未认识的首参交由 flag 包处理(返回非 0)。
func TestRunRejectsUnknownSubcommand(t *testing.T) {
	// shutdown 之后多余参数 / 未知子命令都不是有效动作;flag 包解析返回错误码 2。
	if code := run([]string{"bogus"}); code == 0 {
		t.Error("未知命令应返回非 0")
	}
}

// 子命令多余参数必须拒绝而非静默执行:尤其避免 `shutdown <拼错参数>` 仍关停 Manager。
func TestSubcommandsRejectExtraArgs(t *testing.T) {
	for _, name := range []string{"shutdown", "set-passwd", "change-passwd"} {
		if code := run([]string{name, "stray"}); code != 2 {
			t.Errorf("run(%s stray) = %d, want 2", name, code)
		}
	}
}

// 配置损坏必须返回 error,不能被当作「未运行」(避免把损坏配置误判为后端未运行)。
func TestRunningBaseDistinguishesConfigError(t *testing.T) {
	dir := t.TempDir()
	// 不断言 ok:本机可能已有 Manager 在默认端口运行,这里只关心配置加载不报错。
	if _, _, err := runningBase(dir); err != nil {
		t.Fatalf("空目录配置加载不应报错: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := runningBase(dir); err == nil {
		t.Errorf("损坏配置应返回错误,实际 ok=%v", ok)
	}
}

// ADR-0041:conduit 内置兜底的纯决策接缝(在线/需启动/DEGRADED/未就绪/缺端点)。
func TestResolveConduitEndpoint(t *testing.T) {
	cases := []struct {
		name       string
		meta       conduitMeta
		readErr    error
		wantEP     string
		wantStart  bool
		wantErrStr string
	}{
		{name: "read fail -> needs start", readErr: fmt.Errorf("refused"), wantStart: true},
		{name: "READY", meta: conduitMeta{Lifecycle: "READY", ConduitEndpoint: `\.\pipe\x`}, wantEP: `\.\pipe\x`},
		{name: "READY but no endpoint", meta: conduitMeta{Lifecycle: "READY"}, wantErrStr: "未启用 conduit 端点"},
		{name: "DEGRADED", meta: conduitMeta{Lifecycle: "DEGRADED"}, wantErrStr: "DEGRADED"},
		{name: "INITIALIZING", meta: conduitMeta{Lifecycle: "INITIALIZING"}, wantErrStr: "未就绪"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ep, start, err := resolveConduitEndpoint(c.meta, c.readErr)
			if ep != c.wantEP || start != c.wantStart {
				t.Errorf("ep=%q start=%v, want %q/%v", ep, start, c.wantEP, c.wantStart)
			}
			if c.wantErrStr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErrStr) {
					t.Errorf("err=%v, want contains %q", err, c.wantErrStr)
				}
			} else if err != nil {
				t.Errorf("unexpected err: %v", err)
			}
		})
	}
}

// ADR-0055:resolveBase 在实例文件失效(health 不通/id 不符/data_dir 不符)时回退固定端口。
func TestResolveBaseFallback(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.WebUIPort = 8534
	want := listenBase(cfg, 0)

	// 无实例文件 → 固定端口
	if got := resolveBase(dir, cfg, 0); got != want {
		t.Fatalf("无实例文件: got %s, want %s", got, want)
	}

	// 实例文件存在但 health 不通 → 固定端口
	if err := instance.Write(dir, instance.Info{
		InstanceID: "id", Listen: "127.0.0.1:1", DataDir: dir,
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveBase(dir, cfg, 0); got != want {
		t.Fatalf("health 不通: got %s, want %s", got, want)
	}
}

// ADR-0055:有效实例文件(health instance_id + meta data_dir 均匹配)时走实际监听地址。
func TestResolveBaseUsesInstanceFile(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.WebUIPort = 8534

	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"instance_id":"inst-match"}`))
	})
	mux.HandleFunc("/api/meta", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data_dir":%q}`, dir)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	listen := strings.TrimPrefix(ts.URL, "http://")
	if err := instance.Write(dir, instance.Info{
		InstanceID: "inst-match", Listen: listen, DataDir: dir,
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveBase(dir, cfg, 0); got != ts.URL {
		t.Fatalf("应按实例文件联通: got %s, want %s", got, ts.URL)
	}

	// instance_id 不符 → 回退固定端口
	if err := instance.Write(dir, instance.Info{
		InstanceID: "other", Listen: listen, DataDir: dir,
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveBase(dir, cfg, 0); got != listenBase(cfg, 0) {
		t.Fatalf("id 不符应回退: got %s", got)
	}
}
