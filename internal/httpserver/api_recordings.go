package httpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/media"
)

const maxBrowserRecordingBytes = int64(512) << 20

type recordingView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Storage   string    `json:"storage"` // client | server
	Origin    string    `json:"origin"`  // device | browser | server
	Ext       string    `json:"ext"`
	Size      int64     `json:"size"`
	Duration  float64   `json:"duration"`
	CreatedAt time.Time `json:"createdAt"`
	URL       string    `json:"url"`
}

func viewRecording(it media.Item) recordingView {
	storage := "server"
	origin := "server"
	switch it.Source {
	case "recording-device":
		storage, origin = "client", "device"
	case "recording-browser":
		origin = "browser"
	}
	duration := 0.0
	if strings.EqualFold(it.Ext, "wav") && it.Size > 44 {
		// 服务端/设备端录音统一为 PCM16 单声道 44.1kHz WAV。
		duration = float64(it.Size-44) / (44100 * 2)
	}
	return recordingView{
		ID: it.ID, Name: it.Name, Storage: storage, Origin: origin, Ext: it.Ext,
		Size: it.Size, Duration: duration, CreatedAt: it.CreatedAt,
		URL: "/api/media/file/" + it.ID,
	}
}

// handleRecordings 录音页的列表与操作入口。
func (s *Server) handleRecordings(w http.ResponseWriter, r *http.Request, sess *auth.Session, action string) {
	switch action {
	case "list":
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		items := s.Media.ListKind("audio")
		out := make([]recordingView, 0, len(items))
		for _, it := range items {
			out = append(out, viewRecording(it))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out})
	case "start":
		s.handleRecordingStart(w, r, sess)
	case "stop":
		s.handleRecordingStop(w, r, sess)
	case "rename":
		s.handleRecordingRename(w, r, sess)
	case "delete":
		s.handleRecordingDelete(w, r, sess)
	case "upload":
		s.handleRecordingUpload(w, r, sess)
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) handleRecordingStart(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Mode   string `json:"mode"`
		Name   string `json:"name"`
		Source string `json:"source"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	mode := strings.TrimSpace(req.Mode)
	if mode != "device" && mode != "server" {
		mode = "server"
	}
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusConflict, "no device")
		return
	}
	name := strings.TrimSpace(req.Name)
	if mode == "device" {
		args := map[string]any{"name": name, "source": "mic"}
		res, code, reason := s.doRelay(r, sess, "rec_start", args, 10000)
		if code != http.StatusOK {
			writeErr(w, code, reason)
			return
		}
		var startData map[string]any
		_ = json.Unmarshal(res.Data, &startData)
		if !res.OK || startData["started"] == false {
			reason := ""
			if v, ok := startData["reason"].(string); ok {
				reason = v
			}
			if reason == "" {
				reason = resultText(res)
			}
			if reason == "" {
				reason = "设备端录音启动失败"
			}
			writeErr(w, http.StatusConflict, reason)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode, "data": json.RawMessage(res.Data)})
		return
	}

	if s.Rec == nil {
		writeErr(w, http.StatusServiceUnavailable, "recording unavailable")
		return
	}
	if s.Rec.Active(id) {
		writeErr(w, http.StatusConflict, "该设备已在服务端录音")
		return
	}
	if name == "" {
		name = "录音-" + time.Now().Format("20060102-150405")
	}
	// 先让设备开始采集麦克风；启动失败就不要留下空录音会话。
	src := strings.TrimSpace(req.Source)
	if src != "internal" && src != "mic" {
		src = "mic"
	}
	res, code, reason := s.doRelay(r, sess, "audio_start", map[string]any{"source": src, "forceWs": true}, 10000)
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return
	}
	var startData map[string]any
	_ = json.Unmarshal(res.Data, &startData)
	if !res.OK || startData["started"] == false {
		reason := ""
		if v, ok := startData["reason"].(string); ok {
			reason = v
		}
		if reason == "" {
			reason = resultText(res)
		}
		if reason == "" {
			reason = "设备麦克风启动失败"
		}
		writeErr(w, http.StatusConflict, reason)
		return
	}
	if err := s.Rec.Start(sess.TenantID, id, name); err != nil {
		_, _, _ = s.doRelay(r, sess, "audio_stop", map[string]any{}, 5000)
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode, "name": name, "source": src})
}

func (s *Server) handleRecordingStop(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusConflict, "no device")
		return
	}
	if req.Mode == "device" {
		res, code, reason := s.doRelay(r, sess, "rec_stop", map[string]any{}, 120000)
		if code != http.StatusOK {
			writeErr(w, code, reason)
			return
		}
		if !res.OK {
			writeErr(w, http.StatusConflict, resultText(res))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "device", "data": json.RawMessage(res.Data)})
		return
	}
	if s.Rec == nil {
		writeErr(w, http.StatusServiceUnavailable, "recording unavailable")
		return
	}
	// 先让设备停采，避免 Stop 完成后还有音频帧写入已关闭的文件。
	_, _, _ = s.doRelay(r, sess, "audio_stop", map[string]any{}, 5000)
	item, existed, err := s.Rec.Stop(sess.TenantID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !existed {
		writeErr(w, http.StatusConflict, "当前没有服务端录音")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "server", "item": viewRecording(item)})
}

func (s *Server) handleRecordingRename(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req) != nil || req.ID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	it, _, ok := s.Media.Get(req.ID)
	if !ok || it.Kind != "audio" || !strings.HasPrefix(it.Source, "recording-") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if !s.Media.Rename(req.ID, req.Name) {
		writeErr(w, http.StatusUnprocessableEntity, "名称不能为空或过长")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRecordingDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req) != nil || req.ID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	it, _, ok := s.Media.Get(req.ID)
	if !ok || it.Kind != "audio" || !strings.HasPrefix(it.Source, "recording-") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if !s.Media.Delete(req.ID) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleRecordingUpload 接收浏览器 MediaRecorder 录好的音频（webm/ogg 等）并入库。
func (s *Server) handleRecordingUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	ext := strings.TrimSpace(r.URL.Query().Get("ext"))
	if ext == "" {
		ext = "webm"
	}
	if r.ContentLength > maxBrowserRecordingBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "录音文件过大")
		return
	}
	item, err := s.Media.Save(name, "audio", "recording-browser", ext, io.LimitReader(r.Body, maxBrowserRecordingBytes+1), maxBrowserRecordingBytes)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": viewRecording(item)})
}
