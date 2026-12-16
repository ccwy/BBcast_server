package hub

import (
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
