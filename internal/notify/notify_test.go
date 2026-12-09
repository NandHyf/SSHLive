package notify

import (
	"testing"
	"time"
)

func TestPublishOrderCapAndPeek(t *testing.T) {
	m := New()
	at := time.Unix(1700000000, 0)
	m.Publish("info", Info, "info", at)
	m.Publish("err", Error, "error", at)
	m.Publish("warn", Warning, "warning", at)
	m.Publish("low", Info, "low", at) // 容量满且优先级低:只计 unread
	snap := m.Snapshot()
	if len(snap.Notices) != capQueue {
		t.Fatalf("queue len=%d want %d", len(snap.Notices), capQueue)
	}
	if snap.Unread != 4 {
		t.Fatalf("unread=%d want 4", snap.Unread)
	}
	if snap.Notices[0].Level != "error" || snap.Notices[1].Level != "warning" || snap.Notices[2].Level != "info" {
		t.Fatalf("priority order wrong: %+v", snap.Notices)
	}
	// peek 不消费
	snap2 := m.Snapshot()
	if len(snap2.Notices) != capQueue || snap2.Unread != 4 {
		t.Fatalf("snapshot consumed state: %d/%d", len(snap2.Notices), snap2.Unread)
	}
}

// ADR-0059:args 进入 Notice 快照,且不同 args 不互相去重。
func TestPublishArgsPreserved(t *testing.T) {
	m := New()
	m.Publish("logs_cleared", Success, "已清除 5 条日志", time.Time{}, map[string]string{"n": "5"})
	snap := m.Snapshot()
	if len(snap.Notices) != 1 || snap.Notices[0].Args["n"] != "5" {
		t.Fatalf("args not preserved: %+v", snap.Notices)
	}
	m.Publish("logs_cleared", Success, "已清除 6 条日志", time.Time{}, map[string]string{"n": "6"})
	if snap := m.Snapshot(); snap.Unread != 2 {
		t.Fatalf("different args should not dedupe: unread=%d", snap.Unread)
	}
}

func TestDedupe(t *testing.T) {
	m := New()
	m.Publish("discover", Warning, "探测不到 .ssh/", time.Time{})
	m.Publish("discover", Warning, "探测不到 .ssh/", time.Time{})
	if snap := m.Snapshot(); snap.Unread != 1 {
		t.Fatalf("dedupe failed: unread=%d", snap.Unread)
	}
}

func TestResetBatch(t *testing.T) {
	m := New()
	m.Publish("a", Info, "a", time.Time{})
	m.ResetBatch() // 队列非空 → 不重置
	if snap := m.Snapshot(); snap.Unread != 1 {
		t.Fatalf("reset with pending queue: unread=%d", snap.Unread)
	}
}
