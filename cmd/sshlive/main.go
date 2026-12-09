// Command sshlive 是 CLI 单一入口(ADR-0026:子命令 + 单字 flag):
//
//	sshlive start [-w [port]]   启动 Manager;带 -w 时打开 WebUI
//	sshlive shutdown            关停 Manager(带完成确认)
//	sshlive set-passwd          首次设置 WebUI 密码(ADR-0070)
//	sshlive change-passwd       修改 WebUI 密码(就地重试)
//	sshlive conduit ... -- cmd  经 conduit 端点在远端执行命令(ADR-0040)
//	sshlive -b/--browse         打开已运行的 WebUI(后端未运行则报错)
//	sshlive -s/--status         单次状态快照输出
//	sshlive -p/--panel          流式终端监看
//	sshlive -v/-h/-l            版本/帮助/API 列表
//
// CLI 是短生命周期客户端(§13.1):不直接管理 SSH 连接,一切经 127.0.0.1 HTTP(D15,ipc 包)。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"sshlive/internal/api"
	"sshlive/internal/auth"
	"sshlive/internal/bootstrap"
	"sshlive/internal/conduit"
	"sshlive/internal/config"
	"sshlive/internal/instance"
	"sshlive/internal/ipc"
	"sshlive/internal/notify"
	"sshlive/internal/state"
)

// version 是 sshlive 产品发布版本,-v/--version、/api/health、/api/meta 同源;
// config 包内 configFileVersion 是 sshlive.json 文件 schema 标记(两者语义不同,不随产品版本递增)。
const version = "0.8.0"

// serveEnv / serveEnvVal / portEnv 是 -w 冷启动时传递给分离子进程的环境变量(ADR-0018)。
const (
	serveEnv    = "SSHLIVE_SERVE"
	serveEnvVal = "1"
	portEnv     = "SSHLIVE_PORT"
)

func main() {
	// 分离子进程路径(ADR-0018):环境变量标记 → 阻塞运行 Manager
	if os.Getenv(serveEnv) == serveEnvVal {
		os.Exit(serve())
	}
	os.Exit(run(os.Args[1:]))
}

// serve 是 Manager 进程体(阻塞直至退出)。
func serve() int {
	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	port := 0
	if p, err := strconv.Atoi(os.Getenv(portEnv)); err == nil {
		port = p
	}
	// OnReady:把实际绑定地址写到 stderr,供前台/systemd 模式直接看到(分离模式下
	// stderr 被丢弃,但 CLI start 已按同一端口优先级打印提示,两者一致)。
	if err := bootstrap.Run(bootstrap.Options{
		Dir: dir, Port: port, Version: version,
		OnReady: func(addr string) { fmt.Fprintln(os.Stderr, "sshlive: READY @ http://"+addr) },
		Tray:    true, // 系统托盘是主进程组成部分;不支持的平台由 tray/bootstrap 降级无头
	}); err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	return 0
}

// run 解析并执行一次 CLI 请求;返回进程退出码。
// ADR-0026:子命令 start/shutdown 必须完整输入;其余为单字 + 长 flag 双注册。
func run(args []string) int {
	// 子命令分派:仅第一个参数为 start/shutdown 时进入(不设单字缩写)
	if len(args) > 0 {
		switch args[0] {
		case "start":
			return runStart(args[1:])
		case "shutdown":
			if code := rejectExtraArgs(args[1:]); code != 0 {
				return code
			}
			return runShutdown()
		case "set-passwd":
			if code := rejectExtraArgs(args[1:]); code != 0 {
				return code
			}
			return runSetPasswd()
		case "change-passwd":
			if code := rejectExtraArgs(args[1:]); code != 0 {
				return code
			}
			return runChangePasswd()
		case "conduit":
			return runConduit(args[1:])
		}
	}

	// 根 -w/--webui 已移除(ADR-0026):在 flag.Parse 之前拦截,给出迁移提示,
	// 否则 flag 包会直接报裸错并打印默认英文 usage。
	if hasRootWebuiFlag(args) {
		fmt.Fprintln(os.Stderr, activeText().ErrRootWebui)
		return 2
	}

	fs := flag.NewFlagSet("sshlive", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var showVersion, help, listAPI, status, panel, browse bool
	fs.BoolVar(&showVersion, "version", false, "打印版本")
	fs.BoolVar(&showVersion, "v", false, "同 --version")
	fs.BoolVar(&help, "help", false, "打印帮助")
	fs.BoolVar(&help, "h", false, "同 --help")
	fs.BoolVar(&listAPI, "list-api", false, "打印 HTTP API 列表(TSV)")
	fs.BoolVar(&listAPI, "l", false, "同 --list-api")
	fs.BoolVar(&browse, "browse", false, "打开已运行的 WebUI(后端未运行则报错)")
	fs.BoolVar(&browse, "b", false, "同 --browse")
	fs.BoolVar(&status, "status", false, "单次状态快照输出")
	fs.BoolVar(&status, "s", false, "同 --status")
	fs.BoolVar(&panel, "panel", false, "流式终端监看(ANSI/VT)")
	fs.BoolVar(&panel, "p", false, "同 --panel")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 { // 未知位置参数(子命令只认 start/shutdown)
		fmt.Fprintf(os.Stderr, activeText().ErrUnknownCmd, fs.Arg(0))
		return 2
	}

	// 动作 flag 冲突检测(一次仅一个动作)
	actions := 0
	for _, b := range []*bool{&showVersion, &help, &listAPI, &browse, &status, &panel} {
		if *b {
			actions++
		}
	}
	if actions > 1 {
		fmt.Fprintln(os.Stderr, activeText().ErrConflict)
		return 2
	}

	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}

	switch {
	case showVersion:
		fmt.Println("sshlive", version)
	case help:
		usage(os.Stdout)
	case listAPI:
		if err := api.PrintRoutes(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "sshlive:", err)
			return 1
		}
	case browse:
		return runBrowse(dir)
	case status:
		return runStatus(dir)
	case panel:
		return runPanel(dir)
	default:
		// 无动作 flag:已运行 → 提示。
		// 理想设计:Q1.7「无 flag 冲突 + 已运行」用系统弹窗提示。
		// 实际实现:以控制台提示代替系统弹窗(ADR-0003 零依赖,偏差已接受、不排期,见 HANDOFF)。
		base, ok, err := runningBase(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, activeText().ErrConfigLoad, err)
			return 1
		}
		if ok {
			fmt.Printf(activeText().MsgAlreadyRunning, displayBase(base))
			return 0
		}
		usage(os.Stdout)
	}
	return 0
}

// rejectExtraArgs 拦截子命令后的多余位置参数。与 start 一致:拒绝而非静默执行,
// 尤其避免 `shutdown <拼错的参数>` 这类输入仍然关停 Manager。
func rejectExtraArgs(args []string) int {
	if len(args) > 0 {
		fmt.Fprintf(os.Stderr, activeText().ErrExtraArg, args[0])
		return 2
	}
	return 0
}

// runStart 是 `sshlive start [-w [port]]`:确保 Manager 运行;带 -w 时额外打开 WebUI。
func runStart(args []string) int {
	args = normalizeWebuiFlag(args)
	fs := flag.NewFlagSet("sshlive start", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var port int
	fs.IntVar(&port, "webui", -1, "启动 WebUI 并指定端口(0=用配置/默认 8534)")
	fs.IntVar(&port, "w", -1, "同 --webui")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, activeText().ErrUnknownCmd, fs.Arg(0))
		return 2
	}
	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	if port < 0 { // 裸 start:只确保 Manager 运行,不开浏览器
		_, code := ensureManager(dir, 0, false)
		return code
	}
	_, code := ensureManager(dir, port, true) // start -w:确保运行 + 打开浏览器
	return code
}

// runShutdown 是 `sshlive shutdown`:POST /api/shutdown 后轮询 health 至不可用(带完成确认)。
func runShutdown() int {
	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	base := resolveBase(dir, cfg, 0)
	cli := ipc.NewClient(base, "", 3*time.Second)
	if !cli.Healthy() {
		fmt.Println(activeText().MsgShutdownNotRunning)
		return 0
	}
	// C4-b:关停前先取统计并打印,让"关停是破坏性操作"在 CLI 侧明确可见。
	var summary struct {
		ActiveConns     int `json:"active_conns"`
		RunningChannels int `json:"running_channels"`
	}
	if err := cli.Get("/api/exit-summary", &summary); err == nil &&
		(summary.ActiveConns > 0 || summary.RunningChannels > 0) {
		fmt.Printf(activeText().MsgShutdownStats, summary.ActiveConns, summary.RunningChannels)
	}
	if err := cli.Post("/api/shutdown", nil, nil); err != nil {
		fmt.Fprintf(os.Stderr, activeText().ErrShutdownFail, err)
		return 1
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if !cli.Healthy() {
			fmt.Println(activeText().MsgShutdownOK)
			return 0
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, activeText().ErrShutdownTimeout)
	return 1
}

// runBrowse 是 `sshlive -b/--browse`:仅打开已运行的 WebUI,不触发启动。
func runBrowse(dir string) int {
	cfg, err := loadConfig(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	base := resolveBase(dir, cfg, 0)
	cli := ipc.NewClient(base, "", 2*time.Second)
	if !cli.Healthy() {
		fmt.Fprintln(os.Stderr, activeText().ErrBackendDown)
		return 1
	}
	if err := bootstrap.OpenBrowser(base); err != nil {
		fmt.Fprintf(os.Stderr, activeText().MsgBrowseFail, displayBase(base), err)
		return 0
	}
	fmt.Printf(activeText().MsgBrowseOK, displayBase(base))
	return 0
}

// ---- ADR-0027 密码状态机子命令 ----

// openAuth 打开数据目录的密码状态机。
func openAuth(dir string) (*auth.Manager, int) {
	am, err := auth.Open(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return nil, 1
	}
	return am, 0
}

// runSetPasswd 是 `sshlive set-passwd`:首次设置密码(两次无回显输入)。
func runSetPasswd() int {
	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	am, code := openAuth(dir)
	if code != 0 {
		return code
	}
	if am.HasPassword() {
		fmt.Fprint(os.Stdout, activeText().AuthAlreadySet)
		return 0
	}
	t := activeText()

	// 与 change-passwd 同款三段就地重试:空/不一致提示后重新提示,只有读失败才退出。
	// 读失败带阶段前缀(New/Confirm),便于定位是哪一次终端读取出错。
	var p1 string
	for {
		p1, err = auth.ReadPassword(t.AuthPromptNew)
		if err != nil {
			fmt.Fprintf(os.Stderr, t.AuthReadFailNew, err)
			return 1
		}
		if p1 == "" {
			fmt.Fprint(os.Stderr, t.AuthEmptyNew)
			continue
		}
		break
	}
	for {
		p2, err := auth.ReadPassword(t.AuthPromptConfirm)
		if err != nil {
			fmt.Fprintf(os.Stderr, t.AuthReadFailConfirm, err)
			return 1
		}
		if p2 == "" || p2 != p1 {
			fmt.Fprint(os.Stderr, t.AuthChangeMismatch)
			continue
		}
		break
	}
	if err := am.Setup(p1); err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	fmt.Fprint(os.Stdout, t.AuthSetupOK)
	return 0
}

// runChangePasswd 是 `sshlive change-passwd`:验证旧密码 + 两次新密码(ADR-0070)。
// 三段输入各自就地重试;校验类错误不退出,只有读失败和非空但错误的旧密码才退出 1。
func runChangePasswd() int {
	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	am, code := openAuth(dir)
	if code != 0 {
		return code
	}
	if !am.HasPassword() {
		fmt.Fprint(os.Stdout, activeText().AuthNotSet)
		return 0
	}
	t := activeText()

	// 旧密码:空 → 提示并重新提示旧密码;非空但错误 → 退出 1(改密不接锁定,ADR-0068)。
	var old string
	for {
		old, err = auth.ReadPassword(t.AuthPromptOld)
		if err != nil {
			fmt.Fprintf(os.Stderr, t.AuthReadFailOld, err)
			return 1
		}
		if old == "" {
			fmt.Fprint(os.Stderr, t.AuthEmptyOld)
			continue
		}
		break
	}
	if !am.Verify(old) {
		fmt.Fprint(os.Stderr, t.AuthBadOld)
		return 1
	}

	// 新密码:按下回车后为空 → 提示并重新提示新密码。
	var p1 string
	for {
		p1, err = auth.ReadPassword(t.AuthPromptNew)
		if err != nil {
			fmt.Fprintf(os.Stderr, t.AuthReadFailNew, err)
			return 1
		}
		if p1 == "" {
			fmt.Fprint(os.Stderr, t.AuthEmptyNew)
			continue
		}
		break
	}

	// 确认密码:空或与新密码不一致 → 提示并重新提示确认。
	for {
		p2, err := auth.ReadPassword(t.AuthPromptConfirm)
		if err != nil {
			fmt.Fprintf(os.Stderr, t.AuthReadFailConfirm, err)
			return 1
		}
		if p2 == "" || p2 != p1 {
			fmt.Fprint(os.Stderr, t.AuthChangeMismatch)
			continue
		}
		break
	}

	// ADR-0056/0070:新密码不得与旧密码相同。
	if p1 == old {
		fmt.Fprint(os.Stderr, t.AuthSameAsOld)
		return 1
	}
	if err := am.ChangeVerified(p1); err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	fmt.Fprint(os.Stdout, t.AuthPasswdOK)
	return 0
}

// hasRootWebuiFlag 判断根命令参数中是否出现已移除的 -w/--webui(含 =值 形式)。
func hasRootWebuiFlag(args []string) bool {
	for _, a := range args {
		if a == "-w" || a == "--webui" || strings.HasPrefix(a, "-w=") || strings.HasPrefix(a, "--webui=") {
			return true
		}
	}
	return false
}

// normalizeWebuiFlag 归一化 -w/--webui 为可解析形式:
//   - 裸 flag → -webui=0(使用配置/默认端口)
//   - 紧跟合法端口(0-65535) → -webui=<port>,支持 `start -w 9000` 空格写法
//   - 非法/缺失值 → -webui=0,剩余参数交给 flag 包报错(保持错误可见)
func normalizeWebuiFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a != "-w" && a != "--webui" {
			out = append(out, a)
			continue
		}
		if i+1 < len(args) {
			if p, err := strconv.Atoi(args[i+1]); err == nil && p >= 0 && p <= 65535 {
				out = append(out, "-webui="+args[i+1])
				i++
				continue
			}
		}
		out = append(out, "-webui=0")
	}
	return out
}

// usage 打印帮助(§4.10 语义)。
func usage(w io.Writer) {
	fmt.Fprint(w, activeText().Help)
}

// ---- 公共装配 ----

// loadConfig 加载配置(CLI 只读;损坏 JSON 为明确错误)。
func loadConfig(dir string) (*config.Config, error) {
	return config.Load(dir)
}

// listenBase 按 help 承诺的优先级得到 Manager 基地址:CLI 显式端口 >
// cfg.WebUIPort > 8534(同端口架构,§5);主机取 cfg.Listen(异常回落回环)。
// 注意不读 cfg.Listen 自带的端口——它与 WebUIPort 语义重复且会与之冲突。
func listenBase(cfg *config.Config, portFlag int) string {
	host := "127.0.0.1"
	if h, _, err := splitHostPort(cfg.Listen); err == nil && h != "" {
		host = h
	}
	port := portFlag
	if port <= 0 {
		port = cfg.WebUIPort
	}
	if port <= 0 {
		port = 8534
	}
	return "http://" + host + ":" + strconv.Itoa(port)
}

// resolveBase 返回本用户 Manager 的基地址(ADR-0055):优先读实例文件里的实际
// 监听地址,并用 /api/health.instance_id + /api/meta.data_dir 核对是本用户实例;
// 文件缺失/失效(崩溃残留、端口被别人占)时回退到固定端口计算。
func resolveBase(dir string, cfg *config.Config, portFlag int) string {
	fallback := listenBase(cfg, portFlag)
	info, err := instance.Read(dir)
	if err != nil || info.Listen == "" || info.InstanceID == "" {
		return fallback
	}
	cli := ipc.NewClient("http://"+info.Listen, "", 2*time.Second)
	var health struct {
		InstanceID string `json:"instance_id"`
	}
	if err := cli.Get("/api/health", &health); err != nil || health.InstanceID != info.InstanceID {
		return fallback
	}
	var meta struct {
		DataDir string `json:"data_dir"`
	}
	if err := cli.Get("/api/meta", &meta); err != nil || meta.DataDir != dir {
		return fallback
	}
	return "http://" + info.Listen
}

// ownBase 判定"该地址上的 Manager 是否属于本用户"(ADR-0055)。resolveBase 优先用
// 实例文件;文件缺失(老版本实例)时用 /api/meta.data_dir 兜底核对,避免把别的用户的
// 实例当成自己的(WebUI/SSE 串到别人进程)。
func ownBase(dir string, cfg *config.Config, portFlag int) (string, bool) {
	base := resolveBase(dir, cfg, portFlag)
	cli := ipc.NewClient(base, "", 2*time.Second)
	var health struct {
		OK bool `json:"ok"`
	}
	if err := cli.Get("/api/health", &health); err != nil || !health.OK {
		return base, false
	}
	var meta struct {
		DataDir string `json:"data_dir"`
	}
	if err := cli.Get("/api/meta", &meta); err != nil || meta.DataDir != dir {
		return base, false
	}
	return base, true
}

// displayBase 仅用于面向用户的提示文本:回环 IP 换成 localhost;
// API 调用与浏览器打开仍用原始 base(非回环监听不受影响)。
func displayBase(base string) string {
	return strings.Replace(base, "http://127.0.0.1:", "http://localhost:", 1)
}

// runningBase 返回已运行实例的基地址(健康探测通过);未运行返回 false。
// 配置加载失败单独返回 error,不让调用方误判为「未运行」而掩盖配置错误。
func runningBase(dir string) (string, bool, error) {
	cfg, err := loadConfig(dir)
	if err != nil {
		return "", false, err
	}
	base, ok := ownBase(dir, cfg, 0)
	return base, ok, nil
}

// ---- start(§13.5 冷启动);ensureManager 供 start / start -w 共用 ----

// ensureManager 确保 Manager 健康运行(不存在则自分离拉起,ADR-0018)。
// openBrowser=true 时就绪后打开 WebUI。返回 (base, 退出码);退出码 0 表示成功。
func ensureManager(dir string, portFlag int, openBrowser bool) (string, int) {
	cfg, err := loadConfig(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return "", 1
	}
	base, running := ownBase(dir, cfg, portFlag)
	t := activeText()

	// 已运行 → 单实例「切换」分支(Q1.7)
	if running {
		if openBrowser {
			if err := bootstrap.OpenBrowser(base); err != nil {
				fmt.Println("sshlive:", displayBase(base), err)
			} else {
				fmt.Printf(t.MsgAlreadyRunning, displayBase(base))
			}
		} else {
			fmt.Printf(t.MsgAlreadyRunning, displayBase(base))
		}
		return base, 0
	}

	// 冷启动(ADR-0018):分离拉起自身 serve 模式,等待健康就绪。
	// ADR-0055:spawn 用配置端口,Manager 在候选序列里自行顺延;就绪后重读实例文件拿实际地址。
	if err := bootstrap.SpawnDetachedManager("", portFromBase(base)); err != nil {
		fmt.Fprintf(os.Stderr, t.ErrStartFailed, err)
		return "", 1
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if actual, ok := ownBase(dir, cfg, portFlag); ok {
			base = actual
			if openBrowser {
				if err := bootstrap.OpenBrowser(base); err != nil {
					fmt.Fprintf(os.Stderr, t.MsgBrowseFail, displayBase(base), err)
				} else {
					fmt.Printf(t.MsgStartedUI, displayBase(base))
				}
			} else {
				fmt.Printf(t.MsgStarted, displayBase(base))
			}
			return base, 0
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, t.ErrStartTimeout)
	return "", 1
}

func portFromBase(base string) int {
	u, err := url.Parse(base)
	if err != nil {
		return 0
	}
	_, port, err := splitHostPort(u.Host)
	if err != nil {
		return 0
	}
	return port
}

// ---- -s/--status(§4.10:单次快照,不触发启动) ----

type statusRow struct {
	Name        string
	Addr        string
	State       string
	Channels    string
	Connections string
}

// fetchNotices 读取应用级通知 peek 快照(ADR-0051);失败时返回空快照,不影响主状态输出。
func fetchNotices(cli *ipc.Client) notify.Snapshot {
	var snap notify.Snapshot
	if err := cli.Get("/api/notifications", &snap); err != nil {
		return notify.Snapshot{Notices: []notify.Notice{}}
	}
	return snap
}

// noticeLine 构造固定首行 NOTICE(ADR-0051):4 列 TSV,括号为展示后未展示余数。
func noticeLine(n *notify.Notice, remaining int) string {
	if n == nil {
		return "NOTICE\tNONE\t-\t-"
	}
	return fmt.Sprintf("NOTICE\t%s\t%s（%d）\t%s", n.Level, n.Summary, remaining, n.Since)
}

func runStatus(dir string) int {
	cfg, err := loadConfig(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	base := resolveBase(dir, cfg, 0)
	cli := ipc.NewClient(base, "", 5*time.Second)
	if !cli.Healthy() {
		fmt.Println("STOPPED")
		return 0
	}

	var out struct {
		Devices []state.DeviceView `json:"devices"`
		Counts  map[string]int     `json:"counts"`
	}
	if err := cli.Get("/api/devices", &out); err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}

	// ADR-0051:单次快照 peek 队列第一条;不消费、不受 -p 过程机制约束。
	snap := fetchNotices(cli)
	var first *notify.Notice
	if len(snap.Notices) > 0 {
		first = &snap.Notices[0]
	}
	remaining := 0
	if snap.Unread > 0 {
		remaining = snap.Unread - 1
	}
	fmt.Println(noticeLine(first, remaining))
	fmt.Println("NAME\tADDRESS\tSTATE\tCHANNELS\tCONNECTIONS")
	for _, d := range out.Devices {
		fmt.Printf("%s\t%s\t%s\t%d/10\t%d/2\n",
			d.Name, d.Addr, d.State, d.Channels.Used, d.Connections.Used)
	}
	fmt.Printf("COUNTS\tin-use=%d idle=%d retrying=%d failed=%d stopped=%d\n",
		out.Counts["in-use"], out.Counts["idle"], out.Counts["retrying"],
		out.Counts["failed"], out.Counts["stopped"])
	return 0
}

// ---- -p/--panel(§4.10:ANSI/VT 流式重绘;reqq I2) ----

func runPanel(dir string) int {
	cfg, err := loadConfig(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	base := resolveBase(dir, cfg, 0)
	cli := ipc.NewClient(base, "", 5*time.Second)
	if !cli.Healthy() {
		fmt.Fprintln(os.Stderr, activeText().ErrPanelNotRunning)
		return 1
	}

	var meta struct {
		HeartbeatInterval int    `json:"heartbeat_interval"`
		Version           string `json:"version"`
	}
	if err := cli.Get("/api/meta", &meta); err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	interval := time.Duration(meta.HeartbeatInterval) * time.Second
	if interval <= 0 {
		interval = 30 * time.Second
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)

	t := activeText()
	fmt.Printf(t.MsgPanelTitle, meta.HeartbeatInterval, displayBase(base))

	// ADR-0051:单 goroutine + 单 timer 调度周期帧与临时帧(避免两个写者交错 ANSI 帧)。
	// 冻结期 3s、临时帧间距 3s;周期 <9s 时降级为仅周期帧。
	const freeze = 3 * time.Second
	const tempGap = 3 * time.Second
	tempEnabled := interval >= 9*time.Second
	nextPeriod := time.Now().Add(interval)
	ticker := time.NewTicker(time.Second) // 唯一计时源:秒级轮询通知 + 周期边界判断
	defer ticker.Stop()

	renderPanel(cli, version, t, noticeLine(nil, 0)) // 立即首帧
	var pending []notify.Notice
	consumed := map[string]bool{}
	consumedInBatch := 0
	lastUnread := -1
	lastTemp := time.Time{}
	noticeKey := func(n notify.Notice) string { return n.Code + "\x00" + n.Level + "\x00" + n.Since + "\x00" + n.Summary }
	take := func() string {
		if len(pending) == 0 {
			consumedInBatch = 0
			return noticeLine(nil, 0)
		}
		n := pending[0]
		pending = pending[1:]
		consumed[noticeKey(n)] = true
		consumedInBatch++
		rem := lastUnread - consumedInBatch
		if rem < 0 {
			rem = 0
		}
		return noticeLine(&n, rem)
	}
	for {
		select {
		case <-sigCh:
			fmt.Println("\n" + t.MsgPanelExit)
			return 0
		case <-ticker.C:
			now := time.Now()
			snap := fetchNotices(cli)
			if lastUnread >= 0 && (snap.Unread < lastUnread || (len(pending) == 0 && snap.Unread > lastUnread)) {
				consumedInBatch = 0 // 新批次
			}
			lastUnread = snap.Unread
			for _, n := range snap.Notices {
				k := noticeKey(n)
				if !consumed[k] && !containsNotice(pending, k) {
					pending = append(pending, n)
				}
			}
			if !now.Before(nextPeriod) {
				renderPanel(cli, version, t, take())
				nextPeriod = now.Add(interval)
				lastTemp = now
			} else if tempEnabled && len(pending) > 0 && now.Sub(lastTemp) >= tempGap && now.Before(nextPeriod.Add(-freeze)) {
				renderPanel(cli, version, t, take())
				lastTemp = now
			}
		}
	}
}

func containsNotice(q []notify.Notice, key string) bool {
	for _, n := range q {
		if n.Code+"\x00"+n.Level+"\x00"+n.Since+"\x00"+n.Summary == key {
			return true
		}
	}
	return false
}

// renderPanel 全屏重绘一帧(ANSI:清屏+光标回位;Windows Terminal/多数终端支持 VT)。
// 列头与 -s 一致保持语言无关(TSV 风格);提示/错误走 i18n。
func renderPanel(cli *ipc.Client, ver string, t *cliText, notice string) {
	var out struct {
		Devices []state.DeviceView `json:"devices"`
		Counts  map[string]int     `json:"counts"`
	}
	fmt.Print("\033[H\033[2J")
	fmt.Println(notice) // ADR-0051:固定首行 NOTICE,4 列 TSV
	if err := cli.Get("/api/devices", &out); err != nil {
		fmt.Fprintf(os.Stderr, t.MsgPanelFetchFail, err)
		return
	}
	// CQ-07:与 /api/exit-summary 共用同一聚合口径,不再复制状态机判断。
	ac, rc := state.SummaryOfViews(out.Devices)
	fmt.Printf("sshlive %s 实时面板  |  活跃连接 %d  通道进程 %d  |  %s\n",
		ver, ac, rc, time.Now().Format("15:04:05"))
	fmt.Println("NAME\tADDRESS\tSTATE\tCHANNELS\tCONNECTIONS")
	for _, d := range out.Devices {
		fmt.Printf("%s\t%s\t%s\t%d/10\t%d/2\n",
			d.Name, d.Addr, d.State, d.Channels.Used, d.Connections.Used)
	}
	fmt.Println("----")
}

// splitHostPort 是 net.SplitHostPort 的薄封装(错误时返回零值,便于回退默认)。
func splitHostPort(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

// ---- conduit 子命令(ADR-0040 角色 ②) ----
//
// sshlive conduit -host <ip> -port <22> [-agent <name>] [-task <name>] [-session <id>] -- <command> [args...]
//
// agent/shell 的唯一 conduit 入口:从 /api/meta 读取端点地址,连到 Manager 的
// conduit 端点,发申请帧并流式回传 stdout/stderr,最后以远端命令退出码退出。
// 命令以 argv 数组传递,本地不经 shell;OpenSSH 会把多个命令参数拼成
// 一个字符串交给远端 shell,引号保护由 executor.remoteCommand 负责。
func runConduit(args []string) int {
	fs := flag.NewFlagSet("conduit", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	host := fs.String("host", "", "目标主机(设备 key 的 host)")
	port := fs.Int("port", 22, "目标 sshd 端口")
	agentName := fs.String("agent", "", "agent 名称(可选)")
	taskName := fs.String("task", "", "任务名(可选,ASCII 短语)")
	sessionID := fs.String("session", "", "会话 id(可选;非空时按 (device_key,session_id) 复用+缓冲)")
	addrOverride := fs.String("addr", "", "conduit 端点地址覆盖(默认从 /api/meta 读取)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	argv := fs.Args()
	if *host == "" || len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "用法: sshlive conduit -host <ip> [-port <22>] [-session <id>] -- <command> [args...]")
		return 2
	}
	// ADR-0071 ①/SEC-02:-host 与 HTTP/conduit 申请帧共用同一 host 口径,
	// 拒绝 '-oProxyCommand=...' 之类会把远端执行偷换成宿主执行的注入值。
	if !api.ValidHost(*host) {
		fmt.Fprintf(os.Stderr, "sshlive: -host %q 非法(仅 IP/主机名含字母数字/连字符/下划线,禁 '-' 开头/空白/控制字符/'/'/'@')\n", *host)
		return 2
	}

	dir, err := config.DefaultDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshlive:", err)
		return 1
	}
	addr := *addrOverride
	if addr == "" {
		// 内置兜底:探测 → 按需启动 → 等 READY → 取端点(ADR-0041)。
		addr, err = ensureConduitManager(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sshlive:", err)
			return 1
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	conn, err := conduit.Dial(ctx, addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sshlive: 连接 conduit 端点失败: %v\n", err)
		return 1
	}
	defer conn.Close()

	req := conduit.Request{
		Op: conduit.OpApply, Host: *host, Port: *port,
		AgentName: *agentName, TaskName: *taskName, SessionID: *sessionID, Argv: argv,
	}
	if err := conduit.WriteFrame(conn, req); err != nil {
		fmt.Fprintln(os.Stderr, "sshlive: 发送申请失败:", err)
		return 1
	}
	br := conduit.NewReader(conn)
	for {
		var resp conduit.Response
		if err := conduit.ReadFrame(br, &resp); err != nil {
			if err != io.EOF {
				fmt.Fprintln(os.Stderr, "sshlive: 读取响应失败:", err)
			}
			return 1
		}
		switch resp.Type {
		case "stdout":
			data, derr := conduit.DecodeData(resp.Data)
			if derr == nil {
				_, _ = os.Stdout.Write(data)
			}
		case "stderr":
			data, derr := conduit.DecodeData(resp.Data)
			if derr == nil {
				_, _ = os.Stderr.Write(data)
			}
		case "exit":
			if resp.Code < 0 {
				return 1
			}
			return resp.Code
		case "error":
			// ADR-0052:有判别力的错误码给机器看,兜底 E_INTERNAL 不打印,
			// 以保留既有精确文案(如超额仍为 `sshlive: 目前禁止/无可用连接 请稍后重试`)。
			if resp.CodeErr != "" && resp.CodeErr != "E_INTERNAL" {
				fmt.Fprintf(os.Stderr, "sshlive: [%s] %s\n", resp.CodeErr, resp.Message)
			} else {
				fmt.Fprintln(os.Stderr, "sshlive:", resp.Message)
			}
			return 1
		default:
			fmt.Fprintln(os.Stderr, "sshlive: 未知响应帧:", resp.Type)
			return 1
		}
	}
}

// conduitMeta 是 /api/meta 中 conduit 相关的字段子集。
type conduitMeta struct {
	Lifecycle       string `json:"lifecycle"`
	ConduitEndpoint string `json:"conduit_endpoint"`
}

// ensureConduitManager 保证 Manager 在线且 READY,返回 conduit 端点地址。
// 内置兜底(ADR-0041 常驻模式):agent 只发一条 conduit 命令,内部完成探测→按需启动→等就绪。
// 不复用 ensureManager——后者带 openBrowser、启动提示文案,会污染 agent 的 stdout/stderr。
func ensureConduitManager(dir string) (string, error) {
	cfg, err := loadConfig(dir)
	if err != nil {
		return "", err
	}
	base := resolveBase(dir, cfg, 0)
	cli := ipc.NewClient(base, cfg.APIToken, 3*time.Second)

	meta, err := readConduitMeta(cli)
	endpoint, needsStart, decideErr := resolveConduitEndpoint(meta, err)
	if decideErr != nil {
		return "", decideErr
	}
	if needsStart {
		// /api/meta 读不到 → 先探 health 区分「未启动」与「非回环鉴权失败」。
		// ADR-0055:还要核对 data_dir,避免把别的用户的实例当自己的。
		if _, own := ownBase(dir, cfg, 0); own {
			return "", fmt.Errorf("Manager 在线但无法读取 /api/meta: %w", err)
		}
		if err := bootstrap.SpawnDetachedManager("", portFromBase(base)); err != nil {
			return "", fmt.Errorf("启动 Manager 失败: %w", err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			// ADR-0055:Manager 可能顺延到候选端口,每轮重读实例文件拿实际地址。
			if actual, ok := ownBase(dir, cfg, 0); ok {
				base = actual
				cli = ipc.NewClient(base, cfg.APIToken, 3*time.Second)
			}
			if meta, err = readConduitMeta(cli); err == nil {
				if endpoint, needsStart, decideErr = resolveConduitEndpoint(meta, err); decideErr == nil && !needsStart {
					break
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		if decideErr != nil || needsStart {
			return "", fmt.Errorf("Manager 启动超时或未就绪;请检查 ~/.sshlive/logs.db")
		}
	}
	return endpoint, nil
}

// resolveConduitEndpoint 是 ensureConduitManager 的纯决策接缝(便于单测):
// 返回 endpoint / 是否需要冷启动 / 明确错误。
func resolveConduitEndpoint(meta conduitMeta, readErr error) (endpoint string, needsStart bool, err error) {
	if readErr != nil {
		return "", true, nil
	}
	switch meta.Lifecycle {
	case "READY":
		if meta.ConduitEndpoint == "" {
			return "", false, fmt.Errorf("Manager 未启用 conduit 端点(请更新到支持 ADR-0040 的版本)")
		}
		return meta.ConduitEndpoint, false, nil
	case "DEGRADED":
		return "", false, fmt.Errorf("Manager 处于 DEGRADED:SSH 后端不可用,重复启动无意义")
	default:
		return "", false, fmt.Errorf("Manager 生命周期=%s,未就绪", meta.Lifecycle)
	}
}

// readConduitMeta 读 /api/meta 的 conduit 子集。
func readConduitMeta(cli *ipc.Client) (conduitMeta, error) {
	var meta conduitMeta
	if err := cli.Get("/api/meta", &meta); err != nil {
		return conduitMeta{}, fmt.Errorf("读取 /api/meta: %w", err)
	}
	return meta, nil
}

// readConduitAddr 从 /api/meta 读取 conduit 端点地址。
// 当前无调用方:runConduit 实际走 -addr 覆盖或 ensureConduitManager 的探测→启动→读取路径;
// 这里仅为历史兼容保留,不代表线上仍在走这条读取路径。
func readConduitAddr(dir string) (string, error) {
	cfg, err := loadConfig(dir)
	if err != nil {
		return "", err
	}
	cli := ipc.NewClient(resolveBase(dir, cfg, 0), cfg.APIToken, 3*time.Second)
	meta, err := readConduitMeta(cli)
	if err != nil {
		return "", err
	}
	if meta.ConduitEndpoint == "" {
		return "", fmt.Errorf("Manager 未启用 conduit 端点(请更新到支持 ADR-0040 的版本)")
	}
	return meta.ConduitEndpoint, nil
}
