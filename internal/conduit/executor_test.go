package conduit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"
)

func TestCommandArgs(t *testing.T) {
	e := &Executor{SSHBin: "ssh", AliveInt: 30, AliveMax: 3}
	req := Request{Op: OpApply, Host: "192.168.1.50", Port: 7003, Argv: []string{"vmstat", "1", "8"}}
	args, err := e.CommandArgs(req, 2975, "nand")
	if err != nil {
		t.Fatal(err)
	}
	joined := ""
	for _, a := range args {
		joined += a + "\x00"
	}
	// 修复后:位置参数是真实 host,连接目标由 HostName 覆盖到 127.0.0.1:LocalPort,
	// host key 按真实 host:port 校验(不再依赖 [127.0.0.1]:* 映射)。
	for _, want := range []string{
		"-l", "-p", "2975\x00",
		"HostName=127.0.0.1",
		"HostKeyAlias=[192.168.1.50]:7003",
		"192.168.1.50\x00", `'vmstat' '1' '8'` + "\x00",
	} {
		if !bytes.Contains([]byte(joined), []byte(want)) {
			t.Fatalf("args missing %q: %q", want, joined)
		}
	}
	// 多参数必须收敛成单个 ssh 命令参数,且已按远端 shell 规则引用。
	if got, want := args[len(args)-1], `'vmstat' '1' '8'`; got != want {
		t.Fatalf("command arg = %q, want %q", got, want)
	}
	// 位置参数必须是真实 host,不能是 127.0.0.1(否则 ssh config 不生效)。
	// 命令现在只占一个 argv,故 host 在倒数第二位。
	if args[len(args)-2] != "192.168.1.50" {
		t.Fatalf("positional host = %q, want 192.168.1.50", args[len(args)-2])
	}
	// 必须带公钥/严格主机校验参数(D10,安全不降级)。
	if !bytes.Contains([]byte(joined), []byte("PubkeyAuthentication=yes")) ||
		!bytes.Contains([]byte(joined), []byte("StrictHostKeyChecking=yes")) {
		t.Fatalf("D10 args missing: %q", joined)
	}
}

func TestRemoteCommand(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"single script verbatim", []string{`printf "x\n"; echo DONE`}, `printf "x\n"; echo DONE`},
		{"multiple args", []string{"printf", "%s\\n", "hello world"}, `'printf' '%s\n' 'hello world'`},
		{"embedded single quote", []string{"bash", "-lc", "echo 'hi'"}, `'bash' '-lc' 'echo '\''hi'\'''`},
		{"empty arg", []string{"echo", ""}, `'echo' ''`},
		{"unicode and space", []string{"echo", "中文 空格"}, `'echo' '中文 空格'`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := remoteCommand(c.argv)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("remoteCommand(%q) = %q, want %q", c.argv, got, c.want)
			}
		})
	}
	if _, err := remoteCommand(nil); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("empty argv: got %v, want ErrBadRequest", err)
	}
}

func TestHostKeyAlias(t *testing.T) {
	cases := []struct {
		host string
		port int
		want string
	}{
		{"192.168.1.50", 7003, "[192.168.1.50]:7003"},
		{"github.com", 22, "github.com"},
		{"::1", 22, "::1"},
		{"::1", 2222, "[::1]:2222"},
	}
	for _, c := range cases {
		if got := hostKeyAlias(c.host, c.port); got != c.want {
			t.Errorf("hostKeyAlias(%q,%d) = %q, want %q", c.host, c.port, got, c.want)
		}
	}
}

func TestCommandArgsRejectsBadPort(t *testing.T) {
	e := &Executor{}
	if _, err := e.CommandArgs(Request{Argv: []string{"x"}}, 0, ""); err == nil {
		t.Fatal("bad port accepted")
	}
}

func TestExecRunnerExitCode(t *testing.T) {
	r := ExecRunner{}
	// 用 go 自身产出确定退出码:sh -c 在 Windows 不可用,改用本机 shell 仅做本测试。
	// 这里验证 stderr 非 nil 时不 panic 的最小契约;真实退出码语义由 manager 测试覆盖。
	var so, se bytes.Buffer
	code, err := r.Run(context.Background(), "nonexistent-sshlive-binary-xyz", []string{}, &so, &se)
	if err == nil || code != -1 {
		t.Fatalf("want error + -1, got code=%d err=%v", code, err)
	}
}

// ADR-0052:等待失败时不得 spawn 内层 ssh,错误可 errors.Is 到 ErrChannelNotReady。
type countingRunner struct{ calls int }

func (r *countingRunner) Run(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) (int, error) {
	r.calls++
	return 0, nil
}

func TestExecutorWaitsForReadyBeforeRun(t *testing.T) {
	failed := &countingRunner{}
	p := &fakeProvider{channel: LeasedChannel{ID: 7, LocalPort: 2975}, releaseOK: true,
		readyErr: fmt.Errorf("banner 未就绪")}
	e := &Executor{Pool: p, Runner: failed, SSHBin: "ssh", ReadyTimeout: 2 * time.Second}
	_, code, err := e.Run(context.Background(), Request{Host: "h", Port: 22, Argv: []string{"x"}}, io.Discard, io.Discard)
	if !errors.Is(err, ErrChannelNotReady) {
		t.Fatalf("want ErrChannelNotReady, got %v", err)
	}
	if code != -1 || failed.calls != 0 {
		t.Fatalf("内层 ssh 不应在通道未就绪时启动: code=%d calls=%d", code, failed.calls)
	}
	if len(p.readyIDs) != 1 || p.readyIDs[0] != 7 {
		t.Fatalf("wait 应针对通道 7, got %v", p.readyIDs)
	}
}

func TestExecutorRunWhenReady(t *testing.T) {
	ok := &countingRunner{}
	p := &fakeProvider{channel: LeasedChannel{ID: 8, LocalPort: 2975}, releaseOK: true}
	e := &Executor{Pool: p, Runner: ok, SSHBin: "ssh"}
	_, code, err := e.Run(context.Background(), Request{Host: "h", Port: 22, Argv: []string{"x"}}, io.Discard, io.Discard)
	if err != nil || code != 0 || ok.calls != 1 {
		t.Fatalf("warm 通道应直接执行: code=%d calls=%d err=%v", code, ok.calls, err)
	}
}

// ADR-0054 + ADR-0071 ④:审计回调在拿到退出码后触发,载荷是原始 argv/标签/退出码;
// 脱敏由 logging.Sink 在写入时统一负责,回调与 conduit 都不接触秘密。
func TestExecutorAuditCallback(t *testing.T) {
	ok := &countingRunner{}
	p := &fakeProvider{channel: LeasedChannel{ID: 11, LocalPort: 2975}, releaseOK: true}
	var got AuditRecord
	called := 0
	e := &Executor{
		Pool: p, Runner: ok, SSHBin: "ssh",
		OnAudit: func(a AuditRecord) { called++; got = a },
	}
	req := Request{
		Op: OpApply, Host: "10.0.0.7", Port: 7003, AgentName: "ZCode",
		TaskName: "log-analysis", SessionID: "sess-1",
		Argv: []string{"echo", "token=sk-123"},
	}
	_, code, err := e.Run(context.Background(), req, io.Discard, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("执行失败: code=%d err=%v", code, err)
	}
	if called != 1 {
		t.Fatalf("审计回调应恰好一次, got %d", called)
	}
	if got.Host != req.Host || got.Port != req.Port || got.ChannelID != 11 ||
		got.AgentName != "ZCode" || got.TaskName != "log-analysis" || got.SessionID != "sess-1" ||
		got.ExitCode != 0 || got.Err != nil {
		t.Fatalf("审计载荷不符: %+v", got)
	}
	if len(got.Argv) != 2 || got.Argv[1] != "token=sk-123" {
		t.Fatalf("审计 argv 必须是原始值(脱敏在落库侧): %v", got.Argv)
	}
	// 未就绪时内层 ssh 未启动,不应产生 command_executed(无退出码)。
	p2 := &fakeProvider{channel: LeasedChannel{ID: 12, LocalPort: 2976}, releaseOK: true,
		readyErr: fmt.Errorf("not ready")}
	called2 := 0
	e2 := &Executor{Pool: p2, Runner: ok, SSHBin: "ssh", OnAudit: func(AuditRecord) { called2++ }}
	if _, _, err := e2.Run(context.Background(), req, io.Discard, io.Discard); err == nil {
		t.Fatal("want not-ready error")
	}
	if called2 != 0 {
		t.Fatalf("未执行命令不应记 command_executed, got %d", called2)
	}
}

var _ io.Writer = (*bytes.Buffer)(nil)
