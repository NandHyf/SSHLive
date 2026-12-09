// Package tray 是系统托盘宿主:右键菜单只有「打开面板」与「退出程序」两项。
//
// 设计约束(D14/§13.6):
//   - 托盘是主进程组成部分,经 bootstrap 注入;不自行决定整个 Manager 的退出,
//     退出动作一律回调 Deps.OnExit(唯一退出入口)。
//   - Windows 用 golang.org/x/sys/windows(Go 官方子仓库)调用系统原生 API:
//     Shell_NotifyIcon 图标 + TrackPopupMenu 右键菜单 + MessageBox 系统弹窗。
//   - 其他平台当前只保留接口与降级桩:Start 返回 ErrUnsupported,bootstrap 记日志后
//     继续无头运行;源码中的 linux/darwin 桩注明后续集成点,便于其他开发者接入。
//   - 不依赖任何第三方托盘库,不引入 cgo。
package tray

import "errors"

// ErrUnsupported 表示当前平台没有实现托盘宿主;调用方应降级无头运行,不视为错误退出。
var ErrUnsupported = errors.New("当前平台不支持系统托盘")

// Deps 是托盘运行所需的最小注入面。
//
// GetSummary 与 WebUI 的 GET /api/exit-summary 同源(state.Manager.ExitSummary),
// 两项都为 0 时静默退出,否则弹系统确认框。
// OpenWebUI 返回 error:任何失败由托盘弹系统提示框,托盘自身不退出。
// OnExit 是 Manager 优雅退出的唯一入口,由 bootstrap 提供。
type Deps struct {
	Version    string
	Language   string // zh-hans / zh-hant / en-us,与 WebUI i18n 一致
	GetSummary func() (activeConns, runningChannels int)
	OpenWebUI  func() error
	OnExit     func()
}

// Tray 是已启动的托盘句柄,Quit 移除图标并结束消息循环;可重复调用。
type Tray struct {
	quit func()
}

// Quit 请求托盘退出。幂等,由平台实现保证线程安全。
func (t *Tray) Quit() {
	if t != nil && t.quit != nil {
		t.quit()
	}
}
