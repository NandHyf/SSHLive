//go:build !windows

package bootstrap

import (
	"os/exec"
	"syscall"
)

// detach 设置 Unix 子进程属性(ADR-0018):新会话(Setsid),
// 父进程(CLI)退出后 Manager 继续运行。
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
