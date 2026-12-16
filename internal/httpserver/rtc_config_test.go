package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"bbcast/server/internal/config"
)

// RTC 全局关闭：ICE 配置不下发（503），健康检查明说 disabled 而非报错/仅 STUN。
func TestRTCDisabled(t *testing.T) {
	s := &Server{Cfg: &config.Config{RTCEnabled: false, PipelineWebRTC: true, TURNPort: 3478}}

	rec := httptest.NewRecorder()
	s.handleRTCConfig(rec, httptest.NewRequest(http.MethodGet, "/api/rtc/config", nil), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("rtc/config 关闭时应 503，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleRTCHealth(rec, httptest.NewRequest(http.MethodGet, "/api/rtc/health", nil), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rtc/health 关闭时应 200，实际 %d", rec.Code)
	}
	var h map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h["status"] != "disabled" || h["rtcEnabled"] != false {
		t.Fatalf("rtc/health 关闭时 status/rtcEnabled 不对: %v", h)
	}
	turn, _ := h["turn"].(map[string]any)
	if turn["enabled"] != false || turn["listening"] != false {
		t.Fatalf("rtc/health 关闭时 TURN 不应启用/监听: %v", turn)
	}
}

// RTC 开启但无 TURN：健康检查仍是 stun_only，rtcEnabled=true。
func TestRTCEnabledStunOnly(t *testing.T) {
	s := &Server{Cfg: &config.Config{RTCEnabled: true, PipelineWebRTC: true, TURNPort: 3478}}
	rec := httptest.NewRecorder()
	s.handleRTCHealth(rec, httptest.NewRequest(http.MethodGet, "/api/rtc/health", nil), nil)
	var h map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h["status"] != "stun_only" || h["rtcEnabled"] != true {
		t.Fatalf("rtc/health 开启无 TURN 应 stun_only/true: %v", h)
	}

	rec = httptest.NewRecorder()
	s.handleRTCConfig(rec, httptest.NewRequest(http.MethodGet, "/api/rtc/config", nil), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rtc/config 开启时应 200，实际 %d", rec.Code)
	}
	var c map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	if c["rtcEnabled"] != true {
		t.Fatalf("rtc/config 应带 rtcEnabled=true: %v", c)
	}
}
