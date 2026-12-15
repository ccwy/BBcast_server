package store

import (
	"testing"
	"time"
)

// 定位开关权威状态：停止后坐标仍新鲜也不能误判开启，在途帧不复活；
// 未知状态收到帧恢复开启（服务端重启场景）。
func TestLocatingState(t *testing.T) {
	st, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if st.Locating("dev-1") {
		t.Fatal("未知状态应为未开启")
	}
	st.SetLocation(Location{DeviceID: "dev-1", TenantID: "t1", Lat: 1, Lng: 2, UpdatedAt: time.Now()})
	if !st.Locating("dev-1") {
		t.Fatal("收到定位帧应恢复开启")
	}
	st.SetLocating("dev-1", false)
	if st.Locating("dev-1") {
		t.Fatal("停止后应为关闭")
	}
	// 停止后在途帧（坐标仍新鲜）不复活
	st.SetLocation(Location{DeviceID: "dev-1", TenantID: "t1", Lat: 1, Lng: 2, UpdatedAt: time.Now()})
	if st.Locating("dev-1") {
		t.Fatal("停止后在途帧不应复活开启状态")
	}
	// 迟到帧（停止很久后才到）同样不复活：把停止时刻拨回一分钟前模拟
	st.memMu.Lock()
	st.locating["dev-1"] = locatingState{on: false, stoppedAt: time.Now().Add(-time.Minute)}
	st.memMu.Unlock()
	st.SetLocation(Location{DeviceID: "dev-1", TenantID: "t1", Lat: 1, Lng: 2, UpdatedAt: time.Now()})
	if st.Locating("dev-1") {
		t.Fatal("停止后迟到帧不应复活开启状态")
	}
	st.SetLocating("dev-1", true)
	if !st.Locating("dev-1") {
		t.Fatal("开始指令后应为开启")
	}
}
