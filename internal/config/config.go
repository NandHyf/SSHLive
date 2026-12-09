// Package config 加载与持久化应用配置文件 ~/.sshlive/sshlive.json。
// 字段集、默认值与存储位置见 req.md §5;首次运行与缺省合并语义见 docs/ADR.md ADR-0004。
//
// 约定:
//   - 文件缺失 → 生成内存 token 并尽力补建文件;目录补建失败降级为内存配置,token 生成/写盘失败为明确错误;
//   - 字段级缺省合并:文件只写部分字段合法;
//   - 非法字段值 → 数值/字符串字段按字段回落默认;安全相关字段归一后由 Validate 拒绝并报错;
//   - 写入一律原子写(临时文件 + rename),权限 0600(文件含 api_token)。
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// configFileVersion 是 sshlive.json 的文件 schema 代际标记(ADR-0076),
// JSON key 仍为 version;不是产品版本,也不是可配置项,不随 0.8.0 产品版本递增。
const configFileVersion = "v5"

// 界面语言取值(Q7.3:存储与匹配统一小写)。
var Languages = []string{"zh-hans", "zh-hant", "en-us"}

// Config 是 sshlive.json 的完整内存表示。
type Config struct {
	// ConfigFileVersion 对应 sshlive.json 的 version 字段(ADR-0076):文件 schema 标记,
	// 旧 "0.1" 可读,保存时回写 configFileVersion("v5")。
	ConfigFileVersion   string            `json:"version"`
	APIToken            string            `json:"api_token"`
	Listen              string            `json:"listen"`
	UpdateSource        string            `json:"update-source"`
	WebUIPort           int               `json:"webui-port"`
	LogDir              string            `json:"log-dir"`
	SSHHostsDir         string            `json:"ssh-hosts-dir"`
	OpenSSHDir          string            `json:"openssh-dir"`
	Language            string            `json:"language"`
	Theme               string            `json:"theme"`
	ThemeCompatibility  int8              `json:"theme-compatibility"`
	HostsAlias          map[string]string `json:"hosts-alias"`
	ServerAliveInterval int               `json:"server-alive-interval"`
	ServerAliveCountMax int               `json:"server-alive-count-max"`
	IdleTimeout         int8              `json:"idle-timeout"` // Manager 空闲退出分钟(ADR-0041):<=0 禁用(常驻),>0 为分钟数;范围 -128~127
	// MaxWebUISessions 限制同时在线的 WebUI SSE 会话数(ADR-0025);0=不限制,正整数=上限。
	MaxWebUISessions int `json:"max-webui-sessions"`
	// LogRetentionDays 自动清除保留天数(ADR-0033);默认 90 天(3 个月);-1=永不清除(无开关)。
	LogRetentionDays int `json:"log-retention-days"`
	// LogSizeLimitMiB 按物理占用自动削减的触发上限(ADR-0074);默认 100 MiB;-1=禁用;有效 1-102400。
	LogSizeLimitMiB int `json:"log-size-limit-mib"`
	// LogSizeKeepRatio 体积超限时保留最近日志的体积比例(ADR-0074);默认 80%;有效 0-99,0=清空。
	LogSizeKeepRatio int `json:"log-size-keep-ratio"`
	// LogSizeTrimNoticeShown 升级后一次性削减确认标记(ADR-0074/0075);不进 UI。
	// 前端兜底弹窗确认/取消、显式改体积配置,以及 POST /api/logs/trim 成功后(handleLogTrim)
	// 都会置 true;后端 logclean.Check 与前端共用该标记作为体积裁剪门禁。
	LogSizeTrimNoticeShown bool `json:"log-size-trim-notice-shown"`
	// ConduitBufferSeconds conduit 收到结束码后的释放缓冲秒数(ADR-0044);默认 30,范围 1-3600。
	ConduitBufferSeconds int `json:"conduit-buffer-seconds"`
	// HostDiscoveryInterval 运行时主机重发现周期秒数(ADR-0053);0=禁用,有效 5-3600。
	// 独立组件自有 ticker,不复用 server-alive-interval。
	HostDiscoveryInterval int `json:"host-discovery-interval"`
	// TrustedHosts 非回环直连时追加到 D1 Host/Origin 白名单的可信 Host(ADR-0057);
	// 默认空,最多 64 条,不支持通配符;仅放宽来源校验,不绕过 token/密码。
	TrustedHosts []string `json:"trusted-hosts"`
	// AuthEnabled 显式开启后,即使监听在回环也校验 nginx 注入的静态 token(ADR-0064);默认 false 保持直连行为。
	AuthEnabled bool `json:"auth_enabled"`
	// TrustedProxies 仅来自这些来源(IPv4/IPv6/CIDR)时才信任 X-Forwarded-* 头(ADR-0064);默认空=不信任任何转发头。
	TrustedProxies []string `json:"trusted_proxies"`
	// DisableBuiltinLogin 前向密码开关:关闭内置密码登录与会话 cookie,用户认证全交前置验证器(ADR-0064)。
	DisableBuiltinLogin bool `json:"disable_builtin_login"`
	// ReverseProxy 单一预设(ADR-0065/0066):打开等价于 auth_enabled + 信任回环代理 + 采纳 X-Forwarded-*;默认 false。
	ReverseProxy bool `json:"reverse_proxy"`
	// BasePath 反代子路径前缀(ADR-0066):如 "/alice";空=当前行为。nginx 剥前缀,后端只注入前端基址与 cookie Path。
	BasePath string `json:"base_path"`
	// TrustedProxyNoToken 可信代理来源免 token(ADR-0066):仅对 trusted_proxies 内的来源跳过 Bearer 校验。
	TrustedProxyNoToken bool `json:"trusted_proxy_no_token"`
}

// Default 返回全部字段取默认值的配置(req §5 默认值列)。
func Default() *Config {
	return &Config{
		ConfigFileVersion:      configFileVersion,
		APIToken:               "",
		Listen:                 "127.0.0.1:8534",
		UpdateSource:           "",
		WebUIPort:              8534,
		LogDir:                 "",
		SSHHostsDir:            "",
		OpenSSHDir:             "",
		Language:               "en-us",
		Theme:                  "default-light",
		ThemeCompatibility:     0,
		HostsAlias:             map[string]string{},
		ServerAliveInterval:    30,
		ServerAliveCountMax:    3,
		IdleTimeout:            -1, // ADR-0041:默认禁用空闲退出(启动后常驻,空闲可手动 shutdown)
		MaxWebUISessions:       0,  // 0=不限制(ADR-0025);现有行为默认不变
		LogRetentionDays:       90,
		LogSizeLimitMiB:        100, // ADR-0074:默认 100 MiB,-1=禁用
		LogSizeKeepRatio:       80,  // ADR-0074:默认保留 80%,0=清空
		LogSizeTrimNoticeShown: false,
		ConduitBufferSeconds:   30, // ADR-0044:默认 30s,与既有 agent 契约一致
		HostDiscoveryInterval:  30, // ADR-0053:默认 30s,0=禁用自动重发现
		TrustedHosts:           []string{},
		AuthEnabled:            false,
		TrustedProxies:         []string{},
		DisableBuiltinLogin:    false,
		ReverseProxy:           false,
		BasePath:               "",
		TrustedProxyNoToken:    false,
	}
}

// DefaultDir 返回数据目录 <home>/.sshlive(D9 定案)。
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("定位用户主目录: %w", err)
	}
	return filepath.Join(home, ".sshlive"), nil
}

// ResolvedSSHHostsDir 返回生效的 .ssh 目录:配置为空则探测默认 ~/.ssh(req §5)。
func (c *Config) ResolvedSSHHostsDir() (string, error) {
	if c.SSHHostsDir != "" {
		return c.SSHHostsDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("定位用户主目录: %w", err)
	}
	return filepath.Join(home, ".ssh"), nil
}

// rawConfig 用指针字段区分「字段缺失」与「字段为空」,支撑字段级缺省合并。
type rawConfig struct {
	ConfigFileVersion   *string            `json:"version"`
	APIToken            *string            `json:"api_token"`
	Listen              *string            `json:"listen"`
	UpdateSource        *string            `json:"update-source"`
	WebUIPort           *int               `json:"webui-port"`
	LogDir              *string            `json:"log-dir"`
	SSHHostsDir         *string            `json:"ssh-hosts-dir"`
	OpenSSHDir          *string            `json:"openssh-dir"`
	Language            *string            `json:"language"`
	Theme               *string            `json:"theme"`
	ThemeCompatibility  *int8              `json:"theme-compatibility"`
	HostsAlias          *map[string]string `json:"hosts-alias"`
	ServerAliveInterval *int               `json:"server-alive-interval"`
	ServerAliveCountMax *int               `json:"server-alive-count-max"`
	IdleTimeout         *int8              `json:"idle-timeout"`
	MaxWebUISessions    *int               `json:"max-webui-sessions"`
	// 旧开关仅用于把 log-cleanup-enabled=false 迁移为 -1,不再写入 Config(ADR-0033 修订)
	LogCleanupEnabledLegacy *bool     `json:"log-cleanup-enabled"`
	LogRetentionDays        *int      `json:"log-retention-days"`
	LogSizeLimitMiB         *int      `json:"log-size-limit-mib"`
	LogSizeKeepRatio        *int      `json:"log-size-keep-ratio"`
	LogSizeTrimNoticeShown  *bool     `json:"log-size-trim-notice-shown"`
	ConduitBufferSeconds    *int      `json:"conduit-buffer-seconds"`
	HostDiscoveryInterval   *int      `json:"host-discovery-interval"`
	TrustedHosts            *[]string `json:"trusted-hosts"`
	AuthEnabled             *bool     `json:"auth_enabled"`
	TrustedProxies          *[]string `json:"trusted_proxies"`
	DisableBuiltinLogin     *bool     `json:"disable_builtin_login"`
	ReverseProxy            *bool     `json:"reverse_proxy"`
	BasePath                *string   `json:"base_path"`
	TrustedProxyNoToken     *bool     `json:"trusted_proxy_no_token"`
}

// Load 从 dir 读取 sshlive.json 并做字段级缺省合并、非法值回落与安全字段校验拒绝(ADR-0004)。
// 文件缺失时返回默认配置并尽力补建:目录补建失败仍按内存默认继续,
// 但 token 生成/写盘失败明确报错(空 token 会让非回环监听的鉴权形同虚设)。
// hosts-alias 裸键会补默认端口 22 并回写(强执行新格式,不做模糊匹配)。
func Load(dir string) (*Config, error) {
	cfg := Default()

	path := filepath.Join(dir, "sshlive.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("读取 %s: %w", path, err)
		}
		// 首次运行:生成 token 并补建缺省文件。
		// token 生成本身失败 → 明确报错(不能带着空 token 启动);
		// 目录补建失败 → 保留内存 token、放弃持久化,不阻断启动(ADR-0004)。
		if cfg.APIToken, err = newToken(); err != nil {
			return nil, err
		}
		if cerr := ensureDir(dir); cerr == nil {
			if serr := cfg.saveTo(path); serr != nil {
				return nil, fmt.Errorf("write config %s: %w", path, serr)
			}
		}
		// ADR-0071 ②:Validate 是唯一校验入口,Load 也经它(字段回落后应为合法值)。
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("默认配置校验失败: %w", err)
		}
		return cfg, nil
	}

	var raw rawConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}

	// 字符串字段:缺失/空串 → 默认
	if raw.ConfigFileVersion != nil && *raw.ConfigFileVersion != "" {
		cfg.ConfigFileVersion = *raw.ConfigFileVersion
	}
	if raw.APIToken != nil && *raw.APIToken != "" {
		cfg.APIToken = *raw.APIToken
	}
	if raw.Listen != nil && validListen(*raw.Listen) {
		cfg.Listen = *raw.Listen
	}
	if raw.UpdateSource != nil {
		cfg.UpdateSource = *raw.UpdateSource
	}
	if raw.LogDir != nil {
		cfg.LogDir = *raw.LogDir
	}
	if raw.SSHHostsDir != nil {
		cfg.SSHHostsDir = *raw.SSHHostsDir
	}
	if raw.OpenSSHDir != nil {
		cfg.OpenSSHDir = *raw.OpenSSHDir
	}
	if raw.Theme != nil && *raw.Theme != "" {
		cfg.Theme = *raw.Theme
	}

	// 数值:仅显式出现且在合法范围才采纳
	if raw.WebUIPort != nil && inPortRange(*raw.WebUIPort) {
		cfg.WebUIPort = *raw.WebUIPort
	}
	if raw.ServerAliveInterval != nil && *raw.ServerAliveInterval > 0 {
		cfg.ServerAliveInterval = *raw.ServerAliveInterval
	}
	if raw.ServerAliveCountMax != nil && *raw.ServerAliveCountMax > 0 {
		cfg.ServerAliveCountMax = *raw.ServerAliveCountMax
	}
	if raw.IdleTimeout != nil { // ADR-0041:<=0 合法(禁用空闲退出/常驻),显式值即采纳
		cfg.IdleTimeout = *raw.IdleTimeout
	}
	// 0=不限制为正语义(ADR-0025),故显式 0 也采纳;负数按非法回落默认。
	if raw.MaxWebUISessions != nil && *raw.MaxWebUISessions >= 0 {
		cfg.MaxWebUISessions = *raw.MaxWebUISessions
	}
	if raw.ThemeCompatibility != nil {
		cfg.ThemeCompatibility = *raw.ThemeCompatibility
	}
	// 保留天数:-1=永不清除,1-3650=有效;其它值回落默认
	if raw.LogRetentionDays != nil &&
		(*raw.LogRetentionDays == -1 || (*raw.LogRetentionDays > 0 && *raw.LogRetentionDays <= 3650)) {
		cfg.LogRetentionDays = *raw.LogRetentionDays
	}
	// 旧开关迁移:显式 false 且保留天数有效 → -1(永不清除);下次 Save 不再写旧字段
	if raw.LogCleanupEnabledLegacy != nil && !*raw.LogCleanupEnabledLegacy && cfg.LogRetentionDays > 0 {
		cfg.LogRetentionDays = -1
	}
	// ADR-0074:体积上限 -1=禁用,1-102400 有效;保留比例 0-99 有效;非法值按字段回落默认。
	if raw.LogSizeLimitMiB != nil &&
		(*raw.LogSizeLimitMiB == -1 || (*raw.LogSizeLimitMiB >= 1 && *raw.LogSizeLimitMiB <= 102400)) {
		cfg.LogSizeLimitMiB = *raw.LogSizeLimitMiB
	}
	if raw.LogSizeKeepRatio != nil && *raw.LogSizeKeepRatio >= 0 && *raw.LogSizeKeepRatio <= 99 {
		cfg.LogSizeKeepRatio = *raw.LogSizeKeepRatio
	}
	if raw.LogSizeTrimNoticeShown != nil {
		cfg.LogSizeTrimNoticeShown = *raw.LogSizeTrimNoticeShown
	}
	// conduit 缓冲秒数:1-3600 合法(ADR-0044);非法值按字段回落默认 30
	if raw.ConduitBufferSeconds != nil && *raw.ConduitBufferSeconds >= 1 && *raw.ConduitBufferSeconds <= 3600 {
		cfg.ConduitBufferSeconds = *raw.ConduitBufferSeconds
	}
	// 运行时重发现周期:0=禁用,5-3600 合法(ADR-0053);非法值按字段回落默认 30
	if raw.HostDiscoveryInterval != nil &&
		(*raw.HostDiscoveryInterval == 0 || (*raw.HostDiscoveryInterval >= 5 && *raw.HostDiscoveryInterval <= 3600)) {
		cfg.HostDiscoveryInterval = *raw.HostDiscoveryInterval
	}
	// ADR-0057:可信 Host 显式列表;空项忽略,最多 64 条,非法值回落空表。
	if raw.TrustedHosts != nil {
		cfg.TrustedHosts = normalizeTrustedHosts(*raw.TrustedHosts)
	}
	if raw.AuthEnabled != nil {
		cfg.AuthEnabled = *raw.AuthEnabled
	}
	if raw.TrustedProxies != nil {
		cfg.TrustedProxies = normalizeTrustedHosts(*raw.TrustedProxies)
	}
	if raw.DisableBuiltinLogin != nil {
		cfg.DisableBuiltinLogin = *raw.DisableBuiltinLogin
	}
	if raw.ReverseProxy != nil {
		cfg.ReverseProxy = *raw.ReverseProxy
	}
	if raw.BasePath != nil {
		cfg.BasePath = normalizeBasePath(*raw.BasePath)
	}
	if raw.TrustedProxyNoToken != nil {
		cfg.TrustedProxyNoToken = *raw.TrustedProxyNoToken
	}

	// 语言:非法值回落默认(Q7.3)
	if raw.Language != nil && validLanguage(*raw.Language) {
		cfg.Language = *raw.Language
	}

	// 备注表:显式空对象/nil 都视为空表,避免 nil map 读写出错
	if raw.HostsAlias != nil && *raw.HostsAlias != nil {
		cfg.HostsAlias = *raw.HostsAlias
	}
	// 备注键强制新格式(host:port):裸 IP/主机名补默认 22,不做按主机模糊匹配。
	// 有迁移时原子回写,避免每次启动重复转换。
	if normalizeAliasKeys(cfg.HostsAlias) {
		_ = cfg.saveTo(path)
	}

	// token 缺失(文件被手工清理)则补发并回写;生成或落盘失败均为明确错误。
	if cfg.APIToken == "" {
		if cfg.APIToken, err = newToken(); err != nil {
			return nil, err
		}
		if err := cfg.saveTo(path); err != nil {
			return nil, fmt.Errorf("rewrite config %s: %w", path, err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("配置校验失败: %w", err)
	}
	return cfg, nil
}

// Save 原子写配置到 dir/sshlive.json(0600);目录不存在则创建。
func (c *Config) Save(dir string) error {
	if err := ensureDir(dir); err != nil {
		return err
	}
	return c.saveTo(filepath.Join(dir, "sshlive.json"))
}

// saveTo 原子写:先写临时文件再 rename,崩溃不会留下半截 JSON(ADR-0004)。
func (c *Config) saveTo(path string) error {
	c.ConfigFileVersion = configFileVersion
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("写临时文件 %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("落盘 %s: %w", path, err)
	}
	return nil
}

// Validate 校验可直接对外呈现的字段,是唯一校验入口(ADR-0071 ②):
// Load 字段回落/补 token 后、API 写路径、启动自检与测试都调用它;失败即拒绝,
// 不在内部回落。
func (c *Config) Validate() error {
	if !validLanguage(c.Language) {
		return fmt.Errorf("language %q 不在支持列表 %v", c.Language, Languages)
	}
	if !inPortRange(c.WebUIPort) {
		return fmt.Errorf("webui-port %d 超出 1-65535", c.WebUIPort)
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q 不是 host:port 形式: %w", c.Listen, err)
	}
	if c.ServerAliveInterval <= 0 || c.ServerAliveCountMax <= 0 {
		return fmt.Errorf("server-alive-interval/count-max 必须为正数")
	}
	// ADR-0041:idle-timeout<=0 表示禁用空闲退出(常驻),合法;int8 天然限制 -128~127。
	if c.MaxWebUISessions < 0 {
		return fmt.Errorf("max-webui-sessions 不能为负数(0=不限制)")
	}
	if c.LogRetentionDays < -1 || c.LogRetentionDays == 0 || c.LogRetentionDays > 3650 {
		return fmt.Errorf("log-retention-days 应为 -1(永不清除)或 1-3650")
	}
	// ADR-0074:体积上限 -1=禁用,1-102400 MiB 有效;保留比例 0-99(0=清空)。
	if c.LogSizeLimitMiB < -1 || c.LogSizeLimitMiB == 0 || c.LogSizeLimitMiB > 102400 {
		return fmt.Errorf("log-size-limit-mib 应为 -1(禁用)或 1-102400")
	}
	if c.LogSizeKeepRatio < 0 || c.LogSizeKeepRatio > 99 {
		return fmt.Errorf("log-size-keep-ratio 应为 0-99")
	}
	if c.ConduitBufferSeconds < 1 || c.ConduitBufferSeconds > 3600 {
		return fmt.Errorf("conduit-buffer-seconds 应为 1-3600")
	}
	// ADR-0053:0=禁用自动重发现(保留启动期发现);否则须在 5-3600 内。
	if c.HostDiscoveryInterval != 0 && (c.HostDiscoveryInterval < 5 || c.HostDiscoveryInterval > 3600) {
		return fmt.Errorf("host-discovery-interval 应为 0(禁用)或 5-3600")
	}
	// ADR-0057:trusted-hosts 不含空项、不超过 64 条、不含通配符。
	if len(c.TrustedHosts) > 64 {
		return fmt.Errorf("trusted-hosts 最多 64 条")
	}
	for _, h := range c.TrustedHosts {
		t := strings.TrimSpace(h)
		if t == "" || strings.ContainsAny(t, "*?") {
			return fmt.Errorf("trusted-hosts %q 为空或含通配符", h)
		}
	}
	// ADR-0064:trusted_proxies 只接受 IP/CIDR,最多 64 条。
	if len(c.TrustedProxies) > 64 {
		return fmt.Errorf("trusted_proxies 最多 64 条")
	}
	for _, p := range c.TrustedProxies {
		p = strings.TrimSpace(p)
		if p == "" {
			return fmt.Errorf("trusted_proxies 含空项")
		}
		if _, _, err := net.ParseCIDR(p); err != nil && net.ParseIP(p) == nil {
			return fmt.Errorf("trusted_proxies %q 不是 IP 或 CIDR", p)
		}
	}
	// CQ-04:base_path="/" 与空等价(由 normalizeBasePath/EffectiveBasePath 归一),不再判非法。
	if b := normalizeBasePath(c.BasePath); b != "" && (strings.Contains(b, "..") || strings.ContainsAny(b, "?#")) {
		return fmt.Errorf("base_path %q 非法", c.BasePath)
	}
	if c.TrustedProxyNoToken && len(c.TrustedProxies) == 0 && !c.ReverseProxy {
		return fmt.Errorf("trusted_proxy_no_token 必须配 trusted_proxies 或 reverse_proxy,否则等于对所有来源免 token")
	}
	return nil
}

// ProxyDiagnostics 返回反代配置的启动自检结果(ADR-0065/0066):
// warnings 以通知形式提示,fatal 非空则不应继续启动。
func (c *Config) ProxyDiagnostics() (warnings []string, fatal string) {
	// ADR-0071 ②:Validate 是唯一校验入口,启动自检也走它。
	if err := c.Validate(); err != nil {
		return nil, "配置校验失败: " + err.Error()
	}
	if c.AuthEnabled && len(c.TrustedProxies) == 0 && !c.ReverseProxy {
		warnings = append(warnings, "auth_enabled 已开但 trusted_proxies 为空,X-Forwarded-* 不会被采纳")
	}
	if c.DisableBuiltinLogin && !c.AuthEnabled && !c.ReverseProxy {
		warnings = append(warnings, "disable_builtin_login 已开但未显式开启 token 校验,已按 ADR-0066 强制校验")
	}
	if c.TrustedProxyNoToken && len(c.TrustedProxies) == 0 && !c.ReverseProxy {
		fatal = "trusted_proxy_no_token 未配 trusted_proxies 或 reverse_proxy,拒绝启动"
	}
	if c.BasePath != "" && !strings.HasPrefix(c.BasePath, "/") {
		fatal = "base_path 必须以 / 开头"
	}
	return warnings, fatal
}

// normalizeBasePath 归一反代子路径(ADR-0066):空/"/"→空,补前导斜杠、去尾斜杠;
// 含 ".." 或查询/片段字符视为非法回落空。
func normalizeBasePath(in string) string {
	p := strings.TrimSpace(in)
	if p == "" || p == "/" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = strings.TrimRight(p, "/")
	if strings.Contains(p, "..") || strings.ContainsAny(p, "?#") {
		return ""
	}
	return p
}

// normalizeTrustedHosts 去空白/空项,最多保留 64 条(ADR-0057)。
func normalizeTrustedHosts(in []string) []string {
	out := make([]string, 0, len(in))
	for _, h := range in {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		out = append(out, h)
		if len(out) == 64 {
			break
		}
	}
	return out
}

func validLanguage(lang string) bool {
	for _, l := range Languages {
		if l == lang {
			return true
		}
	}
	return false
}

func inPortRange(port int) bool { return port >= 1 && port <= 65535 }

// normalizeAliasKeys 把裸 IP/主机名备注键补成 host:22(Q4.3 新格式强执行)。
// 已是 host:port 的键原样保留(含 [::1]:2222 形态);IPv6 裸地址经 JoinHostPort 正确加方括号。
func normalizeAliasKeys(m map[string]string) bool {
	changed := false
	for k, v := range m {
		if k == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(k); err == nil {
			continue
		}
		delete(m, k)
		m[net.JoinHostPort(k, "22")] = v
		changed = true
	}
	return changed
}

// validListen 要求 host:port 形式;空串由调用方按「字段缺失」处理。
func validListen(addr string) bool {
	_, _, err := net.SplitHostPort(addr)
	return err == nil
}

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建数据目录 %s: %w", dir, err)
	}
	return nil
}

// newToken 生成 256 位十六进制 API token(D1:仅非回环监听时强制,但文件常备)。
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成 token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
