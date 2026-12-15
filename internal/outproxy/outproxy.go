// Package outproxy 决定服务端出站 HTTP（主要是客户端 APK 下载）走哪个代理。
//
// 优先级：
//  1. 环境变量 HTTP_PROXY/HTTPS_PROXY/ALL_PROXY（+ NO_PROXY 绕过），Docker 通用；
//  2. 群晖 DSM 代理配置 /etc/proxy.conf（SPK 直接读宿主机文件；Docker 把该文件
//     只读挂载进容器同一路径即可跟随）。文件按 mtime 缓存、动态重读，
//     DSM 里改代理后下一次下载即生效，无需重启套件/容器。
//
// DSM proxy.conf 字段格式参考 tailscale net/tshttpproxy 的 Synology 解析
// （tshttpproxy_synology.go）：key=value 行，proxy_enabled=yes 才启用，
// http_host/http_port 与 https_host/https_port 分别是 HTTP/HTTPS 目标的代理，
// auth_enabled=yes 时用 proxy_user/proxy_pwd 认证，代理本身是明文 HTTP。
// 本地地址（回环/私网/链路本地/*.local）不走 DSM 代理，与 DSM
// 「本地地址绕过代理」语义一致。
//
// TURN/WebRTC 是 UDP，不走 HTTP 代理，本包不影响它们。
package outproxy

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// synologyProxyConfPath 是 DSM 代理配置文件路径；测试可覆盖。
var synologyProxyConfPath = "/etc/proxy.conf"

// ProxyForRequest 返回该请求应使用的代理 URL，nil 表示直连。
// 可直接用作 http.Transport.Proxy。
func ProxyForRequest(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	if envProxyConfigured() {
		return envProxyFor(req.URL)
	}
	httpP, httpsP := synologyProxies()
	p := httpP
	if strings.EqualFold(req.URL.Scheme, "https") {
		p = httpsP
	}
	if p == nil || isLocalHost(req.URL.Hostname()) {
		return nil, nil
	}
	return p, nil
}

// IsProxyEndpoint 报告 addr（host:port）是否为当前配置的代理端点。
// APK 下载的 SSRF 拨号校验用它区分「拨代理」（运营者配置的可信地址，
// 常见于局域网，放行）与「拨下载目标」（必须校验公网）。
func IsProxyEndpoint(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	for _, p := range configuredProxies() {
		ph, pp := p.Hostname(), p.Port()
		if pp == "" {
			pp = "80"
			if strings.EqualFold(p.Scheme, "https") {
				pp = "443"
			}
		}
		if strings.EqualFold(ph, host) && pp == port {
			return true
		}
	}
	return false
}

// configuredProxies 返回当前全部代理 URL（环境变量优先，否则 DSM 配置）。
func configuredProxies() []*url.URL {
	if envProxyConfigured() {
		var out []*url.URL
		for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				if u, err := parseProxyURL(v); err == nil && u != nil {
					out = append(out, u)
				}
			}
		}
		return out
	}
	httpP, httpsP := synologyProxies()
	var out []*url.URL
	if httpP != nil {
		out = append(out, httpP)
	}
	if httpsP != nil && httpsP != httpP {
		out = append(out, httpsP)
	}
	return out
}

// Redacted 返回不含认证信息的代理描述，供日志使用（密码绝不进日志）。
func Redacted(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// ---- 环境变量代理 ----

func envProxyConfigured() bool {
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

func envProxyFor(target *url.URL) (*url.URL, error) {
	if noProxyMatch(target) {
		return nil, nil
	}
	var raw string
	if strings.EqualFold(target.Scheme, "https") {
		raw = firstEnv("HTTPS_PROXY", "https_proxy")
	} else {
		raw = firstEnv("HTTP_PROXY", "http_proxy")
	}
	if raw == "" {
		raw = firstEnv("ALL_PROXY", "all_proxy")
	}
	if raw == "" {
		return nil, nil
	}
	return parseProxyURL(raw)
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// parseProxyURL 解析环境变量里的代理地址，无 scheme 时按 http 处理。
func parseProxyURL(raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("代理地址无效: %s", redactRaw(raw))
	}
	return u, nil
}

// redactRaw 去掉代理地址里的认证段，避免错误信息带出密码。
func redactRaw(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return Redacted(u)
	}
	return "(无法解析)"
}

// noProxyMatch 实现 NO_PROXY 常用语义：* 全绕过、域名后缀、.域名、
// host:port、IP 与 CIDR；localhost/回环恒绕过（与 Go 标准库一致）。
func noProxyMatch(target *url.URL) bool {
	host := strings.ToLower(target.Hostname())
	if host == "localhost" {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsLoopback() {
		return true
	}
	raw := firstEnv("NO_PROXY", "no_proxy")
	if raw == "" {
		return false
	}
	port := target.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(target.Scheme, "https") {
			port = "443"
		}
	}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			if ip, err := netip.ParseAddr(host); err == nil && prefix.Contains(ip.Unmap()) {
				return true
			}
			continue
		}
		// host:port 形式（IPv6 带方括号时 SplitHostPort 处理）。
		entryHost := entry
		if h, p, err := net.SplitHostPort(entry); err == nil {
			if p != port {
				continue
			}
			entryHost = h
		}
		entryHost = strings.TrimPrefix(entryHost, ".")
		if host == entryHost || strings.HasSuffix(host, "."+entryHost) {
			return true
		}
	}
	return false
}

// isLocalHost 报告目标是否为本地地址（DSM 代理绕过）。
func isLocalHost(host string) bool {
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".local") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

// ---- 群晖 DSM /etc/proxy.conf ----

var synoCache struct {
	sync.Mutex
	mtime  time.Time
	size   int64
	loaded bool
	httpP  *url.URL
	httpsP *url.URL
}

// synologyProxies 读取（带 mtime 缓存）DSM 代理配置；文件不存在/未启用/
// 解析失败都返回 nil,nil 直连，解析失败记一条不含密码的日志。
func synologyProxies() (*url.URL, *url.URL) {
	synoCache.Lock()
	defer synoCache.Unlock()
	fi, err := os.Stat(synologyProxyConfPath)
	if err != nil || fi.IsDir() { // Docker 挂载不存在的源文件会建目录，按无配置处理
		synoCache.loaded, synoCache.httpP, synoCache.httpsP = false, nil, nil
		return nil, nil
	}
	if synoCache.loaded && fi.ModTime().Equal(synoCache.mtime) && fi.Size() == synoCache.size {
		return synoCache.httpP, synoCache.httpsP
	}
	synoCache.mtime, synoCache.size, synoCache.loaded = fi.ModTime(), fi.Size(), true
	synoCache.httpP, synoCache.httpsP = nil, nil
	f, err := os.Open(synologyProxyConfPath)
	if err != nil {
		// 套件用户读不到时明确记日志，不静默假装没开代理。
		log.Printf("出站代理：无法读取群晖代理配置 %s（%v），APK 下载将直连", synologyProxyConfPath, err)
		return nil, nil
	}
	defer f.Close()
	httpP, httpsP, err := parseSynologyProxyConf(f)
	if err != nil {
		log.Printf("出站代理：群晖代理配置解析失败（%v），APK 下载将直连", err)
		return nil, nil
	}
	synoCache.httpP, synoCache.httpsP = httpP, httpsP
	if httpP != nil || httpsP != nil {
		log.Printf("出站代理：跟随群晖 DSM 代理（HTTP 目标 %s，HTTPS 目标 %s），APK 下载经代理",
			redactedOr(httpP, "直连"), redactedOr(httpsP, "直连"))
	}
	return httpP, httpsP
}

func redactedOr(u *url.URL, fallback string) string {
	if u == nil {
		return fallback
	}
	return Redacted(u)
}

// parseSynologyProxyConf 解析 DSM proxy.conf，返回 HTTP/HTTPS 目标的代理。
// 字段与 tailscale tshttpproxy_synology.go 一致。
func parseSynologyProxyConf(r io.Reader) (*url.URL, *url.URL, error) {
	cfg := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			// 不回显整行内容，避免把含密码的行写进日志/错误。
			return nil, nil, fmt.Errorf("proxy.conf 存在无 \"=\" 的行")
		}
		cfg[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	if cfg["proxy_enabled"] != "yes" {
		return nil, nil, nil
	}
	build := func(host, port string) *url.URL {
		if host == "" {
			return nil
		}
		u := &url.URL{Scheme: "http"} // DSM 不支持 TLS 代理
		if cfg["auth_enabled"] == "yes" {
			u.User = url.UserPassword(cfg["proxy_user"], cfg["proxy_pwd"])
		}
		if port == "" {
			u.Host = host
		} else {
			u.Host = net.JoinHostPort(host, port)
		}
		return u
	}
	httpP := build(cfg["http_host"], cfg["http_port"])
	httpsP := build(cfg["https_host"], cfg["https_port"])
	// DSM 基本代理只填一个地址/端口时可能只写 http_*（或只写 https_*）；
	// DSM 语义是 HTTPS 默认与 HTTP 相同，缺的一侧用另一侧顶上，
	// 否则 GitHub 这类 HTTPS 下载会绕过代理直连而失败。
	if httpsP == nil {
		httpsP = httpP
	}
	if httpP == nil {
		httpP = httpsP
	}
	return httpP, httpsP, nil
}
