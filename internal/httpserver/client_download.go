package httpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/outproxy"
)

const (
	// maxClientDownloadJobs 并发下载任务上限（同步+异步合计），防内存/带宽被打满。
	maxClientDownloadJobs = 2
	// maxClientAssets 单次解析出的 APK 资产上限（Release 通常 full+wsonly 两个）。
	maxClientAssets = 8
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

// safeDownloadClient 返回带 SSRF 防护的 HTTP 客户端：拨号时自行解析并
// 校验 IP 后直连已校验地址（防校验后 DNS 变更的 TOCTOU/rebinding），
// 每次重定向都重新校验目标 scheme 与主机。
func safeDownloadClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	transport := &http.Transport{
		// 跟随出站代理（环境变量优先，其次群晖 DSM /etc/proxy.conf），
		// 但代理不能绕过 SSRF 校验：决定走代理前先校验下载目标为公网，
		// 重定向目标在 CheckRedirect 复检，拨号时对直连目标再复检。
		Proxy: func(req *http.Request) (*url.URL, error) {
			if !allowPrivate {
				if _, err := resolvePublicIPs(req.Context(), req.URL.Hostname(), false); err != nil {
					return nil, err
				}
			}
			return outproxy.ProxyForRequest(req)
		},
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// 走代理时拨的是代理端点（运营者配置，常见于局域网），
			// 不是下载目标，放行；目标已在 Proxy/CheckRedirect 校验。
			if outproxy.IsProxyEndpoint(addr) {
				return dialer.DialContext(ctx, network, addr)
			}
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
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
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
			// 重定向目标在拨号时还会按 IP 复检；这里先做解析校验给出明确错误。
			_, err := resolvePublicIPs(req.Context(), req.URL.Hostname(), allowPrivate)
			return err
		},
	}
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
	_, err = resolvePublicIPs(ctx, u.Hostname(), allowPrivate)
	return err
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

// downloadClientAPKProgress 把一个 URL 解析成“全部 .apk 资产”并逐个下载到 <data>/client-apk，
// 这样一次下载就能同时拿到 full 与 wsonly 两个包（GitHub Release 里有两个 APK 时不再只下一个）。
func (s *Server) downloadClientAPKProgress(ctx context.Context, raw string, progress func(read, total int64), onName func(string)) (string, int64, error) {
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
		return "", 0, fmt.Errorf("APK 资产过多（%d 个），上限 %d 个", len(assets), maxClientAssets)
	}
	var names []string
	var totalSize int64
	for _, a := range assets {
		name, size, e := s.downloadOneAsset(ctx, a.URL, a.Name, progress, onName)
		if e != nil {
			return strings.Join(names, ", "), totalSize, e
		}
		names = append(names, name)
		totalSize += size
	}
	return strings.Join(names, ", "), totalSize, nil
}

// downloadOneAsset 下载单个 APK 直链：流式写临时文件（多线程分段 WriteAt），
// 总大小不设上限、内存有界；校验通过后改名为最终文件。
func (s *Server) downloadOneAsset(ctx context.Context, target, suggested string, progress func(read, total int64), onName func(string)) (string, int64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	if err := validateDownloadURL(reqCtx, target, s.downloadAllowPrivate); err != nil {
		return "", 0, err
	}
	c := safeDownloadClient(2*time.Hour, s.downloadAllowPrivate)
	newReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "BBcast-server/client-download")
		req.Header.Set("Accept", "application/octet-stream, application/vnd.android.package-archive, */*")
		return req, nil
	}
	req, err := newReq()
	if err != nil {
		return "", 0, fmt.Errorf("下载地址无效: %w", err)
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("下载失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return "", 0, fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	name := suggested
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, e := mime.ParseMediaType(cd); e == nil {
			if v := strings.TrimSpace(params["filename"]); v != "" {
				name = v
			}
		}
	}
	if name == "" {
		if u, e := url.Parse(target); e == nil {
			name = filepath.Base(u.Path)
		}
	}
	name = safeAPKName(name)
	if onName != nil && name != "" {
		onName(name)
	}

	total := resp.ContentLength
	acceptRanges := strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
	finalURL := target
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	if err := os.MkdirAll(s.Cfg.ClientAPKDir, 0o755); err != nil {
		resp.Body.Close()
		return "", 0, fmt.Errorf("创建升级包目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(s.Cfg.ClientAPKDir, ".download-*")
	if err != nil {
		resp.Body.Close()
		return "", 0, fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	fail := func(err error) (string, int64, error) {
		tmp.Close()
		os.Remove(tmpName)
		return "", 0, err
	}
	var size int64
	// 多线程分段：文件够大且服务端支持 Range 时 8 线程并行流式写临时文件
	if acceptRanges && total >= 4<<20 {
		resp.Body.Close()
		if err := tmp.Truncate(total); err != nil {
			return fail(fmt.Errorf("创建临时文件失败: %w", err))
		}
		if err := downloadRangedToFile(reqCtx, c, finalURL, total, tmp, progress); err != nil {
			return fail(err)
		}
		size = total
	} else {
		pw := &clientDownloadProgressWriter{w: tmp, total: total, cb: progress}
		n, e := io.Copy(pw, resp.Body)
		resp.Body.Close()
		if e != nil {
			return fail(fmt.Errorf("下载失败: %w", e))
		}
		size = n
	}
	if size < 1024 {
		return fail(fmt.Errorf("下载内容过小（%d 字节），不像是 APK", size))
	}
	head := make([]byte, 2)
	if _, err := tmp.ReadAt(head, 0); err != nil || head[0] != 'P' || head[1] != 'K' {
		return fail(fmt.Errorf("下载内容不是 APK（ZIP）文件"))
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", 0, fmt.Errorf("保存安装包失败: %w", err)
	}
	final := filepath.Join(s.Cfg.ClientAPKDir, name)
	if err := os.Rename(tmpName, final); err != nil {
		os.Remove(tmpName)
		return "", 0, fmt.Errorf("保存安装包失败: %w", err)
	}
	invalidateAPKListCache()
	return name, size, nil
}

// downloadRangedToFile 8 线程 Range 分段下载，流式 WriteAt 到预分配临时文件。
func downloadRangedToFile(ctx context.Context, c *http.Client, target string, total int64, file *os.File, progress func(read, total int64)) error {
	const workers = 8
	seg := (total + workers - 1) / workers
	var readTotal atomic.Int64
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
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				errCh <- err
				return
			}
			req.Header.Set("User-Agent", "BBcast-server/client-download")
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
			resp, err := c.Do(req)
			if err != nil {
				errCh <- fmt.Errorf("分段下载失败: %w", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent {
				errCh <- fmt.Errorf("分段下载失败：HTTP %d（服务端不支持 Range）", resp.StatusCode)
				return
			}
			// 流式写临时文件对应区间，内存只占一个小缓冲
			buf := make([]byte, 256<<10)
			var n int64
			for n < end-start+1 {
				want := buf
				if remain := end - start + 1 - n; remain < int64(len(want)) {
					want = want[:remain]
				}
				m, e := resp.Body.Read(want)
				if m > 0 {
					if _, we := file.WriteAt(want[:m], start+n); we != nil {
						errCh <- fmt.Errorf("写入临时文件失败: %w", we)
						return
					}
				}
				if m > 0 {
					n += int64(m)
					done := readTotal.Add(int64(m))
					if progress != nil {
						progress(done, total)
					}
				}
				if e != nil {
					if e == io.EOF {
						break
					}
					errCh <- fmt.Errorf("分段下载失败: %w", e)
					return
				}
			}
			if n != end-start+1 {
				errCh <- fmt.Errorf("分段下载不完整：%d/%d", n, end-start+1)
			}
		}(start, end)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		if e != nil {
			return e
		}
	}
	return nil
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
	ID      string
	Status  string // downloading | done | error
	Name    string
	Error   string
	Read    int64
	Total   int64
	Size    int64
	Speed   int64 // bytes/s
	Started time.Time
	Updated time.Time
	Cancel  context.CancelFunc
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

// create 在并发上限内创建任务；已满返回 nil。
func (s *clientDownloadJobStore) create() *clientDownloadJob {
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
	j := &clientDownloadJob{ID: newClientDownloadJobID(), Status: "downloading", Started: time.Now(), Updated: time.Now()}
	s.jobs[j.ID] = j
	return j
}

func (s *clientDownloadJobStore) progress(id string, read, total int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil {
		return
	}
	now := time.Now()
	if dt := now.Sub(j.Updated).Seconds(); dt >= 0.2 {
		j.Speed = int64(float64(read-j.Read) / dt)
		j.Updated = now
	}
	j.Read = read
	if total > 0 {
		j.Total = total
	}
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
	if j := s.jobs[id]; j != nil {
		j.Status, j.Name, j.Size, j.Read, j.Total, j.Speed = "done", name, size, size, size, 0
		if j.Total < size {
			j.Total = size
		}
		j.Updated = time.Now()
	}
}

func (s *clientDownloadJobStore) fail(id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil {
		j.Status, j.Error, j.Speed = "error", err.Error(), 0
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

// cancel 取消一个正在进行的下载任务；成功返回 true。
func (s *clientDownloadJobStore) cancel(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || j.Status != "downloading" {
		return false
	}
	if j.Cancel != nil {
		j.Cancel()
	}
	j.Status, j.Error, j.Speed, j.Updated = "canceled", "已取消", 0, time.Now()
	return true
}

func (s *clientDownloadJobStore) get(id string) (clientDownloadJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil {
		return clientDownloadJob{}, false
	}
	return *j, true
}

// startClientDownloadJob 启动后台下载并立刻返回任务 ID；页面轮询 status 获取进度和速度。
func (s *Server) startClientDownloadJob(raw string) (string, bool) {
	job := clientDownloadJobs.create()
	if job == nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	clientDownloadJobs.setCancel(job.ID, cancel)
	go func() {
		defer cancel()
		name, size, err := s.downloadClientAPKProgress(ctx, raw, func(read, total int64) {
			clientDownloadJobs.progress(job.ID, read, total)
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
	id, ok := s.startClientDownloadJob(raw)
	if !ok {
		writeErr(w, http.StatusTooManyRequests, errClientDownloadBusy.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// handleClientDownloadStatus 返回异步下载任务进度。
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
	j, ok := clientDownloadJobs.get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "任务不存在或已过期")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": j.ID, "status": j.Status, "name": j.Name, "error": j.Error,
		"read": j.Read, "total": j.Total, "size": j.Size, "speed": j.Speed,
	})
}

// handleClientDownloadCancel 取消正在进行的下载任务。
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
	ok := clientDownloadJobs.cancel(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
}

// clientAssetRef 是一个可下载的 APK 资产（文件名 + 直链）。
type clientAssetRef struct {
	Name string
	URL  string
}

// resolveClientDownloadAssets 把 URL 解析成“全部 .apk 资产”：GitHub Release 页面/镜像 → 该 release 里所有 .apk；
// 普通直链 → 单个资产。用于一次性把 full + wsonly 两个包都下下来。
func resolveClientDownloadAssets(ctx context.Context, raw string, allowPrivate bool) ([]clientAssetRef, error) {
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
	if tag != "" {
		api = fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", owner, repo, url.PathEscape(tag))
	}
	apiURL := api
	if mirror != "" {
		apiURL = mirror + api
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if e == nil {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "BBcast-server")
		// GITHUB_TOKEN 只发给 api.github.com 本身，绝不发给用户填写的镜像域名。
		if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" && strings.EqualFold(req.URL.Hostname(), "api.github.com") {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, de := safeDownloadClient(30*time.Second, allowPrivate).Do(req)
		if de == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var rel struct {
					Assets []struct {
						Name string `json:"name"`
						URL  string `json:"browser_download_url"`
					} `json:"assets"`
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel) == nil {
					var out []clientAssetRef
					for _, a := range rel.Assets {
						if strings.HasSuffix(strings.ToLower(a.Name), ".apk") && a.URL != "" {
							out = append(out, clientAssetRef{Name: a.Name, URL: viaMirror(a.URL)})
						}
					}
					if len(out) > 0 {
						return out, nil
					}
				}
			}
		}
	}
	// 退回解析 HTML 里的 .apk 链接（API 限流时）
	assets, herr := githubReleaseAssetsFromHTML(ctx, owner, repo, tag, allowPrivate)
	if herr != nil {
		return nil, fmt.Errorf("解析 GitHub Release APK 失败: %w", herr)
	}
	out := make([]clientAssetRef, 0, len(assets))
	for _, a := range assets {
		out = append(out, clientAssetRef{Name: a.Name, URL: viaMirror(a.URL)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("Release 里没有 .apk 资产")
	}
	return out, nil
}

// githubReleaseAssetsFromHTML 从 release 页面解析出所有 .apk 直链。
func githubReleaseAssetsFromHTML(ctx context.Context, owner, repo, tag string, allowPrivate bool) ([]clientAssetRef, error) {
	page := fmt.Sprintf("https://github.com/%s/%s/releases/latest", owner, repo)
	if tag != "" {
		page = fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", owner, repo, url.PathEscape(tag))
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, page, nil)
	if e != nil {
		return nil, e
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 BBcast-server")
	resp, e := safeDownloadClient(30*time.Second, allowPrivate).Do(req)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, e := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if e != nil {
		return nil, e
	}
	re := regexp.MustCompile(`href="([^"]*/releases/download/[^"]+?\.apk)"`)
	var out []clientAssetRef
	for _, mm := range re.FindAllStringSubmatch(string(body), -1) {
		link := html.UnescapeString(mm[1])
		uu, e := url.Parse(link)
		if e != nil {
			continue
		}
		abs := resp.Request.URL.ResolveReference(uu).String()
		out = append(out, clientAssetRef{Name: filepath.Base(uu.Path), URL: abs})
		if len(out) > maxClientAssets {
			return nil, fmt.Errorf("APK 资产过多，上限 %d 个", maxClientAssets)
		}
	}
	return out, nil
}

// resolveClientDownload 把 GitHub release 页面/镜像页面解析成真正的 APK 下载地址。
// 普通直链原样返回；GitHub API 的 asset 名会作为建议文件名。
func resolveClientDownload(ctx context.Context, raw string, allowPrivate bool) (target, name string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "", fmt.Errorf("只支持 http/https 下载地址")
	}
	// gh-proxy.com/https://github.com/... 这类镜像：取出里面真正的 GitHub 地址再判断，
	// 同时记下镜像前缀，解析出的资产地址仍走镜像下载，避免又回到直连 GitHub。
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
		return raw, "", nil // 普通直链/镜像直链
	}
	m := githubReleasePath.FindStringSubmatch(u.Path)
	if m == nil {
		return raw, "", nil // 已经是 releases/download/... 的直链
	}
	owner, repo := m[1], m[2]
	tag := ""
	if len(m) > 3 {
		tag, _ = url.PathUnescape(m[3])
	}
	api := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", owner, repo)
	if tag != "" {
		api = fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", owner, repo, url.PathEscape(tag))
	}
	apiURL := api
	if mirror != "" {
		apiURL = mirror + api // gh-proxy 也支持代理 api.github.com，避免共享出口 IP 被限流
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if e != nil {
		return "", "", e
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "BBcast-server")
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" && strings.EqualFold(req.URL.Hostname(), "api.github.com") {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, e := safeDownloadClient(30*time.Second, allowPrivate).Do(req)
	if e == nil {
		defer resp.Body.Close()
	}
	if e != nil || resp.StatusCode != http.StatusOK {
		// GitHub API 未登录时很容易被共享出口 IP 打到 60 次/小时限流。
		// Release 页面本身是服务端渲染的，退回解析 HTML 里的 .apk 链接，默认地址无需 token 也能用。
		if u, n, he := githubReleaseFromHTML(ctx, owner, repo, tag, allowPrivate); he == nil {
			return viaMirror(u), n, nil
		}
		if e != nil {
			return "", "", fmt.Errorf("查询 GitHub 最新 Release 失败: %w", e)
		}
		return "", "", fmt.Errorf("查询 GitHub 最新 Release 失败：HTTP %d", resp.StatusCode)
	}
	var rel struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
			Size int64  `json:"size"`
		} `json:"assets"`
	}
	if e := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); e != nil {
		return "", "", fmt.Errorf("解析 GitHub Release 失败: %w", e)
	}
	var fallback string
	for _, a := range rel.Assets {
		if !strings.HasSuffix(strings.ToLower(a.Name), ".apk") || a.URL == "" {
			continue
		}
		if fallback == "" {
			fallback = a.URL
		}
		if strings.Contains(strings.ToLower(a.Name), "universal") || strings.Contains(strings.ToLower(a.Name), "arm64") {
			return viaMirror(a.URL), a.Name, nil
		}
	}
	if fallback != "" {
		for _, a := range rel.Assets {
			if a.URL == fallback {
				return viaMirror(a.URL), a.Name, nil
			}
		}
	}
	return "", "", fmt.Errorf("Release %s 里没有 .apk 资产", rel.Tag)
}

func githubReleaseFromHTML(ctx context.Context, owner, repo, tag string, allowPrivate bool) (target, name string, err error) {
	page := fmt.Sprintf("https://github.com/%s/%s/releases/latest", owner, repo)
	if tag != "" {
		page = fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", owner, repo, url.PathEscape(tag))
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, page, nil)
	if e != nil {
		return "", "", e
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 BBcast-server")
	resp, e := safeDownloadClient(30*time.Second, allowPrivate).Do(req)
	if e != nil {
		return "", "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, e := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if e != nil {
		return "", "", e
	}
	re := regexp.MustCompile(`href="([^"]*/releases/download/[^"]+?\.apk)"`)
	matches := re.FindAllStringSubmatch(string(body), -1)
	var fallback string
	for _, m := range matches {
		link := html.UnescapeString(m[1])
		u, e := url.Parse(link)
		if e != nil {
			continue
		}
		abs := resp.Request.URL.ResolveReference(u).String()
		if fallback == "" {
			fallback = abs
		}
		low := strings.ToLower(link)
		if strings.Contains(low, "universal") || strings.Contains(low, "arm64") {
			return abs, filepath.Base(u.Path), nil
		}
	}
	if fallback != "" {
		u, _ := url.Parse(fallback)
		return fallback, filepath.Base(u.Path), nil
	}
	return "", "", fmt.Errorf("Release 页面里没有 .apk 链接")
}

func embeddedGitHubURL(raw string) string {
	for _, p := range []string{"https://github.com/", "http://github.com/"} {
		if i := strings.Index(raw, p); i > 0 {
			return raw[i:]
		}
	}
	return ""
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
