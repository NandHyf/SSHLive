// Package notify 实现 ADR-0051 的应用级通知源:容量 3、按级别优先级排序、
// 同 key 去重、peek 快照语义(不消费)。设备状态变化不经过本包。
package notify

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// Level 是通知级别;优先级 红>橙>绿>蓝(error>warning>success>info)。
type Level string

const (
	Error   Level = "error"   // 红 #eb3b5a
	Warning Level = "warning" // 橙 #fd9644
	Success Level = "success" // 绿 #7bed9f
	Info    Level = "info"    // 蓝 #00ACEE
)

// Notice 是一条应用级通知。
type Notice struct {
	Code    string            `json:"code"`
	Level   string            `json:"level"`
	Summary string            `json:"summary"`        // 文案回落(前端找不到 toast.<code> 时使用)
	Since   string            `json:"since"`          // RFC3339;生成时刻
	Args    map[string]string `json:"args,omitempty"` // ADR-0059:i18n 插值参数
}

var priority = map[Level]int{Error: 3, Warning: 2, Success: 1, Info: 0}

// Snapshot 是 peek 返回的载荷形态(API 与 SSE 共用)。
type Snapshot struct {
	Notices []Notice `json:"notices"`
	Unread  int      `json:"unread"`
}

// Manager 是并发安全的通知源。
type Manager struct {
	mu      sync.Mutex
	queue   []Notice // 最多 3 条,按优先级降序(同级按加入顺序)
	unread  int      // 本批未读总数(含被容量淘汰的条目)
	lastKey map[string]struct{}
}

// New 创建空通知源。
func New() *Manager { return &Manager{lastKey: map[string]struct{}{}} }

// Publish 发布一条通知。同 key 重复发布不重复计数;超出容量的低优先级条目
// 只增加 unread,不进队列。Since 为空时取当前时间。
// args 可选(ADR-0059),用于前端按 toast.<code> 做三语言插值;旧调用无需修改。
func (m *Manager) Publish(code string, level Level, summary string, since time.Time, args ...map[string]string) {
	if since.IsZero() {
		since = time.Now()
	}
	var extra map[string]string
	if len(args) > 0 {
		extra = args[0]
	}
	key := code + "\x00" + string(level) + "\x00" + summary + "\x00" + fmt.Sprint(extra)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.lastKey[key]; ok {
		return
	}
	m.lastKey[key] = struct{}{}
	m.unread++
	n := Notice{Code: code, Level: string(level), Summary: summary, Since: since.Format(time.RFC3339), Args: extra}
	if len(m.queue) < capQueue {
		m.queue = append(m.queue, n)
		sort.SliceStable(m.queue, func(i, j int) bool {
			return priority[Level(m.queue[i].Level)] > priority[Level(m.queue[j].Level)]
		})
		return
	}
	// 容量满:仅当新条目优先级高于队尾时替换队尾,否则只计 unread。
	last := m.queue[len(m.queue)-1]
	if priority[level] > priority[Level(last.Level)] {
		m.queue[len(m.queue)-1] = n
		sort.SliceStable(m.queue, func(i, j int) bool {
			return priority[Level(m.queue[i].Level)] > priority[Level(m.queue[j].Level)]
		})
	}
}

// ResetBatch 在当前没有待读条目时重置未读计数(供生产方在批次结束时调用)。
// CLI 侧不调用——后端 peek 不消费,批次边界由 Publish 方控制。
func (m *Manager) ResetBatch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) == 0 {
		m.unread = 0
		m.lastKey = map[string]struct{}{}
	}
}

// Snapshot 返回通知队列副本与本批未读总数;只读,不消费。
func (m *Manager) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Notice, len(m.queue))
	copy(out, m.queue)
	return Snapshot{Notices: out, Unread: m.unread}
}

const capQueue = 3
