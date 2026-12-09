package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Store struct {
	mu         sync.RWMutex
	auditMu    sync.Mutex
	dir        string
	auditPath  string
	users      []User
	devices    []Device
	codes      []EnrollCode
	artifacts  []Artifact
	pushes     []PushRecord
	serverKeys []ServerKey
	locations  map[string]Location
}

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))
	}
	return hex.EncodeToString(b[:])
}

func Load(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, auditPath: filepath.Join(dir, "audit.jsonl")}
	s.locations = make(map[string]Location)
	_ = s.loadJSON("users.json", &s.users)
	_ = s.loadJSON("devices.json", &s.devices)
	_ = s.loadJSON("enrollcodes.json", &s.codes)
	_ = s.loadJSON("artifacts.json", &s.artifacts)
	_ = s.loadJSON("pushes.json", &s.pushes)
	_ = s.loadJSON("serverkeys.json", &s.serverKeys)
	return s, nil
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) loadJSON(name string, v any) error {
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (s *Store) save(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, name+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, name))
}

func (s *Store) Audit(event string, fields map[string]any) {
	rec := map[string]any{"ts": time.Now().UTC().Format(time.RFC3339), "event": event}
	for k, v := range fields {
		rec[k] = v
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	f, err := os.OpenFile(s.auditPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(b, '\n'))
}

func (s *Store) UserCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.users)
}

func (s *Store) CreateUser(u User) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users = append(s.users, u)
	return s.save("users.json", s.users)
}

func (s *Store) UserByUsername(name string) (User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.users {
		if u.Username == name {
			return u, true
		}
	}
	return User{}, false
}

func (s *Store) UserByID(id string) (User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.users {
		if u.ID == id {
			return u, true
		}
	}
	return User{}, false
}

func (s *Store) CreateDevice(d Device) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices = append(s.devices, d)
	return s.save("devices.json", s.devices)
}

func (s *Store) DeviceByID(id string) (Device, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, d := range s.devices {
		if d.ID == id {
			return d, true
		}
	}
	return Device{}, false
}

func (s *Store) DevicesByTenant(tenant string) []Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Device, 0)
	for _, d := range s.devices {
		if d.TenantID == tenant {
			out = append(out, d)
		}
	}
	return out
}

func (s *Store) SetDeviceOnline(id string, online bool, lastSeen time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.devices {
		if s.devices[i].ID == id {
			s.devices[i].Online = online
			s.devices[i].LastSeen = lastSeen
			return s.save("devices.json", s.devices)
		}
	}
	return nil
}

func (s *Store) SetDeviceLastSeen(id string, lastSeen time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.devices {
		if s.devices[i].ID == id {
			s.devices[i].LastSeen = lastSeen
			return s.save("devices.json", s.devices)
		}
	}
	return nil
}

func (s *Store) DeviceByPubKey(tenant, pub string) (Device, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, d := range s.devices {
		if d.TenantID == tenant && d.PubKeyB64 == pub {
			return d, true
		}
	}
	return Device{}, false
}

func (s *Store) UpdateDevice(id string, fn func(*Device)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.devices {
		if s.devices[i].ID == id {
			fn(&s.devices[i])
			return s.save("devices.json", s.devices)
		}
	}
	return nil
}

// DeleteDevice 从存储中彻底移除一台设备。
func (s *Store) DeleteDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.devices {
		if s.devices[i].ID == id {
			s.devices = append(s.devices[:i], s.devices[i+1:]...)
			return s.save("devices.json", s.devices)
		}
	}
	return nil
}

func (s *Store) CreateEnrollCode(c EnrollCode) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codes = append(s.codes, c)
	return s.save("enrollcodes.json", s.codes)
}

func (s *Store) EnrollCodeByHash(hash string) (EnrollCode, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.codes {
		if c.CodeHash == hash {
			return c, true
		}
	}
	return EnrollCode{}, false
}

func (s *Store) MarkEnrollCodeUsed(hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.codes {
		if s.codes[i].CodeHash == hash {
			s.codes[i].Used = true
			return s.save("enrollcodes.json", s.codes)
		}
	}
	return nil
}

func (s *Store) CreateArtifact(a Artifact) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.artifacts = append(s.artifacts, a)
	return s.save("artifacts.json", s.artifacts)
}

func (s *Store) ArtifactByID(id string) (Artifact, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.artifacts {
		if a.ID == id {
			return a, true
		}
	}
	return Artifact{}, false
}

func (s *Store) CreatePush(p PushRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushes = append(s.pushes, p)
	return s.save("pushes.json", s.pushes)
}

func (s *Store) PushByID(id string) (PushRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.pushes {
		if p.ID == id {
			return p, true
		}
	}
	return PushRecord{}, false
}

func (s *Store) PushesByTenant(tenant string) []PushRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PushRecord, 0)
	for _, p := range s.pushes {
		if p.TenantID == tenant {
			out = append(out, p)
		}
	}
	return out
}

func (s *Store) PushesByDevice(deviceID string) []PushRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PushRecord, 0)
	for _, p := range s.pushes {
		if p.DeviceID == deviceID {
			out = append(out, p)
		}
	}
	return out
}

// ClearFinishedPushes 清除某租户已结束（成功/失败/取消）以及超时未响应的推送记录。
func (s *Store) ClearFinishedPushes(tenant string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]PushRecord, 0, len(s.pushes))
	removed := 0
	for _, p := range s.pushes {
		if p.TenantID == tenant {
			stale := (p.Status == PushQueued || p.Status == PushUploaded) && time.Since(p.CreatedAt) > 10*time.Minute
			if p.Status == PushInstalled || p.Status == PushFailed || p.Status == PushCanceled || stale {
				removed++
				continue
			}
		}
		kept = append(kept, p)
	}
	if removed > 0 {
		s.pushes = kept
		_ = s.save("pushes.json", s.pushes)
	}
	return removed
}

func (s *Store) DeletePush(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.pushes {
		if s.pushes[i].ID == id {
			s.pushes = append(s.pushes[:i], s.pushes[i+1:]...)
			return s.save("pushes.json", s.pushes)
		}
	}
	return nil
}

func (s *Store) UpdatePush(id string, fn func(*PushRecord)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.pushes {
		if s.pushes[i].ID == id {
			fn(&s.pushes[i])
			return s.save("pushes.json", s.pushes)
		}
	}
	return nil
}

func (s *Store) SetLocation(loc Location) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locations == nil {
		s.locations = make(map[string]Location)
	}
	s.locations[loc.DeviceID] = loc
}

func (s *Store) LocationByDevice(deviceID string) (Location, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	loc, ok := s.locations[deviceID]
	return loc, ok
}

func (s *Store) LocationsByTenant(tenantID string) []Location {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Location, 0)
	for _, loc := range s.locations {
		if loc.TenantID == tenantID {
			out = append(out, loc)
		}
	}
	return out
}
