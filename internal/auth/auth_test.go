package auth

import (
	"testing"
	"time"
)

func TestDeviceSelection(t *testing.T) {
	m := NewManager(time.Hour)
	s := m.Create("u1", "t1", "owner")
	if got := m.Device(s.Token); got != "" {
		t.Fatalf("新会话不应有设备选择，实际 %q", got)
	}
	m.SetDevice(s.Token, "dev-a")
	if got := m.Device(s.Token); got != "dev-a" {
		t.Fatalf("设备选择未保存，实际 %q", got)
	}
	if got := m.Device("bad-token"); got != "" {
		t.Fatalf("未知 token 应返回空，实际 %q", got)
	}
}
