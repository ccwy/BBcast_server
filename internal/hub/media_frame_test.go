package hub

import (
	"encoding/binary"
	"testing"
)

func TestParseMediaFrame(t *testing.T) {
	audio := BuildAudioFrame(44100, []byte{1, 2, 3, 4})
	f, ok := ParseMediaFrame(audio)
	if !ok {
		t.Fatal("audio frame rejected")
	}
	if f.Kind != MediaKindAudio || f.SampleRate != 44100 || len(f.Payload) != 4 {
		t.Fatalf("unexpected audio frame: %+v", f)
	}
	if binary.LittleEndian.Uint32(audio[2:6]) != 44100 {
		t.Fatal("sample rate is not little endian")
	}

	// AAC 裸帧奇数长度合法，flags bit0 标识。
	aac := BuildAudioFrame(44100, []byte{1, 2, 3})
	aac[1] = AudioFlagAAC
	f, ok = ParseMediaFrame(aac)
	if !ok || f.Flags&AudioFlagAAC == 0 || len(f.Payload) != 3 {
		t.Fatalf("unexpected aac frame: %+v ok=%v", f, ok)
	}

	cam := BuildCameraFrame([]byte{0xff, 0xd8, 0xff})
	f, ok = ParseMediaFrame(cam)
	if !ok || f.Kind != MediaKindCamera || len(f.Payload) != 3 {
		t.Fatalf("unexpected camera frame: %+v ok=%v", f, ok)
	}

	video := []byte{MediaKindVideo, 1, 0, 0, 1}
	f, ok = ParseMediaFrame(video)
	if !ok || f.Kind != MediaKindVideo || f.Flags != 1 || len(f.Payload) != 3 {
		t.Fatalf("unexpected video frame: %+v ok=%v", f, ok)
	}
}

func TestParseMediaFrameRejectsInvalid(t *testing.T) {
	cases := [][]byte{
		nil,
		{MediaKindVideo},
		{MediaKindAudio, 0, 0, 0},
		{MediaKindAudio, 0, 0x44, 0xac, 0, 0, 1}, // 奇数 PCM 长度
		{MediaKindAudio, 0, 0, 0, 0, 0},          // 0 采样率
		{MediaKindAudio, 0, 0xff, 0xff, 0, 0, 1, 2}, // 采样率越界
		{99, 0, 1, 2},        // 未知类型
		{MediaKindCamera, 0}, // 空相机帧
		{MediaKindAudio, 2, 0x44, 0xac, 0, 0, 1, 2}, // 未知音频 flags
	}
	for _, c := range cases {
		if _, ok := ParseMediaFrame(c); ok {
			t.Fatalf("expected reject: %v", c)
		}
	}
}

// 服务端录屏 kind=5 协议：24 字节头字段小端往返，非法帧拒绝，
// 且不进浏览器媒体解析（ParseMediaFrame 拒绝）。
func TestParseScreenRecordFrame(t *testing.T) {
	raw := BuildScreenRecordFrame(ScreenRecordFrame{
		Track: ScreenRecordTrackH264, Flags: ScreenRecordFlagKey,
		Channels: 2, PtsUs: 1234567, Width: 1080, Height: 2400,
		SampleRate: 44100, DurationUs: 33333, Payload: []byte{0, 0, 0, 1, 0x65},
	})
	if len(raw) != ScreenRecordHeaderBytes+5 || raw[0] != 5 || raw[1] != 1 ||
		raw[2] != 1 || raw[3] != 2 {
		t.Fatalf("header bytes wrong: %v", raw[:ScreenRecordHeaderBytes])
	}
	if binary.LittleEndian.Uint64(raw[4:12]) != 1234567 ||
		binary.LittleEndian.Uint16(raw[12:14]) != 1080 ||
		binary.LittleEndian.Uint16(raw[14:16]) != 2400 ||
		binary.LittleEndian.Uint32(raw[16:20]) != 44100 ||
		binary.LittleEndian.Uint32(raw[20:24]) != 33333 {
		t.Fatalf("header fields not little endian: %v", raw[:ScreenRecordHeaderBytes])
	}
	f, ok := ParseScreenRecordFrame(raw)
	if !ok || f.Track != ScreenRecordTrackH264 || !f.Key() || f.Config() ||
		f.Channels != 2 || f.PtsUs != 1234567 || f.Width != 1080 || f.Height != 2400 ||
		f.SampleRate != 44100 || f.DurationUs != 33333 || len(f.Payload) != 5 {
		t.Fatalf("unexpected frame: %+v ok=%v", f, ok)
	}
	if _, ok := ParseMediaFrame(raw); ok {
		t.Fatal("kind=5 不应进浏览器媒体分发解析")
	}
	bad := [][]byte{
		raw[:ScreenRecordHeaderBytes], // 无 payload
		BuildScreenRecordFrame(ScreenRecordFrame{Track: 9, Payload: []byte{1}}),
		BuildScreenRecordFrame(ScreenRecordFrame{Track: ScreenRecordTrackAAC, Flags: 4, Payload: []byte{1}}),
		BuildScreenRecordFrame(ScreenRecordFrame{Track: ScreenRecordTrackJPEG, Flags: ScreenRecordFlagConfig, Payload: []byte{1}}),
		BuildScreenRecordFrame(ScreenRecordFrame{Track: ScreenRecordTrackH264, PtsUs: -1, Payload: []byte{1}}),
	}
	wrongKind := append([]byte(nil), raw...)
	wrongKind[0] = MediaKindVideo
	bad = append(bad, wrongKind)
	for _, c := range bad {
		if _, ok := ParseScreenRecordFrame(c); ok {
			t.Fatalf("expected reject: %v", c)
		}
	}
}

func TestDeviceTrySendBinaryDoesNotBlock(t *testing.T) {
	d := &DeviceConn{send: make(chan outMsg, 1), closed: make(chan struct{})}
	if !d.TrySendBinary([]byte{1, 2}) {
		t.Fatal("first send should succeed")
	}
	if d.TrySendBinary([]byte{3, 4}) {
		t.Fatal("second send should be dropped instead of blocking")
	}
}

func TestFanoutBinaryFrameDispatchesAudioAndCamera(t *testing.T) {
	h := New()
	b := &Browser{
		TenantID: "t1", DeviceID: "d1",
		send: make(chan outMsg, 4), closed: make(chan struct{}),
	}
	h.AddBrowser(b)

	audio := BuildAudioFrame(44100, []byte{1, 2, 3, 4})
	h.FanoutBinaryFrame("t1", "d1", audio)
	select {
	case msg := <-b.send:
		if !msg.bin || len(msg.data) != len(audio) || msg.video {
			t.Fatalf("unexpected audio dispatch: %+v", msg)
		}
	default:
		t.Fatal("audio frame was not dispatched")
	}

	cam := BuildCameraFrame([]byte{0xff, 0xd8, 0xff})
	h.FanoutBinaryFrame("t1", "d1", cam)
	select {
	case msg := <-b.send:
		if !msg.bin || msg.data[0] != MediaKindCamera || msg.video {
			t.Fatalf("unexpected camera dispatch: %+v", msg)
		}
	default:
		t.Fatal("camera frame was not dispatched")
	}

	// 未知类型必须在入口丢弃，不能占用浏览器队列。
	h.FanoutBinaryFrame("t1", "d1", []byte{99, 0, 1, 2})
	select {
	case msg := <-b.send:
		t.Fatalf("unknown frame should be dropped, got %+v", msg)
	default:
	}
}

func TestUnregisterIfSameKeepsNewConn(t *testing.T) {
	h := New()
	old := &DeviceConn{ID: "d1", closed: make(chan struct{}), send: make(chan outMsg, 1)}
	// conn 为 nil 时 Close 会 panic，用带缓冲的假连接不可行；直接验证注册表语义：
	// 新连接替换旧连接后，旧连接的 UnregisterIfSame 不得注销新连接。
	// 这里手动放入注册表避开 Close 路径。
	newConn := &DeviceConn{ID: "d1", closed: make(chan struct{}), send: make(chan outMsg, 1)}
	h.mu.Lock()
	h.devices["d1"] = newConn
	h.mu.Unlock()
	h.UnregisterIfSame("d1", old)
	if got, ok := h.Get("d1"); !ok || got != newConn {
		t.Fatal("旧连接清理不得注销新连接")
	}
}

func TestAddBrowserEmptyDeviceNotSubscribed(t *testing.T) {
	h := New()
	b := &Browser{TenantID: "t1", DeviceID: "", send: make(chan outMsg, 1), closed: make(chan struct{})}
	h.AddBrowser(b)
	h.FanoutState("t1", "d1", []byte(`{"x":1}`))
	select {
	case msg := <-b.send:
		t.Fatalf("空设备浏览器不应收到推送: %s", msg.data)
	default:
	}
	// 绑定其它设备的浏览器也不应收到
	b2 := &Browser{TenantID: "t1", DeviceID: "d2", send: make(chan outMsg, 1), closed: make(chan struct{})}
	h.AddBrowser(b2)
	h.FanoutState("t1", "d1", []byte(`{"x":1}`))
	select {
	case msg := <-b2.send:
		t.Fatalf("其它设备浏览器不应收到推送: %s", msg.data)
	default:
	}
}
