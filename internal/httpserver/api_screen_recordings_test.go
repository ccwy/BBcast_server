package httpserver

import "testing"

// 录屏停止上传租约预期：MP4 只收 video/mp4、GIF 只收 photo/gif，来源锁定。
func TestScreenRecordingLeaseExpectation(t *testing.T) {
	kinds, source, exts := mediaExpectation("screen_record_stop", map[string]any{"format": "mp4"})
	if source != "screen-recording" || len(kinds) != 1 || kinds[0] != "video" ||
		len(exts) != 1 || exts[0] != "mp4" {
		t.Fatalf("mp4 expectation = %v %q %v", kinds, source, exts)
	}
	kinds, source, exts = mediaExpectation("screen_record_stop", map[string]any{"format": "gif"})
	if source != "screen-recording" || len(kinds) != 1 || kinds[0] != "photo" ||
		len(exts) != 1 || exts[0] != "gif" {
		t.Fatalf("gif expectation = %v %q %v", kinds, source, exts)
	}
	if !mediaUploadOps["screen_record_stop"] {
		t.Fatal("screen_record_stop 未登记媒体上传租约")
	}
}
