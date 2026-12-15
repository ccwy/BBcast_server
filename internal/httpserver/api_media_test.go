package httpserver

import (
	"os"
	"testing"

	"bbcast/server/internal/media"
)

func TestMediaDownloadNameAddsExtension(t *testing.T) {
	cases := []struct {
		item media.Item
		want string
	}{
		{media.Item{ID: "a1", Name: "设备录音", Ext: "wav"}, "设备录音.wav"},
		{media.Item{ID: "a2", Name: "already.WAV", Ext: "wav"}, "already.WAV"},
		{media.Item{ID: "a3", Name: "", Ext: "wav"}, "a3.wav"},
	}
	for _, tc := range cases {
		if got := mediaDownloadName(tc.item); got != tc.want {
			t.Fatalf("mediaDownloadName(%+v) = %q, want %q", tc.item, got, tc.want)
		}
	}
}

func TestUploadSpoolSpillsToTempFile(t *testing.T) {
	sp := newUploadSpool()
	chunk := make([]byte, 8<<20)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	// 9 片共 72MB，超过 64MB 内存阈值后应流式落临时文件，总量不设上限。
	for i := 0; i < 9; i++ {
		if err := sp.appendChunk(chunk); err != nil {
			t.Fatalf("appendChunk: %v", err)
		}
	}
	if sp.path == "" {
		t.Fatal("超过阈值后应落临时文件")
	}
	if sp.size != 72<<20 {
		t.Fatalf("size=%d want %d", sp.size, 72<<20)
	}
	path := sp.path
	rc, err := sp.open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	buf := make([]byte, 256<<10)
	var total int64
	for {
		n, err := rc.Read(buf)
		total += int64(n)
		if err != nil {
			break
		}
	}
	rc.Close()
	if total != sp.size {
		t.Fatalf("read total=%d want %d", total, sp.size)
	}
	if len(sp.shaHex()) != 64 {
		t.Fatalf("shaHex 长度异常: %q", sp.shaHex())
	}
	sp.discard()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("discard 后临时文件应删除, stat err=%v", err)
	}
}
