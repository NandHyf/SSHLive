// Package ssh 封装用户本机 OpenSSH 的「定位、参数构建、探活与错误分类」。
// 边界见 req §0(D10 定案):sshlive 只调用用户现有 OpenSSH,只读用户 .ssh 配置,
// 不创建/修改/删除任何 SSH 配置与密钥;仅公钥认证;未知主机与密钥变化一律拒绝连接。
//
// 进程生命周期管理(connection worker / 池)属于 internal/connections,不在本包。
package ssh

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// 稳定错误码(Classify 的输出;agent 与 UI 依赖这些码做分支,不解析错误文案)。
const (
	CodeAuthFailed       = "E_AUTH_FAILED"        // 公钥被拒/认证失败
	CodePortInUse        = "E_PORT_IN_USE"        // 本地转发端口被占
	CodeRemoteUnreach    = "E_REMOTE_UNREACHABLE" // 主机不可达/超时
	CodeForwardForbidden = "E_FORWARD_PROHIBITED" // 目标机 sshd 禁止端口转发(策略)
	CodeSSHExit          = "E_SSH_EXIT"           // 其它 ssh 退出
)

// Locate 按定位链返回 ssh 可执行文件路径(D10):
// 环境变量 SSHLIVE_SSH_BIN → openssh-dir → 系统默认链。
func Locate(envBin, opensshDir string) (string, error) {
	gitPath, _ := exec.LookPath("git")
	stat := func(p string) bool { _, err := os.Stat(p); return err == nil }
	return pick(Candidates(envBin, opensshDir, gitPath, runtime.GOOS), stat, exec.LookPath)
}

// pick 依次检查候选:显式路径要求文件存在,"ssh" 走 PATH 查找;全部落空返回明确错误。
// stat/lookPath 参数化以便测试(纯逻辑,不触真实环境)。
func pick(candidates []string, stat func(string) bool, lookPath func(string) (string, error)) (string, error) {
	for _, cand := range candidates {
		if cand == "ssh" {
			if p, err := lookPath("ssh"); err == nil {
				return p, nil
			}
			continue
		}
		if stat(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("未找到 ssh 可执行文件(定位链: SSHLIVE_SSH_BIN → openssh-dir → 系统默认);可设 SSHLIVE_SSH_BIN 指定")
}

// Candidates 返回按优先级排列的候选路径(纯函数,便于测试)。
// gitPath 由调用方经 exec.LookPath("git") 解析;空串表示无 git。
func Candidates(envBin, opensshDir, gitPath, goos string) []string {
	var out []string
	if envBin != "" {
		out = append(out, envBin)
	}
	if opensshDir != "" {
		out = append(out, filepath.Join(opensshDir, binName(goos)))
	}
	switch goos {
	case "windows":
		if gitPath != "" {
			out = append(out, filepath.Join(filepath.Dir(gitPath), "..", "usr", "bin", "ssh.exe"))
		}
		out = append(out, `C:\Windows\System32\OpenSSH\ssh.exe`)
	default:
		out = append(out, "/usr/bin/ssh", "/usr/local/bin/ssh")
	}
	out = append(out, "ssh") // 兜底:PATH
	return out
}

func binName(goos string) string {
	if goos == "windows" {
		return "ssh.exe"
	}
	return "ssh"
}

// CheckBinary 验证 ssh 可执行并可运行,返回版本首行(§13.4 第 11 步)。
// ssh -V 把版本写到 stderr 且退出码为 0,故用 CombinedOutput。
func CheckBinary(bin string) (string, error) {
	out, err := exec.Command(bin, "-V").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("验证 %s: %w(输出: %s)", bin, err, string(out))
	}
	return firstLine(string(out)), nil
}

var versionRe = regexp.MustCompile(`OpenSSH[_-]?(\d+)\.(\d+)`)

// ParseVersion 从版本行提取主/次版本号;无法解析返回 false。
// 当前仅测试使用(ssh_test.go),CheckBinary/生产路径不解析版本号。
func ParseVersion(line string) (major, minor int, ok bool) {
	m := versionRe.FindStringSubmatch(line)
	if len(m) != 3 {
		return 0, 0, false
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor, true
}

// Forward 描述一个逻辑转发槽位:本地监听端口 → 远端目标端口(req §2.4a:
// v0.1 转发目标 = 该主机 sshd 自身,即 remotePort;每连接固定预启 5 个 -L 槽)。
type Forward struct {
	LocalPort  int
	RemotePort int
}

// CommonArgs 所有 ssh 调用共享的安全与保活参数(D10 + Q9.4):
//   - 仅公钥认证,拒绝任何交互式/密码认证;
//   - 未知主机与密钥变化一律拒绝连接(StrictHostKeyChecking=yes,不写 known_hosts);
//   - 保活走加密通道内应用层心跳(ServerAlive*),周期来自配置(默认 30s/3 次);
//   - ExitOnForwardFailure:任一转发起不来即失败,不留假通道。
func CommonArgs(aliveInterval, aliveCountMax int) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "PubkeyAuthentication=yes",
		"-o", "PasswordAuthentication=no",
		"-o", "KbdInteractiveAuthentication=no",
		"-o", "ServerAliveInterval=" + strconv.Itoa(aliveInterval),
		"-o", "ServerAliveCountMax=" + strconv.Itoa(aliveCountMax),
		"-o", "ExitOnForwardFailure=yes",
		"-o", "TCPKeepAlive=no",
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=yes",
	}
}

// ConnectionArgs 构建「每连接一进程」的完整参数:
// 公共参数 + 全部 -L 转发槽 + 不执行远端命令(-N) + 登录端口 + 目标主机。
func ConnectionArgs(host string, sshPort int, forwards []Forward, aliveInterval, aliveCountMax int) []string {
	args := CommonArgs(aliveInterval, aliveCountMax)
	for _, f := range forwards {
		args = append(args,
			"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", f.LocalPort, f.RemotePort),
		)
	}
	args = append(args, "-N", "-p", strconv.Itoa(sshPort), host)
	return args
}

// FreePort 向 OS 要一个空闲的本地回环端口(给转发槽分配本地监听用)。
// 存在释放后被抢占的小窗口(TOCTOU);ExitOnForwardFailure 会让 ssh 自己报错兜底。
func FreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("申请本地端口: %w", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// BannerProbe 经本地转发口读取远端 sshd 的预认证 banner,作为端到端健康探测:
// 不登录、不执行命令、不在远端留任何痕迹。本地端口由 ssh 稍后绑好,故轮询重试;
// alive 返回 false(进程已退)立即中止。节流保守(1s):高频无认证探测会触发
// NAS 类系统的源 IP 封禁——礼貌探测是兼容性要求(Q1.4)。
func BannerProbe(localEndpoint string, timeout time.Duration, alive func() bool) (string, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if alive != nil && !alive() {
			return "", fmt.Errorf("ssh 进程在探活期间退出")
		}
		conn, err := net.DialTimeout("tcp", localEndpoint, 800*time.Millisecond)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(timeout))
			line, rerr := readLine(conn)
			_ = conn.Close()
			if rerr == nil || line != "" {
				return strings.TrimSpace(line), nil
			}
			lastErr = rerr
		} else {
			lastErr = err
		}
		time.Sleep(1 * time.Second)
	}
	return "", fmt.Errorf("banner 未就绪(%s 超时): %v", timeout, lastErr)
}

func readLine(conn net.Conn) (string, error) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 512), 4096)
	if !scanner.Scan() {
		return "", scanner.Err()
	}
	return scanner.Text(), nil
}

// Classify 从 ssh stderr 猜测失败类别(供日志与 UI 展示;D3.2 定案:
// 所有失败一律重试 2 次,分类不再决定是否重试)。
func Classify(stderr string) string {
	s := strings.ToLower(stderr)
	switch {
	case strings.Contains(s, "administratively prohibited"),
		strings.Contains(s, "open failed"):
		return CodeForwardForbidden
	case strings.Contains(s, "permission denied"),
		strings.Contains(s, "authentication"),
		strings.Contains(s, "no more authentication"),
		strings.Contains(s, "publickey"),
		strings.Contains(s, "password"):
		return CodeAuthFailed
	case strings.Contains(s, "address already in use"),
		strings.Contains(s, "bind:"),
		strings.Contains(s, "cannot listen"):
		return CodePortInUse
	case strings.Contains(s, "timed out"),
		strings.Contains(s, "connection refused"),
		strings.Contains(s, "unreachable"),
		strings.Contains(s, "could not resolve"),
		strings.Contains(s, "connection reset"):
		return CodeRemoteUnreach
	default:
		return CodeSSHExit
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}
