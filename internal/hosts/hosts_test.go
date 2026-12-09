package hosts

import (
	"os"
	"path/filepath"
	"testing"
)

func seed(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
	return dir
}

func deviceKeys(res *Result) []string {
	var keys []string
	for _, d := range res.Devices {
		keys = append(keys, d.Host+":"+itoa(d.Port)+"("+d.Source+","+d.Name+")")
	}
	return keys
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// known_hosts:常规条目、[h]:p、逗号多模式、hashed 跳过、排除模式、marker 行。
func TestParseKnownHosts(t *testing.T) {
	kh := `192.168.3.2 ssh-ed25519 AAAA...
[192.168.1.100]:2222 ssh-rsa BBBB...
|1|salt|hashed ssh-ed25519 CCCC...
10.0.0.9,10.0.0.10 ssh-ed25519 DDDD...
!192.168.1.250 ssh-ed25519 EEEE...
@cert-authority *.example.com ssh-rsa FFFF...
badline
`
	dir := seed(t, "known_hosts", kh)
	res, err := Discover(dir)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if res.SkippedHashed != 1 {
		t.Errorf("hashed 条目应跳过 1 条, 得 %d", res.SkippedHashed)
	}
	want := map[string]bool{
		"192.168.3.2:22(known_hosts,)":     true,
		"192.168.1.100:2222(known_hosts,)": true,
		"10.0.0.9:22(known_hosts,)":        true,
		"10.0.0.10:22(known_hosts,)":       true,
	}
	got := map[string]bool{}
	for _, k := range deviceKeys(res) {
		got[k] = true
	}
	if len(got) != len(want) {
		t.Fatalf("设备集不符: %v", got)
	}
	for k := range want {
		if !got[k] {
			t.Errorf("缺设备 %s, 实得 %v", k, got)
		}
	}
}

// ssh_config:Host/Hostname/Port、= 分隔、通配符跳过、Match 跳过、注释与大小写。
func TestParseSSHConfig(t *testing.T) {
	cfg := `# 全局注释
Host vps
  Hostname 192.168.3.2
  Port 9901

host nas = 
  Hostname 192.168.1.100
host *
  Hostname 0.0.0.0
Match host *.lan
  Hostname 10.10.10.10
HOST laptop3
  PORT 2222
Host bad
  Port notanumber
`
	dir := seed(t, "config", cfg)
	res, err := Discover(dir)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	got := map[string]bool{}
	for _, k := range deviceKeys(res) {
		got[k] = true
	}
	want := map[string]bool{
		"192.168.3.2:9901(ssh_config,vps)": true,
		"192.168.1.100:22(ssh_config,nas)": true,
		"laptop3:2222(ssh_config,laptop3)": true, // 无 Hostname,别名即目标;PORT 大小写不敏感
		"bad:22(ssh_config,bad)":           true, // Port 行异常 → 默认 22,设备保留(单行异常不污染)
	}
	for k := range want {
		if !got[k] {
			t.Errorf("缺设备 %s, 实得 %v", k, got)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("通配符/Match 不应产生设备: %v", got)
	}
}

// 合并:同 host:port 来源标记 both,具名优先;别名解析优先级(Q2.5)。
func TestMergeAndDisplayName(t *testing.T) {
	dir := t.TempDir()
	kh := `192.168.3.2 ssh-ed25519 AAAA...
[192.168.1.100]:2222 ssh-rsa BBBB...
`
	sc := `Host vps
  Hostname 192.168.3.2
Host nas
  Hostname 192.168.1.100
  Port 2222
`
	if err := os.WriteFile(filepath.Join(dir, "known_hosts"), []byte(kh), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(sc), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Discover(dir)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(res.Devices) != 2 {
		t.Fatalf("同键应合并为 2 台: %v", deviceKeys(res))
	}
	byHost := map[string]Device{}
	for _, d := range res.Devices {
		byHost[d.Host] = d
	}
	if d := byHost["192.168.3.2"]; d.Source != "both" || d.Name != "vps" {
		t.Errorf("合并来源/具名不符: %+v", d)
	}

	// 显示名优先级:hosts-alias > ssh_config 别名 > host
	aliases := map[string]string{"192.168.3.2:22": "我的服务器"}
	if got := DisplayName(byHost["192.168.3.2"], aliases); got != "我的服务器" {
		t.Errorf("别名应优先, 得 %q", got)
	}
	if got := DisplayName(byHost["192.168.1.100"], aliases); got != "nas" {
		t.Errorf("ssh_config 别名次之, 得 %q", got)
	}
	bare := Device{Host: "10.0.0.9", Port: 22}
	if got := DisplayName(bare, nil); got != "10.0.0.9" {
		t.Errorf("无别名应原样显示 host, 得 %q", got)
	}
}

// 目录缺失 → 空结果不报错(首启机器常态)。
func TestMissingDirIsEmptyResult(t *testing.T) {
	res, err := Discover(filepath.Join(t.TempDir(), "nope"))
	if err != nil {
		t.Fatalf("缺目录不应报错: %v", err)
	}
	if len(res.Devices) != 0 || res.SkippedHashed != 0 {
		t.Fatalf("应为空结果: %+v", res)
	}
}

// known_hosts 中的回环转发端点残留应标记;具名本地主机与 22 端口保留。
func TestLocalForwardEndpointMarking(t *testing.T) {
	dir := t.TempDir()
	kh := `[127.0.0.1]:12223 ssh-ed25519 AAAA...
[127.0.0.1]:22 ssh-ed25519 BBBB...
[::1]:2222 ssh-ed25519 CCCC...
[192.168.3.2]:2222 ssh-ed25519 DDDD...
`
	sc := `Host wsl
  Hostname 127.0.0.1
  Port 2222
`
	if err := os.WriteFile(filepath.Join(dir, "known_hosts"), []byte(kh), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(sc), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Discover(dir)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	byKey := map[string]Device{}
	for _, d := range res.Devices {
		byKey[d.Host+":"+itoa(d.Port)] = d
	}
	for key, want := range map[string]bool{
		"127.0.0.1:12223":  true,  // 转发残留
		"127.0.0.1:22":     false, // 默认端口可能是真实本机 sshd
		"::1:2222":         true,
		"192.168.3.2:2222": false,
		"127.0.0.1:2222":   false, // ssh_config 具名 → WSL/VM
	} {
		d, ok := byKey[key]
		if !ok {
			t.Errorf("缺设备 %s: %v", key, deviceKeys(res))
			continue
		}
		if d.Transient != want {
			t.Errorf("%s Transient=%v, 期望 %v (%+v)", key, d.Transient, want, d)
		}
	}
	if d := byKey["127.0.0.1:2222"]; d.Name != "wsl" {
		t.Errorf("具名本地主机应保留别名: %+v", d)
	}
	for addr, want := range map[string]bool{
		"127.0.0.1:12223": true,
		"localhost:2222":  true,
		"[::1]:2222":      true,
		"127.0.0.1:22":    false,
		"192.168.3.2:222": false,
		"badaddr":         false,
	} {
		if got := IsLocalForwardEndpoint(addr); got != want {
			t.Errorf("IsLocalForwardEndpoint(%q)=%v, 期望 %v", addr, got, want)
		}
	}
}
