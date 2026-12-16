package httpserver

import (
	"context"
	"net/http"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/turnserver"
)

// defaultSTUNServers 与 DD-Remote 保持一致，覆盖国内外常见网络。
var defaultSTUNServers = []string{
	"stun:stun.chat.bilibili.com:3478",
	"stun:stun.cloudflare.com:3478",
	"stun:stun.l.google.com:19302",
}

// rtcEnabled 服务端 WebRTC 是否启用（环境变量 RTC_ENABLED 与 webrtc 管道取与）。
// Cfg 未注入（测试构造）按旧行为视为启用；生产入口 main 恒注入。
func (s *Server) rtcEnabled() bool {
	return s.Cfg == nil || s.Cfg.EffectiveRTC()
}

// handleRTCConfig 下发浏览器/客户端共用的 ICE 配置。
// 浏览器拿到后放进 offer，Android 从 offer 读取，避免两端各自硬编码导致配置漂移。
func (s *Server) handleRTCConfig(w http.ResponseWriter, r *http.Request, _ *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.rtcEnabled() {
		// RTC 全局关闭：不下发 ICE（含 STUN），明确报错而非给一份能用的配置让前端误以为 RTC 可用。
		writeErr(w, http.StatusServiceUnavailable, "RTC 已关闭（服务端环境变量 RTC_ENABLED=false），实时画面走 WS 中继")
		return
	}
	ice := []turnserver.ICEServer{{URLs: defaultSTUNServers}}
	if s.Turn != nil {
		// 启动时 DNS 解析失败未启用的 TURN，下发 ICE 配置前重试初始化一次。
		s.Turn.EnsureStarted()
		turnICE, err := s.Turn.ICEConfig()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "turn credentials failed")
			return
		}
		ice = append(ice, turnICE...)
	}
	noStore(w)
	writeJSON(w, http.StatusOK, map[string]any{
		"rtcEnabled": true,
		"iceServers": ice,
		"turn":       s.Turn != nil && s.Turn.Enabled(),
	})
}

// handleRTCHealth 每次请求现场重跑 TURN 自检（自检内强制重解析域名）再返回，
// 日志每次出现都是当前 relay IP；此前只返回启动自检快照，DDNS 换 IP 后不更新。
func (s *Server) handleRTCHealth(w http.ResponseWriter, r *http.Request, _ *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rtcOn := s.rtcEnabled()
	if rtcOn && s.Turn != nil {
		// 同上：健康检查前重试初始化，DNS 恢复后日志即显示 TURN 启用。
		// RTC 全局关闭时不重试、不自检：TURN 本就不该启动占端口。
		s.Turn.EnsureStarted()
	}
	turnEnabled := rtcOn && s.Turn != nil && s.Turn.Enabled()
	status := "stun_only"
	if !rtcOn {
		status = "disabled"
	}
	checks := []turnserver.CheckResult{}
	checkErr := ""
	checkedAt := ""
	turnPort := s.Cfg.TURNPort
	relayMin, relayMax := s.Cfg.TURNMinPort, s.Cfg.TURNMaxPort
	if rtcOn && s.Turn != nil {
		if turnEnabled {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			_, _ = s.Turn.SelfCheck(ctx)
			cancel()
		}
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
		"status":     status,
		"rtcEnabled": rtcOn,
		"signaling":  "wss",
		"stun":       defaultSTUNServers,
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
				if rtcOn && s.Turn != nil {
					return s.Turn.InitError()
				}
				return ""
			}(),
			"externalNote": "容器内只能验证监听、凭据与 relay 分配；公网端口/防火墙需从外网验证",
		},
	})
}
