package httpserver

import (
	"net/http"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/turnserver"
)

// defaultSTUNServers 与 DD-Remote 保持一致，覆盖国内外常见网络。
var defaultSTUNServers = []string{
	"stun:stun.chat.bilibili.com:3478",
	"stun:stun.cloudflare.com:3478",
	"stun:stun.l.google.com:19302",
}

// handleRTCConfig 下发浏览器/客户端共用的 ICE 配置。
// 浏览器拿到后放进 offer，Android 从 offer 读取，避免两端各自硬编码导致配置漂移。
func (s *Server) handleRTCConfig(w http.ResponseWriter, r *http.Request, _ *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ice := []turnserver.ICEServer{{URLs: defaultSTUNServers}}
	if s.Turn != nil {
		turnICE, err := s.Turn.ICEConfig()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "turn credentials failed")
			return
		}
		ice = append(ice, turnICE...)
	}
	noStore(w)
	writeJSON(w, http.StatusOK, map[string]any{
		"iceServers": ice,
		"turn":       s.Turn != nil && s.Turn.Enabled(),
	})
}
