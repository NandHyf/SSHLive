//go:build darwin

package auth

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// ReadPassword 从终端读一行密码并关闭回显(标准库 syscall;ADR-0003/0027)。
func ReadPassword(prompt string) (string, error) {
	fmt.Print(prompt)
	fd := os.Stdin.Fd()
	var old syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd,
		uintptr(syscall.TIOCGETA), uintptr(unsafe.Pointer(&old))); errno != 0 {
		return "", fmt.Errorf("读取终端模式: %w", errno)
	}
	raw := old
	raw.Lflag &^= syscall.ECHO
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd,
		uintptr(syscall.TIOCSETA), uintptr(unsafe.Pointer(&raw))); errno != 0 {
		return "", fmt.Errorf("关闭回显: %w", errno)
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd,
		uintptr(syscall.TIOCSETA), uintptr(unsafe.Pointer(&old)))
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
