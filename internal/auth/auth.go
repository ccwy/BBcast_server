package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// MinPasswordLen 新密码最少长度（初始化/改密/预置管理员统一）。
const MinPasswordLen = 1

const (
	iterations = 120000
	keyLen     = 32
)

func PBKDF2(password, salt []byte, iter, length int) []byte {
	hLen := sha256.Size
	blocks := (length + hLen - 1) / hLen
	out := make([]byte, 0, blocks*hLen)
	for block := 1; block <= blocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		var idx [4]byte
		binary.BigEndian.PutUint32(idx[:], uint32(block))
		mac.Write(idx[:])
		u := mac.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:length]
}

func HashPassword(password string) (saltB64, hashB64 string, err error) {
	if len(password) < MinPasswordLen {
		return "", "", errors.New("密码不能为空")
	}
	salt := make([]byte, 16)
	if _, err = rand.Read(salt); err != nil {
		return "", "", err
	}
	sum := PBKDF2([]byte(password), salt, iterations, keyLen)
	return base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(sum), nil
}

func VerifyPassword(password, saltB64, hashB64 string) bool {
	// 空盐/空哈希绝不能通过：空哈希时 PBKDF2 输出长度为 0，
	// hmac.Equal(空,空) 为 true，任意密码都会被判正确。
	if saltB64 == "" || hashB64 == "" {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(hashB64)
	if err != nil || len(want) != keyLen {
		return false
	}
	got := PBKDF2([]byte(password), salt, iterations, len(want))
	return hmac.Equal(got, want)
}

// RandomToken 生成会话令牌。随机源失败必须报错，绝不降级为时间等可预测值。
func RandomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type Session struct {
	Token     string
	UserID    string
	TenantID  string
	Role      string
	DeviceID  string
	ExpiresAt time.Time
}

type Manager struct {
	mu       sync.RWMutex
	sessions map[string]*Session
	ttl      time.Duration
}

func NewManager(ttl time.Duration) *Manager {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Manager{sessions: make(map[string]*Session), ttl: ttl}
}

func (m *Manager) Create(userID, tenantID, role string) (*Session, error) {
	token, err := RandomToken()
	if err != nil {
		return nil, err
	}
	s := &Session{
		Token:     token,
		UserID:    userID,
		TenantID:  tenantID,
		Role:      role,
		ExpiresAt: time.Now().Add(m.ttl),
	}
	now := time.Now()
	m.mu.Lock()
	// 顺手清过期会话：关浏览器不登出的会话 token 不会再被 Get，
	// 只靠 Get 懒删会永久留在表里。每次登录扫一遍，表大小
	// 恒定在 TTL 窗口内的登录数，不另起清理协程。
	for token, old := range m.sessions {
		if now.After(old.ExpiresAt) {
			delete(m.sessions, token)
		}
	}
	m.sessions[s.Token] = s
	m.mu.Unlock()
	return s, nil
}

func (m *Manager) Get(token string) *Session {
	if token == "" {
		return nil
	}
	m.mu.RLock()
	s, ok := m.sessions[token]
	m.mu.RUnlock()
	if !ok {
		return nil
	}
	if time.Now().After(s.ExpiresAt) {
		m.mu.Lock()
		delete(m.sessions, token)
		m.mu.Unlock()
		return nil
	}
	return s
}

func (m *Manager) Delete(token string) {
	m.mu.Lock()
	delete(m.sessions, token)
	m.mu.Unlock()
}

// DeleteByUser 撤销该用户的其它会话，保留当前会话，改密码后无需立刻重新登录。
func (m *Manager) DeleteByUser(userID, exceptToken string) {
	m.mu.Lock()
	for token, s := range m.sessions {
		if s.UserID == userID && token != exceptToken {
			delete(m.sessions, token)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) SetDevice(token, deviceID string) {
	m.mu.Lock()
	if s, ok := m.sessions[token]; ok {
		s.DeviceID = deviceID
	}
	m.mu.Unlock()
}

// Device 返回会话显式选中的设备；没有选过时为空，由调用方决定回退策略。
func (m *Manager) Device(token string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.sessions[token]; ok {
		return s.DeviceID
	}
	return ""
}

func HashEnrollCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// GenerateEnrollCode 生成一次性入网码。随机源失败必须报错，绝不降级为固定码。
func GenerateEnrollCode() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, len(b))
	for i, v := range b {
		out[i] = codeAlphabet[int(v)%len(codeAlphabet)]
	}
	return string(out), nil
}
