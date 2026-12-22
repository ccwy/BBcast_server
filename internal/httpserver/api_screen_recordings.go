package httpserver

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
)

// 录屏页后端状态：只有两种模式——
//   - server（服务端录制）：客户端实时帧 kind=5 上报，服务端内存缓冲样本，
//     停止后纯 Go 封装 MP4/GIF 落媒体库 screen-recordings 持久化；
//   - client（客户端录制）：进行中只在设备本地，停止后客户端上传成品
//     到同一媒体库目录。
//
// 进行中任务只记内存（多浏览器共享、任一端可停，最新指令为准），不落库。
// 服务端重启后以设备实际状态对账：client 模式可接管（成品还在设备本地），
// server 模式无缓冲不可接管（见 adoptScreenRecording）。
type screenRecordingActive struct {
	Mode        string `json:"mode"`        // server | client
	Format      string `json:"format"`      // mp4 | gif
	Channel     string `json:"channel"`     // projection | adb | accessibility
	Sound       bool   `json:"sound"`       // 兼容字段：soundSource != none
	SoundSource string `json:"soundSource"` // none | shell | screen
	Name        string `json:"name"`
	StartedAt   int64  `json:"startedAt"` // Unix 毫秒，前端据此算已录时长
	// Received server 模式累计已接收帧字节（快照时从会话填，
	// 前端实时流量/速度显示同录音页）；client 模式恒 0。
	Received int64 `json:"received"`
	// stopping 停止在途标记（不下发前端）：双浏览器同时停时后到者明确冲突，
	// 不重复下发 stop 把先到者的封装/上传打断。
	stopping bool
}

type screenRecordingResult struct {
	Seq    uint64 `json:"seq"`
	State  string `json:"state"` // done | error
	Reason string `json:"reason,omitempty"`
	Name   string `json:"name,omitempty"`
	Mode   string `json:"mode,omitempty"`
}

func screenRecKey(tenant, deviceID string) string { return tenant + "\x00" + deviceID }

func (s *Server) screenRecSnapshot(tenant, deviceID string) (*screenRecordingActive, *screenRecordingResult) {
	s.screenRecMu.Lock()
	defer s.screenRecMu.Unlock()
	var active *screenRecordingActive
	if a, ok := s.screenRec[screenRecKey(tenant, deviceID)]; ok {
		cp := a
		if sess := s.screenRecSessions[screenRecKey(tenant, deviceID)]; sess != nil {
			cp.Received = sess.received
		}
		active = &cp
	}
	var result *screenRecordingResult
	if r, ok := s.screenRecResults[screenRecKey(tenant, deviceID)]; ok {
		cp := r
		result = &cp
	}
	return active, result
}

func (s *Server) broadcastScreenRecording(tenant, deviceID string) {
	if s.H == nil || deviceID == "" {
		return
	}
	active, result := s.screenRecSnapshot(tenant, deviceID)
	b, err := json.Marshal(map[string]any{
		"type": "screen_recording_share", "deviceId": deviceID,
		"active": active, "result": result,
	})
	if err == nil {
		s.H.FanoutStatePages(tenant, deviceID, b, "screenrecord")
	}
}

func (s *Server) noteScreenRecResult(tenant, deviceID, state, reason, name, mode string) {
	s.screenRecMu.Lock()
	if s.screenRecResults == nil {
		s.screenRecResults = make(map[string]screenRecordingResult)
	}
	key := screenRecKey(tenant, deviceID)
	r := s.screenRecResults[key]
	r.Seq++
	r.State, r.Reason, r.Name, r.Mode = state, reason, name, mode
	s.screenRecResults[key] = r
	s.screenRecMu.Unlock()
	s.broadcastScreenRecording(tenant, deviceID)
}

// clearScreenRec 删除进行中任务与 server 会话缓冲，返回被清的 active（无则 nil）。
func (s *Server) clearScreenRec(tenant, deviceID string) *screenRecordingActive {
	s.screenRecMu.Lock()
	defer s.screenRecMu.Unlock()
	key := screenRecKey(tenant, deviceID)
	var active *screenRecordingActive
	if a, ok := s.screenRec[key]; ok {
		cp := a
		active = &cp
		delete(s.screenRec, key)
	}
	delete(s.screenRecSessions, key)
	return active
}

// WriteScreenRecordFrame 接收设备 kind=5 实时帧（agent.ScreenRecordSink）。
// 仅 active mode=server 且 tenant/device 对应时缓冲；其余（无任务、
// client 模式、已结束的迟到帧）直接丢弃，不转发浏览器、不落盘。
func (s *Server) WriteScreenRecordFrame(deviceID, tenantID string, raw []byte) {
	f, ok := hub.ParseScreenRecordFrame(raw)
	if !ok {
		return
	}
	// payload 锁外复制（JPEG 帧可达 MB 级，不持锁拷贝堵 start/stop）；
	// 复制后会话接管所有权。无会话时白复制一帧，量级可忽略。
	f.Payload = append([]byte(nil), f.Payload...)
	s.screenRecMu.Lock()
	key := screenRecKey(tenantID, deviceID)
	active, hasActive := s.screenRec[key]
	sess := s.screenRecSessions[key]
	if !hasActive || active.Mode != "server" || sess == nil {
		s.screenRecMu.Unlock()
		return
	}
	// addFrame 持锁与 start/stop/清理串行，
	// 保证 stop 取走会话后不再有帧写入已释放缓冲。
	err := sess.addFrame(f)
	s.screenRecMu.Unlock()
	if err != nil {
		log.Printf("[录屏] deviceId=%s 服务端录制帧异常，停止时将报错清会话: %v", deviceID, err)
	}
}

// OnScreenRecordDeviceOffline 设备断线清理（agent.OnDeviceOffline）：
// server 模式帧流已断、缓冲不完整，清会话并明确报错同步前端；
// client 模式成品在设备本地，重连后仍可停止上传，保留进行中状态。
// stopping 在途时不抢清，由 stop 处理方收尾报错。
func (s *Server) OnScreenRecordDeviceOffline(deviceID, tenantID string) {
	s.screenRecMu.Lock()
	key := screenRecKey(tenantID, deviceID)
	active, ok := s.screenRec[key]
	if !ok || active.Mode != "server" || active.stopping {
		s.screenRecMu.Unlock()
		return
	}
	delete(s.screenRec, key)
	delete(s.screenRecSessions, key)
	s.screenRecMu.Unlock()
	log.Printf("[录屏] deviceId=%s 设备断线，服务端录制会话已清理", deviceID)
	s.noteScreenRecResult(tenantID, deviceID, "error",
		"设备断线，服务端录制已取消", active.Name, active.Mode)
}

// screenRecDropDevice 删除设备时清其录屏任务/会话/结果（任意 tenant）。
func (s *Server) screenRecDropDevice(deviceID string) {
	s.screenRecMu.Lock()
	var tenants []string
	for key := range s.screenRec {
		if strings.HasSuffix(key, "\x00"+deviceID) {
			tenants = append(tenants, strings.TrimSuffix(key, "\x00"+deviceID))
			delete(s.screenRec, key)
			delete(s.screenRecSessions, key)
		}
	}
	for key := range s.screenRecResults {
		if strings.HasSuffix(key, "\x00"+deviceID) {
			delete(s.screenRecResults, key)
		}
	}
	s.screenRecMu.Unlock()
	for _, tenant := range tenants {
		s.broadcastScreenRecording(tenant, deviceID)
	}
}

// handleScreenRecordings 录屏页列表与启停入口。
func (s *Server) handleScreenRecordings(w http.ResponseWriter, r *http.Request, sess *auth.Session, action string) {
	switch action {
	case "list":
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
		var active *screenRecordingActive
		var result *screenRecordingResult
		if deviceID != "" {
			if id, valid := s.targetDeviceID(sess, deviceID); valid && id != "" {
				active, result = s.screenRecSnapshot(sess.TenantID, id)
			}
		}
		items := []mediaItemView{}
		if s.Media != nil {
			items = s.mediaViews(sess, s.Media.List("screen-recording"))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "active": active, "result": result})
	case "start":
		s.handleScreenRecordingStart(w, r, sess)
	case "stop":
		s.handleScreenRecordingStop(w, r, sess)
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

type screenRecordingRequest struct {
	Mode    string `json:"mode"`
	Format  string `json:"format"`
	Channel string `json:"channel"`
	// Sound 兼容旧布尔字段（指针区分未传）：true 映射 screen、false 映射 none；
	// 新前端用 SoundSource。两者都传且不一致明确拒绝，不猜。
	Sound       *bool  `json:"sound"`
	SoundSource string `json:"soundSource"` // none | shell | screen
	Name        string `json:"name"`
	DeviceID    string `json:"deviceId"`
}

// sound 是否包含声音（normalize 后以 SoundSource 为准）。
func (req screenRecordingRequest) sound() bool { return req.SoundSource != "none" }

// normalize 校验并归一化声音来源：shell=整机输出 REMOTE_SUBMIX
// （同实时画面 shell 内录），screen=屏幕录制内录，none=无声。
func (req *screenRecordingRequest) normalize() bool {
	if req.Mode != "server" && req.Mode != "client" {
		return false
	}
	if req.Format != "mp4" && req.Format != "gif" {
		return false
	}
	if req.Channel != "projection" && req.Channel != "adb" && req.Channel != "accessibility" {
		return false
	}
	switch req.SoundSource {
	case "":
		if req.Sound != nil && *req.Sound {
			req.SoundSource = "screen"
		} else {
			req.SoundSource = "none"
		}
	case "none", "shell", "screen":
		if req.Sound != nil && *req.Sound != req.sound() {
			return false
		}
	default:
		return false
	}
	// GIF 无音频轨道：带声音的组合明确拒绝，不静默录成无声。
	if req.Format == "gif" && req.sound() {
		return false
	}
	return true
}

func validScreenRecording(req screenRecordingRequest) bool {
	return req.normalize()
}

func (s *Server) handleScreenRecordingStart(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req screenRecordingRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || !req.normalize() {
		writeErr(w, http.StatusUnprocessableEntity, "bad screen recording settings")
		return
	}
	id, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid || id == "" {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	name := strings.TrimSpace(req.Name)
	if len([]rune(name)) > 200 {
		writeErr(w, http.StatusUnprocessableEntity, "名称过长")
		return
	}
	if name == "" {
		name = "录屏-" + time.Now().Format("20060102-150405")
	}
	active, ok := s.beginScreenRecording(sess.TenantID, id, req, name)
	if !ok {
		writeErr(w, http.StatusConflict, "该设备已在录屏")
		return
	}
	s.startScreenRecording(w, r, sess.TenantID, id, req, name, active, true)
}

// beginScreenRecording 先占位（server 模式同时建样本会话）再下发：
// 客户端可能在 start 响应前就上报首帧，会话必须先存在；下发失败回滚。
// 已有进行中任务返回 ok=false。
func (s *Server) beginScreenRecording(tenant, id string, req screenRecordingRequest, name string) (screenRecordingActive, bool) {
	s.screenRecMu.Lock()
	defer s.screenRecMu.Unlock()
	if s.screenRec == nil {
		s.screenRec = make(map[string]screenRecordingActive)
	}
	key := screenRecKey(tenant, id)
	if _, busy := s.screenRec[key]; busy {
		return screenRecordingActive{}, false
	}
	active := screenRecordingActive{
		Mode: req.Mode, Format: req.Format, Channel: req.Channel,
		Sound: req.sound(), SoundSource: req.SoundSource,
		Name: name, StartedAt: time.Now().UnixMilli(),
	}
	s.screenRec[key] = active
	if req.Mode == "server" {
		if s.screenRecSessions == nil {
			s.screenRecSessions = make(map[string]*screenRecSession)
		}
		s.screenRecSessions[key] = newScreenRecSession(req.Format, req.sound())
	}
	return active, true
}

// startScreenRecording 下发 start 并处理结果；allowAdopt=false 时
// （孤儿 server 录制已清理后的重试）不再对账，避免循环。
func (s *Server) startScreenRecording(w http.ResponseWriter, r *http.Request, tenant, id string,
	req screenRecordingRequest, name string, active screenRecordingActive, allowAdopt bool) {
	res, code, reason := s.relayTo(r, id, "screen_record_start", map[string]any{
		"mode": req.Mode, "format": req.Format, "channel": req.Channel,
		"sound": req.sound(), "soundSource": req.SoundSource, "name": name,
	}, 45000)
	if code != http.StatusOK || !res.OK {
		s.clearScreenRec(tenant, id) // 回滚占位与 server 会话
		if code != http.StatusOK {
			writeErr(w, code, reason)
			return
		}
		msg := resultText(res)
		if msg == "" {
			msg = "screen recording start failed"
		}
		// 服务端重启后内存状态丢失、设备仍在录：向设备对账。
		// client 模式接管进行中状态；server 模式无缓冲不接管，
		// 停掉孤儿录制后按本次请求重新开始（见 adoptScreenRecording）。
		if allowAdopt && strings.Contains(msg, "already_recording") {
			if st, ok := s.screenRecordingStatus(r, id); ok && st.Recording {
				if adopted, ok := s.adoptScreenRecording(tenant, id, st); ok {
					writeJSON(w, http.StatusOK, map[string]any{"ok": true, "active": adopted, "shared": true})
					return
				}
				if s.stopOrphanServerRecording(r, id, st) {
					if active2, ok := s.beginScreenRecording(tenant, id, req, name); ok {
						s.startScreenRecording(w, r, tenant, id, req, name, active2, false)
						return
					}
				}
			}
		}
		s.noteScreenRecResult(tenant, id, "error", msg, name, req.Mode)
		writeErr(w, http.StatusConflict, msg)
		return
	}
	s.broadcastScreenRecording(tenant, id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "active": active})
}

// adoptScreenRecording 按设备实际录屏状态对账：client 模式登记接管；
// server 模式无样本缓冲不接管（返回 false，由 stopOrphanServerRecording
// 停掉孤儿后重新开始）；其余模式一律不接管。
func (s *Server) adoptScreenRecording(tenant, id string, st screenRecordingStatus) (screenRecordingActive, bool) {
	if !st.Recording || st.Mode != "client" {
		return screenRecordingActive{}, false
	}
	source := st.SoundSource
	if source != "shell" && source != "screen" {
		if st.Sound != nil && *st.Sound {
			source = "screen"
		} else {
			source = "none"
		}
	}
	active := screenRecordingActive{
		Mode: st.Mode, Format: st.Format, Channel: st.Channel,
		Sound: source != "none", SoundSource: source,
		Name: "录屏", StartedAt: st.StartedAt,
	}
	if active.StartedAt == 0 {
		active.StartedAt = time.Now().UnixMilli()
	}
	s.screenRecMu.Lock()
	if s.screenRec == nil {
		s.screenRec = make(map[string]screenRecordingActive)
	}
	if existing, busy := s.screenRec[screenRecKey(tenant, id)]; busy {
		s.screenRecMu.Unlock()
		return existing, true
	}
	s.screenRec[screenRecKey(tenant, id)] = active
	s.screenRecMu.Unlock()
	s.broadcastScreenRecording(tenant, id)
	return active, true
}

type screenRecordingStatus struct {
	Recording   bool   `json:"recording"`
	Mode        string `json:"mode"`
	Format      string `json:"format"`
	Channel     string `json:"channel"`
	Sound       *bool  `json:"sound"`
	SoundSource string `json:"soundSource"`
	StartedAt   int64  `json:"startedAt"`
}

func (s *Server) screenRecordingStatus(r *http.Request, id string) (screenRecordingStatus, bool) {
	res, code, _ := s.relayTo(r, id, "screen_record_status", map[string]any{}, 10000)
	if code != http.StatusOK || !res.OK {
		return screenRecordingStatus{}, false
	}
	var st screenRecordingStatus
	if json.Unmarshal(res.Data, &st) != nil {
		return screenRecordingStatus{}, false
	}
	return st, true
}

// stopOrphanServerRecording 设备在录 server 模式但服务端无会话
// （服务端重启等）：缓冲已不存在、成品无法封装，明确停掉孤儿录制
// 解锁设备，返回是否已停（调用方随后重新开始本次录制）。
func (s *Server) stopOrphanServerRecording(r *http.Request, id string, st screenRecordingStatus) bool {
	if !st.Recording || st.Mode != "server" {
		return false
	}
	log.Printf("[录屏] deviceId=%s 设备服务端录制无会话缓冲（服务端重启？），停掉孤儿录制后重新开始", id)
	res, code, _ := s.relayTo(r, id, "screen_record_stop", map[string]any{
		"mode": "server", "format": st.Format,
	}, 60000)
	return code == http.StatusOK && res.OK
}

func (s *Server) handleScreenRecordingStop(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		DeviceID string `json:"deviceId"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	id, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid || id == "" {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	// 标记 stopping 防双停并发；无 active 时仍下发 stop（服务端重启后
	// 设备可能仍在录，client 模式靠租约上传、server 模式停掉孤儿）。
	s.screenRecMu.Lock()
	key := screenRecKey(sess.TenantID, id)
	var active *screenRecordingActive
	if a, ok := s.screenRec[key]; ok {
		if a.stopping {
			s.screenRecMu.Unlock()
			writeErr(w, http.StatusConflict, "录屏正在停止")
			return
		}
		a.stopping = true
		s.screenRec[key] = a
		cp := a
		active = &cp
	}
	s.screenRecMu.Unlock()

	args := map[string]any{}
	timeoutMs := 600000 // client 模式含整文件上传
	if active != nil {
		// 停止指令带开始时的模式/格式：client 模式据此拿上传租约回传成品
		// （租约预期按 format 收紧）；server 模式不发租约（见 injectMediaLease）。
		args["mode"] = active.Mode
		args["format"] = active.Format
		if active.Mode == "server" {
			timeoutMs = 120000 // 只等客户端停编码，帧已在同 WS 先到
		}
	}
	// server 模式：帧与 stop 响应同 WS 有序到达，relay 返回时样本已全部缓冲。
	res, code, reason := s.relayTo(r, id, "screen_record_stop", args, timeoutMs)
	if code != http.StatusOK || !res.OK {
		msg := reason
		if code == http.StatusOK {
			msg = resultText(res)
			if msg == "" {
				msg = "screen recording stop failed"
			}
		}
		// server 模式失败清会话明确报错；设备明确没在录同样清残留。
		// client 模式保留 active 可重试停止上传（not_recording 除外）。
		if active != nil && (active.Mode == "server" || strings.Contains(msg, "not_recording")) {
			s.clearScreenRec(sess.TenantID, id)
			s.noteScreenRecResult(sess.TenantID, id, "error", msg, active.Name, active.Mode)
		} else if active != nil {
			s.screenRecMu.Lock()
			if a, ok := s.screenRec[key]; ok {
				a.stopping = false
				s.screenRec[key] = a
			}
			s.screenRecMu.Unlock()
		}
		if code != http.StatusOK {
			writeErr(w, code, reason)
		} else {
			writeErr(w, http.StatusConflict, msg)
		}
		return
	}

	if active != nil && active.Mode == "server" {
		s.finishServerScreenRecording(w, sess.TenantID, id, *active)
		return
	}
	s.clearScreenRec(sess.TenantID, id)
	name, mode := "", ""
	if active != nil {
		name, mode = active.Name, active.Mode
	}
	s.noteScreenRecResult(sess.TenantID, id, "done", "", name, mode)
	var data map[string]any
	_ = json.Unmarshal(res.Data, &data)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
}

// finishServerScreenRecording 取走 server 会话、封装并落媒体库
// screen-recordings 持久化；成功失败都清会话释放内存，失败明确报错。
func (s *Server) finishServerScreenRecording(w http.ResponseWriter, tenant, id string, active screenRecordingActive) {
	s.screenRecMu.Lock()
	key := screenRecKey(tenant, id)
	sess := s.screenRecSessions[key]
	delete(s.screenRec, key)
	delete(s.screenRecSessions, key)
	s.screenRecMu.Unlock()
	if sess == nil {
		msg := "服务端录制会话不存在，无法封装"
		s.noteScreenRecResult(tenant, id, "error", msg, active.Name, active.Mode)
		writeErr(w, http.StatusConflict, msg)
		return
	}
	reader, kind, ext, err := sess.finish()
	if err != nil {
		log.Printf("[录屏] deviceId=%s 服务端录制封装失败: %v", id, err)
		s.noteScreenRecResult(tenant, id, "error", err.Error(), active.Name, active.Mode)
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if s.Media == nil {
		msg := "媒体库未就绪，服务端录制无法保存"
		s.noteScreenRecResult(tenant, id, "error", msg, active.Name, active.Mode)
		writeErr(w, http.StatusInternalServerError, msg)
		return
	}
	name := active.Name
	if !strings.HasSuffix(strings.ToLower(name), "."+ext) {
		name += "." + ext
	}
	item, err := s.Media.Save(id, name, kind, "screen-recording", ext, reader, 0)
	if err != nil {
		log.Printf("[录屏] deviceId=%s 服务端录制落盘失败: %v", id, err)
		msg := "服务端录制保存失败: " + err.Error()
		s.noteScreenRecResult(tenant, id, "error", msg, active.Name, active.Mode)
		writeErr(w, http.StatusInternalServerError, msg)
		return
	}
	s.noteScreenRecResult(tenant, id, "done", "", name, active.Mode)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"name": name, "mode": "server", "format": active.Format,
		"id": item.ID, "size": item.Size,
	}})
}
