package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"bbcast/server/internal/auth"
)

func TestRelayUploadProgress(t *testing.T) {
	relayProgressMu.Lock()
	relayProgressByUpload = map[string]*relayUploadProgress{}
	relayProgressByArt = map[string]string{}
	relayProgressMu.Unlock()

	recordRelayUpload("up1", "browser:t\x00u", "art1", 1000)
	addRelayServed("art1", 400)
	addRelayServed("art1", 250)
	addRelayServed("unknown-art", 999) // 未登记制品忽略

	s := &Server{}
	sess := &auth.Session{TenantID: "t", UserID: "u"}
	req := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=upload&id=up1", nil)
	rec := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec, req, sess)
	var j struct {
		OK   bool `json:"ok"`
		Data struct {
			Active bool  `json:"active"`
			Served int64 `json:"served"`
			Size   int64 `json:"size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil || !j.OK || !j.Data.Active || j.Data.Served != 650 || j.Data.Size != 1000 {
		t.Fatalf("progress = %+v err=%v body=%s", j, err, rec.Body.String())
	}

	// 他人不能查
	other := &auth.Session{TenantID: "t", UserID: "other"}
	rec2 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec2, req, other)
	var j2 struct {
		Data struct {
			Active bool `json:"active"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &j2)
	if j2.Data.Active {
		t.Fatal("非上传者不应看到进度")
	}

	// 未登记（分片未收完）active=false
	req3 := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=upload&id=nope", nil)
	rec3 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec3, req3, sess)
	_ = json.Unmarshal(rec3.Body.Bytes(), &j2)
	if j2.Data.Active {
		t.Fatal("未登记上传应 active=false")
	}
}

func TestCountingWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	var total int64
	cw := &countingWriter{ResponseWriter: rec, onWrite: func(n int64) { total += n }}
	if _, err := cw.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := cw.Write([]byte("world!")); err != nil {
		t.Fatal(err)
	}
	if total != 11 || rec.Body.String() != "helloworld!" {
		t.Fatalf("total=%d body=%q", total, rec.Body.String())
	}
}

func TestLatestTask(t *testing.T) {
	st := newMediaLeaseStore()
	id1, _, _ := st.CreateTask("dev1", "files_fetch")
	st.Progress(id1, 100)
	id2, _, _ := st.CreateTask("dev1", "files_fetch")
	st.Progress(id2, 200)
	st.CreateTask("dev2", "files_fetch")
	st.CreateTask("dev1", "gallery_fetch")

	task, ok := st.LatestTask("dev1", "files_fetch")
	if !ok || task.ID != id2 || task.Received != 200 {
		t.Fatalf("latest = %+v ok=%v", task, ok)
	}
	if _, ok := st.LatestTask("devX", "files_fetch"); ok {
		t.Fatal("未知设备不应有任务")
	}
}
