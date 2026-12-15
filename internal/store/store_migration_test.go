package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// 老库（没有 devices.diag_off 列）升级后应自动补列，并保留原有设备与「默认开启」语义。
func TestMigrateAddsDiagOffColumn(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bbcast.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("打开旧库失败: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE devices(
		id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, name TEXT, model TEXT, sdk INTEGER,
		pub_key TEXT NOT NULL, online INTEGER NOT NULL DEFAULT 0, last_seen INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0, revoked INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatalf("建旧表失败: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO devices(id,tenant_id,name,model,sdk,pub_key,online,last_seen,created_at,revoked)
		VALUES('dev-old','tenant-default','老设备','M',33,'pk',0,0,0,0)`); err != nil {
		t.Fatalf("插入旧设备失败: %v", err)
	}
	db.Close()

	st, err := Load(dir)
	if err != nil {
		t.Fatalf("升级打开失败: %v", err)
	}
	d, ok := st.DeviceByID("dev-old")
	if !ok {
		t.Fatal("升级后找不到原设备")
	}
	if d.DiagOff {
		t.Fatal("历史设备应默认开启诊断日志（DiagOff=false）")
	}
	if !d.NamePending || d.NameDesired != "" {
		t.Fatalf("历史设备名称应待首次上线同步（Pending=1, Desired 空=Name）: %+v", d)
	}
	// brand/system/arch 新列老库补齐后可写可读
	if err := st.UpdateDevice("dev-old", func(dv *Device) {
		dv.Brand, dv.System, dv.Arch = "Xiaomi", "Android 15 · SDK 35", "arm64-v8a"
	}); err != nil {
		t.Fatalf("更新品牌/系统/架构失败: %v", err)
	}
	if got, _ := st.DeviceByID("dev-old"); got.Brand != "Xiaomi" || got.System == "" || got.Arch != "arm64-v8a" {
		t.Fatalf("品牌/系统/架构未落库: %+v", got)
	}
	if err := st.UpdateDevice("dev-old", func(dv *Device) { dv.DiagOff = true }); err != nil {
		t.Fatalf("更新开关失败: %v", err)
	}
	if got, _ := st.DeviceByID("dev-old"); !got.DiagOff {
		t.Fatal("诊断开关没有落库")
	}
}
