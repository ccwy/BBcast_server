package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bbcast/server/internal/auth"
)

// 粘贴参数校验：模式/源路径/目标目录/任务 ID 任一无效明确 422/400，不下发设备。
func TestFilePasteValidation(t *testing.T) {
	s := &Server{}
	sess := &auth.Session{TenantID: "t", UserID: "u"}
	cases := []struct {
		body string
		code int
	}{
		{`{"id":"j1","mode":"delete","paths":["/sdcard/a.txt"],"dest":"/sdcard/Download"}`, http.StatusUnprocessableEntity},
		{`{"id":"j1","mode":"copy","paths":[],"dest":"/sdcard/Download"}`, http.StatusUnprocessableEntity},
		{`{"id":"j1","mode":"move","paths":["  "],"dest":"/sdcard/Download"}`, http.StatusUnprocessableEntity},
		{`{"id":"j1","mode":"copy","paths":["/sdcard/a.txt"],"dest":""}`, http.StatusUnprocessableEntity},
		{`{"id":"a/b","mode":"copy","paths":["/sdcard/a.txt"],"dest":"/sdcard/Download"}`, http.StatusBadRequest},
		{`not json`, http.StatusUnprocessableEntity},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/files/paste", strings.NewReader(c.body))
		rec := httptest.NewRecorder()
		s.handleFilePaste(rec, req, sess)
		if rec.Code != c.code {
			t.Fatalf("body=%s code=%d want=%d resp=%s", c.body, rec.Code, c.code, rec.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/files/paste", nil)
	rec := httptest.NewRecorder()
	s.handleFilePaste(rec, req, sess)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET code=%d want 405", rec.Code)
	}
}

// 粘贴异步任务轮询：kind=paste 发起会话返回逐项结果；同租户异会话
// 只看状态 mine=false、不看逐项结果。
func TestFilePasteProgress(t *testing.T) {
	sess := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	startRelayFetchJobFor("paste1", browserIdentityOf(sess), "files_paste", "d1", "a.txt")
	finishRelayFetchJob("paste1", true, map[string]any{
		"mode": "copy", "okCount": float64(1), "failCount": float64(1),
		"results": []any{
			map[string]any{"path": "/sdcard/a.txt", "ok": true, "dest": "/sdcard/Download/a.txt"},
			map[string]any{"path": "/sdcard/b.txt", "ok": false, "reason": "同名文件已存在"},
		},
	}, "")
	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=paste&id=paste1", nil)
	rec := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec, req, sess)
	var j struct {
		OK   bool `json:"ok"`
		Data struct {
			State  string `json:"state"`
			Result struct {
				OKCount   int `json:"okCount"`
				FailCount int `json:"failCount"`
				Results   []struct {
					OK     bool   `json:"ok"`
					Reason string `json:"reason"`
				} `json:"results"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil || !j.OK || j.Data.State != "done" ||
		j.Data.Result.OKCount != 1 || j.Data.Result.FailCount != 1 ||
		len(j.Data.Result.Results) != 2 || j.Data.Result.Results[1].Reason != "同名文件已存在" {
		t.Fatalf("paste progress = %+v err=%v body=%s", j, err, rec.Body.String())
	}
	other := &auth.Session{Token: "token-b", TenantID: "t", UserID: "u"}
	rec2 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec2, req, other)
	if strings.Contains(rec2.Body.String(), "同名文件已存在") {
		t.Fatal("同租户异会话不应看到粘贴逐项结果")
	}
	if !strings.Contains(rec2.Body.String(), `"state":"done"`) || !strings.Contains(rec2.Body.String(), `"mine":false`) {
		t.Fatalf("同租户异会话应看到状态 mine=false: %s", rec2.Body.String())
	}
}
