package httpserver

import (
	"context"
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

// broadcastRecordingShare 录音状态以服务端后端为准：任一浏览器发
// 录音启停指令并落地后，立即通知同设备全部录音页按后端状态同步
// 按钮（A 开 B 同步录音中、任一停全部同步停），不等 2 秒轮询；
// 轮询 share/state 仍是兜底与最终一致来源。帧只作唤醒信号，
// 前端收到后重新拉 share/state，不拿帧内字段当状态真相；resultSeq
// 只作序号守卫：慢响应快照序号比广播已知序号旧时整份丢弃不倒带。
func (s *Server) broadcastRecordingShare(tenant, deviceID string) {
	if s.H == nil || deviceID == "" {
		return
	}
	serverActive := s.Rec != nil && s.Rec.Active(deviceID)
	deviceActive, deviceName := s.deviceRecordingSnapshot(tenant, deviceID)
	resultSeq, _, _ := s.recordingResultSnapshot(tenant, deviceID)
	b, err := json.Marshal(map[string]any{
		"type": "recording_share", "deviceId": deviceID, "resultSeq": resultSeq,
		"serverActive": serverActive, "deviceActive": deviceActive, "deviceName": deviceName,
	})
	if err == nil {
		s.H.FanoutStatePages(tenant, deviceID, b, "recordings")
	}
}

// noteRecordingMsg 录音页共享消息：监听/对讲/设备录音/服务端录音的
// 启动中、进行中提示、停止中、上传中、已保存、失败与停止清消息都记
// 序号进 share/state 并广播唤醒全部录音页，另一浏览器与发起端显示
// 同一条消息（不只同步按钮）。仲裁冲突是发起端本地错误不记，免得
// 覆盖共享状态正在显示的占用提示。kind 见前端 recordings.js 映射。
func (s *Server) noteRecordingMsg(tenant, deviceID, kind, reason string) {
	s.noteRecordingResult(tenant, deviceID, kind, reason)
	s.broadcastRecordingShare(tenant, deviceID)
}

// OnServerRecordingAutoStop 2GB 自动停收尾：与手动停共用判定，
// 无监听观看者停麦克风，有监听保留；终态记结果两端同步消息。
func (s *Server) OnServerRecordingAutoStop(tenant, deviceID string, recErr error) {
	defer s.lockAudio(deviceID)()
	keepAudio, transitioned := s.finishServerRecording(tenant, deviceID)
	if !transitioned {
		return
	}
	if recErr != nil {
		s.noteRecordingResult(tenant, deviceID, "error", recErr.Error())
	} else {
		s.noteRecordingResult(tenant, deviceID, "done", "")
	}
	if !keepAudio && s.H != nil {
		if _, err := s.H.Request(context.Background(), deviceID, "audio_stop", map[string]any{}, 5*time.Second); err != nil {
			log.Printf("[录音] 自动停止后下发 audio_stop 失败 device=%s err=%v", deviceID, err)
			if s.H.IsOnline(deviceID) {
				s.noteCaptureOpViewer(tenant, deviceID, "audio_start", true, true, []byte(`{"started":true}`), "")
			}
		} else {
			s.noteCaptureOpViewer(tenant, deviceID, "audio_stop", true, true, nil, "")
		}
	}
	s.broadcastRecordingShare(tenant, deviceID)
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
		Mode     string `json:"mode"`
		Name     string `json:"name"`
		Source   string `json:"source"`
		DeviceID string `json:"deviceId"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	mode := strings.TrimSpace(req.Mode)
	if mode != "device" && mode != "server" {
		mode = "server"
	}
	// deviceId 带了按目标设备录（校验属本租户），不带按会话当前设备：
	// 启动在途切设备时不得误记/误开刚切换的新设备。
	id, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if id == "" {
		writeErr(w, http.StatusConflict, "no device")
		return
	}
	name := strings.TrimSpace(req.Name)
	if len([]rune(name)) > 200 {
		writeErr(w, http.StatusUnprocessableEntity, "名称过长")
		return
	}
	// 麦克风仲裁串行：双浏览器同时开录音/监听启停/screen_stop 按
	// 到达顺序定胜负，后到者明确冲突，绝不互相打断或录出空文件。
	defer s.lockAudio(id)()
	if mode == "device" {
		// 设备录音独占麦克风：设备端 rec_start 会先停实时推流，
		// 监听/对讲/服务端录音进行中开设备录音会打断它们（服务端
		// 录音后半段变空文件）；双开设备录音会停掉第一份未上传文件。
		// 一律明确冲突，先停现有占用再录。
		if active, _ := s.deviceRecordingSnapshot(sess.TenantID, id); active {
			writeErr(w, http.StatusConflict, "该设备已在设备录音")
			return
		}
		if s.Rec != nil && s.Rec.Active(id) {
			writeErr(w, http.StatusConflict, "服务端录音进行中，不能开始设备录音")
			return
		}
		if s.talkActive(sess.TenantID, id) {
			writeErr(w, http.StatusConflict, "对讲进行中，不能开始设备录音")
			return
		}
		if audioActive, _, _ := s.captureAudioActive(sess.TenantID, id); audioActive {
			writeErr(w, http.StatusConflict, "音频监听进行中，不能开始设备录音")
			return
		}
		if name == "" {
			name = "设备录音-" + time.Now().Format("20060102-150405")
		}
		args := map[string]any{"name": name, "source": "mic"}
		s.noteRecordingMsg(sess.TenantID, id, "device_starting", "")
		res, code, reason := s.relayTo(r, id, "rec_start", args, 10000)
		if code != http.StatusOK {
			s.noteRecordingMsg(sess.TenantID, id, "error", reason)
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
			s.noteRecordingMsg(sess.TenantID, id, "error", reason)
			writeErr(w, http.StatusConflict, reason)
			return
		}
		// 共享状态：另一个浏览器打开录音页应看到设备录音进行中与名称。
		s.noteDeviceRecording(sess.TenantID, id, true, name)
		s.noteRecordingMsg(sess.TenantID, id, "device_hint", "")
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
	// 设备录音/对讲占用麦克风时开服务端录音会抢 AudioRecord 或把
	// 对讲扬声器回声录进去，明确冲突不静默空录。
	if active, _ := s.deviceRecordingSnapshot(sess.TenantID, id); active {
		writeErr(w, http.StatusConflict, "设备录音进行中，不能开始服务端录音")
		return
	}
	if s.talkActive(sess.TenantID, id) {
		writeErr(w, http.StatusConflict, "对讲进行中，不能开始服务端录音")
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
	audioActive, _, audioAac := s.captureAudioActive(sess.TenantID, id)
	actualSource := src // 本次拉起时以设备 actualSource 为准记录共享来源
	if audioActive && src != "mic" {
		writeErr(w, http.StatusConflict, "音频监听进行中，不能切换内录来源录音")
		return
	}
	// 监听是 AAC 裸帧时录音器只写 PCM、AAC 帧被跳过，复用会录出
	// 空文件：先切 PCM 重启同一路麦克风（监听继续听 PCM 不中断
	// 会话），切失败明确冲突、不留空录音会话。
	needStart := !audioActive || audioAac
	s.noteRecordingMsg(sess.TenantID, id, "server_starting", "")
	if needStart {
		// 先让设备开始采集麦克风；启动失败就不要留下空录音会话。
		res, code, reason := s.relayTo(r, id, "audio_start", map[string]any{"source": src, "forceWs": true, "aac": false}, 10000)
		if code != http.StatusOK {
			s.noteRecordingMsg(sess.TenantID, id, "error", reason)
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
			s.noteRecordingMsg(sess.TenantID, id, "error", reason)
			writeErr(w, http.StatusConflict, reason)
			return
		}
		if v, ok := startData["actualSource"].(string); ok && v != "" {
			actualSource = v
		}
		// 记录 PCM 状态：切 PCM 后监听观看者保留、编码已变，
		// 后续仲裁/广播以此为准（viewer 空不新增观看者）。
		s.noteCaptureOpViewerSource(sess.TenantID, id, "audio_start", true, true, res.Data, "", src, false)
	}
	if err := s.Rec.Start(sess.TenantID, id, name); err != nil {
		if !audioActive {
			// 本次刚拉起的麦克风随失败收尾；复用/切 PCM 的监听
			// 音频不能停（双开录音后到者已在仲裁锁内被冲突拦截，
			// 不会走到这里误停先到者的麦克风）。
			if _, code, _ := s.relayTo(r, id, "audio_stop", map[string]any{}, 5000); code == http.StatusOK {
				s.noteCaptureOpViewer(sess.TenantID, id, "audio_stop", true, true, nil, "")
			}
		}
		s.noteRecordingMsg(sess.TenantID, id, "error", err.Error())
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	// 进共享状态并广播 capture_share（audio=true/serverRecording=true、
	// audioSource=实际来源）：另一浏览器打开录音页看到服务端录音中，
	// 点监听 join 接管同一路麦克风不重发 audio_start；share state 的
	// serverActive 仍读 Rec。复用监听音频时保留原 actualSource。
	s.noteServerRecordingStart(sess.TenantID, id, actualSource)
	s.noteRecordingMsg(sess.TenantID, id, "server_hint", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode, "name": name, "source": src, "sharedAudio": audioActive})
}

func (s *Server) handleRecordingStop(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Mode     string `json:"mode"`
		FetchID  string `json:"fetchId"`
		DeviceID string `json:"deviceId"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	// deviceId 带了只停目标设备的录音（校验属本租户），不带按会话
	// 当前设备：停止在途切设备不得误停刚切换的新设备录音。
	id, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if id == "" {
		writeErr(w, http.StatusConflict, "no device")
		return
	}
	if req.Mode == "device" {
		// 录音状态以服务端为准：后端无设备录音时明确冲突、不转发
		// rec_stop（另一端已停后迟到的停止不得再打设备/误报）。
		if active, _ := s.deviceRecordingSnapshot(sess.TenantID, id); !active {
			writeErr(w, http.StatusConflict, "当前没有设备录音")
			return
		}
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
			s.noteRecordingMsg(sess.TenantID, id, "uploading", "")
			s.relayAsync(id, "rec_stop", map[string]any{}, 3600000,
				func(ok bool, data map[string]any, reason string) {
					finishRelayFetchJob(fetchID, ok, data, reason)
					// 上传完成才清设备录音状态：期间共享列表靠
					// deviceActive + rec_stop 传输共同表示收尾中。
					// 设备回报空录音说明录音已不存在，同样清状态，
					// 不留按钮永久录音中；上传失败保留可重试停止。
					if ok || reason == "empty_recording" || data["reason"] == "empty_recording" {
						s.noteDeviceRecording(sess.TenantID, id, false, "")
					}
					if ok {
						s.noteRecordingResult(sess.TenantID, id, "done", "")
					} else {
						r := reason
						if r == "" {
							if v, ok2 := data["reason"].(string); ok2 {
								r = v
							}
						}
						s.noteRecordingResult(sess.TenantID, id, "error", r)
					}
					s.broadcastRecordingShare(sess.TenantID, id)
				})
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "device", "accepted": true, "id": fetchID})
			return
		}
		s.noteRecordingMsg(sess.TenantID, id, "uploading", "")
		res, code, reason := s.relayTo(r, id, "rec_stop", map[string]any{}, 120000)
		if code != http.StatusOK {
			s.noteRecordingMsg(sess.TenantID, id, "error", reason)
			writeErr(w, code, reason)
			return
		}
		if !res.OK {
			if resultText(res) == "empty_recording" {
				s.noteDeviceRecording(sess.TenantID, id, false, "")
			}
			s.noteRecordingResult(sess.TenantID, id, "error", resultText(res))
			s.broadcastRecordingShare(sess.TenantID, id)
			writeErr(w, http.StatusConflict, resultText(res))
			return
		}
		s.noteDeviceRecording(sess.TenantID, id, false, "")
		s.noteRecordingResult(sess.TenantID, id, "done", "")
		s.broadcastRecordingShare(sess.TenantID, id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "device", "data": json.RawMessage(res.Data)})
		return
	}
	if s.Rec == nil {
		writeErr(w, http.StatusServiceUnavailable, "recording unavailable")
		return
	}
	// 与录音启动/监听启停同仲裁串行：停录音判定保留监听与新监听
	// join 不交叉，join 要么在判定前登记被保留、要么在停后正常拉起。
	defer s.lockAudio(id)()
	if s.Rec.Active(id) {
		s.noteRecordingMsg(sess.TenantID, id, "server_stopping", "")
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
	keepAudio, transitioned := s.finishServerRecording(sess.TenantID, id)
	if transitioned {
		if err != nil {
			s.noteRecordingResult(sess.TenantID, id, "error", err.Error())
		} else {
			s.noteRecordingResult(sess.TenantID, id, "done", "")
		}
	}
	if !keepAudio {
		if _, code, reason := s.relayTo(r, id, "audio_stop", map[string]any{}, 5000); code != http.StatusOK {
			log.Printf("[录音] 服务端录音停止后下发 audio_stop 失败 device=%s code=%d reason=%s", id, code, reason)
			if s.H != nil && s.H.IsOnline(id) {
				// 设备还在线但停止未送达：恢复 audio 在采记录供共享
				// 状态/兜底停止重试，不静默当作麦克风已停。
				s.noteCaptureOpViewer(sess.TenantID, id, "audio_start", true, true, []byte(`{"started":true}`), "")
			}
		}
	}
	s.broadcastRecordingShare(sess.TenantID, id)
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
// ?deviceId= 带了读目标设备进度（校验属本租户），不带读会话当前设备：
// 轮询在途切设备时不串读新设备录音进度。
func (s *Server) handleRecordingProgress(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, valid := s.targetDeviceID(sess, r.URL.Query().Get("deviceId"))
	if !valid {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if id == "" || s.Rec == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": false, "received": 0}})
		return
	}
	received, active := s.Rec.Bytes(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": active, "received": received}})
}
