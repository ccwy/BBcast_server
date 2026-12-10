package main

import (
	"crypto/tls"
	"encoding/base64"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/artifact"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
	"bbcast/server/internal/httpserver"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/media"
	"bbcast/server/internal/pki"
	"bbcast/server/internal/store"
	"bbcast/server/internal/webui"
)

func main() {
	cfg := config.Parse()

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
			salt, hash, err := auth.HashPassword(cfg.AdminPass)
			if err != nil {
				log.Fatalf("生成密码失败: %v", err)
			}
			u := store.User{
				ID: store.NewID(), TenantID: "tenant-default", Username: cfg.AdminUser,
				PwdHash: hash, Salt: salt, Role: "owner", CreatedAt: time.Now(),
			}
			if err := st.CreateUser(u); err != nil {
				log.Fatalf("创建管理员失败: %v", err)
			}
			log.Printf("已按 -admin-pass 初始化默认租户 tenant-default 与管理员 %q", cfg.AdminUser)
		} else {
			log.Printf("首次使用：当前没有任何账号，请用浏览器打开 /setup 页面创建管理员账号与密码")
		}
	}

	p, err := pki.Ensure(cfg.DataDir)
	if err != nil {
		log.Fatalf("初始化 PKI 失败: %v", err)
	}
	log.Printf("服务端证书 SHA-256 指纹: %s", p.Fingerprint)
	log.Printf("SERVER_PUBKEY(把下面 Base64 填到 GitHub 变量 SERVER_PUBKEY): %s", base64.StdEncoding.EncodeToString(p.CertPEM))

	art, err := artifact.New(filepath.Join(cfg.DataDir, "artifacts"))
	if err != nil {
		log.Fatalf("初始化制品目录失败: %v", err)
	}

	mediaStore, err := media.New(filepath.Join(cfg.DataDir, "media"))
	if err != nil {
		log.Fatalf("初始化媒体目录失败: %v", err)
	}

	authMgr := auth.NewManager(24 * time.Hour)
	h := hub.New()
	web := webui.New(cfg.WebAssets)
	agentSrv := &agent.Server{St: st, H: h, Sign: p.Sign}

	srv := &httpserver.Server{
		Cfg: cfg, St: st, H: h, Auth: authMgr, Pki: p, Art: art, Media: mediaStore, Web: web, Agent: agentSrv,
	}

	errCh := make(chan error, 1)
	httpSrv := &http.Server{
		Addr:         cfg.Addr,
		Handler:      srv,
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)), // 禁用 HTTP/2 ALPN，gorilla/websocket 仅支持 HTTP/1.1
	}
	if cfg.TLS {
		httpSrv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{p.TLS}, MinVersion: tls.VersionTLS12}
		go func() {
			log.Printf("统一端口(HTTPS/WSS) 监听 %s —— 网页控制台 + 设备 Agent 复用同一端口", cfg.Addr)
			if err := httpSrv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				errCh <- err
			}
		}()
	} else {
		go func() {
			log.Printf("统一端口(HTTP/WS) 监听 %s —— 网页控制台 + 设备 Agent 复用同一端口（明文，适合反代/沙箱预览）", cfg.Addr)
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errCh <- err
			}
		}()
	}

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
	}
}
