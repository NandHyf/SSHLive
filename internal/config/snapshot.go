// ConfigSnapshot(ADR-0071 ②):配置与别名的不可变快照 + 原子指针替换。
// 读方(含 state.DeviceViews)无锁读取;写方在单一 mutex 内克隆整份配置→改→
// Validate→落盘→原子替换。接受整份克隆的性能代价,换取无并发 fatal(SEC-01)。
package config

import (
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
)

// Snapshot 是一份不可变配置。Config 按值内嵌,发布后任何字段(尤其 map/slice)
// 都不得修改;读方直接用提升字段访问,如 snap.APIToken / snap.HostsAlias。
type Snapshot struct {
	Config
}

// EffectiveBasePath 把 "/" 归一为等价的空前缀(CQ-04),供注入与 cookie 路径复用。
func (s *Snapshot) EffectiveBasePath() string {
	if s == nil || s.BasePath == "/" {
		return ""
	}
	return s.BasePath
}

// Manager 持有当前 Snapshot。Update 是唯一写路径。
type Manager struct {
	mu  sync.Mutex
	cur atomic.Pointer[Snapshot]
	dir string // 为空时只更新内存,不落盘(单测友好)
}

// NewManager 以 cfg 作为初始快照。cfg 会被按值复制,调用方后续修改 cfg 不影响快照。
func NewManager(cfg *Config, dir string) *Manager {
	if cfg == nil {
		cfg = Default()
	}
	m := &Manager{dir: dir}
	snap := &Snapshot{Config: *cfg}
	snap.HostsAlias = maps.Clone(cfg.HostsAlias)
	snap.TrustedHosts = slices.Clone(cfg.TrustedHosts)
	snap.TrustedProxies = slices.Clone(cfg.TrustedProxies)
	m.cur.Store(snap)
	return m
}

// Snapshot 无锁读取当前不可变快照。
func (m *Manager) Snapshot() *Snapshot {
	if m == nil {
		return &Snapshot{Config: *Default()}
	}
	if s := m.cur.Load(); s != nil {
		return s
	}
	return &Snapshot{Config: *Default()}
}

// Update 在单一临界区内克隆整份配置→fn 修改→Validate→落盘→原子替换。
// fn 返回错误、Validate 失败或落盘失败时快照保持不变(调用方可据此回 4xx/5xx)。
func (m *Manager) Update(fn func(*Snapshot) error) error {
	if m == nil {
		return fmt.Errorf("config.Manager 未初始化")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.cur.Load()
	next := &Snapshot{Config: cur.Config}
	// 深拷贝所有会被写路径修改的引用字段,避免污染已发布的旧快照。
	next.HostsAlias = maps.Clone(cur.HostsAlias)
	next.TrustedHosts = slices.Clone(cur.TrustedHosts)
	next.TrustedProxies = slices.Clone(cur.TrustedProxies)
	if fn != nil {
		if err := fn(next); err != nil {
			return err
		}
	}
	// base_path="/" 与空等价(CQ-04),统一在唯一校验入口前归一。
	next.BasePath = normalizeBasePath(next.BasePath)
	if err := next.Validate(); err != nil {
		return err
	}
	if m.dir != "" {
		if err := next.Save(m.dir); err != nil {
			return err
		}
	}
	m.cur.Store(next)
	return nil
}
