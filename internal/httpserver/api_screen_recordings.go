package httpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"bbcast/server/internal/auth"
)

// 录屏页后端状态：执行端在设备客户端，服务端只记内存中的进行中任务
// （多浏览器共享、任一端可停），成品由客户端上传媒体库（client 模式）
// 或留在设备相册（device 模式）。状态不落库，服务端重启后以设备实际
// 状态为准重新开始（客户端仍在录时停止指令仍可下发，见 stop 的无状态路径）。
type screenRecordingActive struct {
	Mode      string `json:"mode"`    // device | client
	Format    string `json:"format"`  // mp4 | gif
	Channel   string `json:"channel"` // projection | adb | accessibility
	Sound     bool   `json:"sound"`
	Name      string `json:"name"`
	StartedAt int64  `json:"startedAt"` // Unix 毫秒，前端据此算已录时长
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
	Mode     string `json:"mode"`
	Format   string `json:"format"`
	Channel  string `json:"channel"`
	Sound    bool   `json:"sound"`
	Name     string `json:"name"`
	DeviceID string `json:"deviceId"`
}

func validScreenRecording(req screenRecordingRequest) bool {
	if req.Mode != "device" && req.Mode != "client" {
		return false
	}
	if req.Format != "mp4" && req.Format != "gif" {
		return false
	}
	if req.Channel != "projection" && req.Channel != "adb" && req.Channel != "accessibility" {
		return false
	}
	// GIF 无音频轨道：带声音的组合明确拒绝，不静默录成无声。
	if req.Format == "gif" && req.Sound {
		return false
	}
	return true
}

func (s *Server) handleScreenRecordingStart(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req screenRecordingRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || !validScreenRecording(req) {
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
	// 启停串行：双浏览器同时开/停按到达顺序定胜负，不互相打断。
	s.screenRecMu.Lock()
	if s.screenRec == nil {
		s.screenRec = make(map[string]screenRecordingActive)
	}
	if _, busy := s.screenRec[screenRecKey(sess.TenantID, id)]; busy {
		s.screenRecMu.Unlock()
		writeErr(w, http.StatusConflict, "该设备已在录屏")
		return
	}
	// 先占位再下发：下发在途另一浏览器开录明确冲突；失败回滚占位。
	active := screenRecordingActive{
		Mode: req.Mode, Format: req.Format, Channel: req.Channel,
		Sound: req.Sound, Name: name, StartedAt: time.Now().UnixMilli(),
	}
	s.screenRec[screenRecKey(sess.TenantID, id)] = active
	s.screenRecMu.Unlock()

	res, code, reason := s.relayTo(r, id, "screen_record_start", map[string]any{
		"mode": req.Mode, "format": req.Format, "channel": req.Channel,
		"sound": req.Sound, "name": name,
	}, 45000)
	if code != http.StatusOK || !res.OK {
		s.screenRecMu.Lock()
		delete(s.screenRec, screenRecKey(sess.TenantID, id))
		s.screenRecMu.Unlock()
		if code != http.StatusOK {
			writeErr(w, code, reason)
			return
		}
		msg := resultText(res)
		if msg == "" {
			msg = "screen recording start failed"
		}
		// 服务端重启后内存状态丢失、设备仍在录：向设备对账接管进行中
		// 状态，前端据此显示停止入口，不把用户堵在无停止按钮。
		if strings.Contains(msg, "already_recording") {
			if adopted, ok := s.adoptScreenRecording(r, sess.TenantID, id); ok {
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "active": adopted, "shared": true})
				return
			}
		}
		s.noteScreenRecResult(sess.TenantID, id, "error", msg, name, req.Mode)
		writeErr(w, http.StatusConflict, msg)
		return
	}
	s.broadcastScreenRecording(sess.TenantID, id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "active": active})
}

// adoptScreenRecording 向设备查询实际录屏状态并登记为服务端进行中任务。
func (s *Server) adoptScreenRecording(r *http.Request, tenant, id string) (screenRecordingActive, bool) {
	res, code, _ := s.relayTo(r, id, "screen_record_status", map[string]any{}, 10000)
	if code != http.StatusOK || !res.OK {
		return screenRecordingActive{}, false
	}
	var st struct {
		Recording bool   `json:"recording"`
		Mode      string `json:"mode"`
		Format    string `json:"format"`
		Channel   string `json:"channel"`
		StartedAt int64  `json:"startedAt"`
	}
	if json.Unmarshal(res.Data, &st) != nil || !st.Recording {
		return screenRecordingActive{}, false
	}
	active := screenRecordingActive{
		Mode: st.Mode, Format: st.Format, Channel: st.Channel,
		Name: "录屏", StartedAt: st.StartedAt,
	}
	if active.StartedAt == 0 {
		active.StartedAt = time.Now().UnixMilli()
	}
	s.screenRecMu.Lock()
	if s.screenRec == nil {
		s.screenRec = make(map[string]screenRecordingActive)
	}
	s.screenRec[screenRecKey(tenant, id)] = active
	s.screenRecMu.Unlock()
	s.broadcastScreenRecording(tenant, id)
	return active, true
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
	active, _ := s.screenRecSnapshot(sess.TenantID, id)
	args := map[string]any{}
	if active != nil {
		// 停止指令带上开始时的模式/格式：client 模式据此拿上传租约回传成品，
		// 租约预期按 format 收紧（见 mediaExpectation）。
		args["mode"] = active.Mode
		args["format"] = active.Format
	}
	// 停止含收尾编码与（client 模式）整文件上传，超时放宽到 10 分钟。
	res, code, reason := s.relayTo(r, id, "screen_record_stop", args, 600000)
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return
	}
	if !res.OK {
		msg := resultText(res)
		if msg == "" {
			msg = "screen recording stop failed"
		}
		// 设备明确说没在录：清掉服务端残留占位，两端同步回空闲。
		if strings.Contains(msg, "not_recording") {
			s.screenRecMu.Lock()
			delete(s.screenRec, screenRecKey(sess.TenantID, id))
			s.screenRecMu.Unlock()
			s.broadcastScreenRecording(sess.TenantID, id)
		}
		writeErr(w, http.StatusConflict, msg)
		return
	}
	s.screenRecMu.Lock()
	delete(s.screenRec, screenRecKey(sess.TenantID, id))
	s.screenRecMu.Unlock()
	name, mode := "", ""
	if active != nil {
		name, mode = active.Name, active.Mode
	}
	s.noteScreenRecResult(sess.TenantID, id, "done", "", name, mode)
	var data map[string]any
	_ = json.Unmarshal(res.Data, &data)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
}
