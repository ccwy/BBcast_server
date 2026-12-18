package hub

import "testing"

// 编码配置缓存供晚加入/丢帧浏览器补发：未收到过返回 nil，
// 收到后原样返回且不受调用方后续改动影响。
func TestScreenConfigCache(t *testing.T) {
	d := NewDeviceConn("d", "t", "", nil)
	if cfg := d.ScreenConfig(); cfg != nil {
		t.Fatalf("未收到 config 应返回 nil，实际 %q", cfg)
	}
	msg := []byte(`{"type":"screen_config","data":{"codec":"avc1.42E01F"}}`)
	d.SetScreenConfig(msg)
	msg[0] = 'x'
	if got := string(d.ScreenConfig()); got != `{"type":"screen_config","data":{"codec":"avc1.42E01F"}}` {
		t.Fatalf("缓存 config 应原样返回，实际 %q", got)
	}
	d.SetScreenConfig([]byte(`{"type":"screen_config","data":{"codec":"avc1.640028"}}`))
	if got := string(d.ScreenConfig()); got != `{"type":"screen_config","data":{"codec":"avc1.640028"}}` {
		t.Fatalf("新 config 应覆盖旧缓存，实际 %q", got)
	}
}
