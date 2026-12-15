package recording

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"bbcast/server/internal/media"
	"bbcast/server/internal/store"
)

func TestManagerWritesWAVAndSavesMedia(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mstore, err := media.New(filepath.Join(dataDir, "media"), filepath.Join(dataDir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(DefaultDir(dataDir), mstore)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start("t1", "dev1", "测试录音"); err != nil {
		t.Fatal(err)
	}
	pcm := bytes.Repeat([]byte{0x01, 0x00}, 4410)
	for i := 0; i < 3; i++ {
		// shell 内录是 48kHz，WAV 头必须写实际采样率而不是写死的 44.1kHz。
		mgr.WriteAudio("dev1", "t1", pcm, 48000)
	}
	item, existed, err := mgr.Stop("t1", "dev1")
	if err != nil || !existed {
		t.Fatalf("stop existed=%v err=%v", existed, err)
	}
	if item.Kind != "audio" || item.Source != "recording-server" || item.Size != int64(44+len(pcm)*3) {
		t.Fatalf("unexpected item: %+v", item)
	}
	_, full, ok := mstore.Get(item.ID)
	if !ok {
		t.Fatal("media item missing")
	}
	if filepath.Base(filepath.Dir(full)) != "recordings" || filepath.Base(filepath.Dir(filepath.Dir(full))) != "dev1" {
		t.Fatalf("recording path = %s, want media/dev1/recordings", full)
	}
	b, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	if string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		t.Fatalf("not a wav: %q", b[:12])
	}
	if got := binary.LittleEndian.Uint32(b[24:28]); got != 48000 {
		t.Fatalf("wav sample rate = %d, want 48000", got)
	}
	if got := binary.LittleEndian.Uint32(b[28:32]); got != 48000*2 {
		t.Fatalf("wav byte rate = %d, want %d", got, 48000*2)
	}
	if !bytes.Equal(b[44:], append(append([]byte{}, pcm...), append(pcm, pcm...)...)) {
		t.Fatal("pcm payload mismatch")
	}
}
