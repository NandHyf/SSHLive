// 跨平台外围能力:分离拉起 Manager(ADR-0018)与系统默认浏览器打开 WebUI。
package bootstrap

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
)

// SpawnDetachedManager 拉起分离的 Manager 子进程(-w 冷启动路径,§13.5):
// 子进程以 SSHLIVE_SERVE=1 + SSHLIVE_PORT 环境变量进入 serve 模式;
// exe 为空时取当前可执行文件。
func SpawnDetachedManager(exe string, port int) error {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("定位可执行文件: %w", err)
		}
	}
	cmd := exec.Command(exe, "-webui="+strconv.Itoa(port))
	cmd.Env = append(os.Environ(), "SSHLIVE_SERVE=1", "SSHLIVE_PORT="+strconv.Itoa(port))
	cmd.Stdout = nil // 分离进程无控制台;日志全落 SQLite(D13)
	cmd.Stderr = nil
	detach(cmd)
	return cmd.Start()
}

// OpenBrowser 用系统默认浏览器打开 url(跨平台三分支,无 syscall)。
func OpenBrowser(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
