package httpserver

import (
	"encoding/json"
	"net/http"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
)

// handleBrowserWS 浏览器实时连接：把实时画面(screen)、坐标穿透(touch)、
// 安卓导航键(key)、音频采集(audio)、定位采集(location) 的控制转发到设备。
func (s *Server) handleBrowserWS(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	up := websocket.Upgrader{ReadBufferSize: 1 << 16, WriteBufferSize: 1 << 16, CheckOrigin: func(r *http.Request) bool { return true }}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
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
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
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
		case "rtc_offer", "rtc_restart", "rtc_ice", "rtc_cancel":
			// WebRTC 信令只做鉴权后的原样转发，服务端不解析 SDP。
			// 浏览器已经按 rtcId 关联本次尝试，设备也只保留一个当前 PeerConnection。
			payload := make(map[string]any, len(m))
			for k, v := range m {
				if k == "type" {
					continue
				}
				payload[k] = v
			}
			if err := s.H.SendFrame(deviceID, map[string]any{"t": "rtc", "data": payload}); err != nil {
				b.Send(map[string]any{"type": "rtc_error", "rtcId": payload["rtcId"], "reason": "device offline"})
			}
		}
	}
}
