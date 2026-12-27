package httpserver

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/artifact"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/logx"
	"bbcast/server/internal/media"
	"bbcast/server/internal/pki"
	"bbcast/server/internal/recording"
	"bbcast/server/internal/store"
	"bbcast/server/internal/transport"
	"bbcast/server/internal/turnserver"
	"bbcast/server/internal/webui"
)

type Server struct {
	Cfg   *config.Config
	St    *store.Store
	H     *hub.Hub
	Auth  *auth.Manager
	Login *LoginLimiter
	Pki   *pki.PKI
	Art   *artifact.Store
	Media *media.Store
	Rec   *recording.Manager
	Web   *webui.Server
	Agent *agent.Server
	Turn  *turnserver.Server

	// Transport 管道注册器：每个传输通道可独立启用/禁用。
	Transport *transport.Registry

	// TrackMgr 服务端轨迹采样器；按需初始化，避免每个测试都构造后台 goroutine。
	TrackMgr  *TrackManager
	trackOnce sync.Once

	// captureGuard 记录设备采集状态做无观看者兜底停止；按需初始化，见 capture_guard.go。
	captureGuard *captureGuard
	captureOnce  sync.Once

	// stateWatcher 状态上报按需门控租约；按需初始化，见 state_watch.go。
	stateWatcher   *stateWatcher
	stateWatchOnce sync.Once

	// shareState 多浏览器共享状态（相机/对讲/设备录音）；按需初始化，见 share_state.go。
	shareState *shareStateStore
	shareOnce  sync.Once

	// limiterMu 保护 Login/enrollLim 的懒初始化。
	limiterMu sync.Mutex
	enrollLim *LoginLimiter

	// enrollPending 入网审核待审表（内存，不落库）；见 enroll_approval.go。
	enrollPendingMu sync.Mutex
	enrollPending   map[string]*enrollPending

	// renameMu 串行化设备改名，避免并发改名互相覆盖期望值/确认结果。
	renameMu sync.Mutex

	// screenRec 录屏进行中任务（内存，多浏览器共享）；见 api_screen_recordings.go。
	// screenRecSessions 仅 mode=server 的样本缓冲会话，与 active 同键同生命周期。
	screenRecMu       sync.Mutex
	screenRec         map[string]screenRecordingActive
	screenRecSessions map[string]*screenRecSession
	screenRecResults  map[string]screenRecordingResult

	// deletedPushes 推送删除墓碑（内存，24h）：删除帧当时丢失（断线）时
	// 设备上线重发 push_delete，客户端停掉下载/待安装。记录已删库，
	// 无墓碑则上线无从补偿。重启丢失可接受（帧丢失窗口本就短）。
	deletedPushMu sync.Mutex
	deletedPushes map[string][]deletedPush

	// downloadAllowPrivate 仅供测试放行回环下载源（httptest）；生产恒为 false。
	downloadAllowPrivate bool

	upgrader websocket.Upgrader
}

type deletedPush struct {
	pushID, artifactID string
	at                 time.Time
}

// noteDeletedPush 记删除墓碑并顺手清过期（每设备上限 100 条防膨胀）。
func (s *Server) noteDeletedPush(deviceID, pushID, artifactID string) {
	s.deletedPushMu.Lock()
	defer s.deletedPushMu.Unlock()
	if s.deletedPushes == nil {
		s.deletedPushes = make(map[string][]deletedPush)
	}
	now := time.Now()
	kept := s.deletedPushes[deviceID][:0]
	for _, d := range s.deletedPushes[deviceID] {
		if now.Sub(d.at) < 24*time.Hour {
			kept = append(kept, d)
		}
	}
	kept = append(kept, deletedPush{pushID, artifactID, now})
	if len(kept) > 100 {
		// 拷贝裁剪：直接切片会保留原 backing array 容量常驻。
		kept = append([]deletedPush(nil), kept[len(kept)-100:]...)
	}
	s.deletedPushes[deviceID] = kept
}

// dropDeletedPushes 删除设备时清其删除墓碑：设备已吊销，墓碑
// 永远等不到上线重发，留着只占表。
func (s *Server) dropDeletedPushes(deviceID string) {
	s.deletedPushMu.Lock()
	delete(s.deletedPushes, deviceID)
	s.deletedPushMu.Unlock()
}

// ReplayDeletedPushes 设备上线重发删除墓碑（客户端幂等）。由 agent
// 握手同步序列经 OnReplayPushes 同步调用：push_cancel 补偿之后、
// push_sync_done 标记帧之前全部入队（见 agent.Server.OnReplayPushes）。
// 只做 SendFrame 入队、不等设备响应，可在 Serve 读循环开始前同步执行。
func (s *Server) ReplayDeletedPushes(deviceID string) {
	now := time.Now()
	s.deletedPushMu.Lock()
	// 顺手清过期墓碑与空键：只在 noteDeletedPush 时清的话，
	// 删完推送再不删的设备条目会永久留在表里。
	kept := s.deletedPushes[deviceID][:0]
	for _, d := range s.deletedPushes[deviceID] {
		if now.Sub(d.at) < 24*time.Hour {
			kept = append(kept, d)
		}
	}
	if len(kept) == 0 {
		delete(s.deletedPushes, deviceID)
	} else {
		s.deletedPushes[deviceID] = kept
	}
	list := append([]deletedPush(nil), kept...)
	s.deletedPushMu.Unlock()
	for _, d := range list {
		s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "push_delete", "args": map[string]any{"pushId": d.pushID, "artifactId": d.artifactID}})
	}
}

// sendDeviceCfg 在线时下发全量 cfg（agent 锁内重读 DB 最新期望，extra 只带
// force 标记）：管理员改开关一律走全量，与握手 cfg 串行，旧快照不覆盖新值。
// Agent 未注入（个别测试构造）时退回增量帧，生产入口恒注入。
func (s *Server) sendDeviceCfg(deviceID string, extra map[string]any) bool {
	if s.Agent != nil {
		return s.Agent.SendDeviceCfg(deviceID, extra)
	}
	dc, online := s.H.Get(deviceID)
	if !online {
		return false
	}
	return dc.SendTimeout(map[string]any{"t": "cfg", "data": extra}, 2*time.Second) == nil
}

// tracks 返回轨迹管理器（单例）。轨迹采样在服务端进行，与浏览器连接无关。
func (s *Server) tracks() *TrackManager {
	s.trackOnce.Do(func() { s.TrackMgr = NewTrackManager(s) })
	return s.TrackMgr
}

// ResumeTracks 服务启动时恢复未结束的轨迹采样。
func (s *Server) ResumeTracks() { s.tracks().Resume() }

type ctxKey int

const sessionKey ctxKey = 0

// noStore 让浏览器与代理不缓存该响应，避免初始化状态变化后仍命中旧页面/旧跳转。
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

const sessionCookie = "bbcast_sess"

// pageRoutes 控制台页面路径 → webassets/pages 下的模板文件。
// 首页 / 是设备管理（/devices 保留为同一页的旧路径），实时画面为 /live。
var pageRoutes = map[string]string{
	"/":             "devices.html",
	"/devices":      "devices.html",
	"/install":      "install.html",
	"/location":     "location.html",
	"/live":         "live.html",
	"/camera":       "camera.html",
	"/gallery":      "gallery.html",
	"/sms":          "sms.html",
	"/calls":        "calls.html",
	"/contacts":     "contacts.html",
	"/files":        "files.html",
	"/apps":         "apps.html",
	"/recordings":   "recordings.html",
	"/notify":       "notify.html",
	"/screenrecord": "screenrecord.html",
	"/cert":         "cert.html",
	"/serveraddr":   "serveraddr.html",
	"/serverfiles":  "serverfiles.html",
}

// sessionTokens 统一读取会话令牌：接口用请求头，页面与 WebSocket 同源于 Cookie。
// 不再接受 URL 查询参数（?t=）里的 token，避免令牌泄漏进访问日志 / 浏览器历史 / Referer。
// 同名 Cookie 可能同时存在 host-only 新值与父域/旧路径残留旧值，浏览器发送顺序
// 不保证新值在前（iOS 14 实测旧值排前会让刚登录就被弹回登录页），故全部收集、
// 逐个校验，任一有效即认，不只取 r.Cookie 的第一个。
func sessionTokens(r *http.Request) []string {
	if t := r.Header.Get("X-BB-Token"); t != "" {
		return []string{t}
	}
	var out []string
	seen := map[string]bool{}
	for _, c := range r.Cookies() {
		if c.Name == sessionCookie && c.Value != "" && !seen[c.Value] {
			seen[c.Value] = true
			out = append(out, c.Value)
		}
	}
	return out
}

// requestSession 在全部同名会话 Cookie 里找第一个有效会话；无有效返回 nil。
func (s *Server) requestSession(r *http.Request) *auth.Session {
	for _, t := range sessionTokens(r) {
		if sess := s.Auth.Get(t); sess != nil {
			return sess
		}
	}
	return nil
}

// setSessionCookie 下发 HttpOnly 会话级 Cookie（无 Max-Age/Expires，关浏览器即失效、
// 即退出登录）；token 只存在该 Cookie 里、前端不写 localStorage，不会跳登录循环。
// https 必须来自 Server.isHTTPS（只信可信代理转发头），明文请求不下发 Secure Cookie。
func setSessionCookie(w http.ResponseWriter, https bool, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: https,
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// validRedirectHost 校验 Host 可安全拼进跳转 Location（防 Host 头注入拆分响应）。
func validRedirectHost(host string) bool {
	if host == "" || len(host) > 255 || strings.ContainsAny(host, " \t\r\n/@\\") {
		return false
	}
	u, err := url.Parse("//" + host)
	return err == nil && u.Host == host && u.User == nil
}

// pageSession 校验页面访问会话；未登录返回 nil。
func (s *Server) pageSession(r *http.Request) *auth.Session {
	return s.requestSession(r)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 所有 Cookie 强制会话级（见 cookie_session.go）：响应下发的剥离过期属性，
	// 请求带来的未知 Cookie（反代/插件插入）回写为会话级。
	https := s.isHTTPS(r)
	w = &sessionCookieWriter{ResponseWriter: w, reqCookies: r.Cookies(), https: https, host: r.Host}
	setSecurityHeaders(w, https, r.URL.Path)
	// 启用 TLS 时公网明文 HTTP 一律 308 跳转 HTTPS（保留方法与请求体语义）；
	// 私网/回环来源视为反向代理回源或局域网直连，放行明文。
	if r.TLS == nil && !s.plainHTTPAllowed(r) {
		if !validRedirectHost(r.Host) {
			writeErr(w, http.StatusBadRequest, "bad host")
			return
		}
		w.Header().Set("Location", "https://"+r.Host+r.URL.RequestURI())
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	// CSRF：所有非 GET 请求同源校验（无 Origin 的非浏览器客户端放行）。
	if !checkSameOrigin(r) {
		writeErr(w, http.StatusForbidden, "cross-site request forbidden")
		return
	}
	path := r.URL.Path
	pageFile, isPage := pageRoutes[path]
	switch {
	case isPage:
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if s.St.UserCount() == 0 {
			noStore(w)
			http.Redirect(w, r, "/setup", http.StatusFound)
			return
		}
		// 未登录不返回控制台 HTML，避免先闪出控制台再跳登录页。
		if s.pageSession(r) == nil {
			noStore(w)
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if !s.Web.ServePageNav(w, r, pageFile, strings.TrimSuffix(pageFile, ".html")) {
			writeErr(w, http.StatusNotFound, "page not found")
		}
	case path == "/login":
		if r.Method == http.MethodPost {
			// 原生表单登录：fetch 下发 Cookie 在个别旧 Safari 上未被保存时，
			// 前端验活失败会改走这里，服务端验密后 303 跳首页（见 login.js）。
			s.handleNativeLogin(w, r)
			return
		}
		if s.St.UserCount() == 0 {
			noStore(w)
			http.Redirect(w, r, "/setup", http.StatusFound)
			return
		}
		// 这里故意不再仅凭 Cookie 跳回首页：是否已登录交给 login.js 用
		// Cookie 调 /api/me 判断（带防循环守卫），服务端只负责渲染登录页。
		if !s.Web.ServeLogin(w, r) {
			writeErr(w, http.StatusNotFound, "login not found")
		}
	case path == "/setup":
		if s.St.UserCount() != 0 {
			noStore(w)
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if !s.Web.ServeSetup(w, r) {
			writeErr(w, http.StatusNotFound, "setup not found")
		}
	case path == "/favicon.ico":
		// 浏览器标签图标：登录/初始化页未登录也要能取，不做鉴权。
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if !s.Web.Serve(w, r, "favicon.ico") {
			writeErr(w, http.StatusNotFound, "not found")
		}
	case strings.HasPrefix(path, "/web/"):
		name := strings.TrimPrefix(path, "/web/")
		// 控制台页面模板同样要求登录，避免绕过路由直接打开 pages/*.html。
		if strings.HasPrefix(name, "pages/") {
			if s.St.UserCount() == 0 {
				noStore(w)
				http.Redirect(w, r, "/setup", http.StatusFound)
				return
			}
			if s.pageSession(r) == nil {
				noStore(w)
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
		}
		if !s.Web.Serve(w, r, name) {
			writeErr(w, http.StatusNotFound, "not found")
		}
	case path == "/api/login":
		s.handleLogin(w, r)
	case path == "/api/setup":
		s.handleSetup(w, r)
	case path == "/api/enroll":
		s.handleEnroll(w, r)
	case path == "/api/media/device/lease":
		if !s.pipelineEnabled("file") {
			writeErr(w, http.StatusServiceUnavailable, "文件管道已禁用")
			return
		}
		s.handleMediaLeaseClaim(w, r)
	case path == "/api/media/device/recording-status":
		if !s.pipelineEnabled("file") {
			writeErr(w, http.StatusServiceUnavailable, "文件管道已禁用")
			return
		}
		s.handleDeviceRecordingStatus(w, r)
	case path == "/api/media/device":
		if !s.pipelineEnabled("file") {
			writeErr(w, http.StatusServiceUnavailable, "文件管道已禁用")
			return
		}
		s.handleDeviceMediaUpload(w, r)
	case path == "/api/media/device/chunk":
		if !s.pipelineEnabled("file") {
			writeErr(w, http.StatusServiceUnavailable, "文件管道已禁用")
			return
		}
		s.handleDeviceMediaChunk(w, r)
	case path == "/agent":
		if !s.pipelineEnabled("signaling") {
			writeErr(w, http.StatusServiceUnavailable, "信令管道已禁用")
			return
		}
		s.Agent.Serve(w, r)
	case strings.HasPrefix(path, "/dl/"):
		s.handleDownload(w, r)
	case path == "/ws":
		if !s.pipelineEnabled("signaling") && !s.pipelineEnabled("media") {
			writeErr(w, http.StatusServiceUnavailable, "WebSocket 管道已禁用")
			return
		}
		s.withAuth(s.handleBrowserWS)(w, r)
	case path == "/api/me":
		// 登录页探活：未登录也返回 200 {loggedIn:false}，避免控制台出现 401 红字；
		// 前端按 loggedIn 判断是否跳首页。已登录走 handleMe 返回原数据 + loggedIn:true。
		if sess := s.requestSession(r); sess != nil {
			s.handleMe(w, r, sess)
		} else {
			writeJSON(w, http.StatusOK, map[string]any{"loggedIn": false})
		}
	case strings.HasPrefix(path, "/api/"):
		s.withAuth(s.dispatchAPI)(w, r)
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) withAuth(h func(http.ResponseWriter, *http.Request, *auth.Session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := s.requestSession(r)
		if sess == nil {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r, sess)
	}
}

func (s *Server) dispatchAPI(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	path := r.URL.Path
	switch {
	case path == "/api/account/credentials":
		s.handleAccountCredentials(w, r, sess)
	case path == "/api/logout":
		s.handleLogout(w, r, sess)
	case path == "/api/whoami":
		s.handleWhoami(w, r, sess)
	case path == "/api/devices":
		s.handleDevices(w, r, sess)
	case path == "/api/select-device":
		s.handleSelectDevice(w, r, sess)
	case path == "/api/state":
		s.handleState(w, r, sess)
	case path == "/api/text":
		s.handleText(w, r, sess)
	case path == "/api/locations":
		s.handleLocations(w, r, sess)
	case path == "/api/location/start":
		s.handleLocationControl(w, r, sess, "start")
	case path == "/api/location/stop":
		s.handleLocationControl(w, r, sess, "stop")
	case path == "/api/location/tracks":
		s.handleLocationTracks(w, r, sess)
	case path == "/api/location/tracks/start":
		s.handleLocationTrackStart(w, r, sess)
	case path == "/api/location/tracks/stop":
		s.handleLocationTrackStop(w, r, sess)
	case path == "/api/location/tracks/delete":
		s.handleLocationTrackDelete(w, r, sess)
	case path == "/api/location/tracks/rename":
		s.handleLocationTrackRename(w, r, sess)
	case path == "/api/location/tracks/points":
		s.handleLocationTrackPoints(w, r, sess)
	case path == "/api/audio/start":
		s.handleAudioControl(w, r, sess, "start")
	case path == "/api/audio/stop":
		s.handleAudioControl(w, r, sess, "stop")
	case path == "/api/rtc/config":
		if !s.pipelineEnabled("webrtc") {
			writeErr(w, http.StatusServiceUnavailable, "RTC 已关闭（服务端环境变量 RTC_ENABLED=false），实时画面走 WS 中继")
			return
		}
		s.handleRTCConfig(w, r, sess)
	case path == "/api/rtc/health":
		s.handleRTCHealth(w, r, sess)
	case path == "/api/server-info":
		s.handleServerInfo(w, r, sess)
	case path == "/api/settings":
		s.handleSettings(w, r, sess)
	case path == "/api/client-update":
		s.handleClientUpdate(w, r, sess)
	case path == "/api/client-update/download":
		s.handleClientDownload(w, r, sess)
	case path == "/api/client-update/download/start":
		s.handleClientDownloadStart(w, r, sess)
	case path == "/api/client-update/download/status":
		s.handleClientDownloadStatus(w, r, sess)
	case path == "/api/client-update/download/cancel":
		s.handleClientDownloadCancel(w, r, sess)
	case path == "/api/device/diag":
		s.handleDeviceDiag(w, r, sess)
	case path == "/api/device/global":
		s.handleDeviceGlobal(w, r, sess)
	case path == "/api/device/watchdogs":
		s.handleDeviceWatchdogs(w, r, sess)
	case path == "/api/device/rename":
		s.handleDeviceRename(w, r, sess)
	case path == "/api/device/delete":
		s.handleDeviceDelete(w, r, sess)
	case path == "/api/software":
		s.handleSoftware(w, r, sess)
	case path == "/api/software/download":
		s.handleSoftwareDownload(w, r, sess)
	case path == "/api/software/download/cancel":
		s.handleSoftwareCancel(w, r, sess)
	case path == "/api/software/delete":
		s.handleSoftwareDelete(w, r, sess)
	case path == "/api/software/install":
		s.handleSoftwareInstall(w, r, sess)
	case path == "/api/server-files":
		s.handleServerFiles(w, r, sess)
	case path == "/api/server-files/download":
		s.handleServerFilesDownloadStart(w, r, sess)
	case path == "/api/server-files/download/cancel":
		s.handleServerFilesDownloadCancel(w, r, sess)
	case path == "/api/server-files/file":
		s.handleServerFileContent(w, r, sess)
	case path == "/api/server-files/rename":
		s.handleServerFilesRename(w, r, sess)
	case path == "/api/server-files/delete":
		s.handleServerFilesDelete(w, r, sess)
	case path == "/api/server-files/mkdir":
		s.handleServerFilesMkdir(w, r, sess)
	case path == "/api/server-files/upload":
		s.handleServerFilesUpload(w, r, sess)
	case path == "/api/server-files/expand":
		s.handleServerFilesExpand(w, r, sess)
	case path == "/api/server-files/upload-to-device":
		if !s.pipelineEnabled("file") {
			writeErr(w, http.StatusServiceUnavailable, "文件管道已禁用")
			return
		}
		s.handleServerFilesUploadToDevice(w, r, sess)
	case path == "/api/push":
		s.handlePushCreate(w, r, sess)
	case path == "/api/pushes/clear":
		s.handlePushesClear(w, r, sess)
	case path == "/api/pushes":
		s.handlePushList(w, r, sess)
	case strings.HasPrefix(path, "/api/push/"):
		s.handlePushSub(w, r, sess)
	case path == "/api/enroll-codes":
		s.handleEnrollCodes(w, r, sess)
	case path == "/api/enroll-pending":
		s.handleEnrollPendingList(w, r, sess)
	case path == "/api/enroll-pending/approve":
		s.handleEnrollPendingDecide(w, r, sess, true)
	case path == "/api/enroll-pending/reject":
		s.handleEnrollPendingDecide(w, r, sess, false)
	case path == "/api/enroll-approval":
		s.handleEnrollApprovalToggle(w, r, sess)
	case path == "/api/enroll-blacklist/unblock":
		s.handleEnrollBlacklistUnblock(w, r, sess)
	case path == "/api/device/op":
		s.handleDeviceOp(w, r, sess)
	case path == "/api/camera/photo":
		s.handleCameraPhoto(w, r, sess)
	case path == "/api/camera/preview":
		s.handleCameraPreview(w, r, sess)
	case path == "/api/camera/record":
		s.handleCameraRecord(w, r, sess)
	case path == "/api/gallery":
		s.handleGalleryList(w, r, sess)
	case path == "/api/gallery/thumb":
		s.handleGalleryThumb(w, r, sess)
	case path == "/api/gallery/fetch":
		s.handleGalleryFetch(w, r, sess)
	case path == "/api/gallery/delete":
		s.handleGalleryDelete(w, r, sess)
	case path == "/api/sms":
		s.handleSMSList(w, r, sess)
	case path == "/api/calls":
		s.handleCallsList(w, r, sess)
	case path == "/api/contacts":
		s.handleContactsList(w, r, sess)
	case path == "/api/contacts/add":
		s.handleContactsAdd(w, r, sess)
	case path == "/api/contacts/edit":
		s.handleContactsEdit(w, r, sess)
	case path == "/api/contacts/delete":
		s.handleContactsDelete(w, r, sess)
	case path == "/api/files":
		s.handleFilesList(w, r, sess)
	case path == "/api/files/download":
		s.handleFileDownload(w, r, sess)
	case path == "/api/files/upload":
		if !s.pipelineEnabled("file") {
			writeErr(w, http.StatusServiceUnavailable, "文件管道已禁用")
			return
		}
		s.handleFileUpload(w, r, sess)
	case path == "/api/files/fetch":
		s.handleFileFetch(w, r, sess)
	case path == "/api/files/transfer/progress":
		s.handleFilesTransferProgress(w, r, sess)
	case path == "/api/files/transfer/cancel":
		s.handleFilesTransferCancel(w, r, sess)
	case path == "/api/files/rename":
		s.handleFileRename(w, r, sess)
	case path == "/api/files/delete":
		s.handleFileDelete(w, r, sess)
	case path == "/api/files/paste":
		s.handleFilePaste(w, r, sess)
	case path == "/api/files/permission":
		s.handleFilePermission(w, r, sess)
	case path == "/api/sms/send":
		s.handleSMSSend(w, r, sess)
	case path == "/api/sms/delete":
		s.handleSMSDelete(w, r, sess)
	case path == "/api/calls/delete":
		s.handleCallsDelete(w, r, sess)
	case path == "/api/apps":
		s.handleAppsList(w, r, sess)
	case path == "/api/apps/permissions":
		s.handleAppPermissions(w, r, sess)
	case path == "/api/apps/open":
		s.handleAppOpen(w, r, sess)
	case path == "/api/apps/uninstall":
		s.handleAppUninstall(w, r, sess)
	case path == "/api/apps/close":
		s.handleAppClose(w, r, sess)
	case path == "/api/recordings":
		s.handleRecordings(w, r, sess, "list")
	case path == "/api/recordings/start":
		s.handleRecordings(w, r, sess, "start")
	case path == "/api/recordings/stop":
		s.handleRecordings(w, r, sess, "stop")
	case path == "/api/recordings/progress":
		s.handleRecordings(w, r, sess, "progress")
	case path == "/api/recordings/rename":
		s.handleRecordings(w, r, sess, "rename")
	case path == "/api/recordings/delete":
		s.handleRecordings(w, r, sess, "delete")
	case path == "/api/screen-recordings":
		s.handleScreenRecordings(w, r, sess, "list")
	case path == "/api/screen-recordings/start":
		s.handleScreenRecordings(w, r, sess, "start")
	case path == "/api/screen-recordings/stop":
		s.handleScreenRecordings(w, r, sess, "stop")
	case path == "/api/media":
		s.handleMediaList(w, r, sess)
	case path == "/api/screenshot":
		s.handleScreenshot(w, r, sess)
	case path == "/api/cert":
		s.handleCertStatus(w, r, sess)
	case path == "/api/cert/upload":
		s.handleCertUpload(w, r, sess)
	case path == "/api/cert/generate":
		s.handleCertGenerate(w, r, sess)
	case path == "/api/cert/rotate":
		s.handleCertRotate(w, r, sess)
	case path == "/api/cert/record/delete":
		s.handleCertDeleteRecord(w, r, sess)
	case path == "/api/cert/push":
		s.handleCertPush(w, r, sess)
	case path == "/api/cert/pick":
		s.handleCertPick(w, r, sess)
	case path == "/api/cert/download":
		s.handleCertDownload(w, r, sess)
	case path == "/api/serveraddr":
		s.handleServerAddr(w, r, sess)
	case path == "/api/notify/list":
		s.handleNotifyList(w, r, sess)
	case path == "/api/notify/clear":
		s.handleNotifyClear(w, r, sess)
	case path == "/api/notify/send":
		s.handleNotifySend(w, r, sess)
	case path == "/api/notify/sent":
		s.handleNotifySent(w, r, sess)
	case path == "/api/notify/close":
		s.handleNotifyClose(w, r, sess)
	case path == "/api/notify/settings":
		s.handleNotifySettings(w, r, sess)
	case path == "/api/notify/sent/delete":
		s.handleNotifySentDelete(w, r, sess)
	case path == "/api/tasks":
		s.handleTasks(w, r, sess)
	case path == "/api/tasks/cancel":
		s.handleTasksCancel(w, r, sess)
	case path == "/api/share/state":
		s.handleShareState(w, r, sess)
	case path == "/api/share/talk":
		s.handleShareTalk(w, r, sess)
	case path == "/api/device/power":
		s.handleDevicePower(w, r, sess)
	case strings.HasPrefix(path, "/api/media/file/"):
		s.handleMediaFile(w, r, sess)
	case path == "/api/media/delete":
		if !s.pipelineEnabled("file") {
			writeErr(w, http.StatusServiceUnavailable, "文件管道已禁用")
			return
		}
		s.handleMediaDelete(w, r, sess)
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// 接口状态（登录态、设备选择）变化快，禁止浏览器/代理缓存，避免移动端恢复旧响应。
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, map[string]string{"reason": reason})
}

// pipelineEnabled 检查指定传输管道是否已启用。
// 未配置 Transport 注册器时默认全部启用（向后兼容）。
func (s *Server) pipelineEnabled(name string) bool {
	if s.Transport == nil {
		return true
	}
	if p, ok := s.Transport.Get(name); ok {
		return p.Enabled()
	}
	return true
}

func (s *Server) currentDeviceID(sess *auth.Session) (string, bool) {
	if id := s.Auth.Device(sess.Token); id != "" {
		if d, ok := s.St.DeviceByID(id); ok && d.TenantID == sess.TenantID && !d.Revoked {
			return d.ID, true
		}
	}
	first := ""
	online := ""
	for _, d := range s.St.DevicesByTenant(sess.TenantID) {
		if d.Revoked {
			continue
		}
		if first == "" {
			first = d.ID
		}
		if s.H.IsOnline(d.ID) {
			online = d.ID
			break
		}
	}
	if online != "" {
		return online, true
	}
	if first != "" {
		return first, true
	}
	return "", false
}

func (s *Server) doRelay(r *http.Request, sess *auth.Session, op string, args any, timeoutMs int) (hub.Result, int, string) {
	id, ok := s.currentDeviceID(sess)
	if !ok {
		return hub.Result{}, http.StatusNotFound, "no device"
	}
	if !s.H.IsOnline(id) {
		log.Printf("[中继] op=%s device=%s 失败：设备离线", op, id)
		return hub.Result{}, http.StatusConflict, "device offline"
	}
	args = injectMediaLease(id, op, args)
	start := time.Now()
	res, err := s.H.Request(r.Context(), id, op, args, msDuration(timeoutMs))
	if err != nil {
		if errors.Is(err, hub.ErrTimeout) {
			log.Printf("[中继] op=%s device=%s 超时 %s", op, id, time.Since(start).Round(time.Millisecond))
			return hub.Result{}, http.StatusGatewayTimeout, "device timeout"
		}
		log.Printf("[中继] op=%s device=%s 失败：%v", op, id, err)
		return hub.Result{}, http.StatusConflict, err.Error()
	}
	// 成功的中继日志只在 debug 输出（设备操作很频繁，默认 info 下会刷满日志）
	logx.Debugf("[中继] op=%s device=%s ok=%v 耗时=%s", op, id, res.OK, time.Since(start).Round(time.Millisecond))
	return res, http.StatusOK, ""
}

func (s *Server) relayTo(r *http.Request, deviceID, op string, args any, timeoutMs int) (hub.Result, int, string) {
	if s.H == nil || !s.H.IsOnline(deviceID) {
		log.Printf("[中继] op=%s device=%s 失败：设备离线", op, deviceID)
		return hub.Result{}, http.StatusConflict, "device offline"
	}
	args = injectMediaLease(deviceID, op, args)
	start := time.Now()
	res, err := s.H.Request(r.Context(), deviceID, op, args, msDuration(timeoutMs))
	if err != nil {
		if errors.Is(err, hub.ErrTimeout) {
			log.Printf("[中继] op=%s device=%s 超时 %s", op, deviceID, time.Since(start).Round(time.Millisecond))
			return hub.Result{}, http.StatusGatewayTimeout, "device timeout"
		}
		log.Printf("[中继] op=%s device=%s 失败：%v", op, deviceID, err)
		return hub.Result{}, http.StatusConflict, err.Error()
	}
	logx.Debugf("[中继] op=%s device=%s ok=%v 耗时=%s", op, deviceID, res.OK, time.Since(start).Round(time.Millisecond))
	return res, http.StatusOK, ""
}

func msDuration(ms int) time.Duration { return time.Duration(ms) * time.Millisecond }

func resultText(res hub.Result) string {
	var m map[string]any
	if len(res.Data) > 0 {
		json.Unmarshal(res.Data, &m)
	}
	if v, ok := m["result"].(string); ok {
		return v
	}
	if !res.OK {
		if v, ok := m["reason"].(string); ok {
			return v
		}
		if res.Reason != "" {
			return res.Reason
		}
	}
	return ""
}
