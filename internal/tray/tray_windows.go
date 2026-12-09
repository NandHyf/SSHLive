//go:build windows

package tray

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 本文件是 Windows 原生实现,只使用 Go 官方仓库(golang.org/x/sys/windows 与 syscall),
// 不引入第三方托盘库、不引入 cgo。Win32 函数通过 LazyDLL 延迟解析,结构体按 MSDN 布局手写。
var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassEx     = user32.NewProc("RegisterClassExW")
	procCreateWindowEx      = user32.NewProc("CreateWindowExW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procDefWindowProc       = user32.NewProc("DefWindowProcW")
	procGetMessage          = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessage     = user32.NewProc("DispatchMessageW")
	procPostMessage         = user32.NewProc("PostMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procAppendMenu          = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procLoadIcon            = user32.NewProc("LoadIconW")
	procMessageBox          = user32.NewProc("MessageBoxW")
	procShellNotifyIcon     = shell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandle     = kernel32.NewProc("GetModuleHandleW")
)

// Win32 常量(摘自 SDK 头文件,避免引入 C 头文件)。
const (
	nimAdd     = 0
	nimDelete  = 2
	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	wmNull      = 0x0000
	wmDestroy   = 0x0002
	wmClose     = 0x0010
	wmCommand   = 0x0111
	wmRButtonUp = 0x0205
	wmUserTray  = wmUser + 1
	wmUser      = 0x0400

	mfString       = 0x00000000
	tpmRightButton = 0x00000002

	mbOKCancel    = 0x00000001
	mbIconWarning = 0x00000030
	mbDefButton2  = 0x00000100
	idOK          = 1

	idiApplication = 32517
	iconResourceID = 1 // rsrc 从 water.ico 生成的 RT_GROUP_ICON 资源 ID
	menuOpen       = 1
	menuExit       = 2
)

// Win32 结构体布局,字段顺序与 SDK 一致;unsafe.Sizeof 用于填 cbSize。
type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type point struct {
	x int32
	y int32
}

type msg struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       point
	lPrivate uint32 // Win64 MSG 尾部字段,缺失会让 GetMessageW 写越界
}

type notifyIconData struct {
	cbSize           uint32
	hwnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uTimeout         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

// winTray 持有一条专用 GUI 线程上的窗口/图标/菜单句柄。
type winTray struct {
	deps     Deps
	text     text
	hwnd     atomic.Uintptr
	menu     uintptr
	quitOnce sync.Once
}

// 回调必须保留在包级变量,避免被 GC 回收(Go 回调指针由 runtime 管理)。
var wndProcCallback = windows.NewCallback(dispatchWndProc)

// Start 在独立的、锁定到 OS 线程的 goroutine 中创建隐藏窗口并运行消息循环。
// 初始化完成后才返回;失败时返回错误,调用方应降级无头运行。
func Start(d Deps) (*Tray, error) {
	s := &winTray{deps: d, text: textFor(d.Language)}
	activeTray.Store(s)
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := s.init(); err != nil {
			ready <- err
			return
		}
		ready <- nil
		s.loop()
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return &Tray{quit: s.quit}, nil
}

func (s *winTray) init() error {
	hInst, _, _ := procGetModuleHandle.Call(0)
	className, err := windows.UTF16PtrFromString("sshlive-tray-window-class")
	if err != nil {
		return err
	}
	windowName, err := windows.UTF16PtrFromString("sshlive-tray-window")
	if err != nil {
		return err
	}
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   wndProcCallback,
		hInstance:     hInst,
		lpszClassName: className,
	}
	// LazyProc.Call 的 error 总是非 nil(来自 GetLastError),必须以主返回值判定成功。
	if atom, _, e := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 {
		return apiErr("RegisterClassExW", e, windows.ERROR_INVALID_HANDLE)
	}
	hwnd, _, e := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowName)), 0, 0, 0, 0, 0, 0, 0, hInst, 0)
	if hwnd == 0 {
		return apiErr("CreateWindowExW", e, windows.ERROR_INVALID_HANDLE)
	}
	s.hwnd.Store(hwnd)

	menu, _, e := procCreatePopupMenu.Call()
	if menu == 0 {
		procDestroyWindow.Call(hwnd)
		return apiErr("CreatePopupMenu", e, windows.ERROR_NOT_ENOUGH_MEMORY)
	}
	s.menu = menu
	for _, item := range []struct {
		id    uintptr
		label string
	}{
		{menuOpen, s.text.openPanel},
		{menuExit, s.text.exit},
	} {
		label, err := windows.UTF16PtrFromString(item.label)
		if err != nil {
			procDestroyWindow.Call(hwnd)
			return err
		}
		procAppendMenu.Call(menu, mfString, item.id, uintptr(unsafe.Pointer(label)))
	}
	return s.addIcon()
}

func (s *winTray) addIcon() error {
	tip := windows.StringToUTF16("sshlive " + s.deps.Version)
	nid := notifyIconData{
		cbSize:           uint32(unsafe.Sizeof(notifyIconData{})),
		hwnd:             s.hwnd.Load(),
		uID:              1,
		uFlags:           nifMessage | nifIcon | nifTip,
		uCallbackMessage: wmUserTray,
	}
	copy(nid.szTip[:], tip)
	// 优先加载内嵌 water.ico(由 cmd/sshlive/rsrc_windows_amd64.syso 链接进 exe);
	// 加载失败(如非 Windows 构建或资源被移除)时回退到系统默认应用图标。
	hInst, _, _ := procGetModuleHandle.Call(0)
	if icon, _, _ := procLoadIcon.Call(hInst, iconResourceID); icon != 0 {
		nid.hIcon = icon
	} else {
		nid.hIcon, _, _ = procLoadIcon.Call(0, idiApplication)
	}
	if r, _, e := procShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&nid))); r == 0 {
		return apiErr("Shell_NotifyIconW(NIM_ADD)", e, windows.ERROR_INVALID_HANDLE)
	}
	return nil
}

// apiErr 把 Win32 失败的 GetLastError 包装成带调用点上下文的错误。
func apiErr(name string, lastErr error, fallback windows.Errno) error {
	if lastErr != nil {
		return fmt.Errorf("%s: %w", name, lastErr)
	}
	return fmt.Errorf("%s: %w", name, fallback)
}

func (s *winTray) removeIcon() {
	nid := notifyIconData{
		cbSize: uint32(unsafe.Sizeof(notifyIconData{})),
		hwnd:   s.hwnd.Load(),
		uID:    1,
	}
	procShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}

func (s *winTray) loop() {
	var m msg
	for {
		r, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if r == 0 || r == ^uintptr(0) {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (s *winTray) quit() {
	s.quitOnce.Do(func() {
		if hwnd := s.hwnd.Load(); hwnd != 0 {
			procPostMessage.Call(hwnd, wmClose, 0, 0)
		}
	})
}

func dispatchWndProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	s := currentTray()
	if s == nil {
		return 0
	}
	switch message {
	case wmCommand:
		// 同步处理:MessageBox 必须属于创建窗口的 GUI 线程,避免跨线程 owner。
		switch wParam & 0xffff {
		case menuOpen:
			s.openPanel()
		case menuExit:
			s.exitProgram()
		}
		return 0
	case wmUserTray:
		if lParam == wmRButtonUp {
			s.showMenu()
		}
		return 0
	case wmRButtonUp:
		s.showMenu()
		return 0
	case wmClose:
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		s.removeIcon()
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProc.Call(hwnd, uintptr(message), wParam, lParam)
	return r
}

// currentTray 让 WndProc 找到所属实例;本进程只启动一个托盘(单实例 Manager)。
var activeTray atomic.Pointer[winTray]

func currentTray() *winTray { return activeTray.Load() }

func (s *winTray) showMenu() {
	hwnd := s.hwnd.Load()
	procSetForegroundWindow.Call(hwnd)
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procTrackPopupMenu.Call(s.menu, tpmRightButton, uintptr(uint32(pt.x)),
		uintptr(uint32(pt.y)), 0, hwnd, 0)
	// TrackPopupMenu 后必须投一个空消息,否则菜单在失焦时不会消失。
	procPostMessage.Call(hwnd, wmNull, 0, 0)
}

func (s *winTray) openPanel() {
	if s.deps.OpenWebUI == nil {
		return
	}
	if err := s.deps.OpenWebUI(); err != nil {
		s.messageBox("sshlive", browseError(s.textLabel(), err))
	}
}

func (s *winTray) exitProgram() {
	if s.deps.GetSummary == nil || s.deps.OnExit == nil {
		return
	}
	active, channels := s.deps.GetSummary()
	if !shouldConfirm(active, channels) {
		s.deps.OnExit()
		return
	}
	title, body := exitDialog(s.textLabel(), active, channels)
	if s.messageBox(title, body) == idOK {
		s.deps.OnExit()
	}
}

func (s *winTray) messageBox(title, body string) uintptr {
	t, err := windows.UTF16PtrFromString(title)
	if err != nil {
		return 0
	}
	b, err := windows.UTF16PtrFromString(body)
	if err != nil {
		return 0
	}
	r, _, _ := procMessageBox.Call(s.hwnd.Load(), uintptr(unsafe.Pointer(b)),
		uintptr(unsafe.Pointer(t)), mbOKCancel|mbIconWarning|mbDefButton2)
	return r
}

// textLabel 返回当前语言标签,供文案函数复用。
func (s *winTray) textLabel() string {
	return s.deps.Language
}
