//go:build windows

package bootstrap

import (
	"os/exec"
	"syscall"
)

// detach 设置 Windows 子进程属性(ADR-0018):隐藏窗口、独立进程组,
// 父进程(CLI)退出后 Manager 继续运行。os/exec 的公开标准能力,非平台 Hack。
func detach(cmd *exec.Cmd) {
	// CREATE_NO_WINDOW(0x08000000):不弹控制台窗口;
	// 该常量在 x/sys/windows 而非标准库 syscall(ADR-0003 最小依赖),故用文档值。
	const createNoWindow = 0x08000000
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow,
	}
}
