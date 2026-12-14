// Package clientip 从 HTTP 请求中提取客户端来源 IP。
//
// 未显式配置可信代理时，自动信任来自回环/私网/链路本地地址的连接
// （典型场景：宿主机反代经 Docker 网桥转发，RemoteAddr 是 172.17.0.1
// 之类的网关地址），解析其 X-Forwarded-For / X-Real-IP 显示真实客户端
// IP；公网直连客户端伪造的转发头一律忽略。显式配置 TRUSTED_PROXIES
// 后只信任配置命中的来源；配置为 none 可关闭自动信任、只用 RemoteAddr。
// 注意：自动信任下，能从私网直连服务端端口的客户端可伪造转发头，
// 对来源 IP 敏感的部署应显式配置 TRUSTED_PROXIES 或 none。
package clientip

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

// Validate 校验可信代理配置。空配置合法，表示自动信任私网/回环来源；
// none/off 合法，表示不信任任何转发头。
func Validate(trusted string) error {
	_, _, _, err := parseTrusted(trusted)
	return err
}

// FromRequest 返回客户端来源 IP。
// trusted 为逗号分隔的可信反向代理 IP/CIDR：空=自动信任回环/私网/链路
// 本地来源，none/off=不信任任何转发头，非空=只信任配置命中的来源。
// 配置非法时按不信任转发头处理（启动路径应先用 Validate 显式报错，
// 避免静默失效）。
func FromRequest(r *http.Request, trusted string) string {
	remoteHost := remoteAddrHost(r.RemoteAddr)
	remoteIP := parseIP(remoteHost)
	if remoteIP == nil {
		return remoteHost
	}

	proxies, auto, disabled, err := parseTrusted(trusted)
	if err != nil || disabled || !isTrustedHop(remoteIP, proxies, auto) {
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
			if i == 0 || !isTrustedHop(ip, proxies, auto) {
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

// parseTrusted 解析可信代理配置：空返回 auto=true（自动信任私网/回环），
// none/off 返回 disabled=true，其余为显式 IP/CIDR 列表。
func parseTrusted(s string) (out []trustedProxy, auto, disabled bool, err error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return nil, true, false, nil
	case "none", "off":
		return nil, false, true, nil
	}
	for _, entry := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		if strings.Contains(entry, "/") {
			_, ipNet, err := net.ParseCIDR(entry)
			if err != nil {
				return nil, false, false, fmt.Errorf("可信代理 %q 不是合法 CIDR: %w", entry, err)
			}
			out = append(out, trustedProxy{net: ipNet})
			continue
		}
		ip := parseIP(entry)
		if ip == nil {
			return nil, false, false, fmt.Errorf("可信代理 %q 不是合法 IP/CIDR", entry)
		}
		out = append(out, trustedProxy{ip: ip})
	}
	return out, false, false, nil
}

// autoTrustedNets 自动信任的来源范围：回环、RFC1918 私网、链路本地、
// IPv6 回环/ULA/链路本地。CGNAT 共享地址段（100.64.0.0/10）不在内，
// 避免运营商 NAT 后直连客户端伪造转发头。
var autoTrustedNets = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{
		"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
		"169.254.0.0/16", "::1/128", "fc00::/7", "fe80::/10",
	} {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		nets = append(nets, n)
	}
	return nets
}()

func isAutoTrusted(ip net.IP) bool {
	for _, n := range autoTrustedNets {
		if contains(n, ip) {
			return true
		}
	}
	return false
}

// isTrustedHop 判断一跳地址是否可信：自动模式看私网/回环范围，
// 显式模式只看配置列表。
func isTrustedHop(ip net.IP, proxies []trustedProxy, auto bool) bool {
	if auto {
		return isAutoTrusted(ip)
	}
	return isTrusted(ip, proxies)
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
