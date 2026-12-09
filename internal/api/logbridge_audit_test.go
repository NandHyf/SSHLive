package api

import (
	"testing"
	"time"

	"sshlive/internal/events"
	"sshlive/internal/logging"
	"sshlive/internal/redact"
)

// ADR-0054:EmitRecord 把审计记录写入 logs.db 并经 log_appended 广播,
// 总线信封携带 deviceKey(SSE log-append 的关联键),应用事件用空串。
func TestEmitRecordAudit(t *testing.T) {
	store, err := logging.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	bus := events.New()
	sink := logging.NewSink(store, bus, nil)
	sub := bus.Subscribe(8)
	defer sub.Unsubscribe()

	secrets := []string{"sk-123"}
	args := map[string]any{
		"argv":      redact.Args([]string{"echo", "token=sk-123"}, secrets),
		"exit_code": 0,
	}
	EmitRecord(sink, "10.0.0.7:7003", logging.Record{
		Source: logging.SourceBackend, Category: logging.CategoryApp,
		Level: logging.LevelInfo, EventType: "command_executed",
		Addr: "10.0.0.7:7003", Summary: "Command executed", Args: args,
	})

	rows, err := store.Query(logging.Query{Category: logging.CategoryApp, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Fatalf("审计记录应落库: rows=%d err=%v", len(rows), err)
	}
	got := rows[0]
	if got.EventType != "command_executed" || got.Addr != "10.0.0.7:7003" {
		t.Fatalf("字段不符: %+v", got)
	}
	argv, ok := got.Args["argv"].([]any)
	if !ok || len(argv) != 2 || argv[1] != "token=***" {
		t.Fatalf("落库 argv 未脱敏: %v", got.Args["argv"])
	}

	select {
	case ev := <-sub.C():
		if ev.Type != events.TypeLogAppended || ev.DeviceKey != "10.0.0.7:7003" {
			t.Fatalf("广播信封不符: type=%s key=%s", ev.Type, ev.DeviceKey)
		}
	case <-time.After(time.Second):
		t.Fatal("未收到 log_appended 广播")
	}
}
