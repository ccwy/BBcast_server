package recording

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"bbcast/server/internal/media"
	"bbcast/server/internal/store"
	"bbcast/server/internal/transcode"
)

func TestManagerWritesWAVAndSavesMedia(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mstore, err := media.New(filepath.Join(dataDir, "media"), st.DB())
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
	pcm := bytes.Repeat([]byte{0x01, 0x00}, 4410) // 0.1s
	for i := 0; i < 3; i++ {
		mgr.WriteAudio("dev1", "t1", pcm, 44100)
	}
	item, existed, err := mgr.Stop("t1", "dev1")
	if err != nil || !existed {
		t.Fatalf("stop existed=%v err=%v", existed, err)
	}
	if item.Kind != "audio" || item.Source != "recording-server" || item.Size <= 0 {
		t.Fatalf("unexpected item: %+v", item)
	}
	// 录音必须落在 media/recordings/server/ 分类目录。
	full := filepath.Join(dataDir, "media", "recordings", "server", item.ID+"."+item.Ext)
	b, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("录音未写入分类目录: %v", err)
	}
	if transcode.Available() {
		if item.Ext != "mp3" {
			t.Fatalf("期望 MP3，实际 %s", item.Ext)
		}
		if len(b) < 4 || (string(b[:3]) != "ID3" && !(b[0] == 0xff && b[1]&0xe0 == 0xe0)) {
			t.Fatalf("不是 MP3: %x", b[:4])
		}
	} else if string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		t.Fatalf("ffmpeg 不可用时应回退 WAV，实际: %q", b[:12])
	}
	if !transcode.Available() && !bytes.Equal(b[44:], append(append([]byte{}, pcm...), append(pcm, pcm...)...)) {
		t.Fatal("pcm payload mismatch")
	}
}
