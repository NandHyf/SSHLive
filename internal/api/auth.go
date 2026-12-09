// D1 鉴权(§4.0):回环监听(默认)= Host 白名单 + Origin/Sec-Fetch-Site 严格校验,
// 浏览器零交互;非回环监听 = 保留全部校验,并要求 Bearer token 或内置登录签发的
// cookie(ADR-0027/0070;可配置可信代理免 token);不做 HTML 注入/URL 参数。
// 来源校验与鉴权已全部收敛到 Boundary.Wrap(ADR-0071 ①),本文件保留
// 白名单/请求形态判定与 Server 便捷包装(含少量兼容垫片),供 Boundary 与生命周期端点复用。
package api

import (
	"net"
	"net/http"
	"strings"

	"sshlive/internal/config"
)

// authMiddleware 只是 Boundary.Wrap 的测试兼容垫片(既有测试直接持有它)。
// 真实服务经 Server.Handler → Boundary.Wrap,不经过本方法。
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return s.boundary().Wrap(next)
}

// loopbackListen 判断当前监听是否为回环地址。
func (s *Server) loopbackListen() bool {
	h, _, err := net.SplitHostPort(s.listen())
	if err != nil {
		return false
	}
	return isLoopbackHost(h)
}

// hostOnly 从 host:port 取 host(兼容 IPv6 方括号形式);无端口时原样返回。
// ADR-0072 ②/HOST-01:统一走 valid.NormalizeHost 出口,大小写/尾点与白名单同口径。
func hostOnly(hostPort string) string {
	if h, _, err := net.SplitHostPort(hostPort); err == nil {
		return normalizeHost(h)
	}
	return normalizeHost(hostPort)
}

func isLoopbackHost(h string) bool {
	h = normalizeHost(h)
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

// loopbackRemote 判断请求来源 IP 是否为回环(SEC-07:首次设置密码限定本机)。
func loopbackRemote(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return isLoopbackHost(host)
}

// secFetchSiteAllowedOf 是 Sec-Fetch-Site 判定的快照口径(ADR-0067):
// 默认只接受 same-origin/none;reverse_proxy 预设下额外接受 same-site,
// 以兼容 Authelia 门户兄弟子域回跳;cross-site 与其他值一律拒绝。
func secFetchSiteAllowedOf(snap *config.Snapshot, sfs string) bool {
	if sfs == "same-origin" || sfs == "none" {
		return true
	}
	return sfs == "same-site" && snap.ReverseProxy
}

// secFetchSiteAllowed 是 secFetchSiteAllowedOf 的 Server 便捷包装,当前无调用方;
// 生产路径由 Boundary.Wrap 直接调用 secFetchSiteAllowedOf(兼容保留)。
func (s *Server) secFetchSiteAllowed(sfs string) bool { return secFetchSiteAllowedOf(s.cfg(), sfs) }

// authRequiredOf 是 token 必需性判定的快照口径(ADR-0064/0066):
// 非回环、auth_enabled、reverse_proxy 预设、或已关闭内置登录时都必须校验。
func authRequiredOf(snap *config.Snapshot, listen string) bool {
	if snap.AuthEnabled || snap.ReverseProxy || snap.DisableBuiltinLogin {
		return true
	}
	h, _, err := net.SplitHostPort(listen)
	if err != nil {
		return true // 解析失败按非回环处理,与原 loopbackListen()==false 一致
	}
	return !isLoopbackHost(h)
}

// authRequired 是 authRequiredOf 的 Server 便捷包装,生产鉴权判定走 Boundary.Wrap
// 内的 authRequiredOf;本方法供 /api/auth/status 输出 auth_required。
func (s *Server) authRequired() bool { return authRequiredOf(s.cfg(), s.listen()) }

// tokenExempt 是 token 豁免的兼容包装,当前无调用方(ADR-0066);
// 生产豁免由 Boundary.Wrap 直接以 TrustedProxyNoToken && trustedProxyOf 判定。
func (s *Server) tokenExempt(r *http.Request) bool {
	snap := s.cfg()
	return snap.TrustedProxyNoToken && trustedProxyOf(r, snap)
}

// cookiePath 返回会话 cookie 的 Path(ADR-0066):子路径部署跟随 base_path。
func (s *Server) cookiePath() string {
	if p := s.cfg().EffectiveBasePath(); p != "" {
		return p
	}
	return "/"
}

// builtinLoginDisabled 前向密码开关(ADR-0064):关闭后用户认证全交前置验证器。
func (s *Server) builtinLoginDisabled() bool {
	return s.cfg().DisableBuiltinLogin
}

// trustedProxyOf 是 RemoteAddr 可信判定的快照口径(ADR-0064)。
// 只有可信来源才采纳 X-Forwarded-*;默认空列表=不信任任何转发头,避免伪造绕过白名单。
func trustedProxyOf(r *http.Request, snap *config.Snapshot) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	// reverse_proxy 预设隐含信任本机代理(nginx 与后端同机)。
	if snap.ReverseProxy && ip.IsLoopback() {
		return true
	}
	if len(snap.TrustedProxies) == 0 {
		return false
	}
	for _, raw := range snap.TrustedProxies {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, netw, err := net.ParseCIDR(raw); err == nil {
			if netw.Contains(ip) {
				return true
			}
			continue
		}
		if candidate := net.ParseIP(raw); candidate != nil && candidate.Equal(ip) {
			return true
		}
	}
	return false
}

// trustedProxy 是 trustedProxyOf 的 Server 便捷包装,供 effectiveSecure 判定 X-Forwarded-* 可信性。
func (s *Server) trustedProxy(r *http.Request) bool { return trustedProxyOf(r, s.cfg()) }

// effectiveSecure 判断下发 cookie 是否该带 Secure(ADR-0064):
// 反代终止 TLS 时 r.TLS 为 nil,须按 X-Forwarded-Proto 判定。
func (s *Server) effectiveSecure(r *http.Request) bool {
	if s.trustedProxy(r) {
		if v := r.Header.Get("X-Forwarded-Proto"); v != "" {
			return strings.EqualFold(strings.TrimSpace(strings.Split(v, ",")[0]), "https")
		}
	}
	return r.TLS != nil
}
