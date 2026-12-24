package httpserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/apkmeta"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
	"bbcast/server/internal/version"
)

// authenticateLogin 校验账号密码并建会话，JSON 登录与原生表单登录共用
// （限流双维度、恒定时校验、审计口径一致）。失败返回 HTTP 状态与中文原因。
func (s *Server) authenticateLogin(r *http.Request, username, password string) (*auth.Session, int, string, int) {
	if len(username) > 128 || len(password) > 256 {
		return nil, http.StatusUnprocessableEntity, "用户名或密码过长", 0
	}
	// 登录限流双维度原子预占再校验：用户名维度防多 IP 爆破同一账号，
	// IP 维度防单 IP 扫号；并发无法靠“失败尚未记录”绕过，成功双清零。
	// 用户名不存在也计数，锁定不泄漏账号是否存在。
	ipKey := "ip:" + s.remoteIP(r)
	userKey := "user:" + strings.ToLower(strings.TrimSpace(username))
	release, retryAfter, blocked := s.loginLimiter().ReserveMulti(userKey, ipKey)
	if blocked {
		return nil, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试", int(retryAfter.Seconds()) + 1
	}
	loginOK := false
	defer func() { release(loginOK) }()

	u, ok := s.St.UserByUsername(username)
	valid := false
	if ok {
		valid = auth.VerifyPassword(password, u.Salt, u.PwdHash)
	} else {
		// 恒定时：用户不存在时也走一次等价的 PBKDF2 校验，避免通过响应时间枚举账号。
		auth.VerifyPassword(password, dummySaltB64, dummyHashB64)
	}
	if !ok || !valid {
		log.Printf("登录失败：用户 %q 不存在或密码错误", username)
		s.St.Audit("auth.login_failed", map[string]any{"username": username, "ip": s.remoteIP(r)})
		return nil, http.StatusUnauthorized, "用户名或密码错误", 0
	}
	sess, err := s.Auth.Create(u.ID, u.TenantID, u.Role)
	if err != nil {
		log.Printf("登录失败：生成会话令牌失败: %v", err)
		return nil, http.StatusInternalServerError, "登录失败，请重试", 0
	}
	loginOK = true
	s.St.Audit("auth.login", map[string]any{"username": u.Username, "tenantId": u.TenantID})
	return sess, http.StatusOK, "", 0
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	sess, code, reason, retryAfter := s.authenticateLogin(r, req.Username, req.Password)
	if sess == nil {
		if code == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		}
		writeErr(w, code, reason)
		return
	}
	setSessionCookie(w, s.isHTTPS(r), sess.Token)
	// 会话令牌只经 HttpOnly Cookie 下发，响应体不再回 token，避免 JS 可读泄漏。
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tenantId": sess.TenantID, "role": sess.Role})
}

// handleNativeLogin 原生表单登录（POST /login）：服务端验密、下发会话 Cookie、
// 303 跳首页。fetch 登录在个别旧 Safari（iOS 14）上 Cookie 未被保存/携带时，
// 前端验活失败后改走这条经典通道；失败 303 回登录页带 err 码（不带密码）。
func (s *Server) handleNativeLogin(w http.ResponseWriter, r *http.Request) {
	if s.St.UserCount() == 0 {
		noStore(w)
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		noStore(w)
		http.Redirect(w, r, "/login?err=fail", http.StatusSeeOther)
		return
	}
	sess, code, _, _ := s.authenticateLogin(r, strings.TrimSpace(r.PostFormValue("username")), r.PostFormValue("password"))
	if sess == nil {
		errCode := "bad"
		if code == http.StatusTooManyRequests {
			errCode = "frequent"
		} else if code != http.StatusUnauthorized {
			errCode = "fail"
		}
		noStore(w)
		http.Redirect(w, r, "/login?err="+errCode, http.StatusSeeOther)
		return
	}
	setSessionCookie(w, s.isHTTPS(r), sess.Token)
	noStore(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleSetup：首次使用向导。仅当库中没有任何用户时可调用，用于创建 owner 管理员账号。
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.St.UserCount() != 0 {
		log.Printf("初始化被拒：系统已初始化")
		writeErr(w, http.StatusForbidden, "系统已初始化，请直接登录")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if len(req.Username) < 3 || len(req.Username) > 64 || len(req.Password) < auth.MinPasswordLen || len(req.Password) > 256 {
		writeErr(w, http.StatusUnprocessableEntity, "用户名 3-64 位、密码 1-256 位")
		return
	}
	salt, hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成密码失败")
		return
	}
	u := store.User{
		ID: store.NewID(), TenantID: "tenant-default", Username: req.Username,
		PwdHash: hash, Salt: salt, Role: "owner", CreatedAt: time.Now(),
	}
	// 原子建号：并发 setup 只有一个能成功，其余按已初始化拒绝，防抢占竞态。
	created, err := s.St.CreateFirstUser(u)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "创建失败")
		return
	}
	if !created {
		writeErr(w, http.StatusForbidden, "系统已初始化，请直接登录")
		return
	}
	log.Printf("初始化管理员：%q", u.Username)
	s.St.Audit("setup.init", map[string]any{"username": u.Username})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAccountCredentials 修改当前登录账号/密码；必须校验当前密码。
// 只撤销该用户的其它会话，保留发起修改的当前会话，避免刚保存就被踢回登录页。
func (s *Server) handleAccountCredentials(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Username        string `json:"username"`
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	u, ok := s.St.UserByID(sess.UserID)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "账号不存在")
		return
	}
	// 改密限流：持有会话但不知当前密码时，同样原子预占防在线猜测当前密码。
	release, retryAfter, blocked := s.loginLimiter().Reserve("pwd:" + sess.UserID)
	if blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
		return
	}
	credOK := false
	defer func() { release(credOK) }()
	if len(req.CurrentPassword) > 256 || !auth.VerifyPassword(req.CurrentPassword, u.Salt, u.PwdHash) {
		s.St.Audit("auth.credentials_change_failed", map[string]any{"username": u.Username, "reason": "current_password"})
		writeErr(w, http.StatusForbidden, "当前密码不正确")
		return
	}
	credOK = true // 当前密码已验证，后续参数校验失败不再计入限流

	username := strings.TrimSpace(req.Username)
	if username == "" {
		username = u.Username
	}
	if len([]rune(username)) < 3 || len([]rune(username)) > 64 {
		writeErr(w, http.StatusUnprocessableEntity, "用户名至少 3 位、最多 64 位")
		return
	}
	if exist, ok := s.St.UserByUsername(username); ok && exist.ID != u.ID {
		writeErr(w, http.StatusConflict, "用户名已存在")
		return
	}

	pwdHash, salt := u.PwdHash, u.Salt
	if req.NewPassword != "" {
		if len(req.NewPassword) < auth.MinPasswordLen || len(req.NewPassword) > 256 {
			writeErr(w, http.StatusUnprocessableEntity, "新密码 1-256 位")
			return
		}
		var err error
		salt, pwdHash, err = auth.HashPassword(req.NewPassword)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "生成密码失败")
			return
		}
	}
	if err := s.St.UpdateUserCredentials(u.ID, username, pwdHash, salt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeErr(w, http.StatusConflict, "用户名已存在")
			return
		}
		log.Printf("修改账号失败 user=%s: %v", u.Username, err)
		writeErr(w, http.StatusInternalServerError, "修改失败")
		return
	}
	s.Auth.DeleteByUser(u.ID, sess.Token)
	s.St.Audit("auth.credentials_change", map[string]any{"oldUsername": u.Username, "username": username, "passwordChanged": req.NewPassword != ""})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": username})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	// 用请求头里的有效 token 重新下发页面 Cookie：移动端退出浏览器后
	// 会话 Cookie 可能已丢失，登录页靠这次 /api/me 把 Cookie 补回来，避免反复跳转。
	setSessionCookie(w, s.isHTTPS(r), sess.Token)
	name := ""
	if u, ok := s.St.UserByID(sess.UserID); ok {
		name = u.Username
	}
	writeJSON(w, http.StatusOK, map[string]any{"loggedIn": true, "username": name, "tenantId": sess.TenantID, "role": sess.Role})
}

func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	name := ""
	if u, ok := s.St.UserByID(sess.UserID); ok {
		name = u.Username
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": name})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.Auth.Delete(sess.Token)
	clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	type item struct {
		ID       string    `json:"id"`
		Name     string    `json:"name"`
		Brand    string    `json:"brand"`
		Model    string    `json:"model"`
		System   string    `json:"system"`
		Arch     string    `json:"arch"`
		SDK      int       `json:"sdk"`
		Online   bool      `json:"online"`
		LastSeen time.Time `json:"lastSeen"`
		// CreatedAt 入网注册时间（devices.created_at），设备 ID 弹窗显示。
		CreatedAt time.Time `json:"createdAt"`
		// Diag 诊断入口是否显示：默认 false（客户端首次安装隐藏），
		// 只有服务端在「设备状态」里显式拨开过（DiagSet）才为 true。
		Diag bool `json:"diag"`
		// AutoStart 开机自启（null=设备从未上报且无期望值）；有待下发期望值时显示期望值，
		// 这样离线单台/全局设置后开关立即反映目标状态。
		AutoStart        *bool `json:"autoStart"`
		AutoStartPending bool  `json:"autoStartPending"`
		// CalcStart 计算器启动开关：默认开启，期望/上报为空（NULL）显示开启；
		// 有待下发期望时显示期望值，离线设置后开关立即反映目标状态。
		CalcStart        bool `json:"calcStart"`
		CalcStartPending bool `json:"calcStartPending"`
		// CalcPassword 计算器密码回显：待下发期望优先，其次上报实际值，
		// 都为空（NULL）显示默认密码 123456789。控制台管理员可见明文，
		// 便于查看/修改；审计与日志不记录明文。
		CalcPassword        string `json:"calcPassword"`
		CalcPasswordPending bool   `json:"calcPasswordPending"`
		// Watchdogs 客户端看门狗开关期望值（稀疏子集，缺键=未设置，前端按默认开显示）；Pending=已改待设备确认
		Watchdogs        map[string]bool `json:"watchdogs"`
		WatchdogsPending bool            `json:"watchdogsPending"`
		// NamePending 名称期望值尚未被设备确认（离线待上线同步/在线未确认）。
		NamePending bool `json:"namePending"`
		// AppVer 客户端版本（设备资料，读数据库；离线显示上次上报版本）
		AppVer string `json:"appVer"`
	}
	list := make([]item, 0)
	for _, d := range s.St.DevicesByTenant(sess.TenantID) {
		if d.Revoked {
			continue
		}
		it := item{CalcStart: d.CalcStart != 0, CalcStartPending: d.CalcStartPending, CalcPassword: d.EffectiveCalcPassword(), CalcPasswordPending: d.CalcPasswordPending, Watchdogs: store.ParseWatchdogs(d.Watchdogs), WatchdogsPending: d.WatchdogsPending, ID: d.ID, Name: d.Name, Brand: d.Brand, Model: d.Model, System: d.System, Arch: d.Arch, SDK: d.SDK, AppVer: d.AppVer, LastSeen: d.LastSeen, CreatedAt: d.CreatedAt, Diag: d.DiagSet && !d.DiagOff, NamePending: d.NamePending}
		if d.NamePending && d.NameDesired != "" {
			it.Name = d.NameDesired
		}
		if d.CalcStartPending && d.CalcStartDesired >= 0 {
			it.CalcStart = d.CalcStartDesired == 1
		}
		if d.AutoStartPending {
			on := d.AutoStartDesired
			it.AutoStart = &on
			it.AutoStartPending = true
		} else if d.AutoStart >= 0 {
			on := d.AutoStart == 1
			it.AutoStart = &on
		}
		if dc, ok := s.H.Get(d.ID); ok {
			it.Online = true
			it.LastSeen = dc.LastSeen()
		}
		list = append(list, it)
	}
	// 只返回“显式选过”的设备：为空时前端才会自动选一台并入网；
	// 这样切换页面/刷新时不会把用户已经选好的 A 设备覆盖成列表里的第一台。
	selected := ""
	if id := s.Auth.Device(sess.Token); id != "" {
		if d, ok := s.St.DeviceByID(id); ok && d.TenantID == sess.TenantID && !d.Revoked {
			selected = d.ID
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": list, "fingerprint": s.Pki.Fingerprint(), "currentDeviceId": selected})
}

func (s *Server) handleSelectDevice(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	d, ok := s.St.DeviceByID(req.ID)
	if !ok || d.Revoked {
		writeErr(w, http.StatusNotFound, "unknown device")
		return
	}
	if d.TenantID != sess.TenantID {
		writeErr(w, http.StatusForbidden, "cross-tenant access")
		return
	}
	s.Auth.SetDevice(sess.Token, d.ID)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	// 前端在读状态（诊断浮窗轮询等）：登记需求让客户端密集上报。
	// 无人看时客户端不上报，缓存可能是旧的；本次先触发，缓存过旧时
	// 短等一帧新鲜状态再回，首次打开不显示陈旧日志/权限。
	// 前端按需声明分片：诊断浮窗 ?scope=logs、权限查询 ?scope=perms；
	// 未声明默认 logs+perms。页面需要什么才让客户端报什么。
	switch r.URL.Query().Get("scope") {
	case scopeLogs:
		s.demandStateWatch(sess.TenantID, id, stateWatchAPIDemand, scopeLogs)
	case scopePerms:
		s.demandStateWatch(sess.TenantID, id, stateWatchAPIDemand, scopePerms)
	default:
		s.demandStateWatch(sess.TenantID, id, stateWatchAPIDemand, scopeLogs, scopePerms)
	}
	dc, online := s.H.Get(id)
	var state []byte
	caps := ""
	connectionIP := ""
	if online {
		if time.Since(dc.StateAt()) > 5*time.Second {
			deadline := time.Now().Add(1200 * time.Millisecond)
			for time.Now().Before(deadline) && time.Since(dc.StateAt()) > 5*time.Second {
				time.Sleep(50 * time.Millisecond)
			}
		}
		state = dc.State()
		caps = dc.Caps()
		connectionIP = dc.RemoteIP
	}
	msg := agent.BuildBrowserState(s.St, sess.TenantID, id, caps, connectionIP, state, s.artifactAvailable)
	{
		var m map[string]any
		if json.Unmarshal(msg, &m) == nil {
			if s.Cfg != nil && s.Cfg.DiagLogLines > 0 {
				m["diagLogLines"] = s.Cfg.DiagLogLines
			}
			// RTC 全局开关随 state 下发前端门控传输策略；离线时 caps 为空
			// 原会被 BuildBrowserState 补成 full，前端误以为 RTC 可选。
			m["rtcEnabled"] = s.rtcEnabled()
			if !s.rtcEnabled() {
				m["caps"] = "ws"
			}
			if !online || state == nil {
				m["offline"] = true
				m["permGrantAllRunning"] = false
			} else if time.Since(dc.StateAt()) > 20*time.Second {
				// 状态帧停更（断线未察觉/客户端卡死）不保留旧运行态锁按钮。
				m["permGrantAllRunning"] = false
			}
			msg, _ = json.Marshal(m)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	w.Write(msg)
}

// handleText 远程填字：把浏览器输入的文字写到设备当前获得焦点的输入框。
// 设备端走无障碍节点写文本（ACTION_SET_TEXT），不要求 BB Cast 是当前输入法。
func (s *Server) handleText(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	res, code, reason := s.doRelay(r, sess, "text_set", map[string]any{"text": string(body)}, 8000)
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return
	}
	out := map[string]any{"ok": res.OK, "result": resultText(res)}
	if len(res.Data) > 0 {
		var data map[string]any
		if json.Unmarshal(res.Data, &data) == nil {
			if via, ok := data["via"].(string); ok {
				out["via"] = via
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleServerInfo 返回设备接入所需的信息（TLS 固定 CA 指纹），供「设备管理/添加设备」展示。
func (s *Server) handleServerInfo(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	writeJSON(w, http.StatusOK, map[string]any{
		"fingerprint": s.Pki.Fingerprint(),
		"tenantId":    sess.TenantID,
		"version":     version.String(),
	})
}

// handleDeviceRename 重命名设备并同步设备端名称。
// 先把新名落库为期望值（NamePending）：在线下发 device_rename 等客户端保存确认，
// 确认后 Name 生效并清 Pending；客户端明确失败则恢复旧期望值并报错，前端退回旧名。
// 离线/传输未确认保留 Pending，握手 cfg 下发、state 上报同名后清 Pending。
func (s *Server) handleDeviceRename(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.ID == "" || req.Name == "" || len([]rune(req.Name)) > 64 {
		writeErr(w, http.StatusUnprocessableEntity, "设备名无效（1-64 字符）")
		return
	}
	s.renameMu.Lock()
	defer s.renameMu.Unlock()
	d, ok := s.St.DeviceByID(req.ID)
	if !ok || d.TenantID != sess.TenantID || d.Revoked {
		writeErr(w, http.StatusNotFound, "unknown device")
		return
	}
	oldDesired, oldPending := d.NameDesired, d.NamePending
	effectiveOld := d.Name
	if oldPending && oldDesired != "" {
		effectiveOld = oldDesired
	}
	if req.Name == effectiveOld && !oldPending {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": req.Name, "pending": false, "synced": true})
		return
	}
	// 期望值先落库+改名指令入队，整段在设备 cfg 锁内与握手 cfg 串行：
	// 否则握手读到旧名、改名指令先入队、旧名 cfg 后入队会把新名顶回去。
	// 等设备确认在锁外，不持锁阻塞其他 cfg 下发。
	var renameCh chan hub.Result
	var renameReqID string
	var saveErr error
	enqueue := func() {
		saveErr = s.St.UpdateDevice(req.ID, func(dv *store.Device) {
			if !dv.Revoked {
				dv.NameDesired = req.Name
				dv.NamePending = true
			}
		})
		if saveErr != nil || !s.H.IsOnline(req.ID) {
			return
		}
		renameCh, renameReqID, _ = s.H.RequestAsync(req.ID, "device_rename", map[string]any{"name": req.Name})
	}
	if s.Agent != nil {
		s.Agent.WithCfgLock(req.ID, enqueue)
	} else {
		enqueue()
	}
	if saveErr != nil {
		log.Printf("[设备] %s 保存名称期望值失败: %v", req.ID, saveErr)
		writeErr(w, http.StatusInternalServerError, "保存设备名称失败")
		return
	}
	restoreDesired := func() {
		if err := s.St.UpdateDevice(req.ID, func(dv *store.Device) {
			if !dv.Revoked {
				dv.NameDesired = oldDesired
				dv.NamePending = oldPending
			}
		}); err != nil {
			log.Printf("[设备] %s 改名失败后恢复旧名称期望值失败: %v", req.ID, err)
		}
	}
	if renameCh == nil {
		s.St.Audit("device.rename", map[string]any{"deviceId": req.ID, "name": req.Name, "pending": true, "offline": true})
		log.Printf("[设备] %s 当前离线，设备名称已保存为期望值：%q（下次上线同步）", req.ID, req.Name)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": req.Name, "pending": true, "offline": true})
		return
	}
	defer s.H.ForgetRequest(req.ID, renameReqID)
	var res hub.Result
	var err error
	select {
	case res = <-renameCh:
	case <-time.After(8 * time.Second):
		err = hub.ErrTimeout
	case <-r.Context().Done():
		err = r.Context().Err()
	}
	if err != nil {
		// 传输未确认（超时/刚断开）：设备可能已保存，保留期望值待握手/state 确认，不误报已退回。
		s.St.Audit("device.rename", map[string]any{"deviceId": req.ID, "name": req.Name, "pending": true, "offline": false})
		log.Printf("[设备] %s 改名下发未确认，保留期望值待同步：%q（%v）", req.ID, req.Name, err)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": req.Name, "pending": true, "offline": false})
		return
	}
	var ack struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(res.Data, &ack)
	if !res.OK || ack.Name != req.Name {
		restoreDesired()
		reason := res.Reason
		if reason == "" {
			var data map[string]any
			if json.Unmarshal(res.Data, &data) == nil {
				reason, _ = data["reason"].(string)
			}
		}
		if reason == "" {
			reason = "设备未确认新名称"
		}
		log.Printf("[设备] %s 设备端改名失败，已恢复旧名称：%s", req.ID, reason)
		writeErr(w, http.StatusBadGateway, "设备端修改名称失败："+reason)
		return
	}
	if err := s.St.UpdateDevice(req.ID, func(dv *store.Device) {
		if !dv.Revoked {
			dv.Name = req.Name
			dv.NameDesired = req.Name
			dv.NamePending = false
		}
	}); err != nil {
		// 设备已确认但落库失败：期望值仍 Pending，state 上报同名后会补齐 Name 并清 Pending。
		log.Printf("[设备] %s 设备已确认改名但落库失败，保留待确认期望值: %v", req.ID, err)
		s.St.Audit("device.rename", map[string]any{"deviceId": req.ID, "name": req.Name, "pending": true, "offline": false})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": req.Name, "pending": true, "offline": false})
		return
	}
	s.St.Audit("device.rename", map[string]any{"deviceId": req.ID, "name": req.Name, "pending": false, "offline": false})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": req.Name, "pending": false, "synced": true})
}

// handleDeviceDiag 开关设备端诊断日志。首次安装默认开启，这里只负责「是否关闭」。
// 设备在线时立刻下发 cfg 帧；离线则记录在库里，下次握手成功（welcome 之后）自动同步。
// apkVersionRe 从文件名里取版本号：BBcast-v1.0.28-full.apk → 1.0.28。
var apkVersionRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// apkRank 给升级包排序：版本高者优先，同版本 full 优先于 wsonly，最后看修改时间。
// 不能只按修改时间：一次下载 full+wsonly 两包，wsonly 后下完修改时间更新，
// 会被误标为“最新包”成为默认升级选择，设备就丢了 WebRTC。
func apkRank(name string) (ver [3]int64, variant int) {
	if m := apkVersionRe.FindStringSubmatch(name); m != nil {
		for i := 0; i < 3; i++ {
			ver[i], _ = strconv.ParseInt(m[i+1], 10, 64)
		}
	}
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "wsonly"):
		variant = 0
	case strings.Contains(lower, "full"):
		variant = 2
	default:
		variant = 1
	}
	return ver, variant
}

// apkLess 报告 a 是否应排在 b 前面（更适合作为默认升级包）。
func apkLess(aName string, aMod time.Time, bName string, bMod time.Time) bool {
	aVer, aVar := apkRank(aName)
	bVer, bVar := apkRank(bName)
	// 一方文件名无版本号（如手动放的自定义包）时无法比版本，按修改时间。
	if (aVer == [3]int64{} || bVer == [3]int64{}) && aVer != bVer {
		if !aMod.Equal(bMod) {
			return aMod.After(bMod)
		}
		return aVar > bVar
	}
	if aVer != bVer {
		for i := 0; i < 3; i++ {
			if aVer[i] != bVer[i] {
				return aVer[i] > bVer[i]
			}
		}
	}
	if aVar != bVar {
		return aVar > bVar
	}
	if !aMod.Equal(bMod) {
		return aMod.After(bMod)
	}
	return aName < bName
}

// pickClientAPK 在 <data>/client-apk 里挑默认客户端升级包（版本最高、同版本 full 优先）。
func (s *Server) pickClientAPK() (path, name string, err error) {
	entries, err := os.ReadDir(s.Cfg.ClientAPKDir)
	if err != nil {
		return "", "", fmt.Errorf("读取升级包目录失败: %w", err)
	}
	type cand struct {
		path, name string
		mod        time.Time
	}
	var list []cand
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".apk") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		list = append(list, cand{filepath.Join(s.Cfg.ClientAPKDir, e.Name()), e.Name(), info.ModTime()})
	}
	if len(list) == 0 {
		return "", "", fmt.Errorf("升级包目录 %s 里没有 .apk（可在设备管理页下载客户端升级包）", s.Cfg.ClientAPKDir)
	}
	sort.Slice(list, func(i, j int) bool {
		return apkLess(list[i].name, list[i].mod, list[j].name, list[j].mod)
	})
	return list[0].path, list[0].name, nil
}

// pickClientAPKByName 按文件名精确挑升级包；name 为空时退回“最新包”。
func (s *Server) pickClientAPKByName(name string) (path, outName string, err error) {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." {
		return s.pickClientAPK()
	}
	p := filepath.Join(s.Cfg.ClientAPKDir, name)
	info, e := os.Stat(p)
	if e != nil || info.IsDir() {
		return "", "", fmt.Errorf("升级包 %s 不存在", name)
	}
	return p, name, nil
}

var apkListCache struct {
	sync.Mutex
	dir string
	at  time.Time
	out []map[string]any
}

// listClientAPKs 列出 <data>/client-apk 下所有升级包（最新在前，第一个标记 latest），供网页选择推送哪个。
// 结果缓存 60 秒：设备管理页打开不反复扫目录读盘；下载新包后由下载完成处失效。
func (s *Server) listClientAPKs() []map[string]any {
	apkListCache.Lock()
	if apkListCache.dir == s.Cfg.ClientAPKDir && time.Since(apkListCache.at) < time.Minute && apkListCache.out != nil {
		out := apkListCache.out
		apkListCache.Unlock()
		return out
	}
	apkListCache.Unlock()
	out := s.listClientAPKsFresh()
	apkListCache.Lock()
	apkListCache.dir = s.Cfg.ClientAPKDir
	apkListCache.at = time.Now()
	apkListCache.out = out
	apkListCache.Unlock()
	return out
}

func invalidateAPKListCache() {
	apkListCache.Lock()
	apkListCache.out = nil
	apkListCache.Unlock()
}

func (s *Server) listClientAPKsFresh() []map[string]any {
	entries, err := os.ReadDir(s.Cfg.ClientAPKDir)
	if err != nil {
		return []map[string]any{}
	}
	type it struct {
		name string
		size int64
		mod  time.Time
	}
	var list []it
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".apk") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		list = append(list, it{e.Name(), info.Size(), info.ModTime()})
	}
	sort.Slice(list, func(i, j int) bool {
		return apkLess(list[i].name, list[i].mod, list[j].name, list[j].mod)
	})
	out := make([]map[string]any, 0, len(list))
	for i, x := range list {
		out = append(out, map[string]any{"name": x.name, "size": x.size, "latest": i == 0})
	}
	return out
}

// handleClientUpdate 把 <data>/client-apk 里的客户端 APK 推给指定设备安装：
// 复用 APK 推送链路（制品仓 + /dl 拉取 + 设备端安装），能静默就静默，装不了设备会回退系统确认弹窗。
func (s *Server) handleClientUpdate(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	// GET 返回当前最新安装包的文件名 + 预置下载地址；没有包也返回 200，
	// 这样网页仍能显示 CLIENT_APK_URL 并触发首次下载。真正推送仍走 POST。
	if r.Method == http.MethodGet {
		resp := map[string]any{"ok": true, "downloadUrl": strings.TrimSpace(s.Cfg.ClientAPKURL)}
		if _, name, err := s.pickClientAPK(); err == nil {
			resp["name"] = name
		}
		resp["apks"] = s.listClientAPKs()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID     string `json:"id"`
		All    bool   `json:"all"` // 全局升级：本租户全部未吊销设备
		Name   string `json:"name"`
		Silent *bool  `json:"silent"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	var targets []store.Device
	if req.All {
		for _, d := range s.St.DevicesByTenant(sess.TenantID) {
			if !d.Revoked {
				targets = append(targets, d)
			}
		}
		if len(targets) == 0 {
			writeErr(w, http.StatusNotFound, "no device")
			return
		}
	} else {
		id := strings.TrimSpace(req.ID)
		if id == "" {
			if cur, ok := s.currentDeviceID(sess); ok {
				id = cur
			}
		}
		if id == "" {
			writeErr(w, http.StatusNotFound, "no device")
			return
		}
		dev, ok := s.St.DeviceByID(id)
		if !ok {
			writeErr(w, http.StatusNotFound, "unknown device")
			return
		}
		if dev.TenantID != sess.TenantID {
			writeErr(w, http.StatusForbidden, "cross-tenant access")
			return
		}
		targets = []store.Device{dev}
	}

	path, name, err := s.pickClientAPKByName(req.Name)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	// 有离线目标排队补发才落 artifacts/ 持久化；在线推送升级包本来
	// 就在 client-apk 磁盘上，硬链接进 tmp 中转即可，整包不进内存
	// （旧做法 SaveTemp 整包读内存钉到安装终态，49MB 包 RSS 涨几倍）。
	persist := false
	for _, dev := range targets {
		if !s.H.IsOnline(dev.ID) {
			persist = true
			break
		}
	}
	var sha string
	var size int64
	if persist {
		var f *os.File
		f, err = os.Open(path)
		if err == nil {
			sha, size, err = s.Art.Save(f)
			f.Close()
		}
	} else {
		sha, size, err = s.Art.AdoptLocalFile(path)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存升级包失败")
		return
	}

	silent := true
	if req.Silent != nil {
		silent = *req.Silent
	}
	pkg, ver := apkmeta.PackageName(path)
	art := store.Artifact{
		ID: store.NewID(), TenantID: sess.TenantID, SHA256: sha, Size: size, Name: name,
		Pkg: pkg, VerName: ver, CreatedAt: time.Now(), CreatedBy: sess.UserID, Persisted: persist,
	}
	if err := s.St.CreateArtifact(art); err != nil {
		writeErr(w, http.StatusInternalServerError, "登记制品失败")
		return
	}
	// 新一轮推送内存保留 10 分钟：未点安装超时落 tmp，终态再定释放。
	if s.Art != nil {
		s.Art.Retain(sha)
	}
	// 逐台建推送记录：在线立即下发，离线记录排队、上线补偿下发（replayPendingPushes）。
	results := make([]map[string]any, 0, len(targets))
	sent, offline := 0, 0
	for _, dev := range targets {
		pid := store.NewID()
		if err := s.St.CreatePush(store.PushRecord{
			ID: pid, TenantID: sess.TenantID, DeviceID: dev.ID, ArtifactID: art.ID, Name: name, Size: size,
			Status: store.PushUploaded, Silent: silent, CreatedAt: time.Now(),
		}); err != nil {
			results = append(results, map[string]any{"deviceId": dev.ID, "name": dev.Name, "online": false, "error": "创建推送记录失败"})
			continue
		}
		online := s.H.IsOnline(dev.ID)
		if online {
			s.H.SendFrame(dev.ID, map[string]any{
				"t": "artifact", "artifactId": art.ID, "pushId": pid, "url": "/dl/" + art.ID,
				"sha256": sha, "size": size, "name": name, "silent": silent,
			})
			sent++
		} else {
			offline++
		}
		s.St.Audit("device.client_upgrade", map[string]any{"deviceId": dev.ID, "name": name, "online": online, "all": req.All})
		s.fanoutDeviceState(dev.ID, sess.TenantID)
		log.Printf("[客户端升级] 已推送 %s（%d 字节）到设备 %s，静默=%v 在线=%v", name, size, dev.ID, silent, online)
		results = append(results, map[string]any{"deviceId": dev.ID, "name": dev.Name, "pushId": pid, "online": online})
	}
	if !req.All && len(results) == 1 {
		r0 := results[0]
		if r0["error"] != nil {
			writeErr(w, http.StatusInternalServerError, "创建推送记录失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "pushId": r0["pushId"], "name": name, "size": size, "sha256": sha,
			"version": ver, "package": pkg, "silent": silent, "online": r0["online"],
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "name": name, "size": size, "sha256": sha, "version": ver, "package": pkg,
		"silent": silent, "total": len(targets), "sent": sent, "offline": offline, "results": results,
	})
}

func (s *Server) handleDeviceDiag(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
		On bool   `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.ID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	d, ok := s.St.DeviceByID(req.ID)
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown device")
		return
	}
	if d.TenantID != sess.TenantID {
		writeErr(w, http.StatusForbidden, "cross-tenant access")
		return
	}
	// 只控制设备端「诊断日志」按钮/窗口的显示；日志照常上报，所以关掉不影响服务端看日志。
	// DiagSet 记录「用户显式设置过」，之后握手才会下发 cfg；没设过就保留客户端自己的默认（首次安装隐藏）。
	applied := false
	if err := s.St.UpdateDevice(req.ID, func(dv *store.Device) {
		if dv.Revoked {
			return
		}
		dv.DiagSet = true
		dv.DiagOff = !req.On
		dv.DiagPending = true
		applied = true
	}); err != nil || !applied {
		// 落库失败/并发吊销：不审计、不下发、不报成功（同看门狗接口）
		log.Printf("[设备] deviceId=%s 诊断入口开关落库失败，未审计未下发: err=%v applied=%v", req.ID, err, applied)
		if err == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "unknown device"})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "reason": "诊断入口开关保存失败"})
		}
		return
	}
	s.St.Audit("device.diag", map[string]any{"deviceId": req.ID, "on": req.On})

	sent := false
	if s.H.IsOnline(req.ID) {
		sent = s.sendDeviceCfg(req.ID, nil)
		if !sent {
			log.Printf("[设备] %s 下发诊断入口开关失败（设备可能刚断开）", req.ID)
		} else {
			log.Printf("[设备] %s 设备端诊断入口已下发：%v", req.ID, req.On)
		}
	} else {
		log.Printf("[设备] %s 当前离线，诊断入口开关已保存：%v（下次上线自动同步）", req.ID, req.On)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "diag": req.On, "sent": sent})
}

// handleDeviceGlobal 控制诊断入口显隐 / 开机自启 / 计算器启动 / 计算器密码：不带 id 为全局全部设备，带 id 只控制该台。
// 逐台落库+审计，在线立即推 cfg，离线握手 cfg 同步（autostart 期望值上报匹配后清除）。
func (s *Server) handleDeviceGlobal(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Kind     string `json:"kind"`
		On       *bool  `json:"on"`
		ID       string `json:"id"`
		Password string `json:"password"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req) != nil ||
		(req.Kind != "diag" && req.Kind != "autostart" && req.Kind != "calc" && req.Kind != "calcPassword") ||
		(req.Kind == "calcPassword" && !store.ValidCalcPassword(req.Password)) ||
		(req.Kind != "calcPassword" && req.On == nil) {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	targets := s.St.DevicesByTenant(sess.TenantID)
	if req.ID != "" {
		d, ok := s.St.DeviceByID(req.ID)
		if !ok || d.TenantID != sess.TenantID || d.Revoked {
			writeErr(w, http.StatusNotFound, "unknown device")
			return
		}
		targets = []store.Device{d}
	}
	// 逐台落库：失败（落库错误/并发吊销）不审计、不下发、不计 sent。
	// 全局批量部分失败继续其余设备，最后整体返回错误并带计数，
	// 已成功的台不回滚（期望值已落库/已下发，前端刷新列表即见真值）；
	// 全局目标在处理中被吊销的台直接剔除计数，不算失败（同看门狗接口）。
	total, sent, offline, failed := 0, 0, 0, 0
	singleGone := false // 单台显式目标在落库前被吊销/删除
	for _, d := range targets {
		if d.Revoked {
			continue
		}
		total++
		applied := false
		err := s.St.UpdateDevice(d.ID, func(dv *store.Device) {
			if dv.Revoked {
				return
			}
			switch req.Kind {
			case "diag":
				dv.DiagSet = true
				dv.DiagOff = !*req.On
				dv.DiagPending = true
			case "calc":
				// 计算器启动：明确设置才落期望值（默认空=开启）
				dv.CalcStartDesired = 0
				if *req.On {
					dv.CalcStartDesired = 1
				}
				dv.CalcStartPending = true
			case "calcPassword":
				// 计算器密码：明确设置才落期望值（默认空=默认密码）
				dv.CalcPasswordDesired = req.Password
				dv.CalcPasswordPending = true
			default:
				dv.AutoStartDesired = *req.On
				dv.AutoStartPending = true
			}
			applied = true
		})
		if err != nil || !applied {
			if err == nil && req.ID == "" {
				total-- // 全局快照后被吊销/删除：目标已不存在，剔除
				continue
			}
			failed++
			singleGone = err == nil
			log.Printf("[设备] deviceId=%s %s开关落库失败，未审计未下发: err=%v applied=%v", d.ID, req.Kind, err, applied)
			continue
		}
		if req.Kind == "calcPassword" {
			// 审计不记录密码明文
			s.St.Audit("device.calcPassword", map[string]any{"deviceId": d.ID, "all": req.ID == ""})
		} else {
			s.St.Audit("device."+req.Kind, map[string]any{"deviceId": d.ID, "on": *req.On, "all": req.ID == ""})
		}
		// 计算器开关实时生效：显式点击带 calcForce，客户端即使本地值
		// 未变（如数据库空默认开→明确开）也立即切页；离线时 force
		// 由 cfg 待确认机制保留，重连握手合并下发即切换。握手重放
		// 同值不带 force，客户端不跳页。
		var extra map[string]any
		if req.Kind == "calc" {
			extra = map[string]any{"calcForce": true}
		}
		if s.sendDeviceCfg(d.ID, extra) {
			sent++
		} else {
			offline++
		}
	}
	action := map[bool]string{true: "开启", false: "关闭"}[req.On != nil && *req.On]
	if req.Kind == "calcPassword" {
		action = "修改"
	}
	log.Printf("[设备] %s%s%s：共 %d 台，在线已下发 %d 台，离线下次连接生效 %d 台，失败 %d 台",
		map[bool]string{true: "全局", false: "单台"}[req.ID == ""],
		map[string]string{"diag": "诊断入口", "autostart": "开机自启", "calc": "计算器启动", "calcPassword": "计算器密码"}[req.Kind],
		action, total, sent, offline, failed)
	if failed > 0 {
		// 单台显式目标并发吊销（无落库错误）按设备不存在报 404；
		// 其余落库失败报 500。计数一并返回，部分成功不假装全成功。
		status, reason := http.StatusInternalServerError, map[string]string{"diag": "诊断入口开关保存失败", "autostart": "开机自启开关保存失败", "calc": "计算器开关保存失败", "calcPassword": "计算器密码保存失败"}[req.Kind]
		if singleGone {
			status, reason = http.StatusNotFound, "unknown device"
		}
		writeJSON(w, status, map[string]any{"ok": false, "reason": reason, "total": total, "sent": sent, "offline": offline, "failed": failed})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "total": total, "sent": sent, "offline": offline, "failed": 0})
}

// handleDeviceWatchdogs 控制客户端看门狗开关：不带 id 为全局全部设备，带 id 只控制该台。
// watchdogs 可只带要改的键，逐台在现有期望值上合并落库+审计，在线立即推 cfg，
// 离线握手 cfg 下发，设备上报与期望一致后清 Pending。
func (s *Server) handleDeviceWatchdogs(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID        string          `json:"id"`
		Watchdogs map[string]bool `json:"watchdogs"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req) != nil || len(req.Watchdogs) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	for k := range req.Watchdogs {
		known := false
		for _, kk := range store.WatchdogKeys {
			if k == kk {
				known = true
			}
		}
		if !known {
			writeErr(w, http.StatusUnprocessableEntity, "unknown watchdog")
			return
		}
	}
	targets := s.St.DevicesByTenant(sess.TenantID)
	if req.ID != "" {
		d, ok := s.St.DeviceByID(req.ID)
		if !ok || d.TenantID != sess.TenantID || d.Revoked {
			writeErr(w, http.StatusNotFound, "unknown device")
			return
		}
		targets = []store.Device{d}
	}
	// 逐台落库：失败（落库错误/并发吊销）不审计、不下发、不计 sent。
	// 全局批量部分失败继续其余设备，最后整体返回错误并带计数，
	// 已成功的台不回滚（期望值已落库/已下发，前端刷新列表即见真值）；
	// 全局目标在处理中被吊销的台直接剔除计数，不算失败。
	total, sent, offline, failed := 0, 0, 0, 0
	singleGone := false // 单台显式目标在落库前被吊销/删除
	for _, d := range targets {
		if d.Revoked {
			continue
		}
		total++
		var merged map[string]bool
		applied := false
		err := s.St.UpdateDevice(d.ID, func(dv *store.Device) {
			if dv.Revoked {
				return
			}
			// 稀疏合并：只改请求键，未上报/未触碰键保持未设置，不物化为开。
			merged = store.MergeWatchdogs(store.ParseWatchdogs(dv.Watchdogs), req.Watchdogs)
			dv.Watchdogs = store.EncodeWatchdogs(merged)
			dv.WatchdogsPending = true
			applied = true
		})
		if err != nil || !applied {
			if err == nil && req.ID == "" {
				total-- // 全局快照后被吊销/删除：目标已不存在，剔除
				continue
			}
			failed++
			singleGone = err == nil
			log.Printf("[设备] deviceId=%s 看门狗开关落库失败，未审计未下发: err=%v applied=%v", d.ID, err, applied)
			continue
		}
		s.St.Audit("device.watchdogs", map[string]any{"deviceId": d.ID, "watchdogs": merged, "all": req.ID == ""})
		if s.sendDeviceCfg(d.ID, nil) {
			sent++
		} else {
			offline++
		}
	}
	log.Printf("[设备] %s看门狗开关已更新：共 %d 台，在线已下发 %d 台，离线下次连接生效 %d 台，失败 %d 台",
		map[bool]string{true: "全局", false: "单台"}[req.ID == ""], total, sent, offline, failed)
	if failed > 0 {
		// 单台显式目标并发吊销（无落库错误）按设备不存在报 404；
		// 其余落库失败报 500。计数一并返回，部分成功不假装全成功。
		status, reason := http.StatusInternalServerError, "看门狗开关保存失败"
		if singleGone {
			status, reason = http.StatusNotFound, "unknown device"
		}
		writeJSON(w, status, map[string]any{"ok": false, "reason": reason, "total": total, "sent": sent, "offline": offline, "failed": failed})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "total": total, "sent": sent, "offline": offline, "failed": 0})
}

// handleSettings 控制台配置读写（定位管理的地图 provider/AK 等），按租户存数据库。
// GET  返回 {settings:{key:value}}
// POST {"items":{"map.provider":"amap","map.key.amap":"xxxx"}} 批量写入；值为空串表示删除该项。
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"settings": s.St.Settings(sess.TenantID)})
	case http.MethodPost:
		var req struct {
			Items map[string]string `json:"items"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || len(req.Items) == 0 {
			writeErr(w, http.StatusUnprocessableEntity, "bad json")
			return
		}
		for k, v := range req.Items {
			if !store.ValidSettingKey(k) || len(v) > 4096 {
				writeErr(w, http.StatusUnprocessableEntity, "未知配置项或内容过长")
				return
			}
		}
		for k, v := range req.Items {
			if err := s.St.SetSetting(sess.TenantID, k, v); err != nil {
				log.Printf("[配置] 保存 %s 失败: %v", k, err)
				writeErr(w, http.StatusInternalServerError, "保存失败")
				return
			}
		}
		log.Printf("[配置] 已保存 %d 项（租户 %s）", len(req.Items), sess.TenantID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": s.St.Settings(sess.TenantID)})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// pushFailRetain 安装失败后内存制品保留窗口：窗口内重试直接走内存，
// 过期落 tmp（重试仍可走 tmp 下载，只是不再占常驻内存）。
// pushWaitRetain 未终态（未点安装/排队/下载中）内存保留超时：从
// 最近一次状态更新起 10 分钟到期落 tmp 清内存，之后点安装/重试
// 走 tmp 下载照常。
const (
	pushFailRetain = 10 * time.Minute
	pushWaitRetain = 10 * time.Minute
)

// artifactSpillDecision 同包全部推送记录 -> 内存制品释放动作。
// 内存条目按 sha 共享（全局升级多台同一制品/同 APK 分别推送多台），
// 语义：任一记录未终态（还在下载/安装/排队/未点安装）保留到其
// 最近一次状态更新+10 分钟超时落盘，不无限期占内存；全部终态后
// 按每台设备最新一条判定（旧失败被同设备重试成功取代，不再拖住
// 释放）：有设备最新为失败的，保留到最近一次失败+10 分钟；
// 全部成功/取消（或保留窗口已过）立即落盘。
// 返回 (立即落盘, 定时落盘时刻)。
func artifactSpillDecision(pushes []store.PushRecord, now time.Time) (bool, time.Time) {
	var waitUntil time.Time
	for _, p := range pushes {
		if store.PushTerminal(p.Status) {
			continue
		}
		at := p.UpdatedAt
		if at.IsZero() {
			at = p.CreatedAt
		}
		if t := at.Add(pushWaitRetain); t.After(waitUntil) {
			waitUntil = t
		}
	}
	if !waitUntil.IsZero() {
		if !now.Before(waitUntil) {
			return true, time.Time{}
		}
		return false, waitUntil
	}
	latest := map[string]store.PushRecord{}
	for _, p := range pushes {
		if cur, ok := latest[p.DeviceID]; !ok || p.CreatedAt.After(cur.CreatedAt) ||
			(p.CreatedAt.Equal(cur.CreatedAt) && p.UpdatedAt.After(cur.UpdatedAt)) {
			latest[p.DeviceID] = p
		}
	}
	var spillAt time.Time
	for _, p := range latest {
		if p.Status != store.PushFailed {
			continue
		}
		at := p.UpdatedAt
		if at.IsZero() {
			at = p.CreatedAt
		}
		if t := at.Add(pushFailRetain); t.After(spillAt) {
			spillAt = t
		}
	}
	if spillAt.IsZero() || !now.Before(spillAt) {
		return true, time.Time{}
	}
	return false, spillAt
}

// evaluateArtifactSpill 按同包全部推送状态定内存制品释放时机：
// 安装成功（全部终态且无待重试失败）立即落 tmp；有失败保留 10 分钟
// 再落；还有设备未终态（未点安装）保留到状态更新+10 分钟超时落。
func (s *Server) evaluateArtifactSpill(sha string) {
	if s.Art == nil || sha == "" {
		return
	}
	// 分片上传包本体在 tmp 不在内存表，SpillNow/SpillAt 对它无操作，
	// 但上传写+设备下载读的页缓存计入容器内存，终态即丢。
	s.Art.DropPageCache(sha)
	immediate, at := artifactSpillDecision(s.St.PushesByArtifactSHA(sha), time.Now())
	switch {
	case immediate:
		s.Art.SpillNow(sha)
	case !at.IsZero():
		s.Art.SpillAt(sha, at)
		log.Printf("[制品] 内存制品保留至 %s 后转临时文件 sha=%s", at.Format("15:04:05"), sha)
	default:
		s.Art.Retain(sha)
	}
}

// OnPushTerminal 设备回报推送终态（安装成功/失败/取消）后回调
// （agent.Server.OnPushTerminal，main 接线）：定制品释放时机。
func (s *Server) OnPushTerminal(pushID string) {
	rec, ok := s.St.PushByID(pushID)
	if !ok || rec.ArtifactID == "" {
		return
	}
	if art, ok := s.St.ArtifactByID(rec.ArtifactID); ok {
		s.evaluateArtifactSpill(art.SHA256)
	}
}

// prunePushArtifacts 清理已无推送记录引用的制品：元数据（含落库）与本体一并删，
// 同 sha 仍被其他制品引用时只删元数据、保留本体。ids 须在推送记录删除前收集。
func (s *Server) prunePushArtifacts(ids []string) {
	if s.St == nil || len(ids) == 0 {
		return
	}
	for _, a := range s.St.PruneUnreferencedArtifacts(ids) {
		if s.Art != nil && !s.St.ArtifactSHAReferenced(a.SHA256, a.ID) {
			s.Art.Remove(a.SHA256)
		}
	}
}

func pushArtifactIDs(pushes []store.PushRecord) []string {
	ids := make([]string, 0, len(pushes))
	for _, p := range pushes {
		if p.ArtifactID != "" {
			ids = append(ids, p.ArtifactID)
		}
	}
	return ids
}

// dispatchSelfUninstall 删除设备时下发卸载自身指令并等客户端确认接收。
// 客户端确认后异步走 ADB→无障碍→root→弹窗手动链：成功卸载时进程被
// 系统杀掉、无法回报终态，故这里只确认「已接收」，不冒充卸载成功。
// 返回 dispatched/offline/failed/timeout，删除记录不因下发结果回滚。
func (s *Server) dispatchSelfUninstall(ctx context.Context, deviceID string) string {
	if s.H == nil || !s.H.IsOnline(deviceID) {
		return "offline"
	}
	res, err := s.H.Request(ctx, deviceID, "self_uninstall", map[string]any{}, 8*time.Second)
	if err != nil {
		if errors.Is(err, hub.ErrTimeout) {
			log.Printf("[设备] 删除设备 %s 卸载自身指令确认超时", deviceID)
			return "timeout"
		}
		log.Printf("[设备] 删除设备 %s 卸载自身指令下发失败：%v", deviceID, err)
		return "failed"
	}
	if !res.OK {
		log.Printf("[设备] 删除设备 %s 卸载自身指令被拒：%s", deviceID, res.Reason)
		return "failed"
	}
	return "dispatched"
}

// handleDeviceDelete 删除设备：先落库吊销该设备公钥，成功后在线则下发
// 卸载自身指令、确认接收后再断开（顺序理由见下方 DeleteDevice 处注释）。
// 设备行保留为墓碑，前端列表通过 revoked 过滤，不再出现。
// 待发指令随删除一并清理：落库部分（推送排队/期望值/地址）在 DeleteDevice
// 事务内（含通知已发送/待发记录级联删除），内存部分（弹窗设置/换证确认/采集守卫/上传租约与
// 分片/轨迹采样会话）在此同步清，避免离线设备的指令永远挂着下发不了。
func (s *Server) handleDeviceDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.ID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	d, ok := s.St.DeviceByID(req.ID)
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown device")
		return
	}
	if d.TenantID != sess.TenantID {
		writeErr(w, http.StatusForbidden, "cross-tenant access")
		return
	}
	artIDs := pushArtifactIDs(s.St.PushesByDevice(req.ID))
	// 先落库吊销、成功后再断开，顺序不可反：先断开后落库的窗口内
	// 设备重连握手（尚未吊销）注册成功，随后落库吊销但新连接不被关，
	// 已吊销设备继续被服务。先吊销后：握手侧 Register 后复核吊销
	// （agent.Serve）兜住竞态——复核在吊销落库后必见 revoked 关连接，
	// 复核在落库前通过的连接则由下面的 Unregister 关掉。
	// 落库失败不关连接、不审计、报 500，设备保持原状可重试删除。
	if err := s.St.DeleteDevice(req.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "删除设备失败")
		return
	}
	// 吊销已落库、连接尚未断开：借现有连接下发卸载自身指令并等确认
	// 接收。落库失败时不下发，设备保持原状可重试（见上）。确认后
	// 客户端本地异步执行卸载链，服务端随即断开不影响其继续执行；
	// 离线/失败/超时不回滚删除，状态回报前端明示客户端可能仍在。
	uninstallStatus := s.dispatchSelfUninstall(r.Context(), req.ID)
	s.H.Unregister(req.ID) // 在线则断开（吊销已落库，重连握手必被拒）
	s.prunePushArtifacts(artIDs)
	s.dropDeletedPushes(req.ID)
	dropNotifySettings(req.ID)
	dropCertAck(req.ID)
	s.captureDropDevice(req.ID)
	s.shareDropDevice(req.ID)
	s.dropStateWatch(req.ID)
	leaseTasks := mediaLeases.DropDevice(req.ID)
	chunks := dropMediaChunksForDevice(req.ID)
	s.tracks().DropDevice(req.ID)
	if leaseTasks > 0 || chunks > 0 {
		log.Printf("[设备] 删除设备 %s，清理上传任务 %d 个、分片缓冲 %d 个",
			req.ID, leaseTasks, chunks)
	}
	s.St.Audit("device.revoke", map[string]any{"deviceId": req.ID, "uninstall": uninstallStatus})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "revoked": true,
		"uninstallDispatched": uninstallStatus == "dispatched",
		"uninstallStatus":     uninstallStatus,
	})
}

func (s *Server) handlePushCreate(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Files []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"files"`
		Silent bool `json:"silent"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || len(req.Files) == 0 || len(req.Files) > 100 {
		writeErr(w, http.StatusUnprocessableEntity, "no files")
		return
	}
	var total int64
	for _, f := range req.Files {
		if strings.TrimSpace(f.Name) == "" || f.Size <= 0 {
			writeErr(w, http.StatusUnprocessableEntity, "文件无效")
			return
		}
		total += f.Size
	}
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if !s.H.IsOnline(id) {
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	now := time.Now()
	ids := make([]string, 0, len(req.Files))
	rollback := func() {
		for _, pid := range ids {
			_ = s.St.DeletePush(pid)
		}
	}
	for _, f := range req.Files {
		pid := store.NewID()
		if err := s.St.CreatePush(store.PushRecord{ID: pid, TenantID: sess.TenantID, DeviceID: id, Name: f.Name, Size: f.Size, Status: store.PushPending, Silent: req.Silent, CreatedAt: now}); err != nil {
			rollback()
			log.Printf("[推送] 创建推送记录失败 name=%s: %v", f.Name, err)
			writeErr(w, http.StatusInternalServerError, "创建推送记录失败")
			return
		}
		ids = append(ids, pid)
	}
	for _, pid := range ids {
		if err := s.St.UpdatePush(pid, func(p *store.PushRecord) { p.Status = store.PushQueued }); err != nil {
			rollback()
			log.Printf("[推送] 推送记录入队落库失败 push=%s: %v", pid, err)
			writeErr(w, http.StatusInternalServerError, "创建推送记录失败")
			return
		}
	}
	// 让网页立刻看到新记录，不依赖设备下一次 state 上报
	s.fanoutDeviceState(id, sess.TenantID)
	writeJSON(w, http.StatusOK, map[string]any{"ids": ids})
}

// artifactAvailable 判定推送制品本体是否还在（内存/tmp/持久目录任一）。
// 服务端重启后内存与 tmp 包丢失、只剩推送记录与制品元数据时为 false，
// 网页据此隐藏「重新推送」——点了也下不到包。元数据本身查不到同样 false。
func (s *Server) artifactAvailable(artifactID string) bool {
	if artifactID == "" || s.Art == nil {
		return false
	}
	art, ok := s.St.ArtifactByID(artifactID)
	return ok && s.Art.Exists(art.SHA256)
}

// handlePushList 返回当前设备的推送记录。网页轮询它作为 WS 状态之外的兜底，
// 避免设备不再上报 state 时安装记录永远停在旧状态（如“排队中”）。
// ?all=1 返回本租户全部设备（全局升级弹窗逐台跟随状态用；只查当前设备时
// 非当前设备装完也永远停在“已上传”）。
func (s *Server) handlePushList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, _ := s.currentDeviceID(sess)
	list := s.St.PushesByTenant(sess.TenantID)
	if id != "" && r.URL.Query().Get("all") != "1" {
		list = s.St.PushesByDevice(id) // 安装记录按设备存，天然只带这台设备的
	}
	items := make([]map[string]any, 0)
	for _, p := range list {
		status, note := p.Status, p.Note
		if (status == store.PushQueued || status == store.PushUploaded) && time.Since(p.CreatedAt) > 10*time.Minute {
			status = store.PushFailed
			if note == "" {
				note = "设备长时间未响应（可能离线），请确认设备在线后重新推送"
			}
		}
		size := p.Size
		if size <= 0 && p.ArtifactID != "" {
			if art, ok := s.St.ArtifactByID(p.ArtifactID); ok {
				size = art.Size
			}
		}
		items = append(items, map[string]any{
			"id": p.ID, "deviceId": p.DeviceID, "name": p.Name, "size": size, "status": status, "note": note,
			"time": p.CreatedAt.UnixMilli(), "artifactId": p.ArtifactID, "artifactAvailable": s.artifactAvailable(p.ArtifactID), "silent": p.Silent,
			"loaded": p.Loaded, "speed": p.Speed, "method": p.Method,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handlePushSub(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	// 推送子操作（上传/install/open/cancel/retry/delete/chunk）全部强制 POST，
	// 防止跨站 GET 触发状态变更。
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/push/"), "/")
	parts := strings.Split(rest, "/")
	if rest == "" || len(parts) > 2 {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	pid := parts[0]
	rec, ok := s.St.PushByID(pid)
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown push")
		return
	}
	if rec.TenantID != sess.TenantID {
		writeErr(w, http.StatusForbidden, "cross-tenant access")
		return
	}
	if len(parts) == 1 {
		s.handlePushUpload(w, r, sess, rec)
		return
	}
	switch parts[1] {
	case "install":
		s.pushAction(w, r, rec, "push_install")
	case "open":
		s.pushAction(w, r, rec, "push_open")
	case "cancel":
		applied := false
		if err := s.St.UpdatePush(rec.ID, func(p *store.PushRecord) {
			// 终态守卫：已安装/已失败不被取消改写（锁内判定）
			if store.PushTerminal(p.Status) {
				return
			}
			p.Status = store.PushCanceled
			applied = true
		}); err != nil {
			log.Printf("[推送] 取消推送落库失败 push=%s，未下发取消: %v", rec.ID, err)
			writeErr(w, http.StatusInternalServerError, "取消推送保存失败")
			return
		}
		os.Remove(pushPartPath(rec.ID))
		// 取消帧丢失（断线）靠设备上线时 replayPendingPushes 重发补偿；
		// sent 如实回报前端，不假装已送达。
		if applied {
			s.OnPushTerminal(rec.ID)
		}
		sent := applied && s.H.SendFrame(rec.DeviceID, map[string]any{"t": "cmd", "op": "push_cancel", "args": map[string]any{"pushId": rec.ID, "artifactId": rec.ArtifactID}}) == nil
		if applied && !sent {
			log.Printf("[推送] 取消帧未送达（设备离线/断线）push=%s，上线重发", rec.ID)
		}
		s.fanoutDeviceState(rec.DeviceID, rec.TenantID)
		writeJSON(w, http.StatusOK, map[string]any{"sent": sent, "applied": applied})
	case "retry":
		s.handlePushRetry(w, r, rec)
	case "delete":
		os.Remove(pushPartPath(rec.ID))
		s.handlePushDelete(w, r, rec)
	case "chunk":
		s.handlePushChunk(w, r, sess, rec)
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) handlePushUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session, rec store.PushRecord) {
	if !s.pushUploadAllowed(rec) {
		writeErr(w, http.StatusConflict, "push canceled")
		return
	}
	// 设备在线内存优先；离线排队才落 artifacts/ 持久化等上线补发。
	persist := !s.H.IsOnline(rec.DeviceID)
	var sha string
	var size int64
	var err error
	if persist {
		sha, size, err = s.Art.Save(r.Body)
	} else {
		sha, size, err = s.Art.SaveTempSized(r.Body, r.ContentLength)
	}
	if err != nil {
		s.failPush(rec, "保存安装包失败："+err.Error())
		writeErr(w, http.StatusInternalServerError, "save failed")
		return
	}
	s.completePushUpload(w, rec, sess, sha, size, persist)
}

func (s *Server) pushUploadAllowed(rec store.PushRecord) bool {
	cur, ok := s.St.PushByID(rec.ID)
	return ok && cur.TenantID == rec.TenantID && (cur.Status == store.PushPending || cur.Status == store.PushQueued)
}

// handlePushChunk 分片上传安装包：浏览器按 2MB 分片 POST 原始字节，最后一片 finish=1 时合并校验。
// 单请求体积因此远低于网关限制，解决大 APK 上传被网关拒绝、记录永远停在“排队中”的问题。
func (s *Server) handlePushChunk(w http.ResponseWriter, r *http.Request, sess *auth.Session, rec store.PushRecord) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.pushUploadAllowed(rec) {
		os.Remove(pushPartPath(rec.ID))
		writeErr(w, http.StatusConflict, "push canceled")
		return
	}
	appendChunk := r.URL.Query().Get("append") == "1"
	finish := r.URL.Query().Get("finish") == "1"
	part := pushPartPath(rec.ID)
	if err := ensureRelayTmpDir(); err != nil {
		s.failPush(rec, "创建临时目录失败："+err.Error())
		writeErr(w, http.StatusInternalServerError, "open failed")
		return
	}
	flags := os.O_CREATE | os.O_WRONLY
	if appendChunk {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o600)
	if err != nil {
		s.failPush(rec, "创建临时安装包失败："+err.Error())
		writeErr(w, http.StatusInternalServerError, "open failed")
		return
	}
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, 8<<20))
	cerr := f.Close()
	if err != nil || cerr != nil {
		os.Remove(part)
		msg := "写入安装包失败"
		if err != nil {
			msg += "：" + err.Error()
		}
		s.failPush(rec, msg)
		writeErr(w, http.StatusInternalServerError, "write failed")
		return
	}
	if !s.pushUploadAllowed(rec) {
		os.Remove(part)
		writeErr(w, http.StatusConflict, "push canceled")
		return
	}
	if !finish {
		writeJSON(w, http.StatusOK, map[string]any{"received": n})
		return
	}
	persist := !s.H.IsOnline(rec.DeviceID)
	var sha string
	var size int64
	if persist {
		var src *os.File
		src, err = os.Open(part)
		if err == nil {
			sha, size, err = s.Art.Save(src)
			src.Close()
		}
		os.Remove(part)
	} else {
		// 分片合并文件已在 tmp，改名接管即可，不整包读进内存。
		sha, size, err = s.Art.AdoptTempPath(part)
		if err != nil {
			os.Remove(part)
		}
	}
	if err != nil {
		s.failPush(rec, "保存安装包失败："+err.Error())
		writeErr(w, http.StatusInternalServerError, "save failed")
		return
	}
	s.completePushUpload(w, rec, sess, sha, size, persist)
}

func pushPartPath(id string) string { return relayTmpPath("bbcast-push-" + id + ".part") }

// failPush 把推送记录标记为失败并立即刷新网页，避免异常时长期停留在“排队中”。
// 终态守卫：上传期间已被取消/已安装的记录不被迟到的失败标记改写。
func (s *Server) failPush(rec store.PushRecord, note string) {
	applied := false
	if err := s.St.UpdatePush(rec.ID, func(p *store.PushRecord) {
		if store.PushTerminal(p.Status) {
			return
		}
		p.Status = store.PushFailed
		p.Note = note
		applied = true
	}); err != nil {
		log.Printf("[推送] 标记失败落库失败 push=%s: %v", rec.ID, err)
		return
	} else if !applied {
		log.Printf("[推送] 记录已是终态，忽略失败标记 push=%s：%s", rec.ID, note)
		return
	}
	s.OnPushTerminal(rec.ID)
	s.fanoutDeviceState(rec.DeviceID, rec.TenantID)
	log.Printf("[推送] 失败 name=%s push=%s：%s", rec.Name, rec.ID, note)
}

// completePushUpload 安装包保存后的公共收尾：登记制品、更新状态、下发设备并刷新网页。
// persist=true 表示本体已落 artifacts/（离线排队），元数据同步入库供跨重启补发。
func (s *Server) completePushUpload(w http.ResponseWriter, rec store.PushRecord, sess *auth.Session, sha string, size int64, persist bool) {
	pkg, ver := apkmeta.PackageName(s.Art.LocalPath(sha))
	art := store.Artifact{
		ID: store.NewID(), TenantID: sess.TenantID, SHA256: sha, Size: size, Name: rec.Name,
		Pkg: pkg, VerName: ver, CreatedAt: time.Now(), CreatedBy: sess.UserID, Persisted: persist,
	}
	if err := s.St.CreateArtifact(art); err != nil {
		s.failPush(rec, "登记制品失败："+err.Error())
		writeErr(w, http.StatusInternalServerError, "登记制品失败")
		return
	}
	applied := false
	curStatus := ""
	if err := s.St.UpdatePush(rec.ID, func(p *store.PushRecord) {
		curStatus = p.Status
		// 终态守卫：上传期间网页取消（或已安装/已失败）后，收尾不得把
		// 记录改回 UPLOADED 并下发安装——取消必须赢过迟到的上传完成。
		if store.PushTerminal(p.Status) {
			return
		}
		p.ArtifactID = art.ID
		p.Size = size
		p.Status = store.PushUploaded
		applied = true
	}); err != nil {
		// 推送记录未更新：不下发设备（否则记录状态与设备下载脱节），
		// 清理刚登记的无引用制品，标记失败并报 500 不假装成功。
		s.prunePushArtifacts([]string{art.ID})
		s.failPush(rec, "更新推送记录失败："+err.Error())
		writeErr(w, http.StatusInternalServerError, "更新推送记录失败")
		return
	}
	if !applied {
		// 已取消等终态：不下发、清理刚登记的无引用制品，如实回报当前状态。
		s.prunePushArtifacts([]string{art.ID})
		log.Printf("[推送] 上传收尾时记录已是终态 %s，不下发 name=%s push=%s", curStatus, rec.Name, rec.ID)
		s.fanoutDeviceState(rec.DeviceID, rec.TenantID)
		writeJSON(w, http.StatusOK, map[string]any{"status": curStatus, "applied": false})
		return
	}
	if s.Art != nil {
		s.Art.Retain(sha)
	}
	s.H.SendFrame(rec.DeviceID, map[string]any{
		"t": "artifact", "artifactId": art.ID, "pushId": rec.ID, "url": "/dl/" + art.ID,
		"sha256": sha, "size": size, "name": rec.Name, "silent": rec.Silent,
	})
	if !s.H.IsOnline(rec.DeviceID) {
		log.Printf("[推送] 安装包已保存但设备离线，等待上线补偿下发 name=%s push=%s", rec.Name, rec.ID)
	} else {
		log.Printf("[推送] 已下发安装包 name=%s push=%s size=%d", rec.Name, rec.ID, size)
	}
	// 立刻刷新网页状态，不再依赖设备下一次 state 上报（否则会长时间停留在“排队中”）
	s.fanoutDeviceState(rec.DeviceID, rec.TenantID)
	writeJSON(w, http.StatusOK, map[string]any{"status": store.PushUploaded})
}

// fanoutDeviceState 把服务端推送记录与设备最近状态合并后推送给浏览器。
func (s *Server) fanoutDeviceState(deviceID, tenantID string) {
	dc, ok := s.H.Get(deviceID)
	if !ok {
		return
	}
	st := dc.State()
	if st == nil {
		return
	}
	if msg := agent.BuildBrowserState(s.St, tenantID, deviceID, dc.Caps(), dc.RemoteIP, st, s.artifactAvailable); msg != nil {
		s.H.FanoutState(tenantID, deviceID, msg)
	}
}

func (s *Server) pushAction(w http.ResponseWriter, r *http.Request, rec store.PushRecord, op string) {
	if rec.ArtifactID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "no artifact")
		return
	}
	// 设备端 Pushes 记录以 pushId(=rec.ID) 为键；同时带上 artifactId 供下载用。
	res, code, reason := s.relayTo(r, rec.DeviceID, op, map[string]any{"artifactId": rec.ArtifactID, "pushId": rec.ID}, 15000)
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": resultText(res)})
}

func (s *Server) handlePushesClear(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.doRelay(r, sess, "pushes_clear", map[string]any{}, 8000)
	artIDs := pushArtifactIDs(s.St.PushesByTenant(sess.TenantID))
	if n := s.St.ClearFinishedPushes(sess.TenantID); n > 0 {
		s.prunePushArtifacts(artIDs)
		log.Printf("[推送] 已清除本租户 %d 条已结束/过期记录", n)
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handlePushDelete(w http.ResponseWriter, r *http.Request, rec store.PushRecord) {
	if err := s.St.DeletePush(rec.ID); err != nil {
		log.Printf("[推送] 删除推送记录失败 push=%s，未下发删除: %v", rec.ID, err)
		writeErr(w, http.StatusInternalServerError, "删除推送记录失败")
		return
	}
	// 墓碑先记：删除帧丢失时设备上线重发（记录已删库，无墓碑无从补偿）
	s.noteDeletedPush(rec.DeviceID, rec.ID, rec.ArtifactID)
	sent := s.H.SendFrame(rec.DeviceID, map[string]any{"t": "cmd", "op": "push_delete", "args": map[string]any{"pushId": rec.ID, "artifactId": rec.ArtifactID}}) == nil
	if !sent {
		log.Printf("[推送] 删除帧未送达（设备离线/断线）push=%s，上线重发", rec.ID)
	}
	s.prunePushArtifacts([]string{rec.ArtifactID})
	s.fanoutDeviceState(rec.DeviceID, rec.TenantID)
	writeJSON(w, http.StatusOK, map[string]any{"sent": sent})
}

func (s *Server) handlePushRetry(w http.ResponseWriter, r *http.Request, rec store.PushRecord) {
	if rec.ArtifactID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "no artifact to retry")
		return
	}
	art, ok := s.St.ArtifactByID(rec.ArtifactID)
	if !ok {
		writeErr(w, http.StatusNotFound, "artifact not found")
		return
	}
	// 本体已丢（服务端重启后内存/tmp 包没了）：明确报错，不建一条
	// 注定下载失败的推送记录。网页侧同口径隐藏重新推送按钮。
	if s.Art == nil || !s.Art.Exists(art.SHA256) {
		writeErr(w, http.StatusGone, "artifact file gone, please upload again")
		return
	}
	if !s.H.IsOnline(rec.DeviceID) {
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	pid := store.NewID()
	if err := s.St.CreatePush(store.PushRecord{
		ID: pid, TenantID: rec.TenantID, DeviceID: rec.DeviceID,
		ArtifactID: rec.ArtifactID, Name: rec.Name, Size: art.Size, Silent: rec.Silent,
		Status: store.PushUploaded, CreatedAt: time.Now(),
	}); err != nil {
		log.Printf("[推送] 重试创建推送记录失败 name=%s，未下发: %v", rec.Name, err)
		writeErr(w, http.StatusInternalServerError, "创建推送记录失败")
		return
	}
	if s.Art != nil {
		s.Art.Retain(art.SHA256)
	}
	s.H.SendFrame(rec.DeviceID, map[string]any{
		"t": "artifact", "artifactId": art.ID, "pushId": pid,
		"url": "/dl/" + art.ID, "sha256": art.SHA256, "size": art.Size, "name": rec.Name, "silent": rec.Silent,
	})
	log.Printf("[推送] 重新推送 name=%s push=%s device=%s", rec.Name, pid, rec.DeviceID)
	writeJSON(w, http.StatusOK, map[string]any{"id": pid})
}

func (s *Server) handleEnrollCodes(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "owner only")
		return
	}
	code, err := auth.GenerateEnrollCode()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成入网码失败")
		return
	}
	exp := time.Now().Add(10 * time.Minute)
	if err := s.St.CreateEnrollCode(store.EnrollCode{
		CodeHash: auth.HashEnrollCode(code), TenantID: sess.TenantID, ExpiresAt: exp, CreatedAt: time.Now(),
	}); err != nil {
		log.Printf("[入网码] 保存入网码失败，未审计未下发: %v", err)
		writeErr(w, http.StatusInternalServerError, "保存入网码失败")
		return
	}
	s.St.Audit("enrollcode.create", map[string]any{"tenantId": sess.TenantID})
	writeJSON(w, http.StatusOK, map[string]any{"code": code, "expiresAt": exp})
}

// truncateRunes 按字符截断，避免只按字节截断把中文拆坏。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// handleEnroll：客户端「直接入网」。安全模型是「服务端控制客户端」，客户端只需信任内置的域名 + 公钥（TLS 固定 CA）。
// 同一公钥视为同一设备，重复入网复用其 id。
// maxDevicesPerTenant 单租户未吊销设备上限：入网是未登录接口，
// 无上限时攻击者可批量伪造公钥写爆数据库/设备列表。
const maxDevicesPerTenant = 500

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// 入网限流（按来源 IP 原子预占）：新建设备与非法请求计数，
	// 已知设备复用/已吊销/证书不符等合法重试退回名额——客户端失败时
	// 每 5 秒重试，不能把同 NAT 下的其它设备一起锁死。
	limiter := s.enrollLimiter()
	ipKey := "enroll:" + s.remoteIP(r)
	_, retryAfter, blocked := limiter.Reserve(ipKey)
	if blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, "入网尝试过于频繁，请稍后再试")
		return
	}
	counted := true
	defer func() {
		if !counted {
			limiter.Refund(ipKey)
		}
	}()
	var req struct {
		PubKey string `json:"pubKey"`
		Name   string `json:"name"`
		Brand  string `json:"brand"`
		Model  string `json:"model"`
		System string `json:"system"`
		Arch   string `json:"arch"`
		SDK    int    `json:"sdk"`
		AppVer string `json:"appVer"`
		// CertFingerprint 客户端内置/已保存的服务端证书指纹。
		// 新设备必须与当前证书一致（换证后旧打包客户端无法入网）；
		// 已入网设备（公钥已登记）豁免，上线走 welcome 过渡证明换证。
		CertFingerprint string `json:"certFingerprint"`
		// Watchdogs 入网上报的看门狗开关（只存上报的已知键子集）；库里已有期望值时不覆盖
		Watchdogs map[string]bool `json:"watchdogs"`
	}
	// 入网是未登录接口：限制请求体与字段长度，避免伪造请求写爆数据库。
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.PubKey == "" {
		writeErr(w, http.StatusUnprocessableEntity, "缺少公钥")
		return
	}
	pub, err := base64.StdEncoding.DecodeString(req.PubKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeErr(w, http.StatusUnprocessableEntity, "公钥无效")
		return
	}
	name := truncateRunes(strings.TrimSpace(req.Name), 64)
	if name == "" {
		name = "未命名设备"
	}
	model := truncateRunes(strings.TrimSpace(req.Model), 64)
	brand := truncateRunes(strings.TrimSpace(req.Brand), 64)
	system := truncateRunes(strings.TrimSpace(req.System), 64)
	arch := truncateRunes(strings.TrimSpace(req.Arch), 64)
	appVer := truncateRunes(strings.TrimSpace(req.AppVer), 64)
	const tenant = "tenant-default"
	now := time.Now()
	if exist, ok := s.St.DeviceByPubKey(tenant, req.PubKey); ok {
		counted = false // 已知公钥：合法重试不占限流名额
		// 删除设备/审核拒绝拉黑都保留吊销墓碑：同一把公钥不能再靠重新
		// 入网“复活”，须管理员在黑名单区解除删墓碑后才可重新申请。
		if exist.Revoked {
			writeErr(w, http.StatusForbidden, "设备已被吊销，请联系管理员")
			return
		}
		// 复用路径未验签（只有公钥，无私钥签名证明）：不写任何期望值/设备资料。
		// 否则知道公钥者可在老设备首次 state 上报前抢写空看门狗期望（全关）
		// 并覆盖/清空 brand/model/system/arch/sdk/appVer。真设备随后 hello
		// 验签连接，state 上报（persistDeviceState）会补齐资料与看门狗。
		writeJSON(w, http.StatusOK, map[string]any{"deviceId": exist.ID, "reused": true})
		return
	}
	if normalizeFingerprint(req.CertFingerprint) != normalizeFingerprint(s.Pki.Fingerprint()) {
		counted = false // 旧打包客户端的合法重试，不占名额
		writeErr(w, http.StatusForbidden, "服务端证书已更换，请安装用新证书打包的客户端")
		return
	}
	dev := store.Device{
		ID: store.NewID(), TenantID: tenant, Name: name, NameDesired: name, Brand: brand, Model: model, System: system, Arch: arch, SDK: req.SDK, AppVer: appVer,
		PubKeyB64: req.PubKey, CreatedAt: now, LastSeen: now,
		// 新设备默认隐藏设备上的诊断入口（客户端首次安装也是隐藏）；诊断/开机自启以数据库为真值，握手下发。
		// 开机自启必须 -1（未知）：零值 0 是「已确认关闭」，握手会下发 false 把客户端默认开关掉。
		DiagOff: true, AutoStart: -1, AutoStartDesired: true, CalcStart: -1, CalcStartDesired: -1,
	}
	if len(req.Watchdogs) > 0 {
		dev.Watchdogs = store.EncodeWatchdogs(req.Watchdogs)
	}
	// 入网审核开启：新公钥不落库，申请存内存待审表，返回 403 让客户端
	// 现有重试循环持续重试；管理员批准落库后，下一次重试命中上方复用
	// 路径拿到 deviceId。审核前无 deviceId、不握手、无法上报。
	// 已入网/已吊销公钥在上方已处理，不受审核影响。
	if s.enrollApprovalOn(tenant) {
		created, full := s.noteEnrollPending(dev, s.remoteIP(r), now)
		if full {
			writeErr(w, http.StatusTooManyRequests, "待审申请过多，请稍后再试")
			return
		}
		if !created {
			counted = false // 同公钥待审重试不占限流名额
		}
		writeErr(w, http.StatusForbidden, "等待管理员审核入网")
		return
	}
	// 审核关闭时直接入网，并清掉开关开启期间留下的同公钥待审条目。
	s.dropEnrollPending(req.PubKey)
	// 原子入网：锁内复查同公钥与设备上限，并发请求无法绕过 500 台上限，
	// 同一公钥并发入网也只建一台（后到者复用）。
	out, created, err := s.St.EnrollDevice(dev, maxDevicesPerTenant)
	if err != nil {
		switch {
		case err == store.ErrDeviceLimit:
			writeErr(w, http.StatusForbidden, "设备数量已达上限（500 台），请先删除不用的设备")
		case err == store.ErrDeviceRevoked:
			counted = false
			writeErr(w, http.StatusForbidden, "设备已被吊销，请联系管理员")
		default:
			writeErr(w, http.StatusInternalServerError, "创建设备失败")
		}
		return
	}
	if !created {
		counted = false
		writeJSON(w, http.StatusOK, map[string]any{"deviceId": out.ID, "reused": true})
		return
	}
	s.St.Audit("device.enroll", map[string]any{"tenantId": tenant, "deviceId": out.ID})
	writeJSON(w, http.StatusOK, map[string]any{"deviceId": out.ID})
}

// dlSignatureMaxAge /dl 设备签名有效期：签名覆盖时间戳，捕获的签名
// 最多 7 天后失效，不能无限重放。客户端协议（须与 Android 同步）：
//
//	X-BB-Device: 设备 ID
//	X-BB-Ts:     Unix 秒（十进制字符串）
//	X-BB-Sig:    base64(ed25519.Sign(私钥, "BBCAST-DL-V1\x00" + 制品ID + "\x00" + X-BB-Ts))
const dlSignatureMaxAge = 7 * 24 * time.Hour

// dlSignatureClockSkew 允许设备时钟略快于服务端。
const dlSignatureClockSkew = 10 * time.Minute

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/dl/")
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusNotFound, "unknown artifact")
		return
	}
	deviceID := r.Header.Get("X-BB-Device")
	sigB64 := r.Header.Get("X-BB-Sig")
	tsStr := strings.TrimSpace(r.Header.Get("X-BB-Ts"))
	if deviceID == "" || sigB64 == "" || tsStr == "" {
		writeErr(w, http.StatusUnauthorized, "device auth required")
		return
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "bad timestamp")
		return
	}
	now := time.Now()
	signedAt := time.Unix(ts, 0)
	if now.Sub(signedAt) > dlSignatureMaxAge || signedAt.Sub(now) > dlSignatureClockSkew {
		writeErr(w, http.StatusForbidden, "signature expired")
		return
	}
	dev, ok := s.St.DeviceByID(deviceID)
	if !ok || dev.Revoked {
		writeErr(w, http.StatusUnauthorized, "unknown device")
		return
	}
	pub, err := base64.StdEncoding.DecodeString(dev.PubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeErr(w, http.StatusUnauthorized, "bad key")
		return
	}
	signed := "BBCAST-DL-V1\x00" + id + "\x00" + tsStr
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), []byte(signed), sig) {
		writeErr(w, http.StatusForbidden, "bad signature")
		return
	}
	art, ok := s.St.ArtifactByID(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown artifact")
		return
	}
	if art.TenantID != dev.TenantID {
		writeErr(w, http.StatusForbidden, "cross-tenant access")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", contentDispositionAttachment(art.Name))
	// 文件中转上传的制品计数已发字节，供前端轮询服务端→设备段速度/进度；
	// 推送安装等未登记制品 addRelayServed 直接忽略。
	if r.Method == http.MethodGet {
		w = &countingWriter{ResponseWriter: w, onWrite: func(n int64) { addRelayServed(id, n) }, cancelled: func() bool { return relayCancelled(id) }}
	}
	if data, ok := s.Art.OpenMem(art.SHA256); ok {
		http.ServeContent(w, r, art.Name, art.CreatedAt, bytes.NewReader(data))
		return
	}
	f, err := s.Art.Open(art.SHA256)
	if err != nil {
		writeErr(w, http.StatusNotFound, "artifact file missing")
		return
	}
	defer f.Close()
	http.ServeContent(w, r, art.Name, art.CreatedAt, f)
}

// contentDispositionAttachment 生成净化后的 Content-Disposition：
// 文件名来自上传方，须剥离路径、引号与 CR/LF 等控制字符，防响应头注入；
// 非 ASCII 文件名用 RFC 5987 filename* 编码并给 ASCII 兜底名。
func contentDispositionAttachment(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	var b strings.Builder
	for _, c := range name {
		if c < 0x20 || c == 0x7f || c == '"' {
			continue
		}
		b.WriteRune(c)
	}
	name = strings.TrimSpace(b.String())
	if name == "" || name == "." {
		name = "download"
	}
	if cd := mime.FormatMediaType("attachment", map[string]string{"filename": name}); cd != "" {
		return cd
	}
	return `attachment; filename="download"`
}

// handleLocations 返回本租户各设备的最新定位（供定位管理页展示）。
func (s *Server) handleLocations(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	type item struct {
		DeviceID  string    `json:"deviceId"`
		Name      string    `json:"name"`
		Model     string    `json:"model"`
		Online    bool      `json:"online"`
		Lat       float64   `json:"lat"`
		Lng       float64   `json:"lng"`
		Accuracy  float64   `json:"accuracy"`
		Provider  string    `json:"provider"`
		UpdatedAt time.Time `json:"updatedAt"`
		HasLoc    bool      `json:"hasLoc"`
		Locating  bool      `json:"locating"`
		// MsgSeq/MsgKind/MsgReason 定位页共享消息轮询兜底（广播丢失时
		// 前端按序号补显示；首次只建基线）。
		MsgSeq    uint64 `json:"msgSeq"`
		MsgKind   string `json:"msgKind"`
		MsgReason string `json:"msgReason"`
	}
	list := make([]item, 0)
	for _, d := range s.St.DevicesByTenant(sess.TenantID) {
		if d.Revoked {
			continue
		}
		it := item{DeviceID: d.ID, Name: d.Name, Model: d.Model, Online: s.H.IsOnline(d.ID), Locating: s.St.Locating(d.ID)}
		it.MsgSeq, it.MsgKind, it.MsgReason = s.locationMsgSnapshot(sess.TenantID, d.ID)
		if loc, ok := s.St.LocationByDevice(d.ID); ok {
			it.Lat = loc.Lat
			it.Lng = loc.Lng
			it.Accuracy = loc.Accuracy
			it.Provider = loc.Provider
			it.UpdatedAt = loc.UpdatedAt
			it.HasLoc = true
		}
		list = append(list, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"locations": list})
}

// handleLocationControl 控制当前设备开始/停止定位采集（服务端控制）。
func (s *Server) handleLocationControl(w http.ResponseWriter, r *http.Request, sess *auth.Session, op string) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// 停止定位时先结束轨迹，再下发停止指令。即使设备此刻离线、指令下发失败，
	// 服务端也不能留下一个永远 RECORDING 的轨迹。
	if op == "stop" {
		if id, ok := s.currentDeviceID(sess); ok {
			if _, err := s.tracks().Stop(sess.TenantID, id, ""); err == nil {
				log.Printf("[轨迹] 停止定位，已结束设备 %s 的活动轨迹", id)
			}
			// 轨迹已结束先广播，其他浏览器轨迹按钮立即同步，不等停止指令往返。
			s.broadcastLocationShare(sess.TenantID, id)
		}
	}
	// 开定位先记“正在请求”共享消息并广播：另一浏览器立即看到与
	// 发起端同一条提示，不等设备往返（最长 8 秒）才同步。
	if op == "start" {
		if id, ok := s.currentDeviceID(sess); ok {
			s.noteLocationMsg(sess.TenantID, id, "starting", "")
			s.broadcastLocationShare(sess.TenantID, id)
		}
	}
	res, code, reason := s.doRelay(r, sess, "location_"+op, map[string]any{}, 8000)
	if code != http.StatusOK {
		// 轨迹已经在上面结束；设备离线时停止指令下发失败不应让网页显示“停止失败”。
		if op == "stop" && strings.Contains(reason, "offline") {
			// 设备离线采集必然已停（或上线后由轨迹/指令决定），落权威关闭状态。
			if id, ok := s.currentDeviceID(sess); ok {
				s.St.SetLocating(id, false)
				s.noteLocationMsg(sess.TenantID, id, "stopped", "")
				s.broadcastLocationShare(sess.TenantID, id)
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "warning": reason})
			return
		}
		if id, ok := s.currentDeviceID(sess); ok {
			kind := "start_fail"
			if op == "stop" {
				kind = "stop_fail"
			}
			s.noteLocationMsg(sess.TenantID, id, kind, reason)
			s.broadcastLocationShare(sess.TenantID, id)
		}
		writeErr(w, code, reason)
		return
	}
	if id, ok := s.currentDeviceID(sess); ok {
		// 开始按设备返回结果、停止成功即关闭；刷新页面按此回显，不靠坐标新鲜度推断。
		s.St.SetLocating(id, op == "start" && res.OK)
		// 消息与按钮一并统一推送：另一浏览器显示与发起端同一条
		// （已开始/已停止/设备侧失败原因），不只同步开关状态。
		switch {
		case op == "start" && res.OK:
			s.noteLocationMsg(sess.TenantID, id, "started", "")
		case op == "start":
			s.noteLocationMsg(sess.TenantID, id, "start_fail_device", res.Reason)
		case res.OK:
			s.noteLocationMsg(sess.TenantID, id, "stopped", "")
		default:
			s.noteLocationMsg(sess.TenantID, id, "stop_fail", res.Reason)
		}
		// 最新指令为准广播全部定位页：B 关定位后无定位帧，A 按钮靠此跟随关闭；
		// B 开定位但设备暂无定位帧时，A 也靠此跟随开启。
		s.broadcastLocationShare(sess.TenantID, id)
	}
	// 把设备侧的可读原因（未授权/定位未开启等）透传给前端，便于定位页做权限/失败提示。
	out := map[string]any{"ok": res.OK}
	if !res.OK && res.Reason != "" {
		out["reason"] = res.Reason
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAudioControl 控制音频采集的开始/停止（服务端控制），并把设备端 started/失败原因回传网页。
// 请求体 deviceId 带了按目标设备处理（校验属本租户），不带按会话当前设备：
// 前端续租/stop 带目标 deviceId 防切设备竞态误停/误续新设备。
func (s *Server) handleAudioControl(w http.ResponseWriter, r *http.Request, sess *auth.Session, op string) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Source   string `json:"source"`
		ForceWs  bool   `json:"forceWs"`
		Aac      bool   `json:"aac"`
		ViewerID string `json:"viewerId"`
		DeviceID string `json:"deviceId"`
		// JoinOnly 接管/续租专用：只加入已在采的音频，绝不拉起采集
		// （任一端停后迟到的接管/续租不得复活）；用户新点开启不带此标记。
		JoinOnly bool `json:"joinOnly"`
		// Purpose talk/listen/live：对讲与录音互斥仲裁用，缺省按普通开启。
		Purpose string `json:"purpose"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)
	args := map[string]any{}
	if req.Source != "" {
		args["source"] = req.Source
	}
	if req.ForceWs {
		args["forceWs"] = true
	}
	if req.Aac {
		args["aac"] = true
	}
	// auto/shell 会按版本逐层尝试内录模式（拉引擎、握手、失败回退），给足时间避免误报超时。
	relayTimeout := 8000
	if op == "start" {
		relayTimeout = 30000
	}
	deviceID, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if deviceID == "" {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	viewer := validViewerID(req.ViewerID)
	// 麦克风仲裁串行：启停/接管与录音启停、screen_stop 按到达顺序
	// 定胜负（开停以最新指令为准），relay 与记状态同临界区完成。
	defer s.lockAudio(deviceID)()
	if op == "start" {
		deviceRec, _ := s.deviceRecordingSnapshot(sess.TenantID, deviceID)
		// 对讲与服务端/设备录音互斥：对讲加入录音麦克风会把扬声器
		// 回声录进去、停对讲还会误停录音，明确冲突不静默加入。
		if req.Purpose == "talk" && (deviceRec || s.serverRecordingActive(sess.TenantID, deviceID)) {
			writeErr(w, http.StatusConflict, "录音进行中，不能开始对讲")
			return
		}
		// 设备录音独占麦克风：再开麦克风监听/对讲会抢 AudioRecord
		// 导致一边静音，明确冲突（内录来源不占麦克风，不拦）。
		if deviceRec && (req.Source == "mic" || req.Purpose == "talk" || req.Purpose == "listen") {
			if req.JoinOnly {
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": false, "shared": false, "reason": "device_recording"})
				return
			}
			writeErr(w, http.StatusConflict, "设备录音进行中，麦克风被占用")
			return
		}
		// 多浏览器共享接管：音频已在采且带 viewerId 登记观看者，不向
		// 设备重发 audio_start（避免重启麦克风打断另一浏览器/录音），
		// 直接回已启动并带当前来源。joinOnly 只加入/续租不拉起；
		// 新点开启（manual）录音中也可加入同一路麦克风监听。
		joined := false
		if viewer != "" {
			if req.JoinOnly {
				joined = s.captureAudioJoin(sess.TenantID, deviceID, viewer)
			} else {
				joined = s.captureAudioJoinManual(sess.TenantID, deviceID, viewer)
			}
		}
		if joined {
			if !req.JoinOnly && (req.Purpose == "listen" || req.Purpose == "talk") {
				s.noteRecordingMsg(sess.TenantID, deviceID, req.Purpose+"_hint", "")
			}
			out := map[string]any{"ok": true, "started": true, "shared": true, "audioGen": s.captureAudioGen(sess.TenantID, deviceID)}
			if src := s.captureAudioSource(sess.TenantID, deviceID); src != "" {
				out["actualSource"] = src
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
		if req.JoinOnly {
			// 已停/录音中非成员续租：明确回未启动，前端同步停本地，
			// 绝不转发 audio_start 复活已停采集。
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": false, "shared": false, "reason": "not_active"})
			return
		}
		if s.serverRecordingActive(sess.TenantID, deviceID) {
			// 无 viewerId 的开启也不能重发 audio_start 打断录音：
			// 麦克风来源按共享已启动回，异源明确冲突。
			if req.Source != "" && req.Source != "mic" {
				writeErr(w, http.StatusConflict, "服务端录音进行中，不能切换音频来源")
				return
			}
			if req.Purpose == "listen" || req.Purpose == "talk" {
				s.noteRecordingMsg(sess.TenantID, deviceID, req.Purpose+"_hint", "")
			}
			out := map[string]any{"ok": true, "started": true, "shared": true, "serverRecording": true, "audioGen": s.captureAudioGen(sess.TenantID, deviceID)}
			if src := s.captureAudioSource(sess.TenantID, deviceID); src != "" {
				out["actualSource"] = src
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	if op == "stop" {
		// 服务端录音进行中停监听：只清监听观看者并广播，不向设备转发
		// audio_stop（会停麦克风打断录音），也不 note audio_stop 清
		// audio 状态；录音继续，全部浏览器同步监听已停。
		if s.noteAudioListenerStop(sess.TenantID, deviceID, viewer) {
			s.noteRecordingMsg(sess.TenantID, deviceID, "stopped", "")
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "serverRecording": true})
			return
		}
		// 任一浏览器停音频都真停：清全部音频观看者后恒转发。
		s.captureLeave(sess.TenantID, deviceID, "audio_stop", viewer)
	}
	if op == "start" && (req.Purpose == "listen" || req.Purpose == "talk") {
		s.noteRecordingMsg(sess.TenantID, deviceID, req.Purpose+"_starting", "")
	}
	res, code, reason := s.relayTo(r, deviceID, "audio_"+op, args, relayTimeout)
	// 记录采集状态供无观看者兜底停止（见 capture_guard.go）；音频来源
	// 以响应 actualSource 优先、请求 source 兜底记录进共享广播。
	s.noteCaptureOpViewerSource(sess.TenantID, deviceID, "audio_"+op, code == http.StatusOK, res.OK, res.Data, viewer, req.Source, req.Aac)
	if code != http.StatusOK {
		if op == "start" && (req.Purpose == "listen" || req.Purpose == "talk") {
			s.noteRecordingMsg(sess.TenantID, deviceID, "error", reason)
		}
		writeErr(w, code, reason)
		return
	}
	out := map[string]any{"ok": res.OK, "audioGen": s.captureAudioGen(sess.TenantID, deviceID)}
	var m map[string]any
	if len(res.Data) > 0 {
		json.Unmarshal(res.Data, &m)
	}
	if v, ok := m["started"]; ok {
		out["started"] = v
	}
	if v, ok := m["reason"]; ok {
		out["reason"] = v
	}
	if v, ok := m["actualSource"]; ok {
		out["actualSource"] = v
	}
	if !res.OK {
		if _, ok := out["reason"]; !ok {
			out["reason"] = resultText(res)
		}
	}
	if op == "stop" && res.OK {
		// 任一端真停音频：全部录音页同步清监听/对讲提示消息。
		s.noteRecordingMsg(sess.TenantID, deviceID, "stopped", "")
	} else if op == "start" && (req.Purpose == "listen" || req.Purpose == "talk") {
		if res.OK && out["started"] != false {
			s.noteRecordingMsg(sess.TenantID, deviceID, req.Purpose+"_hint", "")
		} else {
			r, _ := out["reason"].(string)
			s.noteRecordingMsg(sess.TenantID, deviceID, "error", r)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// deviceOpWhitelist 前端 /api/device/op 实际使用的 op 全集
// （webassets/js/features/{volume,diag}.js、pages/live.js，含 beacon 停止指令）。
// 新增前端 op 时必须同步登记到这里。
var deviceOpWhitelist = map[string]bool{
	"adb_auth":              true,
	"adb_pair":              true,
	"adb_pair_prepare":      true,
	"audio_stop":            true,
	"boot_autostart":        true,
	"capture_join":          true,
	"capture_leave":         true,
	"perm_request":          true,
	"perm_grant_all":        true,
	"perm_grant_all_cancel": true,
	"screen_shot_start":     true,
	"screen_shot_stop":      true,
	"screen_start":          true,
	"screen_stop":           true,
	"screen_virtual_start":  true,
	"screen_virtual_stop":   true,
	"volume_set":            true,
}

// handleDeviceOp 通用设备操作中继：把网页请求的 {op,args} 转发给设备执行并回传结果。
// 用于「设备操作」面板：拍照 / 短信 / 通话记录 / 通讯录 / 文件列表等。
func (s *Server) handleDeviceOp(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Op string `json:"op"`
		// DeviceID 可选：指定目标设备。停止类指令在切设备/页面卸载补发时必须带，
		// 否则按会话当前选中设备转发，会把停止指令误发到刚切换的新设备。
		DeviceID string         `json:"deviceId"`
		Args     map[string]any `json:"args"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Op == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad request")
		return
	}
	// op 白名单：只允许前端实际使用的指令，禁止借通用中继调用任意设备 op
	//（如绕过专用接口的权限/参数校验直接下发 sms_send、文件删除等）。
	if !deviceOpWhitelist[req.Op] {
		writeErr(w, http.StatusForbidden, "op not allowed")
		return
	}
	if req.Args == nil {
		req.Args = map[string]any{}
	}
	viewer := viewerOf(req.Args)
	delete(req.Args, "viewerId") // 服务端共享计数用，不下发设备
	// 多浏览器共享：后打开的浏览器接管已有采集只登记观看者，不重启设备采集；
	// 停止指令任一浏览器发起都真停、清全部观看者（见 capture_share.go）。
	if req.Op == "capture_join" || req.Op == "capture_leave" {
		targetID := req.DeviceID
		if targetID == "" {
			targetID, _ = s.currentDeviceID(sess)
		}
		if targetID != "" {
			if d, ok := s.St.DeviceByID(targetID); !ok || d.TenantID != sess.TenantID || d.Revoked {
				writeErr(w, http.StatusNotFound, "no device")
				return
			}
		}
		if req.Op == "capture_leave" {
			// live 页离开 beacon：最后一个观看者离开立即停采集（播放释放），
			// 仍有观看者只清本人。进麦克风仲裁与录音启停串行。
			if targetID != "" {
				defer s.lockAudio(targetID)()
				s.captureViewerLeave(sess.TenantID, targetID, viewer)
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		sh := s.captureJoin(sess.TenantID, targetID, viewer)
		// 接管/续租补发编码配置：已连接但 config 被慢链路队列丢弃的
		// 浏览器解码器未 configure 会黑屏，续租周期内补到即可恢复；
		// 已 configure 的浏览器同 codec 跳过，不重置解码器。
		if dc, online := s.H.Get(targetID); online {
			if cfg := dc.ScreenConfig(); cfg != nil {
				s.H.FanoutFrame(sess.TenantID, targetID, cfg)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": sh})
		return
	}
	leaveTarget := req.DeviceID
	if leaveTarget == "" {
		leaveTarget, _ = s.currentDeviceID(sess)
	}
	// 停止类指令进麦克风仲裁串行（与 audio 启停/录音启停同锁）：
	// 停止先到则后到接管/续租不复活，录音先到则 screen_stop 不打断。
	if (req.Op == "screen_stop" || req.Op == "audio_stop") && leaveTarget != "" {
		defer s.lockAudio(leaveTarget)()
	}
	// 服务端录音进行中 screen_stop 只停画面：设备端 screen_stop 连带
	// 停音频会把录音后半段录成空文件，改发 virtual/shot stop（都不停
	// 音频），mode 空广播让全部 live 页同步停，录音与监听继续。
	// 跨租户目标先校验 404，绝不把转换后的停止发到他人设备。
	if req.Op == "screen_stop" && leaveTarget != "" {
		if req.DeviceID != "" {
			if d, ok := s.St.DeviceByID(req.DeviceID); !ok || d.TenantID != sess.TenantID || d.Revoked {
				writeErr(w, http.StatusNotFound, "no device")
				return
			}
		}
		if s.screenStopKeepRecording(sess.TenantID, leaveTarget) {
			for _, stopOp := range []string{"screen_virtual_stop", "screen_shot_stop"} {
				res, code, reason := s.relayTo(r, leaveTarget, stopOp, map[string]any{}, 20000)
				s.noteCaptureOpViewer(sess.TenantID, leaveTarget, stopOp, code == http.StatusOK, res.OK, res.Data, viewer)
				if code != http.StatusOK {
					writeErr(w, code, reason)
					return
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"serverRecording": true}})
			return
		}
	}
	// beacon audio_stop 与 /api/audio/stop 同语义：服务端录音进行中
	// 只清监听观看者，不转发 audio_stop 打断录音（跨租户目标
	// noteAudioListenerStop 租户不符返回 false，仍走下面校验 404）。
	if req.Op == "audio_stop" && s.noteAudioListenerStop(sess.TenantID, leaveTarget, viewer) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"serverRecording": true}})
		return
	}
	s.captureLeave(sess.TenantID, leaveTarget, req.Op, viewer)
	// ADB 授权要等用户在设备上点“允许”，无线配对还要等 mDNS 和 SPAKE2+；给网页请求留足时间
	timeout := 20000
	if req.Op == "adb_auth" || req.Op == "adb_pair" {
		timeout = 45000
	}
	// 看屏无无障碍/ADB 通道时客户端触发屏幕共享授权等待确认（25 秒），
	// 中继超时须盖过授权等待，否则前端先报失败、设备随后才出画面。
	if req.Op == "screen_shot_start" {
		timeout = 35000
	}
	var res hub.Result
	var code int
	var reason string
	targetID := req.DeviceID
	if req.DeviceID != "" {
		d, ok := s.St.DeviceByID(req.DeviceID)
		if !ok || d.TenantID != sess.TenantID || d.Revoked {
			writeErr(w, http.StatusNotFound, "no device")
			return
		}
		res, code, reason = s.relayTo(r, d.ID, req.Op, req.Args, timeout)
	} else {
		targetID, _ = s.currentDeviceID(sess)
		res, code, reason = s.doRelay(r, sess, req.Op, req.Args, timeout)
	}
	// 记录采集状态供无观看者兜底停止（见 capture_guard.go）；非采集指令在内部忽略。
	s.noteCaptureOpViewer(sess.TenantID, targetID, req.Op, code == http.StatusOK, res.OK, res.Data, viewer)
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return
	}
	out := map[string]any{"ok": res.OK}
	if len(res.Data) > 0 {
		var d map[string]any
		if json.Unmarshal(res.Data, &d) == nil {
			out["data"] = d
		}
	}
	if !res.OK && res.Reason != "" {
		out["reason"] = res.Reason
	}
	writeJSON(w, http.StatusOK, out)
}

// clampLimit 把网页传入的数量限制在合理区间，避免一次拉取过多数据拖垮设备与中继。
func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func queryLimit(r *http.Request, def, max int) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	return clampLimit(n, def, max)
}

// relayData 执行一次设备指令（会话当前设备），统一按 {ok,data,reason} 返回给页面。
func (s *Server) relayData(w http.ResponseWriter, r *http.Request, sess *auth.Session, op string, args map[string]any, timeoutMs int) bool {
	res, code, reason := s.doRelay(r, sess, op, args, timeoutMs)
	return writeRelayData(w, res, code, reason)
}

// relayDataTo 同 relayData 但下发到指定设备（请求体 deviceId 已校验属本租户）：
// 续租/stop 带目标 deviceId 时防切设备竞态误发到会话当前新设备。
func (s *Server) relayDataTo(w http.ResponseWriter, r *http.Request, deviceID, op string, args map[string]any, timeoutMs int) bool {
	if deviceID == "" {
		writeErr(w, http.StatusNotFound, "no device")
		return false
	}
	res, code, reason := s.relayTo(r, deviceID, op, args, timeoutMs)
	return writeRelayData(w, res, code, reason)
}

func writeRelayData(w http.ResponseWriter, res hub.Result, code int, reason string) bool {
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return false
	}
	out := map[string]any{"ok": res.OK}
	if len(res.Data) > 0 {
		var d map[string]any
		if json.Unmarshal(res.Data, &d) == nil {
			out["data"] = d
		}
	}
	if !res.OK && res.Reason != "" {
		out["reason"] = res.Reason
	}
	writeJSON(w, http.StatusOK, out)
	return res.OK
}

func (s *Server) handleSMSList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "sms_list", map[string]any{"limit": queryLimit(r, 30, 200)}, 15000)
}

func (s *Server) handleCallsList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "calls_list", map[string]any{"limit": queryLimit(r, 30, 200)}, 15000)
}

// handleSMSDelete 删除设备上的单条短信（系统可能因权限限制拒绝，设备会回传明确原因）。
func (s *Server) handleSMSDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.ID <= 0 {
		writeErr(w, http.StatusUnprocessableEntity, "缺少有效的短信 ID")
		return
	}
	s.relayData(w, r, sess, "sms_delete", map[string]any{"id": req.ID}, 15000)
}

// handleCallsDelete 删除设备上的单条通话记录。
func (s *Server) handleCallsDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.ID <= 0 {
		writeErr(w, http.StatusUnprocessableEntity, "缺少有效的通话记录 ID")
		return
	}
	s.relayData(w, r, sess, "calls_delete", map[string]any{"id": req.ID}, 15000)
}

func (s *Server) handleContactsList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "contacts_list", map[string]any{"limit": queryLimit(r, 50, 500)}, 20000)
}

// handleContactsAdd 在设备通讯录中新增联系人（姓名 + 号码）。
func (s *Server) handleContactsAdd(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Name    string   `json:"name"`
		Number  string   `json:"number"`
		Numbers []string `json:"numbers"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	nums := cleanNumbers(req.Numbers, req.Number)
	if req.Name == "" || len(nums) == 0 || len([]rune(req.Name)) > 100 {
		writeErr(w, http.StatusUnprocessableEntity, "姓名或号码无效")
		return
	}
	s.relayData(w, r, sess, "contacts_add", map[string]any{"name": req.Name, "numbers": nums}, 20000)
}

func cleanNumbers(numbers []string, single string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, n := range append(numbers, single) {
		n = strings.TrimSpace(n)
		if n == "" || len(n) > 32 || seen[n] || len(out) >= 10 {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// handleContactsEdit 按联系人 ID 编辑姓名与全部号码。
func (s *Server) handleContactsEdit(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID      int64    `json:"id"`
		Name    string   `json:"name"`
		Numbers []string `json:"numbers"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	nums := cleanNumbers(req.Numbers, "")
	if req.ID <= 0 || req.Name == "" || len(nums) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "联系人信息无效")
		return
	}
	s.relayData(w, r, sess, "contacts_edit", map[string]any{"id": req.ID, "name": req.Name, "numbers": nums}, 20000)
}

// handleContactsDelete 按姓名/号码删除设备通讯录中的联系人。
func (s *Server) handleContactsDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		Number string `json:"number"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Number = strings.TrimSpace(req.Number)
	if req.ID <= 0 && req.Name == "" && req.Number == "" {
		writeErr(w, http.StatusUnprocessableEntity, "缺少联系人信息")
		return
	}
	s.relayData(w, r, sess, "contacts_delete", map[string]any{"id": req.ID, "name": req.Name, "number": req.Number}, 20000)
}

func (s *Server) handleGalleryList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "gallery_list", map[string]any{"limit": queryLimit(r, 24, 120)}, 20000)
}

// handleGalleryFetch 让设备把相册里的原图/原视频直传服务端媒体库，浏览器再用通用播放器播放。
func (s *Server) handleGalleryFetch(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID      int64  `json:"id"`
		Video   bool   `json:"video"`
		Volume  string `json:"volume"`
		FetchID string `json:"fetchId"`
		Name    string `json:"name"` // 可选：共享状态列表显示名，服务端无从得知相册文件名
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.ID == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	// 下载带 fetchId 时异步执行、请求立即返回：设备→服务端段大视频可达分钟级，
	// 阻塞请求会被反代超时断回 504；前端轮询 progress 显示实时速度并收尾。
	// 预览不带 fetchId，保持原阻塞等待。
	fetchID := strings.TrimSpace(req.FetchID)
	if fetchID == "" {
		s.relayData(w, r, sess, "gallery_fetch", map[string]any{"id": req.ID, "video": req.Video, "volume": req.Volume}, 3600000)
		return
	}
	if len(fetchID) > 80 || strings.ContainsAny(fetchID, "/\\") {
		writeErr(w, http.StatusBadRequest, "bad fetch id")
		return
	}
	deviceID, devOK := s.currentDeviceID(sess)
	if !devOK || !s.H.IsOnline(deviceID) {
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	identity := browserIdentityOf(sess)
	name := strings.TrimSpace(req.Name)
	if len([]rune(name)) > 200 {
		name = string([]rune(name)[:200])
	}
	if !startRelayFetchJobFor(fetchID, identity, "gallery_fetch", deviceID, name) {
		writeErr(w, http.StatusConflict, "传输任务 ID 冲突")
		return
	}
	s.relayAsync(deviceID, "gallery_fetch", map[string]any{"id": req.ID, "video": req.Video, "volume": req.Volume}, 3600000,
		func(ok bool, data map[string]any, reason string) {
			finishRelayFetchJob(fetchID, ok, data, reason)
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"accepted": true, "id": fetchID,
	}})
}

func (s *Server) handleGalleryThumb(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// id 与 fetch/delete 一致以数字下发（此前字符串下发靠客户端 optLong 隐式解析）
	id, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	video := r.URL.Query().Get("video") == "1" || r.URL.Query().Get("video") == "true"
	maxPx := 480
	if v, err := strconv.Atoi(r.URL.Query().Get("max")); err == nil && v > 0 {
		maxPx = v
	}
	if maxPx < 120 {
		maxPx = 120
	}
	if maxPx > 1024 {
		maxPx = 1024
	}
	s.relayData(w, r, sess, "gallery_thumb", map[string]any{"id": id, "video": video, "max": maxPx, "volume": r.URL.Query().Get("volume")}, 25000)
}

// handleCameraPhoto 拍照：执行端在设备、状态在服务端共享。请求体
// deviceId 带了按目标设备（在途切设备不误拍新设备）；拍照中状态进
// share state，全部相机页同步显示拍照中、成功后同步提示/刷媒体，
// 多浏览器同时点拍照只下发一次（重复回 409 正在拍照）。
func (s *Server) handleCameraPhoto(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		DeviceID string `json:"deviceId"`
		ViewerID string `json:"viewerId"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	deviceID, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid || deviceID == "" {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if !s.cameraPhotoBegin(sess.TenantID, deviceID, validViewerID(req.ViewerID)) {
		writeErr(w, http.StatusConflict, "正在拍照")
		return
	}
	res, code, reason := s.relayTo(r, deviceID, "camera_photo", nil, 60000)
	photoReason := reason
	if photoReason == "" {
		photoReason = resultText(res)
	}
	s.cameraPhotoFinish(sess.TenantID, deviceID, code == http.StatusOK && res.OK, photoReason)
	writeRelayData(w, res, code, reason)
}

// handleGalleryDelete 删除设备相册里的一张照片或一段视频。
func (s *Server) handleGalleryDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID     int64  `json:"id"`
		Video  bool   `json:"video"`
		Volume string `json:"volume"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.ID == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	s.relayData(w, r, sess, "gallery_delete", map[string]any{"id": req.ID, "video": req.Video, "volume": req.Volume}, 30000)
}

func (s *Server) handleFilesList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "files_list", map[string]any{
		"path":  r.URL.Query().Get("path"),
		"limit": queryLimit(r, 100, 5000),
	}, 20000)
}

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		writeErr(w, http.StatusUnprocessableEntity, "missing path")
		return
	}
	s.relayData(w, r, sess, "files_read", map[string]any{"path": path}, 30000)
}

// handleFileFetch 让设备把文件管理里的图片/视频直传服务端媒体库，供通用播放器预览。
func (s *Server) handleFileFetch(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path string `json:"path"`
		ID   string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusUnprocessableEntity, "missing path")
		return
	}
	// 异步等设备上传完成、请求立即返回：大文件设备→服务端段可达分钟级，
	// 阻塞请求会被反代超时断回 504。前端按 id 轮询 progress 的 state/result 收尾。
	fetchID := strings.TrimSpace(req.ID)
	if fetchID == "" || len(fetchID) > 80 || strings.ContainsAny(fetchID, "/\\") {
		writeErr(w, http.StatusBadRequest, "bad fetch id")
		return
	}
	deviceID, devOK := s.currentDeviceID(sess)
	if !devOK || !s.H.IsOnline(deviceID) {
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	if !startRelayFetchJobFor(fetchID, browserIdentityOf(sess), "files_fetch", deviceID, filepath.Base(strings.TrimSpace(req.Path))) {
		writeErr(w, http.StatusConflict, "传输任务 ID 冲突")
		return
	}
	s.relayAsync(deviceID, "files_fetch", map[string]any{"path": req.Path}, 3600000,
		func(ok bool, data map[string]any, reason string) {
			finishRelayFetchJob(fetchID, ok, data, reason)
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"accepted": true, "id": fetchID,
	}})
}

// handleFileRename 重命名设备上的文件或目录（仅允许同目录内改名）。
func (s *Server) handleFileRename(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Path = strings.TrimSpace(req.Path)
	req.Name = strings.TrimSpace(req.Name)
	if req.Path == "" || req.Name == "" || strings.ContainsAny(req.Name, "/\\") || req.Name == "." || req.Name == ".." {
		writeErr(w, http.StatusUnprocessableEntity, "路径或文件名无效")
		return
	}
	s.relayData(w, r, sess, "files_rename", map[string]any{"path": req.Path, "name": req.Name}, 20000)
}

// handleFileDelete 删除设备上的文件或目录（目录会递归删除）。
func (s *Server) handleFileDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusUnprocessableEntity, "missing path")
		return
	}
	s.relayData(w, r, sess, "files_delete", map[string]any{"path": req.Path}, 30000)
}

// handleFilePaste 复制/移动粘贴：前端只下发 mode+源路径+目标目录，设备端执行
// 并逐项回传结果。复制大文件/目录可达分钟级，同 fetch 走异步任务+轮询收尾，
// 不阻塞 HTTP 请求被反代超时断回 504。
func (s *Server) handleFilePaste(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID    string   `json:"id"`
		Mode  string   `json:"mode"`
		Paths []string `json:"paths"`
		Dest  string   `json:"dest"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Mode = strings.TrimSpace(req.Mode)
	req.Dest = strings.TrimSpace(req.Dest)
	paths := make([]string, 0, len(req.Paths))
	for _, p := range req.Paths {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	if (req.Mode != "copy" && req.Mode != "move") || req.Dest == "" || len(paths) == 0 || len(paths) > 500 {
		writeErr(w, http.StatusUnprocessableEntity, "路径或文件名无效")
		return
	}
	jobID := strings.TrimSpace(req.ID)
	if jobID == "" || len(jobID) > 80 || strings.ContainsAny(jobID, "/\\") {
		writeErr(w, http.StatusBadRequest, "bad fetch id")
		return
	}
	deviceID, devOK := s.currentDeviceID(sess)
	if !devOK || !s.H.IsOnline(deviceID) {
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	pasteName := filepath.Base(paths[0])
	if len(paths) > 1 {
		pasteName = fmt.Sprintf("%s 等 %d 项", pasteName, len(paths))
	}
	if !startRelayFetchJobFor(jobID, browserIdentityOf(sess), "files_paste", deviceID, pasteName) {
		writeErr(w, http.StatusConflict, "传输任务 ID 冲突")
		return
	}
	s.relayAsync(deviceID, "files_paste", map[string]any{
		"mode": req.Mode, "paths": paths, "dest": req.Dest,
	}, 3600000, func(ok bool, data map[string]any, reason string) {
		finishRelayFetchJob(jobID, ok, data, reason)
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"accepted": true, "id": jobID,
	}})
}

// handleFilePermission 让设备打开系统「所有文件访问权限」设置页。
func (s *Server) handleFilePermission(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "files_permission", map[string]any{}, 15000)
}

func (s *Server) handleAppsList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "apps_list", map[string]any{"limit": queryLimit(r, 200, 500)}, 20000)
}

func (s *Server) handleAppPermissions(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Package string `json:"package"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.Package) == "" {
		writeErr(w, http.StatusUnprocessableEntity, "invalid package")
		return
	}
	s.relayData(w, r, sess, "app_permissions", map[string]any{"package": strings.TrimSpace(req.Package)}, 20000)
}

// handleAppUninstall 卸载设备应用：单包 package 或批量 packages，
// 设备端逐个走静默链（ADB/无障碍/root），失败回退系统卸载确认框，逐个结果回报。
func (s *Server) handleAppUninstall(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Package  string   `json:"package"`
		Packages []string `json:"packages"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	seen := map[string]bool{}
	pkgs := make([]string, 0, len(req.Packages)+1)
	for _, pkg := range append([]string{req.Package}, req.Packages...) {
		pkg = strings.TrimSpace(pkg)
		if pkg == "" || seen[pkg] {
			continue
		}
		if len(pkg) > 255 {
			writeErr(w, http.StatusUnprocessableEntity, "invalid package")
			return
		}
		seen[pkg] = true
		pkgs = append(pkgs, pkg)
	}
	if len(pkgs) == 0 || len(pkgs) > 100 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid package")
		return
	}
	if len(pkgs) == 1 {
		s.relayData(w, r, sess, "app_uninstall", map[string]any{"package": pkgs[0]}, 45000)
		return
	}
	// 批量逐个卸载，无障碍/手动确认每项最长约 20 秒，超时按数量放宽（上限 15 分钟）
	timeout := 30000 + len(pkgs)*25000
	if timeout > 900000 {
		timeout = 900000
	}
	s.relayData(w, r, sess, "app_uninstall", map[string]any{"packages": pkgs}, timeout)
}

func (s *Server) handleAppClose(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Package string `json:"package"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Package = strings.TrimSpace(req.Package)
	if req.Package == "" || len(req.Package) > 255 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid package")
		return
	}
	s.relayData(w, r, sess, "app_close", map[string]any{"package": req.Package}, 15000)
}

func (s *Server) handleAppOpen(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Package string `json:"package"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Package = strings.TrimSpace(req.Package)
	if req.Package == "" || len(req.Package) > 255 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid package")
		return
	}
	s.relayData(w, r, sess, "app_open", map[string]any{"package": req.Package}, 15000)
}

// normalizeFingerprint 指纹比较忽略冒号/大小写/空白。
func normalizeFingerprint(s string) string {
	r := strings.NewReplacer(":", "", " ", "", "-", "")
	return strings.ToUpper(r.Replace(strings.TrimSpace(s)))
}
