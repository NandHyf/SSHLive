//go:build windows

package auth

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procGetStdHandle   = kernel32.NewProc("GetStdHandle")
	procGetConsoleMode = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
)

// ReadPassword 从终端读一行密码并关闭回显(标准库 syscall;ADR-0003/0027)。
func ReadPassword(prompt string) (string, error) {
	fmt.Print(prompt)
	const enableEcho = 0x0004
	stdinHandle := ^uintptr(9) // STD_INPUT_HANDLE = (DWORD)-10,符号扩展到指针宽度
	handle, _, _ := procGetStdHandle.Call(stdinHandle)
	var mode uint32
	if r, _, err := procGetConsoleMode.Call(handle, uintptr(unsafe.Pointer(&mode))); r == 0 {
		return "", fmt.Errorf("读取控制台模式: %w", err)
	}
	if r, _, err := procSetConsoleMode.Call(handle, uintptr(mode&^uint32(enableEcho))); r == 0 {
		return "", fmt.Errorf("关闭回显: %w", err)
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	_, _, _ = procSetConsoleMode.Call(handle, uintptr(mode)) // 恢复回显
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
