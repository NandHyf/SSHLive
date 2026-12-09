// Package api 实现 req §4 的 HTTP API 面:§4.0 通用约定、§4.1–4.9 各接口、
// §4.6 SSE 实时推送(/api/stream)、§4.10 -l/--list-api 的路由元数据单一事实源,
// 以及 D1 鉴权(回环默认模式)。装配由 M10 supervisor/bootstrap 完成。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"sshlive/internal/auth"
	"sshlive/internal/channels"
	"sshlive/internal/config"
	"sshlive/internal/connections"
	"sshlive/internal/events"
	"sshlive/internal/hosts"
	"sshlive/internal/logging"
	"sshlive/internal/notify"
	"sshlive/internal/scheduler"
	"sshlive/internal/session"
	"sshlive/internal/state"
)

// APIVersion 是 HTTP 契约代际(ADR-0076):整数,仅在破坏性接口变更时递增。
// 主题兼容仍按 requires.api_count 做数量校验,不读取本常量;由测试锁定,不做运行时 fail-fast。
const APIVersion = 1

// Deps 是 Server 的全部依赖(M10 装配)。Config 为不可变快照管理器(ADR-0071 ②),
// 写路径经 Manager.Update 单一临界区;其余字段运行期视为只读。
type Deps struct {
	Version    string
	Dir        string // 数据目录(~/.sshlive;themes/ 与 sshlive.json 所在)
	Config     *config.Manager
	Store      *logging.Store
	Sink       *logging.Sink // ADR-0071 ④:统一审计入口;New 保证非 nil(单测未注入时建一次回退 Sink)
	State      *state.Manager
	Pool       *connections.Pool
	Bus        *events.Bus
	Sched      *scheduler.Scheduler // 可为 nil(单元测试);SSE 心跳转发时用于会话续命
	OnShutdown func()               // /api/shutdown 触发(幂等保护由实现方负责)
	// WebFS 为前端构建产物(ADR-0020);nil 时仅 API 面(单测无产物依赖)。
	WebFS fs.FS
	// ListenOverride 覆盖监听地址(-w 显式端口;优先级「CLI > 配置」,不落盘)。
	ListenOverride string
	// ListenCandidates 候选监听地址(ADR-0055):Start 依次尝试首个可 bind 的地址。
	// 空时回退到 ListenOverride/Config.Listen 的单地址行为(测试与旧路径兼容)。
	ListenCandidates []string
	// InstanceID 本 Manager 的运行时实例标识(ADR-0055);/api/health 暴露供 CLI 核对。
	// 不是秘密,仅用于判断"health 通的是不是本用户刚起的实例"。
	InstanceID string
	// MaxWebUISessions 同时在线的 SSE 会话上限(ADR-0025);<=0 不限制。
	MaxWebUISessions int
	// Auth 非回环 WebUI 密码状态机(ADR-0027);nil 时仅 Bearer(单测兼容)。
	Auth *auth.Manager
	// ConduitEndpoint 是 conduit 端点的固定地址(ADR-0040);空串表示未启用。
	// agent 从 /api/meta.conduit_endpoint 读取,不猜路径。
	ConduitEndpoint string
	// Notify 应用级通知源(ADR-0051);nil 时通知端点返回空快照(单测兼容)。
	Notify *notify.Manager
}

// Server 是 Manager 内置的 HTTP 服务(API + SSE;静态资源由 M11 挂载到同一 mux)。
type Server struct {
	deps Deps

	mux      *http.ServeMux
	hub      *sseHub
	httpSrv  *http.Server
	listener net.Listener // Start 成功后的实际监听(ListenAddr 用)
}

// New 组装路由与 SSE hub;监听由 Start 发起。
func New(deps Deps) *Server {
	// 生产由 bootstrap 注入同一个 Sink;单测未注入时只建一次回退 Sink
	// (未 Start → 同步写),不再每个日志请求各建一个(ADR-0071 ④)。
	if deps.Sink == nil {
		deps.Sink = logging.NewSink(deps.Store, deps.Bus, nil)
	}
	s := &Server{deps: deps, mux: http.NewServeMux()}
	s.hub = newSSEHub(deps.Bus, deps.State, deps.Sched, deps.MaxWebUISessions)
	s.registerRoutes()
	s.hub.start()
	return s
}

// RouteMeta 是一条路由的元数据(§4.10 -l/--list-api 的打印源,Q10.2 单一事实源;
// 注册处 registerRoutes 与本表一一对应,由 TestRoutesConsistent 校验)。
type RouteMeta struct {
	Method string
	Path   string
	Params string
	Desc   string
}

// routeTable 是全部 API 路由(api_count 即其长度,§8 主题兼容自检的比对基准)。
var routeTable = []RouteMeta{
	{"GET", "/api/health", "无", "存活探测;免鉴权"},
	{"GET", "/api/meta", "无", "产品版本/api_version/平台/数据目录/心跳周期/接口数"},
	{"GET", "/api/notifications", "无", "应用级通知 peek 快照(ADR-0051);不消费、不占 SSE 会话"},
	{"GET", "/api/devices", "无", "设备视图(发现∪通道∪任务)+状态计数"},
	{"POST", "/api/devices/{id}/start", "id=ip:port(URL 编码)", "幂等发起全新连接(启动/重新连接同一实现)"},
	{"POST", "/api/devices/{id}/stop", "id=ip:port", "幂等停止并移除连接"},
	{"PUT", "/api/devices/{id}/alias", "id=ip:port;{alias}(空串=清除)", "写入 hosts-alias(key=ip:port)并原子持久化"},
	{"GET", "/api/devices/{id}/tasks", "id=ip:port", "设备任务数组"},
	{"POST", "/api/tunnels", "{host, port, agent_name?, task_name?, session_id?}", "通道池入口(WebUI/内部;agent 入口为 sshlive conduit);非空 session_id 复用;超限 E_LIMIT_REACHED"},
	{"GET", "/api/tunnels", "无", "通道池快照(agent/CLI 兼容形态)"},
	{"POST", "/api/tunnels/release", "{channel_id:int64}", "释放单条通道(保留连接);幂等"},
	{"POST", "/api/tunnels/{id}/stop", "id=ip:port", "幂等停止设备全部通道(与 devices/stop 同实现)"},
	{"GET", "/api/logs", "category,q,limit,before,format=jsonl", "日志查询;format=jsonl 为导出(D8)"},
	{"GET", "/api/logs/view", "category,q,limit,before", "日志页聚合入口:列表+全库分类计数+总数(ADR-0073)"},
	{"POST", "/api/logs", "{summary 必填; category?, level?, addr?, code?}", "前端事件写入(source 强制 frontend,Q1.4/§2.3,ADR-0019)"},
	{"GET", "/api/logs/stats", "无", "日志占用与上次清理状态(ADR-0031/0033/0074)"},
	{"POST", "/api/logs/clear", "空 body", "手动清空全部日志;返回 deleted/freed_bytes"},
	{"POST", "/api/logs/trim", "空 body", "按当前配置削减体积超限日志至上限×保留比例(ADR-0074);成功置 notice 解除后端门禁(ADR-0075)"},
	{"GET", "/api/stream", "无", "SSE:app_notify/devices-snapshot/backend-stopping/log-append/heartbeat"},
	{"GET", "/api/themes", "无", "主题列表+兼容状态+vars(ADR-0016)"},
	{"POST", "/api/themes/{name}/apply", "name=主题文件名", "先检查兼容性再切换(Q6.3)"},
	{"GET", "/api/settings", "无", "返回 sshlive.json 全量配置"},
	{"PUT", "/api/settings", "{language?, log-retention-days?, log-size-limit-mib?, log-size-keep-ratio?, log-size-trim-notice-shown?}", "语言即时生效(Q7.1);保留天数 -1=永不清除(ADR-0034);体积上限 -1=禁用、比例 0-99(ADR-0074);notice 为内部确认标记,非 UI 偏好(ADR-0075)"},
	{"POST", "/api/shutdown", "无", "优雅退出(幂等)"},
	{"GET", "/api/exit-summary", "无", "退出确认弹窗统计 {active_conns, running_channels}"},
	{"GET", "/api/auth/status", "无", "非回环密码状态(ADR-0027):{state,loopback};免鉴权"},
	{"POST", "/api/setup", "{password, confirm}", "首次设置密码(仅 UNINITIALIZED,ADR-0027)"},
	{"POST", "/api/login", "{password}", "登录(仅 READY):并发派生占满返回 429 E_LOGIN_BUSY(ADR-0075);锁定 423;成功下发签名 cookie"},
	{"POST", "/api/passwd", "{old, new, confirm}", "改密码(需登录)→ Generation+1,旧 cookie 失效"},
}

// PrintRoutes 以 TSV 输出路由表(METHOD/PATH/参数摘要/说明;cmd 的 -l/--list-api 调用)。
func PrintRoutes(w interface{ Write([]byte) (int, error) }) error {
	for _, r := range routeTable {
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Method, r.Path, r.Params, r.Desc); err != nil {
			return err
		}
	}
	return nil
}

// registerRoutes 逐一注册;模式串必须与 routeTable 一致(TestRoutesConsistent)。
func (s *Server) registerRoutes() {
	for _, r := range routeTable {
		s.mux.HandleFunc(r.Method+" "+r.Path, s.dispatch(r.Path))
	}
	if s.deps.WebFS != nil { // ADR-0020:WebUI 产物挂根路径;/api/* 更具体的模式优先
		s.mux.Handle("GET /", s.webHandler())
	}
}

// webHandler 子路径部署(ADR-0066)时向 index.html 注入 window.__SSHLIVE_BASE__;
// 无 base_path 时保持原样,零回归。nginx 负责剥前缀,后端路由表不变。
func (s *Server) webHandler() http.Handler {
	fileServer := http.FileServerFS(s.deps.WebFS)
	basePath := s.cfg().EffectiveBasePath()
	if basePath == "" {
		return fileServer
	}
	// SEC-13:json.Marshal 把 '<' 转义为 \u003c,阻断 base_path 里的 </script> 逃逸。
	inject := "<script>window.__SSHLIVE_BASE__=" + jsString(basePath) + "</script>"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			if data, err := fs.ReadFile(s.deps.WebFS, "index.html"); err == nil && bytes.Contains(data, []byte("</head>")) {
				data = bytes.Replace(data, []byte("</head>"), []byte(inject+"</head>"), 1)
				// Vite 产物用相对路径 ./assets/*,子路径由前端读取 window.__SSHLIVE_BASE__ 处理。
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write(data)
				return
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

// dispatch 按路径分派到处理器(路径即 routeTable 的 Path)。
func (s *Server) dispatch(path string) http.HandlerFunc {
	switch path {
	case "/api/health":
		return s.handleHealth
	case "/api/meta":
		return s.handleMeta
	case "/api/notifications":
		return s.handleNotifications
	case "/api/devices":
		return s.handleDevices
	case "/api/devices/{id}/start":
		return s.handleDeviceStart
	case "/api/devices/{id}/stop":
		return s.handleDeviceStop
	case "/api/devices/{id}/alias":
		return s.handleDeviceAlias
	case "/api/devices/{id}/tasks":
		return s.handleDeviceTasks
	case "/api/tunnels":
		return s.handleTunnels
	case "/api/tunnels/release":
		return s.handleTunnelRelease
	case "/api/tunnels/{id}/stop":
		return s.handleTunnelStop
	case "/api/logs":
		return s.handleLogs // GET 查询 / POST 前端写入,方法分派在 handleLogs 内(同 handleTunnels)
	case "/api/logs/view":
		return s.handleLogsView
	case "/api/logs/stats":
		return s.handleLogStats
	case "/api/logs/clear":
		return s.handleLogClear
	case "/api/logs/trim":
		return s.handleLogTrim
	case "/api/stream":
		return s.handleStream
	case "/api/themes":
		return s.handleThemes
	case "/api/themes/{name}/apply":
		return s.handleThemeApply
	case "/api/settings":
		return s.handleSettings
	case "/api/shutdown":
		return s.handleShutdown
	case "/api/exit-summary":
		return s.handleExitSummary
	case "/api/auth/status":
		return s.handleAuthStatus
	case "/api/setup":
		return s.handleSetup
	case "/api/login":
		return s.handleLogin
	case "/api/passwd":
		return s.handlePasswd
	default:
		return func(w http.ResponseWriter, r *http.Request) {
			writeErr(w, http.StatusNotFound, "E_NOT_FOUND", "未知接口")
		}
	}
}

// Handler 返回带鉴权中间件的根处理器(测试与 M10 共用)。
// 每个 API 请求都上报一次活动,重置空闲退出倒计时(§13.6;修正 scheduler.go 的注释契约)。
func (s *Server) Handler() http.Handler {
	next := s.boundary().Wrap(s.mux)
	if s.deps.Sched == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.deps.Sched.Activity()
		next.ServeHTTP(w, r)
	})
}

// Start 在 cfg.Listen 上监听并服务;非回环监听要求 token 已配置(D1)。
// ADR-0055:ListenCandidates 非空时按序尝试,首个 bind 成功者生效;全失败才返回错误。
func (s *Server) Start() error {
	candidates := s.deps.ListenCandidates
	if len(candidates) == 0 {
		candidates = []string{s.listen()}
	}
	var lastErr error
	for _, listen := range candidates {
		if host, _, err := net.SplitHostPort(listen); err == nil && !isLoopbackHost(host) && s.cfg().APIToken == "" {
			return fmt.Errorf("非回环监听 %s 需要先配置 api_token(D1)", listen)
		}
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			lastErr = err
			continue
		}
		s.listener = ln
		s.httpSrv = &http.Server{Handler: s.Handler()}
		go func() { _ = s.httpSrv.Serve(ln) }()
		return nil
	}
	return fmt.Errorf("监听候选均失败(最后 %s): %w", candidates[len(candidates)-1], lastErr)
}

// ListenAddr 返回实际监听地址(Start 成功后有效;端口 0 时为内核分配的临时端口,
// bootstrap 测试与 OnReady 回调用)。
func (s *Server) ListenAddr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// NotifyStopping 在关停前广播 backend-stopping 事件,阻塞确认写出。
// 返回 (已确认客户端数, 在线客户端数),供调用方写日志。
func (s *Server) NotifyStopping(reason string, timeout time.Duration) (int, int) {
	return s.hub.broadcastStopping(reason, timeout)
}

// Shutdown 停止 SSE 分发与 HTTP 监听(优雅,给在途请求 3s)。
func (s *Server) Shutdown() error {
	s.hub.stop()
	if s.httpSrv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.httpSrv.Shutdown(ctx)
}

// ---- 通用 JSON 应答(§4.0:纯 JSON;稳定错误码) ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr 硬错误(400/401/403/404/500):走统一 writeAPIError 结构。
func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeAPIError(w, status, code, msg)
}

// writeLockErr 锁定期响应(ADR-0063):带固定解锁时间戳,前端一次性格式化展示,不做倒计时。
func writeLockErr(w http.ResponseWriter, until time.Time) {
	writeJSON(w, http.StatusLocked, map[string]any{
		"code":         "E_LOCKED",
		"message":      "已锁定",
		"locked_until": until.UTC().Format(time.RFC3339),
	})
}

// writeSoftErr 幂等操作失败类(§4.0):200 + {"error":{code,message}}。
func writeSoftErr(w http.ResponseWriter, code, msg string) {
	writeJSON(w, http.StatusOK, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// ---- 配置读改写(ADR-0071 ②:config.Manager 快照) ----

// cfg 无锁读取当前不可变配置快照。
func (s *Server) cfg() *config.Snapshot {
	if s.deps.Config == nil {
		return &config.Snapshot{Config: *config.Default()}
	}
	return s.deps.Config.Snapshot()
}

// sink 返回统一审计入口;New 已保证非 nil,每个 Server 全程同一个实例。
func (s *Server) sink() *logging.Sink { return s.deps.Sink }

func (s *Server) listen() string {
	if s.deps.ListenOverride != "" {
		return s.deps.ListenOverride
	}
	return s.cfg().Listen
}

// withCfg 经 Manager.Update 在单一临界区内浅拷 Config、深拷可变字段(maps/slices),
// 改后 Validate→落盘→原子替换;fn 出错或校验/落盘失败时配置不变。
func (s *Server) withCfg(fn func(c *config.Config) error) error {
	if s.deps.Config == nil {
		return fmt.Errorf("config.Manager 未初始化")
	}
	return s.deps.Config.Update(func(snap *config.Snapshot) error { return fn(&snap.Config) })
}

// ---- §4.1 健康与元信息 ----

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	uptime := 0
	if s.deps.State != nil {
		uptime = int(s.deps.State.Uptime().Seconds())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "version": s.deps.Version, "uptime_s": uptime,
		"instance_id": s.deps.InstanceID, // ADR-0055:供 CLI 核对"health 通的是不是本实例"
	})
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	interval := s.cfg().ServerAliveInterval
	lifecycle := ""
	if s.deps.State != nil {
		lifecycle = string(s.deps.State.Lifecycle())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":            s.deps.Version,
		"api_version":        APIVersion, // ADR-0076:HTTP 契约代际;与产品版本、文件 schema 版本分离
		"platform":           runtime.GOOS,
		"data_dir":           s.deps.Dir,
		"heartbeat_interval": interval,
		"api_count":          len(routeTable),
		"lifecycle":          lifecycle,              // 增补(M10):Manager 生命周期(§13.6 状态机)
		"conduit_endpoint":   s.deps.ConduitEndpoint, // ADR-0040:agent 侧本地端点固定地址
	})
}

// handleNotifications 返回应用级通知快照(ADR-0051)。peek 语义:读取不消费,
// CLI `-p/-s` 的本地队列与 WebUI 都从同一份真相渲染,互不影响。
func (s *Server) handleNotifications(w http.ResponseWriter, r *http.Request) {
	if s.deps.Notify == nil {
		writeJSON(w, http.StatusOK, notify.Snapshot{Notices: []notify.Notice{}})
		return
	}
	writeJSON(w, http.StatusOK, s.deps.Notify.Snapshot())
}

// PublishNotify 发布一条应用级通知,并把快照经事件总线推给 SSE(ADR-0051)。
// 生产方只在状态翻转时调用;设备状态变化不经过这里。
func (s *Server) PublishNotify(code string, level notify.Level, summary string, since time.Time, args ...map[string]string) {
	if s.deps.Notify == nil {
		return
	}
	s.deps.Notify.Publish(code, level, summary, since, args...)
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(events.TypeAppNotify, "", s.deps.Notify.Snapshot())
	}
}

// ---- §4.2 设备与通道 ----

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	views, counts := s.deps.State.DeviceViews()
	writeJSON(w, http.StatusOK, map[string]any{"devices": views, "counts": counts})
}

// parseDeviceID 解析 "host:port"(URL 解码已由路由完成)。
func parseDeviceID(id string) (connections.Dev, error) {
	i := strings.LastIndex(id, ":")
	if i <= 0 || i == len(id)-1 {
		return connections.Dev{}, fmt.Errorf("设备 id %q 不是 host:port 形式", id)
	}
	port, err := strconv.Atoi(id[i+1:])
	if err != nil || port < 1 || port > 65535 {
		return connections.Dev{}, fmt.Errorf("设备 id %q 端口非法", id)
	}
	// ADR-0071 ①/SEC-02:路径段 host 与 CLI/conduit 共用同一 host 口径。
	if !validHost(id[:i]) {
		return connections.Dev{}, fmt.Errorf("设备 id %q host 非法", id)
	}
	return connections.Dev{Host: id[:i], SSHPort: port}, nil
}

// updatedView 操作后重取该设备的最新视图。
func (s *Server) updatedView(w http.ResponseWriter, id string) {
	views, _ := s.deps.State.DeviceViews()
	for i := range views {
		if views[i].ID == id {
			writeJSON(w, http.StatusOK, views[i])
			return
		}
	}
	writeErr(w, http.StatusNotFound, "E_NOT_FOUND", "设备不存在: "+id)
}

// refuseDegraded 在 SSH 后端不可用(§13.4 DEGRADED)时拒绝需要 SSH 的业务操作。
func (s *Server) refuseDegraded(w http.ResponseWriter) bool {
	if s.deps.State != nil && s.deps.State.Lifecycle() == state.LifecycleDegraded {
		writeSoftErr(w, "E_DEGRADED", "SSH 后端不可用(Manager 处于 DEGRADED),业务操作被拒绝")
		return true
	}
	return false
}

func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	if s.refuseDegraded(w) {
		return
	}
	id := r.PathValue("id")
	dev, err := parseDeviceID(id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", err.Error())
		return
	}
	if err := s.deps.Pool.StartDevice(dev); err != nil {
		writeSoftErr(w, "E_START_FAILED", err.Error())
		return
	}
	s.updatedView(w, id)
}

func (s *Server) handleDeviceStop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := parseDeviceID(id); err != nil {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", err.Error())
		return
	}
	// CQ-05:与 tunnels/{id}/stop 返回同一形状,agent 只需按 code/final 分支。
	final := s.deps.Pool.StopDevice(id) // 幂等:无记录返回 stopped
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "final": final})
}

func (s *Server) handleTunnelStop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := parseDeviceID(id); err != nil {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", err.Error())
		return
	}
	final := s.deps.Pool.StopDevice(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "final": final})
}

// handleTunnelRelease 释放单条通道(清槽、保留连接)。本地簿记操作,DEGRADED 下也允许清理;
// 重复释放幂等成功,released=false。与 handleTunnelStop 的设备级停止严格区分(id 形态不同)。
func (s *Server) handleTunnelRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ChannelID int64 `json:"channel_id"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.ChannelID <= 0 {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "channel_id 必须为正整数")
		return
	}
	released := s.deps.Pool.Release(body.ChannelID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "released": released})
}

type tunnelsBody struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	AgentName string `json:"agent_name"`
	TaskName  string `json:"task_name"`
	SessionID string `json:"session_id"`
}

func (s *Server) handleTunnels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		if s.refuseDegraded(w) {
			return
		}
		// 必须在 json.Unmarshal 之前校验原始字节:标准库会把非法 UTF-8 静默替换为
		// U+FFFD,解码后再校验就抓不到了。Windows 下 curl -d 里的中文常被按 ANSI
		// 代码页(GBK/CP936)编码,是这里最常见的违规来源。
		raw, ok := readBodyBytes(w, r)
		if !ok {
			return
		}
		if !utf8.Valid(raw) {
			writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "请求体不是合法 UTF-8；中文请用 \\uXXXX 转义，勿按 ANSI/GBK 发送")
			return
		}
		var body tunnelsBody
		if err := json.Unmarshal(raw, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "请求体不是合法 JSON: "+err.Error())
			return
		}
		if strings.ContainsRune(body.AgentName, utf8.RuneError) ||
			strings.ContainsRune(body.TaskName, utf8.RuneError) ||
			strings.ContainsRune(body.SessionID, utf8.RuneError) {
			writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "agent_name/task_name/session_id 含 Unicode 替换字符 U+FFFD，疑似编码错误")
			return
		}
		if !validHost(body.Host) || body.Port < 1 || body.Port > 65535 {
			writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "host 与 port(1-65535)必填且 host 合法")
			return
		}
		ch, err := s.deps.Pool.Ensure(connections.Dev{Host: body.Host, SSHPort: body.Port},
			channels.Task{AgentName: body.AgentName, TaskName: body.TaskName, SessionID: body.SessionID})
		if err == connections.ErrLimitReached {
			writeSoftErr(w, "E_LIMIT_REACHED", err.Error())
			return
		}
		if err != nil {
			// CQ-05:200 soft 用明确码,不再复用 E_INTERNAL(仅 500 硬错误)。
			writeSoftErr(w, "E_TUNNEL_FAILED", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, ch)
	default:
		snapshot := []channels.Channel{}
		for _, snap := range s.deps.Pool.AllSnapshots() {
			snapshot = append(snapshot, snap.Tasks...)
		}
		writeJSON(w, http.StatusOK, snapshot)
	}
}

// ---- §4.3 任务 / §4.4 备注 ----

func (s *Server) handleDeviceTasks(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	views, _ := s.deps.State.DeviceViews()
	for i := range views {
		if views[i].ID == id {
			tasks := views[i].Tasks
			if tasks == nil {
				tasks = []state.TaskView{}
			}
			writeJSON(w, http.StatusOK, tasks)
			return
		}
	}
	writeErr(w, http.StatusNotFound, "E_NOT_FOUND", "设备不存在: "+id)
}

func (s *Server) handleDeviceAlias(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := parseDeviceID(id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", err.Error())
		return
	}
	var body struct {
		Alias string `json:"alias"`
	}
	if !readBody(w, r, &body) {
		return
	}
	// Q4.3:key=ip:port(ADR-0023);空串=清除
	if err := s.withCfg(func(c *config.Config) error {
		if c.HostsAlias == nil {
			c.HostsAlias = map[string]string{}
		}
		key := session.DeviceKey(dev.Host, dev.SSHPort) // Q4.3:key=ip:port(不含端口的旧键不兼容)
		if body.Alias == "" {
			delete(c.HostsAlias, key)
		} else {
			c.HostsAlias[key] = body.Alias
		}
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "持久化备注失败: "+err.Error())
		return
	}
	// F1:备注写入不经连接池,必须自行发事件才能触发 SSE devices-snapshot
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(events.TypeAliasChanged, id, body.Alias)
	}
	s.updatedView(w, id)
}

// ---- §4.5 日志 ----

// frontendLogBody 是 POST /api/logs 的请求体(source 强制 frontend,ADR-0019)。
type frontendLogBody struct {
	Category  string         `json:"category"` // 可空 → app
	Level     string         `json:"level"`    // 可空 → warning
	Summary   string         `json:"summary"`  // 必填(英文原文)
	Addr      string         `json:"addr"`
	Code      string         `json:"code"`
	EventType string         `json:"event_type"` // 可空 → frontend_stale
	Args      map[string]any `json:"args"`       // i18n 插值参数
}

var logCategories = map[string]bool{
	logging.CategoryIdle: true, logging.CategoryRetrying: true,
	logging.CategoryFailed: true, logging.CategoryStopped: true,
	logging.CategoryApp: true, // ADR-0069:关闭 in-use 日志分类
}

var logLevels = map[string]bool{
	logging.LevelError: true, logging.LevelWarning: true,
	logging.LevelCaution: true, logging.LevelInfo: true,
}

func (s *Server) handleLogAppend(w http.ResponseWriter, r *http.Request) {
	var body frontendLogBody
	if !readBody(w, r, &body) {
		return
	}
	if body.Category == "" {
		body.Category = logging.CategoryApp
	}
	if body.Level == "" {
		body.Level = logging.LevelWarning
	}
	if body.EventType == "" {
		body.EventType = "frontend_stale"
	}
	// ADR-0071 ①/SEC-20 + ADR-0072 ②:白名单/长度/UTF-8 统一由边界辅助校验。
	if err := validLogFields(body.Category, body.Level, body.Summary, body.Addr, body.Code, body.EventType, body.Args); err != nil {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", err.Error())
		return
	}
	rec := logging.Record{
		Source:    logging.SourceFrontend, // §6:前端兜底事件强制标记
		Category:  body.Category,
		Level:     body.Level,
		EventType: body.EventType,
		Addr:      body.Addr,
		Code:      body.Code,
		Summary:   body.Summary,
		Args:      body.Args,
	}
	// ADR-0071 ④:所有写入经 logging.Sink,log-append 广播也由 Sink 统一发出。
	id, err := s.sink().EmitSync(rec)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "写入日志失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// logViewResponse 是日志页聚合入口的响应(ADR-0073):列表与全库分类计数一次返回。
type logViewResponse struct {
	Items   []logging.Record `json:"items"`
	Counts  map[string]int64 `json:"counts"`
	Total   int64            `json:"total"`
	HasMore bool             `json:"hasMore"`
}

// handleLogsView 一次返回当前筛选下的列表与不受 category 影响的全库分类计数(ADR-0073)。
// counts 只受 q 过滤,与列表共用 QueryVisible 可见性口径;limit 取 limit+1 判定 hasMore。
func (s *Server) handleLogsView(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := logging.Query{Keyword: q.Get("q")}
	// 与 GET /api/logs 共用同一分类白名单(SEC-20/ADR-0069)。
	if cat := q.Get("category"); cat != "" && cat != "all" {
		if !logCategories[cat] {
			writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "category 不在支持列表")
			return
		}
		query.Category = cat
	}
	if before, err := strconv.ParseInt(q.Get("before"), 10, 64); err == nil {
		query.BeforeID = before
	}
	limit := 1000
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		if n > 10000 {
			n = 10000
		}
		limit = n
	}
	query.Limit = limit + 1 // 多取一条判定 hasMore

	recs, err := s.deps.Store.QueryVisible(query)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "查询失败: "+err.Error())
		return
	}
	hasMore := len(recs) > limit
	if hasMore {
		recs = recs[:limit]
	}
	counts, err := s.deps.Store.CategoryCounts(query.Keyword)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "统计分类失败: "+err.Error())
		return
	}
	var total int64
	for _, n := range counts {
		total += n
	}
	if recs == nil {
		recs = []logging.Record{}
	}
	writeJSON(w, http.StatusOK, logViewResponse{Items: recs, Counts: counts, Total: total, HasMore: hasMore})
}

// handleLogStats 供设置页「存储占用」区展示容量与上次清理状态(ADR-0032/0033/0074)。
// physical_bytes 为 logs.db+wal+shm 的物理口径(体积阈值/展示用),db_bytes 为逻辑口径。
func (s *Server) handleLogStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.sink().Stats()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "读取日志统计失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleLogClear 手动清空全部日志(前端二次确认后调用,ADR-0031)。
// 本地簿记操作,DEGRADED 下同样允许;清除后写一条应用日志留审计。
func (s *Server) handleLogClear(w http.ResponseWriter, r *http.Request) {
	// ADR-0071 ④/CQ-07:与 logclean 共用 CleanupWithStats 的统计口径。
	res, err := s.sink().Cleanup(0, time.Now())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "清除日志失败: "+err.Error())
		return
	}
	if res.Deleted > 0 {
		EmitAppLog(s.sink(), logging.LevelCaution, "logs_cleared",
			fmt.Sprintf("Manually cleared %d log entries", res.Deleted), map[string]any{"n": res.Deleted})
		s.PublishNotify("logs_cleared", notify.Success, fmt.Sprintf("已清除 %d 条日志", res.Deleted), time.Now(),
			map[string]string{"n": strconv.FormatInt(res.Deleted, 10)})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": res.Deleted, "freed_bytes": res.FreedBytes, "db_bytes": res.DBBytes,
	})
}

// handleLogTrim 按当前配置立即削减体积超限日志(ADR-0074,设置页兜底弹窗调用)。
// 与 logcleaner 共用 Sink.TrimToSize,保证立即执行与定时执行口径一致;
// 成功后幂等写 LogSizeTrimNoticeShown=true(ADR-0075),使手动确认与自动门禁共用同一事实源,
// 即使未删行也置位。
func (s *Server) handleLogTrim(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg().Config
	if cfg.LogSizeLimitMiB < 1 {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "log-size-limit-mib 未启用体积削减")
		return
	}
	res, err := s.sink().TrimToSize(int64(cfg.LogSizeLimitMiB), int64(cfg.LogSizeKeepRatio), time.Now())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "削减日志失败: "+err.Error())
		return
	}
	if res.Deleted > 0 {
		EmitAppLog(s.sink(), logging.LevelInfo, "logs_trimmed",
			fmt.Sprintf("Trimmed %d log entries to %d MiB limit (keep %d%%)",
				res.Deleted, cfg.LogSizeLimitMiB, cfg.LogSizeKeepRatio),
			map[string]any{"n": res.Deleted, "limit_mib": cfg.LogSizeLimitMiB, "keep_ratio": cfg.LogSizeKeepRatio})
		s.PublishNotify("logs_trimmed", notify.Success,
			fmt.Sprintf("已削减 %d 条日志", res.Deleted), time.Now(),
			map[string]string{"n": strconv.FormatInt(res.Deleted, 10)})
	}
	// ADR-0075:确认已执行,置位同一份标记,使后端自动门禁与前端弹窗共用事实源。
	if err := s.withCfg(func(c *config.Config) error {
		c.LogSizeTrimNoticeShown = true
		return nil
	}); err != nil {
		EmitAppLog(s.sink(), logging.LevelWarning, "log_trim_notice_persist_failed",
			"持久化削减确认标记失败: "+err.Error(), map[string]any{"err": err.Error()})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": res.Deleted, "freed_bytes": res.FreedBytes, "db_bytes": res.DBBytes,
	})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost { // ADR-0019:前端事件写入与查询同路径,按方法分派
		s.handleLogAppend(w, r)
		return
	}
	q := r.URL.Query()
	query := logging.Query{Keyword: q.Get("q")}
	// ADR-0071 ①:GET 的 category 与 POST 共用同一白名单(SEC-20/ADR-0069)。
	if cat := q.Get("category"); cat != "" && cat != "all" {
		if !logCategories[cat] {
			writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "category 不在支持列表")
			return
		}
		query.Category = cat
	}
	if before, err := strconv.ParseInt(q.Get("before"), 10, 64); err == nil {
		query.BeforeID = before
	}
	if limit, err := strconv.Atoi(q.Get("limit")); err == nil && limit > 0 {
		if limit > 10000 {
			limit = 10000
		}
		query.Limit = limit
	}

	// ADR-0072 ⑥/LOG-01:过滤下推 SQL,分页/导出都基于可见行,hasMore 不再虚高。
	recs, err := s.deps.Store.QueryVisible(query)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "查询失败: "+err.Error())
		return
	}

	if q.Get("format") == "jsonl" { // D8:导出格式(与列表同一过滤规则)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if _, err := logging.ExportRecords(w, recs); err != nil {
			writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "导出失败: "+err.Error())
		}
		return
	}
	if recs == nil {
		recs = []logging.Record{}
	}
	writeJSON(w, http.StatusOK, recs)
}

// visibleLogs 是旧的内存过滤出口,保留给既有调用方/测试;主路径已由 Store.QueryVisible
// 把同一判定(hosts.IsLocalForwardEndpoint)下推 SQL(ADR-0072 ⑥/LOG-01)。
func visibleLogs(recs []logging.Record) []logging.Record {
	out := make([]logging.Record, 0, len(recs))
	for _, rec := range recs {
		if hosts.IsLocalForwardEndpoint(rec.Addr) {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// ---- §4.8 设置 / §4.9 生命周期 ----

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		// SEC-04:api_token 是长期静态凭据,GET 一律不回吐(无 reveal 端点,
		// 优先简单:需要改凭据走本地配置文件)。
		safe := s.cfg().Config
		safe.APIToken = ""
		writeJSON(w, http.StatusOK, safe)
		return
	}
	// 指针字段区分「未携带」与「显式 -1」(-1=永不清除/禁用);
	// log-size-trim-notice-shown 同为指针字段,来自前端兜底弹窗,非展示用偏好(ADR-0075)。
	var body struct {
		Language               *string `json:"language"`
		LogRetentionDays       *int    `json:"log-retention-days"`
		LogSizeLimitMiB        *int    `json:"log-size-limit-mib"`
		LogSizeKeepRatio       *int    `json:"log-size-keep-ratio"`
		LogSizeTrimNoticeShown *bool   `json:"log-size-trim-notice-shown"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.Language != nil && *body.Language != "" {
		valid := false
		for _, l := range config.Languages {
			if l == *body.Language {
				valid = true
				break
			}
		}
		if !valid {
			writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "language 不在支持列表: "+strings.Join(config.Languages, "/"))
			return
		}
	}
	if body.LogRetentionDays != nil &&
		(*body.LogRetentionDays < -1 || *body.LogRetentionDays == 0 || *body.LogRetentionDays > 3650) {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "log-retention-days 应为 -1(永不清除)或 1-3650")
		return
	}
	// ADR-0074:体积上限 -1=禁用、1-102400 MiB 有效;保留比例 0-99(0=清空)。
	if body.LogSizeLimitMiB != nil &&
		(*body.LogSizeLimitMiB < -1 || *body.LogSizeLimitMiB == 0 || *body.LogSizeLimitMiB > 102400) {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "log-size-limit-mib 应为 -1(禁用)或 1-102400")
		return
	}
	if body.LogSizeKeepRatio != nil && (*body.LogSizeKeepRatio < 0 || *body.LogSizeKeepRatio > 99) {
		writeErr(w, http.StatusBadRequest, "E_INVALID_PARAMS", "log-size-keep-ratio 应为 0-99")
		return
	}
	changed := (body.Language != nil && *body.Language != "") || body.LogRetentionDays != nil ||
		body.LogSizeLimitMiB != nil || body.LogSizeKeepRatio != nil || body.LogSizeTrimNoticeShown != nil
	if changed {
		if err := s.withCfg(func(c *config.Config) error {
			if body.Language != nil && *body.Language != "" {
				c.Language = *body.Language
			}
			if body.LogRetentionDays != nil {
				c.LogRetentionDays = *body.LogRetentionDays
			}
			if body.LogSizeLimitMiB != nil {
				c.LogSizeLimitMiB = *body.LogSizeLimitMiB
			}
			if body.LogSizeKeepRatio != nil {
				c.LogSizeKeepRatio = *body.LogSizeKeepRatio
			}
			if body.LogSizeTrimNoticeShown != nil {
				c.LogSizeTrimNoticeShown = *body.LogSizeTrimNoticeShown
			}
			return nil
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, "E_INTERNAL", "持久化设置失败: "+err.Error())
			return
		}
	}
	safe := s.cfg().Config
	safe.APIToken = ""
	writeJSON(w, http.StatusOK, safe)
}

// ConfigSnapshot 返回当前不可变配置的按值拷贝(ADR-0071 ②),供 logcleaner 等读取运行期偏好。
func (s *Server) ConfigSnapshot() config.Config {
	return s.cfg().Config
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	if s.deps.OnShutdown != nil {
		go s.deps.OnShutdown() // 先让响应送达,退出流程异步执行
	}
}

func (s *Server) handleExitSummary(w http.ResponseWriter, r *http.Request) {
	ac, rc := s.deps.State.ExitSummary()
	writeJSON(w, http.StatusOK, map[string]any{"active_conns": ac, "running_channels": rc})
}

// ---- ADR-0027 首次启动密码状态机 ----

// handleAuthStatus 免鉴权:返回状态与监听形态,供前端决定跳设置页/登录页/主页。
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	state := "disabled"
	if s.deps.Auth != nil && !s.loopbackListen() {
		state = string(s.deps.Auth.Status())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state": state, "loopback": s.loopbackListen(),
		"delegated":     s.builtinLoginDisabled(), // ADR-0064:前向密码开关开启时前端跳过登录门禁
		"auth_required": s.authRequired(),
	})
}

// handleSetup 首次设置密码:仅非回环 + UNINITIALIZED;两遍一致性后端再校验一次。
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if s.builtinLoginDisabled() {
		writeErr(w, http.StatusForbidden, "E_AUTH_DELEGATED", "登录已由前置验证器接管")
		return
	}
	if s.deps.Auth == nil || s.loopbackListen() {
		writeErr(w, http.StatusBadRequest, "E_INVALID_STATE", "当前模式无需设置密码")
		return
	}
	if s.deps.Auth.Status() != auth.Uninitialized {
		writeErr(w, http.StatusConflict, "E_ALREADY_SET", "密码已设置")
		return
	}
	var body struct {
		Password string `json:"password"`
		Confirm  string `json:"confirm"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.Password == "" || body.Password != body.Confirm {
		writeErr(w, http.StatusBadRequest, "E_PASSWORD_MISMATCH", "两次输入不一致或为空")
		return
	}
	if err := s.deps.Auth.Setup(body.Password); err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", err.Error())
		return
	}
	cookie, err := s.deps.Auth.IssueCookie()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", err.Error())
		return
	}
	s.deps.Auth.SetCookieAt(w, cookie, s.effectiveSecure(r), s.cookiePath())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleLogin 登录:仅非回环 + READY;busy→429 E_LOGIN_BUSY、locked→423、
// 失败→401 E_BAD_PASSWORD、成功下发签名 cookie(ADR-0027/0075)。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.builtinLoginDisabled() {
		writeErr(w, http.StatusForbidden, "E_AUTH_DELEGATED", "登录已由前置验证器接管")
		return
	}
	if s.deps.Auth == nil || s.loopbackListen() || s.deps.Auth.Status() != auth.Ready {
		writeErr(w, http.StatusUnauthorized, "E_UNAUTHORIZED", "登录不可用")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if !readBody(w, r, &body) {
		return
	}
	// ADR-0071 ①/SEC-05 + ADR-0072 ④/AUTH-01 + ADR-0075：CheckLogin 在写锁外用快照派生
	// PBKDF2,写锁内二次校验 Generation/锁定状态后记账;派生闸门占满由本层映射 429。
	ok, locked, busy, until, err := s.deps.Auth.CheckLogin(body.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", err.Error())
		return
	}
	if busy {
		writeErr(w, http.StatusTooManyRequests, "E_LOGIN_BUSY", "登录请求过于频繁，请稍后重试")
		return
	}
	if locked {
		writeLockErr(w, until)
		return
	}
	if !ok {
		writeErr(w, http.StatusUnauthorized, "E_BAD_PASSWORD", "密码错误")
		return
	}
	cookie, err := s.deps.Auth.IssueCookie()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", err.Error())
		return
	}
	s.deps.Auth.SetCookieAt(w, cookie, s.effectiveSecure(r), s.cookiePath())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePasswd 改密码:需登录(cookie 或 Bearer),验证旧密码 + 两次新密码;Generation+1 作废旧 cookie。
func (s *Server) handlePasswd(w http.ResponseWriter, r *http.Request) {
	if s.builtinLoginDisabled() {
		writeErr(w, http.StatusForbidden, "E_AUTH_DELEGATED", "登录已由前置验证器接管")
		return
	}
	if s.deps.Auth == nil || s.loopbackListen() || s.deps.Auth.Status() != auth.Ready {
		writeErr(w, http.StatusBadRequest, "E_INVALID_STATE", "改密码不可用")
		return
	}
	var body struct {
		Old     string `json:"old"`
		New     string `json:"new"`
		Confirm string `json:"confirm"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.New == "" || body.New != body.Confirm {
		writeErr(w, http.StatusBadRequest, "E_PASSWORD_MISMATCH", "两次输入不一致或为空")
		return
	}
	if !s.deps.Auth.Verify(body.Old) {
		writeErr(w, http.StatusUnauthorized, "E_BAD_PASSWORD", "旧密码错误")
		return
	}
	// ADR-0056:新密码不得与旧密码相同(前端也做同样校验)。
	if body.New == body.Old {
		writeErr(w, http.StatusBadRequest, "E_PASSWORD_MISMATCH", "新密码不能与旧密码一致")
		return
	}
	if err := s.deps.Auth.ChangeVerified(body.New); err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", err.Error())
		return
	}
	cookie, err := s.deps.Auth.IssueCookie()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "E_INTERNAL", err.Error())
		return
	}
	s.deps.Auth.SetCookieAt(w, cookie, s.effectiveSecure(r), s.cookiePath())
	s.PublishNotify("passwd_changed", notify.Success, "密码已修改", time.Now())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
