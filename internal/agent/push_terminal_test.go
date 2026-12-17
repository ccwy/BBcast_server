package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 设备回报安装终态后必须触发 OnPushTerminal：httpserver 靠它定内存
// 制品释放时机（成功立即落 tmp）。此前回调只定义/接线未调用，装完
// 内存包只能等闲置兜底，常驻内存不回落。
func TestServePushStatusTerminalCallback(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDevice(store.Device{
		ID: "dev-term", TenantID: "t1", Name: "终态机",
		PubKeyB64: base64.StdEncoding.EncodeToString(pub), AutoStart: -1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePush(store.PushRecord{
		ID: "push-term", TenantID: "t1", DeviceID: "dev-term",
		ArtifactID: "art-1", Name: "a.apk", Status: store.PushInstalling, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	terminal := make(chan string, 1)
	srv := &Server{
		St: st, H: hub.New(),
		Sign:           func([]byte) ([]byte, error) { return []byte("sig"), nil },
		OnPushTerminal: func(pushID string) { terminal <- pushID },
	}
	wsSrv := httptest.NewServer(http.HandlerFunc(srv.Serve))
	t.Cleanup(wsSrv.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	client.SetReadDeadline(time.Now().Add(5 * time.Second))

	var challenge struct {
		T     string `json:"t"`
		Nonce string `json:"nonce"`
	}
	if err := client.ReadJSON(&challenge); err != nil || challenge.T != "challenge" {
		t.Fatalf("读 challenge 失败: %+v %v", challenge, err)
	}
	nonce, err := base64.StdEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	signed := append([]byte("BBCAST-HELLO-V1\x00"), nonce...)
	if err := client.WriteJSON(map[string]any{
		"t": "hello", "deviceId": "dev-term",
		"sig":   base64.StdEncoding.EncodeToString(ed25519.Sign(priv, signed)),
		"nonce": base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"caps":  "ws",
	}); err != nil {
		t.Fatal(err)
	}
	// 读完握手帧（welcome/cfg/push_sync_done）再回报终态。
	for {
		var frame struct {
			T  string `json:"t"`
			Op string `json:"op"`
		}
		if err := client.ReadJSON(&frame); err != nil {
			t.Fatalf("读握手帧失败: %v", err)
		}
		if frame.Op == "push_sync_done" {
			break
		}
	}
	if err := client.WriteJSON(map[string]any{
		"t":    "push_status",
		"data": map[string]any{"pushId": "push-term", "status": store.PushInstalled},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-terminal:
		if id != "push-term" {
			t.Fatalf("回调 pushId 不对: %s", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("终态回报未触发 OnPushTerminal，内存制品不会按安装结果释放")
	}
}
