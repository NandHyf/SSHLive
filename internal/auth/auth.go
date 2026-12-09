// Package auth 实现非回环 WebUI 访问的首次启动密码状态机(ADR-0027):
// 独立 auth.json(0600)存 PBKDF2 验证器 + 状态 + cookie secret,不进 sshlive.json;
// 回环默认零交互,非回环 UNINITIALIZED 触发首次设置,READY 后接受 Bearer 或签名 cookie。
package auth

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// State 是显式状态(ADR-0027;借鉴 my-pass「锁定态不是可信源」的教训,不做 LOCKED 持久化)。
type State string

const (
	Uninitialized State = "UNINITIALIZED"
	Ready         State = "READY"
)

// 存储与 KDF 参数(auth.json 文件 schema 标记写入 "v1",便于将来迁移 Argon2id;ADR-0027/0076)。
const (
	FileName        = "auth.json"
	kdfName         = "pbkdf2-sha256"
	iterations      = 600_000 // 与 my-pass 同量级;登录一次派生,零常态开销
	keyLen          = 32
	saltLen         = 16
	cookieSecretLen = 32
	cookieName      = "sshlive_session" // ADR-0060:会话 cookie,仅作 SSE/API 传输;登录门禁每次文档加载强制要密码

	// 登录失败锁定参数(ADR-0063):累计 3 次锁 2min,第 6 次切 10min 并清零计数,成功复位。
	lockFailuresSoft       = 3
	lockFailuresHard       = 6
	lockDefaultCooldownMin = 2
	lockHardCooldownMin    = 10
)

// record 是 auth.json 的内容(密码不明文存储;hash 是 PBKDF2 派生值)。
type record struct {
	// AuthFileVersion 是文件 schema 标记(ADR-0076):写 "v1";旧文件的数字 1
	// 由 UnmarshalJSON 兼容为 "v1";无代码读取此字段做分支判断。
	AuthFileVersion string `json:"version"`
	State           State  `json:"state"`
	KDF             string `json:"kdf"`
	Iterations      int    `json:"iterations"`
	Salt            string `json:"salt"`             // base64
	Hash            string `json:"hash"`             // base64, PBKDF2(password)
	CookieSecret    string `json:"cookie_secret"`    // base64, HMAC 签发 cookie
	Generation      int    `json:"generation"`       // 改密码 +1,作废旧 cookie
	FailedCount     int    `json:"failed_count"`     // 累计密码失败次数(成功清零;ADR-0063)
	CooldownMin     int    `json:"cooldown_minutes"` // cdt:默认2,第6次失败切10,成功回2(ADR-0063)
	LockedUntil     string `json:"locked_until"`     // RFC3339 UTC,空=未锁定;到点自动解锁(ADR-0063)
	UpdatedAt       string `json:"updated_at"`
}

// UnmarshalJSON 兼容 auth.json 的两种版本形态:旧数字 1 与新字符串 "vN"(ADR-0076)。
// 缺省/空值回落 "v1";其余字段由嵌入别名照常解析。
func (r *record) UnmarshalJSON(data []byte) error {
	type alias record
	var aux struct {
		alias
		Version json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = record(aux.alias)
	r.AuthFileVersion = "v1"
	if len(aux.Version) == 0 || string(aux.Version) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(aux.Version, &s); err == nil && s != "" {
		r.AuthFileVersion = s
		return nil
	}
	var n int
	if err := json.Unmarshal(aux.Version, &n); err == nil && n > 0 {
		r.AuthFileVersion = "v" + strconv.Itoa(n)
	}
	return nil
}

// Manager 持有内存中的验证器状态;文件是事实源,每次校验前按需 reload(支持外部删除 auth.json 后运行中的实例感知)。
type Manager struct {
	mu         sync.RWMutex
	setupMu    sync.Mutex    // 仅串行化 Setup 的 Status→写盘两步(ADR-0072 ④/SETUP-01)
	loginSlots chan struct{} // 派生准入闸门(ADR-0075):容量 1,并发占满即返回 busy
	dir        string
	path       string
	rec        *record // nil = 未初始化
	fileMod    time.Time
	// redaction 原子缓存当前 cookie_secret(base64),供日志脱敏无锁读取。
	// ADR-0071 ④/ADR-0072 ④:审计 secrets provider 不取 m.mu,由 reload/write/adopt
	// 在更新 rec 时同步写入;登录派生无论是否持锁都不会阻塞脱敏。
	redaction atomic.Value
}

// Open 读取 dir/auth.json;文件缺失/未初始化返回 Manager(nil rec),不报错。
func Open(dir string) (*Manager, error) {
	m := &Manager{dir: dir, path: filepath.Join(dir, FileName), loginSlots: make(chan struct{}, 1)}
	if err := m.reload(); err != nil {
		return nil, err
	}
	return m, nil
}

// reload 若文件变化则重新读取;损坏文件返回明确错误(Open 上抛为启动失败,
// 运行期 Status/Verify 等查询路径按未初始化处理,不阻断查询)。
func (m *Manager) reload() error {
	info, err := os.Stat(m.path)
	if os.IsNotExist(err) {
		m.mu.Lock()
		m.rec = nil
		m.fileMod = time.Time{}
		m.redaction.Store("") // 文件被删除:脱敏秘密同步清空
		m.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	m.mu.RLock()
	unchanged := m.rec != nil && info.ModTime().Equal(m.fileMod)
	m.mu.RUnlock()
	if unchanged {
		return nil
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		return err
	}
	var rec record
	if err := json.Unmarshal(data, &rec); err != nil {
		return fmt.Errorf("password file %s is corrupted; back it up, delete it, then run 'sshlive set-passwd' again: %w", m.path, err)
	}
	if rec.CooldownMin <= 0 {
		rec.CooldownMin = lockDefaultCooldownMin // 兼容旧 auth.json 无该字段(ADR-0063)
	}
	m.mu.Lock()
	m.rec = &rec
	m.fileMod = info.ModTime()
	m.redaction.Store(rec.CookieSecret) // 外部改密后,后续任意 reload 都会刷新脱敏缓存
	m.mu.Unlock()
	return nil
}

// Status 返回当前状态;无文件或读取失败视为 UNINITIALIZED。
func (m *Manager) Status() State {
	if err := m.reload(); err != nil {
		return Uninitialized
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.rec == nil || m.rec.State != Ready {
		return Uninitialized
	}
	return Ready
}

// HasPassword 是 Status()==Ready 的快捷方式。
func (m *Manager) HasPassword() bool { return m.Status() == Ready }

// RedactionSecrets 返回日志脱敏用的已知秘密字面值(ADR-0054 A 层):
// auth.json 的 cookie_secret(base64)。签名 cookie 值本身由 secret 派生,
// 故只需遮掉 secret 字面值;未初始化时返回空切片。
//
// ADR-0071 ④:只读原子缓存,不调用 reload、不取 m.mu。PBKDF2 派生已移出写锁,
// 审计写入(含 conduit EmitSync)的 secrets provider 同样不会被任何登录路径阻塞。
// 同进程 ChangeVerified 在返回前即更新缓存;外部进程改密由后续任意 reload 刷新。
func (m *Manager) RedactionSecrets() []string {
	v := m.redaction.Load()
	if v == nil {
		return nil
	}
	secret, _ := v.(string)
	if secret == "" {
		return nil
	}
	return []string{secret}
}

// derive 是 KDF 调用点;包内变量形式便于单测注入可控的慢派生,验证锁外执行。
var derive = func(password string, salt []byte, iter int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, iter, keyLen)
}

// Setup 首次设置密码:两遍一致性由调用方校验;此处生成 salt/hash/cookie secret 并原子落盘(0600)。
// ADR-0072 ④/SETUP-01:setupMu + O_EXCL 创建共同消除 Status()+write() 两步的并发首设覆盖窗口。
func (m *Manager) Setup(password string) error {
	m.setupMu.Lock()
	defer m.setupMu.Unlock()
	if m.Status() == Ready {
		return fmt.Errorf("密码已设置,请使用改密码流程")
	}
	rec, err := newRecord(password, 1)
	if err != nil {
		return err
	}
	// O_EXCL 抢占:只有一个并发调用方能创建 auth.json,其它调用方收到 EEXIST 后
	// 重新确认状态;已存在且非 READY 的遗留文件沿用 tmp+rename 覆盖旧行为。
	claim, err := os.OpenFile(m.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		data, werr := json.MarshalIndent(rec, "", "  ")
		if werr == nil {
			_, werr = claim.Write(data)
		}
		if cerr := claim.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(m.path) // 半成品不作为事实源留盘
			return fmt.Errorf("写密码文件 %s: %w", m.path, werr)
		}
	} else if os.IsExist(err) {
		if err := m.reload(); err != nil {
			return err
		}
		m.mu.RLock()
		ready := m.rec != nil && m.rec.State == Ready
		m.mu.RUnlock()
		if ready {
			return fmt.Errorf("密码已设置,请使用改密码流程")
		}
		if err := writeRecordFile(m.path, rec); err != nil {
			return err
		}
	} else {
		return err
	}
	m.adopt(rec)
	return nil
}

// Change 修改密码:验证旧密码后,新 salt 重新派生 + Generation+1,旧 cookie 立即失效。
func (m *Manager) Change(old, newPw string) error {
	if !m.Verify(old) {
		return fmt.Errorf("旧密码不正确")
	}
	return m.ChangeVerified(newPw)
}

// ChangeVerified 在调用方已 Verify 成功时改密码,避免 shell 端重复做一次 PBKDF2。
func (m *Manager) ChangeVerified(newPw string) error {
	m.mu.RLock()
	gen := 1
	if m.rec != nil {
		gen = m.rec.Generation + 1
	}
	m.mu.RUnlock()
	return m.write(newPw, gen)
}

// newRecord 生成一条 READY 记录(PBKDF2 + 随机 cookie secret);不触碰文件与内存状态。
func newRecord(password string, generation int) (*record, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	hash, err := derive(password, salt, iterations)
	if err != nil {
		return nil, err
	}
	secret := make([]byte, cookieSecretLen)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return &record{
		AuthFileVersion: "v1",
		State:           Ready,
		KDF:             kdfName,
		Iterations:      iterations,
		Salt:            base64.RawStdEncoding.EncodeToString(salt),
		Hash:            base64.RawStdEncoding.EncodeToString(hash),
		CookieSecret:    base64.RawStdEncoding.EncodeToString(secret),
		Generation:      generation,
		FailedCount:     0,
		CooldownMin:     lockDefaultCooldownMin,
		LockedUntil:     "",
		UpdatedAt:       time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// write 生成记录并原子写;权限 0600,与 ADR-0027 一致。
func (m *Manager) write(password string, generation int) error {
	rec, err := newRecord(password, generation)
	if err != nil {
		return err
	}
	if err := writeRecordFile(m.path, rec); err != nil {
		return err
	}
	m.adopt(rec)
	return nil
}

// adopt 把已落盘的记录同步到内存镜像与脱敏缓存。
func (m *Manager) adopt(rec *record) {
	m.mu.Lock()
	m.rec = rec
	m.fileMod = recordModTime(m.path)
	m.redaction.Store(rec.CookieSecret) // 改密后新 secret 立即可供审计脱敏使用
	m.mu.Unlock()
}

// writeRecordFile 原子写记录文件(tmp+rename,0600);不触碰 Manager 内存状态。
func writeRecordFile(path string, rec *record) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("写临时文件 %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("落盘 %s: %w", path, err)
	}
	return nil
}

// recordModTime 用文件实际 mtime 更新镜像,避免 reload 因时间精度差异反复重读。
func recordModTime(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Now()
}

// Verify 常量时间比较密码派生值。
func (m *Manager) Verify(password string) bool {
	if err := m.reload(); err != nil {
		return false
	}
	m.mu.RLock()
	rec := m.rec
	var snap record
	if rec != nil {
		snap = *rec
	}
	m.mu.RUnlock()
	if rec == nil || rec.State != Ready {
		return false
	}
	return verifyRecord(password, snap)
}

// LockState 返回当前是否处于锁定期及其固定解锁时间(UTC)。
// 时间戳到点即视为未锁定,不写回文件、不需要清理任务。
func (m *Manager) LockState() (bool, time.Time) {
	if err := m.reload(); err != nil {
		return false, time.Time{}
	}
	m.mu.RLock()
	rec := m.rec
	var snap record
	if rec != nil {
		snap = *rec
	}
	m.mu.RUnlock()
	if rec == nil || rec.State != Ready {
		return false, time.Time{}
	}
	return lockedUntil(snap)
}

// CheckLogin 把 LockState → Verify → NoteFailure/Success 收敛到单一状态机(ADR-0071 ①/SEC-05,
// ADR-0072 ④/AUTH-01)。PBKDF2 在写锁外用快照执行;成功后在写锁内二次校验 Generation
// 与锁定状态未变再记账,从而恢复"判定→记账"的原子性,且不阻塞 cookie 校验与审计脱敏。
// 派生期间状态变化则丢弃结果,按一次普通失败处理(fail closed)。
// ADR-0075/P2:派生准入闸门属于 CheckLogin 契约,不放在调用方;同时最多 1 个派生,
// 占满即返回 busy,由 API 映射 429,避免 N 个并发登录在失败记账前同时跑 PBKDF2。
// 返回 (密码正确, 当前是否锁定, 派生闸门忙, 解锁时间, 读文件错误)。
func (m *Manager) CheckLogin(password string) (bool, bool, bool, time.Time, error) {
	if m.loginSlots != nil {
		select {
		case m.loginSlots <- struct{}{}:
			defer func() { <-m.loginSlots }()
		default:
			return false, false, true, time.Time{}, nil
		}
	}
	if err := m.reload(); err != nil {
		return false, false, false, time.Time{}, err
	}
	m.mu.RLock()
	if m.rec == nil || m.rec.State != Ready {
		m.mu.RUnlock()
		return false, false, false, time.Time{}, nil
	}
	snap := *m.rec // 值拷贝:后续写路径替换整条记录,快照不受影响
	m.mu.RUnlock()
	if locked, until := lockedUntil(snap); locked {
		return false, true, false, until, nil
	}
	matched := verifyRecord(password, snap)

	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.rec
	if rec == nil || rec.State != Ready {
		return false, false, false, time.Time{}, nil
	}
	if locked, until := lockedUntil(*rec); locked {
		return false, true, false, until, nil
	}
	// 二次校验:改密(Generation)、外部重读或并发失败记账都会改变状态,此时
	// 派生结果作废,统一按失败记账,绝不把旧密码的"正确"应用到新状态上。
	if rec.Generation != snap.Generation || rec.LockedUntil != snap.LockedUntil ||
		rec.FailedCount != snap.FailedCount || rec.CooldownMin != snap.CooldownMin {
		locked, until := m.noteFailureLocked()
		return false, locked, false, until, nil
	}
	if matched {
		_ = m.noteSuccessLocked()
		return true, false, false, time.Time{}, nil
	}
	locked, until := m.noteFailureLocked()
	return false, locked, false, until, nil
}

// lockedUntil 从记录解析当前锁定期;到点即视为未锁定,不写回文件。
func lockedUntil(rec record) (bool, time.Time) {
	if rec.LockedUntil == "" {
		return false, time.Time{}
	}
	until, err := time.Parse(time.RFC3339, rec.LockedUntil)
	if err != nil || !time.Now().UTC().Before(until) {
		return false, time.Time{}
	}
	return true, until
}

// verifyRecord 对传入快照做常量时间密码校验;逻辑与 Verify 一致,不重复实现。
func verifyRecord(password string, rec record) bool {
	salt, err := base64.RawStdEncoding.DecodeString(rec.Salt)
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(rec.Hash)
	if err != nil {
		return false
	}
	got, err := derive(password, salt, rec.Iterations)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// NoteFailure 记一次密码失败;达到阈值时写入固定解锁时间戳并返回。
// 第 3 次锁 cdt(默认 2min),第 6 次切 10min 并清零计数(cdt 保留到下次成功)。
func (m *Manager) NoteFailure() (bool, time.Time) {
	if err := m.reload(); err != nil {
		return false, time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec == nil || m.rec.State != Ready {
		return false, time.Time{}
	}
	return m.noteFailureLocked()
}

// noteFailureLocked 在 m.mu 已持有时记账。
// 写盘失败不回滚内存计数:失败次数与 locked_until 照常前进,并向 stderr 报明确错误,
// 避免静默 fail-open(SEC-10);fileMod 保持旧值,后续 reload 不会用陈旧磁盘状态覆盖它。
func (m *Manager) noteFailureLocked() (bool, time.Time) {
	rec := *m.rec
	rec.FailedCount++
	cdt := rec.CooldownMin
	if cdt <= 0 {
		cdt = lockDefaultCooldownMin
	}
	var until time.Time
	switch {
	case rec.FailedCount >= lockFailuresHard:
		cdt = lockHardCooldownMin
		until = time.Now().UTC().Add(time.Duration(cdt) * time.Minute)
		rec.FailedCount = 0
	case rec.FailedCount >= lockFailuresSoft:
		until = time.Now().UTC().Add(time.Duration(cdt) * time.Minute)
	}
	rec.CooldownMin = cdt
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if !until.IsZero() {
		rec.LockedUntil = until.Format(time.RFC3339)
	}
	if err := writeRecordFile(m.path, &rec); err != nil {
		// SEC-10:持久化失败不能让安全控制静默失效。内存计数/锁定照常生效,
		// 并留一条可观察错误;磁盘恢复前不会因 reload 被旧记录覆盖。
		fmt.Fprintf(os.Stderr, "sshlive: 写登录失败记录 %s 失败: %v(内存失败计数与锁定仍生效)\n", m.path, err)
		m.rec = &rec
		return !until.IsZero(), until
	}
	m.rec = &rec
	m.fileMod = recordModTime(m.path)
	return !until.IsZero(), until
}

// NoteSuccess 登录成功后复位失败计数与 cdt,并清空解锁时间戳。
func (m *Manager) NoteSuccess() error {
	if err := m.reload(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec == nil || m.rec.State != Ready {
		return nil
	}
	return m.noteSuccessLocked()
}

// noteSuccessLocked 在 m.mu 已持有时复位失败计数。
func (m *Manager) noteSuccessLocked() error {
	if m.rec.FailedCount == 0 && m.rec.CooldownMin == lockDefaultCooldownMin && m.rec.LockedUntil == "" {
		return nil
	}
	rec := *m.rec
	rec.FailedCount = 0
	rec.CooldownMin = lockDefaultCooldownMin
	rec.LockedUntil = ""
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := writeRecordFile(m.path, &rec); err != nil {
		return err
	}
	m.rec = &rec
	m.fileMod = recordModTime(m.path)
	return nil
}

// IssueCookie 签发 HMAC cookie:generation.nonce.signature(ADR-0060:无有效期,会话级)。
func (m *Manager) IssueCookie() (string, error) {
	if err := m.reload(); err != nil {
		return "", err
	}
	m.mu.RLock()
	rec := m.rec
	m.mu.RUnlock()
	if rec == nil || rec.State != Ready {
		return "", fmt.Errorf("密码未设置")
	}
	secret, err := base64.RawStdEncoding.DecodeString(rec.CookieSecret)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	payload := fmt.Sprintf("%d.%s", rec.Generation,
		base64.RawURLEncoding.EncodeToString(nonce))
	sig := hmacSHA256(secret, payload)
	return payload + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ValidCookie 校验签名与 Generation(改密码后旧 cookie 失效;ADR-0060:无过期检查)。
func (m *Manager) ValidCookie(value string) bool {
	if err := m.reload(); err != nil {
		return false
	}
	m.mu.RLock()
	rec := m.rec
	m.mu.RUnlock()
	if rec == nil || rec.State != Ready {
		return false
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	gen, err1 := strconv.Atoi(parts[0])
	sig, err2 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil {
		return false
	}
	if gen != rec.Generation {
		return false
	}
	secret, err := base64.RawStdEncoding.DecodeString(rec.CookieSecret)
	if err != nil {
		return false
	}
	want := hmacSHA256(secret, strings.Join(parts[:2], "."))
	return subtle.ConstantTimeCompare(sig, want) == 1
}

// SetCookie / ClearCookie 操作 HTTP cookie(HttpOnly + SameSite=Strict;HTTPS 下由调用方加 Secure)。
// ADR-0060:会话 cookie,不写 Expires/MaxAge,关闭浏览器即失效。
func (m *Manager) SetCookie(w http.ResponseWriter, value string, secure bool) {
	m.SetCookieAt(w, value, secure, "/")
}

// SetCookieAt 允许指定 cookie Path(ADR-0066 子路径部署);空路径按 "/" 处理。
func (m *Manager) SetCookieAt(w http.ResponseWriter, value string, secure bool, path string) {
	if path == "" {
		path = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: path, HttpOnly: true, Secure: secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// ClearCookie 清除会话 cookie(退出登录用)。
func (m *Manager) ClearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/", HttpOnly: true,
		MaxAge: -1, SameSite: http.SameSiteStrictMode,
	})
}

// CookieFromRequest 读取请求中的会话 cookie。
func CookieFromRequest(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

func hmacSHA256(secret []byte, payload string) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func ensureDir(dir string) error {
	return os.MkdirAll(dir, 0o700)
}
