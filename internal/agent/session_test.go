package agent

import "testing"

func TestBrowserRtcType(t *testing.T) {
	cases := map[string]string{
		"rtc_answer": "rtc_answer",
		"answer":     "rtc_answer",
		"rtc_ice":    "rtc_ice",
		"rtc_state":  "rtc_state",
		"rtc_error":  "rtc_error",
	}
	for in, want := range cases {
		if got := browserRtcType(in); got != want {
			t.Fatalf("browserRtcType(%q)=%q, want %q", in, got, want)
		}
	}
}
