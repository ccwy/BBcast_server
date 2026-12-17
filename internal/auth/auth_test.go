package auth

import (
	"testing"
	"time"
)

func TestDeviceSelection(t *testing.T) {
	m := NewManager(time.Hour)
	s, err := m.Create("u1", "t1", "owner")
	if err != nil {
		t.Fatal(err)
	}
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

func TestVerifyPasswordRejectsEmptyHash(t *testing.T) {
	if VerifyPassword("anything", "", "") {
		t.Fatal("空盐/空哈希不得验证通过")
	}
	salt, hash, err := HashPassword("correct-password")
	if err != nil {
		t.Fatal(err)
	}
	if VerifyPassword("correct-password", salt, "") || VerifyPassword("correct-password", "", hash) {
		t.Fatal("空盐或空哈希不得验证通过")
	}
	if !VerifyPassword("correct-password", salt, hash) || VerifyPassword("wrong-password", salt, hash) {
		t.Fatal("正常密码校验结果错误")
	}
	if _, _, err := HashPassword(""); err == nil {
		t.Fatal("空密码应被拒绝")
	}
}

// 过期会话在下次登录时被清扫，不靠 token 再被 Get 懒删。
func TestCreateSweepsExpiredSessions(t *testing.T) {
	m := NewManager(time.Hour)
	old, err := m.Create("u1", "t1", "owner")
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.sessions[old.Token].ExpiresAt = time.Now().Add(-time.Minute)
	m.mu.Unlock()
	if _, err := m.Create("u1", "t1", "owner"); err != nil {
		t.Fatal(err)
	}
	m.mu.RLock()
	_, left := m.sessions[old.Token]
	n := len(m.sessions)
	m.mu.RUnlock()
	if left || n != 1 {
		t.Fatalf("过期会话应被清扫，left=%v total=%d", left, n)
	}
}
