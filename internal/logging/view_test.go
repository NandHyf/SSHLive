package logging

import "testing"

// ADR-0073:CategoryCounts 按分类聚合,只受 keyword 过滤,不受 category 影响。
func TestCategoryCounts(t *testing.T) {
	s, _ := openTemp(t)
	recs := []Record{
		{Source: SourceBackend, Category: CategoryIdle, Level: LevelInfo, EventType: "t", Summary: "alpha-idle"},
		{Source: SourceBackend, Category: CategoryIdle, Level: LevelInfo, EventType: "t", Summary: "beta-idle"},
		{Source: SourceBackend, Category: CategoryFailed, Level: LevelError, EventType: "t", Summary: "alpha-failed"},
		{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo, EventType: "t", Summary: "gamma-app"},
	}
	for _, rec := range recs {
		if _, err := s.Append(rec); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	all, err := s.CategoryCounts("")
	if err != nil {
		t.Fatalf("CategoryCounts: %v", err)
	}
	if all[CategoryIdle] != 2 || all[CategoryFailed] != 1 || all[CategoryApp] != 1 {
		t.Fatalf("全库分类计数不符: %+v", all)
	}
	if _, ok := all[CategoryRetrying]; ok {
		t.Fatalf("无 retrying 日志时不应出现该 key: %+v", all)
	}

	hit, err := s.CategoryCounts("alpha")
	if err != nil {
		t.Fatalf("CategoryCounts(alpha): %v", err)
	}
	if hit[CategoryIdle] != 1 || hit[CategoryFailed] != 1 || hit[CategoryApp] != 0 {
		t.Fatalf("搜索分类计数不符: %+v", hit)
	}
}
