package valid

import (
	"strings"
	"testing"
)

// ADR-0071 ① / SEC-02:host 校验是 conduit 申请帧、HTTP API(含设备 id)与
// CLI -host 三个入口的唯一口径。负例必须覆盖所有能让 OpenSSH 把 host 当选项解析的形态。
func TestHostValid(t *testing.T) {
	good := []string{
		"127.0.0.1", "203.0.113.20", "localhost", "sshlive.example.com",
		"my-host-01", "a.b.c.example.com", "::1", "[::1]", "[2001:db8::1]",
		strings.Repeat("a", 63) + ".com",
		"my_nas", "my_host_01", // ADR-0072 ②/VALID-01:OpenSSH config 别名须可作为 -host 传入
	}
	for _, h := range good {
		if !Host(h) {
			t.Errorf("Host(%q) 应为合法", h)
		}
	}

	bad := []string{
		"", "-oProxyCommand=calc.exe", "-oProxyCommand=calc", "-V", " host", "host ", "host\t-x",
		"host\n", "host\x7f", "a/b", "a@b", "a..b", ".a", "a.",
		"-a.example.com", strings.Repeat("a", 64) + ".com",
		"host:22", "[::1", strings.Repeat("a", 254),
	}
	for _, h := range bad {
		if Host(h) {
			t.Errorf("Host(%q) 应被拒绝", h)
		}
	}
}

// ADR-0072 ②/HOST-01:host 归一化只做大小写/尾点/空白,不碰端口与方括号。
func TestNormalizeHost(t *testing.T) {
	cases := map[string]string{
		"My.Nas.":       "my.nas",
		"  MY_HOST_01 ": "my_host_01",
		"[::1]":         "[::1]",
		"localhost":     "localhost",
		"":              "",
	}
	for in, want := range cases {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestHostPortValid(t *testing.T) {
	good := []string{"127.0.0.1:22", "[::1]:2200", "sshlive.example.com:8534"}
	for _, id := range good {
		if !HostPort(id) {
			t.Errorf("HostPort(%q) 应为合法", id)
		}
	}
	bad := []string{
		"127.0.0.1", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:abc",
		"-oProxyCommand=calc.exe:22", "a/b:22", "[::1]:0",
	}
	for _, id := range bad {
		if HostPort(id) {
			t.Errorf("HostPort(%q) 应被拒绝", id)
		}
	}
}
