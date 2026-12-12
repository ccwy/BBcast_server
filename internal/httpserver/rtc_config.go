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

// handleRTCHealth 返回启动时的 TURN 自检结果，便于在网页/Docker 外确认 RTC 中转状态。
func (s *Server) handleRTCHealth(w http.ResponseWriter, r *http.Request, _ *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	turnEnabled := s.Turn != nil && s.Turn.Enabled()
	status := "stun_only"
	checks := []turnserver.CheckResult{}
	checkErr := ""
	checkedAt := ""
	turnPort := s.Cfg.TURNPort
	relayMin, relayMax := s.Cfg.TURNMinPort, s.Cfg.TURNMaxPort
	if s.Turn != nil {
		if e := s.Turn.InitError(); e != "" {
			checkErr = "TURN 启动失败: " + e
		}
		c, e, t := s.Turn.LastCheck()
		checks = c
		if e != "" {
			checkErr = e
		}
		if !t.IsZero() {
			checkedAt = t.Format("2006-01-02T15:04:05Z07:00")
		}
		if rm, rx := s.Turn.RelayPorts(); rm > 0 {
			relayMin, relayMax = rm, rx
		}
	}
	if turnEnabled {
		switch {
		case checkErr != "":
			status = "degraded"
		case len(checks) > 0:
			status = "ok"
		default:
			status = "unknown"
		}
	}
	noStore(w)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    status,
		"signaling": "wss",
		"stun":      defaultSTUNServers,
		"turn": map[string]any{
			"enabled":   turnEnabled,
			"listening": turnEnabled,
			"publicIp":  s.Cfg.TURNPublicIP,
			"port":      turnPort,
			"relayMin":  relayMin,
			"relayMax":  relayMax,
			"checkedAt": checkedAt,
			"checks":    checks,
			"error":     checkErr,
			"initError": func() string {
				if s.Turn != nil {
					return s.Turn.InitError()
				}
				return ""
			}(),
			"externalNote": "容器内只能验证监听、凭据与 relay 分配；公网端口/防火墙需从外网验证",
		},
	})
}
