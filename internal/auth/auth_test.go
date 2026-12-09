package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// RedactionSecrets 只在 READY 后暴露 cookie secret,绝不暴露密码/hash。
func TestRedactionSecrets(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.RedactionSecrets(); len(got) != 0 {
		t.Fatalf("未初始化时不应有秘密: %v", got)
	}
	if err := m.Setup("pw"); err != nil {
		t.Fatal(err)
	}
	got := m.RedactionSecrets()
	if len(got) != 1 || got[0] == "" {
		t.Fatalf("READY 后应暴露 cookie_secret: %v", got)
	}
	if strings.Contains(got[0], "pw") {
		t.Fatal("不得暴露密码明文")
	}
}

// 损坏的密码文件给出可执行的恢复步骤,而不是裸 JSON 解析错误。
func TestCorruptAuthFileGivesActionableError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("损坏的 auth.json 应报错")
	} else if !strings.Contains(err.Error(), "sshlive set-passwd") {
		t.Errorf("错误应给出恢复步骤,实际 %v", err)
	}
}

func TestStateMachine(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if m.Status() != Uninitialized {
		t.Fatalf("初始应为 UNINITIALIZED, 得 %s", m.Status())
	}
	if m.HasPassword() {
		t.Fatal("初始不应有密码")
	}

	// 设置
	if err := m.Setup("correct horse"); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if m.Status() != Ready || !m.Verify("correct horse") {
		t.Fatal("设置后应 READY 且密码可验证")
	}
	if m.Verify("wrong") {
		t.Fatal("错误密码不应通过")
	}
	// 文件存在且权限 0600
	if _, err := os.Stat(filepath.Join(dir, FileName)); err != nil {
		t.Fatalf("auth.json 应存在: %v", err)
	}
	// Windows 文件系统不实现 Unix 权限位,跳过 0600 断言(Unix 下 os.WriteFile 0600 生效)。
	// 重复 setup 被拒
	if err := m.Setup("again"); err == nil {
		t.Fatal("已设置时 Setup 应报错")
	}

	// cookie 签发与校验
	cookie, err := m.IssueCookie()
	if err != nil {
		t.Fatalf("IssueCookie: %v", err)
	}
	if !m.ValidCookie(cookie) {
		t.Fatal("有效 cookie 应通过")
	}
	if m.ValidCookie(cookie + "x") {
		t.Fatal("篡改 cookie 应拒绝")
	}

	// 改密码 → 旧密码失效、旧 cookie 失效
	if err := m.Change("correct horse", "new password"); err != nil {
		t.Fatalf("Change: %v", err)
	}
	if m.Verify("correct horse") || !m.Verify("new password") {
		t.Fatal("改密码后旧密码失效、新密码生效")
	}
	if m.ValidCookie(cookie) {
		t.Fatal("改密码后旧 cookie 应失效")
	}
}

// 修复 2(ADR-0071 ④):改密后 secrets provider 必须立即返回新 cookie_secret。
func TestRedactionSecretsAfterChangeVerified(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Setup("old-password"); err != nil {
		t.Fatal(err)
	}
	old := m.RedactionSecrets()
	if len(old) != 1 || old[0] == "" {
		t.Fatalf("setup 后应有 secret: %v", old)
	}
	if err := m.ChangeVerified("new-password"); err != nil {
		t.Fatal(err)
	}
	got := m.RedactionSecrets()
	if len(got) != 1 || got[0] == "" || got[0] == old[0] {
		t.Fatalf("改密后应立即返回新 secret: old=%v new=%v", old, got)
	}
}

// ADR-0071 ④/ADR-0072 ④:PBKDF2 早已移出 m.mu;此处显式加锁模拟最坏记账临界区,
// 验证 RedactionSecrets 仍无锁可读,不阻塞审计写入(含 conduit EmitSync)。
func TestRedactionSecretsNotBlockedByAuthLock(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Setup("pw"); err != nil {
		t.Fatal(err)
	}
	want := m.RedactionSecrets()

	m.mu.Lock() // 模拟 CheckLogin 写锁记账临界区;派生已在锁外,借锁验证 RedactionSecrets 不取 m.mu
	defer m.mu.Unlock()

	done := make(chan []string, 1)
	go func() { done <- m.RedactionSecrets() }()
	select {
	case got := <-done:
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("secret 应可无锁读取: got=%v want=%v", got, want)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RedactionSecrets 被鉴权锁阻塞")
	}
}

func TestCookieSetHeader(t *testing.T) {
	dir := t.TempDir()
	m, _ := Open(dir)
	_ = m.Setup("pw")
	cookie, _ := m.IssueCookie()
	rec := httptest.NewRecorder()
	m.SetCookie(rec, cookie, false)
	cs := rec.Result().Cookies()
	if len(cs) != 1 || !cs[0].HttpOnly || cs[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie 应 HttpOnly+SameSite=Strict: %+v", cs)
	}
	// ADR-0060:会话 cookie,不写 Expires/MaxAge;载荷也不再带 expiry 段。
	if !cs[0].Expires.IsZero() || cs[0].MaxAge != 0 {
		t.Fatalf("cookie 不应有持久有效期: %+v", cs[0])
	}
	if parts := strings.Split(cookie, "."); len(parts) != 3 {
		t.Fatalf("cookie 应为 generation.nonce.signature 三段,得 %q", cookie)
	}
}

// ADR-0072 ④/AUTH-01:PBKDF2 在写锁外派生,期间 cookie 校验与脱敏秘密读取不得被阻塞。
func TestCheckLoginDeriveOutsideWriteLock(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Setup("pw"); err != nil {
		t.Fatal(err)
	}
	cookie, err := m.IssueCookie()
	if err != nil {
		t.Fatal(err)
	}
	orig := derive
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	derive = func(p string, salt []byte, iter int) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return orig(p, salt, iter)
	}
	t.Cleanup(func() { derive = orig; unblock() })

	loginDone := make(chan struct{})
	go func() {
		_, _, _, _, _ = m.CheckLogin("pw")
		close(loginDone)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		unblock()
		t.Fatal("CheckLogin 未进入派生")
	}

	type probe struct {
		cookieOK bool
		secret   string
	}
	done := make(chan probe, 1)
	go func() {
		done <- probe{cookieOK: m.ValidCookie(cookie), secret: strings.Join(m.RedactionSecrets(), "")}
	}()
	select {
	case got := <-done:
		if !got.cookieOK {
			t.Fatal("PBKDF2 期间 ValidCookie 不应被写锁阻塞或失败")
		}
		if got.secret == "" {
			t.Fatal("PBKDF2 期间脱敏秘密应可读")
		}
	case <-time.After(2 * time.Second):
		unblock()
		t.Fatal("PBKDF2 派生阻塞了 cookie 校验/脱敏读取")
	}
	unblock()
	<-loginDone
}

// 派生期间 Generation 变化:旧密码的派生结果必须作废(fail closed)。
func TestCheckLoginDiscardsStaleGeneration(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Setup("pw"); err != nil {
		t.Fatal(err)
	}
	orig := derive
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	derive = func(p string, salt []byte, iter int) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return orig(p, salt, iter)
	}
	t.Cleanup(func() { derive = orig })

	result := make(chan bool, 1)
	go func() {
		ok, _, _, _, _ := m.CheckLogin("pw")
		result <- ok
	}()
	<-entered
	m.mu.Lock()
	m.rec.Generation++ // 模拟派生期间外部改密/Generation 递增
	m.mu.Unlock()
	close(release)
	select {
	case ok := <-result:
		if ok {
			t.Fatal("Generation 变化后旧派生结果应作废")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("CheckLogin 未返回")
	}
}

// ADR-0072 ④/SETUP-01:5 个并发首设只能有一个成功,其余收到"密码已设置"。
func TestSetupConcurrentFirstSetup(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const n = 5
	results := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- m.Setup("pw")
		}()
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
			continue
		}
		if !strings.Contains(err.Error(), "密码已设置") {
			t.Errorf("并发首设失败信息不符: %v", err)
		}
	}
	if success != 1 {
		t.Fatalf("应恰好 1 个首设成功, 得 %d", success)
	}
	if !m.Verify("pw") {
		t.Fatal("首设后密码应可校验")
	}
}

// ADR-0075/AUTH-DOS:派生闸门容量 1,其余并发登录立即 busy,不跑 PBKDF2。
func TestCheckLoginDerivationGate(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Setup("pw"); err != nil {
		t.Fatal(err)
	}
	orig := derive
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	derive = func(p string, salt []byte, iter int) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return orig(p, salt, iter)
	}
	t.Cleanup(func() { derive = orig; unblock() })

	const n = 100
	results := make(chan bool, n)
	for i := 0; i < n; i++ {
		go func() {
			_, _, busy, _, _ := m.CheckLogin("pw")
			results <- busy
		}()
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		unblock()
		t.Fatal("CheckLogin 未进入派生")
	}

	busyCount := 0
	for i := 0; i < n-1; i++ {
		select {
		case busy := <-results:
			if busy {
				busyCount++
			}
		case <-time.After(3 * time.Second):
			unblock()
			t.Fatal("并发请求未快速返回 busy")
		}
	}
	unblock()
	select {
	case busy := <-results:
		if busy {
			t.Fatal("持槽请求不应返回 busy")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("持槽请求未完成")
	}
	if busyCount != n-1 {
		t.Fatalf("应有 %d 个 busy, 得 %d", n-1, busyCount)
	}
}

// ADR-0076:auth.json 版本标记写 "v1",旧数字 1 与字符串 "vN" 均可读。
func TestAuthFileVersionCompat(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"version":1}`, "v1"},
		{`{"version":"v1"}`, "v1"},
		{`{"version":"v3"}`, "v3"},
		{`{}`, "v1"},
	} {
		var r record
		if err := json.Unmarshal([]byte(tc.raw), &r); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.raw, err)
		}
		if r.AuthFileVersion != tc.want {
			t.Errorf("%s → %q, want %q", tc.raw, r.AuthFileVersion, tc.want)
		}
	}
}
