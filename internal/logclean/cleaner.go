// Package logclean 实现日志自动清理组件(ADR-0031/0074/0075)：按天保留 + 按物理占用削减，
// 后者受确认门禁约束；注册进 Supervisor 的独立生命周期组件。
// 启动即补跑一次,之后按固定间隔检查;Manager 空闲退出时随 Supervisor 正常 Stop。
// ADR-0071 ④/0074:日志写入经 logging.Sink,清理/削减统计与 api.handleLogClear、
// api.handleLogTrim 同源,写侧由 Sink.cleanupMu 串行化(CQ-07)。
package logclean

import (
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"sshlive/internal/config"
	"sshlive/internal/logging"
	"sshlive/internal/notify"
)

// Cleaner 是日志自动清理/削减的执行器;getConfig 返回不可变配置快照
// （含体积上限、保留比例与确认标记）。
// publishNotify 由引导层注入 Server.PublishNotify,让待确认告警回到通知中心(ADR-0075)。
type Cleaner struct {
	sink          *logging.Sink
	getConfig     func() config.Config
	interval      time.Duration
	publishNotify func(code string, level notify.Level, summary string, args map[string]string)
	pendingWarned atomic.Bool // 进程内一次性,避免每小时重复告警

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	started  atomic.Bool
}

// New 构造清理器。interval <= 0 时回落 1 小时;getConfig 是调用方契约(代码未做 nil 校验)。
// publishNotify 由 bootstrap 注入 Server.PublishNotify;nil 仅用于不关心待确认告警的测试。
func New(sink *logging.Sink, getConfig func() config.Config, interval time.Duration,
	publishNotify func(code string, level notify.Level, summary string, args map[string]string)) *Cleaner {
	if interval <= 0 {
		interval = time.Hour
	}
	return &Cleaner{
		sink: sink, getConfig: getConfig, interval: interval, publishNotify: publishNotify,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// Start 启动 goroutine;首次 Check 立即执行(启动补跑)。
func (c *Cleaner) Start() {
	c.started.Store(true)
	go c.loop()
}

// Stop 停止并等待 goroutine 退出;幂等,未 Start 时不等待。
func (c *Cleaner) Stop() {
	c.stopOnce.Do(func() { close(c.stop) })
	if c.started.Load() {
		<-c.done
	}
}

func (c *Cleaner) loop() {
	defer close(c.done)
	c.Check()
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

// Check 评估一次自动清理:按天与按体积两个哨兵独立判定,OR 关系(ADR-0074)。
// 两个都 <1 时为空操作;按天先执行、再判定体积,某条规则失败不阻断另一条。
// ADR-0075:体积哨兵 >=1 但 LogSizeTrimNoticeShown=false 且占用超限时跳过 TrimToSize,
// 只发一次 log_size_trim_pending warning(pendingWarned 进程内抑制);按天分支不受门禁影响。
// 本方法可安全被测试和启动路径直接调用。
func (c *Cleaner) Check() {
	cfg := c.getConfig()
	now := time.Now()

	if cfg.LogRetentionDays >= 1 {
		cutoff := now.AddDate(0, 0, -cfg.LogRetentionDays).UnixMilli()
		res, err := c.sink.Cleanup(cutoff, now)
		if err != nil {
			c.emit(logging.LevelError, "log_cleanup_failed",
				"Auto log cleanup failed: "+err.Error(), map[string]any{"err": err.Error()})
		} else if res.Deleted > 0 {
			// args={n, days, reason:"days"};前端 log.log_auto_cleared 按 reason 分支渲染。
			c.emit(logging.LevelInfo, "log_auto_cleared",
				fmt.Sprintf("Auto-cleared %d log entries (retention %d days)", res.Deleted, cfg.LogRetentionDays),
				map[string]any{"n": res.Deleted, "days": cfg.LogRetentionDays, "reason": "days"})
		}
	}

	if cfg.LogSizeLimitMiB >= 1 {
		if !cfg.LogSizeTrimNoticeShown {
			// ADR-0075:确认门禁在自动触发唯一入口 —— 未确认时只告警,绝不裁剪。
			st, err := c.sink.Stats()
			if err != nil {
				c.emit(logging.LevelError, "log_cleanup_failed",
					"读取日志占用失败: "+err.Error(), map[string]any{"err": err.Error()})
			} else if st.PhysicalBytes > int64(cfg.LogSizeLimitMiB)*1024*1024 &&
				c.pendingWarned.CompareAndSwap(false, true) {
				summary := fmt.Sprintf("日志占用 %.1f MiB 超过上限 %d MiB，尚未削减，请在设置页确认",
					float64(st.PhysicalBytes)/(1024*1024), cfg.LogSizeLimitMiB)
				c.emit(logging.LevelWarning, "log_size_trim_pending", summary, map[string]any{
					"physical_bytes": st.PhysicalBytes, "limit_mib": cfg.LogSizeLimitMiB})
				if c.publishNotify != nil {
					c.publishNotify("log_size_trim_pending", notify.Warning, summary, map[string]string{
						"physical_mib": strconv.FormatFloat(float64(st.PhysicalBytes)/(1024*1024), 'f', 1, 64),
						"limit_mib":    strconv.Itoa(cfg.LogSizeLimitMiB),
					})
				}
			}
		} else {
			res, err := c.sink.TrimToSize(int64(cfg.LogSizeLimitMiB), int64(cfg.LogSizeKeepRatio), now)
			if err != nil {
				c.emit(logging.LevelError, "log_cleanup_failed",
					"Auto log size trim failed: "+err.Error(), map[string]any{"err": err.Error()})
			} else if res.Deleted > 0 {
				// args={n, limit_mib, keep_ratio, reason:"size"},无 days;
				// 与按天事件共用 event_type,前端 i18n 必须按 reason 分支。
				c.emit(logging.LevelInfo, "log_auto_cleared",
					fmt.Sprintf("Auto-trimmed %d log entries (limit %d MiB, keep %d%%)",
						res.Deleted, cfg.LogSizeLimitMiB, cfg.LogSizeKeepRatio),
					map[string]any{"n": res.Deleted, "limit_mib": cfg.LogSizeLimitMiB,
						"keep_ratio": cfg.LogSizeKeepRatio, "reason": "size"})
			}
		}
	}
}

// emit 经 Sink 写一条应用事件日志并广播(与 api.EmitAppLog 同形)。
func (c *Cleaner) emit(level, eventType, summary string, args map[string]any) {
	c.sink.Emit(logging.Record{
		Source: logging.SourceBackend, Category: logging.CategoryApp,
		Level: level, EventType: eventType, Summary: summary, Args: args,
	})
}
