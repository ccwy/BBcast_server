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

// envBool：大小写/空白不敏感，无法识别回落默认（并打警告）。
func TestEnvBool(t *testing.T) {
	cases := []struct {
		val  string
		def  bool
		want bool
	}{
		{"False", true, false}, {" false ", true, false}, {"FALSE", true, false},
		{"off", true, false}, {"0", true, false}, {"True", false, true},
		{" on ", false, true}, {"", true, true}, {"", false, false},
		{"disabled", true, true}, {"flase", false, false},
	}
	for _, c := range cases {
		t.Setenv("BBCAST_TEST_BOOL", c.val)
		if got := envBool("BBCAST_TEST_BOOL", c.def); got != c.want {
			t.Fatalf("envBool(%q,%v)=%v want %v", c.val, c.def, got, c.want)
		}
	}
}
