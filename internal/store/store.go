package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Store 是服务端的数据访问层。
//
// 存储分层（按需求）：
//   - SQLite（持久化，<data>/bbcast.db，随 Docker 卷持久）：users 登录用户、devices 设备指纹(公钥)/登录时间/基础信息、
//     enroll_codes 一次性入网码、settings 控制台配置、pushes 安装记录（按设备，删设备级联删除）。
//   - 内存（不持久化）：artifacts（制品元数据）、locations（设备上报定位）——
//     这些是运行期/展示态数据，设备每次上报即可，重启丢失可接受。
//   - 文件（直接落盘，随卷持久）：制品(APK)本体 artifacts/、媒体文件 media/、公私钥证书 *.crt/*.key、审计 audit.jsonl。
type Store struct {
	db        *sql.DB
	dir       string
	auditMu   sync.Mutex
	auditPath string

	// 运行期内存态（不持久化）
	memMu     sync.RWMutex
	artifacts []Artifact
	locations map[string]Location
}

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))
	}
	return hex.EncodeToString(b[:])
}

// Load 打开（或创建）<dir>/bbcast.db，初始化内存态，返回 Store。
func Load(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	db, err := openDB(dir)
	if err != nil {
		return nil, err
	}
	s := &Store{
		db:        db,
		dir:       dir,
		auditPath: filepath.Join(dir, "audit.jsonl"),
		locations: make(map[string]Location),
	}
	// 进程刚启动没有任何活跃 WS 连接：把所有设备标记为离线（在线状态由 hub 实时维护）。
	_, _ = db.Exec(`UPDATE devices SET online=0`)
	return s, nil
}

func (s *Store) Dir() string { return s.dir }

// ===== 时间与布尔转换（SQLite 用 INTEGER 存 unix 毫秒 / 0-1）=====
func timeToMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano() / int64(time.Millisecond)
}
func msToTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.Unix(0, ms*int64(time.Millisecond))
}
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
func i2b(i int) bool { return i != 0 }

// Audit 审计日志仍按 JSONL 追加到文件（操作流水，随卷持久，便于 tail/排查）。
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

// ================= Users（SQLite）=================
func (s *Store) UserCount() int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n
}

func (s *Store) CreateUser(u User) error {
	_, err := s.db.Exec(
		`INSERT INTO users(id,tenant_id,username,pwd_hash,salt,role,created_at) VALUES(?,?,?,?,?,?,?)`,
		u.ID, u.TenantID, u.Username, u.PwdHash, u.Salt, u.Role, timeToMs(u.CreatedAt))
	return err
}

// ResetUsers 清空所有用户（应急恢复：BBCAST_RESET_USERS=1）。
func (s *Store) ResetUsers() error {
	_, err := s.db.Exec(`DELETE FROM users`)
	return err
}

func (s *Store) UserByUsername(name string) (User, bool) {
	return scanUser(s.db.QueryRow(
		`SELECT id,tenant_id,username,pwd_hash,salt,role,created_at FROM users WHERE username=?`, name))
}

func (s *Store) UserByID(id string) (User, bool) {
	return scanUser(s.db.QueryRow(
		`SELECT id,tenant_id,username,pwd_hash,salt,role,created_at FROM users WHERE id=?`, id))
}

func scanUser(row *sql.Row) (User, bool) {
	var u User
	var ca int64
	if err := row.Scan(&u.ID, &u.TenantID, &u.Username, &u.PwdHash, &u.Salt, &u.Role, &ca); err != nil {
		return User{}, false
	}
	u.CreatedAt = msToTime(ca)
	return u, true
}

// ================= Devices（SQLite）=================
const deviceCols = `id,tenant_id,name,model,sdk,pub_key,online,last_seen,created_at,revoked,diag_off,diag_set,auto_start`

type rowScanner interface{ Scan(dest ...any) error }

func scanDevice(sc rowScanner) (Device, bool) {
	var d Device
	var online, revoked, diagOff, diagSet, autoStart int
	var lastSeen, createdAt int64
	if err := sc.Scan(&d.ID, &d.TenantID, &d.Name, &d.Model, &d.SDK, &d.PubKeyB64,
		&online, &lastSeen, &createdAt, &revoked, &diagOff, &diagSet, &autoStart); err != nil {
		return Device{}, false
	}
	d.DiagOff = diagOff != 0
	d.DiagSet = diagSet != 0
	d.AutoStart = autoStart
	d.Online = i2b(online)
	d.LastSeen = msToTime(lastSeen)
	d.CreatedAt = msToTime(createdAt)
	d.Revoked = i2b(revoked)
	return d, true
}

func (s *Store) CreateDevice(d Device) error {
	_, err := s.db.Exec(
		`INSERT INTO devices(`+deviceCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.TenantID, d.Name, d.Model, d.SDK, d.PubKeyB64,
		b2i(d.Online), timeToMs(d.LastSeen), timeToMs(d.CreatedAt), b2i(d.Revoked), b2i(d.DiagOff), b2i(d.DiagSet), d.AutoStart)
	return err
}

func (s *Store) DeviceByID(id string) (Device, bool) {
	return scanDevice(s.db.QueryRow(`SELECT `+deviceCols+` FROM devices WHERE id=?`, id))
}

func (s *Store) DeviceByPubKey(tenant, pub string) (Device, bool) {
	return scanDevice(s.db.QueryRow(`SELECT `+deviceCols+` FROM devices WHERE tenant_id=? AND pub_key=?`, tenant, pub))
}

func (s *Store) DevicesByTenant(tenant string) []Device {
	rows, err := s.db.Query(`SELECT `+deviceCols+` FROM devices WHERE tenant_id=?`, tenant)
	if err != nil {
		return []Device{}
	}
	defer rows.Close()
	out := make([]Device, 0)
	for rows.Next() {
		if d, ok := scanDevice(rows); ok {
			out = append(out, d)
		}
	}
	return out
}

func (s *Store) SetDeviceOnline(id string, online bool, lastSeen time.Time) error {
	_, err := s.db.Exec(`UPDATE devices SET online=?, last_seen=? WHERE id=?`, b2i(online), timeToMs(lastSeen), id)
	return err
}

func (s *Store) SetDeviceLastSeen(id string, lastSeen time.Time) error {
	_, err := s.db.Exec(`UPDATE devices SET last_seen=? WHERE id=?`, timeToMs(lastSeen), id)
	return err
}

// UpdateDevice 读-改-写：读取设备 -> 调用 fn 修改 -> 全列写回。
func (s *Store) UpdateDevice(id string, fn func(*Device)) error {
	d, ok := s.DeviceByID(id)
	if !ok {
		return nil
	}
	fn(&d)
	_, err := s.db.Exec(
		`UPDATE devices SET tenant_id=?,name=?,model=?,sdk=?,pub_key=?,online=?,last_seen=?,created_at=?,revoked=?,diag_off=?,diag_set=?,auto_start=? WHERE id=?`,
		d.TenantID, d.Name, d.Model, d.SDK, d.PubKeyB64,
		b2i(d.Online), timeToMs(d.LastSeen), timeToMs(d.CreatedAt), b2i(d.Revoked), b2i(d.DiagOff), b2i(d.DiagSet), d.AutoStart, id)
	return err
}

// DeleteDevice 删除设备，并级联删除这台设备的安装记录与内存里的定位，
// 避免设备删掉后安装记录还挂在库里（用户要求：记录属于设备，设备没了记录也没了）。
func (s *Store) DeleteDevice(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM pushes WHERE device_id=?`, id); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM devices WHERE id=?`, id); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.memMu.Lock()
	if s.locations != nil {
		delete(s.locations, id)
	}
	s.memMu.Unlock()
	return nil
}

// ================= EnrollCodes（SQLite）=================
func (s *Store) CreateEnrollCode(c EnrollCode) error {
	_, err := s.db.Exec(
		`INSERT INTO enroll_codes(code_hash,tenant_id,expires_at,used,created_at) VALUES(?,?,?,?,?)`,
		c.CodeHash, c.TenantID, timeToMs(c.ExpiresAt), b2i(c.Used), timeToMs(c.CreatedAt))
	return err
}

func (s *Store) EnrollCodeByHash(hash string) (EnrollCode, bool) {
	var c EnrollCode
	var used int
	var exp, ca int64
	err := s.db.QueryRow(
		`SELECT code_hash,tenant_id,expires_at,used,created_at FROM enroll_codes WHERE code_hash=?`, hash).
		Scan(&c.CodeHash, &c.TenantID, &exp, &used, &ca)
	if err != nil {
		return EnrollCode{}, false
	}
	c.ExpiresAt = msToTime(exp)
	c.Used = i2b(used)
	c.CreatedAt = msToTime(ca)
	return c, true
}

func (s *Store) MarkEnrollCodeUsed(hash string) error {
	_, err := s.db.Exec(`UPDATE enroll_codes SET used=1 WHERE code_hash=?`, hash)
	return err
}

// ================= Artifacts（内存：APK 本体落盘 artifacts/，元数据运行期）=================
func (s *Store) CreateArtifact(a Artifact) error {
	s.memMu.Lock()
	s.artifacts = append(s.artifacts, a)
	s.memMu.Unlock()
	return nil
}

func (s *Store) ArtifactByID(id string) (Artifact, bool) {
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	for _, a := range s.artifacts {
		if a.ID == id {
			return a, true
		}
	}
	return Artifact{}, false
}

// ================= Pushes（SQLite：安装记录按设备落库，删设备级联删除）=================
const pushCols = `id,tenant_id,device_id,artifact_id,name,status,note,silent,created_at`

// scanPush 把一行记录读成 PushRecord（artifact_id/name/note 允许为空）。
func scanPush(sc interface{ Scan(...any) error }) (PushRecord, error) {
	var p PushRecord
	var artifact, name, status, note sql.NullString
	var silent int
	var created int64
	if err := sc.Scan(&p.ID, &p.TenantID, &p.DeviceID, &artifact, &name, &status, &note, &silent, &created); err != nil {
		return PushRecord{}, err
	}
	p.ArtifactID = artifact.String
	p.Name = name.String
	p.Status = status.String
	p.Note = note.String
	p.Silent = silent != 0
	p.CreatedAt = msToTime(created)
	return p, nil
}

func (s *Store) CreatePush(p PushRecord) error {
	_, err := s.db.Exec(
		`INSERT INTO pushes(id,tenant_id,device_id,artifact_id,name,status,note,silent,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		p.ID, p.TenantID, p.DeviceID, p.ArtifactID, p.Name, p.Status, p.Note, b2i(p.Silent), timeToMs(p.CreatedAt))
	return err
}

func (s *Store) PushByID(id string) (PushRecord, bool) {
	row := s.db.QueryRow(`SELECT `+pushCols+` FROM pushes WHERE id=?`, id)
	p, err := scanPush(row)
	if err != nil {
		return PushRecord{}, false
	}
	return p, true
}

func (s *Store) PushesByTenant(tenant string) []PushRecord {
	return s.queryPushes(`SELECT `+pushCols+` FROM pushes WHERE tenant_id=? ORDER BY created_at DESC, id DESC`, tenant)
}

func (s *Store) PushesByDevice(deviceID string) []PushRecord {
	return s.queryPushes(`SELECT `+pushCols+` FROM pushes WHERE device_id=? ORDER BY created_at DESC, id DESC`, deviceID)
}

func (s *Store) queryPushes(q string, args ...any) []PushRecord {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]PushRecord, 0)
	for rows.Next() {
		if p, err := scanPush(rows); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// ClearFinishedPushes 清除某租户已结束（成功/失败/取消）以及超时未响应的推送记录。
func (s *Store) ClearFinishedPushes(tenant string) int {
	staleBefore := timeToMs(time.Now().Add(-10 * time.Minute))
	res, err := s.db.Exec(
		`DELETE FROM pushes WHERE tenant_id=? AND (status IN (?,?,?) OR (status IN (?,?) AND created_at < ?))`,
		tenant, PushInstalled, PushFailed, PushCanceled, PushQueued, PushUploaded, staleBefore)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

func (s *Store) DeletePush(id string) error {
	_, err := s.db.Exec(`DELETE FROM pushes WHERE id=?`, id)
	return err
}

// DeletePushesByDevice 删除某设备的全部安装记录（删设备时也走级联，这里供单独清理用）。
func (s *Store) DeletePushesByDevice(deviceID string) error {
	_, err := s.db.Exec(`DELETE FROM pushes WHERE device_id=?`, deviceID)
	return err
}

func (s *Store) UpdatePush(id string, fn func(*PushRecord)) error {
	p, ok := s.PushByID(id)
	if !ok {
		return nil
	}
	fn(&p)
	_, err := s.db.Exec(
		`UPDATE pushes SET tenant_id=?,device_id=?,artifact_id=?,name=?,status=?,note=?,silent=?,created_at=? WHERE id=?`,
		p.TenantID, p.DeviceID, p.ArtifactID, p.Name, p.Status, p.Note, b2i(p.Silent), timeToMs(p.CreatedAt), id)
	return err
}

// ================= Locations（内存：设备上报展示，不持久化）=================
func (s *Store) SetLocation(loc Location) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	if s.locations == nil {
		s.locations = make(map[string]Location)
	}
	s.locations[loc.DeviceID] = loc
}

func (s *Store) LocationByDevice(deviceID string) (Location, bool) {
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	loc, ok := s.locations[deviceID]
	return loc, ok
}

func (s *Store) LocationsByTenant(tenantID string) []Location {
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	out := make([]Location, 0)
	for _, loc := range s.locations {
		if loc.TenantID == tenantID {
			out = append(out, loc)
		}
	}
	return out
}

// ---------- 控制台配置（settings 表）----------

// GetSetting 读取一个租户维度的配置项。
func (s *Store) GetSetting(tenant, key string) (string, bool) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE tenant_id=? AND key=?`, tenant, key).Scan(&v)
	if err != nil {
		return "", false
	}
	return v, true
}

// Settings 读取某租户的全部配置项。
func (s *Store) Settings(tenant string) map[string]string {
	out := map[string]string{}
	rows, err := s.db.Query(`SELECT key,value FROM settings WHERE tenant_id=?`, tenant)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var v sql.NullString
		if err := rows.Scan(&k, &v); err == nil {
			out[k] = v.String
		}
	}
	return out
}

// SetSetting 写入/覆盖一个配置项。
func (s *Store) SetSetting(tenant, key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO settings(tenant_id,key,value,updated_at) VALUES(?,?,?,?)
		 ON CONFLICT(tenant_id,key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		tenant, key, value, timeToMs(time.Now()))
	return err
}
