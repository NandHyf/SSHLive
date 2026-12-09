package main

// CLI 输出文案(help + 提示/错误),按 sshlive.json 的 language 字段选取(ADR-0026)。
// 与前端 i18n 同样三语言;flag 字面量与 TSV 输出保持语言无关,不做翻译。

import "sshlive/internal/config"

type cliText struct {
	Help string

	ErrRootWebui       string // 根 -w 已移除的迁移提示
	ErrConflict        string
	ErrUnknownCmd      string // %s
	ErrExtraArg        string // %s:子命令后的多余参数
	ErrBackendDown     string // -b:后端未运行
	ErrBackendRunning  string // 后端仍在运行
	ErrPanelNotRunning string
	ErrStartFailed     string // %v
	ErrStartTimeout    string
	ErrShutdownFail    string // %v
	ErrShutdownTimeout string
	ErrConfigLoad      string // %v:配置损坏/加载失败

	MsgAlreadyRunning     string // %s base
	MsgStarted            string // %s base
	MsgStartedUI          string // %s base(带 -w)
	MsgShutdownOK         string
	MsgShutdownStats      string // %d %d:关停前的活动连接/通道统计
	MsgShutdownNotRunning string
	MsgBrowseOK           string // %s
	MsgBrowseFail         string // %s %v
	MsgPanelTitle         string // %d %s
	MsgPanelExit          string
	MsgPanelFetchFail     string // %v

	// ADR-0027/0070 密码状态机
	AuthPromptNew       string
	AuthPromptConfirm   string
	AuthPromptOld       string
	AuthMismatch        string
	AuthSetupOK         string
	AuthPasswdOK        string
	AuthAlreadySet      string
	AuthNotSet          string
	AuthBadOld          string
	AuthEmptyOld        string // 旧密码为空
	AuthEmptyNew        string // 新密码为空
	AuthChangeMismatch  string // 确认密码空或与新密码不一致
	AuthSameAsOld       string // 新密码与旧密码相同
	AuthReadFailOld     string // %v 读取旧密码失败
	AuthReadFailNew     string // %v 读取新密码失败
	AuthReadFailConfirm string // %v 读取确认密码失败
}

var cliTexts = map[string]*cliText{
	"zh-hans": {
		Help: `sshlive — SSH 通道池工具(避免短时高频 ssh 连接触发主机风控)

用法:
  sshlive start [-w [port]]   启动 Manager;带 -w 时顺便打开 WebUI
                              端口优先级: 显式 port > sshlive.json webui-port > 8534
  sshlive shutdown            关停 Manager(带完成确认)
  sshlive conduit -host <ip> [-port <22>] [-session <id>] -- <command> [args...]
                              经 conduit 在远端执行命令(流式回传 stdout/stderr,退出码=远端码)
  sshlive set-passwd          首次设置 WebUI 密码(仅非回环)
  sshlive change-passwd       修改 WebUI 密码
  sshlive -b/--browse         打开已运行的 WebUI;后端未运行则报错提示先 start
  sshlive -s/--status         单次状态快照输出(不触发启动)
  sshlive -p/--panel          流式终端监看(按心跳周期重绘,Ctrl+C 退出)
  sshlive -v/--version        打印版本
  sshlive -h/--help           打印本帮助
  sshlive -l/--list-api       打印 HTTP API 列表(TSV;agent 集成入口)

说明:
  start/shutdown/set-passwd/change-passwd/conduit 为子命令,必须完整输入(无单字缩写);其余能力为单字 flag + 长 flag 双注册。
  Manager 以当前用户身份运行,只调用本机已有 OpenSSH(仅公钥认证,§0 D10);
  agent 经 conduit 子命令在远端执行命令,通道生命周期由 exit code + 30s 缓冲自主管理(ADR-0040);HTTP API 仍用于状态/日志/管理(见 -l)。
  忘记密码:先 sshlive shutdown,删除 ~/.sshlive/auth.json,再 sshlive set-passwd。
`,

		ErrRootWebui:       "sshlive: 根命令 -w 已移除;请改用 sshlive start -w 启动,或 sshlive -b 打开 WebUI",
		ErrConflict:        "错误: 多个动作互相冲突,一次仅能执行一个动作",
		ErrUnknownCmd:      "sshlive: 未知子命令 %q,可用: start / shutdown / conduit / set-passwd / change-passwd",
		ErrExtraArg:        "sshlive: 多余参数 %q,请检查命令输入",
		ErrBackendDown:     "sshlive: 后端未运行,请先执行 sshlive start 启动后端",
		ErrBackendRunning:  "sshlive: 后端仍在运行,请先执行 sshlive shutdown",
		ErrPanelNotRunning: "sshlive: Manager 未运行(使用 sshlive start 启动)",
		ErrStartFailed:     "sshlive: 启动 Manager 失败: %v",
		ErrStartTimeout:    "sshlive: Manager 启动超时(可查看 ~/.sshlive/logs.db 应用事件)",
		ErrShutdownFail:    "sshlive: 关停请求失败: %v",
		ErrShutdownTimeout: "sshlive: 关停超时,Manager 仍可能运行(可查看 ~/.sshlive/logs.db)",
		ErrConfigLoad:      "sshlive: 配置加载失败: %v(请检查 sshlive.json)",

		MsgAlreadyRunning:     "sshlive 已在运行: %s\n",
		MsgStarted:            "sshlive 已启动: %s\n",
		MsgStartedUI:          "sshlive 已启动并打开 WebUI: %s\n",
		MsgShutdownOK:         "sshlive 已停止\n",
		MsgShutdownStats:      "sshlive: 当前有 %d 个活动连接、%d 个运行中通道,正在关停\n",
		MsgShutdownNotRunning: "sshlive: 后端未运行\n",
		MsgBrowseOK:           "sshlive 已打开 WebUI: %s\n",
		MsgBrowseFail:         "sshlive 已启动地址 %s,但浏览器打开失败: %v\n",
		MsgPanelTitle:         "sshlive 实时面板(每 %d s 重绘;Ctrl+C 退出,由 %s 提供)\n",
		MsgPanelExit:          "已退出面板(Manager 继续运行)",
		MsgPanelFetchFail:     "拉取状态失败: %v\n",

		AuthPromptNew:       "设置新密码: ",
		AuthPromptConfirm:   "再次输入新密码: ",
		AuthPromptOld:       "当前密码: ",
		AuthMismatch:        "两次输入不一致\n",
		AuthSetupOK:         "密码已设置\n",
		AuthPasswdOK:        "密码已修改,旧会话已失效\n",
		AuthAlreadySet:      "密码已设置,请用 change-passwd 修改\n",
		AuthNotSet:          "密码未设置,请用 set-passwd 设置\n",
		AuthBadOld:          "当前密码错误\n忘记密码:先 sshlive shutdown,删除 ~/.sshlive/auth.json,再 sshlive set-passwd。\n",
		AuthEmptyOld:        "请输入旧密码\n",
		AuthEmptyNew:        "新密码不能为空\n",
		AuthChangeMismatch:  "两次新密码不一致\n",
		AuthSameAsOld:       "新密码不能与旧密码相同\n",
		AuthReadFailOld:     "读取当前密码失败: %v\n",
		AuthReadFailNew:     "读取新密码失败: %v\n",
		AuthReadFailConfirm: "读取确认密码失败: %v\n",
	},
	"zh-hant": {
		Help: `sshlive — SSH 通道池工具(避免短時高頻 ssh 連線觸發主機風控)

用法:
  sshlive start [-w [port]]   啟動 Manager;帶 -w 時一併開啟 WebUI
                              連接埠優先順序: 明確 port > sshlive.json webui-port > 8534
  sshlive shutdown            關閉 Manager(附完成確認)
  sshlive conduit -host <ip> [-port <22>] [-session <id>] -- <command> [args...]
                              經 conduit 在遠端執行命令(串流回傳 stdout/stderr,結束碼=遠端碼)
  sshlive set-passwd          首次設定 WebUI 密碼(僅非回環)
  sshlive change-passwd       修改 WebUI 密碼
  sshlive -b/--browse         開啟已執行的 WebUI;後端未執行則報錯並提示先 start
  sshlive -s/--status         單次狀態快照輸出(不觸發啟動)
  sshlive -p/--panel          即時終端監看(依心跳週期重繪,Ctrl+C 退出)
  sshlive -v/--version        列印版本
  sshlive -h/--help           列印本說明
  sshlive -l/--list-api       列印 HTTP API 清單(TSV;agent 整合入口)

說明:
  start/shutdown/set-passwd/change-passwd/conduit 為子命令,必須完整輸入(無單字縮寫);其餘能力為單字 flag + 長 flag 雙註冊。
  Manager 以目前使用者身分執行,只呼叫本機既有 OpenSSH(僅公鑰認證,§0 D10);
  agent 經 conduit 子命令在遠端執行命令,通道生命週期由 exit code + 30s 緩衝自主管理(ADR-0040);HTTP API 仍用於狀態/日誌/管理(見 -l)。
  忘記密碼:先 sshlive shutdown,刪除 ~/.sshlive/auth.json,再 sshlive set-passwd。
`,

		ErrRootWebui:       "sshlive: 根命令 -w 已移除;請改用 sshlive start -w 啟動,或 sshlive -b 開啟 WebUI",
		ErrConflict:        "錯誤: 多個動作互相衝突,一次僅能執行一個動作",
		ErrUnknownCmd:      "sshlive: 未知子命令 %q,可用: start / shutdown / conduit / set-passwd / change-passwd",
		ErrExtraArg:        "sshlive: 多餘參數 %q,請檢查命令輸入",
		ErrBackendDown:     "sshlive: 後端未執行,請先執行 sshlive start 啟動後端",
		ErrBackendRunning:  "sshlive: 後端仍在執行,請先執行 sshlive shutdown",
		ErrPanelNotRunning: "sshlive: Manager 未執行(使用 sshlive start 啟動)",
		ErrStartFailed:     "sshlive: 啟動 Manager 失敗: %v",
		ErrStartTimeout:    "sshlive: Manager 啟動逾時(可檢視 ~/.sshlive/logs.db 應用事件)",
		ErrShutdownFail:    "sshlive: 關閉請求失敗: %v",
		ErrShutdownTimeout: "sshlive: 關閉逾時,Manager 可能仍在執行(可檢視 ~/.sshlive/logs.db)",
		ErrConfigLoad:      "sshlive: 設定載入失敗: %v(請檢查 sshlive.json)",

		MsgAlreadyRunning:     "sshlive 已在執行: %s\n",
		MsgStarted:            "sshlive 已啟動: %s\n",
		MsgStartedUI:          "sshlive 已啟動並開啟 WebUI: %s\n",
		MsgShutdownOK:         "sshlive 已停止\n",
		MsgShutdownStats:      "sshlive: 目前有 %d 個活動連線、%d 個執行中通道,正在關停\n",
		MsgShutdownNotRunning: "sshlive: 後端未執行\n",
		MsgBrowseOK:           "sshlive 已開啟 WebUI: %s\n",
		MsgBrowseFail:         "sshlive 已啟動位址 %s,但瀏覽器開啟失敗: %v\n",
		MsgPanelTitle:         "sshlive 即時面板(每 %d s 重繪;Ctrl+C 退出,由 %s 提供)\n",
		MsgPanelExit:          "已退出面板(Manager 繼續執行)",
		MsgPanelFetchFail:     "拉取狀態失敗: %v\n",

		AuthPromptNew:       "設定新密碼: ",
		AuthPromptConfirm:   "再次輸入新密碼: ",
		AuthPromptOld:       "目前密碼: ",
		AuthMismatch:        "兩次輸入不一致\n",
		AuthSetupOK:         "密碼已設定\n",
		AuthPasswdOK:        "密碼已修改,舊工作階段已失效\n",
		AuthAlreadySet:      "密碼已設定,請用 change-passwd 修改\n",
		AuthNotSet:          "密碼未設定,請用 set-passwd 設定\n",
		AuthBadOld:          "目前密碼錯誤\n忘記密碼:先 sshlive shutdown,刪除 ~/.sshlive/auth.json,再 sshlive set-passwd。\n",
		AuthEmptyOld:        "請輸入舊密碼\n",
		AuthEmptyNew:        "新密碼不能為空\n",
		AuthChangeMismatch:  "兩次新密碼不一致\n",
		AuthSameAsOld:       "新密碼不能與舊密碼相同\n",
		AuthReadFailOld:     "讀取目前密碼失敗: %v\n",
		AuthReadFailNew:     "讀取新密碼失敗: %v\n",
		AuthReadFailConfirm: "讀取確認密碼失敗: %v\n",
	},
	"en-us": {
		Help: `sshlive - SSH tunnel pool tool (avoids host risk control from short high-frequency SSH connections)

Usage:
  sshlive start [-w [port]]   Start the Manager; -w also opens the WebUI
                              Port priority: explicit port > sshlive.json webui-port > 8534
  sshlive shutdown            Stop the Manager (waits for graceful shutdown)
  sshlive conduit -host <ip> [-port <22>] [-session <id>] -- <command> [args...]
                              Run a command remotely via conduit (streams stdout/stderr; exit code = remote code)
  sshlive set-passwd          First-time WebUI password setup (non-loopback only)
  sshlive change-passwd       Change the WebUI password
  sshlive -b/--browse         Open the running WebUI; errors if backend is down (run start first)
  sshlive -s/--status         One-shot status snapshot (does not start the backend)
  sshlive -p/--panel          Live terminal panel (redraws on heartbeat, Ctrl+C to exit)
  sshlive -v/--version        Print version
  sshlive -h/--help           Print this help
  sshlive -l/--list-api       Print HTTP API list (TSV; agent integration entry)

Notes:
  start/shutdown/set-passwd/change-passwd/conduit are subcommands and must be typed in full (no single-letter alias);
  all other capabilities use single-letter + long flag aliases.
  The Manager runs as the current user and only calls the local OpenSSH (public-key only, §0 D10);
  the agent runs remote commands via the conduit subcommand; channel lifetime is managed by exit code + 30s buffer (ADR-0040); the HTTP API is still for status/logs/management (see -l).
  Forgot password: run sshlive shutdown, delete ~/.sshlive/auth.json, then sshlive set-passwd.
`,

		ErrRootWebui:       "sshlive: root -w has been removed; use 'sshlive start -w' to start, or 'sshlive -b' to open WebUI",
		ErrConflict:        "error: multiple actions conflict; only one action per invocation",
		ErrUnknownCmd:      "sshlive: unknown subcommand %q; available: start / shutdown / conduit / set-passwd / change-passwd",
		ErrExtraArg:        "sshlive: unexpected argument %q; check the command line",
		ErrBackendDown:     "sshlive: backend is not running; run 'sshlive start' first",
		ErrBackendRunning:  "sshlive: backend is still running; run 'sshlive shutdown' first",
		ErrPanelNotRunning: "sshlive: Manager is not running (use 'sshlive start')",
		ErrStartFailed:     "sshlive: failed to start Manager: %v",
		ErrStartTimeout:    "sshlive: Manager start timed out (see ~/.sshlive/logs.db app events)",
		ErrShutdownFail:    "sshlive: shutdown request failed: %v",
		ErrShutdownTimeout: "sshlive: shutdown timed out; Manager may still be running (see ~/.sshlive/logs.db)",
		ErrConfigLoad:      "sshlive: failed to load configuration: %v (check sshlive.json)",

		MsgAlreadyRunning:     "sshlive already running: %s\n",
		MsgStarted:            "sshlive started: %s\n",
		MsgStartedUI:          "sshlive started with WebUI: %s\n",
		MsgShutdownOK:         "sshlive stopped\n",
		MsgShutdownStats:      "sshlive: %d active connections, %d running channels; shutting down\n",
		MsgShutdownNotRunning: "sshlive: backend is not running\n",
		MsgBrowseOK:           "sshlive opened WebUI: %s\n",
		MsgBrowseFail:         "sshlive base %s is up but browser open failed: %v\n",
		MsgPanelTitle:         "sshlive live panel (redraw every %d s; Ctrl+C to exit, served by %s)\n",
		MsgPanelExit:          "panel exited (Manager keeps running)",
		MsgPanelFetchFail:     "status fetch failed: %v\n",

		AuthPromptNew:       "New password: ",
		AuthPromptConfirm:   "Confirm new password: ",
		AuthPromptOld:       "Current password: ",
		AuthMismatch:        "Passwords do not match\n",
		AuthSetupOK:         "Password set\n",
		AuthPasswdOK:        "Password changed; old sessions invalidated\n",
		AuthAlreadySet:      "Password already set; use change-passwd to change\n",
		AuthNotSet:          "Password not set; use set-passwd first\n",
		AuthBadOld:          "Incorrect current password\nForgot password: run sshlive shutdown, delete ~/.sshlive/auth.json, then sshlive set-passwd.\n",
		AuthEmptyOld:        "Current password cannot be empty\n",
		AuthEmptyNew:        "New password cannot be empty\n",
		AuthChangeMismatch:  "New passwords do not match\n",
		AuthSameAsOld:       "New password must differ from the current password\n",
		AuthReadFailOld:     "Failed to read current password: %v\n",
		AuthReadFailNew:     "Failed to read new password: %v\n",
		AuthReadFailConfirm: "Failed to read confirmation password: %v\n",
	},
}

// activeText 按配置语言选取 CLI 文案;配置缺失/损坏时回落 en-us。
func activeText() *cliText {
	dir, err := config.DefaultDir()
	if err != nil {
		return cliTexts["en-us"]
	}
	cfg, err := config.Load(dir)
	if err != nil {
		return cliTexts["en-us"]
	}
	if t, ok := cliTexts[cfg.Language]; ok {
		return t
	}
	return cliTexts["en-us"]
}
