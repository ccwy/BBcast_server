package hub

import (
	"testing"
	"time"
)

// 新浏览器进入已有采集：注册补发按快照->config->缓存关键帧顺序入队，
// 首帧立即到；补发后 delta 参考链不完整继续丢弃，新 IDR 到达才恢复。
func TestAddBrowserWithScreenReplayFirstFrame(t *testing.T) {
	h := New()
	d := NewDeviceConn("d", "t", "", nil)
	h.Register(d)
	cfg := []byte(`{"type":"screen_config","data":{"codec":"avc1.42E01F"}}`)
	d.SetScreenConfig(cfg)
	key := []byte{MediaKindVideo, 1, 0x65, 0x88}
	h.FanoutBinaryFrame("t", "d", key)
	key[2] = 0x00                                                  // 缓存须复制，设备读缓冲复用不得污染补发帧
	h.FanoutBinaryFrame("t", "d", []byte{MediaKindVideo, 0, 0x41}) // delta 不覆盖缓存

	b := NewBrowser("t", "d", nil)
	b.Page = "live"
	h.AddBrowserWithScreenReplay(b, func() ([]byte, bool) {
		if h.BrowserCountPages("t", "d", "live") != 1 {
			t.Fatal("快照组装时新浏览器应已注册，liveBrowsers 计数才含本人")
		}
		return []byte(`{"type":"capture_share","mode":"screen"}`), true
	})
	if got := <-b.send; string(got.data) != `{"type":"capture_share","mode":"screen"}` {
		t.Fatalf("首条应为快照，实际 %q", got.data)
	}
	if got := <-b.send; string(got.data) != string(cfg) {
		t.Fatalf("第二条应为 config，实际 %q", got.data)
	}
	if got := <-b.send; !got.bin || !got.key || len(got.data) != 4 || got.data[2] != 0x65 {
		t.Fatalf("第三条应为缓存关键帧，实际 %+v", got)
	}
	// 补发帧与当前帧之间的 delta 已错过：后续 delta 丢弃等新 IDR。
	h.FanoutBinaryFrame("t", "d", []byte{MediaKindVideo, 0, 0x41})
	if len(b.send) != 0 {
		t.Fatal("补发后断链 delta 应被丢弃")
	}
	h.FanoutBinaryFrame("t", "d", []byte{MediaKindVideo, 1, 0x65, 0x99})
	if got := <-b.send; !got.key || got.data[3] != 0x99 {
		t.Fatalf("新 IDR 应入队恢复播放，实际 %+v", got)
	}
	h.FanoutBinaryFrame("t", "d", []byte{MediaKindVideo, 0, 0x41})
	if got := <-b.send; got.key {
		t.Fatal("新 IDR 之后的 delta 应入队")
	}
}

// config 在关键帧后变化：补发用关键帧到达时的配对 config，不拿新
// 配置解旧帧；缓存过期清掉不补发过期画面。
func TestScreenReplayConfigPairAndExpiry(t *testing.T) {
	h := New()
	d := NewDeviceConn("d", "t", "", nil)
	h.Register(d)
	d.SetScreenConfig([]byte(`{"type":"screen_config","data":{"codec":"avc1.42E01F"}}`))
	h.FanoutBinaryFrame("t", "d", []byte{MediaKindVideo, 1, 0x65})
	d.SetScreenConfig([]byte(`{"type":"screen_config","data":{"codec":"avc1.640028"}}`))

	d.screenMu.Lock()
	cfg, key, ok := d.screenReplayLocked(time.Now())
	d.screenMu.Unlock()
	if !ok || len(key) == 0 || string(cfg) != `{"type":"screen_config","data":{"codec":"avc1.42E01F"}}` {
		t.Fatalf("补发应配对关键帧到达时 config，实际 ok=%v cfg=%q", ok, cfg)
	}

	d.screenMu.Lock()
	d.screenKeyAt = time.Now().Add(-screenReplayMaxAge - time.Second)
	_, _, ok = d.screenReplayLocked(time.Now())
	cleared := d.screenKey == nil
	d.screenMu.Unlock()
	if ok || !cleared {
		t.Fatalf("过期缓存不应补发且应清掉，实际 ok=%v cleared=%v", ok, cleared)
	}
}

// 未采集/shot 模式不补发旧视频帧，只补 config；无缓存同样只补 config。
func TestAddBrowserWithScreenReplayNoReplayOnlyConfig(t *testing.T) {
	h := New()
	d := NewDeviceConn("d", "t", "", nil)
	h.Register(d)
	cfg := []byte(`{"type":"screen_config","data":{"codec":"avc1.42E01F"}}`)
	d.SetScreenConfig(cfg)
	h.FanoutBinaryFrame("t", "d", []byte{MediaKindVideo, 1, 0x65})

	b := NewBrowser("t", "d", nil)
	b.Page = "live"
	h.AddBrowserWithScreenReplay(b, func() ([]byte, bool) {
		return []byte(`{"type":"capture_share","mode":"shot"}`), false
	})
	<-b.send // 快照
	if got := <-b.send; string(got.data) != string(cfg) {
		t.Fatalf("不补发时第二条应为 config，实际 %q", got.data)
	}
	if len(b.send) != 0 {
		t.Fatal("shot 模式不应补发旧关键帧")
	}
}
