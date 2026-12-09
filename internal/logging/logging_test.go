package logging

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"sshlive/internal/hosts"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, ""
}

// Open 首次调用自动建库建表,二次打开(模拟重启)数据仍在。
func TestOpenIsIdempotentAndPersists(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id, err := s.Append(Record{
		Source: SourceBackend, Category: CategoryFailed, Level: LevelError,
		EventType: "attempt_failed", Addr: "192.168.1.100:22",
		Code: "E_REMOTE_UNREACHABLE", Summary: "connection refused",
	})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()

	recs, err := s2.Query(Query{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(recs) != 1 || recs[0].ID != id || recs[0].Summary != "connection refused" {
		t.Fatalf("重启后数据应保留: %+v", recs)
	}
}

// Append 自动补 ts;必填字段缺失报错。
func TestAppendValidationAndAutoTS(t *testing.T) {
	s, _ := openTemp(t)

	id, err := s.Append(Record{Source: SourceFrontend, Category: CategoryApp,
		Level: LevelWarning, EventType: "frontend_stale", Summary: "断流 1 周期"})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if id <= 0 {
		t.Fatalf("应返回自增 id, 得 %d", id)
	}
	recs, _ := s.Query(Query{})
	if recs[0].TS <= 0 {
		t.Error("ts=0 应自动填充当前时间")
	}

	if _, err := s.Append(Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo, EventType: "x"}); err == nil {
		t.Fatal("缺 summary 应报错")
	}
}

// D5 口径样例:初试失败 + 2 次重试的日志序列(3 红 error + 2 橙 warning)。
func TestRetryLogSequenceCounts(t *testing.T) {
	s, _ := openTemp(t)
	addr := "192.168.3.2:9901"

	mustAppend := func(level, event string, category string) {
		t.Helper()
		if _, err := s.Append(Record{
			Source: SourceBackend, Category: category, Level: level,
			EventType: event, Addr: addr, Summary: event + " " + addr,
		}); err != nil {
			t.Fatalf("Append %s: %v", event, err)
		}
	}
	mustAppend(LevelError, "attempt_failed", CategoryFailed) // 初试失败
	mustAppend(LevelWarning, "retry", CategoryRetrying)      // 进入重试 1
	mustAppend(LevelError, "attempt_failed", CategoryFailed) // 重试 1 失败
	mustAppend(LevelWarning, "retry", CategoryRetrying)      // 进入重试 2
	mustAppend(LevelError, "attempt_failed", CategoryFailed) // 重试 2 失败 → 异常终止

	red, err := s.Query(Query{Category: CategoryFailed, Keyword: ""})
	if err != nil {
		t.Fatalf("Query failed 类: %v", err)
	}
	if len(red) != 3 {
		t.Errorf("解读 1: 应有 3 条失败(error), 得 %d", len(red))
	}
	orange, err := s.Query(Query{Category: CategoryRetrying})
	if err != nil {
		t.Fatalf("Query retrying 类: %v", err)
	}
	if len(orange) != 2 {
		t.Errorf("应有 2 条重试(warning), 得 %d", len(orange))
	}
}

// 分类过滤 + 全文关键字(不分大小写,命中 summary/raw/addr/code/event_type)。
func TestQueryFilterAndKeyword(t *testing.T) {
	s, _ := openTemp(t)
	seed := []Record{
		{Source: SourceBackend, Category: CategoryIdle, Level: LevelInfo, EventType: "started",
			Addr: "192.168.3.2:9901", Summary: "连接建立 VPS"},
		{Source: SourceBackend, Category: CategoryStopped, Level: LevelInfo, EventType: "dropped",
			Addr: "192.168.1.103:22", Summary: "用户停止 Laptop3"},
		{Source: SourceBackend, Category: CategoryFailed, Level: LevelError, EventType: "dead",
			Addr: "10.0.0.9:22", Code: "E_AUTH_FAILED", Summary: "Permission denied"},
	}
	for _, rec := range seed {
		if _, err := s.Append(rec); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	if got, _ := s.Query(Query{Category: CategoryIdle}); len(got) != 1 {
		t.Errorf("分类过滤 idle 应 1 条, 得 %d", len(got))
	}

	// 大小写不敏感命中 code
	got, err := s.Query(Query{Keyword: "auth_failed"})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(got) != 1 || got[0].Code != "E_AUTH_FAILED" {
		t.Errorf("关键字应命中 code(不分大小写): %+v", got)
	}

	// 关键字含 % 不应被当通配符(instr 语义)
	got, _ = s.Query(Query{Keyword: "%%%"})
	if len(got) != 0 {
		t.Errorf("%% 不应作通配符, 得 %d 条", len(got))
	}
}

// before 游标分页:倒序、翻页不重不漏。
func TestCursorPagination(t *testing.T) {
	s, _ := openTemp(t)
	for i := 0; i < 5; i++ {
		if _, err := s.Append(Record{Source: SourceBackend, Category: CategoryIdle,
			Level: LevelInfo, EventType: "started", Summary: "e"}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	page1, err := s.Query(Query{Limit: 2})
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1) != 2 || page1[0].ID != 5 || page1[1].ID != 4 {
		t.Fatalf("第一页应为新→旧的前 2 条: %+v", page1)
	}
	page2, err := s.Query(Query{Limit: 2, BeforeID: page1[1].ID})
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if len(page2) != 2 || page2[0].ID != 3 || page2[1].ID != 2 {
		t.Fatalf("第二页应接续: %+v", page2)
	}
}

// ExportJSONL:每行一个完整 JSON 对象,可反序列化还原(D8)。
func TestExportJSONL(t *testing.T) {
	s, _ := openTemp(t)
	for _, cat := range []string{CategoryFailed, CategoryIdle, CategoryFailed} {
		if _, err := s.Append(Record{Source: SourceBackend, Category: cat,
			Level: LevelInfo, EventType: "x", Addr: "1.2.3.4:22", Summary: "line"}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	var buf bytes.Buffer
	n, err := s.ExportJSONL(&buf, Query{Category: CategoryFailed})
	if err != nil {
		t.Fatalf("ExportJSONL: %v", err)
	}
	if n != 2 {
		t.Fatalf("导出应为 2 行, 得 %d", n)
	}

	count := 0
	scanner := bufio.NewScanner(&buf)
	for scanner.Scan() {
		var rec Record
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			t.Fatalf("第 %d 行不是合法 JSON: %v", count+1, err)
		}
		if rec.Category != CategoryFailed {
			t.Errorf("行 %d 分类不符: %s", count+1, rec.Category)
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if count != 2 {
		t.Fatalf("应解析出 2 行, 得 %d", count)
	}
}

// ADR-0072 ⑥/LOG-01:可见性过滤下推 SQL,分页与导出基于过滤后的行。
func TestQueryVisibleFiltersInSQLBeforeLimit(t *testing.T) {
	s, _ := openTemp(t)
	addrs := []string{
		"127.0.0.1:12223", "192.168.1.51:7003", "localhost:2222",
		"[::1]:2222", "10.0.0.1:22", "127.0.0.1:22",
	}
	for i, addr := range addrs {
		if _, err := s.Append(Record{Source: SourceBackend, Category: CategoryApp, Level: LevelInfo,
			EventType: "probe", Addr: addr, Summary: fmt.Sprintf("probe-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	vis, err := s.QueryVisible(Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(vis) != 3 {
		t.Fatalf("过滤后应剩 3 条可见记录, 得 %d: %+v", len(vis), vis)
	}
	for _, rec := range vis {
		if hosts.IsLocalForwardEndpoint(rec.Addr) {
			t.Errorf("可见结果混入本地转发端点: %s", rec.Addr)
		}
	}
	// LIMIT 应用在过滤之后:前两页拼起来仍是全部可见行,不会因隐藏行占坑而漏数据。
	p1, err := s.QueryVisible(Query{Limit: 2})
	if err != nil || len(p1) != 2 || p1[0].Addr != "127.0.0.1:22" || p1[1].Addr != "10.0.0.1:22" {
		t.Fatalf("第一页不符: err=%v rows=%+v", err, p1)
	}
	p2, err := s.QueryVisible(Query{Limit: 2, BeforeID: p1[1].ID})
	if err != nil || len(p2) != 1 || p2[0].Addr != "192.168.1.51:7003" {
		t.Fatalf("第二页应基于过滤后游标: err=%v rows=%+v", err, p2)
	}
	// 原数据仍在库中,过滤只作用于查询出口。
	all, err := s.Query(Query{Limit: 10})
	if err != nil || len(all) != len(addrs) {
		t.Fatalf("原数据不应被删除: err=%v rows=%d", err, len(all))
	}
}

// ADR-0072 ⑥/PERM-01:数据目录 0700,logs.db 及 WAL/SHM 旁文件 0600(Unix)。
func TestOpenRestrictsDataPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if runtime.GOOS == "windows" {
		t.Skip("Windows 依赖 ACL,不做 POSIX 权限断言")
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("数据目录权限应为 0700, 得 %o", got)
	}
	for _, p := range []string{filepath.Join(dir, "logs.db"), filepath.Join(dir, "logs.db-wal"), filepath.Join(dir, "logs.db-shm")} {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s 权限应为 0600, 得 %o", p, got)
		}
	}
}
