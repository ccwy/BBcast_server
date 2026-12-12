package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"time"
)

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
	salt := make([]byte, 16)
	if _, err = rand.Read(salt); err != nil {
		return "", "", err
	}
	sum := PBKDF2([]byte(password), salt, iterations, keyLen)
	return base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(sum), nil
}

func VerifyPassword(password, saltB64, hashB64 string) bool {
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(hashB64)
	if err != nil {
		return false
	}
	got := PBKDF2([]byte(password), salt, iterations, len(want))
	return hmac.Equal(got, want)
}

func RandomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))
	}
	return hex.EncodeToString(b)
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

func (m *Manager) Create(userID, tenantID, role string) *Session {
	s := &Session{
		Token:     RandomToken(),
		UserID:    userID,
		TenantID:  tenantID,
		Role:      role,
		ExpiresAt: time.Now().Add(m.ttl),
	}
	m.mu.Lock()
	m.sessions[s.Token] = s
	m.mu.Unlock()
	return s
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

func GenerateEnrollCode() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "BB000000"
	}
	out := make([]byte, len(b))
	for i, v := range b {
		out[i] = codeAlphabet[int(v)%len(codeAlphabet)]
	}
	return string(out)
}
