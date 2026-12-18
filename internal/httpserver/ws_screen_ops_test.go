package httpserver

import "testing"

// 浏览器 WS 屏幕指令白名单必须含 keyframe：晚加入/解码出错/重同步
// 靠它催设备出 IDR，漏掉时请求被静默丢弃、慢链路持续黑屏。
func TestWsScreenOpsIncludesKeyframe(t *testing.T) {
	if !wsScreenOps["keyframe"] {
		t.Fatal("wsScreenOps 应包含 keyframe")
	}
}
