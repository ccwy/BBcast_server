package httpserver

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/logx"
)

// handleBrowserWS 浏览器实时连接：把实时画面(screen)、坐标穿透(touch)、
// 安卓导航键(key)、音频采集(audio)、定位采集(location) 的控制转发到设备。
func (s *Server) handleBrowserWS(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	// 写缓冲共享池释放空闲缓冲；尺寸保持 64KB（见 agent upgrader）。
	up := websocket.Upgrader{ReadBufferSize: 1 << 16, WriteBufferSize: 1 << 16, WriteBufferPool: hub.WSWriteBufferPool, CheckOrigin: sameOriginWS}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	// 浏览器只发控制指令/小段 PCM，1MB 足够；限制后可避免单个登录会话用超大帧打满内存。
	conn.SetReadLimit(1 << 20)
	deviceID, ok := s.currentDeviceID(sess)
	if !ok {
		deviceID = ""
	}
	b := hub.NewBrowser(sess.TenantID, deviceID, conn)
	// 页面标识决定状态需求与分发范围：只有 live/install 消费 state 帧。
	switch r.URL.Query().Get("page") {
	case "live", "install", "location", "camera", "recordings", "screenrecord":
		b.Page = r.URL.Query().Get("page")
	}
	// 无设备时不订阅推送（hub 亦拒绝空设备订阅），避免收到全部设备消息。
	// live 页延迟到快照补发时原子注册（AddBrowserWithScreenReplay）：
	// 先注册会让视频帧插队到快照/config 前被前端丢弃，补发旧关键帧
	// 又可能覆盖已入队新帧；其它页照常立即注册。
	if deviceID != "" {
		if b.Page != "live" {
			s.H.AddBrowser(b)
		}
		// live 页（重）连回才取消兜底停止：切到其它页面时新页 WS 连上
		// 不能取消，否则全部离开实时画面采集永不结束、切回还在播放。
		if b.Page == "live" {
			s.captureBrowserBack(deviceID)
		}
		// 前端页面打开：按页面登记状态需求（见 state_watch.go）；
		// 定位/相机/录音页不消费 state 帧，不登记、不上报。
		switch b.Page {
		case "live":
			s.demandStateWatch(sess.TenantID, deviceID, stateWatchLease, scopeLive)
		case "install":
			s.demandStateWatch(sess.TenantID, deviceID, stateWatchLease, scopePushes)
		}
	}
	b.StartWriter()
	defer func() {
		s.H.RemoveBrowser(b)
		b.Close()
		// live 页离开：剩余浏览器更新共享观看者数（回到单人可恢复 RTC）。
		if b.Page == "live" {
			s.broadcastCaptureShare(sess.TenantID, deviceID)
		}
		// 最后一个 live 页离开且采集仍在跑时，宽限期后兜底停止（见
		// capture_guard.go）。正常切页已有 beacon 立即停止，这里兜底
		// 崩溃/冻结无 beacon 的情况；其它页关闭不触发（判定只认 live）。
		if b.Page == "live" {
			s.captureBrowserGone(sess.TenantID, deviceID)
		}
		// 最后一个观看者离开：宽限后停状态上报（API 轮询需求除外）。
		if b.Page == "live" || b.Page == "install" {
			s.releaseStateWatch(sess.TenantID, deviceID)
		}
	}()

	// 心跳 + 会话失效检查：断网/标签崩溃时 TCP 可能半开、无心跳服务端永远感知不到
	// 观看者已离开，采集兜底就不会触发；会话过期（24h）也只在 HTTP 请求时被发现，
	// 只看画面不发请求时 WS 会一直挂着。ping 周期顺带复查会话，失效即断开，
	// 前端重连握手会被 401 拒绝，采集随后由兜底停止。
	const (
		wsPingInterval = 10 * time.Second
		wsPongWait     = 25 * time.Second
	)
	conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})
	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-ticker.C:
				// 页面还开着：续状态上报租约（设备重连换连接也在此补发）。
				switch b.Page {
				case "live":
					s.demandStateWatch(sess.TenantID, deviceID, stateWatchLease, scopeLive)
				case "install":
					s.demandStateWatch(sess.TenantID, deviceID, stateWatchLease, scopePushes)
				}
				if s.Auth != nil && s.Auth.Get(sess.Token) == nil {
					b.CloseWithReason("会话已失效/被撤销") // 断开观看连接
					return
				}
				// WriteControl 按 gorilla 约定可与写协程并发调用。
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
					b.CloseWithWriteError(err)
					return
				}
			}
		}
	}()

	// 先下发 RTC 门控帧：设备离线/无 state 帧时前端也知道 RTC 全局开关，
	// 传输策略下拉据此禁用 auto/rtc/p2p（此前只靠 state 帧 caps，离线可选）。
	{
		caps := ""
		if deviceID != "" {
			if dc, online := s.H.Get(deviceID); online {
				caps = dc.Caps()
			}
		}
		if !s.rtcEnabled() {
			caps = "ws"
		}
		b.Send(map[string]any{"type": "rtc_gate", "rtcEnabled": s.rtcEnabled(), "caps": caps})
	}
	if deviceID != "" && b.Page == "live" {
		// 多浏览器共享：新打开的 live 页原子注册并按快照->config->
		// 缓存关键帧补发首帧，已有采集时直接接管播放不等下一 GOP；
		// 同时通知已有浏览器观看者数变化（多人强制 WS）。
		s.H.AddBrowserWithScreenReplay(b, func() ([]byte, bool) {
			snap, mode := s.captureShareSnapshotMode(sess.TenantID, deviceID)
			return snap, mode == "screen" || mode == "virtual"
		})
		s.broadcastCaptureShare(sess.TenantID, deviceID)
	}
	if deviceID != "" && (b.Page == "live" || b.Page == "install" || b.Page == "") {
		if dc, online := s.H.Get(deviceID); online {
			if state := dc.State(); state != nil {
				b.SendRaw(agent.BuildBrowserState(s.St, sess.TenantID, deviceID, dc.Caps(), dc.RemoteIP, state, s.artifactAvailable))
			}
		}
	}

	// 对讲上行绑定：前端加入对讲后发 talk_join 带 viewerId，本连接
	// 上行帧才转发并按参与者 slot 分路；未加入/已结束的帧丢弃。
	talkViewer := ""
	for {
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			// 服务端先关连接（写超时/ping 写失败/会话失效）时读错误
			// 只是被关醒的通用错误，报关闭发起方先落的原因定层；
			// 浏览器主动关页/切页无原因，不记日志防刷屏。
			if reason := b.CloseReason(); reason != "" {
				logx.Infof("[浏览器] deviceId=%s page=%s 连接断开：%s", deviceID, b.Page, reason)
			}
			return
		}
		conn.SetReadDeadline(time.Now().Add(wsPongWait))
		// 浏览器→设备实时对讲：二进制 PCM16 音频帧直接转发给设备（不再经过 Base64 + JSON）。
		// 其他二进制类型一律丢弃，避免登录会话伪造视频/相机帧占用设备队列。
		if mt == websocket.BinaryMessage {
			if deviceID == "" || len(raw) > 256<<10 {
				continue
			}
			f, ok := hub.ParseMediaFrame(raw)
			if !ok || f.Kind != hub.MediaKindAudio {
				continue
			}
			// 多人对讲上行分路：只有当前参与者的帧转发，flags bits1-3
			// 写参与者 slot，设备端分路解码播放不串音；任一端结束
			// 对讲后迟到帧在此丢弃，不再播到设备扬声器。
			slot, participant := s.talkSlot(sess.TenantID, deviceID, talkViewer)
			if !participant {
				continue
			}
			frame := make([]byte, len(raw))
			copy(frame, raw)
			frame[1] = (frame[1] & 1) | byte(slot<<1)
			s.H.TrySendBinary(deviceID, frame)
			// 多方互通：同一帧内存中转给其他参与者浏览器（不落盘），
			// flags bit4 标记浏览器上行，与设备麦克风下行分路解码；
			// 排除发送者防自听。A/B/设备三方都能听到彼此。
			peer := make([]byte, len(frame))
			copy(peer, frame)
			peer[1] |= 1 << 4
			s.H.FanoutTalkAudio(sess.TenantID, deviceID, peer, b)
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		// 应用层探活：标签页冻结回前台时前端发 ping 验连接是否僵尸
		// （协议层 ping 浏览器 JS 看不到），无设备绑定也要回 pong。
		if m["type"] == "ping" {
			b.Send(map[string]any{"type": "pong"})
			continue
		}
		if deviceID == "" {
			continue
		}
		switch m["type"] {
		case "screen":
			op, _ := m["op"].(string)
			if !wsScreenOps[op] {
				continue
			}
			args := map[string]any{}
			if fps, ok := m["fps"].(float64); ok && fps >= 1 && fps <= 60 {
				args["fps"] = fps
			}
			viewer, _ := m["viewerId"].(string)
			if op == "keyframe" {
				// 关键帧请求只转发催 IDR，不进采集启停仲裁/广播。此前
				// 白名单漏了 keyframe，WS 路径的请求全被静默丢弃：晚加入/
				// 解码出错/重同步只能等 2 秒 GOP，手机慢链路队列满时
				// 关键帧再被丢就持续黑屏（电脑快链路不易撞上）。
				s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "screen_keyframe", "args": args})
				continue
			}
			if op == "stop" {
				// 与 HTTP screen_stop 同仲裁：串行定胜负，服务端录音中
				// 只停画面（virtual/shot stop 不停音频）不打断录音。
				unlock := s.lockAudio(deviceID)
				if s.screenStopKeepRecording(sess.TenantID, deviceID) {
					for _, stopOp := range []string{"screen_virtual_stop", "screen_shot_stop"} {
						err := s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": stopOp, "args": map[string]any{}})
						s.noteCaptureOpViewer(sess.TenantID, deviceID, stopOp, err == nil, true, nil, viewer)
					}
					unlock()
					continue
				}
				s.captureLeave(sess.TenantID, deviceID, "screen_stop", viewer)
				err := s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "screen_stop", "args": args})
				s.noteCaptureOpViewer(sess.TenantID, deviceID, "screen_stop", err == nil, true, nil, viewer)
				unlock()
				continue
			}
			// 任一浏览器停止都真停：清全部观看者后恒转发（见 capture_share.go）。
			s.captureLeave(sess.TenantID, deviceID, "screen_"+op, viewer)
			err := s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "screen_" + op, "args": args})
			// 记录采集状态供无观看者兜底停止（fps 等非启停指令在内部忽略）。
			s.noteCaptureOpViewer(sess.TenantID, deviceID, "screen_"+op, err == nil, true, nil, viewer)
		case "touch":
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "touch", "args": m})
		case "key":
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "key", "args": map[string]any{"key": m["key"]}})
		case "audio":
			op, _ := m["op"].(string)
			if op != "start" && op != "stop" {
				continue
			}
			args := map[string]any{}
			source := ""
			if src, ok := m["source"].(string); ok && src != "" {
				args["source"] = src
				source = src
			}
			aac, _ := m["aac"].(bool)
			if aac {
				args["aac"] = true
			}
			if forceWs, _ := m["forceWs"].(bool); forceWs {
				args["forceWs"] = true
			}
			joinOnly, _ := m["joinOnly"].(bool)
			purpose, _ := m["purpose"].(string)
			viewerRaw, _ := m["viewerId"].(string)
			viewer := validViewerID(viewerRaw)
			// 与 /api/audio/* 同仲裁串行：停止先到后到接管不复活，
			// 录音先到后到启停不打断（语义见 handleAudioControl）。
			unlock := s.lockAudio(deviceID)
			if op == "start" {
				deviceRec, _ := s.deviceRecordingSnapshot(sess.TenantID, deviceID)
				if purpose == "talk" && (deviceRec || s.serverRecordingActive(sess.TenantID, deviceID)) {
					unlock()
					continue
				}
				if deviceRec && (source == "mic" || purpose == "talk" || purpose == "listen") {
					unlock()
					continue
				}
				// 音频已在采（含服务端录音占用）时 start 只登记观看者
				// 接管，不重发 audio_start 重启麦克风打断另一端/录音；
				// joinOnly 接管/续租未加入（已停/录音中非成员）绝不拉起。
				joined := false
				if viewer != "" {
					if joinOnly {
						joined = s.captureAudioJoin(sess.TenantID, deviceID, viewer)
					} else {
						joined = s.captureAudioJoinManual(sess.TenantID, deviceID, viewer)
					}
				}
				if joined || joinOnly || s.serverRecordingActive(sess.TenantID, deviceID) {
					unlock()
					continue
				}
			}
			if op == "stop" {
				// 录音中停监听只清观看者，不转发 audio_stop 打断录音。
				if s.noteAudioListenerStop(sess.TenantID, deviceID, viewer) {
					unlock()
					continue
				}
				s.captureLeave(sess.TenantID, deviceID, "audio_stop", viewer)
			}
			err := s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "audio_" + op, "args": args})
			// WS 火发无设备响应 actualSource，记录请求 source 进广播。
			s.noteCaptureOpViewerSource(sess.TenantID, deviceID, "audio_"+op, err == nil, true, nil, viewer, source, aac)
			unlock()
		case "location":
			op, _ := m["op"].(string)
			if op != "start" && op != "stop" {
				continue
			}
			if err := s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "location_" + op, "args": map[string]any{}}); err == nil || op == "stop" {
				s.St.SetLocating(deviceID, op == "start")
				if op == "start" {
					s.noteLocationMsg(sess.TenantID, deviceID, "started", "")
				} else {
					s.noteLocationMsg(sess.TenantID, deviceID, "stopped", "")
				}
				s.broadcastLocationShare(sess.TenantID, deviceID)
			}
		case "talk_join":
			// 绑定本连接为对讲参与者上行通道；是否真参与由 talkSlot
			// 逐帧校验租约，这里只记 viewerId（超长视为无绑定）。
			viewer, _ := m["viewerId"].(string)
			talkViewer = validViewerID(viewer)
		case "talk_stop":
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "audio_play_stop", "args": map[string]any{}})
		case "rtc_offer", "rtc_restart", "rtc_ice", "rtc_cancel":
			if !s.rtcEnabled() {
				// RTC 全局关闭：浏览器信令不转发给设备（双保险），明确回错让前端走 WS。
				b.Send(map[string]any{"type": "rtc_error", "rtcId": m["rtcId"], "reason": "rtc disabled"})
				continue
			}
			// WebRTC 信令只做鉴权后的转发，服务端不解析 SDP。
			// 浏览器消息是 rtc_offer/rtc_answer 这种带前缀的类型；设备端 RtcSession
			// 只认 offer/restart/ice/cancel。这里必须把 type 转成设备端枚举再放回 data，
			// 否则设备收到一个没有 type 的 data，会静默忽略，表现为浏览器一直等 answer。
			payload := make(map[string]any, len(m))
			for k, v := range m {
				if k == "type" {
					continue
				}
				payload[k] = v
			}
			payload["type"] = rtcDeviceType(m["type"].(string))
			logx.Debugf("[RTC] 浏览器信令 %s -> 设备 %s（rtcId=%v）", payload["type"], deviceID, payload["rtcId"])
			if err := s.H.SendFrame(deviceID, map[string]any{"t": "rtc", "data": payload}); err != nil {
				logx.Debugf("[RTC] 浏览器信令转发失败：设备 %s 不在线/%v", deviceID, err)
				b.Send(map[string]any{"type": "rtc_error", "rtcId": payload["rtcId"], "reason": "device offline"})
			}
		}
	}
}

// wsScreenOps 浏览器 WS 允许下发的屏幕指令后缀白名单（拼成 screen_<op>），
// 防止登录会话借前缀拼接调用任意设备 op。
var wsScreenOps = map[string]bool{
	"start": true, "stop": true, "fps": true, "keyframe": true,
	"virtual_start": true, "virtual_stop": true,
	"shot_start": true, "shot_stop": true,
}

// rtcDeviceType 把浏览器侧的 rtc_offer/rtc_answer/rtc_ice/rtc_cancel
// 转成设备端 RtcSession 认的 offer/answer/ice/cancel。
func rtcDeviceType(browserType string) string {
	return strings.TrimPrefix(browserType, "rtc_")
}

// sameOriginWS 只允许同源页面建立 WebSocket，防止跨站 WebSocket 劫持（CSWSH）：
// 浏览器发起的握手一定带 Origin，比较其 host 与请求 Host 一致才放行；无 Origin 视为非浏览器客户端。
func sameOriginWS(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}
