package logging

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func appendAt(t *testing.T, s *Store, ts int64, summary string) {
	t.Helper()
	if _, err := s.Append(Record{
		TS: ts, Source: SourceBackend, Category: CategoryApp,
		Level: LevelInfo, EventType: "cleanup_test", Summary: summary,
	}); err != nil {
		t.Fatalf("Append(%s): %v", summary, err)
	}
}

func TestStatsAndCleanupByRetention(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now()
	old := now.Add(-100 * 24 * time.Hour).UnixMilli()
	fresh := now.Add(-time.Hour).UnixMilli()
	appendAt(t, s, old, "old-1")
	appendAt(t, s, old, "old-2")
	appendAt(t, s, fresh, "fresh")

	before, err := s.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if before.Count != 3 || before.OldestTS != old || before.NewestTS != fresh {
		t.Fatalf("初始统计不符: %+v", before)
	}
	if before.DBBytes <= 0 {
		t.Fatalf("逻辑大小应 > 0: %+v", before)
	}

	cutoff := now.Add(-90 * 24 * time.Hour).UnixMilli()
	deleted, err := s.Cleanup(cutoff, now)
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("应删 2 条超期日志, 得 %d", deleted)
	}
	after, err := s.Stats()
	if err != nil {
		t.Fatalf("Stats after: %v", err)
	}
	if after.Count != 1 || after.LastDeleted != 2 || after.LastCleanupAt != now.UnixMilli() {
		t.Fatalf("清理后统计不符: %+v", after)
	}
	if after.DBBytes <= 0 {
		t.Fatalf("逻辑大小应 > 0: %+v", after)
	}
	recs, _ := s.Query(Query{})
	if len(recs) != 1 || recs[0].Summary != "fresh" {
		t.Fatalf("保留期内的日志不应删除: %+v", recs)
	}
}

// 批量数据下 VACUUM 才体现收缩:3 条小日志共处一页时不释放整页属正常。
func TestVacuumShrinksAfterBulkDelete(t *testing.T) {
	s, _ := openTemp(t)
	bulk := ""
	for i := 0; i < 512; i++ {
		bulk += "x"
	}
	now := time.Now().UnixMilli()
	for i := 0; i < 200; i++ {
		if _, err := s.Append(Record{
			TS: now - int64(i), Source: SourceBackend, Category: CategoryApp,
			Level: LevelInfo, EventType: "bulk", Summary: "bulk", Raw: bulk,
		}); err != nil {
			t.Fatalf("Append bulk: %v", err)
		}
	}
	before, _ := s.Stats()
	deleted, err := s.Cleanup(0, time.Now())
	if err != nil || deleted != 200 {
		t.Fatalf("批量清空: deleted=%d err=%v", deleted, err)
	}
	after, _ := s.Stats()
	if after.DBBytes >= before.DBBytes {
		t.Fatalf("VACUUM 后逻辑大小应下降: before=%d after=%d", before.DBBytes, after.DBBytes)
	}
}

func TestCleanupAllAndZeroRows(t *testing.T) {
	s, _ := openTemp(t)
	appendAt(t, s, time.Now().UnixMilli(), "only")

	deleted, err := s.Cleanup(0, time.Now())
	if err != nil || deleted != 1 {
		t.Fatalf("手动清空应删 1 条: deleted=%d err=%v", deleted, err)
	}
	st, _ := s.Stats()
	if st.Count != 0 {
		t.Fatalf("清空后 count 应为 0: %+v", st)
	}

	last := st.LastCleanupAt
	deleted, err = s.Cleanup(0, time.Now().Add(time.Hour))
	if err != nil || deleted != 0 {
		t.Fatalf("无行可删应返回 0: deleted=%d err=%v", deleted, err)
	}
	st2, _ := s.Stats()
	if st2.LastCleanupAt != last {
		t.Fatal("删除 0 行时不应改写上次清理时间")
	}
}

// ADR-0074:体积超限时按上限×比例削减,保留最近的日志,物理占用下降。
func TestTrimToSizeKeepsNewest(t *testing.T) {
	s, _ := openTemp(t)
	bulk := strings.Repeat("x", 8192)
	now := time.Now().UnixMilli()
	for i := 0; i < 200; i++ {
		if _, err := s.Append(Record{
			TS: now - int64(200-i), Source: SourceBackend, Category: CategoryApp,
			Level: LevelInfo, EventType: "trim_test", Summary: fmt.Sprintf("rec-%d", i), Raw: bulk,
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	before, _ := s.Stats()
	if before.PhysicalBytes <= mib {
		t.Fatalf("测试数据应超过 1 MiB: physical=%d", before.PhysicalBytes)
	}

	res, err := s.TrimToSize(1, 80, time.Now())
	if err != nil || res.Deleted <= 0 {
		t.Fatalf("削减应删除日志: deleted=%d err=%v", res.Deleted, err)
	}
	after, _ := s.Stats()
	if after.Count >= before.Count {
		t.Fatalf("削减后条数应下降: before=%d after=%d", before.Count, after.Count)
	}
	if after.PhysicalBytes >= before.PhysicalBytes {
		t.Fatalf("VACUUM 后物理占用应下降: before=%d after=%d", before.PhysicalBytes, after.PhysicalBytes)
	}
	recs, _ := s.Query(Query{})
	foundNewest := false
	for _, rec := range recs {
		if rec.Summary == "rec-199" {
			foundNewest = true
		}
	}
	if !foundNewest {
		t.Fatal("最新日志应保留")
	}
}
