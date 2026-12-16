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

// 握手同步序列顺序：welcome -> cfg -> push_cancel（补偿重发）->
// push_delete（OnReplayPushes 同步回调）-> push_sync_done 标记帧。
// 客户端据标记释放 WAITING 安装，墓碑必须在标记前全部入队。
func TestServePushSyncDoneSequence(t *testing.T) {
	frames := handshakeFrames(t, true)
	want := []string{"welcome", "cfg", "cmd:push_cancel", "cmd:push_delete", "cmd:push_sync_done"}
	if strings.Join(frames, ",") != strings.Join(want, ",") {
		t.Fatalf("握手帧序不对:\n实际 %v\n期望 %v", frames, want)
	}
}

// 无 OnReplayPushes 回调时也发 push_sync_done 标记帧。
func TestServePushSyncDoneWithoutCallback(t *testing.T) {
	frames := handshakeFrames(t, false)
	want := []string{"welcome", "cfg", "cmd:push_cancel", "cmd:push_sync_done"}
	if strings.Join(frames, ",") != strings.Join(want, ",") {
		t.Fatalf("无回调握手帧序不对:\n实际 %v\n期望 %v", frames, want)
	}
}

// handshakeFrames 起真实 Serve 握手（ed25519 hello 验签），读帧到
// push_sync_done 为止，返回帧标识序列。设备有一条近期取消推送，
// 触发 replayPendingPushes 的 push_cancel 重发；withCallback 时
// OnReplayPushes 模拟 httpserver 墓碑重发（SendFrame 入队）。
func handshakeFrames(t *testing.T, withCallback bool) []string {
	t.Helper()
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
		ID: "dev-sync", TenantID: "t1", Name: "同步机",
		PubKeyB64: base64.StdEncoding.EncodeToString(pub), AutoStart: -1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePush(store.PushRecord{
		ID: "push-canceled", TenantID: "t1", DeviceID: "dev-sync",
		ArtifactID: "art-1", Name: "a.apk", Status: store.PushCanceled, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	h := hub.New()
	srv := &Server{
		St: st, H: h,
		Sign: func([]byte) ([]byte, error) { return []byte("sig"), nil },
	}
	if withCallback {
		srv.OnReplayPushes = func(deviceID string) {
			h.SendFrame(deviceID, map[string]any{
				"t": "cmd", "op": "push_delete",
				"args": map[string]any{"pushId": "push-deleted", "artifactId": "art-2"},
			})
		}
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
	hello := map[string]any{
		"t":        "hello",
		"deviceId": "dev-sync",
		"sig":      base64.StdEncoding.EncodeToString(ed25519.Sign(priv, signed)),
		"nonce":    base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"caps":     "ws",
	}
	if err := client.WriteJSON(hello); err != nil {
		t.Fatal(err)
	}
	var frames []string
	for {
		var frame struct {
			T  string `json:"t"`
			Op string `json:"op"`
		}
		if err := client.ReadJSON(&frame); err != nil {
			t.Fatalf("读握手帧失败（已收 %v）: %v", frames, err)
		}
		id := frame.T
		if frame.Op != "" {
			id += ":" + frame.Op
		}
		frames = append(frames, id)
		if frame.Op == "push_sync_done" {
			return frames
		}
		if len(frames) > 10 {
			t.Fatalf("迟迟未收到 push_sync_done，已收 %v", frames)
		}
	}
}
