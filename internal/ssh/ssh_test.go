package ssh

import (
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func writeFile(path string) error {
	return os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755)
}

// 定位链:优先级与跨平台候选顺序(纯函数测试)。
func TestCandidates(t *testing.T) {
	got := Candidates("E:\\bin\\ssh.exe", "D:\\OpenSSH", "C:\\Git\\cmd\\git.exe", "windows")
	want := []string{
		"E:\\bin\\ssh.exe",
		"D:\\OpenSSH\\ssh.exe",
		"C:\\Git\\usr\\bin\\ssh.exe",
		`C:\Windows\System32\OpenSSH\ssh.exe`,
		"ssh",
	}
	if len(got) != len(want) {
		t.Fatalf("候选数量不符: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("候选[%d] = %q, 期望 %q", i, got[i], want[i])
		}
	}

	// 无 env/无 git 时跳过对应候选
	got = Candidates("", "", "", "linux")
	want = []string{"/usr/bin/ssh", "/usr/local/bin/ssh", "ssh"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("linux 候选不符: %v", got)
	}
}

// Locate:候选中第一个真实存在的文件胜出(用临时文件模拟 env 候选;
// 本机 PATH 若有真实 ssh 亦不影响 env 优先)。
func TestLocatePicksFirstExisting(t *testing.T) {
	dir := t.TempDir()
	fake := dir + "/ssh.exe"
	if err := writeFile(fake); err != nil {
		t.Fatalf("seed: %v", err)
	}

	got, err := Locate(fake, "")
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	if got != fake {
		t.Errorf("应命中 env 候选 %q, 得 %q", fake, got)
	}
}

// pick:全部候选落空返回明确错误(注入假 stat/lookPath,不依赖环境)。
func TestPickNotFoundIsExplicitError(t *testing.T) {
	stat := func(string) bool { return false }
	look := func(string) (string, error) { return "", fmt.Errorf("not in path") }

	_, err := pick([]string{"X:\\a", "ssh"}, stat, look)
	if err == nil || !strings.Contains(err.Error(), "未找到 ssh") {
		t.Fatalf("应返回明确的未找到错误, 得 %v", err)
	}
}

// pick:PATH 兜底("ssh")在显式路径全落空时生效。
func TestPickFallsBackToPath(t *testing.T) {
	stat := func(p string) bool { return false }
	look := func(name string) (string, error) { return "/usr/bin/ssh", nil }

	got, err := pick([]string{"X:\\a", "ssh"}, stat, look)
	if err != nil || got != "/usr/bin/ssh" {
		t.Fatalf("应命中 PATH 兜底, 得 %q, %v", got, err)
	}
}

// 公共参数:D10 安全项与 Q9.4 保活项必须齐备。
func TestCommonArgs(t *testing.T) {
	args := CommonArgs(30, 3)
	joined := strings.Join(args, " ")
	for _, must := range []string{
		"BatchMode=yes",
		"PubkeyAuthentication=yes",
		"PasswordAuthentication=no",
		"KbdInteractiveAuthentication=no",
		"ServerAliveInterval=30",
		"ServerAliveCountMax=3",
		"ExitOnForwardFailure=yes",
		"StrictHostKeyChecking=yes",
	} {
		if !strings.Contains(joined, must) {
			t.Errorf("公共参数缺少 %q: %s", must, joined)
		}
	}
	if strings.Contains(joined, "StrictHostKeyChecking=accept-new") {
		t.Error("D10 要求严格拒绝未知主机,不得使用 accept-new")
	}
}

// 连接参数:5 个转发槽 → 5 组 -L,且以 -N -p host 收尾。
func TestConnectionArgs(t *testing.T) {
	fwds := []Forward{
		{LocalPort: 40001, RemotePort: 22},
		{LocalPort: 40002, RemotePort: 22},
	}
	args := ConnectionArgs("192.168.3.2", 9901, fwds, 30, 3)
	joined := strings.Join(args, " ")

	if n := strings.Count(joined, "-L"); n != 2 {
		t.Errorf("应有 2 个 -L, 得 %d: %s", n, joined)
	}
	if !strings.Contains(joined, "127.0.0.1:40001:127.0.0.1:22") {
		t.Errorf("缺转发槽 1: %s", joined)
	}
	if !strings.Contains(joined, "127.0.0.1:40002:127.0.0.1:22") {
		t.Errorf("缺转发槽 2: %s", joined)
	}
	tail := strings.Join(args[len(args)-4:], " ")
	if tail != "-N -p 9901 192.168.3.2" {
		t.Errorf("结尾应为 -N -p <port> <host>, 得 %q", tail)
	}
}

// 错误分类:覆盖五类稳定错误码。
func TestClassify(t *testing.T) {
	cases := map[string]string{
		"ssh: connect to host 1.2.3.4 port 22: Connection refused": CodeRemoteUnreach,
		"Connection timed out during banner exchange":              CodeRemoteUnreach,
		"Permission denied (publickey).":                           CodeAuthFailed,
		"Warning: password authentication is deprecated":           CodeAuthFailed,
		"bind [127.0.0.1]:40001: Address already in use":           CodePortInUse,
		"channel 2: open failed: administratively prohibited":      CodeForwardForbidden,
		"kex_exchange_identification: Connection closed by remote": CodeSSHExit,
	}
	for stderr, want := range cases {
		if got := Classify(stderr); got != want {
			t.Errorf("Classify(%q) = %q, 期望 %q", stderr, got, want)
		}
	}
}

// 版本解析:OpenSSH_10.3p1 之类。
func TestParseVersion(t *testing.T) {
	major, minor, ok := ParseVersion("OpenSSH_10.3p1, OpenSSL 3.2.0")
	if !ok || major != 10 || minor != 3 {
		t.Errorf("解析不符: %d.%d ok=%v", major, minor, ok)
	}
	if _, _, ok := ParseVersion("garbage"); ok {
		t.Error("垃圾输入应返回 ok=false")
	}
}

// banner 探活:本地假 sshd 立即吐 banner → 命中且内容正确。
func TestBannerProbeSuccess(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			fmt.Fprintf(conn, "SSH-2.0-OpenSSH_10.3\r\n")
			_ = conn.Close()
		}
	}()

	line, err := BannerProbe(ln.Addr().String(), 3*time.Second, nil)
	if err != nil {
		t.Fatalf("BannerProbe: %v", err)
	}
	if !strings.Contains(line, "SSH-2.0") {
		t.Errorf("banner 内容不符: %q", line)
	}
}

// banner 探活:alive=false(进程已退)立即中止,不空等超时。
func TestBannerProbeAbortsWhenDead(t *testing.T) {
	// 连接一个必然拒绝的端口,配合 alive=false → 立即返回错误
	start := time.Now()
	_, err := BannerProbe("127.0.0.1:1", 30*time.Second, func() bool { return false })
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("进程已死应返回错误")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("alive=false 应立即中止, 耗时 %v", elapsed)
	}
}

// FreePort 返回可用端口(冒烟)。
func TestFreePort(t *testing.T) {
	p, err := FreePort()
	if err != nil || p <= 0 || p > 65535 {
		t.Fatalf("FreePort = %d, %v", p, err)
	}
}
