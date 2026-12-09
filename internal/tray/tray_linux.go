//go:build linux

package tray

// Linux 平台桩:Start 返回 ErrUnsupported,bootstrap 记日志后继续无头运行。
//
// 理想设计:预留托盘接口,后续按下列集成点接入(无需改动 bootstrap 与 tray.Deps)。
// 实际实现:仅有平台桩,未注册任何托盘图标。
//
// 后续集成点(供其他开发者接入,无需改动 bootstrap 与 tray.Deps):
//  1. 现代桌面走 Status Notifier Item:在 D-Bus 会话总线上注册
//     org.freedesktop.StatusNotifierWatcher/StatusNotifierItem,提供
//     RegisterStatusNotifierItem、ContextMenu 等接口;纯 Go 可用
//     github.com/godbus/dbus/v5(非本项目的必备依赖,按届时 ADR 决策引入)。
//  2. 老式 XEmbed 托盘需 X11 协议交互;AppIndicator3 方案依赖 GTK C 库(需 cgo)。
//  3. 实现时新增本文件同包的 Start,构造 Tray{quit: ...} 并返回即可;
//     菜单文案复用 text.go,退出判定复用 shouldConfirm/exitDialog,
//     仍只回调 Deps.OnExit,不自行决定 Manager 退出。
//  4. 原生 GNOME 不显示 SNI 图标,需要 AppIndicator 扩展或 snixembed 兼容层,
//     属桌面生态限制,集成时应记录到文档。
func Start(d Deps) (*Tray, error) {
	return nil, ErrUnsupported
}
