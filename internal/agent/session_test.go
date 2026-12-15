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

// 已入网旧设备不重新入网：state 帧上报的品牌/型号/系统/架构应回填落库。
func TestPersistDeviceStateBrandModelSystemArch(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-1", TenantID: "tenant-default", Name: "旧名", Model: "旧型号", PubKeyB64: "pk", AutoStart: -1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	s.persistDeviceState("dev-1", []byte(`{"dev":{"brand":"Xiaomi","model":"2509FPN0BC","os":"Android 15 · SDK 35","abi":"arm64-v8a"}}`))
	d, ok := st.DeviceByID("dev-1")
	if !ok || d.Brand != "Xiaomi" || d.Model != "2509FPN0BC" || d.System != "Android 15 · SDK 35" || d.Arch != "arm64-v8a" {
		t.Fatalf("回填失败: %+v", d)
	}
	if d.Name != "旧名" {
		t.Fatalf("state 回填不应覆盖设备名称: %q", d.Name)
	}
}
