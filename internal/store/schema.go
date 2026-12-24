package store

import (
	"database/sql"
	"fmt"
	"path/filepath"

	// 纯 Go SQLite 驱动（无 CGO），可继续用 CGO_ENABLED=0 静态编译进 Docker。
	_ "modernc.org/sqlite"
)

// openDB 打开（或创建）数据目录下的 SQLite 数据库，设置 PRAGMA 并建表。
// 数据库文件固定放在 -data 目录下（bbcast.db + WAL 边车文件），随 Docker 卷整体持久化。
func openDB(dir string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", filepath.Join(dir, "bbcast.db"))
	if err != nil {
		return nil, err
	}
	// SQLite 单机单写者：串行化连接，避免并发写触发 "database is locked"。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	// journal_mode=WAL 会返回一行结果，用 QueryRow 读取；其余 PRAGMA 用 Exec。
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置 journal_mode=WAL 失败: %w", err)
	}
	for _, p := range []string{
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA cache_size=-8000",
		"PRAGMA mmap_size=67108864",
		"PRAGMA wal_autocheckpoint=256",
		"PRAGMA journal_size_limit=4194304",
		"PRAGMA foreign_keys=ON",
	} {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("设置 %s 失败: %w", p, err)
		}
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// migrate 建表。只保存「必要的基础数据」：
//   - users        登录用户信息
//   - devices      设备指纹(公钥)、设备登录时间(last_seen)、基础信息(name/model/sdk)、在线状态
//   - enroll_codes 一次性入网码（鉴权用，量很小）
//   - pushes       安装记录（按设备保存，删设备时一并删除）
//   - media        媒体库索引（文件本体仍在 <data>/media/）
//   - audit        操作审计流水（原来写 audit.jsonl，现已入库）
//
// 说明：媒体/转发/截图/制品(APK)的**文件本体**、公私钥文件以「文件」形式落在 -data 目录，
// 只把元数据放进数据库；实时画面/推流帧、设备上报的运行时状态（CPU/内存/网络等）属于展示态，不持久化。
func migrate(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users(
			id         TEXT PRIMARY KEY,
			tenant_id  TEXT NOT NULL,
			username   TEXT NOT NULL UNIQUE,
			pwd_hash   TEXT NOT NULL,
			salt       TEXT NOT NULL,
			role       TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS devices(
			id         TEXT PRIMARY KEY,
			tenant_id  TEXT NOT NULL,
			name       TEXT,
			name_desired TEXT NOT NULL DEFAULT '',
			name_pending INTEGER NOT NULL DEFAULT 0,
			brand      TEXT NOT NULL DEFAULT '',
			model      TEXT,
			system     TEXT NOT NULL DEFAULT '',
			arch       TEXT NOT NULL DEFAULT '',
			sdk        INTEGER,
			app_ver    TEXT NOT NULL DEFAULT '',
			pub_key    TEXT NOT NULL,
			online     INTEGER NOT NULL DEFAULT 0,
			last_seen  INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			revoked    INTEGER NOT NULL DEFAULT 0,
			revoked_source TEXT NOT NULL DEFAULT '',
			revoked_at INTEGER NOT NULL DEFAULT 0,
			diag_off   INTEGER NOT NULL DEFAULT 1,
			diag_set   INTEGER NOT NULL DEFAULT 0,
			auto_start INTEGER NOT NULL DEFAULT -1,
			auto_start_desired INTEGER NOT NULL DEFAULT 0,
			auto_start_pending INTEGER NOT NULL DEFAULT 0,
			server_addr TEXT NOT NULL DEFAULT '',
			addr_input_show INTEGER NOT NULL DEFAULT 0,
			addr_input_set INTEGER NOT NULL DEFAULT 0,
			cert_pick_show INTEGER NOT NULL DEFAULT 0,
			cert_pick_set INTEGER NOT NULL DEFAULT 0,
			watchdogs TEXT NOT NULL DEFAULT '',
			watchdogs_pending INTEGER NOT NULL DEFAULT 0,
			diag_pending INTEGER NOT NULL DEFAULT 0,
			addr_input_pending INTEGER NOT NULL DEFAULT 0,
			cert_pick_pending INTEGER NOT NULL DEFAULT 0,
			server_addr_pending INTEGER NOT NULL DEFAULT 0,
			pending_times TEXT NOT NULL DEFAULT '',
			calc_start INTEGER,
			calc_start_desired INTEGER,
			calc_start_pending INTEGER NOT NULL DEFAULT 0,
			calc_password TEXT,
			calc_password_desired TEXT,
			calc_password_pending INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_devices_tenant_pubkey ON devices(tenant_id, pub_key)`,
		`CREATE INDEX IF NOT EXISTS ix_devices_tenant ON devices(tenant_id)`,
		// settings：控制台侧的持久化配置（定位管理的 map.provider / map.key.amap / map.key.baidu 等），
		// 存数据库而不是浏览器 localStorage，换浏览器/换设备登录后仍然生效。
		`CREATE TABLE IF NOT EXISTS settings(
			tenant_id  TEXT NOT NULL,
			key        TEXT NOT NULL,
			value      TEXT,
			updated_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(tenant_id, key)
		)`,
		// pushes：安装记录按设备落库（原来放内存，服务重启就丢；网页刷新也看不到历史）。
		// 归属 device_id，删设备时级联删除，不跨设备串数据。
		`CREATE TABLE IF NOT EXISTS pushes(
			id          TEXT PRIMARY KEY,
			tenant_id   TEXT NOT NULL,
			device_id   TEXT NOT NULL,
			artifact_id TEXT,
			name        TEXT,
			size        INTEGER NOT NULL DEFAULT 0,
			status      TEXT NOT NULL,
			note        TEXT,
			method      TEXT NOT NULL DEFAULT '',
			silent      INTEGER NOT NULL DEFAULT 0,
			created_at  INTEGER NOT NULL DEFAULT 0,
			updated_at  INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS ix_pushes_tenant ON pushes(tenant_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS ix_pushes_device ON pushes(device_id, created_at)`,
		// artifacts：仅离线排队/跨重启补发的推送制品元数据（本体落 artifacts/）；
		// 在线推送制品只在内存，不入库、重启失效。
		`CREATE TABLE IF NOT EXISTS artifacts(
			id         TEXT PRIMARY KEY,
			tenant_id  TEXT NOT NULL,
			sha256     TEXT NOT NULL,
			size       INTEGER NOT NULL DEFAULT 0,
			name       TEXT,
			pkg        TEXT,
			ver_name   TEXT,
			created_at INTEGER NOT NULL DEFAULT 0,
			created_by TEXT
		)`,
		// location_tracks / location_track_points：服务端轨迹记录与采样点。
		// 轨迹由服务端后台采样，浏览器关闭后继续记录；点保留 WGS-84 原始坐标。
		`CREATE TABLE IF NOT EXISTS location_tracks(
			id          TEXT PRIMARY KEY,
			tenant_id   TEXT NOT NULL,
			device_id   TEXT NOT NULL,
			name        TEXT,
			start_name  TEXT,
			end_name    TEXT,
			status      TEXT NOT NULL,
			distance_m  REAL NOT NULL DEFAULT 0,
			point_count INTEGER NOT NULL DEFAULT 0,
			start_lat   REAL NOT NULL DEFAULT 0,
			start_lng   REAL NOT NULL DEFAULT 0,
			end_lat     REAL NOT NULL DEFAULT 0,
			end_lng     REAL NOT NULL DEFAULT 0,
			started_at  INTEGER NOT NULL DEFAULT 0,
			ended_at    INTEGER NOT NULL DEFAULT 0,
			created_at  INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS ix_tracks_device ON location_tracks(device_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_tracks_tenant ON location_tracks(tenant_id, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS location_track_points(
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			track_id    TEXT NOT NULL,
			lat         REAL NOT NULL,
			lng         REAL NOT NULL,
			accuracy    REAL NOT NULL DEFAULT 0,
			provider    TEXT,
			recorded_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS ix_track_points_track ON location_track_points(track_id, recorded_at)`,
		// media：媒体库索引（相机照片/录像、相册、文件的元数据）。文件本体仍在 <data>/media/，
		// 但索引进数据库，不再生成 media/index.json。
		`CREATE TABLE IF NOT EXISTS media(
			id         TEXT PRIMARY KEY,
			name       TEXT,
			kind       TEXT NOT NULL,
			source     TEXT,
			ext        TEXT NOT NULL,
			file_name  TEXT,
			size       INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS ix_media_created ON media(created_at DESC)`,
		// audit：操作审计流水（登录、入网、上下线、推送、诊断开关、重命名、删除等）。
		// 原来是追加写 audit.jsonl，现在统一进库，data 目录只留数据库与实体文件。
		`CREATE TABLE IF NOT EXISTS audit(
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			ts         TEXT NOT NULL,
			event      TEXT NOT NULL,
			tenant_id  TEXT,
			fields     TEXT,
			created_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS ix_audit_created ON audit(created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS server_addr_changes(id INTEGER PRIMARY KEY AUTOINCREMENT,tenant_id TEXT NOT NULL,device_id TEXT NOT NULL,old_addr TEXT NOT NULL DEFAULT '',new_addr TEXT NOT NULL,source TEXT NOT NULL,actor TEXT NOT NULL DEFAULT '',created_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE INDEX IF NOT EXISTS ix_addr_changes_tenant ON server_addr_changes(tenant_id,created_at DESC)`,
		// sent_notifications：服务端发送的通知记录（已投递+离线待发同表），落库重启不失效；
		// seq 自增保证同毫秒发送顺序，删设备时在 DeleteDevice 事务内级联删除。
		`CREATE TABLE IF NOT EXISTS sent_notifications(
			seq       INTEGER PRIMARY KEY AUTOINCREMENT,
			id        TEXT NOT NULL UNIQUE,
			tenant_id TEXT NOT NULL,
			device_id TEXT NOT NULL,
			title     TEXT NOT NULL DEFAULT '',
			body      TEXT NOT NULL DEFAULT '',
			popup     INTEGER NOT NULL DEFAULT 0,
			bar       INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			closed    INTEGER NOT NULL DEFAULT 0,
			pending   INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS ix_sent_notify_tenant ON sent_notifications(tenant_id, seq DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_sent_notify_device_pending ON sent_notifications(device_id, pending, seq)`,
		`CREATE TABLE IF NOT EXISTS enroll_codes(
			code_hash  TEXT PRIMARY KEY,
			tenant_id  TEXT NOT NULL,
			expires_at INTEGER NOT NULL DEFAULT 0,
			used       INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0
		)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("建表失败: %w", err)
		}
	}
	// 增量列：老库升级时补列（SQLite 的 ADD COLUMN 不支持 IF NOT EXISTS，先查 PRAGMA）
	adds := []struct{ table, column, ddl string }{
		{"devices", "name_desired", `ALTER TABLE devices ADD COLUMN name_desired TEXT NOT NULL DEFAULT ''`},
		{"devices", "name_pending", `ALTER TABLE devices ADD COLUMN name_pending INTEGER NOT NULL DEFAULT 1`},
		{"devices", "brand", `ALTER TABLE devices ADD COLUMN brand TEXT NOT NULL DEFAULT ''`},
		{"devices", "system", `ALTER TABLE devices ADD COLUMN system TEXT NOT NULL DEFAULT ''`},
		{"devices", "arch", `ALTER TABLE devices ADD COLUMN arch TEXT NOT NULL DEFAULT ''`},
		{"devices", "app_ver", `ALTER TABLE devices ADD COLUMN app_ver TEXT NOT NULL DEFAULT ''`},
		{"devices", "diag_off", `ALTER TABLE devices ADD COLUMN diag_off INTEGER NOT NULL DEFAULT 0`},
		{"devices", "diag_set", `ALTER TABLE devices ADD COLUMN diag_set INTEGER NOT NULL DEFAULT 0`},
		{"devices", "server_addr", `ALTER TABLE devices ADD COLUMN server_addr TEXT NOT NULL DEFAULT ''`},
		{"devices", "addr_input_show", `ALTER TABLE devices ADD COLUMN addr_input_show INTEGER NOT NULL DEFAULT 0`},
		{"devices", "addr_input_set", `ALTER TABLE devices ADD COLUMN addr_input_set INTEGER NOT NULL DEFAULT 0`},
		{"devices", "cert_pick_show", `ALTER TABLE devices ADD COLUMN cert_pick_show INTEGER NOT NULL DEFAULT 0`},
		{"devices", "cert_pick_set", `ALTER TABLE devices ADD COLUMN cert_pick_set INTEGER NOT NULL DEFAULT 0`},
		{"devices", "auto_start", `ALTER TABLE devices ADD COLUMN auto_start INTEGER NOT NULL DEFAULT -1`},
		{"devices", "auto_start_desired", `ALTER TABLE devices ADD COLUMN auto_start_desired INTEGER NOT NULL DEFAULT 0`},
		{"devices", "auto_start_pending", `ALTER TABLE devices ADD COLUMN auto_start_pending INTEGER NOT NULL DEFAULT 0`},
		{"devices", "watchdogs", `ALTER TABLE devices ADD COLUMN watchdogs TEXT NOT NULL DEFAULT ''`},
		{"devices", "watchdogs_pending", `ALTER TABLE devices ADD COLUMN watchdogs_pending INTEGER NOT NULL DEFAULT 0`},
		{"devices", "diag_pending", `ALTER TABLE devices ADD COLUMN diag_pending INTEGER NOT NULL DEFAULT 0`},
		{"devices", "addr_input_pending", `ALTER TABLE devices ADD COLUMN addr_input_pending INTEGER NOT NULL DEFAULT 0`},
		{"devices", "cert_pick_pending", `ALTER TABLE devices ADD COLUMN cert_pick_pending INTEGER NOT NULL DEFAULT 0`},
		{"devices", "server_addr_pending", `ALTER TABLE devices ADD COLUMN server_addr_pending INTEGER NOT NULL DEFAULT 0`},
		{"devices", "revoked_source", `ALTER TABLE devices ADD COLUMN revoked_source TEXT NOT NULL DEFAULT ''`},
		{"devices", "revoked_at", `ALTER TABLE devices ADD COLUMN revoked_at INTEGER NOT NULL DEFAULT 0`},
		{"devices", "pending_times", `ALTER TABLE devices ADD COLUMN pending_times TEXT NOT NULL DEFAULT ''`},
		// 计算器启动开关默认开启：字段可空、老库补列不回填，NULL=开启
		{"devices", "calc_start", `ALTER TABLE devices ADD COLUMN calc_start INTEGER`},
		{"devices", "calc_start_desired", `ALTER TABLE devices ADD COLUMN calc_start_desired INTEGER`},
		{"devices", "calc_start_pending", `ALTER TABLE devices ADD COLUMN calc_start_pending INTEGER NOT NULL DEFAULT 0`},
		// 计算器密码默认 123456789：字段可空、老库补列不回填，NULL=默认密码
		{"devices", "calc_password", `ALTER TABLE devices ADD COLUMN calc_password TEXT`},
		{"devices", "calc_password_desired", `ALTER TABLE devices ADD COLUMN calc_password_desired TEXT`},
		{"devices", "calc_password_pending", `ALTER TABLE devices ADD COLUMN calc_password_pending INTEGER NOT NULL DEFAULT 0`},
		{"media", "file_name", `ALTER TABLE media ADD COLUMN file_name TEXT`},
		{"pushes", "size", `ALTER TABLE pushes ADD COLUMN size INTEGER NOT NULL DEFAULT 0`},
		{"pushes", "updated_at", `ALTER TABLE pushes ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0`},
		{"pushes", "method", `ALTER TABLE pushes ADD COLUMN method TEXT NOT NULL DEFAULT ''`},
	}
	for _, a := range adds {
		has, err := hasColumn(db, a.table, a.column)
		if err != nil {
			return err
		}
		if !has {
			if _, err := db.Exec(a.ddl); err != nil {
				return fmt.Errorf("补列 %s.%s 失败: %w", a.table, a.column, err)
			}
		}
	}
	// 回填真拉黑时刻：入网拒绝墓碑的 created_at 本就是拉黑时刻，可回填；
	// 删除设备/未知来源旧墓碑的 created_at 是入网时间，拉黑时刻未知不推测。
	_, _ = db.Exec(`UPDATE devices SET revoked_at=created_at
		WHERE revoked=1 AND revoked_at=0 AND revoked_source='enroll_rejected'`)
	return nil
}

// hasColumn 判断表中是否已有某列（用于老库升级补列）。
func hasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false, fmt.Errorf("读取表结构 %s 失败: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("解析表结构 %s 失败: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}
