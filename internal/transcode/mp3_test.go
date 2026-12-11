package transcode

import (
	"os"
	"path/filepath"
	"testing"
)

func TestToMP3(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg 不可用")
	}
	src := filepath.Join(t.TempDir(), "in.wav")
	if err := os.WriteFile(src, []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x44\xac\x00\x00\x88X\x01\x00\x02\x00\x10\x00data\x00\x00\x00\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 空 WAV 没有音频帧，ffmpeg 可能拒绝；用带 0.2s 静音的 WAV 更可靠。
	pcm := make([]byte, 44100*2/5)
	h := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x44\xac\x00\x00\x88X\x01\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	put32 := func(b []byte, off int, v uint32) {
		b[off] = byte(v)
		b[off+1] = byte(v >> 8)
		b[off+2] = byte(v >> 16)
		b[off+3] = byte(v >> 24)
	}
	put32(h, 4, uint32(36+len(pcm)))
	put32(h, 40, uint32(len(pcm)))
	if err := os.WriteFile(src, append(h, pcm...), 0o600); err != nil {
		t.Fatal(err)
	}
	dst, err := ToMP3(src)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dst)
	b, err := os.ReadFile(dst)
	if err != nil || len(b) < 4 {
		t.Fatalf("read mp3: %v", err)
	}
	if string(b[:3]) != "ID3" && !(b[0] == 0xff && b[1]&0xe0 == 0xe0) {
		t.Fatalf("not an mp3: %x", b[:4])
	}
}
