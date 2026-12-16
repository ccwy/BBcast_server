package config

import "testing"

// RTC 全局开关与 webrtc 管道开关取与：任一关闭，WebRTC/TURN 全不启用。
func TestEffectiveRTC(t *testing.T) {
	cases := []struct {
		rtc, pipeline, want bool
	}{
		{true, true, true},
		{false, true, false},
		{true, false, false},
		{false, false, false},
	}
	for _, c := range cases {
		cfg := &Config{RTCEnabled: c.rtc, PipelineWebRTC: c.pipeline}
		if got := cfg.EffectiveRTC(); got != c.want {
			t.Fatalf("RTCEnabled=%v PipelineWebRTC=%v: EffectiveRTC=%v, want %v",
				c.rtc, c.pipeline, got, c.want)
		}
	}
	var nilCfg *Config
	if nilCfg.EffectiveRTC() {
		t.Fatal("nil Config EffectiveRTC 应为 false")
	}
}
