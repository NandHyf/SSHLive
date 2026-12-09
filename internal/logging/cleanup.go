// 日志清理与占用统计(req §6;ADR-0031/0032/0033/0074/0075)：
// 按天保留、按物理占用削减、条件/强制 VACUUM。
// 写操作走 Store 的写连接,统计查询走读连接;ADR-0071 ④ 合并清理统计口径(CQ-07)。
package logging

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// vacuumRatioThreshold 是触发 VACUUM 的最小删除比例(ADR-0071 ④/PERF-06):
// 只删几行时不再全库压缩,省掉每小时一次的大 IO。
// 仅用于 CleanupWithStats(按天/手动清空);TrimToSize 走 ADR-0074 的独立强制 VACUUM 路径,
// 不受该比例限制,也不改成字节比例。
const vacuumRatioThreshold = 0.2

const (
	mib            = 1024 * 1024
	trimBatchSize  = 5000 // 单批删除条数:限制事务时长,避免长锁(ADR-0074)
	trimMaxBatches = 400  // 单轮最多 200 万行,防止异常数据下无限循环
)

// Stats 是设置页「存储占用」区展示的日志统计。
// DBBytes 为逻辑口径(page_count * page_size),供清理记账与 FreedBytes 用(ADR-0032);
// PhysicalBytes 取 logs.db + wal + shm 的 stat 之和,是设置页展示与 ADR-0074 的体积阈值口径。
type Stats struct {
	Count         int64 `json:"count"`
	Total         int64 `json:"total"` // 日志页徽标用(ADR-0071);与 Count 同值
	DBBytes       int64 `json:"db_bytes"`
	PhysicalBytes int64 `json:"physical_bytes"`
	OldestTS      int64 `json:"oldest_ts"`
	NewestTS      int64 `json:"newest_ts"`
	LastCleanupAt int64 `json:"last_cleanup_at"`
	LastDeleted   int64 `json:"last_deleted"`
}

// Stats 读取当前日志统计与上次清理状态。空表时 OldestTS/NewestTS 为 0。
func (s *Store) Stats() (Stats, error) {
	var st Stats
	if err := s.dbR.QueryRow(
		`SELECT COUNT(*), COALESCE(MIN(ts), 0), COALESCE(MAX(ts), 0) FROM logs`,
	).Scan(&st.Count, &st.OldestTS, &st.NewestTS); err != nil {
		return st, fmt.Errorf("统计日志: %w", err)
	}
	st.Total = st.Count
	logical, err := logicalBytesFrom(s.dbR)
	if err != nil {
		return st, err
	}
	st.DBBytes = logical
	st.PhysicalBytes = s.physicalBytes()
	if err := s.dbR.QueryRow(
		`SELECT last_cleanup_at, last_deleted FROM cleanup_state WHERE id = 1`,
	).Scan(&st.LastCleanupAt, &st.LastDeleted); err != nil {
		return st, fmt.Errorf("读取清理状态: %w", err)
	}
	return st, nil
}

// logicalBytesFrom 读 page_count*page_size;读写两侧各有连接,按需传入。
func logicalBytesFrom(db *sql.DB) (int64, error) {
	var pages, pageSize int64
	if err := db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		return 0, fmt.Errorf("读取 page_count: %w", err)
	}
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("读取 page_size: %w", err)
	}
	return pages * pageSize, nil
}

// physicalBytes 返回 logs.db 及其 WAL/SHM 旁文件的物理占用之和(ADR-0074)。
// 旁文件不存在时按 0 计;这里用 stat 而非逻辑页数,和用户的 MiB 阈值口径一致。
func (s *Store) physicalBytes() int64 {
	var total int64
	for _, name := range []string{"logs.db", "logs.db-wal", "logs.db-shm"} {
		info, err := os.Stat(filepath.Join(s.dir, name))
		if err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total
}

// CleanupResult 是一次清理的统计口径(CQ-07):api.handleLogClear、api.handleLogTrim 与
// logclean.Cleaner 共用。FreedBytes 口径随路径不同:
// CleanupWithStats 用 DBBytes 差,TrimToSize 用 PhysicalBytes 差;调用方不可混用。
type CleanupResult struct {
	Deleted    int64 `json:"deleted"`
	FreedBytes int64 `json:"freed_bytes"`
	DBBytes    int64 `json:"db_bytes"`
}

// DeleteBefore 删除 beforeTS(Unix 毫秒)之前的日志,返回删除条数。
// beforeTS <= 0 表示清空全部日志(手动清除口径,用户裁决)。
func (s *Store) DeleteBefore(beforeTS int64) (int64, error) {
	var (
		res  sql.Result
		err  error
		stmt string
		args []any
	)
	if beforeTS <= 0 {
		stmt = `DELETE FROM logs`
	} else {
		stmt = `DELETE FROM logs WHERE ts < ?`
		args = []any{beforeTS}
	}
	res, err = s.dbW.Exec(stmt, args...)
	if err != nil {
		return 0, fmt.Errorf("删除日志: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取删除条数: %w", err)
	}
	return n, nil
}

// Vacuum 回收删除后空闲页。VACUUM 不能在事务内执行,调用方须在 DELETE 提交后单独调用。
// ADR-0071 ④/PERF-06:VACUUM 后把 WAL 检查点到 TRUNCATE,释放高水位。
func (s *Store) Vacuum() error {
	if _, err := s.dbW.Exec(`VACUUM`); err != nil {
		return fmt.Errorf("压缩 logs.db: %w", err)
	}
	if _, err := s.dbW.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("WAL 检查点: %w", err)
	}
	return nil
}

// SetCleanupState 记录一次清理的时间与删除条数。
func (s *Store) SetCleanupState(deleted int64, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	if _, err := s.dbW.Exec(
		`UPDATE cleanup_state SET last_cleanup_at = ?, last_deleted = ? WHERE id = 1`,
		at.UnixMilli(), deleted,
	); err != nil {
		return fmt.Errorf("写入清理状态: %w", err)
	}
	return nil
}

// Cleanup 是按天/手动清空路径的删除 + 条件回收 + 记账入口:删除 0 行时不 VACUUM、不改写状态。
// 体积削减路径见 TrimToSize。
func (s *Store) Cleanup(beforeTS int64, now time.Time) (int64, error) {
	res, err := s.CleanupWithStats(beforeTS, now)
	return res.Deleted, err
}

// CleanupWithStats 是按天/手动清空路径的清理统计入口(ADR-0071 ④/CQ-07);
// 体积削减路径 TrimToSize 另返回 CleanupResult。
// 仅当删除比例超过阈值才 VACUUM + wal_checkpoint(TRUNCATE)。
func (s *Store) CleanupWithStats(beforeTS int64, now time.Time) (CleanupResult, error) {
	var out CleanupResult
	before, err := s.Stats()
	if err != nil {
		return out, err
	}
	deleted, err := s.DeleteBefore(beforeTS)
	if err != nil || deleted == 0 {
		out.Deleted = deleted
		out.DBBytes = before.DBBytes
		return out, err
	}
	// 删除比例 = 删除条数 / 清理前总条数;总量为 0 时 logclean 不会走到这里。
	if before.Count > 0 && float64(deleted)/float64(before.Count) >= vacuumRatioThreshold {
		if err := s.Vacuum(); err != nil {
			return out, err
		}
	}
	if err := s.SetCleanupState(deleted, now); err != nil {
		return out, err
	}
	after, err := s.Stats()
	if err != nil {
		return out, err
	}
	out.Deleted = deleted
	out.DBBytes = after.DBBytes
	out.FreedBytes = before.DBBytes - after.DBBytes
	if out.FreedBytes < 0 {
		out.FreedBytes = 0
	}
	return out, nil
}

// TrimToSize 在物理占用超限(physical > limit)时按逻辑大小 target = limitMiB × 1MiB ×
// keepRatio / 100 折算保留行数(ADR-0074);target 是逻辑口径,不保证物理占用降到 target。
// 只在逻辑大小也 > target 时执行:按 ts,id 升序删最旧行,keepRows 一次性由
// before.Count × target / before.DBBytes 折算(DELETE 后 page_count 不会立刻下降,
// 不能逐批用它判进度),循环结束强制 VACUUM + wal_checkpoint(TRUNCATE) 释放物理占用。
// 理想设计: 清理后物理仍超限时由上层比较 after.PhysicalBytes 与 limit 并告警;
// 实际实现: 本函数不重试也不告警,调用方 logclean.Check/handleLogTrim 均未做该比较。
func (s *Store) TrimToSize(limitMiB, keepRatio int64, now time.Time) (CleanupResult, error) {
	var out CleanupResult
	if limitMiB < 1 || keepRatio < 0 || keepRatio > 99 {
		return out, fmt.Errorf("无效的削减参数: limit=%d MiB, ratio=%d%%", limitMiB, keepRatio)
	}
	before, err := s.Stats()
	if err != nil {
		return out, err
	}
	out.DBBytes = before.DBBytes
	limitBytes := limitMiB * mib
	target := limitBytes * keepRatio / 100
	if before.PhysicalBytes <= limitBytes || before.DBBytes <= target {
		return out, nil // 物理未超限,或逻辑大小已达标(只剩 WAL/页开销)
	}

	// 逻辑大小近似当前体积,按比例折算应保留的行数;0 比例即清空。
	keepRows := int64(0)
	if before.DBBytes > 0 {
		keepRows = int64(float64(before.Count) * float64(target) / float64(before.DBBytes))
	}
	if keepRows < 0 {
		keepRows = 0
	}
	toDelete := before.Count - keepRows
	var deleted int64
	for i := 0; i < trimMaxBatches && deleted < toDelete; i++ {
		need := toDelete - deleted
		if need > trimBatchSize {
			need = trimBatchSize
		}
		res, err := s.dbW.Exec(
			`DELETE FROM logs WHERE id IN (SELECT id FROM logs ORDER BY ts, id LIMIT ?)`, need)
		if err != nil {
			return out, fmt.Errorf("削减日志: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return out, fmt.Errorf("读取削减条数: %w", err)
		}
		if n == 0 {
			break
		}
		deleted += n
		if n < need {
			break // 已无更多可删行
		}
	}
	if deleted == 0 {
		return out, nil
	}
	if err := s.Vacuum(); err != nil {
		return out, err
	}
	if err := s.SetCleanupState(deleted, now); err != nil {
		return out, err
	}
	after, err := s.Stats()
	if err != nil {
		return out, err
	}
	out.Deleted = deleted
	out.DBBytes = after.DBBytes
	out.FreedBytes = before.PhysicalBytes - after.PhysicalBytes
	if out.FreedBytes < 0 {
		out.FreedBytes = 0
	}
	return out, nil
}
