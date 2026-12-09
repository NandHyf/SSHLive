package conduit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"sshlive/internal/ssh"
)

// ErrChannelNotReady 是 ADR-0052 的等待失败哨兵:通道已确保但连接未及活跃。
// manager.classify 映射为 E_TUNNEL_NOT_READY,与连接层/命令层失败区分。
var ErrChannelNotReady = errors.New("通道未就绪")

// DefaultReadyTimeout 对齐 connections.ProbeTimeout:只等一次探活周期,
// 不跟随后台 3×30s 重试链路。
const DefaultReadyTimeout = 12 * time.Second

// Runner 抽象「启动一条内层 ssh 命令」(测试注入 fake)。
// 返回的 exitCode 语义:0..255 = 远端命令退出码;-1 = 连接层失败(ssh 自身 255/无法启动)。
type Runner interface {
	Run(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) (exitCode int, err error)
}

// ExecRunner 用 os/exec 调本机 OpenSSH。
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		code := ee.ExitCode()
		if code == 255 {
			return -1, fmt.Errorf("内层 ssh 连接层失败: %w", err)
		}
		return code, nil
	}
	return -1, err
}

// Executor 把一次申请变成「确保通道 → spawn 内层 ssh → 等退出码」。
type Executor struct {
	Pool         ChannelProvider
	SSHBin       string
	AliveInt     int
	AliveMax     int
	Runner       Runner
	ResolveUser  func(host string) (string, error) // nil → 不注入 -l(由 ssh config 决定)
	ReadyTimeout time.Duration                     // <=0 取 DefaultReadyTimeout(ADR-0052)
	// OnAudit 在拿到内层 ssh 退出码后回调(ADR-0054;ADR-0071 ④ 后脱敏收归 logging.Sink)。
	// 载荷是原始 argv 与标签:注入方只构造原始记录交 logging.Sink 脱敏/落库,
	// conduit 执行链不接触任何秘密字面值。
	OnAudit func(AuditRecord)
}

// AuditRecord 是一次命令执行的审计原始载荷(未脱敏)。
type AuditRecord struct {
	Host      string
	Port      int
	AgentName string
	TaskName  string
	SessionID string
	Argv      []string
	ChannelID int64
	ExitCode  int
	Err       error // 连接层/启动失败;nil 表示拿到了远端退出码
}

// ChannelProvider 是 Pool 所需的最小接口(测试注入 fake)。
type ChannelProvider interface {
	Ensure(dev Dev, task Task) (LeasedChannel, error)
	WaitReady(ctx context.Context, channelID int64, timeout time.Duration) error
	Release(channelID int64) bool
}

// Dev / Task / LeasedChannel 是 connections 对应类型的镜像,避免 conduit 反向依赖 connections 的具体类型。
// bootstrap 处做薄适配。
type Dev struct {
	Host    string
	SSHPort int
}

type Task struct {
	AgentName string
	TaskName  string
	SessionID string
}

type LeasedChannel struct {
	ID        int64
	LocalPort int
}

// CommandArgs 构建内层 ssh 的 argv。
// 命令参数收敛为单个 argv(见 remoteCommand),避免 OpenSSH 拼接多个参数时丢引号。
// 内层经外层 -L 的本地动态端口连远端 sshd,但 host key 必须按真实 host:port 校验
// (ADR-0040 修复):HostName 把连接目标改回 127.0.0.1:LocalPort,HostKeyAlias 指定
// known_hosts 里真实端点的键,位置参数用真实 host 以保留 ssh config 的 User/IdentityFile 语义。
func (e *Executor) CommandArgs(req Request, localPort int, user string) ([]string, error) {
	if localPort < 1 || localPort > 65535 {
		return nil, fmt.Errorf("conduit: 非法 local_port %d", localPort)
	}
	args := ssh.CommonArgs(e.AliveInt, e.AliveMax)
	// 内层是「经隧道再开一条 ssh」,不继承外层的 -N/-L;只保留公钥/严格主机校验/保活。
	if user != "" {
		args = append(args, "-l", user)
	}
	args = append(args,
		"-o", "HostName=127.0.0.1",
		"-o", "HostKeyAlias="+hostKeyAlias(req.Host, req.Port),
		"-p", strconv.Itoa(localPort),
		req.Host,
	)
	cmd, err := remoteCommand(req.Argv)
	if err != nil {
		return nil, err
	}
	args = append(args, cmd)
	return args, nil
}

// remoteCommand 把 argv 收敛成单个 ssh 命令参数。
// OpenSSH 会把多个命令参数用空格拼成一个字符串交给远端 shell,
// 所以引用必须在这里完成,否则调用方的引号会在远端被吞掉。
//   - len==1:视为完整 shell 脚本,原样透传(保持既有单字符串用法)
//   - len >1:逐项单引号包裹,内部单引号用反斜杠转义,空格连接
func remoteCommand(argv []string) (string, error) {
	if len(argv) == 0 {
		return "", fmt.Errorf("%w: argv 为空", ErrBadRequest)
	}
	if len(argv) == 1 {
		return argv[0], nil
	}
	parts := make([]string, 0, len(argv))
	for _, arg := range argv {
		parts = append(parts, "'"+strings.ReplaceAll(arg, "'", `'\''`)+"'")
	}
	return strings.Join(parts, " "), nil
}

// hostKeyAlias 返回 known_hosts 中该端点的键名,对齐 OpenSSH 的规范化:
// 端口 22 用裸 host;非 22 用 [host]:port(IPv6 本身带冒号,仍需方括号)。
func hostKeyAlias(host string, port int) string {
	if port == 22 {
		return host
	}
	return "[" + host + "]:" + strconv.Itoa(port)
}

// Run 执行申请:拿通道 → 构建参数 → 跑内层 ssh。
// 兼容 shim:当前仅测试/旧调用方使用;拿到退出码后立即触发审计回调。
// 生产路径请用 RunWithAudit,把回调推迟到 exit 帧之后(PERF-03),避免同步审计拖慢 agent 返回。
func (e *Executor) Run(ctx context.Context, req Request, stdout, stderr io.Writer) (LeasedChannel, int, error) {
	ch, code, err, audit := e.RunWithAudit(ctx, req, stdout, stderr)
	if audit != nil {
		e.emitAudit(*audit)
	}
	return ch, code, err
}

// RunWithAudit 与 Run 相同,但把审计载荷返回给调用方而不直接回调。
// audit==nil 表示内层 ssh 未执行(如通道未就绪),不产生 command_executed。
func (e *Executor) RunWithAudit(ctx context.Context, req Request, stdout, stderr io.Writer) (LeasedChannel, int, error, *AuditRecord) {
	ch, err := e.Pool.Ensure(Dev{Host: req.Host, SSHPort: req.Port},
		Task{AgentName: req.AgentName, TaskName: req.TaskName, SessionID: req.SessionID})
	if err != nil {
		return LeasedChannel{}, -1, err, nil
	}
	// ADR-0052:Ensure 可能在连接仍为 RESERVED/launching 时就返回 LocalPort;
	// 先等后台 probe 把连接置为 active,再 spawn 内层 ssh,避免外层 -L 尚未监听时
	// 内层 ssh 立刻连上去拿到 "connection refused" → rc 255 的假失败。
	timeout := e.ReadyTimeout
	if timeout <= 0 {
		timeout = DefaultReadyTimeout
	}
	if err := e.Pool.WaitReady(ctx, ch.ID, timeout); err != nil {
		return ch, -1, fmt.Errorf("%w: %v", ErrChannelNotReady, err), nil
	}
	user := ""
	if e.ResolveUser != nil {
		user, _ = e.ResolveUser(req.Host) // 解析失败不阻断:交回 ssh config 决定
	}
	args, err := e.CommandArgs(req, ch.LocalPort, user)
	if err != nil {
		return ch, -1, err, nil
	}
	runner := e.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	code, err := runner.Run(ctx, e.SSHBin, args, stdout, stderr)
	return ch, code, err, &AuditRecord{
		Host:      req.Host,
		Port:      req.Port,
		AgentName: req.AgentName,
		TaskName:  req.TaskName,
		SessionID: req.SessionID,
		Argv:      req.Argv,
		ChannelID: ch.ID,
		ExitCode:  code,
		Err:       err,
	}
}

// emitAudit 触发注入的审计回调;Manager 在 exit/error 帧写出后调用(PERF-03)。
func (e *Executor) emitAudit(rec AuditRecord) {
	if e.OnAudit != nil {
		e.OnAudit(rec)
	}
}
