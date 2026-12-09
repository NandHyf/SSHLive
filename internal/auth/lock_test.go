package auth

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readLockRecord(t *testing.T, dir string) record {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// ADR-0063:3 次锁 2min、第 6 次切 10min 并清零计数、成功复位。
func TestLockoutThresholdsAndReset(t *testing.T) {
	dir := t.TempDir()
	am, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := am.Setup("secret"); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < lockFailuresSoft-1; i++ {
		if locked, _ := am.NoteFailure(); locked {
			t.Fatalf("第 %d 次失败不应锁定", i+1)
		}
	}
	if locked, _ := am.LockState(); locked {
		t.Fatal("2 次失败后不应锁定")
	}

	locked, until := am.NoteFailure()
	if !locked || until.IsZero() {
		t.Fatal("第 3 次失败应锁定")
	}
	if d := time.Until(until); d < 110*time.Second || d > 130*time.Second {
		t.Fatalf("3 次失败应锁 2min,得 %v", d)
	}
	if rec := readLockRecord(t, dir); rec.FailedCount != 3 || rec.CooldownMin != 2 {
		t.Fatalf("3 次失败状态: count=%d cdt=%d", rec.FailedCount, rec.CooldownMin)
	}

	for i := lockFailuresSoft; i < lockFailuresHard-1; i++ {
		l, u := am.NoteFailure()
		if !l {
			t.Fatalf("第 %d 次失败应仍锁定", i+1)
		}
		if d := time.Until(u); d < 110*time.Second || d > 130*time.Second {
			t.Fatalf("第 %d 次失败冷却应仍为 2min,得 %v", i+1, d)
		}
	}

	locked, until = am.NoteFailure()
	if !locked {
		t.Fatal("第 6 次失败应锁定")
	}
	if d := time.Until(until); d < 9*time.Minute || d > 11*time.Minute {
		t.Fatalf("第 6 次失败应锁 10min,得 %v", d)
	}
	rec := readLockRecord(t, dir)
	if rec.FailedCount != 0 || rec.CooldownMin != lockHardCooldownMin {
		t.Fatalf("第 6 次后 count 应清零、cdt=10,得 count=%d cdt=%d", rec.FailedCount, rec.CooldownMin)
	}

	if err := am.NoteSuccess(); err != nil {
		t.Fatal(err)
	}
	if locked, _ := am.LockState(); locked {
		t.Fatal("成功后应解锁")
	}
	rec = readLockRecord(t, dir)
	if rec.FailedCount != 0 || rec.CooldownMin != lockDefaultCooldownMin || rec.LockedUntil != "" {
		t.Fatalf("成功后应完全复位: count=%d cdt=%d until=%q", rec.FailedCount, rec.CooldownMin, rec.LockedUntil)
	}
}

// SEC-10:写盘失败时内存失败计数/锁定仍前进,并向 stderr 报错,不静默 fail-open。
func TestNoteFailureWriteErrorStillLocks(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Setup("secret"); err != nil {
		t.Fatal(err)
	}

	// 把 path 换成已存在的目录:临时文件可写,但 rename 到目录必然失败。
	blocked := filepath.Join(dir, "blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(blocked)
	if err != nil {
		t.Fatal(err)
	}
	m.path = blocked
	m.fileMod = info.ModTime() // 让 reload 命中 unchanged,直达写盘分支

	// 捕获 stderr,确认错误可观察(不静默)。
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() {
		os.Stderr = oldStderr
		_ = w.Close()
		_ = r.Close()
	}()

	for i := 1; i < lockFailuresSoft; i++ {
		if locked, until := m.NoteFailure(); locked || !until.IsZero() {
			t.Fatalf("写盘失败时第 %d 次失败不应锁定: locked=%v until=%v", i, locked, until)
		}
	}
	locked, until := m.NoteFailure()

	_ = w.Close()
	os.Stderr = oldStderr
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "写登录失败记录") {
		t.Fatalf("写盘失败应输出可观察错误,实际 stderr=%q", out)
	}

	if !locked || until.IsZero() {
		t.Fatalf("写盘失败时第 %d 次失败仍应锁定: locked=%v until=%v", lockFailuresSoft, locked, until)
	}
	m.mu.RLock()
	rec := *m.rec
	m.mu.RUnlock()
	if rec.FailedCount != lockFailuresSoft {
		t.Fatalf("写盘失败后内存失败计数应前进到 %d,得 %d", lockFailuresSoft, rec.FailedCount)
	}
	if rec.LockedUntil != until.Truncate(time.Second).Format(time.RFC3339) {
		t.Fatalf("写盘失败后内存 locked_until 应设置: got %q want %v", rec.LockedUntil, until)
	}
	if l, _ := m.LockState(); !l {
		t.Fatal("写盘失败后 LockState 应看到内存中的锁定")
	}
}

// 锁定时间戳写 auth.json,另一个 Manager(模拟 shell 进程)也能看到同一锁定。
func TestLockoutPersistsAcrossManagers(t *testing.T) {
	dir := t.TempDir()
	am, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := am.Setup("secret"); err != nil {
		t.Fatal(err)
	}
	am.NoteFailure()
	am.NoteFailure()
	_, until := am.NoteFailure()

	am2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	locked, until2 := am2.LockState()
	if !locked {
		t.Fatal("另一个 Manager 应看到锁定")
	}
	if !until.Truncate(time.Second).Equal(until2) {
		t.Fatalf("解锁时间戳应一致: %v vs %v", until, until2)
	}
}
