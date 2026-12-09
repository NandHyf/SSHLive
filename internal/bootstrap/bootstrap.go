// Package bootstrap 是 Manager 的组合根:按 §13.4 启动初始化顺序装配
// config/logging/connections/hosts/state/scheduler/api/supervisor,
// 持有退出决策(shutdown 唯一入口;§13.2「业务组件不得自行决定整个 Manager 的退出」)。
//
// 关停语义(§13.6/§13.7/D16):停止全部连接 → 组件逆序关停 → 落盘 → 返回;
// 退出/重启不自动恢复通道,重启后设备回已停止、任务清空。
// 单实例:端口绑定即锁(ADR-0017);冷启动自分离:SpawnDetachedManager(ADR-0018)。
package bootstrap

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"sshlive/internal/api"
	"sshlive/internal/auth"
	"sshlive/internal/conduit"
	"sshlive/internal/config"
	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/hostdisc"
	"sshlive/internal/hosts"
	"sshlive/internal/instance"
	"sshlive/internal/logclean"
	"sshlive/internal/logging"
	"sshlive/internal/notify"
	"sshlive/internal/scheduler"
	"sshlive/internal/ssh"
	"sshlive/internal/state"
	"sshlive/internal/supervisor"
	"sshlive/internal/tray"
	"sshlive/internal/web"
)

// Options 是 Run 的可调参数(正常路径全部取零值;测试按需注入)。
type Options struct {
	Dir     string // 数据目录;空 → ~/.sshlive(D9)
	Port    int    // 监听端口;0 → 用 cfg.WebUIPort(-w 已按「CLI > 配置 > 8534」换算后传入);负数 → 内核临时端口(测试)
	Version string
	// OnReady 在监听就绪(READY/DEGRADED)后被调用,参数为实际监听地址;
	// 测试与 -w 等待用。可为 nil。
	OnReady func(listen string)
	// LocateSSH 覆盖 OpenSSH 定位(§13.4 步骤 10-11;nil → 默认定位链 + 版本验证);
	// 返回错误 → Manager 进入 DEGRADED(允许查询,拒绝 SSH 业务)。
	LocateSSH func() (bin string, err error)
	// IdleAfterOverride 覆盖空闲自动退出阈值(§13.6;0 → 用 cfg.IdleTimeout)。
	IdleAfterOverride time.Duration
	// TickIntervalOverride 覆盖心跳节拍(0 → 用 cfg.ServerAliveInterval;测试注入)。
	TickIntervalOverride time.Duration
	// Tray 是否启动系统托盘(仅 serve 入口置 true;不支持的平台自动降级无头)。
	Tray bool
}

// Run 以阻塞方式运行 Manager;返回即进程可退出。
// 退出路径:POST /api/shutdown、空闲超时、SIGINT/SIGTERM。
func Run(opts Options) error {
	dir := opts.Dir
	if dir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			return err
		}
		dir = d
	}
	cfg, err := config.Load(dir)
	if err != nil {
		return fmt.Errorf("配置加载失败: %w", err) // 损坏 JSON 是明确启动失败(ADR-0004)
	}
	// ADR-0071 ②:不可变配置快照;API 写路径与 state.DeviceViews 共用同一真相源。
	cfgMgr := config.NewManager(cfg, dir)
	authMgr, err := auth.Open(dir) // ADR-0027:非回环密码状态机;损坏 auth.json 为明确启动失败(带恢复步骤)
	if err != nil {
		return fmt.Errorf("打开密码状态失败: %w", err)
	}
	port := opts.Port
	if port == 0 {
		port = cfg.WebUIPort
	}
	if port < 0 {
		port = 0 // 内核临时端口(测试注入)
	}
	listen := net.JoinHostPort(listenHost(cfg.Listen), strconv.Itoa(port))
	// ADR-0055:端口候选序列(配置端口起,最多 portCandidates 个顺延)。
	// port==0(内核临时端口,测试注入)只保留单候选,避免扫端口。
	candidates := []string{listen}
	if port > 0 {
		candidates = listenCandidates(listenHost(cfg.Listen), port, portCandidates)
	}
	instanceID, err := instance.NewID()
	if err != nil {
		return err
	}

	bus := events.New()
	// 应用级通知源(ADR-0051):与设备状态正交,peek 语义;Discovery 失败是首个生产者。
	notifyMgr := notify.New()
	publishNotify := func(code string, level notify.Level, summary string, args ...map[string]string) {
		notifyMgr.Publish(code, level, summary, time.Time{}, args...)
		bus.Publish(events.TypeAppNotify, "", notifyMgr.Snapshot())
	}
	// ADR-0065/0066:反代配置自检——警告进应用通知,致命组合拒绝启动。
	if warnings, fatal := cfg.ProxyDiagnostics(); fatal != "" {
		return fmt.Errorf("反代配置错误: %s", fatal)
	} else {
		for _, w := range warnings {
			publishNotify("proxy_config_warning", notify.Warning, w)
		}
	}
	store, err := logging.Open(dir)
	if err != nil {
		return fmt.Errorf("日志存储打开失败: %w", err)
	}
	defer func() { _ = store.Close() }()

	// ADR-0071 ④:logging.Sink 是所有日志写入的唯一入口(A 层脱敏 + 异步批量写 + 统一广播)。
	auditSecrets := append([]string{cfg.APIToken}, authMgr.RedactionSecrets()...)
	sink := logging.NewSink(store, bus, auditSecrets)
	// ADR-0071 ④:秘密集合按需从当前来源取,而非固定在启动期。改密(WebUI 与 shell
	// 两条路径)会轮换 auth.json 的 cookie_secret;provider 让后续审计自动脱敏新秘密。
	// ADR-0075:provider 与静态集合同存于 Sink 的 atomic.Pointer[secretSnapshot],读取无锁。
	sink.SetSecretsProvider(func() []string {
		return append([]string{cfgMgr.Snapshot().APIToken}, authMgr.RedactionSecrets()...)
	})
	sink.Start()
	defer sink.Stop()

	// SSH 后端定位(§13.4 步骤 10-11;不可用 → DEGRADED:查询可用,业务拒绝)
	locate := opts.LocateSSH
	if locate == nil {
		locate = func() (string, error) {
			bin, err := ssh.Locate(os.Getenv("SSHLIVE_SSH_BIN"), cfg.OpenSSHDir)
			if err != nil {
				return "", err
			}
			if _, err := ssh.CheckBinary(bin); err != nil {
				return "", fmt.Errorf("ssh 可执行文件验证失败: %w", err)
			}
			return bin, nil
		}
	}
	sshBin, sshErr := locate()

	// 连接池(Host Actor;事件经 LogBridge 落库并上总线)。
	// EvDropped 是「正常使用后停止」的权威信号(重试中停止会改发 EvDead),在 emit
	// 这个锁外同步点先给 state 打标,保证随后的 devices-snapshot 已带 31 权重;
	// 若改为事后订阅总线,打标与 SSE 快照分属不同队列会竞态出中间帧。
	var st *state.Manager // 在 state.New 前由闭包捕获,emit 发生在组件启动之后
	logBridge := api.LogBridge(sink, bus)
	pool := connections.New(sshBin, cfg.ServerAliveInterval, cfg.ServerAliveCountMax,
		connections.WithEmitter(properStopEmitter(logBridge, func(deviceKey string) {
			if st != nil {
				st.MarkProperStop(deviceKey)
			}
		})))

	// 生命周期:STOPPED → BOOTSTRAPPING(§13.4/§13.6)
	st = state.New(bus, pool, cfgMgr)
	setLifecycle(sink, st, state.LifecycleBootstrapping)
	api.EmitAppLog(sink, logging.LevelInfo, "started", "Manager starting (BOOTSTRAPPING)", nil)

	setLifecycle(sink, st, state.LifecycleInitializing)

	// 只读发现 .ssh(§13.4 步骤 12;发现失败不阻断,设备清单为空)
	res, derr := hosts.Discover(resolvedHostsDir(cfg))
	if derr != nil {
		api.EmitAppLog(sink, logging.LevelCaution, "discover_failed",
			"Device discovery failed: "+derr.Error(), map[string]any{"err": derr.Error()})
		publishNotify("discover_failed", notify.Warning, "探测不到 .ssh/，设备列表可能不是最新的")
	} else {
		st.SetDevices(res.Devices)
		api.EmitAppLog(sink, logging.LevelInfo, "discovered",
			fmt.Sprintf("Discovered %d devices (hashed skipped %d)", len(res.Devices), res.SkippedHashed),
			map[string]any{"n": len(res.Devices), "skipped": res.SkippedHashed})
	}

	// Scheduler:统一节拍(ADR-0008/0011);空闲退出经 shutdown 唯一入口
	idleAfter := opts.IdleAfterOverride
	if idleAfter <= 0 {
		// ADR-0041:idle-timeout 以分钟计;<=0 表示禁用空闲退出(常驻),交给 scheduler 禁能。
		idleAfter = time.Duration(cfg.IdleTimeout) * time.Minute
	}
	interval := opts.TickIntervalOverride
	if interval <= 0 {
		interval = time.Duration(cfg.ServerAliveInterval) * time.Second
	}
	sched := scheduler.New(interval, idleAfter, bus)
	sched.SetOnTick(pool.Tick)

	// conduit(ADR-0040 角色 ②):Manager 拥有的 agent 侧本地端点 + 内层 ssh 执行器。
	// 关键 D10 约束:内层 ssh 仍走本机 OpenSSH;用户名经 `ssh -G` 只读解析。
	// ADR-0054/0071 ④:已知秘密集合 = api_token + auth.json cookie_secret;
	// A 层精确替换统一在 logging.Sink 写入时做(每次取当前秘密,覆盖 WebUI/shell 两条改密路径),
	// conduit 执行链只产原始载荷、不接触秘密;argv 自报标签照常保留(非秘密)。
	conduitExec := &conduit.Executor{
		Pool:     conduit.PoolAdapter{Pool: pool},
		SSHBin:   sshBin,
		AliveInt: cfg.ServerAliveInterval,
		AliveMax: cfg.ServerAliveCountMax,
		ResolveUser: func(host string) (string, error) {
			return conduit.ResolveUserViaSSHG(sshBin, host)
		},
		OnAudit: func(a conduit.AuditRecord) {
			// ADR-0071 ④/PERF-03:A 层脱敏与落库统一由 logging.Sink 负责,此处只构造
			// 原始载荷并投进异步队列;不在 agent 的返回路径上同步写库(2-4ms)。
			// conduit 在 exit 帧写出后才调用本回调,载荷字段与脱敏口径不变。
			args := map[string]any{
				"argv":      a.Argv,
				"agent":     a.AgentName,
				"task_name": a.TaskName,
				"session":   a.SessionID,
				"exit_code": a.ExitCode,
			}
			if a.Err != nil {
				args["error"] = a.Err.Error()
			}
			ref, _ := json.Marshal(map[string]any{
				"channel_id": a.ChannelID,
				"session_id": a.SessionID,
				"device_key": a.Host + ":" + strconv.Itoa(a.Port),
			})
			level := logging.LevelInfo
			if a.Err != nil || a.ExitCode != 0 {
				level = logging.LevelWarning
			}
			sink.Emit(logging.Record{
				Source:    logging.SourceBackend,
				Category:  logging.CategoryApp,
				Level:     level,
				EventType: "command_executed",
				Addr:      a.Host + ":" + strconv.Itoa(a.Port),
				Summary:   "Command executed",
				Ref:       string(ref),
				Args:      args,
			})
		},
	}
	// ADR-0044:缓冲时长由配置注入(1-3600s,默认 30s);ttl<=0 由 NewManager 回落代码兜底。
	conduitBufferTTL := time.Duration(cfg.ConduitBufferSeconds) * time.Second
	conduitMgr := conduit.NewManager(conduitExec, conduitBufferTTL,
		func() { sched.Activity() }, // 有申请/重连 → 续命,兑现 §13.6
		nil,                         // ADR-0069:conduit exit/released 不再落日志(harness 侧可查);manager.go 已判空
	)
	conduitMgr.SetWarnHandler(func(msg string) {
		// 输出冲刷失败只告警:退出码契约不变,但截断可从应用日志发现。
		api.EmitAppLog(sink, logging.LevelWarning, "conduit_output_truncated",
			msg, map[string]any{"msg": msg})
	})
	conduitAddr := conduit.DefaultEndpointAddr(dir)
	conduitEP, err := conduit.Listen(conduitAddr, conduitMgr)
	if err != nil {
		setLifecycle(sink, st, state.LifecycleFailed)
		api.EmitAppLog(sink, logging.LevelError, "conduit_listen_failed",
			"Conduit endpoint listen failed: "+err.Error(), map[string]any{"err": err.Error()})
		return fmt.Errorf("conduit 端点监听失败(%s): %w", conduitAddr, err)
	}

	// 退出决策收敛到 Run 内(shutdownOnce):空闲/API/信号三个来源汇入同一通道
	var shutdownOnce sync.Once
	shutdownCause := make(chan string, 1)
	trigger := func(cause string) {
		shutdownOnce.Do(func() { shutdownCause <- cause })
	}

	// API 服务(端口绑定即单实例锁,ADR-0017;CLI 端口经 ListenOverride,不落盘)
	apiSrv := api.New(api.Deps{
		Version: opts.Version, Dir: dir, Config: cfgMgr, Store: store, Sink: sink,
		State: st, Pool: pool, Bus: bus, Sched: sched,
		WebFS:            web.Dist(), // ADR-0020:内嵌前端产物挂根路径
		ListenOverride:   listen,
		ListenCandidates: candidates, // ADR-0055:首个可 bind 的候选生效
		InstanceID:       instanceID,
		MaxWebUISessions: cfg.MaxWebUISessions, // ADR-0025:WebUI 会话上限
		Auth:             authMgr,              // ADR-0027:非回环密码状态机
		ConduitEndpoint:  conduitEP.Addr(),     // ADR-0040:agent 侧端点地址
		Notify:           notifyMgr,            // ADR-0051:应用级通知源
		OnShutdown:       func() { trigger("api") },
	})
	sched.SetOnIdleExpired(func() {
		// §13.6:存在活动通道时保持运行,不能把正在使用的 SSH 连接整体回收
		if pool.HasChannels() {
			sched.Activity()
			return
		}
		trigger("idle")
	})

	sup := supervisor.New()
	sup.Register(supervisor.Component{
		Name:  "conduit",
		Start: func() error { return nil }, // 已在上方 Listen(保证 api 元数据可读到地址)
		Stop: func() error {
			conduitMgr.Stop()
			return conduitEP.Close()
		},
	})
	sup.Register(supervisor.Component{
		Name:  "api",
		Start: apiSrv.Start,
		Stop:  func() error { return apiSrv.Shutdown() },
	})
	sup.Register(supervisor.Component{
		Name:  "scheduler",
		Start: func() error { sched.Start(); return nil },
		Stop:  func() error { sched.Stop(); return nil },
	})
	// 日志自动清理/削减:启动补跑 + 每 1h 检查(ADR-0031/0074);
	// 偏好从 api.ConfigSnapshot 读取(值与设置页写路径无竞争);
	// ADR-0075 待确认通知经注入的 Server.PublishNotify 回调回到通知中心。
	cleaner := logclean.New(sink, apiSrv.ConfigSnapshot, time.Hour,
		func(code string, level notify.Level, summary string, args map[string]string) {
			apiSrv.PublishNotify(code, level, summary, time.Now(), args)
		})
	sup.Register(supervisor.Component{
		Name:  "logcleaner",
		Start: func() error { cleaner.Start(); return nil },
		Stop:  func() error { cleaner.Stop(); return nil },
	})
	// 运行时主机重发现(ADR-0053):独立周期组件,与 scheduler 心跳解耦,随 Supervisor 启停。
	// 周期 0=禁用:不注册,完全保留旧的"仅启动期发现"行为。
	if cfg.HostDiscoveryInterval > 0 {
		disc := hostdisc.New(resolvedHostsDir(cfg),
			time.Duration(cfg.HostDiscoveryInterval)*time.Second,
			hosts.Discover,
			func(devices []hosts.Device) {
				st.SetDevices(devices)
				api.EmitAppLog(sink, logging.LevelInfo, "hosts_rediscovered",
					fmt.Sprintf("Re-discovered %d devices", len(devices)),
					map[string]any{"n": len(devices)})
				bus.Publish(events.TypeHostsChanged, "", nil)
			},
			func(err error) {
				api.EmitAppLog(sink, logging.LevelCaution, "discover_failed",
					"Device re-discovery failed: "+err.Error(), map[string]any{"err": err.Error()})
				publishNotify("discover_failed", notify.Warning, "探测不到 .ssh/，设备列表可能不是最新的")
			})
		sup.Register(supervisor.Component{
			Name:  "hostdisc",
			Start: func() error { disc.Start(); return nil },
			Stop:  func() error { disc.Stop(); return nil },
		})
	}
	if err := sup.StartAll(); err != nil {
		// 端口候选均被占 = 启动失败(ADR-0055);Instance 文件尚未写,无需清理
		setLifecycle(sink, st, state.LifecycleFailed)
		api.EmitAppLog(sink, logging.LevelError, "start_failed",
			"Manager start failed: "+err.Error(), map[string]any{"err": err.Error()})
		return err
	}

	// ADR-0055:READY 后原子写本用户运行时实例文件(实际监听地址,非配置端口)。
	if err := instance.Write(dir, instance.Info{
		InstanceID: instanceID, Listen: apiSrv.ListenAddr(),
		DataDir: dir, StartedAt: time.Now().Unix(),
	}); err != nil {
		// 写失败不阻断运行:CLI 仍能按固定 base 找到实例;记录 warning 供排查
		api.EmitAppLog(sink, logging.LevelWarning, "instance_file_failed",
			"Write runtime instance file failed: "+err.Error(), map[string]any{"err": err.Error()})
	}

	// READY / DEGRADED
	if sshErr != nil {
		setLifecycle(sink, st, state.LifecycleDegraded)
		api.EmitAppLog(sink, logging.LevelWarning, "degraded",
			"Manager is DEGRADED: SSH service refused ("+sshErr.Error()+")",
			map[string]any{"err": sshErr.Error()})
	} else {
		setLifecycle(sink, st, state.LifecycleReady)
		api.EmitAppLog(sink, logging.LevelInfo, "ready",
			"Manager ready (READY), listening on "+apiSrv.ListenAddr(),
			map[string]any{"addr": apiSrv.ListenAddr()})
	}
	if opts.OnReady != nil {
		opts.OnReady(apiSrv.ListenAddr())
	}

	// 系统托盘(ADR-0029/0030):READY 后启动;不支持的平台记日志后继续无头运行。
	// 退出仍收敛到 trigger("tray"),由 shutdownFlow 统一关停。
	var trayHandle *tray.Tray
	if opts.Tray {
		th, err := tray.Start(tray.Deps{
			Version:    opts.Version,
			Language:   cfg.Language,
			GetSummary: st.ExitSummary,
			OpenWebUI:  func() error { return OpenBrowser("http://" + apiSrv.ListenAddr()) },
			OnExit:     func() { trigger("tray") },
		})
		if err != nil {
			api.EmitAppLog(sink, logging.LevelCaution, "tray_unavailable",
				"System tray unavailable, running headless: "+err.Error(),
				map[string]any{"err": err.Error()})
		} else {
			trayHandle = th
		}
	}

	// 阻塞至退出信号(API shutdown / 空闲超时 / SIGINT/SIGTERM)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	var cause string
	select {
	case cause = <-shutdownCause:
	case sig := <-sigCh:
		cause = fmt.Sprintf("signal:%v", sig)
	}
	if trayHandle != nil {
		trayHandle.Quit()
	}
	shutdownFlow(st, sup, pool, store, bus, sink, apiSrv, cause)
	// ADR-0055:本实例正常退出后删除运行时文件;崩溃残留由 CLI 的 health/instance_id 核对兜底。
	_ = instance.Remove(dir)
	return nil
}

// setLifecycle 迁移生命周期并把非法迁移记为应用日志,不再静默吞(CQ-09)。
// SetLifecycle 的错误只在显式状态机被破坏时出现,记录后继续启动/关停流程。
func setLifecycle(sink *logging.Sink, st *state.Manager, next state.Lifecycle) {
	if err := st.SetLifecycle(next); err != nil {
		api.EmitAppLog(sink, logging.LevelCaution, "lifecycle_transition_failed",
			"Lifecycle transition failed: "+err.Error(),
			map[string]any{"to": string(next), "err": err.Error()})
	}
}

// properStopEmitter 在 emit 的锁外同步点把 EvDropped 转成 state 打标,再交给下游
// emitter(LogBridge 落库并上总线)。刻意不订阅总线:总线各订阅者队列独立消费,
// 打标与 SSE 快照会竞态出「先 40 后 31」的中间帧。
func properStopEmitter(next func(connections.Event), mark func(string)) func(connections.Event) {
	return func(ev connections.Event) {
		if ev.Type == connections.EvDropped {
			mark(ev.DeviceKey)
		}
		next(ev)
	}
}

// shutdownFlow 是唯一关停路径(§13.6):STOPPING → 广播关停 → 组件逆序关停(先 cancel
// conduit 在途命令)→ 停全部连接。仅由 Run 串行调用(进程退出前仅一次)。
func shutdownFlow(st *state.Manager, sup *supervisor.Supervisor, pool *connections.Pool,
	store *logging.Store, bus *events.Bus, sink *logging.Sink, apiSrv *api.Server, cause string) {
	setLifecycle(sink, st, state.LifecycleStopping)
	api.EmitAppLog(sink, logging.LevelInfo, "stopping",
		"Shutting down (reason: "+cause+")", map[string]any{"reason": cause})

	// C4-b:关停前广播 backend-stopping,阻塞等待各 SSE 连接确认写出(2s 上限);
	// 必须在 sup.StopAll(关闭 API/SSE)之前,否则事件来不及送达。
	if apiSrv != nil {
		confirmed, online := apiSrv.NotifyStopping(cause, 2*time.Second)
		api.EmitAppLog(sink, logging.LevelInfo, "stopping_broadcast",
			fmt.Sprintf("Shutdown broadcast confirmed %d/%d WebUI sessions", confirmed, online),
			map[string]any{"confirmed": confirmed, "online": online})
	}

	// ADR-0071 ③/CQ-02:先停 conduit(Close 先 cancel 根 ctx 取消全部在途命令),
	// 再回收 SSH 子进程,避免连接被先关掉导致在途命令拿到假失败。
	if err := sup.StopAll(); err != nil {
		api.EmitAppLog(sink, logging.LevelCaution, "stop_error",
			"Component shutdown error: "+err.Error(), map[string]any{"err": err.Error()})
	}
	// 停止并回收全部自管 SSH 子进程(§13.6 退出纪律;不留失控后台连接)
	for _, snap := range pool.AllSnapshots() {
		pool.StopDevice(snap.DeviceKey)
	}
	setLifecycle(sink, st, state.LifecycleStopped)
	api.EmitAppLog(sink, logging.LevelInfo, "stopped",
		"Manager stopped, all SSH connections closed", nil)
	// 冲刷异步审计队列,确保关停日志落库后再退出。
	sink.Stop()
}

// listenHost 提取 listen 的主机部分;异常时回落回环(端口决策权在调用方)。
func listenHost(listen string) string {
	if h, _, err := net.SplitHostPort(listen); err == nil && h != "" {
		return h
	}
	return "127.0.0.1"
}

// portCandidates 是端口顺延的最大个数(ADR-0055):配置端口起,最多尝试这么多个端口。
const portCandidates = 10

// listenCandidates 生成 host:port .. host:port+n-1 的候选序列(不越 65535)。
func listenCandidates(host string, port, n int) []string {
	if n < 1 {
		n = 1
	}
	out := make([]string, 0, n)
	for i := 0; i < n && port+i <= 65535; i++ {
		out = append(out, net.JoinHostPort(host, strconv.Itoa(port+i)))
	}
	return out
}

func resolvedHostsDir(cfg *config.Config) string {
	dir, err := cfg.ResolvedSSHHostsDir()
	if err != nil {
		return ""
	}
	return dir
}
