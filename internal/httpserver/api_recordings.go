package httpserver

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/media"
)

type recordingView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Storage    string    `json:"storage"` // 录音统一由服务端保存
	Origin     string    `json:"origin"`  // device | server
	DeviceID   string    `json:"deviceId,omitempty"`
	DeviceName string    `json:"deviceName,omitempty"`
	Ext        string    `json:"ext"`
	Size       int64     `json:"size"`
	Duration   float64   `json:"duration"`
	CreatedAt  time.Time `json:"createdAt"`
	URL        string    `json:"url"`
}

func (s *Server) viewRecording(it media.Item, names map[string]string) recordingView {
	origin := "server"
	if it.Source == "recording-device" {
		origin = "device"
	}
	duration := 0.0
	if strings.EqualFold(it.Ext, "wav") && it.Size > 44 {
		// 采样率随来源不同（麦克风/投屏 44.1kHz、shell 内录 48kHz），读 WAV 头算时长。
		duration = s.wavDuration(it)
	}
	return recordingView{
		ID: it.ID, Name: it.Name, Storage: "server", Origin: origin, Ext: it.Ext,
		DeviceID: it.DeviceID, DeviceName: names[it.DeviceID],
		Size: it.Size, Duration: duration, CreatedAt: it.CreatedAt,
		URL: "/api/media/file/" + it.ID,
	}
}

// wavDuration 读 WAV 头（声道数/采样率/位深）算时长；读不到时回退 44.1kHz 单声道估算。
func (s *Server) wavDuration(it media.Item) float64 {
	fallback := float64(it.Size-44) / (44100 * 2)
	if s.Media == nil {
		return fallback
	}
	_, full, ok := s.Media.Get(it.ID)
	if !ok {
		return fallback
	}
	f, err := os.Open(full)
	if err != nil {
		return fallback
	}
	defer f.Close()
	header := make([]byte, 44)
	if _, err := io.ReadFull(f, header); err != nil {
		return fallback
	}
	if string(header[0:4]) != "RIFF" || string(header[8:12]) != "WAVE" {
		return fallback
	}
	channels := int(binary.LittleEndian.Uint16(header[22:24]))
	sampleRate := int(binary.LittleEndian.Uint32(header[24:28]))
	bits := int(binary.LittleEndian.Uint16(header[34:36]))
	if channels <= 0 || sampleRate <= 0 || bits <= 0 {
		return fallback
	}
	return float64(it.Size-44) / float64(sampleRate*channels*bits/8)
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
		names := s.deviceNames(sess)
		out := make([]recordingView, 0, len(items))
		for _, it := range items {
			out = append(out, s.viewRecording(it, names))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out})
	case "start":
		s.handleRecordingStart(w, r, sess)
	case "stop":
		s.handleRecordingStop(w, r, sess)
	case "progress":
		s.handleRecordingProgress(w, r, sess)
	case "rename":
		s.handleRecordingRename(w, r, sess)
	case "delete":
		s.handleRecordingDelete(w, r, sess)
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
	if len([]rune(name)) > 200 {
		writeErr(w, http.StatusUnprocessableEntity, "名称过长")
		return
	}
	if mode == "device" {
		if name == "" {
			name = "设备录音-" + time.Now().Format("20060102-150405")
		}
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
		// 共享状态：另一个浏览器打开录音页应看到设备录音进行中与名称。
		s.noteDeviceRecording(sess.TenantID, id, true, name)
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
		name = "服务端录音-" + time.Now().Format("20060102-150405")
	}
	src := strings.TrimSpace(req.Source)
	if src != "internal" && src != "mic" {
		src = "mic"
	}
	// 音频已在采（另一浏览器监听/实时画面音频）时复用同一路麦克风，
	// 不重发 audio_start 重启采集打断监听；内录与现有麦克风来源不同，
	// 不能静默冒充，明确冲突让用户先停监听再切来源。设备离线时
	// captureAudioActive 已清残留状态，下面转发会明确报离线。
	audioActive, _ := s.captureAudioActive(sess.TenantID, id)
	actualSource := src // 本次拉起时以设备 actualSource 为准记录共享来源
	if audioActive && src != "mic" {
		writeErr(w, http.StatusConflict, "音频监听进行中，不能切换内录来源录音")
		return
	}
	if !audioActive {
		// 先让设备开始采集麦克风；启动失败就不要留下空录音会话。
		res, code, reason := s.doRelay(r, sess, "audio_start", map[string]any{"source": src, "forceWs": true, "aac": false}, 10000)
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
		if v, ok := startData["actualSource"].(string); ok && v != "" {
			actualSource = v
		}
	}
	if err := s.Rec.Start(sess.TenantID, id, name); err != nil {
		if !audioActive {
			// 本次刚拉起的麦克风随失败收尾；复用监听的音频不能停。
			_, _, _ = s.doRelay(r, sess, "audio_stop", map[string]any{}, 5000)
		}
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	// 进共享状态并广播 capture_share（audio=true/serverRecording=true、
	// audioSource=实际来源）：另一浏览器打开录音页看到服务端录音中，
	// 点监听 join 接管同一路麦克风不重发 audio_start；share state 的
	// serverActive 仍读 Rec。复用监听音频时保留原 actualSource。
	s.noteServerRecordingStart(sess.TenantID, id, actualSource)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode, "name": name, "source": src, "sharedAudio": audioActive})
}

func (s *Server) handleRecordingStop(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Mode    string `json:"mode"`
		FetchID string `json:"fetchId"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusConflict, "no device")
		return
	}
	if req.Mode == "device" {
		// 带 fetchId 时异步执行：设备录音上传可达分钟级，阻塞请求会被反代
		// 超时断回 504；前端轮询 progress（op=rec_stop）显示实时速度并收尾。
		if fetchID := strings.TrimSpace(req.FetchID); fetchID != "" {
			if len(fetchID) > 80 || strings.ContainsAny(fetchID, "/\\") {
				writeErr(w, http.StatusBadRequest, "bad fetch id")
				return
			}
			if !s.H.IsOnline(id) {
				writeErr(w, http.StatusConflict, "device offline")
				return
			}
			_, recName := s.deviceRecordingSnapshot(sess.TenantID, id)
			if !startRelayFetchJobFor(fetchID, browserIdentityOf(sess), "rec_stop", id, recName) {
				writeErr(w, http.StatusConflict, "传输任务 ID 冲突")
				return
			}
			s.relayAsync(id, "rec_stop", map[string]any{}, 3600000,
				func(ok bool, data map[string]any, reason string) {
					finishRelayFetchJob(fetchID, ok, data, reason)
					if ok {
						// 上传完成才清设备录音状态：期间共享列表靠
						// deviceActive + rec_stop 传输共同表示收尾中。
						s.noteDeviceRecording(sess.TenantID, id, false, "")
					}
				})
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "device", "accepted": true, "id": fetchID})
			return
		}
		res, code, reason := s.doRelay(r, sess, "rec_stop", map[string]any{}, 120000)
		if code != http.StatusOK {
			writeErr(w, code, reason)
			return
		}
		if !res.OK {
			writeErr(w, http.StatusConflict, resultText(res))
			return
		}
		s.noteDeviceRecording(sess.TenantID, id, false, "")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "device", "data": json.RawMessage(res.Data)})
		return
	}
	if s.Rec == nil {
		writeErr(w, http.StatusServiceUnavailable, "recording unavailable")
		return
	}
	// 先收尾录音会话再决定停不停麦克风：没有录音会话时直接冲突，
	// 绝不下发 audio_stop 误杀另一浏览器的监听（旧顺序无条件先停采）。
	// Rec.Stop 后音频帧不再写入录音文件，监听帧继续分发不受影响。
	item, existed, err := s.Rec.Stop(sess.TenantID, id)
	if !existed {
		writeErr(w, http.StatusConflict, "当前没有服务端录音")
		return
	}
	// 清 serverRec 标记并广播；仍有监听观看者时保留 audio、不下发
	// audio_stop，录音停止不杀监听状态。无观看者才停麦克风。
	keepAudio := s.finishServerRecording(sess.TenantID, id)
	if !keepAudio {
		if _, code, reason := s.doRelay(r, sess, "audio_stop", map[string]any{}, 5000); code != http.StatusOK {
			log.Printf("[录音] 服务端录音停止后下发 audio_stop 失败 device=%s code=%d reason=%s", id, code, reason)
			if s.H != nil && s.H.IsOnline(id) {
				// 设备还在线但停止未送达：恢复 audio 在采记录供共享
				// 状态/兜底停止重试，不静默当作麦克风已停。
				s.noteCaptureOpViewer(sess.TenantID, id, "audio_start", true, true, []byte(`{"started":true}`), "")
			}
		}
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "server", "item": s.viewRecording(item, s.deviceNames(sess))})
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

// handleRecordingProgress 服务端录音已接收字节，前端轮询算实时传输速度（自适应显示）。
func (s *Server) handleRecordingProgress(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, ok := s.currentDeviceID(sess)
	if !ok || s.Rec == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": false, "received": 0}})
		return
	}
	received, active := s.Rec.Bytes(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": active, "received": received}})
}
