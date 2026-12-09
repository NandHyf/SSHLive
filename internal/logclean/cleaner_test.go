package logclean

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sshlive/internal/config"
	"sshlive/internal/events"
	"sshlive/internal/logging"
	"sshlive/internal/notify"
)

// countSummary 只数测试数据行,排除 Check 自身写入的应用事件日志。
func countSummary(t *testing.T, s *logging.Store, summary string) int {
	t.Helper()
	recs, err := s.Query(logging.Query{Limit: 10000})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	n := 0
	for _, rec := range recs {
		if rec.Summary == summary {
			n++
		}
	}
	return n
}

func appendAt(t *testing.T, s *logging.Store, ts int64, summary string) {
	t.Helper()
	if _, err := s.Append(logging.Record{
		TS: ts, Source: logging.SourceBackend, Category: logging.CategoryApp,
		Level: logging.LevelInfo, EventType: "cleanup_test", Summary: summary,
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
}

func TestCheckRespectsSentinelAndRetention(t *testing.T) {
	dir := t.TempDir()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	bus := events.New()
	cfg := config.Default()
	cleaner := New(logging.NewSink(store, bus, nil), func() config.Config { return *cfg }, time.Hour, nil)

	now := time.Now()
	appendAt(t, store, now.AddDate(0, 0, -100).UnixMilli(), "old")
	appendAt(t, store, now.AddDate(0, 0, -1).UnixMilli(), "fresh")

	cfg.LogRetentionDays = -1 // 永不清除
	cleaner.Check()
	st, _ := store.Stats()
	if st.Count != 2 {
		t.Fatalf("-1 时不应删除: count=%d", st.Count)
	}

	cfg.LogRetentionDays = 90
	cleaner.Check()
	st, _ = store.Stats()
	if st.Count != 2 { // 删 1 条旧日志 + 写 1 条审计日志 = 仍为 2
		t.Fatalf("清理后条数不符: %+v", st)
	}
	if st.LastDeleted != 1 {
		t.Fatalf("应记录删除 1 条: %+v", st)
	}
	recs, _ := store.Query(logging.Query{})
	foundFresh := false
	for _, rec := range recs {
		if rec.Summary == "fresh" {
			foundFresh = true
		}
		if rec.Summary == "old" {
			t.Fatal("超期日志应被删除")
		}
	}
	if !foundFresh {
		t.Fatal("保留期内日志应保留")
	}
}

// ADR-0074/0075:两个维度是 OR——天数哨兵 -1 且体积已确认(LogSizeTrimNoticeShown=true)时,
// 体积规则仍应执行;两个哨兵都禁用时完全不清理。
func TestCheckRunsSizeRuleWhenDaysDisabled(t *testing.T) {
	dir := t.TempDir()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	cfg := config.Default()
	cfg.LogRetentionDays = -1
	cfg.LogSizeLimitMiB = 1
	cfg.LogSizeKeepRatio = 0
	cfg.LogSizeTrimNoticeShown = true // 已确认,才验证 OR 语义
	cleaner := New(logging.NewSink(store, events.New(), nil), func() config.Config { return *cfg }, time.Hour, nil)

	bulk := strings.Repeat("x", 8192)
	now := time.Now().UnixMilli()
	for i := 0; i < 200; i++ {
		if _, err := store.Append(logging.Record{
			TS: now - int64(i), Source: logging.SourceBackend, Category: logging.CategoryApp,
			Level: logging.LevelInfo, EventType: "trim_test", Summary: "bulk", Raw: bulk,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	before, _ := store.Stats()
	if before.PhysicalBytes <= 1024*1024 {
		t.Fatalf("测试数据应超过 1 MiB: physical=%d", before.PhysicalBytes)
	}

	cleaner.Check()
	if afterBulk := countSummary(t, store, "bulk"); afterBulk >= 200 {
		t.Fatalf("天数禁用时体积规则仍应削减: bulk=%d", afterBulk)
	}

	// 两个哨兵都 -1:再塞一批数据后 Check 不应删任何行。
	cfg.LogSizeLimitMiB = -1
	for i := 0; i < 200; i++ {
		if _, err := store.Append(logging.Record{
			TS: now - int64(i), Source: logging.SourceBackend, Category: logging.CategoryApp,
			Level: logging.LevelInfo, EventType: "trim_test", Summary: "bulk2", Raw: bulk,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	paused, _ := store.Stats()
	cleaner.Check()
	afterPaused, _ := store.Stats()
	if afterPaused.Count < paused.Count {
		t.Fatalf("两个维度都禁用时不应清理: before=%d after=%d", paused.Count, afterPaused.Count)
	}
}

// ADR-0075/TRIM-GATE:未确认时体积规则只告警不裁剪;确认后才允许自动削减。
func TestCheckGatesSizeTrimUntilConfirmed(t *testing.T) {
	dir := t.TempDir()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	cfg := config.Default()
	cfg.LogRetentionDays = -1
	cfg.LogSizeLimitMiB = 1
	cfg.LogSizeKeepRatio = 0
	cfg.LogSizeTrimNoticeShown = false
	var notices atomic.Int64
	cleaner := New(logging.NewSink(store, events.New(), nil), func() config.Config { return *cfg },
		time.Hour, func(string, notify.Level, string, map[string]string) { notices.Add(1) })

	bulk := strings.Repeat("x", 8192)
	now := time.Now().UnixMilli()
	for i := 0; i < 200; i++ {
		if _, err := store.Append(logging.Record{
			TS: now - int64(i), Source: logging.SourceBackend, Category: logging.CategoryApp,
			Level: logging.LevelInfo, EventType: "gate_test", Summary: "bulk", Raw: bulk,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	before, _ := store.Stats()
	if before.PhysicalBytes <= 1024*1024 {
		t.Fatalf("测试数据应超过 1 MiB: physical=%d", before.PhysicalBytes)
	}

	cleaner.Check()
	if pendingBulk := countSummary(t, store, "bulk"); pendingBulk != 200 {
		t.Fatalf("未确认时不应裁剪: bulk=%d", pendingBulk)
	}
	if notices.Load() != 1 {
		t.Fatalf("应只发一次待确认通知, 得 %d", notices.Load())
	}

	cfg.LogSizeTrimNoticeShown = true
	cleaner.Check()
	if trimmedBulk := countSummary(t, store, "bulk"); trimmedBulk >= 200 {
		t.Fatalf("确认后应裁剪: bulk=%d", trimmedBulk)
	}
}

func TestStartStopAndStartCatchUp(t *testing.T) {
	dir := t.TempDir()
	store, err := logging.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	cfg := config.Default()
	appendAt(t, store, time.Now().AddDate(0, 0, -100).UnixMilli(), "old")
	var calls atomic.Int64
	cleaner := New(logging.NewSink(store, nil, nil), func() config.Config {
		calls.Add(1)
		return *cfg
	}, time.Hour, nil)
	cleaner.Start()
	// 启动补跑是异步的,轮询等待其完成
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && calls.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("Start 应立即补跑一次 Check")
	}
	cleaner.Stop() // 不应阻塞
	st, _ := store.Stats()
	if st.LastDeleted != 1 {
		t.Fatalf("启动补跑应删除超期日志: %+v", st)
	}
}
