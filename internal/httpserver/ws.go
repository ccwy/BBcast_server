package httpserver

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/logx"
)

// handleBrowserWS 浏览器实时连接：把实时画面(screen)、坐标穿透(touch)、
// 安卓导航键(key)、音频采集(audio)、定位采集(location) 的控制转发到设备。
func (s *Server) handleBrowserWS(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	up := websocket.Upgrader{ReadBufferSize: 1 << 16, WriteBufferSize: 1 << 16, CheckOrigin: sameOriginWS}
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
	s.H.AddBrowser(b)
	b.StartWriter()
	defer func() {
		s.H.RemoveBrowser(b)
		b.Close()
	}()

	if deviceID != "" {
		if dc, online := s.H.Get(deviceID); online {
			if state := dc.State(); state != nil {
				b.SendRaw(agent.BuildBrowserState(s.St, sess.TenantID, deviceID, state))
			}
		}
	}

	for {
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		// 浏览器→设备实时对讲：只接受二进制 PCM16 音频帧，控制消息仍走 JSON。
		// 其他二进制类型一律丢弃，避免登录会话伪造视频/相机帧占用设备队列。
		if mt == websocket.BinaryMessage {
			if deviceID == "" || len(raw) > 256<<10 {
				continue
			}
			f, ok := hub.ParseMediaFrame(raw)
			if !ok || f.Kind != hub.MediaKindAudio {
				continue
			}
			s.H.TrySendBinary(deviceID, raw)
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		if deviceID == "" {
			continue
		}
		switch m["type"] {
		case "screen":
			op, _ := m["op"].(string)
			args := map[string]any{}
			if fps, ok := m["fps"]; ok {
				args["fps"] = fps
			}
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "screen_" + op, "args": args})
		case "touch":
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "touch", "args": m})
		case "key":
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "key", "args": map[string]any{"key": m["key"]}})
		case "audio":
			op, _ := m["op"].(string)
			args := map[string]any{}
			if src, ok := m["source"]; ok {
				args["source"] = src
			}
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "audio_" + op, "args": args})
		case "location":
			op, _ := m["op"].(string)
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "location_" + op, "args": map[string]any{}})
		case "talk":
			// 实时对话：浏览器麦克风 PCM16 base64 → 设备扬声器。
			pcm, _ := m["pcm"].(string)
			if pcm != "" {
				s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "audio_play", "args": map[string]any{"pcm": pcm, "sr": 44100}})
			}
		case "talk_stop":
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "audio_play_stop", "args": map[string]any{}})
		case "rtc_offer", "rtc_restart", "rtc_ice", "rtc_cancel":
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
