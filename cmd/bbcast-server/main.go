package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/artifact"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/clientip"
	"bbcast/server/internal/config"
	"bbcast/server/internal/httpserver"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/logx"
	"bbcast/server/internal/media"
	"bbcast/server/internal/pki"
	"bbcast/server/internal/recording"
	"bbcast/server/internal/store"
	"bbcast/server/internal/transport"
	"bbcast/server/internal/turnserver"
	"bbcast/server/internal/version"
	"bbcast/server/internal/webui"
)

func main() {
	cfg := config.Parse()
	if err := clientip.Validate(cfg.TrustedProxies); err != nil {
		log.Fatalf("TRUSTED_PROXIES 配置无效: %v", err)
	}
	// 日志等级必须在最前面生效：证书校验那几行也会按等级输出
	logx.SetLevel(logx.Parse(cfg.LogLevel))
	log.Printf("BBcast Server %s 启动中（数据目录=%s）", version.String(), cfg.DataDir)

	// 证书与私钥只从「证书目录」（默认 <data>/certs）读取：server.crt（或 server.cer）+ server.key。
	// 缺失、无法解析、或两者不配对都会直接拒绝启动，绝不自动生成或覆盖——
	// 一旦静默换了一套新密钥，所有已分发客户端内置的公钥就全部作废，设备再也入不了网。
	// 放在最前面，既不产生任何数据文件，也让 docker logs 第一屏就能看到问题。
	if err := ensureSecureDir(cfg.CertDir); err != nil {
		log.Fatalf("创建证书目录失败（%s）: %v", cfg.CertDir, err)
	}
	// 兼容旧布局：证书还在数据根目录时直接读旧位置，只打一条迁移提示，不先报一次“加载失败”吓人
	certDir := cfg.CertDir
	if cfg.CertDir != cfg.DataDir && !hasCertFiles(cfg.CertDir) && hasCertFiles(cfg.DataDir) {
		log.Printf("[证书] 警告：证书仍在数据根目录（旧布局），本次已临时兼容；请把 server.crt（或 .cer）与 server.key 移到 %s 后重启", cfg.CertDir)
		certDir = cfg.DataDir
	}
	p, err := pki.Ensure(certDir)
	if err != nil {
		log.Fatalf("服务端证书不可用，拒绝启动: %v", err)
	}
	// client-apk 不启动预建：首次下载升级包时懒创建。
	if cfg.ClientAPKURL != "" {
		log.Printf("[升级包] 目录=%s 预置下载地址=%s", cfg.ClientAPKDir, cfg.ClientAPKURL)
	} else {
		log.Printf("[升级包] 目录=%s（未预置 CLIENT_APK_URL，可在设备管理页临时填写）", cfg.ClientAPKDir)
	}

	st, err := store.Load(cfg.DataDir)
	if err != nil {
		log.Fatalf("加载数据失败: %v", err)
	}

	// 应急恢复：账号密码遗失且无法登录时，用 BBCAST_RESET_USERS=1 一次性清空账号（同一数据目录只清一次）。
	if os.Getenv("BBCAST_RESET_USERS") == "1" {
		marker := filepath.Join(cfg.DataDir, ".users-reset")
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			if err := st.ResetUsers(); err == nil {
				log.Printf("已按 BBCAST_RESET_USERS 清空本地账号，回到初始化状态")
			}
			_ = os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)), 0o600)
		}
	}

	// 首次使用：若库中没有账号，且未用 -admin-pass 预置，则进入 /setup 向导，由使用者自行设置管理员账号密码
	if st.UserCount() == 0 {
		if cfg.AdminPass != "" {
			if len(cfg.AdminPass) < auth.MinPasswordLen {
				log.Fatalf("-admin-pass 至少 %d 位", auth.MinPasswordLen)
			}
			salt, hash, err := auth.HashPassword(cfg.AdminPass)
			if err != nil {
				log.Fatalf("生成密码失败: %v", err)
			}
			u := store.User{
				ID: store.NewID(), TenantID: "tenant-default", Username: cfg.AdminUser,
				PwdHash: hash, Salt: salt, Role: "owner", CreatedAt: time.Now(),
			}
			if _, err := st.CreateFirstUser(u); err != nil {
				log.Fatalf("创建管理员失败: %v", err)
			}
			log.Printf("已按 -admin-pass 初始化默认租户 tenant-default 与管理员 %q", cfg.AdminUser)
		} else {
			log.Printf("首次使用：当前没有任何账号，请用浏览器打开 /setup 页面创建管理员账号与密码")
		}
	}

	// 统一临时目录 <data>/tmp：中转/推送分片/录音临时/预览溢出共用，懒创建不预建。
	relayTmp := filepath.Join(cfg.DataDir, "tmp")
	art, err := artifact.New(filepath.Join(cfg.DataDir, "artifacts"), relayTmp)
	if err != nil {
		log.Fatalf("初始化制品目录失败: %v", err)
	}

	// 历史孤儿制品：旧版本删设备/删推送记录只删记录、制品元数据与本体残留至今，
	// 启动时清掉已无推送引用的落库制品（同 sha 仍被引用则保留本体）。
	for _, a := range st.PruneOrphanPersistedArtifacts() {
		if !st.ArtifactSHAReferenced(a.SHA256, a.ID) {
			art.Remove(a.SHA256)
		}
		log.Printf("[制品] 已清理无推送引用的历史残留制品 %s", a.Name)
	}

	mediaStore, err := media.New(filepath.Join(cfg.DataDir, "media"), relayTmp, st.DB())
	if err != nil {
		log.Fatalf("初始化媒体目录失败: %v", err)
	}

	authMgr := auth.NewManager(24 * time.Hour)
	h := hub.New()
	web := webui.New(cfg.WebAssets)
	web.Version = version.String()
	agentSrv := &agent.Server{St: st, H: h, Sign: p.Sign, ArtifactAvailable: func(artifactID string) bool {
		artRec, ok := st.ArtifactByID(artifactID)
		return ok && art.Exists(artRec.SHA256)
	}, CertTransition: func() ([]agent.CertStep, bool) {
		steps, ok := p.Transition()
		out := make([]agent.CertStep, 0, len(steps))
		for _, st := range steps {
			out = append(out, agent.CertStep{CertPEM: st.CertPEM, Sig: st.Sig})
		}
		return out, ok
	}}

	log.Printf("[RTC] 启动检查：RTC_ENABLED=%v 信令=WSS（网页与设备 /agent 复用 %s）；TURN_ENABLED=%v TURN_PUBLIC_IP=%q TURN_PORT=%d relay=%d-%d",
		cfg.RTCEnabled, cfg.Addr, cfg.TURNEnabled, cfg.TURNPublicIP, cfg.TURNPort, cfg.TURNMinPort, cfg.TURNMaxPort)
	turnSrv, err := turnserver.New(turnserver.Config{
		// RTC 全局开关关（或 webrtc 管道关）时 TURN 不启动、容器内不监听（compose 端口映射保留但无监听）。
		Enabled:  cfg.TURNEnabled && cfg.EffectiveRTC(),
		Port:     cfg.TURNPort,
		PublicIP: cfg.TURNPublicIP,
		Realm:    cfg.TURNRealm,
		Secret:   cfg.TURNSecret,
		CredTTL:  cfg.TURNCredTTL,
		MinPort:  cfg.TURNMinPort,
		MaxPort:  cfg.TURNMaxPort,
	})
	if err != nil {
		log.Fatalf("TURN 初始化失败: %v", err)
	}
	defer turnSrv.Close()
	switch {
	case !cfg.RTCEnabled:
		log.Printf("[RTC] 已关闭（RTC_ENABLED=false）：WebRTC 信令/ICE/TURN 全不启用、容器内不监听 TURN（compose 端口映射保留但无监听），实时画面走 WS 中继；改环境变量 RTC_ENABLED=true 并重启恢复")
	case !cfg.PipelineWebRTC:
		log.Printf("[RTC] 已关闭（PIPELINE_WEBRTC=false）：WebRTC 信令/ICE/TURN 全不启用、容器内不监听 TURN（compose 端口映射保留但无监听），实时画面走 WS 中继")
	case !cfg.TURNEnabled:
		log.Printf("[RTC] TURN 已关闭（TURN_ENABLED=false），只下发 STUN；对称 NAT/运营商网络会回退 WS")
	case turnSrv.InitError() != "":
		log.Printf("[RTC] TURN 未启动：%s；服务继续运行，只下发 STUN；健康检查/下发 ICE 配置时重试初始化，DNS 恢复后自动启用", turnSrv.InitError())
	case !turnSrv.Enabled():
		log.Printf("[RTC] TURN 未启动：TURN_PUBLIC_IP 为空，只下发 STUN；跨对称 NAT/运营商网络会回退 WS。设置 TURN_PUBLIC_IP 并放行 UDP/TCP %d 与 relay 端口 %d-%d 可启用中转", cfg.TURNPort, cfg.TURNMinPort, cfg.TURNMaxPort)
	default:
		log.Printf("[RTC] TURN 监听已建立：udp/tcp :%d，公网 relay %s，relay 端口 %d-%d", cfg.TURNPort, cfg.TURNPublicIP, cfg.TURNMinPort, cfg.TURNMaxPort)
		// 单 docker-compose.yml 已发布 TURN 端口；服务端无法感知宿主机端口
		// 是否真正映射/放行（host 网络/SPK 不经 compose 映射），启动时明说提醒核对。
		log.Printf("[RTC] 注意：bridge 部署用单 docker-compose.yml 启动即发布 TURN 端口，仍须在路由器/防火墙放行 %d 与 relay %d-%d（UDP+TCP），否则跨网中继不可用。host 网络与群晖 SPK 不受此影响", cfg.TURNPort, cfg.TURNMinPort, cfg.TURNMaxPort)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		checks, checkErr := turnSrv.SelfCheck(ctx)
		cancel()
		for _, c := range checks {
			log.Printf("[RTC] TURN 自检通过：%s relay=%s", c.Family, c.Relay)
		}
		if checkErr != nil {
			log.Printf("[RTC] TURN 自检失败：%v（信令与 STUN 不受影响，但 TURN 中转可能不可用；bridge 部署先核对单 docker-compose.yml 端口映射、路由器/防火墙是否放行）", checkErr)
		} else {
			log.Printf("[RTC] TURN 自检通过：临时凭据认证、UDP relay 分配均正常；公网端口映射/防火墙仍需从外网验证")
		}
	}

	rec, err := recording.New(recording.DefaultDir(cfg.DataDir), mediaStore)
	if err != nil {
		log.Fatalf("录音存储初始化失败: %v", err)
	}
	agentSrv.AudioSink = rec
	agentSrv.OnCertRotated = httpserver.MarkCertRotated
	agentSrv.DiagLogLines = cfg.DiagLogLines
	agentSrv.RTCDisabled = !cfg.EffectiveRTC()
	agentSrv.TrustedProxies = cfg.TrustedProxies
	log.Printf("[录音] 服务端录音临时目录=%s，成品保存到媒体库", recording.DefaultDir(cfg.DataDir))

	// 传输管道注册器：每个通道可独立启用/禁用
	transportReg := transport.NewRegistry()
	transportReg.Register(transport.Wrap(transport.NewSignalingPipeline(cfg.PipelineSignaling), cfg.PipelineSignaling))
	transportReg.Register(transport.Wrap(transport.NewMediaPipeline(cfg.PipelineMedia), cfg.PipelineMedia))
	transportReg.Register(transport.Wrap(transport.NewFilePipeline(cfg.PipelineFile), cfg.PipelineFile))
	transportReg.Register(transport.Wrap(transport.NewWebRTCPipeline(cfg.EffectiveRTC()), cfg.EffectiveRTC()))
	if err := transportReg.Start(); err != nil {
		log.Fatalf("传输管道启动失败: %v", err)
	}
	defer transportReg.Stop()
	log.Printf("[传输] 管道状态：signaling=%v media=%v file=%v webrtc=%v（RTC_ENABLED=%v）",
		cfg.PipelineSignaling, cfg.PipelineMedia, cfg.PipelineFile, cfg.EffectiveRTC(), cfg.RTCEnabled)

	srv := &httpserver.Server{
		Cfg: cfg, St: st, H: h, Auth: authMgr, Login: httpserver.NewLoginLimiter(), Pki: p, Art: art, Media: mediaStore, Rec: rec, Web: web, Agent: agentSrv, Turn: turnSrv,
		Transport: transportReg,
	}
	// 设备上线推送离线期间的待发通知（落库队列，见 httpserver.DeliverPendingNotify）。
	agentSrv.OnNotifyClosed = srv.MarkNotifyClosed
	rec.OnAutoStop = srv.OnServerRecordingAutoStop
	agentSrv.OnDeviceOnline = srv.DeliverPendingNotify
	// 服务端录屏 kind=5 帧进录制会话缓冲；断线清 server 会话。
	agentSrv.ScreenRecordSink = srv
	agentSrv.OnDeviceOffline = srv.OnScreenRecordDeviceOffline
	// 握手同步序列内重发推送删除墓碑（push_cancel 之后、push_sync_done
	// 标记帧之前同步入队，见 agent.Server.OnReplayPushes）。
	agentSrv.OnReplayPushes = srv.ReplayDeletedPushes
	// 推送终态定内存制品释放：成功立即落 tmp、失败保留 10 分钟再落。
	agentSrv.OnPushTerminal = srv.OnPushTerminal
	// 上传任务/租约只存在内存：进程重启后旧任务全部作废，上次留下的临时分片也必须清掉，
	// 客户端不能用旧 uploadId/offset 续传，只能重新发起命令从头上传。
	httpserver.SetRelayTmpDir(relayTmp)
	if n := httpserver.CleanupOrphanMediaUploads(); n > 0 {
		log.Printf("[临时] 已清理上次进程遗留的临时文件 %d 个", n)
	}
	cleanupLegacyTmpDirs(cfg.DataDir)
	httpserver.StartMediaLeaseJanitor()
	startHeapJanitor()
	// 服务重启后恢复未结束的轨迹采样；轨迹的采样/落库都在服务端，不依赖浏览器。
	srv.ResumeTracks()

	// 同一端口「HTTP + HTTPS 自适应」：反代用 http 回源、或直接 https 访问、或明文 http 访问，都能正常服务，
	// 从根上避免出现 "Client sent an HTTP request to an HTTPS server"（TLS 监听收到明文）这类协议不匹配问题。
	tlsCfg := &tls.Config{GetCertificate: p.GetCertificate, MinVersion: tls.VersionTLS12}
	log.Printf("启动完成：数据目录=%s 监听=%s 证书=%s 日志等级=%s（请求访问日志仅 debug 输出，用 LOG_LEVEL=debug 打开）",
		cfg.DataDir, cfg.Addr, p.CertPath(), logx.Name(logx.Get()))
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveDual(accessLog(srv, cfg.TrustedProxies), cfg.Addr, tlsCfg)
	}()

	if strings.HasPrefix(cfg.Addr, "0.0.0.0:") {
		log.Printf("提示：-addr=%s 只监听 IPv4；如需 IPv6 请改用 :<port>(双栈) 或 [::]:<port>", cfg.Addr)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		log.Fatalf("服务异常退出: %v", err)
	case <-stop:
		log.Printf("收到退出信号，服务停止")
		_ = turnSrv.Close()
	}
}

// heapReleaseThreshold 闲置堆未归还 OS 的触发阈值。
const heapReleaseThreshold = 16 << 20

// shouldReleaseHeap 判断是否值得强制归还堆：Go 默认用 MADV_FREE
// 把闲置页还给内核，页在被回收前仍计入 RSS，docker stats/NAS
// 面板上表现为「用过之后常驻 100 多 MB 不回落」。只在闲置未归还
// 超过阈值才 FreeOSMemory（它会强制一轮 GC）。不要求闲置多于
// 在用：失败包保留窗口内活制品 40MB 时堆目标翻倍、闲置未归还
// 约 50MB，闲置≈在用，旧条件永远挡住归还，面板停在 140MB；
// 不无脑周期调用；归还后未归还量归零，不会每分钟重复触发。
// 镜像另设 GODEBUG=madvdontneed=1 让后台 scavenger 的归还也
// 真正降 RSS（见 Dockerfile），此处兜底直跑二进制/SPK 部署。
func shouldReleaseHeap(ms *runtime.MemStats) bool {
	unreleased := ms.HeapIdle - ms.HeapReleased
	return unreleased > heapReleaseThreshold
}

func startHeapJanitor() {
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for range t.C {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if shouldReleaseHeap(&ms) {
				debug.FreeOSMemory()
				log.Printf("[内存] 已归还闲置堆约 %d MB 给系统", (ms.HeapIdle-ms.HeapReleased)>>20)
			}
		}
	}()
}

const (
	// maxConcurrentConns 全局并发连接上限，防连接洪泛耗尽文件描述符/内存。
	maxConcurrentConns = 1024
	// peekTimeout 首字节等待上限，防慢速连接长期占位（slowloris）。
	peekTimeout = 10 * time.Second
)

// serveDual 在一个监听端口上同时支持「明文 HTTP」与「TLS(HTTPS/WSS)」：
// 依据连接首字节判断——0x16 为 TLS 握手；否则按明文 HTTP 处理。
// 明文是否放行由 httpserver 按 cfg.TLS 与来源判定（公网明文 308 跳转 HTTPS，
// 私网/回环反代回源放行），这里只做协议分流与连接治理。
func serveDual(handler http.Handler, addr string, tlsCfg *tls.Config) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Printf("统一端口(HTTP + HTTPS 自适应) 监听 %s —— 网页控制台 + 设备 Agent 复用同一端口", addr)
	plainCh := make(chan net.Conn, 128)
	tlsCh := make(chan net.Conn, 128)
	sem := make(chan struct{}, maxConcurrentConns)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				log.Printf("[连接] Accept 失败（稍后重试）: %v", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
			select {
			case sem <- struct{}{}:
			default:
				log.Printf("[连接] %s 被拒绝：并发连接已达上限 %d", c.RemoteAddr(), maxConcurrentConns)
				c.Close()
				continue
			}
			lc := &limitedConn{Conn: c, release: func() { <-sem }}
			go func(c net.Conn) {
				bc := &prefixConn{Conn: c, r: bufio.NewReaderSize(c, 512)}
				_ = c.SetReadDeadline(time.Now().Add(peekTimeout))
				first, err := bc.r.Peek(1)
				_ = c.SetReadDeadline(time.Time{})
				if err != nil {
					// 设备连上来立刻断开/被重置/超时未发数据：记录并关闭，释放连接名额。
					log.Printf("[连接] %s 未发送任何数据即断开: %v", c.RemoteAddr(), err)
					c.Close()
					return
				}
				if first[0] == 0x16 { // TLS handshake 记录
					tlsCh <- tls.Server(bc, tlsCfg)
				} else {
					plainCh <- bc
				}
			}(lc)
		}
	}()
	// 禁用 HTTP/2 ALPN：gorilla/websocket 仅支持 HTTP/1.1。
	nextProto := make(map[string]func(*http.Server, *tls.Conn, http.Handler))
	// 不设 ReadTimeout/WriteTimeout：WebSocket 长连接与大文件传输需要长时连接；
	// 用 ReadHeaderTimeout 防慢速请求头、IdleTimeout 回收空闲 keep-alive、
	// MaxHeaderBytes 限制请求头体积。
	newServer := func(prefix string) *http.Server {
		return &http.Server{
			Handler: handler, TLSConfig: tlsCfg, TLSNextProto: nextProto,
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    64 << 10,
			ErrorLog:          log.New(os.Stderr, prefix, log.LstdFlags),
		}
	}
	tlsSrv := newServer("[TLS] ")
	plainSrv := newServer("[HTTP] ")
	// 自定义 ErrorLog：TLS 握手失败（证书不被设备接受、协议不匹配、连接被重置）都会打到 docker logs。
	go func() { _ = tlsSrv.Serve(&chanListener{ch: tlsCh, addr: ln.Addr(), done: make(chan struct{})}) }()
	return plainSrv.Serve(&chanListener{ch: plainCh, addr: ln.Addr(), done: make(chan struct{})})
}

// limitedConn 关闭时释放全局连接名额（只释放一次）。
type limitedConn struct {
	net.Conn
	release func()
	once    sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// cleanupLegacyTmpDirs 启动清理旧版分散的临时目录残留（已统一到 <data>/tmp）：
// artifacts/tmp、media/tmp、recordings-tmp 整目录删除，里面的都是进程内临时文件。
func cleanupLegacyTmpDirs(dataDir string) {
	for _, rel := range []string{filepath.Join("artifacts", "tmp"), filepath.Join("media", "tmp"), "recordings-tmp"} {
		p := filepath.Join(dataDir, rel)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			log.Printf("[临时] 清理旧临时目录 %s 失败: %v", p, err)
		} else {
			log.Printf("[临时] 已清理旧临时目录 %s（已统一到 %s）", p, filepath.Join(dataDir, "tmp"))
		}
	}
}

// ensureSecureDir 创建目录并收紧为 0700（证书/升级包/数据目录含敏感文件）。
// 已存在目录的 chmod 失败不阻断启动（卷挂载权限特殊时由部署方负责）。
func ensureSecureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	return nil
}

// prefixConn 保留已被 Peek 的缓冲，Read 走 buffered reader。
type prefixConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *prefixConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// chanListener 把 channel 里的连接当作监听结果交给 http.Server。
type chanListener struct {
	addr net.Addr
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *chanListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *chanListener) Addr() net.Addr { return l.addr }

// accessLog 为每个请求输出一行日志（来源/方法/路径/状态码/耗时）。静态资源不记录，避免刷屏。
// 只有 LOG_LEVEL=debug 时才输出：默认 info 下请求日志会很快刷满 docker logs 并占用大量内存。
// 保留 Hijack/Flush 能力，否则 /agent 的 WebSocket 升级会失败。
func accessLog(next http.Handler, trustedProxies string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isStatic(r.URL.Path) || !logx.Enabled(logx.Debug) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logx.Debugf("[请求] %s %s %s -> %d %s",
			clientip.FromRequest(r, trustedProxies), r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
	})
}

func isStatic(p string) bool {
	if strings.HasPrefix(p, "/web/") {
		return true
	}
	switch path.Ext(p) {
	case ".css", ".js", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".woff", ".woff2", ".map", ".webp":
		return true
	}
	return false
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) { return r.ResponseWriter.Write(b) }

func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := r.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("底层 ResponseWriter 不支持 Hijack")
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// hasCertFiles 报告目录里是否已经有证书文件，只用于识别旧布局，不读内容。
// 不能把任意文件都算证书：数据根目录恒有数据库等文件，会误判旧布局把证书目录指到数据根。
func hasCertFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		if strings.HasPrefix(name, "server.") {
			return true
		}
		for _, ext := range []string{".crt", ".cer", ".pem", ".key", ".der", ".p12", ".pfx"} {
			if strings.HasSuffix(name, ext) {
				return true
			}
		}
	}
	return false
}
