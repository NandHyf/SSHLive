// Package hostdisc 实现运行时主机重发现(ADR-0053):注册进 Supervisor 的独立周期组件。
// 自有 ticker 与配置周期,不挂 scheduler、不读心跳事件;与探活/空闲解耦,照 logclean 先例。
// 只读 .ssh/:对比 known_hosts/config 的 mtime+size,变化才重跑发现,绝不写回。
package hostdisc

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"sshlive/internal/hosts"
)

// Discoverer 与 hosts.Discover 同签名;测试可注入假发现函数。
type Discoverer func(sshDir string) (*hosts.Result, error)

// fileSig 是单文件的变化签名。文件不存在也是合法状态(首次创建/被删除都算变化)。
type fileSig struct {
	modTime int64
	size    int64
	exists  bool
}

type signature struct {
	knownHosts fileSig
	config     fileSig
}

func statSig(path string) fileSig {
	fi, err := os.Stat(path)
	if err != nil {
		return fileSig{exists: false}
	}
	return fileSig{modTime: fi.ModTime().UnixNano(), size: fi.Size(), exists: true}
}

// Component 是运行时重发现执行器。构造时记录当前签名作为基线,
// 启动后每 interval 比较一次;签名不变即空操作。
type Component struct {
	sshDir   string
	interval time.Duration
	discover Discoverer
	onChange func([]hosts.Device)
	onError  func(error)

	mu       sync.Mutex
	sig      signature
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	started  atomic.Bool
}

// New 构造组件并采集启动基线。discover 不得为 nil;onChange/onError 可为 nil。
// interval <=0 时回落 30s(调用方 0=禁用时不应构造/注册本组件)。
func New(sshDir string, interval time.Duration, discover Discoverer,
	onChange func([]hosts.Device), onError func(error)) *Component {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	c := &Component{
		sshDir: sshDir, interval: interval, discover: discover,
		onChange: onChange, onError: onError,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	c.sig = c.currentSig()
	return c
}

// Start 启动 goroutine;首帧不立即发现(启动期已由 bootstrap 发现过),等第一次 tick。
func (c *Component) Start() {
	c.started.Store(true)
	go c.loop()
}

// Stop 停止并等待 goroutine 退出;幂等,未 Start 时不等待。
func (c *Component) Stop() {
	c.stopOnce.Do(func() { close(c.stop) })
	if c.started.Load() {
		<-c.done
	}
}

func (c *Component) loop() {
	defer close(c.done)
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			c.Check()
		}
	}
}

// currentSig 采集两个发现源文件的当前签名(只读)。
func (c *Component) currentSig() signature {
	return signature{
		knownHosts: statSig(filepath.Join(c.sshDir, "known_hosts")),
		config:     statSig(filepath.Join(c.sshDir, "config")),
	}
}

// Check 执行一次变化检测:签名不变返回 false;变化则重跑发现并回调。
// 发现失败时回滚签名,使下一 tick 可重试;旧发现集由调用方保留,本组件不清空。
func (c *Component) Check() bool {
	if c.discover == nil {
		return false
	}
	cur := c.currentSig()
	c.mu.Lock()
	if cur == c.sig {
		c.mu.Unlock()
		return false
	}
	prev := c.sig
	c.sig = cur
	c.mu.Unlock()

	res, err := c.discover(c.sshDir)
	if err != nil {
		c.mu.Lock()
		if c.sig == cur { // 期间没有其它 Check 推进基线才回滚
			c.sig = prev
		}
		c.mu.Unlock()
		if c.onError != nil {
			c.onError(err)
		}
		return false
	}
	if c.onChange != nil {
		c.onChange(res.Devices)
	}
	return true
}
