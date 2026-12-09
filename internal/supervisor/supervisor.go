// Package supervisor 实现 req §13.2 的 Supervisor:按注册顺序启动内部组件、
// 失败时逆序回滚、关停时逆序停止。业务组件不得自行决定整个 Manager 的退出——
// 退出决策在 bootstrap(组合根),经 Supervisor 统一执行关停。
package supervisor

import (
	"fmt"
	"sort"
	"sync"
)

// Component 是有独立生命周期的组件(有 Start/Stop;纯被动对象不注册)。
type Component struct {
	Name  string
	Start func() error
	Stop  func() error // 关停尽力而为;错误仅记录不阻断后续组件关停
}

// Supervisor 顺序编排组件;并发安全。
type Supervisor struct {
	mu    sync.Mutex
	comps []Component
	// started 是按启动顺序的已启动组件(关停时逆序弹出)。
	started []Component
	state   map[string]string // 组件名 → stopped/running/error:<msg>
}

func New() *Supervisor {
	return &Supervisor{state: map[string]string{}}
}

// Register 注册组件(调用方按依赖顺序注册)。
func (s *Supervisor) Register(c Component) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comps = append(s.comps, c)
	s.state[c.Name] = "stopped"
}

// StartAll 顺序启动全部组件;任一失败 → 逆序回滚已启动组件并返回错误。
// 理想设计:组件回调在锁外执行,便于回调中查询 Supervisor 状态。
// 实际实现:全程持 s.mu,Start/Stop 回调在锁内执行,回调中不得再取 Supervisor 锁。
func (s *Supervisor) StartAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.comps {
		if err := c.Start(); err != nil {
			s.state[c.Name] = "error:" + err.Error()
			s.rollbackLocked()
			return fmt.Errorf("组件 %s 启动失败: %w", c.Name, err)
		}
		s.started = append(s.started, c)
		s.state[c.Name] = "running"
	}
	return nil
}

// rollbackLocked 逆序回滚(调用方持有锁;StartAll 的失败路径)。
func (s *Supervisor) rollbackLocked() {
	for i := len(s.started) - 1; i >= 0; i-- {
		c := s.started[i]
		if c.Stop != nil {
			_ = c.Stop()
		}
		s.state[c.Name] = "stopped"
	}
	s.started = nil
}

// StopAll 逆序关停全部已启动组件;错误不阻断(关停尽力而为),返回首个错误供日志。
// 锁范围同 StartAll(全程持 s.mu,Stop 回调在锁内执行)。
func (s *Supervisor) StopAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for i := len(s.started) - 1; i >= 0; i-- {
		c := s.started[i]
		if c.Stop != nil {
			if err := c.Stop(); err != nil && firstErr == nil {
				firstErr = err
				s.state[c.Name] = "error:" + err.Error()
				continue
			}
		}
		s.state[c.Name] = "stopped"
	}
	s.started = nil
	return firstErr
}

// Status 返回组件状态副本(键按名字排序稳定输出)。
func (s *Supervisor) Status() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.state))
	for k, v := range s.state {
		out[k] = v
	}
	return out
}

// StatusNames 返回按名字排序的组件名(-p 面板等稳定输出用)。
func (s *Supervisor) StatusNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.state))
	for k := range s.state {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
