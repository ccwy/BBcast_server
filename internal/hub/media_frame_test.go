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
