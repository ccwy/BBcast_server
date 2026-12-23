package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/store"
)

// 任务聚合：通知待发、安装未终态、期望 pending、离线显隐/地址期望都进列表；
// 已终态推送与已投递通知不进。
func TestHandleTasksAggregates(t *testing.T) {
	s, sess := notifyTestServer(t, true)
	if _, err := s.St.CreateNotify(store.NotifyRecord{
		ID: "n1", TenantID: "t1", DeviceID: "d1", Title: "标题", Body: "待发", Pending: true, Time: 1000,
	}, 200, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := s.St.CreateNotify(store.NotifyRecord{
		ID: "n2", TenantID: "t1", DeviceID: "d1", Body: "已投递", Time: 2000,
	}, 200, 200); err != nil {
		t.Fatal(err)
	}
	if err := s.St.CreatePush(store.PushRecord{
		ID: "p1", TenantID: "t1", DeviceID: "d1", Name: "a.apk", Status: store.PushWaiting, CreatedAt: time.UnixMilli(3000),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.St.CreatePush(store.PushRecord{
		ID: "p2", TenantID: "t1", DeviceID: "d1", Name: "b.apk", Status: store.PushInstalled,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.St.UpdateDevice("d1", func(d *store.Device) {
		d.NamePending = true
		d.NameDesired = "新名"
		d.AutoStartPending = true
		d.AutoStartDesired = true
		d.WatchdogsPending, d.Watchdogs = true, `{"keepAlive":false}`
		d.DiagSet, d.DiagOff, d.DiagPending = true, false, true
		d.AddrInputSet, d.AddrInputPending = true, true
		d.AddrInputShow = true
		d.CertPickSet, d.CertPickPending = true, true
		d.ServerAddr = "https://example.com:23676"
		d.ServerAddrPending = true
	}); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.handleTasks(w, httptest.NewRequest(http.MethodGet, "https://example.com/api/tasks", nil), sess)
	if w.Code != http.StatusOK {
		t.Fatalf("任务聚合应 200，实际 %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			Tasks []pendingTask `json:"tasks"`
			Total int           `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]pendingTask{}
	for _, task := range resp.Data.Tasks {
		kinds[task.Kind] = task
		if task.DeviceID == "d1" && (task.DeviceName != "dev1" || task.Online) {
			t.Fatalf("设备名/在线状态不对: %+v", task)
		}
	}
	for _, kind := range []string{"notify", "push", "name_pending", "autostart_pending",
		"watchdogs_pending", "diag_entry", "addr_input", "cert_pick", "server_addr"} {
		if _, ok := kinds[kind]; !ok {
			t.Fatalf("缺任务 kind=%s，实际 %s", kind, w.Body.String())
		}
	}
	if resp.Data.Total != 9 || len(resp.Data.Tasks) != 9 {
		t.Fatalf("应 9 条（已终态/已投递不进），实际 %s", w.Body.String())
	}
	for kind, task := range kinds {
		if task.Time <= 0 {
			t.Fatalf("任务 %s 缺时间列时刻: %+v", kind, task)
		}
	}
	wantSource := map[string]string{
		"notify": "notify", "push": "install",
		"name_pending": "devices", "autostart_pending": "devices",
		"watchdogs_pending": "devices", "diag_entry": "devices",
		"addr_input": "serveraddr", "server_addr": "serveraddr",
		"cert_pick": "cert",
	}
	for kind, want := range wantSource {
		if kinds[kind].Source != want {
			t.Fatalf("任务 %s 来源页面应 %s，实际 %+v", kind, want, kinds[kind])
		}
	}
	if taskSource("cert_pending") != "cert" || taskSource("cert_stale") != "cert" {
		t.Fatal("证书类任务来源页面应 cert")
	}
	if kinds["notify"].Detail != "待发" || kinds["push"].Status != store.PushWaiting {
		t.Fatalf("通知/推送详情不对: %+v %+v", kinds["notify"], kinds["push"])
	}
}

// 取消全部：通知待发删、推送取消、期望清除；已投递通知不动。
func TestHandleTasksCancelAll(t *testing.T) {
	s, sess := notifyTestServer(t, true)
	if _, err := s.St.CreateNotify(store.NotifyRecord{
		ID: "n1", TenantID: "t1", DeviceID: "d1", Body: "待发", Pending: true, Time: 1000,
	}, 200, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := s.St.CreateNotify(store.NotifyRecord{
		ID: "n2", TenantID: "t1", DeviceID: "d1", Body: "已投递", Time: 2000,
	}, 200, 200); err != nil {
		t.Fatal(err)
	}
	if err := s.St.CreatePush(store.PushRecord{
		ID: "p1", TenantID: "t1", DeviceID: "d1", Name: "a.apk", Status: store.PushWaiting,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.St.UpdateDevice("d1", func(d *store.Device) {
		d.NamePending, d.NameDesired = true, "新名"
		d.AutoStartPending = true
		d.WatchdogsPending, d.Watchdogs = true, `{"keepAlive":false}`
		d.DiagSet, d.DiagOff, d.DiagPending = true, true, true
		d.AddrInputSet, d.CertPickSet = true, true
		d.AddrInputPending, d.CertPickPending = true, true
		d.ServerAddr = "https://example.com:23676"
		d.ServerAddrPending = true
	}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleTasksCancel(w, httptest.NewRequest(http.MethodPost,
		"https://example.com/api/tasks/cancel", strings.NewReader(`{"all":true}`)), sess)
	if w.Code != http.StatusOK {
		t.Fatalf("取消全部应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if tasks := s.collectTasks(sess); len(tasks) != 0 {
		t.Fatalf("取消后应无任务，实际 %+v", tasks)
	}
	recs, err := s.St.NotifyList("t1")
	if err != nil || len(recs) != 1 || recs[0].ID != "n2" {
		t.Fatalf("已投递通知应保留，实际 %+v err=%v", recs, err)
	}
	if p, ok := s.St.PushByID("p1"); !ok || p.Status != store.PushCanceled {
		t.Fatalf("推送应已取消，实际 %+v", p)
	}
}

// 误报回归：期望值已生效（Pending 已清）或 ServerAddr 由客户端上报自动回写、
// 管理员从未操作时，离线设备不进任务列表。
func TestHandleTasksNoFalsePositiveOffline(t *testing.T) {
	s, sess := notifyTestServer(t, true)
	if err := s.St.UpdateDevice("d1", func(d *store.Device) {
		d.DiagSet, d.DiagOff = true, false
		d.AddrInputSet, d.AddrInputShow = true, false
		d.CertPickSet, d.CertPickShow = true, false
		d.ServerAddr = "https://example.com:23676"
	}); err != nil {
		t.Fatal(err)
	}
	if tasks := s.collectTasks(sess); len(tasks) != 0 {
		t.Fatalf("已生效期望离线不应进任务，实际 %+v", tasks)
	}
}
