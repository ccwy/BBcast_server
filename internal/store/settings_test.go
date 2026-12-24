package store

import "testing"

// settings 白名单 + 空值真删：任意键不得只增不减进 DB/缓存。
func TestSettingsWhitelistAndEmptyDelete(t *testing.T) {
	st, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSetting("t1", "evil.key", "x"); err == nil {
		t.Fatal("白名单外键应被拒绝")
	}
	if err := st.SetSetting("t1", "map.key.amap", "ak"); err != nil {
		t.Fatal(err)
	}
	if v, ok := st.GetSetting("t1", "map.key.amap"); !ok || v != "ak" {
		t.Fatalf("写入后应可读 v=%q ok=%v", v, ok)
	}
	// 高德只用单把 Web服务 Key，无安全密钥配置项，旧键不得再写入。
	if err := st.SetSetting("t1", "map.security.amap", "jscode"); err == nil {
		t.Fatal("已移除的安全密钥配置项应被拒绝")
	}
	if err := st.SetSetting("t1", "map.key.amap", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.GetSetting("t1", "map.key.amap"); ok {
		t.Fatal("空值应删除缓存项")
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM settings`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("空值应删除 DB 行，rows=%d err=%v", n, err)
	}
}
