package httpserver

import (
	"testing"

	"bbcast/server/internal/store"
)

func TestIsCoordinateName(t *testing.T) {
	for _, s := range []string{"22.9665, 113.6841", "-33.8688, 151.2093"} {
		if !isCoordinateName(s) {
			t.Fatalf("%q 应为坐标名", s)
		}
	}
	for _, s := range []string{"", "广东省东莞市", "轨迹 12-24 13:35", "22.9665,113.6841"} {
		if isCoordinateName(s) {
			t.Fatalf("%q 不应为坐标名", s)
		}
	}
}

func TestApplyBackfilledNames(t *testing.T) {
	tr := store.LocationTrack{StartName: "22.9665, 113.6841", EndName: "22.9689, 113.6914"}
	if !applyBackfilledNames(&tr, "甲地", "乙地") || tr.StartName != "甲地" || tr.EndName != "乙地" {
		t.Fatalf("回填失败: %+v", tr)
	}
	// 逆地理仍回坐标时不算回填成功，避免把坐标写成坐标还报已更新。
	tr2 := store.LocationTrack{StartName: "22.9665, 113.6841"}
	if applyBackfilledNames(&tr2, "22.9665, 113.6841", "") {
		t.Fatalf("坐标回填不应算成功: %+v", tr2)
	}
	// 已是地名不被覆盖。
	tr3 := store.LocationTrack{StartName: "甲地"}
	if applyBackfilledNames(&tr3, "乙地", "") || tr3.StartName != "甲地" {
		t.Fatalf("地名不应被覆盖: %+v", tr3)
	}
}
