package httpserver

import (
	"os"
	"path/filepath"
	"testing"

	"bbcast/server/internal/transcode"
)

func TestSaveAudioMediaTranscodesDeviceWAV(t *testing.T) {
	if !transcode.Available() {
		t.Skip("ffmpeg 不可用")
	}
	src := filepath.Join(t.TempDir(), "in.wav")
	h := make([]byte, 44+4410*2)
	copy(h, "RIFF")
	copy(h[8:], "WAVE")
	copy(h[12:], "fmt ")
	copy(h[36:], "data")
	// 0.1 秒静音，WAV 头字段用最小合法值即可让 ffmpeg 识别。
	putLE32(h[4:], uint32(len(h)-8))
	putLE32(h[16:], 16)
	putLE16(h[20:], 1)
	putLE16(h[22:], 1)
	putLE32(h[24:], 44100)
	putLE32(h[28:], 44100*2)
	putLE16(h[32:], 2)
	putLE16(h[34:], 16)
	putLE32(h[40:], uint32(len(h)-44))
	if err := os.WriteFile(src, h, 0o600); err != nil {
		t.Fatal(err)
	}
	got, ext := saveAudioMedia("audio", "recording-device", "wav", src)
	defer func() {
		if got != src {
			_ = os.Remove(got)
		}
	}()
	if ext != "mp3" {
		t.Fatalf("期望 mp3，实际 %s", ext)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("转码文件不存在: %v", err)
	}
}

func putLE16(b []byte, v uint16) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
}

func putLE32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}
