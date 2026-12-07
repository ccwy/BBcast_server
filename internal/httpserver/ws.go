package httpserver

import (
	"encoding/json"
	"net/http"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/agent"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
)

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
		if m["type"] == "mouse" && deviceID != "" {
			m["t"] = "mouse"
			s.H.SendFrame(deviceID, m)
		}
		if m["type"] == "screen" && deviceID != "" {
			op, _ := m["op"].(string)
			args := map[string]any{}
			if fps, ok := m["fps"]; ok {
				args["fps"] = fps
			}
			s.H.SendFrame(deviceID, map[string]any{
				"t":    "cmd",
				"op":   "screen_" + op,
				"args": args,
			})
		}
		if m["type"] == "touch" && deviceID != "" {
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "touch", "args": m})
		}
		if m["type"] == "audio" && deviceID != "" {
			op, _ := m["op"].(string)
			args := map[string]any{}
			if src, ok := m["source"]; ok {
				args["source"] = src
			}
			s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "audio_" + op, "args": args})
		}
	}
}
