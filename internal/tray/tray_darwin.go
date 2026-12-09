//go:build darwin

package tray

// macOS 平台桩:Start 返回 ErrUnsupported,调用方降级无头运行。
//
// 理想设计:预留托盘接口,后续按下列集成点接入(无需改动调用方)。
// 实际实现:仅有平台桩,未注册状态栏图标。
//
// 后续集成点:NSStatusBar/NSStatusItem(AppKit)可经 cgo 的 Objective-C 绑定,
// 或经纯 Go FFI 调用 ObjC runtime;菜单文案复用 text.go,退出只回调 Deps.OnExit。
// 实现时在本文件提供 Start 并返回 Tray{quit: ...} 即可,无需改动调用方。
func Start(d Deps) (*Tray, error) {
	return nil, ErrUnsupported
}
