package httpserver

import (
	"archive/zip"
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bbcast/server/internal/auth"
)

const (
	// maxClientDownloadJobs 并发下载任务上限（同步+异步合计），防内存/带宽被打满。
	maxClientDownloadJobs = 2
	// maxClientAssets 单次解析出的 APK 资产上限（Release 通常 full+wsonly 两个）。
	maxClientAssets = 8
	// clientDownloadWorkers 客户端 APK 单资产 Range 分段线程数。
	clientDownloadWorkers = 2
)

var errClientDownloadBusy = errors.New("已有客户端下载任务进行中，请稍后再试")

// clientDownloadSem 同步与异步下载共用的并发信号量。
var clientDownloadSem = make(chan struct{}, maxClientDownloadJobs)

// ===== SSRF 防护 =====
// 下载地址由登录用户填写，但服务端会主动发起请求：必须拦截私网/回环/
// 链路本地等内网地址，防止借服务端探测或攻击内网服务。

var blockedDownloadPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, cidr := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001:db8::/32",
	} {
		out = append(out, netip.MustParsePrefix(cidr))
	}
	return out
}()

func isBlockedDownloadIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range blockedDownloadPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// resolvePublicIPs 解析主机并校验全部结果均为公网地址；任一结果落入
// 内网段即拒绝（防 DNS 同时返回公网+内网的 rebinding 混排）。
func resolvePublicIPs(ctx context.Context, host string, allowPrivate bool) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if !allowPrivate && isBlockedDownloadIP(ip) {
			return nil, fmt.Errorf("下载地址指向内网/保留地址，已拒绝: %s", host)
		}
		return []netip.Addr{ip.Unmap()}, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("解析下载域名失败: %w", err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("解析下载域名失败: %s 无结果", host)
	}
	out := make([]netip.Addr, 0, len(ips))
	for _, ipa := range ips {
		ip, ok := netip.AddrFromSlice(ipa.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if !allowPrivate && isBlockedDownloadIP(ip) {
			return nil, fmt.Errorf("下载域名 %s 解析到内网/保留地址 %s，已拒绝", host, ip)
		}
		out = append(out, ip)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("解析下载域名失败: %s 无可用地址", host)
	}
	return out, nil
}

// validateDownloadHost 校验下载目标主机：本地主机名直接拒绝，
// IP 字面量与域名解析结果都必须为公网地址（拨号时还会按 IP 复检）。
func validateDownloadHost(ctx context.Context, u *url.URL, allowPrivate bool) error {
	host := u.Hostname()
	if allowPrivate {
		return nil
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") {
		return fmt.Errorf("下载地址指向本地主机，已拒绝: %s", host)
	}
	_, err := resolvePublicIPs(ctx, host, false)
	return err
}

// safeDownloadClient 返回带 SSRF 防护的 HTTP 客户端：拨号时自行解析并
// 校验 IP 后直连已校验地址（防校验后 DNS 变更的 TOCTOU/rebinding），
// 每次重定向都重新校验目标 scheme 与主机。
func safeDownloadClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil, // 直连，不走任何代理，避免绕过 IP 校验
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second,
		ExpectContinueTimeout: time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := resolvePublicIPs(ctx, host, allowPrivate)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				// 按拨号要求的地址族过滤，避免 tcp4 拨 IPv6 之类必然失败的尝试；
				// 单个 IP 最多等 10 秒，黑洞地址（常见于无 IPv6 路由）不拖死整个下载。
				if network == "tcp4" && !ip.Is4() {
					continue
				}
				if network == "tcp6" && !ip.Is6() {
					continue
				}
				dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				conn, err := dialer.DialContext(dctx, network, net.JoinHostPort(ip.String(), port))
				cancel()
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("下载域名 %s 无 %s 地址", host, network)
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: &chromeEncodingTransport{base: transport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("重定向次数过多")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("重定向到不支持的协议: %s", req.URL.Scheme)
			}
			if req.URL.User != nil {
				return fmt.Errorf("重定向地址不得携带凭据")
			}
			// 重定向目标逐跳校验（拨号时还会按 IP 复检）。
			return validateDownloadHost(req.Context(), req.URL, allowPrivate)
		},
	}
}

// closeDownloadClient 关闭下载客户端的空闲连接：每个资产新建一个
// Transport，不关的话空闲连接与 TLS/读写缓冲要等 IdleConnTimeout
// 才释放，下载完成后内存迟迟不回落。
func closeDownloadClient(c *http.Client) {
	if c == nil {
		return
	}
	if t, ok := c.Transport.(*chromeEncodingTransport); ok {
		if tr, ok := t.base.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
}

// ===== Chrome 浏览器下载请求头 =====
// APK 文件下载与 Release 页面抓取按真实 Chrome（Android 版 159，
// Pixel 10）导航请求发头（yu 提供的真实浏览器请求头截图）：UA 与
// sec-ch-ua 品牌/版本/平台一致，
// Accept/Accept-Language/Sec-Fetch-* 与浏览器导航一致。GitHub API 请求
// 不走这套（见 githubReleaseAssetsFromAPI，保留 API 必要头）。
// 注意：请求头顺序、TLS 指纹（JA3/JA4）与 HTTP/2 参数仍是 Go 的，
// 无法靠请求头变成真 Chrome；Host/Connection 由 Go 传输层自动发。
const (
	chromeUserAgent = "Mozilla/5.0 (Linux; Android 16; Pixel 10) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Mobile Safari/537.36"
	chromeSecChUA   = `"Google Chrome";v="159", "Not(A)Brand";v="8", "Chromium";v="159"`
)

// setChromeDownloadHeaders 给文件下载/页面导航请求设置 Chrome 请求头。
// Cookie 为站点专属，不复制。
func setChromeDownloadHeaders(req *http.Request) {
	h := req.Header
	h.Set("User-Agent", chromeUserAgent)
	h.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/jxl,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	h.Set("Accept-Language", "zh-CN,zh;q=0.9")
	// 与 Chrome 一致地广告 br/zstd；Go 标准库解不了这两种编码，
	// 由 chromeEncodingTransport 在服务端真回 br/zstd 时自动改
	// gzip/deflate 重发一次，gzip/deflate 则在传输层透明解压。
	h.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	h.Set("Cache-Control", "no-cache")
	h.Set("Dnt", "1")
	h.Set("Pragma", "no-cache")
	h.Set("Upgrade-Insecure-Requests", "1")
	h.Set("Sec-Fetch-Dest", "document")
	h.Set("Sec-Fetch-Mode", "navigate")
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("Sec-Fetch-User", "?1")
	h.Set("Sec-CH-UA", chromeSecChUA)
	h.Set("Sec-CH-UA-Mobile", "?1")
	h.Set("Sec-CH-UA-Platform", `"Android"`)
	h.Set("Priority", "u=0, i")
}

// chromeEncodingTransport 处理手动设置 Accept-Encoding 后的解压：
// Go 只在自己加 gzip 头时才自动解压，手动广告编码必须自己解。
// gzip/deflate 透明解压；br/zstd 标准库无解码器，关掉响应改用
// gzip, deflate 重发一次（均为无请求体的 GET，可安全重发）。
type chromeEncodingTransport struct{ base http.RoundTripper }

func (t *chromeEncodingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "gzip":
		zr, e := gzip.NewReader(resp.Body)
		if e != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("解压下载响应失败: %w", e)
		}
		resp.Body = &multiCloser{Reader: zr, closers: []io.Closer{zr, resp.Body}}
		resp.Header.Del("Content-Encoding")
		resp.ContentLength = -1
		resp.Uncompressed = true
		return resp, nil
	case "deflate":
		br := bufio.NewReader(resp.Body)
		var zr io.ReadCloser
		// deflate 可能是 zlib 封装也可能是裸 flate，按头两字节判断。
		if head, e := br.Peek(2); e == nil && head[0]&0x0f == 8 && (int(head[0])<<8|int(head[1]))%31 == 0 {
			zr, err = zlib.NewReader(br)
			if err != nil {
				resp.Body.Close()
				return nil, fmt.Errorf("解压下载响应失败: %w", err)
			}
		} else {
			zr = flate.NewReader(br)
		}
		resp.Body = &multiCloser{Reader: zr, closers: []io.Closer{zr, resp.Body}}
		resp.Header.Del("Content-Encoding")
		resp.ContentLength = -1
		resp.Uncompressed = true
		return resp, nil
	case "br", "zstd":
		if req.Method != http.MethodGet || req.Body != nil {
			return resp, nil
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		retry := req.Clone(req.Context())
		retry.Header.Set("Accept-Encoding", "gzip, deflate")
		return t.RoundTrip(retry)
	}
	return resp, nil
}

type multiCloser struct {
	io.Reader
	closers []io.Closer
}

func (m *multiCloser) Close() error {
	var first error
	for _, c := range m.closers {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// validateDownloadURL 校验下载 URL 形态与目标主机（IP 字面量直接判，
// 域名解析校验）；实际拨号时 safeDownloadClient 还会复检。
func validateDownloadURL(ctx context.Context, raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("只支持 http/https 下载地址")
	}
	if u.User != nil {
		return fmt.Errorf("下载地址不得携带凭据")
	}
	return validateDownloadHost(ctx, u, allowPrivate)
}

// 支持 /releases、/releases/latest，以及明确指定 latest 标签的 /releases/tag/latest。
var githubReleasePath = regexp.MustCompile(`^/([^/]+)/([^/]+)/releases(?:/latest|/tag/([^/]+))?/?$`)

// handleClientDownload 下载客户端 APK 到 <data>/client-apk。
// 支持普通直链、GitHub Releases 的 latest 页面，以及 ghproxy 一类加速镜像
// （镜像地址里嵌了 github.com/.../releases/latest 时，会先解析出真实 APK 资产）。
func (s *Server) handleClientDownload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	raw := strings.TrimSpace(req.URL)
	if raw == "" {
		raw = strings.TrimSpace(s.Cfg.ClientAPKURL)
	}
	if raw == "" {
		writeErr(w, http.StatusUnprocessableEntity, "请填写客户端 APK 下载地址，或在服务端设置 CLIENT_APK_URL")
		return
	}
	name, size, err := s.downloadClientAPK(r.Context(), raw)
	if err != nil {
		if errors.Is(err, errClientDownloadBusy) {
			writeErr(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	s.St.Audit("client.apk_download", map[string]any{"url": raw, "name": name, "size": size})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "size": size})
}

func (s *Server) downloadClientAPK(ctx context.Context, raw string) (string, int64, error) {
	return s.downloadClientAPKProgress(ctx, raw, nil, nil)
}

// clientDownloadFileProgress 是单个资产的进度快照：Stage 为
// downloading|verifying|done|error，done 表示已校验并保存落盘。
type clientDownloadFileProgress struct {
	Name        string
	Read, Total int64
	Stage       string
	Index       int // 第几个包（从 1 起）
	Error       string
}

// clientDownloadProgress 是多资产并行下载的进度：Read/Total 为各文件
// 聚合（进度条用），Files 为每个文件的独立进度。多个包同时下载，
// 哪个先下完就先校验保存哪个，不等全部成功再统一保存。
type clientDownloadProgress struct {
	Read, Total  int64
	Stage        string // resolving|downloading|verifying
	Index, Count int    // Index 为已保存个数，Count 为共几个包
	Name         string // 各包文件名（逗号分隔）
	Files        []clientDownloadFileProgress
}

// downloadClientAPKProgress 把一个 URL 解析成“全部 .apk 资产”并并行下载到 <data>/client-apk，
// 这样一次下载就能同时拿到 full 与 wsonly 两个包（GitHub Release 里有两个 APK 时不再只下一个）。
// 各包同时下载，哪个先完成就先校验保存哪个；某个包失败不回滚已保存的包。
func (s *Server) downloadClientAPKProgress(ctx context.Context, raw string, progress func(clientDownloadProgress), onName func(string)) (string, int64, error) {
	emit := func(p clientDownloadProgress) {
		if progress != nil {
			progress(p)
		}
	}
	emit(clientDownloadProgress{Stage: "resolving"})
	select {
	case clientDownloadSem <- struct{}{}:
		defer func() { <-clientDownloadSem }()
	default:
		return "", 0, errClientDownloadBusy
	}
	if err := validateDownloadURL(ctx, raw, s.downloadAllowPrivate); err != nil {
		return "", 0, err
	}
	assets, err := resolveClientDownloadAssets(ctx, raw, s.downloadAllowPrivate)
	if err != nil {
		return "", 0, err
	}
	if len(assets) == 0 {
		return "", 0, fmt.Errorf("没有可下载的 .apk 资产")
	}
	if len(assets) > maxClientAssets {
		// Release 里资产很多时只留 BBcast 的包，不因无关资产整单失败。
		var filtered []clientAssetRef
		for _, a := range assets {
			if strings.Contains(strings.ToLower(a.Name), "bbcast") {
				filtered = append(filtered, a)
			}
		}
		if len(filtered) == 0 || len(filtered) > maxClientAssets {
			return "", 0, fmt.Errorf("APK 资产过多（%d 个），上限 %d 个", len(assets), maxClientAssets)
		}
		assets = filtered
	}
	cleanupStaleDownloadTmp(s.Cfg.ClientAPKDir)
	// 各包并行下载、独立校验保存：进度状态用一把锁保护，emit 也在
	// 锁内串行化，回调不会被多个 goroutine 并发调用。
	files := make([]clientDownloadFileProgress, len(assets))
	for i, a := range assets {
		files[i] = clientDownloadFileProgress{Name: a.Name, Total: a.Size, Stage: "downloading", Index: i + 1}
	}
	var mu sync.Mutex
	emitSnapshot := func() {
		mu.Lock()
		defer mu.Unlock()
		var read, total int64
		saved := 0
		stage := "verifying"
		names := make([]string, 0, len(files))
		for _, f := range files {
			read += f.Read
			total += f.Total
			if f.Name != "" {
				names = append(names, f.Name)
			}
			switch f.Stage {
			case "downloading":
				stage = "downloading"
			case "done":
				saved++
			}
		}
		emit(clientDownloadProgress{
			Read: read, Total: total, Stage: stage,
			Index: saved, Count: len(files),
			Name:  strings.Join(names, ", "),
			Files: append([]clientDownloadFileProgress(nil), files...),
		})
	}
	emitSnapshot()

	type result struct {
		name string
		size int64
		err  error
	}
	results := make([]result, len(assets))
	var wg sync.WaitGroup
	for i, a := range assets {
		wg.Add(1)
		go func(i int, a clientAssetRef) {
			defer wg.Done()
			assetProgress := func(read, total int64, stage string) {
				if total <= 0 {
					total = a.Size
				}
				if stage == "verifying" && total <= 0 {
					total = read
				}
				if read < 0 {
					read = 0
				}
				mu.Lock()
				files[i].Read, files[i].Total, files[i].Stage = read, total, stage
				mu.Unlock()
				emitSnapshot()
			}
			// downloadOneAsset 内部完成下载、完整性校验、fsync 与原子
			// 改名保存：哪个包先完成就先落盘，不等其他包。
			name, size, e := s.downloadOneAsset(ctx, a, assetProgress, onName)
			results[i] = result{name, size, e}
			mu.Lock()
			if e != nil {
				files[i].Stage, files[i].Error = "error", e.Error()
			} else {
				files[i].Name, files[i].Read, files[i].Total, files[i].Stage = name, size, size, "done"
			}
			mu.Unlock()
			emitSnapshot()
		}(i, a)
	}
	wg.Wait()

	var names []string
	var totalSize int64
	var errs []error
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.err)
			continue
		}
		names = append(names, r.name)
		totalSize += r.size
	}
	if totalSize >= 32<<20 {
		// 大包下载的堆页（分段缓冲/校验/ZIP 目录）主动归还 OS，
		// 不等堆 janitor 最长 1 分钟。
		go debug.FreeOSMemory()
	}
	if len(errs) > 0 {
		joined := errors.Join(errs...)
		if len(names) > 0 {
			// 已保存的包不回滚，报错明示哪些已成功、可重试补下其余。
			return strings.Join(names, ", "), totalSize,
				fmt.Errorf("%w（已成功下载 %s，其余失败，可重试补下）", joined, strings.Join(names, ", "))
		}
		return "", 0, joined
	}
	return strings.Join(names, ", "), totalSize, nil
}

// cleanupStaleDownloadTmp 清掉崩溃/断电遗留的旧下载临时文件（隐藏文件，不进包列表但占磁盘）。
func cleanupStaleDownloadTmp(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), ".download-") {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// stallReader 给响应体加停滞看门狗：连续 stallTimeout 无数据就取消请求，
// 避免连接半死不活把下载挂到总超时（2 小时）才失败。
type stallReader struct {
	r      io.Reader
	cancel context.CancelFunc
	timer  *time.Timer
}

const downloadStallTimeout = 120 * time.Second

func newStallReader(r io.Reader, cancel context.CancelFunc) *stallReader {
	return &stallReader{r: r, cancel: cancel, timer: time.AfterFunc(downloadStallTimeout, cancel)}
}

func (s *stallReader) Read(p []byte) (int, error) {
	s.timer.Reset(downloadStallTimeout)
	n, err := s.r.Read(p)
	if err != nil {
		s.timer.Stop()
	}
	return n, err
}

func (s *stallReader) stop() { s.timer.Stop() }

// retryableDownloadStatus 判断 HTTP 状态是否值得重试（限流/网关类瞬时错误）。
func retryableDownloadStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// downloadRetryDelay 计算重试等待：优先 Retry-After（封顶 30 秒），否则指数退避。
func downloadRetryDelay(resp *http.Response, attempt int) time.Duration {
	if resp != nil {
		if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
			if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
				if secs > 30 {
					secs = 30
				}
				return time.Duration(secs) * time.Second
			}
		}
	}
	return time.Duration(1<<attempt) * time.Second // 1s, 2s, 4s
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// httpErrorSnippet 读取一小段错误响应体拼进错误信息，方便定位（限流/镜像报错页等）。
func httpErrorSnippet(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s == "" {
		return ""
	}
	return "：" + s
}

// downloadSink 下载目标：临时文件（客户端下载）或内存缓冲（软件下载，
// 分段写内存、全部完成合并校验后一次性落盘，取消/失败不落盘）。
type downloadSink interface {
	io.Writer
	io.WriterAt
	io.ReaderAt
	io.ReadSeeker
	Truncate(size int64) error
}

type memDownloadSink struct {
	mu  sync.Mutex
	buf []byte
	pos int64
}

func (m *memDownloadSink) Write(b []byte) (int, error) {
	n, err := m.WriteAt(b, m.pos)
	m.pos += int64(n)
	return n, err
}
func (m *memDownloadSink) WriteAt(b []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	end := off + int64(len(b))
	if end > int64(len(m.buf)) {
		nb := make([]byte, end)
		copy(nb, m.buf)
		m.buf = nb
	}
	copy(m.buf[off:], b)
	return len(b), nil
}
func (m *memDownloadSink) ReadAt(b []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off >= int64(len(m.buf)) {
		return 0, io.EOF
	}
	n := copy(b, m.buf[off:])
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}
func (m *memDownloadSink) Read(b []byte) (int, error) {
	n, err := m.ReadAt(b, m.pos)
	m.pos += int64(n)
	return n, err
}
func (m *memDownloadSink) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		m.pos = off
	case io.SeekCurrent:
		m.pos += off
	case io.SeekEnd:
		m.mu.Lock()
		m.pos = int64(len(m.buf)) + off
		m.mu.Unlock()
	}
	return m.pos, nil
}
func (m *memDownloadSink) Truncate(size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if size < int64(len(m.buf)) {
		m.buf = m.buf[:size]
	} else if size > int64(len(m.buf)) {
		nb := make([]byte, size)
		copy(nb, m.buf)
		m.buf = nb
	}
	m.pos = 0
	return nil
}

// downloadOneAsset 下载单个 APK 直链：流式写临时文件（2 线程分段 WriteAt），
// 总大小不设上限、内存有界；校验通过后改名为最终文件。
func (s *Server) downloadOneAsset(ctx context.Context, asset clientAssetRef, progress func(read, total int64, stage string), onName func(string)) (string, int64, error) {
	return s.downloadOneAssetTo(ctx, asset, s.Cfg.ClientAPKDir, clientDownloadWorkers, progress, onName)
}

// downloadOneAssetTo 下载单个资产到指定目录，workers 为 Range 分段线程数。
func (s *Server) downloadOneAssetTo(ctx context.Context, asset clientAssetRef, dir string, workers int, progress func(read, total int64, stage string), onName func(string)) (string, int64, error) {
	return s.downloadOneAssetSink(ctx, asset, dir, workers, progress, onName, false, false)
}

// downloadOneAssetToMemory 软件下载：分段下载到内存缓冲，全部完成合并
// 校验后一次性写 dir 原始文件；取消/失败不落盘。大文件占内存，不设上限。
func (s *Server) downloadOneAssetToMemory(ctx context.Context, asset clientAssetRef, dir string, workers int, progress func(read, total int64, stage string), onName func(string)) (string, int64, error) {
	return s.downloadOneAssetSink(ctx, asset, dir, workers, progress, onName, true, false)
}

// downloadOneAssetToMemoryAny 服务端文件下载：任意文件类型，内存合并后落盘；
// 只校验声明大小/摘要与传输完整性，不做 APK/ZIP/最小体积校验。
func (s *Server) downloadOneAssetToMemoryAny(ctx context.Context, asset clientAssetRef, dir string, workers int, progress func(read, total int64, stage string), onName func(string)) (string, int64, error) {
	return s.downloadOneAssetSink(ctx, asset, dir, workers, progress, onName, true, true)
}

func (s *Server) downloadOneAssetSink(ctx context.Context, asset clientAssetRef, dir string, workers int, progress func(read, total int64, stage string), onName func(string), memory, anyFile bool) (string, int64, error) {
	downloading := func(read, total int64) {
		if progress != nil {
			progress(read, total, "downloading")
		}
	}
	target, suggested := asset.URL, asset.Name
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	if err := validateDownloadURL(reqCtx, target, s.downloadAllowPrivate); err != nil {
		return "", 0, err
	}
	c := safeDownloadClient(2*time.Hour, s.downloadAllowPrivate)
	defer closeDownloadClient(c)
	newReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		setChromeDownloadHeaders(req)
		return req, nil
	}
	// 初始请求对瞬时错误（网络抖动、429/502/503/504）重试几次，
	// 避免镜像偶发失败就整单报错要人工重下。
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, err := newReq()
		if err != nil {
			return "", 0, fmt.Errorf("下载地址无效: %w", err)
		}
		resp, err = c.Do(req)
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		retryable := err != nil && ctx.Err() == nil && reqCtx.Err() == nil &&
			!strings.Contains(err.Error(), "已拒绝")
		var delay time.Duration
		var failErr error
		if err != nil {
			failErr = fmt.Errorf("下载失败: %w", err)
			delay = downloadRetryDelay(nil, attempt)
		} else {
			retryable = retryableDownloadStatus(resp.StatusCode)
			delay = downloadRetryDelay(resp, attempt)
			failErr = fmt.Errorf("下载失败：HTTP %d%s", resp.StatusCode, httpErrorSnippet(resp))
			resp.Body.Close()
		}
		if !retryable || attempt >= 2 {
			return "", 0, failErr
		}
		if err := sleepCtx(reqCtx, delay); err != nil {
			return "", 0, failErr
		}
	}
	name := suggested
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if v := contentDispositionFilename(cd); v != "" {
			name = v
		}
	}
	if name == "" {
		final := target
		if resp.Request != nil && resp.Request.URL != nil {
			final = resp.Request.URL.String()
		}
		if u, e := url.Parse(final); e == nil {
			name = filepath.Base(u.Path)
		}
	}
	if anyFile {
		name = safeDownloadName(name)
	} else {
		name = safeAPKName(name)
	}
	if onName != nil && name != "" {
		onName(name)
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return "", 0, fmt.Errorf("下载失败：HTTP %d（未请求 Range 却返回非完整响应）", resp.StatusCode)
	}
	total := resp.ContentLength
	acceptRanges := strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
	// 首响应版本校验头是分段下载的版本基线：同大小文件在下载中途被
	// 替换时，只看 Content-Range/总大小发现不了，各段会拼成混合包。
	validators := downloadValidatorsFromHeader(resp.Header)
	finalURL := target
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	var tmp downloadSink
	var tmpFile *os.File
	var tmpName string
	if memory {
		tmp = &memDownloadSink{}
		if total > 0 {
			tmp.Truncate(0)
		}
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			resp.Body.Close()
			return "", 0, fmt.Errorf("创建升级包目录失败: %w", err)
		}
		f, err := os.CreateTemp(dir, ".download-*")
		if err != nil {
			resp.Body.Close()
			return "", 0, fmt.Errorf("创建临时文件失败: %w", err)
		}
		tmpFile, tmp, tmpName = f, f, f.Name()
	}
	fail := func(err error) (string, int64, error) {
		if tmpFile != nil {
			tmpFile.Close()
			os.Remove(tmpName)
		}
		return "", 0, err
	}
	var size int64
	// 多线程分段：文件够大且服务端支持 Range 时按 workers 线程并行流式写临时文件。
	// 分段失败不整单失败：镜像/CDN 宣称支持 Range 却实际拒绝、或重定向后的
	// 签名直链绕过镜像不可达都很常见，此时退回单流从原始地址重下。
	if acceptRanges && total >= 4<<20 {
		resp.Body.Close()
		if err := tmp.Truncate(total); err != nil {
			return fail(fmt.Errorf("创建临时文件失败: %w", err))
		}
		if err := downloadRangedToFile(reqCtx, c, finalURL, total, tmp, workers, validators, downloading); err != nil {
			if reqCtx.Err() != nil {
				return fail(err)
			}
			n, e := downloadSingleStream(reqCtx, c, target, tmp, downloading)
			if e != nil {
				return fail(fmt.Errorf("分段下载失败（%v），单流重试也失败: %w", err, e))
			}
			size = n
		} else {
			size = total
		}
	} else {
		sr := newStallReader(resp.Body, cancel)
		pw := &clientDownloadProgressWriter{w: tmp, total: total, cb: downloading}
		n, e := io.Copy(pw, sr)
		sr.stop()
		resp.Body.Close()
		if e != nil {
			if reqCtx.Err() != nil && ctx.Err() == nil {
				return fail(fmt.Errorf("下载停滞超过 %s 或超时，已中断", downloadStallTimeout))
			}
			return fail(fmt.Errorf("下载失败: %w", e))
		}
		size = n
	}
	// 字节下完不等于完成：后面还有大小/摘要/ZIP 校验与 fsync 落盘，
	// NAS 硬盘上可能要几十秒，先明示校验阶段，避免界面卡在下载 100%。
	if progress != nil {
		progress(size, total, "verifying")
	}
	if !anyFile {
		if size < 1024 {
			return fail(fmt.Errorf("下载内容过小（%d 字节），不像是 APK", size))
		}
		head := make([]byte, 2)
		if _, err := tmp.ReadAt(head, 0); err != nil || head[0] != 'P' || head[1] != 'K' {
			return fail(fmt.Errorf("下载内容不是 APK（ZIP）文件"))
		}
	}
	// 完整性：与 Release 资产声明的大小/摘要核对（有则必查），
	// 并验证 ZIP 中央目录可读，截断/分段错位写坏的包在这里拦下，
	// 不把坏包留到推送安装时才暴露。
	if (asset.Size > 0 || (anyFile && asset.Size == 0 && asset.Digest != "")) && size != asset.Size {
		return fail(fmt.Errorf("下载不完整：%d/%d 字节", size, asset.Size))
	}
	if total > 0 && size != total {
		return fail(fmt.Errorf("下载不完整：%d/%d 字节", size, total))
	}
	if want := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(asset.Digest)), "sha256:"); want != "" {
		h := sha256.New()
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return fail(fmt.Errorf("校验安装包失败: %w", err))
		}
		if _, err := io.Copy(h, tmp); err != nil {
			return fail(fmt.Errorf("校验安装包失败: %w", err))
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			return fail(fmt.Errorf("文件校验和不匹配（期望 %s，实际 %s），已丢弃", want, got))
		}
	}
	if !anyFile {
		if _, err := zip.NewReader(tmp, size); err != nil {
			return fail(fmt.Errorf("下载内容 ZIP 结构损坏（可能下载不完整）: %w", err))
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	final := filepath.Join(dir, name)
	if memory {
		// 内存合并完成、校验通过后一次性落盘原始文件；同目录临时文件
		// 写完 fsync 再 rename，同名旧文件在新文件完整前不被破坏。
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", 0, fmt.Errorf("创建目录失败: %w", err)
		}
		mem := tmp.(*memDownloadSink)
		mem.mu.Lock()
		data := mem.buf[:size]
		f, err := os.CreateTemp(dir, ".download-*")
		if err == nil {
			_, err = f.Write(data)
		}
		mem.buf = nil // 落盘后立即清理内存缓冲
		mem.mu.Unlock()
		go debug.FreeOSMemory()
		if err == nil {
			err = f.Chmod(0o600)
		}
		if err == nil {
			err = f.Sync()
		}
		if f != nil {
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			if f != nil {
				os.Remove(f.Name())
			}
			return "", 0, fmt.Errorf("保存文件失败: %w", err)
		}
		if err := ctx.Err(); err != nil {
			os.Remove(f.Name())
			return "", 0, err
		}
		if err := os.Rename(f.Name(), final); err != nil {
			os.Remove(f.Name())
			return "", 0, fmt.Errorf("保存文件失败: %w", err)
		}
		if err := ctx.Err(); err != nil {
			os.Remove(final)
			return "", 0, err
		}
		return name, size, nil
	}
	if err := tmpFile.Sync(); err != nil {
		return fail(fmt.Errorf("保存安装包失败: %w", err))
	}
	dropFilePageCache(tmpFile)
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpName)
		return "", 0, fmt.Errorf("保存安装包失败: %w", err)
	}
	// 同名直接覆盖：临时文件与目标同目录，rename 原子替换旧文件；
	// 下载/校验失败走 fail() 只删临时文件，不破坏已有同名包。
	if err := os.Rename(tmpName, final); err != nil {
		os.Remove(tmpName)
		return "", 0, fmt.Errorf("保存安装包失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		// rename 后、返回前取消：撤掉刚落盘文件，取消不留文件
		os.Remove(final)
		return "", 0, err
	}
	invalidateAPKListCache()
	return name, size, nil
}

// downloadSingleStream 从原始地址单流重下到临时文件（分段下载失败的回退）。
func downloadSingleStream(ctx context.Context, c *http.Client, target string, tmp downloadSink, progress func(read, total int64)) (int64, error) {
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(childCtx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	setChromeDownloadHeaders(req)
	resp, err := c.Do(req)
	if err != nil {
		return 0, fmt.Errorf("下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 单流整包重下必须拿到完整响应；206 是某一段内容，不能当整包落盘。
		return 0, fmt.Errorf("下载失败：HTTP %d%s", resp.StatusCode, httpErrorSnippet(resp))
	}
	if err := tmp.Truncate(0); err != nil {
		return 0, fmt.Errorf("创建临时文件失败: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("创建临时文件失败: %w", err)
	}
	sr := newStallReader(resp.Body, cancel)
	defer sr.stop()
	pw := &clientDownloadProgressWriter{w: tmp, total: resp.ContentLength, cb: progress}
	n, err := io.Copy(pw, sr)
	if err != nil {
		if childCtx.Err() != nil && ctx.Err() == nil {
			return 0, fmt.Errorf("下载停滞超过 %s，已中断", downloadStallTimeout)
		}
		return 0, fmt.Errorf("下载失败: %w", err)
	}
	return n, nil
}

// downloadRangedToFile 按 workers 线程 Range 分段下载，流式 WriteAt 到预分配临时文件。
// parseContentRange 解析 "bytes start-end/total"，total 可为 *（返回 -1）。
func parseContentRange(v string) (start, end, total int64, ok bool) {
	m := regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`).FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return 0, 0, 0, false
	}
	start, _ = strconv.ParseInt(m[1], 10, 64)
	end, _ = strconv.ParseInt(m[2], 10, 64)
	total = -1
	if m[3] != "*" {
		total, _ = strconv.ParseInt(m[3], 10, 64)
	}
	return start, end, total, true
}

// downloadValidators 远程文件版本校验头。ETag 可为弱校验（W/ 前缀），
// Last-Modified 为 HTTP 日期；两者都保存并逐段核对。
type downloadValidators struct {
	etag         string
	lastModified string
}

func downloadValidatorsFromHeader(h http.Header) downloadValidators {
	return downloadValidators{
		etag:         strings.TrimSpace(h.Get("ETag")),
		lastModified: strings.TrimSpace(h.Get("Last-Modified")),
	}
}

// ifRange 返回可用于 If-Range 的校验值：强 ETag 优先，其次合法的
// Last-Modified 日期。弱 ETag 按 RFC 不能用于 If-Range，只做逐段
// 一致性核对；格式不合法的校验头同样不发送，避免服务端忽略 Range。
func (v downloadValidators) ifRange() string {
	if len(v.etag) >= 2 && v.etag[0] == '"' && v.etag[len(v.etag)-1] == '"' {
		return v.etag
	}
	if v.lastModified != "" {
		if _, err := http.ParseTime(v.lastModified); err == nil {
			return v.lastModified
		}
	}
	return ""
}

var (
	// errDownloadVersionChanged 分段期间远程文件已更换：不能继续拼
	// 旧段与新段，整段下载作废，由调用方单流整包重下当前版本。
	errDownloadVersionChanged = errors.New("远程文件版本已变化")
	// errDownloadRangeNotHonored 服务端对 Range 返回完整响应（200）：
	// 可能是 If-Range 不匹配（文件已更换），也可能根本不支持 Range；
	// 同样作废分段结果，单流整包重下。
	errDownloadRangeNotHonored = errors.New("服务端未按 Range 返回分段")
)

func isFatalRangedError(err error) bool {
	return errors.Is(err, errDownloadVersionChanged) || errors.Is(err, errDownloadRangeNotHonored)
}

// downloadValidatorTracker 逐段核对版本校验头。基线来自首响应；
// 首响应缺某项时，以首个带该项的分段响应为基线，后续分段（含单段
// 重试）必须一致，缺失或变化都判版本已变化。首响应与全部分段都
// 无校验头时无从核对，只能靠大小/ZIP/摘要校验兜底。
type downloadValidatorTracker struct {
	mu       sync.Mutex
	expected downloadValidators
}

// ifRange 返回当前基线可用的 If-Range 值：首响应无校验头时，
// 分段响应学到的基线供后续单段重试使用。
func (t *downloadValidatorTracker) ifRange() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.expected.ifRange()
}

func (t *downloadValidatorTracker) check(h http.Header) error {
	got := downloadValidatorsFromHeader(h)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.expected.etag != "" && got.etag != t.expected.etag {
		return fmt.Errorf("%w：ETag 由 %s 变为 %s", errDownloadVersionChanged, t.expected.etag, got.etag)
	}
	if t.expected.etag == "" {
		t.expected.etag = got.etag
	}
	if t.expected.lastModified != "" && got.lastModified != t.expected.lastModified {
		return fmt.Errorf("%w：Last-Modified 由 %s 变为 %s", errDownloadVersionChanged, t.expected.lastModified, got.lastModified)
	}
	if t.expected.lastModified == "" {
		t.expected.lastModified = got.lastModified
	}
	return nil
}

func downloadRangedToFile(ctx context.Context, c *http.Client, target string, total int64, file io.WriterAt, workers int, validators downloadValidators, progress func(read, total int64)) error {
	if workers < 1 {
		workers = 1
	}
	seg := (total + int64(workers) - 1) / int64(workers)
	var readTotal atomic.Int64
	tracker := &downloadValidatorTracker{expected: validators}
	// 任一段确认版本变化/Range 未生效即取消其余分段：结果已作废，
	// 继续下载只会把新旧段混写进临时文件（单流重下前会截断，但没必要）。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		start := int64(i) * seg
		if start >= total {
			break
		}
		end := start + seg - 1
		if end >= total {
			end = total - 1
		}
		wg.Add(1)
		go func(start, end int64) {
			defer wg.Done()
			// 单段失败从已下位置续传重试，避免一个连接抖动废掉整包。
			var n int64
			var lastErr error
			for attempt := 0; attempt < 3 && n < end-start+1; attempt++ {
				if attempt > 0 {
					if err := sleepCtx(ctx, downloadRetryDelay(nil, attempt-1)); err != nil {
						errCh <- err
						return
					}
				}
				m, err := downloadRangeOnce(ctx, c, target, start+n, end, total, file, tracker, func(got int64) {
					done := readTotal.Add(got)
					if progress != nil {
						progress(done, total)
					}
				})
				n += m
				lastErr = err
				if err == nil {
					break
				}
				if isFatalRangedError(err) {
					// 版本已变/Range 未生效：重试同一段只会再拿到新版本
					// 内容与旧段拼接，立即停并取消其余分段。
					cancel()
					break
				}
				if ctx.Err() != nil {
					break
				}
			}
			if n != end-start+1 {
				if lastErr != nil {
					errCh <- lastErr
				} else {
					errCh <- fmt.Errorf("分段下载不完整：%d/%d", n, end-start+1)
				}
			}
		}(start, end)
	}
	wg.Wait()
	close(errCh)
	var firstErr error
	for e := range errCh {
		if e == nil {
			continue
		}
		if isFatalRangedError(e) {
			return e // 版本变化原因优先于被取消的其余分段错误
		}
		if firstErr == nil {
			firstErr = e
		}
	}
	return firstErr
}

// downloadRangeOnce 下载一个 Range 区间并 WriteAt 落盘，返回本次已写字节数。
// 每段（含单段续传重试）都带 If-Range 并核对响应校验头：文件同大小
// 更换时服务端应回 200 或新校验头，两者都作废整段下载走单流整包，
// 绝不把新版本段拼进旧版本文件。
func downloadRangeOnce(ctx context.Context, c *http.Client, target string, start, end, total int64, file io.WriterAt, tracker *downloadValidatorTracker, onBytes func(int64)) (int64, error) {
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(childCtx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	setChromeDownloadHeaders(req)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	if ifRange := tracker.ifRange(); ifRange != "" {
		req.Header.Set("If-Range", ifRange)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, fmt.Errorf("分段下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return 0, fmt.Errorf("%w：HTTP 200（If-Range 不匹配或服务端不支持 Range）", errDownloadRangeNotHonored)
	}
	if resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("分段下载失败：HTTP %d%s", resp.StatusCode, httpErrorSnippet(resp))
	}
	if err := tracker.check(resp.Header); err != nil {
		return 0, err
	}
	// 校验服务端返回的确实是请求的区间，错位内容不能默默写进文件。
	// Content-Range 缺失/不符同样作废分段走单流，不猜区间。
	cr := resp.Header.Get("Content-Range")
	cs, ce, ct, ok := parseContentRange(cr)
	if !ok || cs != start || ce != end || (ct >= 0 && ct != total) {
		return 0, fmt.Errorf("%w：分段区间不匹配，请求 %d-%d/%d，返回 %q", errDownloadRangeNotHonored, start, end, total, cr)
	}
	sr := newStallReader(resp.Body, cancel)
	defer sr.stop()
	buf := make([]byte, 256<<10)
	var n int64
	for n < end-start+1 {
		want := buf
		if remain := end - start + 1 - n; remain < int64(len(want)) {
			want = want[:remain]
		}
		m, e := sr.Read(want)
		if m > 0 {
			if _, we := file.WriteAt(want[:m], start+n); we != nil {
				return n, fmt.Errorf("写入临时文件失败: %w", we)
			}
			n += int64(m)
			if onBytes != nil {
				onBytes(int64(m))
			}
		}
		if e != nil {
			if e == io.EOF {
				break
			}
			if childCtx.Err() != nil && ctx.Err() == nil {
				return n, fmt.Errorf("分段下载停滞超过 %s，已中断", downloadStallTimeout)
			}
			return n, fmt.Errorf("分段下载失败: %w", e)
		}
	}
	if n != end-start+1 {
		return n, fmt.Errorf("分段下载不完整：%d/%d", n, end-start+1)
	}
	return n, nil
}

type clientDownloadProgressWriter struct {
	w     io.Writer
	total int64
	n     int64
	cb    func(read, total int64)
}

func (w *clientDownloadProgressWriter) Write(b []byte) (int, error) {
	n, err := w.w.Write(b)
	if n > 0 {
		w.n += int64(n)
		if w.cb != nil {
			w.cb(w.n, w.total)
		}
	}
	return n, err
}

type clientDownloadJob struct {
	ID string
	// Owner 发起者租户：同租户不同用户/浏览器共享可见进度且任一端
	// 可取消（客户端下载是服务端下载，不绑发起浏览器），跨租户
	// 不可见不可取消。SessionHash 为发起会话 sess.Token 的 sha256
	// （勿存明文、勿下发）：只用于 mine 标发起者，不决定取消权。
	Owner       string
	SessionHash string
	Status      string // downloading | done | error | canceled
	Stage       string // resolving | downloading | verifying | done | error | canceled
	Index       int    // 已保存个数（未知为 0）
	Count       int    // 共几个包（未知为 0）
	Name        string
	Files       []clientDownloadFileProgress // 各文件独立进度
	Error       string
	Read        int64
	Total       int64
	Size        int64
	Speed       int64 // bytes/s
	Started     time.Time
	Updated     time.Time
	Cancel      context.CancelFunc

	// 速度采样基线，与显示用的 Read 分开：进度回调远密于采样间隔
	// （每次 Write 都回调），若共用 Read，采样间隔内的回调会把 Read
	// 推到最新，下次采样分子只剩最后几毫秒的增量、分母却是整个
	// 采样间隔，速度被严重低估（已下载量跑得快、速度显示很慢）。
	speedRead int64
	speedAt   time.Time
}

type clientDownloadJobStore struct {
	mu   sync.Mutex
	jobs map[string]*clientDownloadJob
}

var clientDownloadJobs = &clientDownloadJobStore{jobs: make(map[string]*clientDownloadJob)}

func newClientDownloadJobID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// clientDownloadOwner 由会话生成任务 owner：只取 tenant。
// 客户端下载是租户级共享任务（同租户不同用户/浏览器看进度且
// 任一端可取消）；跨租户不可见不可取消不可查。
func clientDownloadOwner(sess *auth.Session) string {
	if sess == nil {
		return ""
	}
	return sess.TenantID
}

// mine 是否本会话发起（前端 mine 标记；取消权按同租户，不看 mine）。
func (j clientDownloadJob) mine(sess *auth.Session) bool {
	return browserIdentityOf(sess).mine(j.Owner, j.SessionHash)
}

// create 在并发上限内创建任务并记录 owner（tenant）与发起会话哈希；已满返回 nil。
func (s *clientDownloadJobStore) create(owner, sessionHash string) *clientDownloadJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := 0
	for id, old := range s.jobs {
		if time.Since(old.Updated) > 30*time.Minute && old.Status != "downloading" {
			delete(s.jobs, id)
			continue
		}
		if old.Status == "downloading" {
			running++
		}
	}
	if running >= maxClientDownloadJobs {
		return nil
	}
	j := &clientDownloadJob{ID: newClientDownloadJobID(), Owner: owner, SessionHash: sessionHash, Status: "downloading", Stage: "resolving", Started: time.Now(), Updated: time.Now()}
	s.jobs[j.ID] = j
	return j
}

func (s *clientDownloadJobStore) progress(id string, p clientDownloadProgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || j.Status != "downloading" {
		return
	}
	now := time.Now()
	// Read/Total 为各并行文件的聚合，按聚合增量算总速度（全部线程
	// 合计）。采样基线 speedRead/speedAt 只在采样时推进，间隔内的
	// 回调只更新显示 Read、不动基线，分子才是整个采样间隔的增量。
	if p.Stage == "downloading" {
		switch {
		case j.speedAt.IsZero() || p.Read < j.speedRead:
			// 首次采样，或分段失败退单流重下聚合 Read 回退：重建基线。
			j.speedRead, j.speedAt = p.Read, now
			if p.Read < j.Read {
				j.Speed = 0
			}
		default:
			if dt := now.Sub(j.speedAt).Seconds(); dt >= 0.2 {
				j.Speed = int64(float64(p.Read-j.speedRead) / dt)
				j.speedRead, j.speedAt = p.Read, now
			}
		}
	} else {
		j.Speed = 0
		j.speedRead, j.speedAt = p.Read, now
	}
	j.Updated = now
	j.Read = p.Read
	j.Total = p.Total
	if p.Name != "" {
		j.Name = p.Name
	}
	if len(p.Files) > 0 {
		j.Files = append([]clientDownloadFileProgress(nil), p.Files...)
	}
	j.Stage, j.Index, j.Count = p.Stage, p.Index, p.Count
}

func (s *clientDownloadJobStore) setName(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil && name != "" {
		j.Name = name
		j.Updated = time.Now()
	}
}

func (s *clientDownloadJobStore) done(id, name string, size int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 只从 downloading 迁移：已取消不被迟到的完成覆盖回 done。
	if j := s.jobs[id]; j != nil && j.Status == "downloading" {
		j.Status, j.Stage, j.Name, j.Size, j.Speed = "done", "done", name, size, 0
		// Read/Total 为各文件聚合，Size 为全部包合计。
		if j.Total <= 0 {
			j.Read, j.Total = size, size
		} else if j.Read > j.Total {
			j.Read = j.Total
		}
		for i := range j.Files {
			j.Files[i].Stage = "done"
			if j.Files[i].Total > 0 {
				j.Files[i].Read = j.Files[i].Total
			}
		}
		j.Index = j.Count
		j.Updated = time.Now()
	}
}

func (s *clientDownloadJobStore) fail(id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 只从 downloading 迁移：取消后下载 goroutine 返回的 context
	// 错误不得把 canceled 覆盖回 error。
	if j := s.jobs[id]; j != nil && j.Status == "downloading" {
		j.Status, j.Stage, j.Error, j.Speed = "error", "error", err.Error(), 0
		j.Updated = time.Now()
	}
}

func (s *clientDownloadJobStore) setCancel(id string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil {
		j.Cancel = cancel
	}
}

// cancelFor 取消正在进行的下载任务；成功返回 true。同租户任一
// 浏览器/用户可取消（服务端下载，不绑发起浏览器）；跨租户与
// 不存在同等对待，返回 false 且不触发任务取消。
func (s *clientDownloadJobStore) cancelFor(id string, sess *auth.Session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || j.Status != "downloading" ||
		sess == nil || sess.TenantID == "" || j.Owner != sess.TenantID {
		return false
	}
	if j.Cancel != nil {
		j.Cancel()
	}
	j.Status, j.Stage, j.Error, j.Speed, j.Updated = "canceled", "canceled", "已取消", 0, time.Now()
	return true
}

// getFor 只返回同租户任务快照；跨租户任务视为不存在。
func (s *clientDownloadJobStore) getFor(id, owner string) (clientDownloadJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if owner == "" || j == nil || j.Owner != owner {
		return clientDownloadJob{}, false
	}
	out := *j
	out.Files = append([]clientDownloadFileProgress(nil), j.Files...)
	// 停滞时没有新回调刷新 Speed，按基线现算：分子不再增长、分母
	// 继续变大，速度自然衰减，不会冻结在停滞前的数值。
	if out.Status == "downloading" && out.Stage == "downloading" && !j.speedAt.IsZero() && out.Read >= j.speedRead {
		if dt := time.Since(j.speedAt).Seconds(); dt >= 0.2 {
			out.Speed = int64(float64(out.Read-j.speedRead) / dt)
		}
	}
	return out, true
}

// listActiveFor 返回同租户进行中的下载任务快照（按开始时间排序），
// 供共享状态接口让同租户其他用户/浏览器也能看到进度（mine 另判）；
// 跨租户任务不列、已结束任务不列。快照含 SessionHash 仅供服务端判 mine，
// 调用方下发前必须只取 mine bool、不得序列化哈希。
func (s *clientDownloadJobStore) listActiveFor(owner string) []clientDownloadJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]clientDownloadJob, 0, len(s.jobs))
	for _, j := range s.jobs {
		if owner == "" || j.Owner != owner || j.Status != "downloading" {
			continue
		}
		cp := *j
		cp.Files = append([]clientDownloadFileProgress(nil), j.Files...)
		cp.Cancel = nil
		out = append(out, cp)
	}
	sort.Slice(out, func(i, k int) bool {
		if !out[i].Started.Equal(out[k].Started) {
			return out[i].Started.Before(out[k].Started)
		}
		return out[i].ID < out[k].ID
	})
	return out
}

// startClientDownloadJob 启动后台下载并立刻返回任务 ID；页面轮询 status 获取进度和速度。
// sess 决定任务 owner（租户）与发起会话：同租户共享看进度且任一端可取消，
// 跨租户不可见不可取消。
func (s *Server) startClientDownloadJob(raw string, sess *auth.Session) (string, bool) {
	job := clientDownloadJobs.create(clientDownloadOwner(sess), browserIdentityOf(sess).sessionHash)
	if job == nil {
		return "", false
	}
	// 与单包下载超时对齐：慢速网络下 full+wsonly 两包并行下载，30 分钟会误杀。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	clientDownloadJobs.setCancel(job.ID, cancel)
	go func() {
		defer cancel()
		name, size, err := s.downloadClientAPKProgress(ctx, raw, func(p clientDownloadProgress) {
			clientDownloadJobs.progress(job.ID, p)
		}, func(name string) {
			clientDownloadJobs.setName(job.ID, name)
		})
		if err != nil {
			clientDownloadJobs.fail(job.ID, err)
			return
		}
		clientDownloadJobs.done(job.ID, name, size)
	}()
	return job.ID, true
}

// handleClientDownloadStart 异步下载入口。
func (s *Server) handleClientDownloadStart(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	raw := strings.TrimSpace(req.URL)
	if raw == "" {
		raw = strings.TrimSpace(s.Cfg.ClientAPKURL)
	}
	if raw == "" {
		writeErr(w, http.StatusUnprocessableEntity, "请填写客户端 APK 下载地址，或在服务端设置 CLIENT_APK_URL")
		return
	}
	if err := validateDownloadURL(r.Context(), raw, s.downloadAllowPrivate); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	id, ok := s.startClientDownloadJob(raw, sess)
	if !ok {
		writeErr(w, http.StatusTooManyRequests, errClientDownloadBusy.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// handleClientDownloadStatus 返回异步下载任务进度：同租户可查并带 mine，跨租户 404。
func (s *Server) handleClientDownloadStatus(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	j, ok := clientDownloadJobs.getFor(id, clientDownloadOwner(sess))
	if !ok {
		writeErr(w, http.StatusNotFound, "任务不存在或已过期")
		return
	}
	files := make([]map[string]any, 0, len(j.Files))
	for _, f := range j.Files {
		files = append(files, map[string]any{
			"name": f.Name, "read": f.Read, "total": f.Total,
			"stage": f.Stage, "index": f.Index, "error": f.Error,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": j.ID, "status": j.Status, "name": j.Name, "error": j.Error, "mine": j.mine(sess),
		"read": j.Read, "total": j.Total, "size": j.Size, "speed": j.Speed,
		"stage": j.Stage, "index": j.Index, "count": j.Count, "files": files,
	})
}

// handleClientDownloadCancel 取消正在进行的下载任务：同租户任一端
// 可取消，跨租户 ok=false 且任务继续。
func (s *Server) handleClientDownloadCancel(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	ok := clientDownloadJobs.cancelFor(id, sess)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
}

// clientAssetRef 是一个可下载的 APK 资产（文件名 + 直链 + 声明大小/摘要）。
type clientAssetRef struct {
	Name   string
	URL    string
	Size   int64  // GitHub API 声明的大小，未知为 0
	Digest string // GitHub API 声明的 sha256 摘要，未知为空
}

// resolveClientDownloadAssets 把 URL 解析成“全部 .apk 资产”：GitHub Release 页面/镜像 → 该 release 里所有 .apk；
// 普通直链 → 单个资产。用于一次性把 full + wsonly 两个包都下下来。
func resolveClientDownloadAssets(ctx context.Context, raw string, allowPrivate bool) ([]clientAssetRef, error) {
	return resolveDownloadAssets(ctx, raw, allowPrivate, true)
}

// resolveServerFileAssets 同上但不限文件类型：GitHub Release 解析全部资产。
func resolveServerFileAssets(ctx context.Context, raw string, allowPrivate bool) ([]clientAssetRef, error) {
	return resolveDownloadAssets(ctx, raw, allowPrivate, false)
}

func resolveDownloadAssets(ctx context.Context, raw string, allowPrivate, apkOnly bool) ([]clientAssetRef, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("只支持 http/https 下载地址")
	}
	mirror := ""
	if !strings.EqualFold(u.Hostname(), "github.com") && !strings.EqualFold(u.Hostname(), "www.github.com") {
		if inner := embeddedGitHubURL(raw); inner != "" {
			if iu, e := url.Parse(inner); e == nil && githubReleasePath.MatchString(iu.Path) {
				if i := strings.Index(raw, inner); i > 0 {
					mirror = raw[:i]
				}
				raw, u = inner, iu
			}
		}
	}
	viaMirror := func(s string) string {
		if mirror != "" && strings.HasPrefix(s, "https://github.com/") {
			return mirror + s
		}
		return s
	}
	if !strings.EqualFold(u.Hostname(), "github.com") && !strings.EqualFold(u.Hostname(), "www.github.com") {
		return []clientAssetRef{{Name: "", URL: raw}}, nil
	}
	m := githubReleasePath.FindStringSubmatch(u.Path)
	if m == nil {
		return []clientAssetRef{{Name: "", URL: raw}}, nil
	}
	owner, repo := m[1], m[2]
	tag := ""
	if len(m) > 3 {
		tag, _ = url.PathUnescape(m[3])
	}
	api := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", owner, repo)
	page := fmt.Sprintf("https://github.com/%s/%s/releases/latest", owner, repo)
	if tag != "" {
		api = fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", owner, repo, url.PathEscape(tag))
		page = fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", owner, repo, url.PathEscape(tag))
	}
	// 解析顺序：镜像 API → 直连 API → 镜像页面 → 直连页面。
	// 镜像未必支持转发 api.github.com、API 未登录易被限流（60 次/小时）、
	// 直连在受限网络下不通——任一通路成功即可，全部失败才报错并汇总原因。
	type attempt struct {
		label string
		url   string
		html  bool
	}
	var attempts []attempt
	if mirror != "" {
		attempts = append(attempts, attempt{"镜像 API", mirror + api, false})
	}
	attempts = append(attempts, attempt{"GitHub API", api, false})
	if mirror != "" {
		attempts = append(attempts, attempt{"镜像页面", mirror + page, true})
	}
	attempts = append(attempts, attempt{"Release 页面", page, true})

	var errs []string
	for _, at := range attempts {
		var assets []clientAssetRef
		var err error
		if at.html {
			assets, err = githubReleaseAssetsFromHTML(ctx, at.url, owner, repo, allowPrivate, apkOnly)
		} else {
			assets, err = githubReleaseAssetsFromAPI(ctx, at.url, allowPrivate, apkOnly)
		}
		if err == nil && len(assets) > 0 {
			out := make([]clientAssetRef, 0, len(assets))
			names := make([]string, 0, len(assets))
			for _, a := range assets {
				a.URL = viaMirror(a.URL)
				out = append(out, a)
				names = append(names, a.Name)
			}
			// 只认该通路实际解析出的资产，不跨通路拼凑；日志留痕便于
			// 核对是解析少了还是下载少了。
			log.Printf("[服务端下载] %s 解析出 %d 个资产：%s", at.label, len(out), strings.Join(names, ", "))
			return out, nil
		}
		if err == nil {
			err = fmt.Errorf("没有可下载资产")
		}
		errs = append(errs, at.label+"："+err.Error())
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("解析 GitHub Release 资产失败（%s）", strings.Join(errs, "；"))
}

// githubReleaseAssetsFromAPI 从 GitHub API（直连或镜像）解析 .apk 资产。
func githubReleaseAssetsFromAPI(ctx context.Context, apiURL string, allowPrivate, apkOnly bool) ([]clientAssetRef, error) {
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if e != nil {
		return nil, e
	}
	// API 请求与文件下载区分：保留 GitHub API 必要头，不模拟浏览器。
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "BBcast-server")
	// GITHUB_TOKEN 只发给 api.github.com 本身，绝不发给用户填写的镜像域名。
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" && strings.EqualFold(req.URL.Hostname(), "api.github.com") {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	c := safeDownloadClient(60*time.Second, allowPrivate)
	defer closeDownloadClient(c)
	resp, e := c.Do(req)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d%s", resp.StatusCode, httpErrorSnippet(resp))
	}
	var rel struct {
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Size   int64  `json:"size"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("响应不是 GitHub API JSON: %w", err)
	}
	var out []clientAssetRef
	for _, a := range rel.Assets {
		if a.URL != "" && (!apkOnly || strings.HasSuffix(strings.ToLower(a.Name), ".apk")) {
			out = append(out, clientAssetRef{Name: a.Name, URL: a.URL, Size: a.Size, Digest: a.Digest})
		}
	}
	return out, nil
}

// githubReleaseAssetsFromHTML 从 release 页面（直连或镜像）解析出所有 .apk 直链。
// 链接统一还原成 https://github.com/<owner>/<repo>/releases/download/... 规范形式，
// 调用方再按需套镜像前缀，避免镜像页面里的相对链接拼错。
// GitHub 页面本身不含资产链接：资产列表是 expanded_assets 懒加载片段，
// 浏览器打开页面时再单独请求。只读主页面会解析出 0 个或不全，必须把
// 页面声明的片段一并抓来解析——这是同一页面的实际内容，不是跨通路拼凑。
func githubReleaseAssetsFromHTML(ctx context.Context, page, owner, repo string, allowPrivate, apkOnly bool) ([]clientAssetRef, error) {
	c := safeDownloadClient(60*time.Second, allowPrivate)
	defer closeDownloadClient(c)
	fetch := func(u string) ([]byte, *url.URL, error) {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if e != nil {
			return nil, nil, e
		}
		setChromeDownloadHeaders(req)
		resp, e := c.Do(req)
		if e != nil {
			return nil, nil, e
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, nil, fmt.Errorf("HTTP %d%s", resp.StatusCode, httpErrorSnippet(resp))
		}
		body, e := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if e != nil {
			return nil, nil, e
		}
		final := req.URL
		if resp.Request != nil && resp.Request.URL != nil {
			final = resp.Request.URL
		}
		return body, final, nil
	}
	body, final, e := fetch(page)
	if e != nil {
		return nil, e
	}
	seen := map[string]bool{}
	out := parseHTMLDownloadLinks(body, owner, repo, seen, nil, apkOnly)
	if frag := expandedAssetsURL(body, page, final, owner, repo); frag != "" {
		fb, _, fe := fetch(frag)
		if fe != nil {
			if len(out) == 0 {
				return nil, fmt.Errorf("expanded_assets 片段: %w", fe)
			}
		} else {
			out = parseHTMLDownloadLinks(fb, owner, repo, seen, out, apkOnly)
		}
	}
	return out, nil
}

var (
	apkHrefRe          = regexp.MustCompile(`href=["']([^"']*/releases/download/[^"']+?\.apk)(?:\?[^"']*)?["']`)
	downloadHrefRe     = regexp.MustCompile(`href=["']([^"']*/releases/download/[^"'?#]+)(?:\?[^"']*)?["']`)
	expandedAssetsRe   = regexp.MustCompile(`(?:src|href)=["']([^"']*/releases/expanded_assets/[^"']+)["']`)
	expandedAssetsPath = regexp.MustCompile(`/releases/expanded_assets/([^/?#]+)`)
)

// parseHTMLDownloadLinks 从一段 HTML 里提取 Release 下载链接并入 out（seen 去重）。
func parseHTMLDownloadLinks(body []byte, owner, repo string, seen map[string]bool, out []clientAssetRef, apkOnly bool) []clientAssetRef {
	re := downloadHrefRe
	if apkOnly {
		re = apkHrefRe
	}
	for _, mm := range re.FindAllStringSubmatch(string(body), -1) {
		link := html.UnescapeString(mm[1])
		i := strings.Index(link, "/releases/download/")
		if i < 0 {
			continue
		}
		abs := fmt.Sprintf("https://github.com/%s/%s%s", owner, repo, link[i:])
		if seen[abs] {
			continue
		}
		seen[abs] = true
		name := abs[strings.LastIndex(abs, "/")+1:]
		if un, err := url.PathUnescape(name); err == nil {
			name = un
		}
		out = append(out, clientAssetRef{Name: name, URL: abs})
	}
	return out
}

// expandedAssetsURL 从页面 HTML 找 expanded_assets 片段地址。
// 镜像页面（page 里嵌了 github.com 地址）时片段也走同一镜像前缀，
// 否则相对地址按页面最终 URL 解析。
func expandedAssetsURL(body []byte, page string, final *url.URL, owner, repo string) string {
	m := expandedAssetsRe.FindStringSubmatch(string(body))
	if m == nil {
		return ""
	}
	src := html.UnescapeString(m[1])
	if inner := embeddedGitHubURL(page); inner != "" {
		if tm := expandedAssetsPath.FindStringSubmatch(src); tm != nil {
			mirror := page[:strings.Index(page, inner)]
			return mirror + fmt.Sprintf("https://github.com/%s/%s/releases/expanded_assets/%s", owner, repo, tm[1])
		}
	}
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return src
	}
	if final == nil {
		return ""
	}
	ref, err := url.Parse(src)
	if err != nil {
		return ""
	}
	return final.ResolveReference(ref).String()
}

func embeddedGitHubURL(raw string) string {
	for _, p := range []string{"https://github.com/", "http://github.com/"} {
		if i := strings.Index(raw, p); i > 0 {
			return raw[i:]
		}
	}
	return ""
}

// contentDispositionFilename 取 Content-Disposition 文件名，优先 RFC 5987 filename*。
func contentDispositionFilename(cd string) string {
	if _, params, e := mime.ParseMediaType(cd); e == nil {
		if v := strings.TrimSpace(params["filename"]); v != "" {
			return v
		}
	}
	// Go 的 ParseMediaType 对 filename* 的处理随版本而异，手工兜底解析。
	for _, part := range strings.Split(cd, ";") {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(strings.ToLower(part), "filename*=") {
			continue
		}
		v := strings.Trim(strings.TrimSpace(part[len("filename*="):]), "\"")
		if i := strings.Index(v, "''"); i >= 0 {
			v = v[i+2:]
		}
		if un, err := url.PathUnescape(v); err == nil {
			return strings.TrimSpace(un)
		}
		return strings.TrimSpace(v)
	}
	return ""
}

// safeDownloadName 任意文件下载的文件名清洗：只取 basename、去控制字符与
// 查询串，保留扩展名和非 ASCII 名称；无可用名时给固定兜底名。
func safeDownloadName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	name = strings.TrimSpace(strings.SplitN(name, "?", 2)[0])
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || name == "/" {
		return fmt.Sprintf("download-%d", time.Now().Unix())
	}
	if strings.HasPrefix(name, ".download-") || strings.HasPrefix(name, ".upload-") {
		name = "_" + name
	}
	if len([]rune(name)) > 200 {
		ext := filepath.Ext(name)
		base := []rune(strings.TrimSuffix(name, ext))
		keep := 200 - len([]rune(ext))
		if keep < 1 {
			keep = 1
		}
		if len(base) > keep {
			base = base[:keep]
		}
		name = string(base) + ext
	}
	return name
}

func safeAPKName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	name = strings.TrimSpace(strings.SplitN(name, "?", 2)[0])
	if name == "" || name == "." || name == "/" {
		name = fmt.Sprintf("bbcast-client-%d.apk", time.Now().Unix())
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext != ".apk" {
		name = strings.TrimSuffix(name, filepath.Ext(name)) + ".apk"
	}
	base := strings.TrimSuffix(name, filepath.Ext(name))
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	base = strings.Trim(b.String(), ".-_")
	if base == "" {
		base = fmt.Sprintf("bbcast-client-%d", time.Now().Unix())
	}
	return base + ".apk"
}
