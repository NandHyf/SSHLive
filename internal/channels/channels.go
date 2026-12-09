// Package channels 定义「逻辑转发任务」(Channel)——req §2.4a(D3):
// Channel 是 sshlive 管理的逻辑转发任务,不等同于 SSH Protocol Channel;
// Slot 是其占用的容量位置(每连接 5 槽),SlotIdx 即槽位号。
// 本包只做类型与簿记定义;槽位分配与进程管理在 internal/connections。
package channels

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Channel 状态:已挂到连接但尚未健康 / 连接健康后运行。
// (异常终止/已停止是设备级状态,通道在其所属连接死亡或释放时直接移除,D16。)
type State string

const (
	StateLaunching State = "launching"
	StateRunning   State = "running"
)

// Task 是 agent 上报的任务三元组(补充内容/D1.6:可选可空,默认完全信任不检查)。
type Task struct {
	AgentName string `json:"agent_name"`
	TaskName  string `json:"task_name"`
	SessionID string `json:"session_id"`
}

// Known 报告任务是否带元数据(v0.3.5 老 agent 上报为空)。
func (t Task) Known() bool {
	return t.AgentName != "" || t.TaskName != "" || t.SessionID != ""
}

// Label 渲染任务行文案:三段用「 · 」连接;全空显示 "Unknown task (not reported)" 占位
// 并照常计入任务数(D4 定案)。文案为英文原文,前端按 i18n 词表渲染译文。
func (t Task) Label() string {
	var parts []string
	for _, s := range []string{t.AgentName, t.TaskName, t.SessionID} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return "Unknown task (not reported)"
	}
	return strings.Join(parts, " · ")
}

// Channel 是一条逻辑转发任务的完整记录。
type Channel struct {
	ID        int64     `json:"id"`
	DeviceKey string    `json:"device_key"` // 目标设备 "host:port"(sshd 端点)
	ConnID    string    `json:"conn_id"`    // 所属连接 "host:port#序号"
	SlotIdx   int       `json:"slot_idx"`   // 0..4(容量位置)
	LocalPort int       `json:"local_port"` // 本地转发监听端口(agent 连这里)
	Task      Task      `json:"task"`
	State     State     `json:"state"`
	Since     time.Time `json:"since"` // 登记时刻
}

var idCounter atomic.Int64

// NextID 全局自增通道 ID(单 Manager 进程内唯一)。
func NextID() int64 { return idCounter.Add(1) }

// Key 便于日志与 API 引用的通道标识。
func (c Channel) Key() string { return fmt.Sprintf("ch%d@%s#%d", c.ID, c.ConnID, c.SlotIdx) }
