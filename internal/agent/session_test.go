package agent

import (
	"encoding/json"
	"testing"

	"bbcast/server/internal/store"
)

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

func TestBuildBrowserStateInjectsConnectionIP(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw := []byte(`{"dev":{"model":"TV","connIp":"192.0.2.99"}}`)

	msg := BuildBrowserState(st, "tenant", "device", "full", "203.0.113.9", raw)
	var got struct {
		Dev struct {
			ConnIP string `json:"connIp"`
		} `json:"dev"`
	}
	if err := json.Unmarshal(msg, &got); err != nil {
		t.Fatal(err)
	}
	if got.Dev.ConnIP != "203.0.113.9" {
		t.Fatalf("connIp=%q, want server-observed IP", got.Dev.ConnIP)
	}

	msg = BuildBrowserState(st, "tenant", "device", "full", "", raw)
	got.Dev.ConnIP = ""
	if err := json.Unmarshal(msg, &got); err != nil {
		t.Fatal(err)
	}
	if got.Dev.ConnIP != "" {
		t.Fatalf("offline connIp=%q, want removed client-reported value", got.Dev.ConnIP)
	}
}
