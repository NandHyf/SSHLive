//go:build linux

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
	if _, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd,
		uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&old)), 0, 0, 0); errno != 0 {
		return "", fmt.Errorf("读取终端模式: %w", errno)
	}
	raw := old
	raw.Lflag &^= syscall.ECHO
	if _, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd,
		uintptr(syscall.TCSETS), uintptr(unsafe.Pointer(&raw)), 0, 0, 0); errno != 0 {
		return "", fmt.Errorf("关闭回显: %w", errno)
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	_, _, _ = syscall.Syscall6(syscall.SYS_IOCTL, fd,
		uintptr(syscall.TCSETS), uintptr(unsafe.Pointer(&old)), 0, 0, 0)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
