package httpserver

import (
	"testing"
	"time"

	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 多浏览器共享定位快照：locating 权威态 + 正在记录的轨迹 ID 一起下发，
// B 关定位/停轨迹后 A 靠 location_share 广播同步按钮（关定位后无定位帧）。
func TestLocationShareSnapshot(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t1", Name: "d1", PubKeyB64: "pk1"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New()}

	// 未开启、无轨迹。
	if sh := s.locationShareSnapshot("t1", "d1"); sh.Type != "location_share" || sh.DeviceID != "d1" || sh.Locating || sh.TrackID != "" {
		t.Fatalf("初始快照应 locating=false trackId 空，实际 %+v", sh)
	}

	// A 开定位 + 开轨迹：快照 locating=true 且带轨迹 ID。
	st.SetLocating("d1", true)
	if err := st.CreateLocationTrack(store.LocationTrack{ID: "tr1", TenantID: "t1", DeviceID: "d1",
		Status: store.TrackRecording, StartedAt: time.Now(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if sh := s.locationShareSnapshot("t1", "d1"); !sh.Locating || sh.TrackID != "tr1" {
		t.Fatalf("开启后快照应 locating=true trackId=tr1，实际 %+v", sh)
	}
	// 广播不 panic（无定位页连接时静默丢弃；tenant 空按设备记录查）。
	s.broadcastLocationShare("", "d1")
	s.broadcastLocationShare("t1", "d1")
	s.broadcastLocationShare("", "不存在的设备")

	// B 关定位（同时结束轨迹由 handleLocationControl 负责）：快照回全关。
	st.SetLocating("d1", false)
	tr, _ := st.LocationTrackByID("tr1")
	tr.Status = store.TrackFinished
	if err := st.UpdateLocationTrack(tr); err != nil {
		t.Fatal(err)
	}
	if sh := s.locationShareSnapshot("t1", "d1"); sh.Locating || sh.TrackID != "" {
		t.Fatalf("关闭后快照应 locating=false trackId 空，实际 %+v", sh)
	}

	// 只停轨迹不停定位：locating 保持 true、trackId 清空。
	st.SetLocating("d1", true)
	if sh := s.locationShareSnapshot("t1", "d1"); !sh.Locating || sh.TrackID != "" {
		t.Fatalf("停轨迹不停定位快照应 locating=true trackId 空，实际 %+v", sh)
	}
}

// 定位页消息统一推送：消息记序号进快照，另一浏览器按序号递增显示
// 同一条；跨租户不串消息。
func TestLocationMsgSyncSeq(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t1", Name: "d1", PubKeyB64: "pk1"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New()}
	s.noteLocationMsg("t1", "d1", "starting", "")
	sh := s.locationShareSnapshot("t1", "d1")
	if sh.MsgSeq != 1 || sh.MsgKind != "starting" {
		t.Fatalf("首条消息序号应为 1/starting，实际 %+v", sh)
	}
	s.noteLocationMsg("t1", "d1", "started", "")
	s.noteLocationMsg("t1", "d1", "track_stopped", "")
	sh = s.locationShareSnapshot("t1", "d1")
	if sh.MsgSeq != 3 || sh.MsgKind != "track_stopped" {
		t.Fatalf("消息序号应递增到 3/track_stopped，实际 %+v", sh)
	}
	if seq, kind, _ := s.locationMsgSnapshot("t2", "d1"); seq != 0 || kind != "" {
		t.Fatalf("跨租户不应看到消息，实际 seq=%d kind=%s", seq, kind)
	}
}
