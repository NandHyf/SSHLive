// Package logging 提供统一日志存储:req.md §6/§13.7(D13 定案——全部日志只存 SQLite,
// JSONL 仅作为导出格式)。表结构 logs 以 req §6 表格为准,含 ref 关联列。
//
// 并发模型:仅 Manager 单写者;读写分两条连接——dbW 串行写(MaxOpenConns=1,规避
// SQLITE_BUSY),dbR 并发读(MaxOpenConns=2);WAL 模式提升读并发(ADR-0071 ④/PERF-04)。
package logging

import (
	"bufio"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"sshlive/internal/hosts"

	// modernc.org/sqlite(纯 Go,ADR-0002):database/sql 驱动注册 + 可见性 UDF
	sqlite "modernc.org/sqlite"
)

// 事件来源(Q1.4:前端兜底事件标记为 frontend)。
const (
	SourceBackend  = "backend"
	SourceFrontend = "frontend"
)

// 日志分类(§4.5 枚举;app 用于应用事件,EmitAppLog 写入;in-use 已由 ADR-0069 关闭)。
const (
	CategoryIdle     = "idle"
	CategoryRetrying = "retrying"
	CategoryFailed   = "failed"
	CategoryStopped  = "stopped"
	CategoryApp      = "app"
)

// 日志级别:只表达严重度,不决定色条(色条由 category 经前端 tone.ts 映射)。
const (
	LevelError   = "error"   // 异常终止类
	LevelWarning = "warning" // 重试类
	LevelCaution = "caution" // 注意类
	LevelInfo    = "info"    // idle/stopped/app 共用
)

// Record 是一条日志(logs 表一行);JSON 标签同时服务于导出 JSONL(D8)。
type Record struct {
	ID        int64          `json:"id"`
	TS        int64          `json:"ts"` // unix 毫秒;Append 时为 0 则自动取当前时间
	Source    string         `json:"source"`
	Category  string         `json:"category"`
	Level     string         `json:"level"`
	EventType string         `json:"event_type"`
	Addr      string         `json:"addr,omitempty"` // 设备标识 ip:port;应用事件为空
	Code      string         `json:"code,omitempty"` // 稳定错误码 E_*
	Summary   string         `json:"summary"`
	Raw       string         `json:"raw,omitempty"`
	Ref       string         `json:"ref,omitempty"`  // 关联标识 JSON:request_id/host_id/connection_id/channel_id
	Args      map[string]any `json:"args,omitempty"` // 结构化插值参数(与 i18n 模板共享;Summary 为英文原文)
	// flushAttempts 是 Sink 写失败有界重入队的内部计数,不进 JSON/DB(ADR-0072 ③)。
	flushAttempts int
}

// Store 是 logs.db 的唯一写者与查询入口。
// ADR-0071 ④/PERF-04:读写分离为两条连接——dbW 串行写入,dbR 并发查询,
// WAL 模式下慢查询不再阻塞写入。
type Store struct {
	dbW *sql.DB // 唯一写连接
	dbR *sql.DB // 只读连接
	dir string  // 数据目录,用于 ADR-0074 的物理占用统计
}

// localForwardUDF 是"本地转发端点"判定的 SQL 出口。直接调用 hosts.IsLocalForwardEndpoint,
// 使 API 列表/导出与 SSE/设备侧共用同一份口径;不用 LIKE 近似,避免漏判 IPv6/尾点形态。
const localForwardUDF = "sshlive_is_local_forward_endpoint"

var (
	registerUDFOnce sync.Once
	registerUDFErr  error
)

// registerVisibleUDF 在驱动上注册一次性只读标量函数;后续所有 sqlite 连接均可见。
func registerVisibleUDF() error {
	registerUDFOnce.Do(func() {
		registerUDFErr = sqlite.RegisterDeterministicScalarFunction(localForwardUDF, 1,
			func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				if len(args) == 0 || args[0] == nil {
					return int64(0), nil
				}
				addr, ok := args[0].(string)
				if !ok || !hosts.IsLocalForwardEndpoint(addr) {
					return int64(0), nil
				}
				return int64(1), nil
			})
	})
	return registerUDFErr
}

// Open 打开(或创建)dir/logs.db,并确保表结构与索引存在(目录 0700,库文件 0600)。
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s: %w", dir, err)
	}
	if runtime.GOOS != "windows" {
		// 旧版本遗留的 0755 目录在升级后收紧;MkdirAll 对已存在目录不改权限。
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fmt.Errorf("收紧数据目录权限 %s: %w", dir, err)
		}
	}
	if err := registerVisibleUDF(); err != nil {
		return nil, fmt.Errorf("注册日志可见性函数: %w", err)
	}
	path := filepath.Join(dir, "logs.db")
	dbW, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开 logs.db: %w", err)
	}
	dbW.SetMaxOpenConns(1)
	dbR, err := sql.Open("sqlite", path)
	if err != nil {
		_ = dbW.Close()
		return nil, fmt.Errorf("打开 logs.db(读): %w", err)
	}
	dbR.SetMaxOpenConns(2)

	s := &Store{dbW: dbW, dbR: dbR, dir: dir}
	if err := s.initSchema(); err != nil {
		_ = dbW.Close()
		_ = dbR.Close()
		return nil, err
	}
	// WAL/SHM 由 initSchema 的 PRAGMA 生成;建库后再收紧权限(Unix;Windows 依赖 ACL)。
	if err := restrictDBPerms(path); err != nil {
		_ = dbW.Close()
		_ = dbR.Close()
		return nil, err
	}
	return s, nil
}

// restrictDBPerms 把 logs.db 及其 -wal/-shm 旁文件收紧到 0600(ADR-0072 ⑥/PERM-01)。
// 驱动按 umask 创建文件,默认可能是 0644;只处理已存在的旁文件,Windows 为 no-op。
func restrictDBPerms(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("检查日志文件 %s: %w", p, err)
		}
		if err := os.Chmod(p, 0o600); err != nil {
			return fmt.Errorf("收紧日志文件权限 %s: %w", p, err)
		}
	}
	return nil
}

func (s *Store) initSchema() error {
	stmts := []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE IF NOT EXISTS logs (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			ts         INTEGER NOT NULL,
			source     TEXT    NOT NULL,
			category   TEXT    NOT NULL,
			level      TEXT    NOT NULL,
			event_type TEXT    NOT NULL,
			addr       TEXT    NOT NULL DEFAULT '',
			code       TEXT    NOT NULL DEFAULT '',
			summary    TEXT    NOT NULL,
			raw        TEXT    NOT NULL DEFAULT '',
			ref        TEXT    NOT NULL DEFAULT '',
			args       TEXT    NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_logs_ts ON logs(ts)`,
		`CREATE INDEX IF NOT EXISTS idx_logs_cat_ts ON logs(category, ts)`,
		// ADR-0071 ④/PERF-02:查询口径是 WHERE category=? ORDER BY id DESC,
		// 补 (category,id DESC) 后分类 tab 与深分页不再走临时 B 树排序。
		`CREATE INDEX IF NOT EXISTS idx_logs_cat_id ON logs(category, id DESC)`,
		// 清理运行状态(ADR-0033):只存一行,与用户配置分离,清理时只写这里
		`CREATE TABLE IF NOT EXISTS cleanup_state (
			id              INTEGER PRIMARY KEY CHECK (id = 1),
			last_cleanup_at INTEGER NOT NULL DEFAULT 0,
			last_deleted    INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT OR IGNORE INTO cleanup_state (id) VALUES (1)`,
	}
	for _, stmt := range stmts {
		if _, err := s.dbW.Exec(stmt); err != nil {
			return fmt.Errorf("初始化 logs.db: %w", err)
		}
	}
	return s.migrateArgsColumn()
}

// migrateArgsColumn 为旧库补 args 列(CREATE TABLE IF NOT EXISTS 不改已有表)。
func (s *Store) migrateArgsColumn() error {
	rows, err := s.dbW.Query(`PRAGMA table_info(logs)`)
	if err != nil {
		return fmt.Errorf("检查 logs 表结构: %w", err)
	}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读取 logs 表结构: %w", err)
		}
		if name == "args" {
			return rows.Close()
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if _, err := s.dbW.Exec(`ALTER TABLE logs ADD COLUMN args TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("迁移 logs.args 列: %w", err)
	}
	return nil
}

// Append 追加一条日志,返回自增 id。必填字段缺失是调用方编程错误,直接报错。
func (s *Store) Append(rec Record) (int64, error) {
	if rec.TS == 0 {
		rec.TS = time.Now().UnixMilli()
	}
	if rec.Source == "" || rec.Category == "" || rec.Level == "" || rec.EventType == "" || rec.Summary == "" {
		return 0, fmt.Errorf("日志必填字段缺失: %+v", rec)
	}
	argsJSON := ""
	if len(rec.Args) > 0 {
		if b, err := json.Marshal(rec.Args); err == nil {
			argsJSON = string(b)
		}
	}
	res, err := s.dbW.Exec(
		`INSERT INTO logs (ts, source, category, level, event_type, addr, code, summary, raw, ref, args)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.TS, rec.Source, rec.Category, rec.Level, rec.EventType,
		rec.Addr, rec.Code, rec.Summary, rec.Raw, rec.Ref, argsJSON,
	)
	if err != nil {
		return 0, fmt.Errorf("写入日志: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("获取日志 id: %w", err)
	}
	return id, nil
}

// AppendBatch 在单个事务内批量写入,返回每条记录的自增 id(ADR-0071 ④/PERF-03)。
// logging.Sink 的异步刷批走这里,避免每条日志一次 fsync。
func (s *Store) AppendBatch(records []Record) ([]int64, error) {
	ids := make([]int64, len(records))
	if len(records) == 0 {
		return ids, nil
	}
	tx, err := s.dbW.Begin()
	if err != nil {
		return ids, fmt.Errorf("开始日志批量事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(
		`INSERT INTO logs (ts, source, category, level, event_type, addr, code, summary, raw, ref, args)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return ids, fmt.Errorf("准备日志批量写: %w", err)
	}
	defer stmt.Close()
	for i, rec := range records {
		if rec.TS == 0 {
			rec.TS = time.Now().UnixMilli()
		}
		if rec.Source == "" || rec.Category == "" || rec.Level == "" || rec.EventType == "" || rec.Summary == "" {
			return ids, fmt.Errorf("日志必填字段缺失: %+v", rec)
		}
		argsJSON := ""
		if len(rec.Args) > 0 {
			if b, err := json.Marshal(rec.Args); err == nil {
				argsJSON = string(b)
			}
		}
		res, err := stmt.Exec(rec.TS, rec.Source, rec.Category, rec.Level, rec.EventType,
			rec.Addr, rec.Code, rec.Summary, rec.Raw, rec.Ref, argsJSON)
		if err != nil {
			return ids, fmt.Errorf("批量写入日志: %w", err)
		}
		ids[i], err = res.LastInsertId()
		if err != nil {
			return ids, fmt.Errorf("获取日志 id: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return ids, fmt.Errorf("提交日志批量事务: %w", err)
	}
	return ids, nil
}

// Query 描述一次日志检索(category/q/limit/before 语义见 §4.5)。
type Query struct {
	Category string // 空=全部
	Keyword  string // 全文关键字(不分大小写),空=不过滤
	Limit    int    // <=0 时取默认 1000
	BeforeID int64  // 游标分页:仅取 id < BeforeID;0 表示从头
}

func (q Query) limit() int {
	if q.Limit <= 0 {
		return 1000
	}
	return q.Limit
}

// Query 按 id 倒序返回匹配日志(最新在前)。
func (s *Store) Query(q Query) ([]Record, error) {
	where, args := buildWhere(q)
	rows, err := s.dbR.Query(
		`SELECT id, ts, source, category, level, event_type, addr, code, summary, raw, ref, args
		 FROM logs `+where+` ORDER BY id DESC LIMIT ?`,
		append(args, q.limit())...,
	)
	if err != nil {
		return nil, fmt.Errorf("查询日志: %w", err)
	}
	defer rows.Close()
	return scanRecords(rows)
}

// QueryVisible 过滤掉历史本地转发端点残留后的日志查询(ADR-0072 ⑥/LOG-01)。
// 判定直接经 UDF 调用 hosts.IsLocalForwardEndpoint,与 API/SSE/设备侧同一口径;
// 过滤条件下推到 SQL,LIMIT 与 BeforeID 游标都基于可见行,分页 hasMore 不再虚高。
func (s *Store) QueryVisible(q Query) ([]Record, error) {
	where, args := buildWhere(q)
	visibleCond := localForwardUDF + "(addr) = 0"
	if where == "" {
		where = "WHERE " + visibleCond
	} else {
		where += " AND " + visibleCond
	}
	rows, err := s.dbR.Query(
		`SELECT id, ts, source, category, level, event_type, addr, code, summary, raw, ref, args
		 FROM logs `+where+` ORDER BY id DESC LIMIT ?`,
		append(args, q.limit())...,
	)
	if err != nil {
		return nil, fmt.Errorf("查询可见日志: %w", err)
	}
	defer rows.Close()
	return scanRecords(rows)
}

// CategoryCounts 按分类统计当前 q 过滤下的全库可见日志数(ADR-0073)。
// 与 QueryVisible 共用 localForwardUDF 可见性口径;category 不参与过滤,
// 使日志页 tab 徽标不受当前选中分类影响。keyword 为空时返回全库各分类数。
func (s *Store) CategoryCounts(keyword string) (map[string]int64, error) {
	where, args := buildWhere(Query{Keyword: keyword})
	visibleCond := localForwardUDF + "(addr) = 0"
	if where == "" {
		where = "WHERE " + visibleCond
	} else {
		where += " AND " + visibleCond
	}
	rows, err := s.dbR.Query(
		`SELECT category, COUNT(*) FROM logs `+where+` GROUP BY category`, args...,
	)
	if err != nil {
		return nil, fmt.Errorf("统计分类日志: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var cat string
		var n int64
		if err := rows.Scan(&cat, &n); err != nil {
			return nil, fmt.Errorf("扫描分类统计: %w", err)
		}
		out[cat] = n
	}
	return out, rows.Err()
}

// ExportJSONL 将检索结果以 JSONL(每行一个 JSON 对象)写入 w,返回行数(D8)。
func (s *Store) ExportJSONL(w io.Writer, q Query) (int, error) {
	records, err := s.Query(q)
	if err != nil {
		return 0, err
	}
	return ExportRecords(w, records)
}

// ExportRecords 把已检索(且可能已在展示层过滤过)的记录写成 JSONL。
// 与 ExportJSONL 共用序列化逻辑,避免 API 层复制导出实现。
func ExportRecords(w io.Writer, records []Record) (int, error) {
	bw := bufio.NewWriter(w)
	n := 0
	for _, rec := range records {
		line, err := json.Marshal(rec)
		if err != nil {
			return n, fmt.Errorf("序列化日志 %d: %w", rec.ID, err)
		}
		if _, err := bw.Write(line); err != nil {
			return n, fmt.Errorf("写出 JSONL: %w", err)
		}
		if err := bw.WriteByte('\n'); err != nil {
			return n, fmt.Errorf("写出换行: %w", err)
		}
		n++
	}
	if err := bw.Flush(); err != nil {
		return n, fmt.Errorf("刷新缓冲: %w", err)
	}
	return n, nil
}

// buildWhere 组装 WHERE 子句:category 等值 + 全文 instr 匹配(不用 LIKE,避免
// 关键字里的 %/_ 被当通配符)+ before 游标。
func buildWhere(q Query) (string, []any) {
	var conds []string
	var args []any

	if q.Category != "" {
		conds = append(conds, "category = ?")
		args = append(args, q.Category)
	}
	if q.Keyword != "" {
		needle := ""
		for _, col := range []string{"summary", "raw", "addr", "code", "event_type"} {
			if needle != "" {
				needle += " OR "
			}
			needle += fmt.Sprintf("instr(lower(%s), ?) > 0", col)
		}
		conds = append(conds, "("+needle+")")
		for range 5 {
			args = append(args, lower(q.Keyword))
		}
	}
	if q.BeforeID > 0 {
		conds = append(conds, "id < ?")
		args = append(args, q.BeforeID)
	}

	if len(conds) == 0 {
		return "", args
	}
	where := "WHERE "
	for i, c := range conds {
		if i > 0 {
			where += " AND "
		}
		where += c
	}
	return where, args
}

func scanRecords(rows *sql.Rows) ([]Record, error) {
	var out []Record
	for rows.Next() {
		var rec Record
		var argsJSON string
		if err := rows.Scan(&rec.ID, &rec.TS, &rec.Source, &rec.Category, &rec.Level,
			&rec.EventType, &rec.Addr, &rec.Code, &rec.Summary, &rec.Raw, &rec.Ref, &argsJSON); err != nil {
			return nil, fmt.Errorf("读取日志行: %w", err)
		}
		if argsJSON != "" {
			_ = json.Unmarshal([]byte(argsJSON), &rec.Args)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历日志: %w", err)
	}
	return out, nil
}

// 关键字统一小写比较(SQLite lower 仅处理 ASCII,配合 instr 足够 v0.1 全文搜索)。
func lower(s string) string { return strings.ToLower(s) }

// Close 关闭读写两条连接。
func (s *Store) Close() error {
	errW := s.dbW.Close()
	errR := s.dbR.Close()
	if errW != nil {
		return errW
	}
	return errR
}
