// Package hosts 只读发现本机 SSH 主机(req §1.2 核心功能 1、Q2.4/D2、Q2.5):
//   - 解析 known_hosts 生成 ip:port 设备集合;hashed 条目(|1|salt|hash)静默跳过并计数
//     (D2:哈希的是主机身份本身,不可还原,无法生成设备);
//   - 解析 ssh_config 的 Host/Hostname/Port 生成具名设备(通配符 Host 与 Match 块跳过);
//   - 同 host:port 合并,显示名优先级:hosts-alias(人工备注)> ssh_config Host 别名 > 原样(Q2.5);
//   - known_hosts 中的回环非 22 端口条目标记为 Transient(本地转发端点残留),由展示层过滤,
//     与 ssh_config 具名条目合并后清除标记,不误伤 WSL/虚拟机等真实本地主机。
//
// 只读:绝不写回 known_hosts / ssh_config(D10)。
package hosts

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Device 是一个发现的设备;Name 可能为空(仅 known_hosts 来源且无备注时,由上层兜底)。
type Device struct {
	Name      string // ssh_config 的 Host 别名(无则空)
	Host      string // 连接目标(Hostname 或 known_hosts 条目;不含端口)
	Port      int    // 登录端口(默认 22)
	Source    string // 来源标记:known_hosts / ssh_config / both
	Transient bool   // 本地回环转发端点残留(仅 known_hosts 来源);展示层过滤,不影响连接
}

// Result 是一次发现的产物:设备列表 + hashed 跳过计数(D2 要求日志留痕)。
type Result struct {
	Devices       []Device
	SkippedHashed int
}

// Discover 扫描 sshHostsDir 下的 known_hosts 与 ssh_config。
// 目录或文件缺失 → 空结果(首启机器常态),不报错。
func Discover(sshHostsDir string) (*Result, error) {
	res := &Result{Devices: []Device{}}

	byKey := map[string]*Device{} // key = host:port,保证设备唯一

	kh, err := parseKnownHosts(filepath.Join(sshHostsDir, "known_hosts"))
	if err != nil {
		return nil, err
	}
	res.SkippedHashed = kh.skippedHashed
	for _, d := range kh.devices {
		mergeDevice(byKey, d)
	}

	sc, err := parseSSHConfig(filepath.Join(sshHostsDir, "config"))
	if err != nil {
		return nil, err
	}
	for _, d := range sc.devices {
		mergeDevice(byKey, d)
	}

	for _, d := range byKey {
		res.Devices = append(res.Devices, *d)
	}
	// 稳定输出:按 host:port 排序,便于测试与 UI
	sortDevices(res.Devices)
	return res, nil
}

// DisplayName 按优先级解析显示名(Q2.5):hosts-alias > ssh_config Host 别名 > 原样 host。
// hosts-alias 的 key 是 host:port(Q4.3:含端口,同 IP 不同端口可分别备注;旧裸 IP 键不兼容)。
func DisplayName(d Device, aliases map[string]string) string {
	if a, ok := aliases[d.Host+":"+strconv.Itoa(d.Port)]; ok && a != "" {
		return a
	}
	if d.Name != "" {
		return d.Name
	}
	return d.Host
}

// IsLocalForwardEndpoint 判断 host:port 是否为历史本地转发端点残留:
// 回环地址(127/8、::1、localhost)且端口非默认 22。ssh_config 具名主机在合并时
// 已清除 Transient,故不会误伤 WSL/虚拟机等真实本地 SSH 目标。
// 供设备列表与日志展示层统一过滤(只读,不修改 known_hosts,D10)。
func IsLocalForwardEndpoint(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return false
	}
	return isLoopbackHost(host) && p != 22
}

func isLoopbackForward(host string, port int) bool {
	return port != 22 && isLoopbackHost(host)
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ---- known_hosts ----

type khResult struct {
	devices       []Device
	skippedHashed int
}

func parseKnownHosts(path string) (*khResult, error) {
	res := &khResult{devices: []Device{}}
	lines, err := readLines(path)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return nil, err
	}

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		// @cert-authority / @revoked 标记行不是设备
		if strings.HasPrefix(fields[0], "@") {
			continue
		}
		// 跳过 keytype 字段之前的 marker?标准格式:marker hostpatterns keytype ...
		// 这里 marker 已在上面排除,fields[0] 即 hostpatterns
		for _, pattern := range strings.Split(fields[0], ",") {
			switch {
			case strings.HasPrefix(pattern, "|"):
				res.skippedHashed++ // D2:hashed 条目,主机身份不可还原
			case strings.HasPrefix(pattern, "!"):
				// 排除模式,不生成设备
			case pattern == "":
				// 空模式,忽略
			default:
				host, port, perr := splitHostPort(pattern)
				if perr != nil {
					continue // 异常条目静默跳过,不让单行污染整表
				}
				res.devices = append(res.devices, Device{
					Host: host, Port: port, Source: "known_hosts", Transient: isLoopbackForward(host, port),
				})
			}
		}
	}
	return res, nil
}

// splitHostPort 解析 known_hosts 模式:`[h]:p` 提取端口,裸 h 默认 22。
func splitHostPort(pattern string) (string, int, error) {
	if strings.HasPrefix(pattern, "[") {
		end := strings.Index(pattern, "]")
		if end <= 1 || end == len(pattern)-1 || pattern[end+1] != ':' {
			return "", 0, fmt.Errorf("异常模式 %q", pattern)
		}
		port, err := strconv.Atoi(pattern[end+2:])
		if err != nil || port <= 0 || port > 65535 {
			return "", 0, fmt.Errorf("异常端口 %q", pattern)
		}
		return pattern[1:end], port, nil
	}
	return pattern, 22, nil
}

// ---- ssh_config ----

type scResult struct {
	devices []Device
}

// parseSSHConfig 识别 Host/Hostname/Port 三个关键字(大小写不敏感,`=` 分隔兼容);
// 通配符 Host(* / ?)与 Match 块跳过——不做模式展开,符合「只读、够用」边界。
// 行尾续行符(\)不支持,见 HANDOFF 待联调项。
func parseSSHConfig(path string) (*scResult, error) {
	res := &scResult{devices: []Device{}}
	lines, err := readLines(path)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return nil, err
	}

	type entry struct {
		name     string
		hasName  bool
		hostname string
		port     int
	}
	var cur *entry
	inMatch := false

	flush := func(e *entry) {
		if e == nil || !e.hasName {
			return
		}
		host := e.hostname
		if host == "" {
			host = e.name // 无 Hostname 时以别名自身作为连接目标
		}
		port := e.port
		if port == 0 {
			port = 22
		}
		res.devices = append(res.devices, Device{Name: e.name, Host: host, Port: port, Source: "ssh_config"})
	}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := splitConfigFields(line)
		if len(fields) < 2 {
			continue
		}
		switch strings.ToLower(fields[0]) {
		case "host":
			flush(cur)
			inMatch = false
			names := fields[1:]
			if len(names) != 1 || strings.ContainsAny(names[0], "*?") {
				cur = nil // 多模式/通配符块:跳过
				continue
			}
			cur = &entry{name: names[0], hasName: true}
		case "match":
			flush(cur)
			cur = nil
			inMatch = true
		case "hostname":
			if !inMatch && cur != nil {
				cur.hostname = fields[1]
			}
		case "port":
			if !inMatch && cur != nil {
				if p, err := strconv.Atoi(fields[1]); err == nil && p > 0 && p <= 65535 {
					cur.port = p
				}
			}
		}
	}
	flush(cur)
	return res, nil
}

// splitConfigFields 按空白或 = 分隔(ssh_config 允许 `Host=name`)。
func splitConfigFields(line string) []string {
	line = strings.ReplaceAll(line, "=", " ")
	return strings.Fields(line)
}

// ---- 公共 ----

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var out []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		out = append(out, scanner.Text())
	}
	return out, scanner.Err()
}

func mergeDevice(byKey map[string]*Device, d Device) {
	key := d.Host + ":" + strconv.Itoa(d.Port)
	existing, ok := byKey[key]
	if !ok {
		cp := d
		byKey[key] = &cp
		return
	}
	// 同 host:port:合并来源;ssh_config 具名优先(Q2.5)
	if existing.Source != d.Source {
		existing.Source = "both"
	}
	if d.Name != "" && existing.Name == "" {
		existing.Name = d.Name
		existing.Transient = false // 具名回环主机(WSL/虚拟机)是用户真实目标
	}
}

func sortDevices(devices []Device) {
	sort.Slice(devices, func(i, j int) bool {
		ki := devices[i].Host + ":" + strconv.Itoa(devices[i].Port)
		kj := devices[j].Host + ":" + strconv.Itoa(devices[j].Port)
		return ki < kj
	})
}
