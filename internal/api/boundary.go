// RequestBoundary(ADR-0071 ①):所有 HTTP 请求的唯一入口边界。
// 一个中间件统一完成安全响应头、来源校验、鉴权与鉴权豁免、输入校验与错误结构;
// 新增 handler 只需注册到 Server.mux 即自动继承全部边界行为。
package api

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"sshlive/internal/auth"
	"sshlive/internal/config"
	"sshlive/internal/valid"
)

// Boundary 持有 Server 依赖,提供 Wrap 与 handler 辅助方法。
type Boundary struct{ s *Server }

func (s *Server) boundary() *Boundary { return &Boundary{s: s} }

// securityHeaders 对所有响应(含静态资源与 404)生效,必须在调用 next 之前设置。
func securityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
}

// Wrap 是统一边界中间件。顺序不可调换:
//  1. 安全响应头(先设,覆盖所有后续响应);
//  2. 写请求体统一限长(BODY-01)——先于任何 handler 读取;
//  3. 来源校验(Host/Origin/Sec-Fetch-Site)——先于任何鉴权豁免(SEC-15);
//  4. 鉴权豁免(仅跳过 token/cookie 校验,不跳过来源校验);
//  5. 静态资源放行(已完成来源校验,ADR-0058);
//  6. token/cookie 鉴权。
func (b *Boundary) Wrap(next http.Handler) http.Handler {
	s := b.s
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)

		// BODY-01/ADR-0072 ②:写请求体在边界统一限长,先于任何 handler 读取。
		if !b.limitRequestBody(w, r) {
			return
		}

		// 每请求只读一次不可变配置快照,据此构造一次 Host 白名单;来源校验、
		// 鉴权豁免与 token 判定共用同一份,不再各处重复读快照/重建表(ADR-0071 ①/②)。
		snap := s.cfg()
		listen := s.listen()
		allowedHosts := fixedHostsOf(snap, listen)
		// trustedProxy 只在真正需要时算一次(静态资源/health 不付这代价)。
		var trustedChecked, trusted bool
		isTrusted := func() bool {
			if !trustedChecked {
				trusted, trustedChecked = trustedProxyOf(r, snap), true
			}
			return trusted
		}

		// 2) 来源校验:校验用 r.Host 与配置白名单,X-Forwarded-Host 只用于"学习"
		//    Origin 允许的 host(SEC-06),绝不作为被校验的 Host 值。
		if !hostAllowed(r, allowedHosts) {
			b.WriteAPIError(w, http.StatusForbidden, "E_FORBIDDEN", "Host 不在允许列表")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !b.originAllowed(r, origin, allowedHosts, isTrusted) {
			b.WriteAPIError(w, http.StatusForbidden, "E_FORBIDDEN", "跨源 Origin 被拒绝")
			return
		}
		if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && !secFetchSiteAllowedOf(snap, sfs) {
			b.WriteAPIError(w, http.StatusForbidden, "E_FORBIDDEN", "Sec-Fetch-Site 非同源被拒绝")
			return
		}

		// SEC-07:首次设置密码仅允许本机或可信代理来源,杜绝远程抢先设密码。
		if r.URL.Path == "/api/setup" && !loopbackRemote(r) && !isTrusted() {
			b.WriteAPIError(w, http.StatusForbidden, "E_FORBIDDEN", "首次设置仅允许本机或可信代理")
			return
		}

		// 3) 鉴权豁免:health/auth-status 只豁免 token/cookie 校验(SEC-15)。
		if r.URL.Path == "/api/health" || r.URL.Path == "/api/auth/status" {
			next.ServeHTTP(w, r)
			return
		}

		// 4) 静态资源(非 /api/)完成来源校验即放行(ADR-0058)。
		// SEC-18:目录路径(如 /assets/)一律 404,不返回目录索引。
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
				b.WriteAPIError(w, http.StatusNotFound, "E_NOT_FOUND", "资源不存在")
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		// 5) 鉴权(ADR-0027/0064/0066)。
		if authRequiredOf(snap, listen) {
			am := s.deps.Auth
			if am != nil && !snap.DisableBuiltinLogin {
				if r.URL.Path == "/api/setup" && am.Status() == auth.Uninitialized {
					next.ServeHTTP(w, r)
					return
				}
				if r.URL.Path == "/api/login" && am.Status() == auth.Ready {
					next.ServeHTTP(w, r)
					return
				}
				if am.ValidCookie(auth.CookieFromRequest(r)) {
					next.ServeHTTP(w, r)
					return
				}
			}
			if snap.TrustedProxyNoToken && isTrusted() {
				next.ServeHTTP(w, r)
				return
			}
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			want := snap.APIToken
			if want == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(want)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="sshlive"`)
				b.WriteAPIError(w, http.StatusUnauthorized, "E_UNAUTHORIZED", "缺少或错误的凭证")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// fixedHostsOf 从单次读取的快照构造 Host 校验白名单:回环三形态 + 监听地址 + trusted-hosts。
// 反代下 X-Forwarded-Host 不进入此集合——否则 Host 校验恒真(SEC-06)。
func fixedHostsOf(snap *config.Snapshot, listen string) map[string]bool {
	hosts := map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true}
	if h, _, err := net.SplitHostPort(listen); err == nil && h != "" {
		hosts[h] = true
	}
	if snap != nil {
		for _, h := range snap.TrustedHosts {
			if h = hostOnly(strings.TrimSpace(h)); h != "" {
				hosts[h] = true
			}
		}
	}
	return hosts
}

// hostAllowed 只校验 r.Host(反代下 nginx 会把它改写成对外 host)。
func hostAllowed(r *http.Request, allowedHosts map[string]bool) bool {
	return allowedHosts[hostOnly(r.Host)]
}

// originAllowed 用同一份 Host 白名单 + 可信代理送来的 X-Forwarded-Host(仅"学习")。
// X-Forwarded-Host 永不参与 r.Host 校验,故不能自我证明(SEC-06)。
// isTrusted 由 Wrap 缓存,每请求只算一次;allowedHosts 也只构造一次,不再重复读配置。
func (b *Boundary) originAllowed(r *http.Request, origin string, allowedHosts map[string]bool, isTrusted func() bool) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := hostOnly(u.Host)
	if allowedHosts[host] {
		return true
	}
	if isTrusted() {
		if v := r.Header.Get("X-Forwarded-Host"); v != "" {
			if learned := hostOnly(strings.TrimSpace(strings.Split(v, ",")[0])); learned != "" && learned == host {
				return true
			}
		}
	}
	return false
}

// ---- 统一错误结构(ADR-0071 ①;CQ-05) ----

// writeAPIError 是全部 API 错误的唯一结构:{"code","message",...extra}。
// E_INTERNAL 只用于 500;业务幂等失败用明确 soft 码经 writeSoftErr。
func writeAPIError(w http.ResponseWriter, status int, code, msg string, extra ...map[string]any) {
	body := map[string]any{"code": code, "message": msg}
	for _, m := range extra {
		for k, v := range m {
			body[k] = v
		}
	}
	writeJSON(w, status, body)
}

// WriteAPIError 是 handler 侧的统一错误辅助。
func (b *Boundary) WriteAPIError(w http.ResponseWriter, status int, code, msg string, extra ...map[string]any) {
	writeAPIError(w, status, code, msg, extra...)
}

// WriteSoftError 写 200 + {"error":{code,message}};业务失败应传明确 soft 码(CQ-05)。
// 传入 E_INTERNAL 会被改写为 E_SOFT_INTERNAL,避免与 500 硬错误混淆。
func (b *Boundary) WriteSoftError(w http.ResponseWriter, code, msg string) {
	if code == "E_INTERNAL" {
		code = "E_SOFT_INTERNAL"
	}
	writeSoftErr(w, code, msg)
}

// WriteLockErr 锁定态响应(423),带固定解锁时间戳。
func (b *Boundary) WriteLockErr(w http.ResponseWriter, until time.Time) {
	writeLockErr(w, until)
}

// ---- 输入校验辅助(SEC-02/13/20) ----

// validHost 与 ValidHost 复用 internal/valid 的单一口径,覆盖三入口:
// CLI -host、POST /api/tunnels、POST /api/devices/{id}/start。
func validHost(host string) bool { return valid.Host(host) }

// ValidHost 供 cmd/sshlive 的 -host 校验复用。
func ValidHost(host string) bool { return valid.Host(host) }

// normalizeHost 是 valid.NormalizeHost 在 api 包的边界出口(ADR-0072 ②/HOST-01):
// hostOnly 与白名单构造共用同一份口径,避免 auth.go 再自建 lowercase/trim。
func normalizeHost(host string) string { return valid.NormalizeHost(host) }

// maxRequestBody 是 /api/ 写请求体上限(BODY-01/ADR-0072 ②,用户确认值)。
const maxRequestBody = 1 << 20 // 1 MiB

// limitRequestBody 在 Wrap 内对 /api/ 的 POST/PUT/PATCH 统一设置请求体上限。
// Content-Length 已知时直接 413(省去读入);未知(分块)时由 MaxBytesReader 在
// handler 读取阶段触发,再由 readBody/readBodyBytes 翻成同一个 413。
// GET(含 SSE /api/stream)与非 /api/ 静态路径完全不碰。
func (b *Boundary) limitRequestBody(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		return true
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return true
	}
	if r.ContentLength > maxRequestBody {
		b.WriteAPIError(w, http.StatusRequestEntityTooLarge, "E_BODY_TOO_LARGE", "请求体超过 1 MiB 上限")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	return true
}

// readBodyBytes 读取已由 Wrap 限长的请求体原始字节:超限统一 413,读取失败 400。
// handler 不再各自安装 MaxBytesReader(ADR-0072 ②/BODY-01)。
func readBodyBytes(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "E_BODY_TOO_LARGE", "请求体超过 1 MiB 上限")
		} else {
			writeAPIError(w, http.StatusBadRequest, "E_INVALID_PARAMS", "读取请求体失败: "+err.Error())
		}
		return nil, false
	}
	return raw, true
}

// readBody 是 readBodyBytes 的 JSON 版本:解码前统一校验 UTF-8,避免标准库把非法
// 字节静默替换为 U+FFFD;超限/非法输入分别 413/400(BODY-01 + ADR-0071 ①)。
func readBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, ok := readBodyBytes(w, r)
	if !ok {
		return false
	}
	if !utf8.Valid(raw) {
		writeAPIError(w, http.StatusBadRequest, "E_INVALID_PARAMS", "请求体不是合法 UTF-8")
		return false
	}
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(dst); err != nil {
		writeAPIError(w, http.StatusBadRequest, "E_INVALID_PARAMS", "请求体不是合法 JSON")
		return false
	}
	return true
}

// logEventTypes 是 POST /api/logs 的 event_type 白名单(ADR-0072 ②/API-01)。
// 取自 req §6 词表中当前在用的值,以及前端兜底自报的三类(stream.tsx 已在用);
// 不引入新类型——新词表须先同步 req §6 与 i18n 词表再改这里。
var logEventTypes = map[string]bool{
	"connected": true, "attempt_failed": true, "retry": true, "dead": true,
	"dropped": true, "started": true, "channel_released": true,
	"command_executed": true, "frontend_stale": true,
	"frontend_sse_retry": true, "frontend_sse_dead": true,
}

// 字段限长(BODY-01/API-01):summary/args 沿用 ADR-0071 ①旧口径;addr 只需容纳
// host:port,code 只需容纳短错误码,二者都刻意小于 summary 上限。
const (
	maxLogAddrBytes = 256
	maxLogCodeBytes = 128
)

// validLogFields 校验前端事件写入的全部字段:白名单 + 长度 + UTF-8(SEC-20/ADR-0072 ②)。
func validLogFields(category, level, summary, addr, code, eventType string, args map[string]any) error {
	for _, f := range []struct{ name, value string }{
		{"summary", summary}, {"category", category}, {"level", level},
		{"addr", addr}, {"code", code}, {"event_type", eventType},
	} {
		if !utf8.ValidString(f.value) {
			return fmt.Errorf("%s 含非法 UTF-8", f.name)
		}
	}
	if len(summary) == 0 || len(summary) > 1024 {
		return fmt.Errorf("summary 长度须在 1-1024 字节")
	}
	if !logCategories[category] {
		return fmt.Errorf("category 不在支持列表")
	}
	if !logLevels[level] {
		return fmt.Errorf("level 不在支持列表")
	}
	if !logEventTypes[eventType] {
		return fmt.Errorf("event_type 不在支持列表")
	}
	if len(addr) > maxLogAddrBytes {
		return fmt.Errorf("addr 长度不得超过 %d 字节", maxLogAddrBytes)
	}
	if len(code) > maxLogCodeBytes {
		return fmt.Errorf("code 长度不得超过 %d 字节", maxLogCodeBytes)
	}
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil || len(b) > 4096 {
			return fmt.Errorf("args 序列化失败或超过 4096 字节")
		}
	}
	return nil
}

// jsString 用 json.Marshal 生成可安全内嵌 <script> 的 JS 字符串字面量,
// Go 的 json.Marshal 默认把 '<' 转义成 \u003c,阻断 base_path 注入(SEC-13)。
func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
