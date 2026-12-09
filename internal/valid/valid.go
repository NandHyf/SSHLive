// Package valid 是 ADR-0071 ①的输入校验单一事实源:host 口径被 conduit 申请帧、
// HTTP API 与 CLI 共用,杜绝 ssh 选项注入(SEC-02)。
package valid

import (
	"net"
	"strconv"
	"strings"
)

// Host 仅接受 IP / 主机名(标签字符 [A-Za-z0-9_-]):
// 长度 ≤253,禁首字符 '-'、空白/控制字符、'/'、'@';IPv6 用方括号。三个入口共用此口径。
// 下划线允许出现在标签内(ADR-0072 ②/VALID-01):OpenSSH config 的别名如 my_nas
// 必须能作为 -host 传入;下划线不构成 SSH 选项注入(注入仍需以 '-' 开头,已被禁)。
func Host(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for i, r := range host {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '@' {
			return false
		}
		if i == 0 && r == '-' {
			return false
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return net.ParseIP(host[1:len(host)-1]) != nil
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				continue
			}
			return false
		}
	}
	return true
}

// NormalizeHost 把 host 归一到单一口径:trim 首尾空白、去尾点(FQDN 根点)、转小写(ADR-0072 ②/HOST-01)。
// 只做归一化不校验合法性,IPv6 方括号形态原样保留;Boundary 与 CLI 共用同一份口径。
func NormalizeHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// HostPort 校验 "host:port" 形态的设备 id,并复用 Host 校验 host 段。
func HostPort(id string) bool {
	host, port, err := net.SplitHostPort(id)
	if err != nil || !Host(host) {
		return false
	}
	p, err := strconv.Atoi(port)
	return err == nil && p >= 1 && p <= 65535
}
