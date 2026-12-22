package hub

import (
	"context"
	"testing"
	"time"
)

// 队列满（慢读/假死设备）时 SendTimeout 到期返回 ErrTimeout，不无限阻塞
// 持 cfg 锁/renameMu 的调用方；队列有空位时正常入队。
func TestSendTimeoutQueueFull(t *testing.T) {
	d := NewDeviceConn("dev-1", "t1", "127.0.0.1", nil)
	if err := d.SendTimeout(map[string]any{"t": "cfg"}, time.Second); err != nil {
		t.Fatalf("队列有空位应入队成功: %v", err)
	}
	for len(d.send) < cap(d.send) {
		d.send <- outMsg{data: []byte("{}")}
	}
	start := time.Now()
	err := d.SendTimeout(map[string]any{"t": "cfg"}, 50*time.Millisecond)
	if err != ErrTimeout {
		t.Fatalf("队列满应 ErrTimeout，实际 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时入队阻塞过久: %v", elapsed)
	}
}

// Request 等待响应期间连接断开：快速 ErrOffline，不挂满超时
// （录屏 stop 中途断线靠此及时清会话）。
func TestRequestFailsFastOnDisconnect(t *testing.T) {
	h := New()
	d := NewDeviceConn("dev-1", "t1", "127.0.0.1", nil)
	h.Register(d)
	done := make(chan error, 1)
	go func() {
		_, err := h.Request(context.Background(), "dev-1", "screen_record_stop",
			map[string]any{}, time.Minute)
		done <- err
	}()
	// 等请求入队后再断开，确保走等待响应路径。
	deadline := time.Now().Add(2 * time.Second)
	for len(d.send) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	d.Close()
	select {
	case err := <-done:
		if err != ErrOffline {
			t.Fatalf("断线应 ErrOffline，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("断线后 Request 未快速失败")
	}
}
