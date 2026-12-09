package api

import (
	"testing"

	"sshlive/internal/logging"
)

// ADR-0073:聚合端点的 counts 不受 category 影响,items 按 category 过滤,total 为全库数。
func TestLogsViewCountsIgnoreCategory(t *testing.T) {
	h := newHarness(t)
	recs := []logging.Record{
		{Source: logging.SourceBackend, Category: logging.CategoryIdle, Level: logging.LevelInfo, EventType: "test", Summary: "idle-one"},
		{Source: logging.SourceBackend, Category: logging.CategoryFailed, Level: logging.LevelError, EventType: "test", Summary: "failed-one"},
		{Source: logging.SourceBackend, Category: logging.CategoryApp, Level: logging.LevelInfo, EventType: "test", Summary: "app-one"},
	}
	for _, rec := range recs {
		if _, err := h.store.Append(rec); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	_, all := doJSON(t, "GET", h.ts.URL+"/api/logs/view?category=all&limit=10", nil, nil)
	_, failed := doJSON(t, "GET", h.ts.URL+"/api/logs/view?category=failed&limit=10", nil, nil)

	allCounts, _ := all["counts"].(map[string]any)
	failedCounts, _ := failed["counts"].(map[string]any)
	if allCounts == nil || failedCounts == nil {
		t.Fatalf("counts 缺失: all=%v failed=%v", all, failed)
	}
	for _, cat := range []string{logging.CategoryIdle, logging.CategoryFailed, logging.CategoryApp} {
		if allCounts[cat] != float64(1) {
			t.Errorf("全库 %s 计数应为 1, 得 %v", cat, allCounts[cat])
		}
		if failedCounts[cat] != allCounts[cat] {
			t.Errorf("切到 failed 后 %s 计数从 %v 变为 %v", cat, allCounts[cat], failedCounts[cat])
		}
	}
	if all["total"] != float64(3) || failed["total"] != float64(3) {
		t.Errorf("total 应为 3: all=%v failed=%v", all["total"], failed["total"])
	}
	items, _ := failed["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("failed 的 items 应为 1 条, 得 %d", len(items))
	}
}

// ADR-0073:搜索时 counts 按结果重算,且不受 category 影响。
func TestLogsViewCountsWithKeyword(t *testing.T) {
	h := newHarness(t)
	recs := []logging.Record{
		{Source: logging.SourceBackend, Category: logging.CategoryIdle, Level: logging.LevelInfo, EventType: "test", Summary: "needle-idle"},
		{Source: logging.SourceBackend, Category: logging.CategoryFailed, Level: logging.LevelError, EventType: "test", Summary: "needle-failed"},
		{Source: logging.SourceBackend, Category: logging.CategoryApp, Level: logging.LevelInfo, EventType: "test", Summary: "haystack-app"},
	}
	for _, rec := range recs {
		if _, err := h.store.Append(rec); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	_, res := doJSON(t, "GET", h.ts.URL+"/api/logs/view?category=failed&q=needle&limit=10", nil, nil)
	counts, _ := res["counts"].(map[string]any)
	if counts == nil {
		t.Fatalf("counts 缺失: %v", res)
	}
	if counts[logging.CategoryIdle] != float64(1) || counts[logging.CategoryFailed] != float64(1) {
		t.Errorf("搜索分类计数不符: %v", counts)
	}
	if _, ok := counts[logging.CategoryApp]; ok {
		t.Errorf("未命中搜索词分类不应出现: %v", counts)
	}
	if res["total"] != float64(2) {
		t.Errorf("搜索 total 应为 2, 得 %v", res["total"])
	}
}
