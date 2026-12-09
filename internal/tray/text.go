package tray

import (
	"fmt"
	"strings"
)

// text 是托盘菜单与系统弹窗的文案。退出文案逐字来源于
// internal/web/frontend/src/i18n.tsx 的 exit.title / exit.body / exit.cancel,
// 浏览器错误提示为托盘侧新增(WebUI 无对应文案)。
type text struct {
	openPanel string
	exit      string
	title     string
	body      string
	browseErr string
}

var texts = map[string]text{
	"zh-hans": {
		openPanel: "打开面板",
		exit:      "退出程序",
		title:     "退出程序",
		body:      "退出程序将关闭所有SSH连接\n当前仍有 {conns} 个活跃连接和 {channels} 个通道正在运行\n强行退出将导致所有后台任务与 SSH 会话中断",
		browseErr: "无法打开浏览器: %v",
	},
	"zh-hant": {
		openPanel: "開啟面板",
		exit:      "退出程式",
		title:     "退出程式",
		body:      "退出程式將關閉所有SSH連接\n當前仍有 {conns} 個活躍連接和 {channels} 個通道正在運行\n強行退出將導致所有後台任務與 SSH 會話中斷",
		browseErr: "無法開啟瀏覽器: %v",
	},
	"en-us": {
		openPanel: "Open panel",
		exit:      "Exit",
		title:     "Exit",
		body:      "Exiting will close all SSH connections\nThere are still {conns} active connections and {channels} running channels\nForce-exit will interrupt all background tasks and SSH sessions",
		browseErr: "Failed to open browser: %v",
	},
}

func textFor(lang string) text {
	if t, ok := texts[lang]; ok {
		return t
	}
	return texts["en-us"]
}

// shouldConfirm 对应需求:两项统计都为 0 直接静默退出,否则弹系统确认框。
func shouldConfirm(activeConns, runningChannels int) bool {
	return activeConns > 0 || runningChannels > 0
}

// exitDialog 复用 WebUI exit.body 的模板与占位符填充规则,数字前后保留空格。
func exitDialog(lang string, activeConns, runningChannels int) (title, message string) {
	t := textFor(lang)
	body := strings.ReplaceAll(t.body, "{conns}", fmt.Sprintf(" %d ", activeConns))
	body = strings.ReplaceAll(body, "{channels}", fmt.Sprintf(" %d ", runningChannels))
	return t.title, body
}

func browseError(lang string, err error) string {
	return fmt.Sprintf(textFor(lang).browseErr, err)
}
