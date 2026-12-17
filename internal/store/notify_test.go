package store

import "testing"

// 通知已投递+待发落库：重开数据库（模拟服务端重启）仍在；
// 删设备级联删除其全部记录，其他设备保留。
func TestNotifyPersistRestartAndCascadeDelete(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []Device{
		{ID: "d1", TenantID: "t1", PubKeyB64: "pk1"},
		{ID: "d2", TenantID: "t1", PubKeyB64: "pk2"},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []NotifyRecord{
		{ID: "n1", TenantID: "t1", DeviceID: "d1", Body: "已投递", Time: 1},
		{ID: "n2", TenantID: "t1", DeviceID: "d1", Body: "待发", Time: 2, Pending: true},
		{ID: "n3", TenantID: "t1", DeviceID: "d2", Body: "保留", Time: 3, Pending: true},
	} {
		if ok, err := st.CreateNotify(r, 200, 200); err != nil || !ok {
			t.Fatalf("落库失败 ok=%v err=%v", ok, err)
		}
	}
	st.Close()

	st, err = Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.NotifyList("t1")
	if err != nil || len(rows) != 3 || rows[0].ID != "n3" {
		t.Fatalf("重启后记录不对 rows=%+v err=%v", rows, err)
	}
	if rec, ok := st.OldestPendingNotify("d1"); !ok || rec.ID != "n2" {
		t.Fatalf("重启后待发不对 %+v %v", rec, ok)
	}
	if err := st.DeleteDevice("d1"); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.NotifyList("t1")
	if len(rows) != 1 || rows[0].ID != "n3" {
		t.Fatalf("删设备应级联删除其通知记录，实际 %+v", rows)
	}
}
