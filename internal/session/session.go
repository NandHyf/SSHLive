// Package session 定义会话级通道身份:设备键(host:port) + 会话 ID。
// 连接池的会话复用索引与 conduit 的结束缓冲共用这一定义,
// 避免两处各自维护 (device_key, session_id) 的语义。
package session

import (
	"strconv"
	"strings"
)

// DeviceKey 生成设备键(与 hosts.Device 的 host:port 一致)。
func DeviceKey(host string, port int) string { return host + ":" + strconv.Itoa(port) }

// Key 是会话级通道归属键:同一 agent 在同一会话对同一设备只对应一条通道。
// task_name 是调用级属性(可能随探测目的变化),不参与键。
type Key struct {
	DeviceKey string
	SessionID string
}

// KeyOf 构造会话键;空/全空白 session 不参与去重与缓冲(兼容老 agent 与环境变量缺失)。
func KeyOf(deviceKey, sessionID string) (Key, bool) {
	if strings.TrimSpace(sessionID) == "" {
		return Key{}, false
	}
	return Key{DeviceKey: deviceKey, SessionID: sessionID}, true
}
