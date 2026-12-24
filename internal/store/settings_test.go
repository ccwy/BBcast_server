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
	// 高德安全密钥同为白名单项（2021-12-02 后申请的 Key 必须配）。
	if err := st.SetSetting("t1", "map.security.amap", "jscode"); err != nil {
		t.Fatal(err)
	}
	if v, ok := st.GetSetting("t1", "map.security.amap"); !ok || v != "jscode" {
		t.Fatalf("安全密钥写入后应可读 v=%q ok=%v", v, ok)
	}
	// Web 服务 Key（轨迹逆地理）与 JS API Key 分开存，均为白名单项。
	for _, k := range []string{"map.key.amap.webservice", "map.key.baidu.webservice"} {
		if err := st.SetSetting("t1", k, "ws"); err != nil {
			t.Fatal(err)
		}
		if err := st.SetSetting("t1", k, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetSetting("t1", "map.security.amap", ""); err != nil {
		t.Fatal(err)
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
