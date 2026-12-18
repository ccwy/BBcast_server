package httpserver

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"bbcast/server/internal/media"
	"bbcast/server/internal/store"
)

// 设备录音上传确认：服务端已落盘凭名称+大小+SHA-256 查到，
// 哈希不符/签名错误查不到，客户端据此决定删本地还是重试。
func TestDeviceRecordingStatusConfirm(t *testing.T) {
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
		ID: "d1", TenantID: "t1", Name: "客厅",
		PubKeyB64: base64.StdEncoding.EncodeToString(pub),
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	mediaStore, err := media.New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, Media: mediaStore}

	data := []byte("RIFF-fake-wav-data-for-confirm-test")
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	if _, err := mediaStore.Save("d1", "设备录音-20261218-120000", "audio", "recording-device", "wav",
		bytes.NewReader(data), 0); err != nil {
		t.Fatal(err)
	}

	query := func(name string, size int64, shaHex string, sign bool) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"name":%q,"size":%d,"sha256":%q}`, name, size, shaHex)
		req := httptest.NewRequest(http.MethodPost, "/api/media/device/recording-status", strings.NewReader(body))
		req.Header.Set("X-BB-Device", "d1")
		payload := "bbcast-rec-status-v1\nd1\n" + name + "\n" + strconv.FormatInt(size, 10) + "\n" + shaHex
		sig := ed25519.Sign(priv, []byte(payload))
		if !sign {
			sig = ed25519.Sign(priv, []byte("wrong"))
		}
		req.Header.Set("X-BB-Sig", base64.StdEncoding.EncodeToString(sig))
		rec := httptest.NewRecorder()
		s.handleDeviceRecordingStatus(rec, req)
		return rec
	}

	rec := query("设备录音-20261218-120000", int64(len(data)), sha, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"found":true`) {
		t.Fatalf("已落盘应确认找到: code=%d body=%s", rec.Code, rec.Body.String())
	}
	other := sha256.Sum256([]byte("other"))
	rec = query("设备录音-20261218-120000", int64(len(data)), hex.EncodeToString(other[:]), true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"found":false`) {
		t.Fatalf("哈希不符应未找到: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = query("设备录音-20261218-120000", int64(len(data)), sha, false)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("签名错误应 403: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// 同一 uploadId 重试首片回已接收字节，客户端续传不重复追加；
// finish 响应带整文件 SHA-256 供客户端核对确认。
func TestDeviceMediaChunkRetryFirstChunkResume(t *testing.T) {
	resetRelayGlobals(t)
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
		ID: "d1", TenantID: "t1", Name: "客厅",
		PubKeyB64: base64.StdEncoding.EncodeToString(pub),
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	mediaStore, err := media.New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, Media: mediaStore}
	taskID, token, _ := mediaLeases.CreateTask("d1", "rec_stop")
	t.Cleanup(func() { mediaLeases.Complete(taskID) })

	part1 := []byte("first-part-")
	part2 := []byte("second")
	post := func(offset int64, appendMode, finish bool, body []byte) *httptest.ResponseRecorder {
		url := fmt.Sprintf("/api/media/device/chunk?upload=up1&offset=%d&append=%d&finish=%d&name=%s&kind=audio&source=recording-device&ext=wav",
			offset, boolInt(appendMode), boolInt(finish), "重试录音")
		req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		digest := sha256.Sum256(body)
		payload := mediaUploadSigningPayload("d1", taskID, "up1", "rec_stop", offset, appendMode, finish, digest[:])
		req.Header.Set("X-BB-Device", "d1")
		req.Header.Set("X-BB-Sig", base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload)))
		req.Header.Set("X-BB-Lease", token)
		req.Header.Set("X-BB-Action", "rec_stop")
		rec := httptest.NewRecorder()
		s.handleDeviceMediaChunk(rec, req)
		return rec
	}

	if rec := post(0, false, false, part1); rec.Code != http.StatusOK {
		t.Fatalf("首片 code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 响应丢失整轮重试首片：409 回已接收字节，不重复追加。
	rec := post(0, false, false, part1)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重试首片应 409: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var conflict struct {
		Received int64 `json:"received"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil || conflict.Received != int64(len(part1)) {
		t.Fatalf("409 应回 received=%d: body=%s err=%v", len(part1), rec.Body.String(), err)
	}
	rec = post(int64(len(part1)), true, true, part2)
	if rec.Code != http.StatusOK {
		t.Fatalf("续传 finish code=%d body=%s", rec.Code, rec.Body.String())
	}
	var done struct {
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &done); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(append(append([]byte{}, part1...), part2...))
	if done.Size != int64(len(part1)+len(part2)) || done.SHA256 != hex.EncodeToString(want[:]) {
		t.Fatalf("finish 确认不一致: %+v want size=%d sha=%s", done, len(part1)+len(part2), hex.EncodeToString(want[:]))
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
