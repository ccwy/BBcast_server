// Package outproxy 决定服务端出站 HTTP（主要是客户端 APK 下载）走哪个代理。
//
// 只跟随群晖 DSM 代理配置 /etc/proxy.conf（SPK 直接读宿主机文件；Docker 把该
// 文件只读挂载进容器同一路径即可跟随），不读环境变量代理。文件按 mtime
// 缓存、动态重读，DSM 里改代理后下一次下载即生效，无需重启套件/容器。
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

// SetSynologyProxyConfPathForTest 覆盖 proxy.conf 路径（仅测试用），返回恢复函数。
func SetSynologyProxyConfPathForTest(path string) func() {
	old := synologyProxyConfPath
	synologyProxyConfPath = path
	synoCache.Lock()
	synoCache.loaded = false
	synoCache.Unlock()
	return func() {
		synologyProxyConfPath = old
		synoCache.Lock()
		synoCache.loaded = false
		synoCache.Unlock()
	}
}

// ProxyForRequest 返回该请求应使用的代理 URL，nil 表示直连。
// 可直接用作 http.Transport.Proxy。
func ProxyForRequest(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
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

// configuredProxies 返回当前全部代理 URL（DSM 配置）。
func configuredProxies() []*url.URL {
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
	if err != nil || fi.IsDir() { // 读不到（非群晖未挂载等）跳过代理直连；目录为旧版挂载误建的残留，同样按无配置处理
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
