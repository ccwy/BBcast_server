package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 落库失败：证书选择框显隐、地址显隐/改址（单台+全局）、入网码
// 都返回 500 带 failed 计数、不报成功（关 DB 模拟写失败，同看门狗接口）。
func TestCertPickServerAddrPersistFailure(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p1", "p2"} {
		if err := st.CreateDevice(store.Device{ID: id, PubKeyB64: "pk" + id, TenantID: "t1", Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{St: st, H: hub.New(), Pki: testCertPKI(t)}
	owner := &auth.Session{TenantID: "t1", Role: "owner", UserID: "u1"}
	st.Close() // 之后落库必失败，设备快照仍在缓存

	for _, tc := range []struct {
		name string
		h    func(http.ResponseWriter, *http.Request, *auth.Session)
		path string
		body string
		want string
	}{
		{"单台证书显隐", s.handleCertPick, "/api/cert/pick", `{"id":"p1","certPick":true}`, `"failed":1`},
		{"全局证书显隐", s.handleCertPick, "/api/cert/pick", `{"all":true,"certPick":false}`, `"failed":2`},
		{"单台地址显隐", s.handleServerAddr, "/api/serveraddr", `{"id":"p1","addrInput":true}`, `"failed":1`},
		{"单台改址", s.handleServerAddr, "/api/serveraddr", `{"id":"p1","serverAddr":"https://new.example:23676"}`, `"failed":1`},
		{"全局地址显隐", s.handleServerAddr, "/api/serveraddr", `{"all":true,"addrInput":true}`, `"failed":2`},
		{"全局改址", s.handleServerAddr, "/api/serveraddr", `{"all":true,"serverAddr":"https://new.example:23676"}`, `"failed":2`},
		{"入网码", s.handleEnrollCodes, "/api/enroll-codes", `{}`, `"reason"`},
	} {
		w := httptest.NewRecorder()
		tc.h(w, httptest.NewRequest(http.MethodPost, "https://example.com"+tc.path, strings.NewReader(tc.body)), owner)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), tc.want) ||
			strings.Contains(w.Body.String(), `"ok":true`) || strings.Contains(w.Body.String(), `"code"`) {
			t.Fatalf("%s 落库失败应 500 不报成功，实际 %d %s", tc.name, w.Code, w.Body.String())
		}
	}
	// 缓存中的设备期望值未被失败写入污染
	if d, _ := st.DeviceByID("p1"); d.CertPickSet || d.AddrInputSet || d.ServerAddr != "" {
		t.Fatalf("落库失败不应改缓存期望值: %+v", d)
	}
}
