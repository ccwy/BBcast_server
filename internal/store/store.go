package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Store 是服务端的数据访问层。
//
// 存储分层（按需求）：
//   - SQLite（持久化，<data>/bbcast.db，随 Docker 卷持久）：users 登录用户、devices 设备指纹(公钥)/登录时间/基础信息、
//     enroll_codes 一次性入网码、settings 控制台配置、pushes 安装记录（按设备，删设备级联删除）。
//   - 内存（不持久化）：在线推送制品元数据、locations（设备上报定位）——
//     这些是运行期/展示态数据，重启丢失可接受；离线排队制品元数据入 artifacts 表。
//   - 文件（直接落盘，随卷持久）：离线排队制品本体 artifacts/（在线推送内存优先、
//     超阈值走统一临时目录 tmp/）、媒体文件本体 media/、公私钥证书 certs/。
//     媒体索引与审计流水也都在 SQLite 里（media / audit 表），不再生成 media/index.json、audit.jsonl。
type Store struct {
	db  *sql.DB
	dir string

	// 运行期内存态（不持久化）
	memMu     sync.RWMutex
	artifacts []Artifact
	locations map[string]Location
	locating  map[string]locatingState

	// devices 全量内存缓存：设备列表/状态查询每页每轮询都读，走内存；
	// 只有设备数据变化时才写数据库并同步缓存。
	devMu   sync.RWMutex
	devices map[string]Device

	// pushes 推送记录内存缓存：状态帧每帧都要合并推送记录，走内存；
	// 推送状态变化时写库并同步缓存。
	pushMu sync.RWMutex
	pushes map[string]PushRecord
	// pushWriteMu 串行化推送读-改-写（UpdatePush/DeletePush/CreatePush 等），
	// 防取消与设备状态回报并发整行覆盖、删除后缓存复活幽灵记录。
	pushWriteMu sync.Mutex

	// userCount/settings 内存缓存：每页请求都要判断是否已初始化/读配置，走内存。
	metaMu    sync.RWMutex
	userCount int
	settings  map[string]string

	// devWriteMu 串行化设备写路径（入网创建/更新/吊销/上下线），
	// 防止并发读-改-写把已吊销设备“复活”或绕过设备上限。
	devWriteMu sync.Mutex
}

// ErrDeviceLimit 设备数达到上限（入网拒绝新建）。
var ErrDeviceLimit = errors.New("device limit reached")

// ErrDeviceRevoked 该公钥设备已被吊销，禁止重新入网。
var ErrDeviceRevoked = errors.New("device revoked")

// ErrDeviceExists 该公钥设备已入网（未吊销），不能再写入黑名单墓碑。
var ErrDeviceExists = errors.New("device already enrolled")

// ErrPushNotFound 推送记录不存在（已删除/从未创建）：UpdatePush 不再静默成功。
var ErrPushNotFound = errors.New("push not found")

// NewID 生成随机 ID。随机源失败直接 panic：降级为时间等可预测值会让
// 用户/设备/制品 ID 可被猜测，宁可让进程显式失败也不能静默降级。
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// Load 打开（或创建）<dir>/bbcast.db，初始化内存态，返回 Store。
func Load(dir string) (*Store, error) {
	// 数据目录含数据库/证书/媒体，权限收紧为 0700；已存在目录一并收紧（best effort，
	// 卷挂载权限特殊时不因 chmod 失败拒绝启动）。
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	db, err := openDB(dir)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, dir: dir, locations: make(map[string]Location), locating: make(map[string]locatingState), devices: make(map[string]Device), pushes: make(map[string]PushRecord)}
	// 进程刚启动没有任何活跃 WS 连接：把所有设备标记为离线（在线状态由 hub 实时维护）。
	_, _ = db.Exec(`UPDATE devices SET online=0`)
	s.loadDevices()
	s.loadPushes()
	s.loadArtifacts()
	s.loadMeta()
	// 老版本把审计写在 data/audit.jsonl，这里一次性导入数据库并删掉旧文件。
	s.importLegacyAuditLog()
	return s, nil
}

func (s *Store) Dir() string { return s.dir }

// DB 暴露底层连接（媒体库等模块复用同一个 SQLite，不另开文件）。
func (s *Store) DB() *sql.DB { return s.db }

// Close 关闭数据库连接（进程退出/测试清理用）。
func (s *Store) Close() error { return s.db.Close() }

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

// Audit 写一条审计流水到 SQLite 的 audit 表（登录、入网、上下线、推送、开关、删除等）。
// 早期版本追加写 data/audit.jsonl，既和数据库两套持久化，又会在数据目录里多出一个不断增长的文件。
func (s *Store) Audit(event string, fields map[string]any) {
	tenant := ""
	if v, ok := fields["tenantId"].(string); ok {
		tenant = v
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return
	}
	now := time.Now()
	res, err := s.db.Exec(
		`INSERT INTO audit(ts,event,tenant_id,fields,created_at) VALUES(?,?,?,?,?)`,
		now.UTC().Format(time.RFC3339), event, tenant, string(b), timeToMs(now))
	if err != nil {
		log.Printf("[审计] 写入数据库失败 event=%s: %v", event, err)
		return
	}
	// 审计是流水不是关键数据：只保留最近 5000 条，落库不无界增长。
	// 每 100 条清理一次，避免每条都跑 DELETE。
	if id, e := res.LastInsertId(); e == nil && id%100 == 0 {
		_, _ = s.db.Exec(`DELETE FROM audit WHERE id NOT IN
			(SELECT id FROM audit ORDER BY id DESC LIMIT 5000)`)
	}
}

// importLegacyAuditLog 把旧版 data/audit.jsonl 一次性导入 audit 表，成功后删除旧文件。
// 解析不了的行直接跳过（不阻塞启动），文件仍删除——审计是流水，不值得为几行坏数据让服务起不来。
func (s *Store) importLegacyAuditLog() {
	path := filepath.Join(s.dir, "audit.jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("[审计] 旧 audit.jsonl 迁移失败（保留文件）: %v", err)
		return
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		ts, _ := rec["ts"].(string)
		event, _ := rec["event"].(string)
		tenant, _ := rec["tenantId"].(string)
		delete(rec, "ts")
		delete(rec, "event")
		fb, _ := json.Marshal(rec)
		var ms int64
		if t, e := time.Parse(time.RFC3339, ts); e == nil {
			ms = timeToMs(t)
		}
		if _, err := tx.Exec(`INSERT INTO audit(ts,event,tenant_id,fields,created_at) VALUES(?,?,?,?,?)`,
			ts, event, tenant, string(fb), ms); err != nil {
			tx.Rollback()
			log.Printf("[审计] 旧 audit.jsonl 迁移失败（保留文件）: %v", err)
			return
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		log.Printf("[审计] 旧 audit.jsonl 迁移提交失败（保留文件）: %v", err)
		return
	}
	if err := os.Remove(path); err != nil {
		log.Printf("[审计] 已导入 %d 条记录，但删除旧文件失败（下次启动可能重复导入）: %v", n, err)
		return
	}
	log.Printf("[审计] 已把 audit.jsonl 的 %d 条记录导入 SQLite，旧文件已删除；之后审计只写数据库", n)
}

// ================= Users（SQLite）=================
func (s *Store) loadMeta() {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	s.metaMu.Lock()
	s.userCount = n
	s.settings = map[string]string{}
	s.metaMu.Unlock()
	rows, err := s.db.Query(`SELECT tenant_id,key,value FROM settings`)
	if err != nil {
		return
	}
	defer rows.Close()
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	for rows.Next() {
		var tenant, key string
		var v sql.NullString
		// 只载入白名单非空项：历史任意键/空值行不进内存缓存
		// （DB 行保留不动，下次同键写入空值时删）。
		if err := rows.Scan(&tenant, &key, &v); err == nil && ValidSettingKey(key) && v.String != "" {
			s.settings[tenant+"|"+key] = v.String
		}
	}
}

func (s *Store) UserCount() int {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return s.userCount
}

func (s *Store) CreateUser(u User) error {
	_, err := s.db.Exec(
		`INSERT INTO users(id,tenant_id,username,pwd_hash,salt,role,created_at) VALUES(?,?,?,?,?,?,?)`,
		u.ID, u.TenantID, u.Username, u.PwdHash, u.Salt, u.Role, timeToMs(u.CreatedAt))
	if err == nil {
		s.metaMu.Lock()
		s.userCount++
		s.metaMu.Unlock()
	}
	return err
}

// CreateFirstUser 原子地创建第一个用户：仅当 users 表为空时插入。
// 单条 INSERT...WHERE NOT EXISTS 在 SQLite 内原子执行，并发 setup 请求
// 只有一个能成功，其余返回 created=false，杜绝初始化抢占竞态。
func (s *Store) CreateFirstUser(u User) (created bool, err error) {
	res, err := s.db.Exec(
		`INSERT INTO users(id,tenant_id,username,pwd_hash,salt,role,created_at)
		 SELECT ?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM users)`,
		u.ID, u.TenantID, u.Username, u.PwdHash, u.Salt, u.Role, timeToMs(u.CreatedAt))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	s.metaMu.Lock()
	s.userCount = 1
	s.metaMu.Unlock()
	return true, nil
}

// ResetUsers 清空所有用户（应急恢复：BBCAST_RESET_USERS=1）。
func (s *Store) ResetUsers() error {
	_, err := s.db.Exec(`DELETE FROM users`)
	if err == nil {
		s.metaMu.Lock()
		s.userCount = 0
		s.metaMu.Unlock()
	}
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

// UpdateUserCredentials 修改登录名与密码哈希。调用方先校验当前密码和用户名唯一性。
func (s *Store) UpdateUserCredentials(id, username, pwdHash, salt string) error {
	res, err := s.db.Exec(
		`UPDATE users SET username=?,pwd_hash=?,salt=? WHERE id=?`,
		username, pwdHash, salt, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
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
const deviceCols = `id,tenant_id,name,name_desired,name_pending,brand,model,system,arch,sdk,app_ver,pub_key,online,last_seen,created_at,revoked,diag_off,diag_set,auto_start,auto_start_desired,auto_start_pending,server_addr,addr_input_show,addr_input_set,cert_pick_show,cert_pick_set,watchdogs,watchdogs_pending,diag_pending,addr_input_pending,cert_pick_pending,server_addr_pending,pending_times,calc_start,calc_start_desired,calc_start_pending,calc_password,calc_password_desired,calc_password_pending,revoked_source,revoked_at`

// calcTri 计算器开关三态写库：-1（空/默认开启）写 NULL，不回填存量；0/1 原样。
func calcTri(v int) any {
	if v < 0 {
		return nil
	}
	return v
}

// calcPwd 计算器密码写库：空串（空/默认密码）写 NULL，不回填存量。
func calcPwd(v string) any {
	if v == "" {
		return nil
	}
	return v
}

type rowScanner interface{ Scan(dest ...any) error }

func scanDevice(sc rowScanner) (Device, bool) {
	var d Device
	var online, revoked, namePending, diagOff, diagSet, autoStart, autoDesired, autoPending, addrShow, addrSet, certShow, certSet, wdPending, diagPending, addrPending, certPending, srvAddrPending, calcPending, calcPwdPending int
	var calcStart, calcDesired sql.NullInt64
	var calcPassword, calcPasswordDesired sql.NullString
	var lastSeen, createdAt, revokedAt int64
	if err := sc.Scan(&d.ID, &d.TenantID, &d.Name, &d.NameDesired, &namePending, &d.Brand, &d.Model, &d.System, &d.Arch, &d.SDK, &d.AppVer, &d.PubKeyB64,
		&online, &lastSeen, &createdAt, &revoked, &diagOff, &diagSet, &autoStart, &autoDesired, &autoPending, &d.ServerAddr, &addrShow, &addrSet, &certShow, &certSet, &d.Watchdogs, &wdPending, &diagPending, &addrPending, &certPending, &srvAddrPending, &d.PendingTimes, &calcStart, &calcDesired, &calcPending, &calcPassword, &calcPasswordDesired, &calcPwdPending, &d.RevokedSource, &revokedAt); err != nil {
		return Device{}, false
	}
	d.NamePending = namePending != 0
	d.DiagOff = diagOff != 0
	d.DiagSet = diagSet != 0
	d.AutoStart = autoStart
	d.AutoStartDesired = autoDesired != 0
	d.AutoStartPending = autoPending != 0
	d.AddrInputShow = addrShow != 0
	d.AddrInputSet = addrSet != 0
	d.CertPickShow = certShow != 0
	d.CertPickSet = certSet != 0
	d.WatchdogsPending = wdPending != 0
	d.DiagPending = diagPending != 0
	d.AddrInputPending = addrPending != 0
	d.CertPickPending = certPending != 0
	d.ServerAddrPending = srvAddrPending != 0
	// 计算器开关 NULL=默认开启，内存 -1 表示空，不回填
	d.CalcStart, d.CalcStartDesired = -1, -1
	if calcStart.Valid {
		d.CalcStart = int(calcStart.Int64)
	}
	if calcDesired.Valid {
		d.CalcStartDesired = int(calcDesired.Int64)
	}
	d.CalcStartPending = calcPending != 0
	// 计算器密码 NULL=默认密码，内存空串表示空，不回填
	if calcPassword.Valid {
		d.CalcPassword = calcPassword.String
	}
	if calcPasswordDesired.Valid {
		d.CalcPasswordDesired = calcPasswordDesired.String
	}
	d.CalcPasswordPending = calcPwdPending != 0
	d.Online = i2b(online)
	d.LastSeen = msToTime(lastSeen)
	d.CreatedAt = msToTime(createdAt)
	d.Revoked = i2b(revoked)
	d.RevokedAt = msToTime(revokedAt)
	return d, true
}

func (s *Store) loadDevices() {
	rows, err := s.db.Query(`SELECT ` + deviceCols + ` FROM devices`)
	if err != nil {
		return
	}
	defer rows.Close()
	s.devMu.Lock()
	defer s.devMu.Unlock()
	for rows.Next() {
		if d, ok := scanDevice(rows); ok {
			s.devices[d.ID] = d
		}
	}
}

func (s *Store) cacheDevice(d Device) {
	s.devMu.Lock()
	s.devices[d.ID] = d
	s.devMu.Unlock()
}

func (s *Store) CreateDevice(d Device) error {
	s.devWriteMu.Lock()
	defer s.devWriteMu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO devices(`+deviceCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.TenantID, d.Name, d.NameDesired, b2i(d.NamePending), d.Brand, d.Model, d.System, d.Arch, d.SDK, d.AppVer, d.PubKeyB64,
		b2i(d.Online), timeToMs(d.LastSeen), timeToMs(d.CreatedAt), b2i(d.Revoked), b2i(d.DiagOff), b2i(d.DiagSet), d.AutoStart, b2i(d.AutoStartDesired), b2i(d.AutoStartPending), d.ServerAddr, b2i(d.AddrInputShow), b2i(d.AddrInputSet), b2i(d.CertPickShow), b2i(d.CertPickSet), d.Watchdogs, b2i(d.WatchdogsPending), b2i(d.DiagPending), b2i(d.AddrInputPending), b2i(d.CertPickPending), b2i(d.ServerAddrPending), d.PendingTimes, calcTri(d.CalcStart), calcTri(d.CalcStartDesired), b2i(d.CalcStartPending), calcPwd(d.CalcPassword), calcPwd(d.CalcPasswordDesired), b2i(d.CalcPasswordPending), d.RevokedSource, timeToMs(d.RevokedAt))
	if err == nil {
		s.cacheDevice(d)
	}
	return err
}

func (s *Store) DeviceByID(id string) (Device, bool) {
	s.devMu.RLock()
	d, ok := s.devices[id]
	s.devMu.RUnlock()
	return d, ok
}

func (s *Store) DeviceByPubKey(tenant, pub string) (Device, bool) {
	s.devMu.RLock()
	defer s.devMu.RUnlock()
	for _, d := range s.devices {
		if d.TenantID == tenant && d.PubKeyB64 == pub {
			return d, true
		}
	}
	return Device{}, false
}

// DevicesByTenant 按添加时间（CreatedAt）升序返回，同一时刻按 ID 定序。
// 内存 map 遍历顺序随机，不排序则设备管理/服务器地址等各列表每次刷新位置都变。
func (s *Store) DevicesByTenant(tenant string) []Device {
	s.devMu.RLock()
	out := make([]Device, 0, len(s.devices))
	for _, d := range s.devices {
		if d.TenantID == tenant {
			out = append(out, d)
		}
	}
	s.devMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Store) SetDeviceOnline(id string, online bool, lastSeen time.Time) error {
	s.devWriteMu.Lock()
	defer s.devWriteMu.Unlock()
	if d, ok := s.DeviceByID(id); ok && d.Revoked {
		online = false // 已吊销设备不得再标记在线
	}
	_, err := s.db.Exec(`UPDATE devices SET online=?, last_seen=? WHERE id=?`, b2i(online), timeToMs(lastSeen), id)
	if err == nil {
		s.devMu.Lock()
		if d, ok := s.devices[id]; ok {
			d.Online = online
			d.LastSeen = lastSeen
			s.devices[id] = d
		}
		s.devMu.Unlock()
	}
	return err
}

func (s *Store) SetDeviceLastSeen(id string, lastSeen time.Time) error {
	// 只更新内存：last_seen 是展示态，心跳/状态频繁更新不值得每次写库；
	// 上下线时 SetDeviceOnline 会把最新值落库。
	s.devMu.Lock()
	if d, ok := s.devices[id]; ok {
		d.LastSeen = lastSeen
		s.devices[id] = d
	}
	s.devMu.Unlock()
	return nil
}

// pendingKinds 待确认期望 kind（同任务弹窗）与标志/期望签名：
// 标志新置位或期望值被改写（最新指令）时打点，确认清除后删时刻。
func pendingKinds(d Device) map[string]struct {
	on  bool
	sig string
} {
	b := func(v bool) string { return map[bool]string{true: "1", false: "0"}[v] }
	return map[string]struct {
		on  bool
		sig string
	}{
		"name_pending":          {d.NamePending, d.NameDesired},
		"autostart_pending":     {d.AutoStartPending, b(d.AutoStartDesired)},
		"watchdogs_pending":     {d.WatchdogsPending, d.Watchdogs},
		"diag_entry":            {d.DiagPending, b(d.DiagOff)},
		"addr_input":            {d.AddrInputPending, b(d.AddrInputShow)},
		"cert_pick":             {d.CertPickPending, b(d.CertPickShow)},
		"server_addr":           {d.ServerAddrPending, d.ServerAddr},
		"calc_start_pending":    {d.CalcStartPending, b(d.CalcStartDesired == 1)},
		"calc_password_pending": {d.CalcPasswordPending, d.CalcPasswordDesired},
	}
}

func stampPendingTimes(cur, d Device) string {
	times := map[string]int64{}
	_ = json.Unmarshal([]byte(cur.PendingTimes), &times)
	now := time.Now().UnixMilli()
	old, curKinds := pendingKinds(cur), pendingKinds(d)
	for kind, k := range curKinds {
		switch {
		case !k.on:
			delete(times, kind)
		case !old[kind].on || old[kind].sig != k.sig || times[kind] == 0:
			// 存量 pending 无时刻时不补打当前时间冒充产生时刻：仅新置位/改写打点
			if !old[kind].on || old[kind].sig != k.sig {
				times[kind] = now
			}
		}
	}
	if len(times) == 0 {
		return ""
	}
	raw, _ := json.Marshal(times)
	return string(raw)
}

// PendingTime 某类待确认期望的产生时刻（UnixMilli），无记录返回 0。
func (d Device) PendingTime(kind string) int64 {
	times := map[string]int64{}
	_ = json.Unmarshal([]byte(d.PendingTimes), &times)
	return times[kind]
}

// UpdateDevice 读-改-写：读取设备 -> 调用 fn 修改 -> 全列写回。
// 全程持有 devWriteMu 与 DeleteDevice/EnrollDevice 互斥，避免并发更新
// 用旧快照覆盖吊销状态把设备“复活”；身份字段与吊销状态不可被 fn 改动，
// 吊销是单向的：一旦 revoked 永远 revoked。
func (s *Store) UpdateDevice(id string, fn func(*Device)) error {
	s.devWriteMu.Lock()
	defer s.devWriteMu.Unlock()
	return s.updateDeviceLocked(id, fn)
}

func (s *Store) updateDeviceLocked(id string, fn func(*Device)) error {
	d, ok := s.DeviceByID(id)
	if !ok {
		return nil
	}
	cur := d
	fn(&d)
	d.ID, d.TenantID, d.PubKeyB64, d.CreatedAt = cur.ID, cur.TenantID, cur.PubKeyB64, cur.CreatedAt
	d.RevokedSource = cur.RevokedSource
	d.RevokedAt = cur.RevokedAt
	if cur.Revoked {
		d.Revoked = true
		d.Online = false
	}
	d.PendingTimes = stampPendingTimes(cur, d)
	_, err := s.db.Exec(
		`UPDATE devices SET tenant_id=?,name=?,name_desired=?,name_pending=?,brand=?,model=?,system=?,arch=?,sdk=?,app_ver=?,pub_key=?,online=?,last_seen=?,created_at=?,revoked=?,diag_off=?,diag_set=?,auto_start=?,auto_start_desired=?,auto_start_pending=?,server_addr=?,addr_input_show=?,addr_input_set=?,cert_pick_show=?,cert_pick_set=?,watchdogs=?,watchdogs_pending=?,diag_pending=?,addr_input_pending=?,cert_pick_pending=?,server_addr_pending=?,pending_times=?,calc_start=?,calc_start_desired=?,calc_start_pending=?,calc_password=?,calc_password_desired=?,calc_password_pending=?,revoked_source=?,revoked_at=? WHERE id=?`,
		d.TenantID, d.Name, d.NameDesired, b2i(d.NamePending), d.Brand, d.Model, d.System, d.Arch, d.SDK, d.AppVer, d.PubKeyB64,
		b2i(d.Online), timeToMs(d.LastSeen), timeToMs(d.CreatedAt), b2i(d.Revoked), b2i(d.DiagOff), b2i(d.DiagSet), d.AutoStart, b2i(d.AutoStartDesired), b2i(d.AutoStartPending), d.ServerAddr, b2i(d.AddrInputShow), b2i(d.AddrInputSet), b2i(d.CertPickShow), b2i(d.CertPickSet), d.Watchdogs, b2i(d.WatchdogsPending), b2i(d.DiagPending), b2i(d.AddrInputPending), b2i(d.CertPickPending), b2i(d.ServerAddrPending), d.PendingTimes, calcTri(d.CalcStart), calcTri(d.CalcStartDesired), b2i(d.CalcStartPending), calcPwd(d.CalcPassword), calcPwd(d.CalcPasswordDesired), b2i(d.CalcPasswordPending), d.RevokedSource, timeToMs(d.RevokedAt), id)
	if err == nil {
		s.cacheDevice(d)
	}
	return err
}

// EnrollDevice 原子入网：同公钥已存在则复用并刷新基础信息（已吊销返回
// ErrDeviceRevoked）；新建时在同一把锁内检查租户未吊销设备数上限，
// 并发入网无法绕过上限或为同一公钥建出两台设备。
func (s *Store) EnrollDevice(d Device, maxDevices int) (out Device, created bool, err error) {
	s.devWriteMu.Lock()
	defer s.devWriteMu.Unlock()
	if exist, ok := s.DeviceByPubKey(d.TenantID, d.PubKeyB64); ok {
		if exist.Revoked {
			return exist, false, ErrDeviceRevoked
		}
		// 复用不刷新资料/期望值：调用方未验签（见 handleEnroll），
		// 资料与看门狗由真设备验签后的 state 上报补齐。
		return exist, false, nil
	}
	// 新设备配置默认值在此兜底，不靠调用方填：开机自启未知（-1，客户端默认开、
	// 首次 state 上报后落库），期望值开；诊断入口默认隐藏、未显式设置。
	// 若留零值，AutoStart=0 会被握手当「已确认关闭」下发 false 关掉开机自启。
	d.Revoked, d.RevokedSource, d.RevokedAt = false, "", time.Time{}
	d.AutoStart, d.AutoStartDesired, d.AutoStartPending = -1, true, false
	d.DiagOff, d.DiagSet = true, false
	// 计算器启动默认开启：上报/期望都留空（NULL），不物化为开
	d.CalcStart, d.CalcStartDesired, d.CalcStartPending = -1, -1, false
	// 计算器密码默认 123456789：上报/期望都留空（NULL），不物化
	d.CalcPassword, d.CalcPasswordDesired, d.CalcPasswordPending = "", "", false
	if maxDevices > 0 {
		n := 0
		for _, dv := range s.DevicesByTenant(d.TenantID) {
			if !dv.Revoked {
				n++
			}
		}
		if n >= maxDevices {
			return Device{}, false, ErrDeviceLimit
		}
	}
	_, err = s.db.Exec(
		`INSERT INTO devices(`+deviceCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.TenantID, d.Name, d.NameDesired, b2i(d.NamePending), d.Brand, d.Model, d.System, d.Arch, d.SDK, d.AppVer, d.PubKeyB64,
		b2i(d.Online), timeToMs(d.LastSeen), timeToMs(d.CreatedAt), b2i(d.Revoked), b2i(d.DiagOff), b2i(d.DiagSet), d.AutoStart, b2i(d.AutoStartDesired), b2i(d.AutoStartPending), d.ServerAddr, b2i(d.AddrInputShow), b2i(d.AddrInputSet), b2i(d.CertPickShow), b2i(d.CertPickSet), d.Watchdogs, b2i(d.WatchdogsPending), b2i(d.DiagPending), b2i(d.AddrInputPending), b2i(d.CertPickPending), b2i(d.ServerAddrPending), d.PendingTimes, calcTri(d.CalcStart), calcTri(d.CalcStartDesired), b2i(d.CalcStartPending), calcPwd(d.CalcPassword), calcPwd(d.CalcPasswordDesired), b2i(d.CalcPasswordPending), d.RevokedSource, timeToMs(d.RevokedAt))
	if err != nil {
		return Device{}, false, err
	}
	s.cacheDevice(d)
	return d, true, nil
}

// BlacklistDevice 入网审核拒绝拉黑：把待审草稿写成 devices 墓碑行
// （revoked=1），同一把公钥此后入网在 handleEnroll 被永久拒绝，直到
// 管理员在黑名单区解除（RemoveRevokedDevice 删行）。墓碑只保留身份与
// 基础资料供黑名单展示，期望值/待下发配置全部清为未设置；不占未吊销
// 设备上限。同公钥已是墓碑则幂等返回；已入网（未吊销）返回
// ErrDeviceExists，不把正常设备误拉黑（批准/拒绝并发竞态）。
func (s *Store) BlacklistDevice(d Device) (out Device, err error) {
	s.devWriteMu.Lock()
	defer s.devWriteMu.Unlock()
	if exist, ok := s.DeviceByPubKey(d.TenantID, d.PubKeyB64); ok {
		if exist.Revoked {
			return exist, nil
		}
		return exist, ErrDeviceExists
	}
	d.Revoked, d.Online, d.RevokedSource = true, false, RevokedSourceEnrollRejected
	if d.RevokedAt.IsZero() {
		// 调用方把 CreatedAt 设为拒绝时刻；未设则以落库时刻为拉黑时刻。
		d.RevokedAt = d.CreatedAt
		if d.RevokedAt.IsZero() {
			d.RevokedAt = time.Now()
		}
	}
	d.NameDesired, d.NamePending = "", false
	d.DiagOff, d.DiagSet = true, false
	d.AutoStart, d.AutoStartDesired, d.AutoStartPending = -1, false, false
	d.ServerAddr = ""
	d.AddrInputShow, d.AddrInputSet = false, false
	d.CertPickShow, d.CertPickSet = false, false
	d.Watchdogs, d.WatchdogsPending = "", false
	d.DiagPending, d.AddrInputPending, d.CertPickPending, d.ServerAddrPending = false, false, false, false
	d.PendingTimes = ""
	d.CalcStart, d.CalcStartDesired, d.CalcStartPending = -1, -1, false
	d.CalcPassword, d.CalcPasswordDesired, d.CalcPasswordPending = "", "", false
	_, err = s.db.Exec(
		`INSERT INTO devices(`+deviceCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.TenantID, d.Name, d.NameDesired, b2i(d.NamePending), d.Brand, d.Model, d.System, d.Arch, d.SDK, d.AppVer, d.PubKeyB64,
		b2i(d.Online), timeToMs(d.LastSeen), timeToMs(d.CreatedAt), b2i(d.Revoked), b2i(d.DiagOff), b2i(d.DiagSet), d.AutoStart, b2i(d.AutoStartDesired), b2i(d.AutoStartPending), d.ServerAddr, b2i(d.AddrInputShow), b2i(d.AddrInputSet), b2i(d.CertPickShow), b2i(d.CertPickSet), d.Watchdogs, b2i(d.WatchdogsPending), b2i(d.DiagPending), b2i(d.AddrInputPending), b2i(d.CertPickPending), b2i(d.ServerAddrPending), d.PendingTimes, calcTri(d.CalcStart), calcTri(d.CalcStartDesired), b2i(d.CalcStartPending), calcPwd(d.CalcPassword), calcPwd(d.CalcPasswordDesired), b2i(d.CalcPasswordPending), d.RevokedSource, timeToMs(d.RevokedAt))
	if err != nil {
		return Device{}, err
	}
	s.cacheDevice(d)
	return d, nil
}

// RemoveRevokedDevice 解除黑名单：整行删除墓碑（仅限本租户 revoked 行），
// 同事务清理该设备残留的待发记录，内存缓存同步清。删行后同一把公钥
// 下一次入网按新设备走（审核开进待审、关直接入网）。未找到/未吊销/
// 跨租户返回 ok=false，不误删正常设备。
func (s *Store) RemoveRevokedDevice(tenant, id string) (out Device, ok bool, err error) {
	s.devWriteMu.Lock()
	defer s.devWriteMu.Unlock()
	s.pushWriteMu.Lock()
	defer s.pushWriteMu.Unlock()
	d, found := s.DeviceByID(id)
	if !found || d.TenantID != tenant || !d.Revoked {
		return Device{}, false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Device{}, false, err
	}
	for _, q := range []string{
		`DELETE FROM pushes WHERE device_id=?`,
		`DELETE FROM sent_notifications WHERE device_id=?`,
		`DELETE FROM server_addr_changes WHERE device_id=?`,
		`DELETE FROM devices WHERE id=? AND tenant_id=? AND revoked=1`,
	} {
		args := []any{id}
		if strings.Contains(q, "tenant_id") {
			args = append(args, tenant)
		}
		if _, err := tx.Exec(q, args...); err != nil {
			tx.Rollback()
			return Device{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Device{}, false, err
	}
	s.memMu.Lock()
	if s.locations != nil {
		delete(s.locations, id)
	}
	if s.locating != nil {
		delete(s.locating, id)
	}
	s.memMu.Unlock()
	s.devMu.Lock()
	delete(s.devices, id)
	s.devMu.Unlock()
	s.pushMu.Lock()
	for pid, p := range s.pushes {
		if p.DeviceID == id {
			delete(s.pushes, pid)
		}
	}
	s.pushMu.Unlock()
	return d, true, nil
}

// DeleteDevice 删除设备时同步吊销：保留 devices 行作为墓碑并把 revoked 置 1，
// 这样同一把公钥再次入网会被 handleEnroll 拒绝；同时在同一事务内清理该设备
// 全部待发指令与相关记录——推送/升级排队记录、服务器地址修改记录、地址/证书
// 显隐与诊断/开机自启期望值、待下发的服务器地址，录制中的轨迹直接结束
// （历史轨迹保留），并清内存定位与推送缓存。设备离线时这些指令永远下发不了，
// 不随删除清理就会一直挂在墓碑行上。
// 删除的不只是列表项，服务端从此不再接受这把设备公钥。
func (s *Store) DeleteDevice(id string) error {
	s.devWriteMu.Lock()
	defer s.devWriteMu.Unlock()
	// 与 UpdatePush 串行：防删设备清推送缓存后并发回报把记录写回缓存复活
	s.pushWriteMu.Lock()
	defer s.pushWriteMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM pushes WHERE device_id=?`, id); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sent_notifications WHERE device_id=?`, id); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM server_addr_changes WHERE device_id=?`, id); err != nil {
		tx.Rollback()
		return err
	}
	now := time.Now()
	// 录制中的轨迹随删除结束：设备已吊销不会再上报定位，留 RECORDING 会让
	// 服务重启后 Resume 继续给已删设备采样。历史轨迹与采样点保留。
	if _, err := tx.Exec(`UPDATE location_tracks SET status=?, ended_at=? WHERE device_id=? AND status=?`,
		TrackFinished, timeToMs(now), id, TrackRecording); err != nil {
		tx.Rollback()
		return err
	}
	// 期望值/待下发配置全部重置为未设置：诊断入口、开机自启期望、服务器地址、
	// 地址输入框显隐、证书导入显隐。墓碑只保留身份与吊销标记。
	if _, err := tx.Exec(`UPDATE devices SET revoked=1, online=0, revoked_source=CASE WHEN revoked=1 AND revoked_source<>'' THEN revoked_source ELSE 'device_deleted' END,
		revoked_at=CASE WHEN revoked=1 AND revoked_at>0 THEN revoked_at ELSE ? END,
		name_desired='', name_pending=0, diag_off=1, diag_set=0, auto_start=-1, auto_start_desired=0, auto_start_pending=0,
		server_addr='', addr_input_show=0, addr_input_set=0, cert_pick_show=0, cert_pick_set=0, watchdogs='', watchdogs_pending=0, diag_pending=0, addr_input_pending=0, cert_pick_pending=0, server_addr_pending=0, pending_times='', calc_start=NULL, calc_start_desired=NULL, calc_start_pending=0, calc_password=NULL, calc_password_desired=NULL, calc_password_pending=0
		WHERE id=?`, timeToMs(now), id); err != nil {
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
	if s.locating != nil {
		delete(s.locating, id)
	}
	s.memMu.Unlock()
	s.devMu.Lock()
	if d, ok := s.devices[id]; ok {
		if !d.Revoked || d.RevokedSource == "" {
			d.RevokedSource = RevokedSourceDeviceDeleted
		}
		if !d.Revoked || d.RevokedAt.IsZero() {
			d.RevokedAt = now
		}
		d.Revoked = true
		d.Online = false
		d.NameDesired, d.NamePending = "", false
		d.DiagOff, d.DiagSet = true, false
		d.AutoStart, d.AutoStartDesired, d.AutoStartPending = -1, false, false
		d.ServerAddr = ""
		d.AddrInputShow, d.AddrInputSet = false, false
		d.CertPickShow, d.CertPickSet = false, false
		d.Watchdogs, d.WatchdogsPending = "", false
		d.DiagPending, d.AddrInputPending, d.CertPickPending, d.ServerAddrPending = false, false, false, false
		d.CalcStart, d.CalcStartDesired, d.CalcStartPending = -1, -1, false
		d.CalcPassword, d.CalcPasswordDesired, d.CalcPasswordPending = "", "", false
		s.devices[id] = d
	}
	s.devMu.Unlock()
	s.pushMu.Lock()
	for pid, p := range s.pushes {
		if p.DeviceID == id {
			delete(s.pushes, pid)
		}
	}
	s.pushMu.Unlock()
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

// ================= Artifacts（在线内存；离线排队本体落 artifacts/ + 元数据入库）=================
func (s *Store) loadArtifacts() {
	rows, err := s.db.Query(`SELECT id,tenant_id,sha256,size,COALESCE(name,''),COALESCE(pkg,''),COALESCE(ver_name,''),created_at,COALESCE(created_by,'') FROM artifacts`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var a Artifact
		var ms int64
		if err := rows.Scan(&a.ID, &a.TenantID, &a.SHA256, &a.Size, &a.Name, &a.Pkg, &a.VerName, &ms, &a.CreatedBy); err != nil {
			continue
		}
		a.CreatedAt = msToTime(ms)
		a.Persisted = true
		s.artifacts = append(s.artifacts, a)
	}
}

func (s *Store) CreateArtifact(a Artifact) error {
	if a.Persisted {
		if _, err := s.db.Exec(
			`INSERT OR REPLACE INTO artifacts(id,tenant_id,sha256,size,name,pkg,ver_name,created_at,created_by) VALUES(?,?,?,?,?,?,?,?,?)`,
			a.ID, a.TenantID, a.SHA256, a.Size, a.Name, a.Pkg, a.VerName, timeToMs(a.CreatedAt), a.CreatedBy); err != nil {
			return err
		}
	}
	s.memMu.Lock()
	s.artifacts = append(s.artifacts, a)
	s.memMu.Unlock()
	return nil
}

// DeleteArtifact 删除制品元数据（文件本体由 artifact.Store.Remove 清理）。
func (s *Store) DeleteArtifact(id string) (Artifact, bool) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	for i, a := range s.artifacts {
		if a.ID == id {
			s.artifacts = append(s.artifacts[:i], s.artifacts[i+1:]...)
			if a.Persisted {
				_, _ = s.db.Exec(`DELETE FROM artifacts WHERE id=?`, id)
			}
			return a, true
		}
	}
	return Artifact{}, false
}

// PruneUnreferencedArtifacts 删除已无任何推送记录引用的候选制品元数据，返回被删制品
// （文件本体由调用方在确认 sha 无其他制品引用后清理）。候选须在推送记录删除前收集：
// 全局升级多台设备共享同一制品、retry 复用同一制品时，仍有引用的一律保留；
// 文件中转制品不入 pushes 表、永不作为候选，不会被误清。
func (s *Store) PruneUnreferencedArtifacts(ids []string) []Artifact {
	seen := map[string]bool{}
	var out []Artifact
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pushes WHERE artifact_id=?`, id).Scan(&n); err != nil || n > 0 {
			continue
		}
		if a, ok := s.DeleteArtifact(id); ok {
			out = append(out, a)
		}
	}
	return out
}

// PruneOrphanPersistedArtifacts 清理历史孤儿：落库制品只来自离线排队推送/升级，
// 启动时已无推送记录引用的即为旧版本删设备/删记录后残留的元数据+本体。
func (s *Store) PruneOrphanPersistedArtifacts() []Artifact {
	s.memMu.RLock()
	ids := make([]string, 0, len(s.artifacts))
	for _, a := range s.artifacts {
		if a.Persisted {
			ids = append(ids, a.ID)
		}
	}
	s.memMu.RUnlock()
	return s.PruneUnreferencedArtifacts(ids)
}

// ArtifactSHAReferenced 判断同一内容是否还被其他制品引用（内容寻址去重，删文件前先查）。
func (s *Store) ArtifactSHAReferenced(sha, exceptID string) bool {
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	for _, a := range s.artifacts {
		if a.SHA256 == sha && a.ID != exceptID {
			return true
		}
	}
	return false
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

// PushesByArtifactSHA 返回引用同内容（sha）制品的全部推送记录，
// 跨制品 ID/租户：内存制品按 sha 内容寻址共享，释放时机须看全部引用方
// （全局升级多台共享同一制品、同一 APK 分别推送多台都是同一内存条目）。
func (s *Store) PushesByArtifactSHA(sha string) []PushRecord {
	s.memMu.RLock()
	ids := map[string]bool{}
	for _, a := range s.artifacts {
		if a.SHA256 == sha {
			ids[a.ID] = true
		}
	}
	s.memMu.RUnlock()
	if len(ids) == 0 {
		return nil
	}
	return s.cachedPushes(func(p PushRecord) bool { return ids[p.ArtifactID] })
}

// ================= Pushes（SQLite：安装记录按设备落库，删设备级联删除）=================
const pushCols = `id,tenant_id,device_id,artifact_id,name,size,status,note,method,silent,created_at,updated_at`

// scanPush 把一行记录读成 PushRecord（artifact_id/name/note 允许为空）。
func scanPush(sc interface{ Scan(...any) error }) (PushRecord, error) {
	var p PushRecord
	var artifact, name, status, note, method sql.NullString
	var silent int
	var created, updated int64
	if err := sc.Scan(&p.ID, &p.TenantID, &p.DeviceID, &artifact, &name, &p.Size, &status, &note, &method, &silent, &created, &updated); err != nil {
		return PushRecord{}, err
	}
	p.ArtifactID = artifact.String
	p.Name = name.String
	p.Status = status.String
	p.Note = note.String
	p.Method = method.String
	p.Silent = silent != 0
	p.CreatedAt = msToTime(created)
	p.UpdatedAt = msToTime(updated)
	return p, nil
}

// loadPushes 全量重读推送缓存：先在锁外组装新 map，再持 pushMu 原子换图。
// 旧实现直接逐条写 s.pushes 不持 pushMu，ClearFinishedPushes 运行时与
// 进度回报/列表轮询并发构成 concurrent map read/write，可致进程 fatal。
// 换图时保留存活记录的内存下载进度（不落库字段），不清零正在下载的进度。
// 查询失败（query/scan/rows.Err 任一）保留旧缓存不换图并记日志、返回
// false：旧实现失败返回 nil 当零行，缓存被整体清空且无自愈路径
// （PushByID/列表/上线补偿全瞎）。查询成功但零行才换空图。
// 启动时旧缓存为空，失败即空缓存起步，靠后续 ClearFinishedPushes
// 的重读自愈（见其注释）。
func (s *Store) loadPushes() bool {
	rows, err := s.queryPushes(`SELECT ` + pushCols + ` FROM pushes`)
	if err != nil {
		log.Printf("[推送] 重读推送缓存失败，保留旧缓存（%d 条）: %v", s.pushCacheLen(), err)
		return false
	}
	fresh := make(map[string]PushRecord, len(rows))
	for _, p := range rows {
		fresh[p.ID] = p
	}
	s.pushMu.Lock()
	for id, p := range fresh {
		if old, ok := s.pushes[id]; ok && p.Status == PushDownloading {
			p.Loaded, p.Speed, p.ProgressAt = old.Loaded, old.Speed, old.ProgressAt
			fresh[id] = p
		}
	}
	s.pushes = fresh
	s.pushMu.Unlock()
	return true
}

// pushCacheLen 仅供 loadPushes 失败日志报旧缓存条数（锁内取长）。
func (s *Store) pushCacheLen() int {
	s.pushMu.RLock()
	defer s.pushMu.RUnlock()
	return len(s.pushes)
}

func (s *Store) CreatePush(p PushRecord) error {
	s.pushWriteMu.Lock()
	defer s.pushWriteMu.Unlock()
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = p.CreatedAt
	}
	_, err := s.db.Exec(
		`INSERT INTO pushes(id,tenant_id,device_id,artifact_id,name,size,status,note,method,silent,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.TenantID, p.DeviceID, p.ArtifactID, p.Name, p.Size, p.Status, p.Note, p.Method, b2i(p.Silent), timeToMs(p.CreatedAt), timeToMs(p.UpdatedAt))
	if err == nil {
		s.pushMu.Lock()
		s.pushes[p.ID] = p
		s.pushMu.Unlock()
	}
	return err
}

// decayPushSpeed 回报停滞（超 1.5 秒无新进度）时读出速度归零：设备下载
// 卡住不再回报时，前端不冻结显示停滞前的速度。只改读出副本，不动缓存。
func decayPushSpeed(p *PushRecord) {
	if p.Speed > 0 && !p.ProgressAt.IsZero() && time.Since(p.ProgressAt) > 1500*time.Millisecond {
		p.Speed = 0
	}
}

func (s *Store) PushByID(id string) (PushRecord, bool) {
	s.pushMu.RLock()
	p, ok := s.pushes[id]
	s.pushMu.RUnlock()
	decayPushSpeed(&p)
	return p, ok
}

func (s *Store) PushesByTenant(tenant string) []PushRecord {
	return s.cachedPushes(func(p PushRecord) bool { return p.TenantID == tenant })
}

func (s *Store) PushesByDevice(deviceID string) []PushRecord {
	return s.cachedPushes(func(p PushRecord) bool { return p.DeviceID == deviceID })
}

func (s *Store) cachedPushes(match func(PushRecord) bool) []PushRecord {
	s.pushMu.RLock()
	out := make([]PushRecord, 0)
	for _, p := range s.pushes {
		if match(p) {
			decayPushSpeed(&p)
			out = append(out, p)
		}
	}
	s.pushMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// queryPushes 查询推送记录，失败返回 error 与「成功但零行」严格区分
// （调用方 loadPushes 据此保留旧缓存）。单行 scan 失败整批失败：
// 跳过坏行会让该记录从缓存静默消失（部分丢失且无从察觉），整批
// 失败保留旧缓存至少不丢已知记录，日志指明原因待修库后重读自愈。
func (s *Store) queryPushes(q string, args ...any) ([]PushRecord, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PushRecord, 0)
	for rows.Next() {
		p, err := scanPush(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ClearFinishedPushes 清除某租户已结束（成功/失败/取消）以及超时未响应的推送记录。
func (s *Store) ClearFinishedPushes(tenant string) int {
	s.pushWriteMu.Lock()
	defer s.pushWriteMu.Unlock()
	staleAt := time.Now().Add(-10 * time.Minute)
	res, err := s.db.Exec(
		`DELETE FROM pushes WHERE tenant_id=? AND (status IN (?,?,?) OR (status IN (?,?) AND created_at < ?))`,
		tenant, PushInstalled, PushFailed, PushCanceled, PushQueued, PushUploaded, timeToMs(staleAt))
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		// loadPushes 锁内原子换图（见其注释）；不再先清空再无锁逐条回填。
		if !s.loadPushes() {
			// DB 已删但重读失败、旧缓存保留：按与 DELETE 相同谓词从
			// 旧缓存剔除本租户已结束/超时记录兜底，不留已删记录在
			// 列表/补偿里复活。残余：缓存状态与 DB 不一致的极端情况
			// （写路径均 write-through，正常不发生）下个别记录可能
			// 误剔/漏剔，下次重读成功（下一次清理或重启）即自愈。
			s.pruneFinishedFromCache(tenant, staleAt)
		}
		s.loadMeta()
	} else {
		// 无可删也重读一次：启动/此前重读失败留下的旧（或空）缓存
		// 靠管理员点清理自愈，不必等下次有记录可删或重启。
		s.loadPushes()
	}
	return int(n)
}

// pruneFinishedFromCache loadPushes 失败兜底：按 ClearFinishedPushes
// 的 DELETE 谓词从旧缓存剔除该租户已结束/超时未响应记录。
func (s *Store) pruneFinishedFromCache(tenant string, staleAt time.Time) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	for id, p := range s.pushes {
		if p.TenantID != tenant {
			continue
		}
		finished := p.Status == PushInstalled || p.Status == PushFailed || p.Status == PushCanceled
		stale := (p.Status == PushQueued || p.Status == PushUploaded) && p.CreatedAt.Before(staleAt)
		if finished || stale {
			delete(s.pushes, id)
		}
	}
}

func (s *Store) DeletePush(id string) error {
	s.pushWriteMu.Lock()
	defer s.pushWriteMu.Unlock()
	res, err := s.db.Exec(`DELETE FROM pushes WHERE id=?`, id)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			err = ErrPushNotFound
		}
		s.pushMu.Lock()
		delete(s.pushes, id)
		s.pushMu.Unlock()
	}
	return err
}

// DeletePushesByDevice 删除某设备的全部安装记录（删设备时也走级联，这里供单独清理用）。
func (s *Store) DeletePushesByDevice(deviceID string) error {
	s.pushWriteMu.Lock()
	defer s.pushWriteMu.Unlock()
	_, err := s.db.Exec(`DELETE FROM pushes WHERE device_id=?`, deviceID)
	if err == nil {
		s.pushMu.Lock()
		for id, p := range s.pushes {
			if p.DeviceID == deviceID {
				delete(s.pushes, id)
			}
		}
		s.pushMu.Unlock()
	}
	return err
}

// SetPushProgress 只更新内存下载进度（不落库、不审计）：设备下载安装包时
// 每 500ms 回报一次，走 DB 会刷写放大。状态离开 DOWNLOADING 时由 UpdatePush 清零。
func (s *Store) SetPushProgress(id string, loaded, speed int64) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if p, ok := s.pushes[id]; ok && p.Status == PushDownloading {
		if loaded < 0 {
			loaded = 0
		}
		if p.Size > 0 && loaded > p.Size {
			loaded = p.Size
		}
		if speed < 0 {
			speed = 0
		}
		p.Loaded, p.Speed = loaded, speed
		p.ProgressAt = time.Now()
		s.pushes[id] = p
	}
}

// UpdatePush 锁内读-改-写：全程 pushWriteMu 串行，fn 看到的是最新记录，
// 并发取消/回报/删除不会整行覆盖或复活已删记录。记录不存在返回
// ErrPushNotFound（旧实现静默 nil，调用方误判落库成功照常下发）。
func (s *Store) UpdatePush(id string, fn func(*PushRecord)) error {
	s.pushWriteMu.Lock()
	defer s.pushWriteMu.Unlock()
	p, ok := s.PushByID(id)
	if !ok {
		return ErrPushNotFound
	}
	oldStatus := p.Status
	fn(&p)
	// 状态变更时刻落库：取消重发窗口按取消时刻算（见 PushRecord.UpdatedAt）。
	// fn 未改状态（终态守卫拒绝等）不刷新，免得旧取消被误判为刚取消。
	if p.Status != oldStatus {
		p.UpdatedAt = time.Now()
	}
	if p.Status != PushDownloading {
		p.Loaded, p.Speed = 0, 0
		p.ProgressAt = time.Time{}
	}
	res, err := s.db.Exec(
		`UPDATE pushes SET tenant_id=?,device_id=?,artifact_id=?,name=?,size=?,status=?,note=?,method=?,silent=?,created_at=?,updated_at=? WHERE id=?`,
		p.TenantID, p.DeviceID, p.ArtifactID, p.Name, p.Size, p.Status, p.Note, p.Method, b2i(p.Silent), timeToMs(p.CreatedAt), timeToMs(p.UpdatedAt), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		s.pushMu.Lock()
		delete(s.pushes, id)
		s.pushMu.Unlock()
		return ErrPushNotFound
	}
	s.pushMu.Lock()
	s.pushes[id] = p
	s.pushMu.Unlock()
	return nil
}

// PushTerminal 推送终态：设备回报不得再改写（取消后回报 INSTALLED 不覆盖）。
func PushTerminal(status string) bool {
	return status == PushInstalled || status == PushFailed || status == PushCanceled
}

// ================= Locations（内存：设备上报展示，不持久化）=================

// locatingState 设备定位采集开关的权威状态（内存）：由开始/停止指令与定位帧维护，
// 页面刷新按此回显，不再靠“最近更新时间”推断——停止后 60 秒内刷新曾误显“关闭定位”。
type locatingState struct {
	on        bool
	stoppedAt time.Time
}

// SetLocating 记录开始/停止定位指令的结果。显式关闭后定位帧永不复活（见 SetLocation）。
func (s *Store) SetLocating(deviceID string, on bool) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	if s.locating == nil {
		s.locating = make(map[string]locatingState)
	}
	st := locatingState{on: on}
	if !on {
		st.stoppedAt = time.Now()
	}
	s.locating[deviceID] = st
}

// Locating 返回设备定位采集是否开启（未知按未开启）。
func (s *Store) Locating(deviceID string) bool {
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	return s.locating[deviceID].on
}

func (s *Store) SetLocation(loc Location) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	if s.locations == nil {
		s.locations = make(map[string]Location)
	}
	s.locations[loc.DeviceID] = loc
	// 定位帧只在状态未知时恢复开启（服务端重启后采集仍在跑）；
	// 已显式关闭后，在途/迟到帧（哪怕几十秒后）永不复活——客户端图标已消失、
	// 前端刷新却自动变“关闭定位”就是迟到帧复活。重新开启只认开始指令。
	if s.locating == nil {
		s.locating = make(map[string]locatingState)
	}
	if _, ok := s.locating[loc.DeviceID]; !ok {
		s.locating[loc.DeviceID] = locatingState{on: true}
	}
}

func (s *Store) LocationByDevice(deviceID string) (Location, bool) {
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	loc, ok := s.locations[deviceID]
	return loc, ok
}

func (s *Store) LocationsByTenant(tenantID string) []Location {
	s.memMu.RLock()
	out := make([]Location, 0)
	for _, loc := range s.locations {
		if loc.TenantID == tenantID {
			out = append(out, loc)
		}
	}
	s.memMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out
}

// ---------- 控制台配置（settings 表）----------

// settingKeys 允许写入的配置键白名单：定位地图六项 + 入网审核开关。
// 无白名单时任意键都能写进 DB+内存缓存且永不清理，只增不减。
var settingKeys = map[string]bool{
	"map.provider":      true,
	"map.key.amap":      true,
	"map.security.amap": true,
	"map.key.baidu":     true,
	// Web 服务 Key 与 Web端(JS API) Key 是两把不同的 Key：前者供服务端
	// 轨迹逆地理（restapi/reverse_geocoding），后者只供浏览器加载地图。
	"map.key.amap.webservice":  true,
	"map.key.baidu.webservice": true,
	"enroll.approval":   true,
}

// ValidSettingKey 报告 key 是否在配置键白名单内。
func ValidSettingKey(key string) bool { return settingKeys[key] }

// GetSetting 读取一个租户维度的配置项。
func (s *Store) GetSetting(tenant, key string) (string, bool) {
	s.metaMu.RLock()
	v, ok := s.settings[tenant+"|"+key]
	s.metaMu.RUnlock()
	return v, ok
}

// Settings 读取某租户的全部配置项（内存缓存）。
func (s *Store) Settings(tenant string) map[string]string {
	out := map[string]string{}
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	prefix := tenant + "|"
	for k, v := range s.settings {
		if strings.HasPrefix(k, prefix) {
			out[strings.TrimPrefix(k, prefix)] = v
		}
	}
	return out
}

// SetSetting 写入/覆盖一个配置项；value 为空串表示删除该项
// （DB 行与内存缓存一并删，不留空值行只增不减）。
func (s *Store) SetSetting(tenant, key, value string) error {
	if !ValidSettingKey(key) {
		return errors.New("未知配置项: " + key)
	}
	var err error
	if value == "" {
		_, err = s.db.Exec(`DELETE FROM settings WHERE tenant_id=? AND key=?`, tenant, key)
	} else {
		_, err = s.db.Exec(
			`INSERT INTO settings(tenant_id,key,value,updated_at) VALUES(?,?,?,?)
			 ON CONFLICT(tenant_id,key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			tenant, key, value, timeToMs(time.Now()))
	}
	if err == nil {
		s.metaMu.Lock()
		if s.settings == nil {
			s.settings = map[string]string{}
		}
		if value == "" {
			delete(s.settings, tenant+"|"+key)
		} else {
			s.settings[tenant+"|"+key] = value
		}
		s.metaMu.Unlock()
	}
	return err
}

func (s *Store) AddServerAddrChange(c ServerAddrChange) error {
	_, err := s.db.Exec(`INSERT INTO server_addr_changes(tenant_id,device_id,old_addr,new_addr,source,actor,created_at) VALUES(?,?,?,?,?,?,?)`, c.TenantID, c.DeviceID, c.OldAddr, c.NewAddr, c.Source, c.Actor, timeToMs(c.CreatedAt))
	return err
}
func (s *Store) ServerAddrChanges(tenant string, limit int) []ServerAddrChange {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.Query(`SELECT id,tenant_id,device_id,old_addr,new_addr,source,actor,created_at FROM server_addr_changes WHERE tenant_id=? ORDER BY created_at DESC,id DESC LIMIT ?`, tenant, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ServerAddrChange
	for rows.Next() {
		var c ServerAddrChange
		var ca int64
		if rows.Scan(&c.ID, &c.TenantID, &c.DeviceID, &c.OldAddr, &c.NewAddr, &c.Source, &c.Actor, &ca) == nil {
			c.CreatedAt = msToTime(ca)
			out = append(out, c)
		}
	}
	return out
}
