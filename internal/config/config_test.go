package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// M1 测试基线:临时数据目录,每个用例独立。
func newDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

func TestLoadMissingCreatesDefaultFile(t *testing.T) {
	dir := newDir(t)

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("缺文件 Load 不应报错(ADR-0004): %v", err)
	}
	def := Default()
	if cfg.Language != def.Language || cfg.WebUIPort != def.WebUIPort || cfg.Listen != def.Listen {
		t.Fatalf("默认值不符: %+v", cfg)
	}
	if cfg.APIToken == "" {
		t.Fatal("首次运行应生成 api_token")
	}

	// 缺省文件已补建,且字段完整
	path := filepath.Join(dir, "sshlive.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("首次运行应补建 sshlive.json: %v", err)
	}
}

// 首次运行生成的 token 在后续 Load 中保持稳定(客户端鉴权契约,D1)。
func TestTokenStableAcrossReloads(t *testing.T) {
	dir := newDir(t)

	first, err := Load(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	second, err := Load(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if first.APIToken == "" || first.APIToken != second.APIToken {
		t.Fatalf("token 应稳定: first=%q second=%q", first.APIToken, second.APIToken)
	}
}

// 字段级缺省合并:文件只写部分字段,其余取默认。
func TestPartialFileMergesDefaults(t *testing.T) {
	dir := newDir(t)
	partial := `{"language": "zh-hant", "webui-port": 9000, "hosts-alias": {"192.168.1.5:22": "NAS"}}`
	if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(partial), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Language != "zh-hant" {
		t.Errorf("显式 language 应生效, 得 %q", cfg.Language)
	}
	if cfg.WebUIPort != 9000 {
		t.Errorf("显式 webui-port 应生效, 得 %d", cfg.WebUIPort)
	}
	if cfg.HostsAlias["192.168.1.5:22"] != "NAS" {
		t.Errorf("hosts-alias 应生效: %+v", cfg.HostsAlias)
	}
	if cfg.Listen != Default().Listen {
		t.Errorf("未写的 listen 应取默认, 得 %q", cfg.Listen)
	}
	if cfg.ServerAliveInterval != 30 {
		t.Errorf("未写的 server-alive-interval 应取默认, 得 %d", cfg.ServerAliveInterval)
	}
	if cfg.IdleTimeout != -1 {
		t.Errorf("未写的 idle-timeout 应取默认 -1(常驻,ADR-0041), 得 %d", cfg.IdleTimeout)
	}
	if cfg.MaxWebUISessions != 0 {
		t.Errorf("未写的 max-webui-sessions 应取默认 0(不限制), 得 %d", cfg.MaxWebUISessions)
	}
	if cfg.ConduitBufferSeconds != 30 {
		t.Errorf("未写的 conduit-buffer-seconds 应取默认 30(ADR-0044), 得 %d", cfg.ConduitBufferSeconds)
	}
}

// conduit-buffer-seconds:1-3600 采纳,非法值按字段回落默认 30(ADR-0044)。
func TestConduitBufferSeconds(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{"下界", `{"conduit-buffer-seconds": 1}`, 1},
		{"上界", `{"conduit-buffer-seconds": 3600}`, 3600},
		{"零回落", `{"conduit-buffer-seconds": 0}`, 30},
		{"负数回落", `{"conduit-buffer-seconds": -1}`, 30},
		{"超上界回落", `{"conduit-buffer-seconds": 3601}`, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newDir(t)
			if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.ConduitBufferSeconds != tc.want {
				t.Errorf("conduit-buffer-seconds: want %d, got %d", tc.want, cfg.ConduitBufferSeconds)
			}
		})
	}
	// Validate 对越界值应明确报错(API 写路径口径)。
	for _, bad := range []int{0, -1, 3601} {
		cfg := Default()
		cfg.ConduitBufferSeconds = bad
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate 应拒绝 conduit-buffer-seconds=%d", bad)
		}
	}
	cfg := Default()
	cfg.ConduitBufferSeconds = 3600
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate 应接受上界 3600: %v", err)
	}
}

// host-discovery-interval:0=禁用,5-3600 采纳,非法值按字段回落默认 30(ADR-0053)。
func TestHostDiscoveryInterval(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{"未写取默认", `{}`, 30},
		{"禁用", `{"host-discovery-interval": 0}`, 0},
		{"下界", `{"host-discovery-interval": 5}`, 5},
		{"上界", `{"host-discovery-interval": 3600}`, 3600},
		{"低于下界回落", `{"host-discovery-interval": 4}`, 30},
		{"负数回落", `{"host-discovery-interval": -1}`, 30},
		{"超上界回落", `{"host-discovery-interval": 3601}`, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newDir(t)
			if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.HostDiscoveryInterval != tc.want {
				t.Errorf("host-discovery-interval: want %d, got %d", tc.want, cfg.HostDiscoveryInterval)
			}
		})
	}
	for _, bad := range []int{-1, 1, 4, 3601} {
		cfg := Default()
		cfg.HostDiscoveryInterval = bad
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate 应拒绝 host-discovery-interval=%d", bad)
		}
	}
	cfg := Default()
	cfg.HostDiscoveryInterval = 0
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate 应接受 0(禁用): %v", err)
	}
}

// max-webui-sessions:显式正整数/0 采纳,负数回落默认(ADR-0025)。
func TestMaxWebUISessions(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{"正整数", `{"max-webui-sessions": 5}`, 5},
		{"零=不限制", `{"max-webui-sessions": 0}`, 0},
		{"负数回落", `{"max-webui-sessions": -3}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newDir(t)
			if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.MaxWebUISessions != tc.want {
				t.Errorf("max-webui-sessions: want %d, got %d", tc.want, cfg.MaxWebUISessions)
			}
		})
	}
}

// 保留天数:-1=永不清除,1-3650 有效;旧 log-cleanup-enabled=false 迁移为 -1。
func TestLogCleanupConfig(t *testing.T) {
	for _, tc := range []struct {
		name      string
		raw       string
		retention int
		limit     int
		ratio     int
		notice    bool
	}{
		{"缺失字段取默认", `{}`, 90, 100, 80, false},
		{"永不清除", `{"log-retention-days": -1}`, -1, 100, 80, false},
		{"显式保留天数", `{"log-retention-days": 7}`, 7, 100, 80, false},
		{"旧开关 false 迁移", `{"log-cleanup-enabled": false}`, -1, 100, 80, false},
		{"旧开关 false + 显式天数仍迁为永不清除", `{"log-cleanup-enabled": false, "log-retention-days": 7}`, -1, 100, 80, false},
		{"非法 0 回落", `{"log-retention-days": 0}`, 90, 100, 80, false},
		{"超上限回落", `{"log-retention-days": 99999}`, 90, 100, 80, false},
		{"体积禁用", `{"log-size-limit-mib": -1}`, 90, -1, 80, false},
		{"体积显式与比例 0", `{"log-size-limit-mib": 256, "log-size-keep-ratio": 0}`, 90, 256, 0, false},
		{"体积非法 0 回落", `{"log-size-limit-mib": 0}`, 90, 100, 80, false},
		{"比例非法 100 回落", `{"log-size-keep-ratio": 100}`, 90, 100, 80, false},
		{"一次性标记", `{"log-size-trim-notice-shown": true}`, 90, 100, 80, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newDir(t)
			if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.LogRetentionDays != tc.retention {
				t.Fatalf("got retention=%d, want %d", cfg.LogRetentionDays, tc.retention)
			}
			if cfg.LogSizeLimitMiB != tc.limit || cfg.LogSizeKeepRatio != tc.ratio ||
				cfg.LogSizeTrimNoticeShown != tc.notice {
				t.Fatalf("got size=%d ratio=%d notice=%v, want %d/%d/%v",
					cfg.LogSizeLimitMiB, cfg.LogSizeKeepRatio, cfg.LogSizeTrimNoticeShown,
					tc.limit, tc.ratio, tc.notice)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

// 非法字段值按字段回落默认(ADR-0004 补充规则),不报错。
func TestInvalidValuesFallBack(t *testing.T) {
	dir := newDir(t)
	bad := `{"language": "fr", "webui-port": 0, "server-alive-interval": -5, "listen": "no-colon"}`
	if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(bad), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("load 不应因非法值报错: %v", err)
	}
	if cfg.Language != "en-us" {
		t.Errorf("非法 language 应回落 en-us, 得 %q", cfg.Language)
	}
	if cfg.WebUIPort != 8534 {
		t.Errorf("非法 webui-port 应回落 8534, 得 %d", cfg.WebUIPort)
	}
	if cfg.ServerAliveInterval != 30 {
		t.Errorf("非法 interval 应回落 30, 得 %d", cfg.ServerAliveInterval)
	}
	if cfg.IdleTimeout != -1 {
		t.Errorf("缺字段 idle-timeout 应回落 -1(常驻,ADR-0041), 得 %d", cfg.IdleTimeout)
	}
	if cfg.Listen != Default().Listen {
		t.Errorf("非法 listen 应回落默认, 得 %q", cfg.Listen)
	}
}

// 损坏的 JSON 是启动期明确错误(区别于「文件缺失」)。
func TestBrokenJSONIsError(t *testing.T) {
	dir := newDir(t)
	if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte("{oops"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatal("损坏 JSON 应报错")
	}
}

// Save → Load 往返保持全部字段;原子写不残留 .tmp。
func TestSaveLoadRoundTrip(t *testing.T) {
	dir := newDir(t)

	cfg := Default()
	cfg.APIToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cfg.Language = "zh-hans"
	cfg.Theme = "default-dark"
	cfg.ThemeCompatibility = -1
	cfg.HostsAlias = map[string]string{"10.0.0.2:22": "VPS"}
	cfg.ServerAliveInterval = 45
	cfg.ServerAliveCountMax = 5
	cfg.IdleTimeout = 60 // ADR-0041:分钟,且须在 int8 范围内
	cfg.MaxWebUISessions = 4
	cfg.ConduitBufferSeconds = 45  // ADR-0044:需随往返持久化
	cfg.HostDiscoveryInterval = 45 // ADR-0053:需随往返持久化
	cfg.SSHHostsDir = `D:\ssh`
	cfg.UpdateSource = "https://example.com"

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := cfg.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, cfg) {
		t.Fatalf("往返不一致:\n got  %+v\n want %+v", *got, *cfg)
	}
	if _, err := os.Stat(filepath.Join(dir, "sshlive.json.tmp")); !os.IsNotExist(err) {
		t.Error("原子写不应残留 .tmp 文件")
	}
}

// token 缺失的文件在 Load 时自动补发并回写。
func TestMissingTokenRegenerated(t *testing.T) {
	dir := newDir(t)
	if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(`{"language":"zh-hant"}`), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.APIToken == "" {
		t.Fatal("token 缺失应自动补发")
	}
	again, err := Load(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if again.APIToken != cfg.APIToken {
		t.Fatal("补发的 token 应已回写并稳定")
	}
}

// token 写盘失败必须明确报错:静默吞掉会留下空 token,使非回环监听的鉴权形同虚设。
// 用预先占位的 .tmp 目录触发 WriteFile 失败(跨平台可复现)。
func TestTokenWriteFailureIsExplicit(t *testing.T) {
	cases := []struct {
		name   string
		seed   bool // true=已有配置文件但 token 为空;false=文件缺失首次补建
		wantIn string
	}{
		{name: "first run", wantIn: "write config"},
		{name: "regenerate", seed: true, wantIn: "rewrite config"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := newDir(t)
			if c.seed {
				if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(`{"language":"en-us"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(dir, "sshlive.json.tmp"), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(dir)
			if err == nil {
				t.Fatalf("token 写盘失败应报错,实际 cfg=%+v", cfg)
			}
			if !strings.Contains(err.Error(), c.wantIn) {
				t.Errorf("错误应含 %q,实际 %v", c.wantIn, err)
			}
		})
	}
}

// 备注键强执行新格式:裸 IP/主机名补 :22 并回写,已带端口的不动,不做模糊匹配。
func TestAliasKeysNormalizedToHostPort(t *testing.T) {
	dir := newDir(t)
	raw := `{"hosts-alias":{"192.168.1.51":"本地","203.0.113.10":"VPS-Dev","192.168.1.5:22":"NAS","::1":"Loop"}}`
	if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := map[string]string{
		"192.168.1.51:22":   "本地",
		"203.0.113.10:22": "VPS-Dev",
		"192.168.1.5:22":    "NAS",
		"[::1]:22":          "Loop",
	}
	if !reflect.DeepEqual(cfg.HostsAlias, want) {
		t.Fatalf("备注键规范化不符:\n got  %+v\n want %+v", cfg.HostsAlias, want)
	}
	// 回写后重载应稳定,且裸键不再出现。
	again, err := Load(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reflect.DeepEqual(again.HostsAlias, want) {
		t.Fatalf("回写后备注不稳定: %+v", again.HostsAlias)
	}
}

// ResolvedSSHHostsDir:空配置探测 ~/.ssh,显式配置优先。
func TestResolvedSSHHostsDir(t *testing.T) {
	cfg := Default()
	got, err := cfg.ResolvedSSHHostsDir()
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if filepath.Base(got) != ".ssh" {
		t.Errorf("默认探测应指向 .ssh 目录, 得 %q", got)
	}

	cfg.SSHHostsDir = `E:\custom\ssh`
	got, err = cfg.ResolvedSSHHostsDir()
	if err != nil {
		t.Fatalf("explicit: %v", err)
	}
	if got != `E:\custom\ssh` {
		t.Errorf("显式配置应优先, 得 %q", got)
	}
}

// ADR-0041:idle-timeout<=0 合法(禁用空闲退出/常驻),>0 为分钟数;int8 限制 -128~127。
func TestIdleTimeoutMinutesAndDisable(t *testing.T) {
	cases := []struct {
		json string
		want int8
	}{
		{`{"idle-timeout": -1}`, -1},
		{`{"idle-timeout": 0}`, 0},
		{`{"idle-timeout": 1}`, 1},
		{`{"idle-timeout": 127}`, 127},
		{`{"idle-timeout": -128}`, -128},
	}
	for _, c := range cases {
		dir := newDir(t)
		if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(c.json), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(dir)
		if err != nil {
			t.Fatalf("load %s: %v", c.json, err)
		}
		if cfg.IdleTimeout != c.want {
			t.Errorf("%s → idle-timeout=%d, want %d", c.json, cfg.IdleTimeout, c.want)
		}
	}

	// >127 超 int8 范围:JSON 反序列化失败(整份配置明确错误,非字段回落)。
	dir := newDir(t)
	over := `{"idle-timeout": 300}`
	if err := os.WriteFile(filepath.Join(dir, "sshlive.json"), []byte(over), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Error("idle-timeout=300 超出 int8 范围应报错,实际通过")
	}
}

// ADR-0076:ConfigFileVersion 是文件 schema 标记"v5",旧 "0.1" 可读且保存时回写 "v5"。
func TestConfigFileVersionMarker(t *testing.T) {
	dir := newDir(t)
	cfg := Default()
	if cfg.ConfigFileVersion != "v5" {
		t.Fatalf("默认文件版本应为 v5, 得 %q", cfg.ConfigFileVersion)
	}
	if err := cfg.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "sshlive.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"version": "v5"`) {
		t.Fatalf("保存后应写 v5: %s", raw)
	}

	path := filepath.Join(dir, "sshlive.json")
	// 带 api_token,避免 Load 因补发 token 提前 saveTo 而回写 v5。
	if err := os.WriteFile(path, []byte(`{"version":"0.1","api_token":"legacy-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if got.ConfigFileVersion != "0.1" {
		t.Fatalf("旧版本值应可读, 得 %q", got.ConfigFileVersion)
	}
	if err := got.Save(dir); err != nil {
		t.Fatalf("Save legacy: %v", err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"version": "v5"`) {
		t.Fatalf("旧文件保存后应回写 v5: %s", raw)
	}
}
