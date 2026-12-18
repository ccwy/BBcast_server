package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// RTC 全局关闭：ICE 配置不下发（503），健康检查明说 disabled 而非报错/仅 STUN。
func TestRTCDisabled(t *testing.T) {
	s := &Server{Cfg: &config.Config{RTCEnabled: false, PipelineWebRTC: true, TURNPort: 49200}}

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
	s := &Server{Cfg: &config.Config{RTCEnabled: true, PipelineWebRTC: true, TURNPort: 49200}}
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

// RTC 关闭且设备离线：/api/state 仍下发 rtcEnabled=false 且 caps=ws，
// 前端据此禁用传输策略 auto/rtc/p2p（此前离线 caps 被补成 full 可选 RTC）。
func TestStateRTCDisabledOffline(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t1", Name: "离线设备", PubKeyB64: "pk1"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{
		St: st, H: hub.New(), Auth: auth.NewManager(time.Hour),
		Cfg: &config.Config{RTCEnabled: false, PipelineWebRTC: true, TURNPort: 49200},
	}
	rec := httptest.NewRecorder()
	s.handleState(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil), &auth.Session{TenantID: "t1", Role: "owner"})
	if rec.Code != http.StatusOK {
		t.Fatalf("state 应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m["rtcEnabled"] != false || m["caps"] != "ws" || m["offline"] != true {
		t.Fatalf("RTC 关+离线应 rtcEnabled=false caps=ws offline=true，实际 %v", m)
	}
}
