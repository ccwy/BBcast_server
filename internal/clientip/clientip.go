// Package clientip 从 HTTP 请求中提取客户端来源 IP。
//
// 默认只信任 TCP 连接的 RemoteAddr。只有 RemoteAddr 本身命中显式配置的
// 可信反向代理（IP 或 CIDR，逗号分隔）时，才解析 X-Forwarded-For /
// X-Real-IP；直连客户端伪造的转发头一律忽略。
package clientip

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

// Validate 校验可信代理配置。空配置合法，表示不信任任何转发头。
func Validate(trusted string) error {
	_, err := parseTrusted(trusted)
	return err
}

// FromRequest 返回客户端来源 IP。
// trusted 为逗号分隔的可信反向代理 IP/CIDR；配置非法时按不信任转发头处理
// （启动路径应先用 Validate 显式报错，避免静默失效）。
func FromRequest(r *http.Request, trusted string) string {
	remoteHost := remoteAddrHost(r.RemoteAddr)
	remoteIP := parseIP(remoteHost)
	if remoteIP == nil {
		return remoteHost
	}

	proxies, err := parseTrusted(trusted)
	if err != nil || !isTrusted(remoteIP, proxies) {
		return remoteHost
	}

	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		// 从右向左逐跳剥离可信代理：最右侧是离服务端最近的一跳。
		// 遇到第一个不可信地址即为客户端，左侧内容可能是客户端伪造的，不再采信。
		for i := len(parts) - 1; i >= 0; i-- {
			ip := parseIP(parts[i])
			if ip == nil {
				// 转发链损坏时不猜测，退回实际连接地址。
				return remoteHost
			}
			if i == 0 || !isTrusted(ip, proxies) {
				return ip.String()
			}
		}
	}
	if xr := parseIP(r.Header.Get("X-Real-IP")); xr != nil {
		return xr.String()
	}
	return remoteHost
}

func remoteAddrHost(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return strings.TrimSpace(host)
	}
	return remoteAddr
}

func parseIP(s string) net.IP {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if i := strings.IndexByte(s, '%'); i >= 0 {
		s = s[:i]
	}
	return net.ParseIP(s)
}

type trustedProxy struct {
	ip  net.IP
	net *net.IPNet
}

func parseTrusted(s string) ([]trustedProxy, error) {
	var out []trustedProxy
	for _, entry := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		if strings.Contains(entry, "/") {
			_, ipNet, err := net.ParseCIDR(entry)
			if err != nil {
				return nil, fmt.Errorf("可信代理 %q 不是合法 CIDR: %w", entry, err)
			}
			out = append(out, trustedProxy{net: ipNet})
			continue
		}
		ip := parseIP(entry)
		if ip == nil {
			return nil, fmt.Errorf("可信代理 %q 不是合法 IP/CIDR", entry)
		}
		out = append(out, trustedProxy{ip: ip})
	}
	return out, nil
}

func isTrusted(ip net.IP, proxies []trustedProxy) bool {
	for _, p := range proxies {
		if p.ip != nil && p.ip.Equal(ip) {
			return true
		}
		if p.net != nil && contains(p.net, ip) {
			return true
		}
	}
	return false
}

func contains(ipNet *net.IPNet, ip net.IP) bool {
	// 统一地址长度，避免 IPv4 映射的 IPv6 地址与 IPv4 CIDR 比较失败。
	if ipNet.IP.To4() != nil {
		if v4 := ip.To4(); v4 != nil {
			return ipNet.Contains(v4)
		}
		return false
	}
	return ipNet.Contains(ip.To16())
}
