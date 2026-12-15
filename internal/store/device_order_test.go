package store

import (
	"testing"
	"time"
)

// 设备列表按添加时间升序固定排序，刷新不乱序；同刻按 ID 定序，其他租户不混入。
func TestDevicesByTenantOrderByCreatedAt(t *testing.T) {
	st := newTestStore(t)
	base := time.UnixMilli(1700000000000)
	// 故意乱序创建，含同刻两台
	for _, d := range []Device{
		{ID: "dev-c", TenantID: "t1", Name: "c", PubKeyB64: "pk-c", CreatedAt: base.Add(2 * time.Second)},
		{ID: "dev-b", TenantID: "t1", Name: "b", PubKeyB64: "pk-b", CreatedAt: base.Add(time.Second)},
		{ID: "dev-a", TenantID: "t1", Name: "a", PubKeyB64: "pk-a", CreatedAt: base.Add(time.Second)},
		{ID: "dev-first", TenantID: "t1", Name: "first", PubKeyB64: "pk-first", CreatedAt: base},
		{ID: "dev-other", TenantID: "t2", Name: "other", PubKeyB64: "pk-other", CreatedAt: base.Add(-time.Second)},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatalf("建设备 %s 失败: %v", d.ID, err)
		}
	}
	want := []string{"dev-first", "dev-a", "dev-b", "dev-c"}
	for round := 0; round < 5; round++ {
		got := st.DevicesByTenant("t1")
		if len(got) != len(want) {
			t.Fatalf("第 %d 轮数量 = %d, want %d", round, len(got), len(want))
		}
		for i, id := range want {
			if got[i].ID != id {
				t.Fatalf("第 %d 轮第 %d 台 = %s, want %s", round, i, got[i].ID, id)
			}
		}
	}
}
