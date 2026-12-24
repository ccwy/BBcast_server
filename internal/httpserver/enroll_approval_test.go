package httpserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 入网审核：开关开新设备不落库进待审，批准后重试入网；拒绝写墓碑
// 永久拉黑、重试不进待审，黑名单解除后重试重新申请；开关关直接入网。
// 客户端零改动口径：待审/拉黑 403 触发重试。
func TestEnrollApprovalFlow(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New(), Pki: testCertPKI(t)}
	owner := &auth.Session{TenantID: "tenant-default", Role: "owner", UserID: "u1"}
	member := &auth.Session{TenantID: "tenant-default", Role: "member", UserID: "u2"}

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	enroll := func() (int, map[string]any) {
		body, _ := json.Marshal(map[string]any{
			"pubKey": pubB64, "name": "新设备", "brand": "B", "model": "M",
			"system": "Android 14", "sdk": 34, "appVer": "1.2.9",
			"certFingerprint": s.Pki.Fingerprint(),
		})
		w := httptest.NewRecorder()
		s.handleEnroll(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/enroll", strings.NewReader(string(body))))
		var j map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &j)
		return w.Code, j
	}
	pending := func(sess *auth.Session) (int, map[string]any) {
		w := httptest.NewRecorder()
		s.handleEnrollPendingList(w, httptest.NewRequest(http.MethodGet, "https://example.com/api/enroll-pending", nil), sess)
		var j map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &j)
		return w.Code, j
	}
	decide := func(sess *auth.Session, approve bool, id string) int {
		w := httptest.NewRecorder()
		s.handleEnrollPendingDecide(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/enroll-pending/x",
			strings.NewReader(`{"id":"`+id+`"}`)), sess, approve)
		return w.Code
	}

	// 默认关：直接入网（先用另一把公钥验证不回归）。
	pub2, _, _ := ed25519.GenerateKey(rand.Reader)
	body2, _ := json.Marshal(map[string]any{"pubKey": base64.StdEncoding.EncodeToString(pub2),
		"name": "老路径", "certFingerprint": s.Pki.Fingerprint()})
	w := httptest.NewRecorder()
	s.handleEnroll(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/enroll", strings.NewReader(string(body2))))
	if w.Code != http.StatusOK {
		t.Fatalf("开关默认关应直接入网，实际 %d %s", w.Code, w.Body.String())
	}

	// 开审核（member 不可开）。
	w = httptest.NewRecorder()
	s.handleEnrollApprovalToggle(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/enroll-approval", strings.NewReader(`{"on":true}`)), member)
	if w.Code != http.StatusForbidden {
		t.Fatalf("member 开审核应 403，实际 %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.handleEnrollApprovalToggle(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/enroll-approval", strings.NewReader(`{"on":true}`)), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("owner 开审核应 200，实际 %d %s", w.Code, w.Body.String())
	}

	// 新设备入网：403 待审、不落库；重试仍 403 且待审只一条。
	if code, _ := enroll(); code != http.StatusForbidden {
		t.Fatalf("待审入网应 403，实际 %d", code)
	}
	if _, ok := st.DeviceByPubKey("tenant-default", pubB64); ok {
		t.Fatal("审核前不应落库")
	}
	if code, _ := enroll(); code != http.StatusForbidden {
		t.Fatalf("待审重试应 403，实际 %d", code)
	}
	code, j := pending(owner)
	items, _ := j["pending"].([]any)
	if code != http.StatusOK || j["approval"] != true || len(items) != 1 {
		t.Fatalf("待审列表应 1 条且 approval=true，实际 %d %v", code, j)
	}
	id, _ := items[0].(map[string]any)["id"].(string)
	if id == "" {
		t.Fatal("待审条目缺 id")
	}

	// member 不可批准；owner 拒绝后写墓碑永久拉黑：待审清空、黑名单
	// 一条、重试 403 且不重新进待审。
	if c := decide(member, true, id); c != http.StatusForbidden {
		t.Fatalf("member 批准应 403，实际 %d", c)
	}
	if c := decide(owner, false, id); c != http.StatusOK {
		t.Fatalf("owner 拒绝应 200，实际 %d", c)
	}
	if _, j := pending(owner); len(j["pending"].([]any)) != 0 {
		t.Fatal("拒绝后待审应清空")
	}
	tomb, ok := st.DeviceByPubKey("tenant-default", pubB64)
	if !ok || !tomb.Revoked {
		t.Fatalf("拒绝后应落 revoked 墓碑，实际 ok=%v dev=%+v", ok, tomb)
	}
	_, j = pending(owner)
	blacklist, _ := j["blacklist"].([]any)
	if len(blacklist) != 1 || blacklist[0].(map[string]any)["id"] != tomb.ID ||
		blacklist[0].(map[string]any)["source"] != store.RevokedSourceEnrollRejected ||
		blacklist[0].(map[string]any)["lastSeen"] != float64(0) {
		t.Fatalf("黑名单应含入网拒绝墓碑一条且从未在线 lastSeen=0，实际 %v", j["blacklist"])
	}
	if code, _ := enroll(); code != http.StatusForbidden {
		t.Fatalf("拉黑后重试应 403，实际 %d", code)
	}
	if _, j := pending(owner); len(j["pending"].([]any)) != 0 {
		t.Fatal("拉黑后重试不应重新进待审")
	}

	// member 不可解除；owner 解除删墓碑后重试重新进待审。
	unblock := func(sess *auth.Session, devID string) int {
		w := httptest.NewRecorder()
		s.handleEnrollBlacklistUnblock(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/enroll-blacklist/unblock",
			strings.NewReader(`{"id":"`+devID+`"}`)), sess)
		return w.Code
	}
	if c := unblock(member, tomb.ID); c != http.StatusForbidden {
		t.Fatalf("member 解除黑名单应 403，实际 %d", c)
	}
	if c := unblock(owner, tomb.ID); c != http.StatusOK {
		t.Fatalf("owner 解除黑名单应 200，实际 %d", c)
	}
	if _, ok := st.DeviceByPubKey("tenant-default", pubB64); ok {
		t.Fatal("解除后墓碑行应删除")
	}
	if _, j := pending(owner); len(j["blacklist"].([]any)) != 0 {
		t.Fatal("解除后黑名单应清空")
	}
	if c := unblock(owner, tomb.ID); c != http.StatusNotFound {
		t.Fatalf("重复解除应 404，实际 %d", c)
	}
	if code, _ := enroll(); code != http.StatusForbidden {
		t.Fatalf("解除后重试应重新待审 403，实际 %d", code)
	}
	_, j = pending(owner)
	items, _ = j["pending"].([]any)
	if len(items) != 1 {
		t.Fatalf("解除后重试应重新进待审，实际 %v", j)
	}
	id, _ = items[0].(map[string]any)["id"].(string)

	// 批准落库；客户端下一次重试命中复用拿到 deviceId；待审清空。
	if c := decide(owner, true, id); c != http.StatusOK {
		t.Fatalf("owner 批准应 200，实际 %d", c)
	}
	dev, ok := st.DeviceByPubKey("tenant-default", pubB64)
	if !ok || dev.Revoked {
		t.Fatalf("批准后应落库，实际 ok=%v dev=%+v", ok, dev)
	}
	code, j = enroll()
	if code != http.StatusOK || j["deviceId"] != dev.ID {
		t.Fatalf("批准后重试应复用入网，实际 %d %v", code, j)
	}
	if _, j := pending(owner); len(j["pending"].([]any)) != 0 {
		t.Fatal("批准后待审应清空")
	}

	// 删除已入网设备：墓碑来源=device_deleted，与入网拒绝可区分；
	// 批量解除一次删多条，混入不存在 id 只记 failed 不整批失败。
	// 删除前记一次最后在线，黑名单弹窗应显示该真值。
	lastSeen := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	if err := st.SetDeviceOnline(dev.ID, true, lastSeen); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteDevice(dev.ID); err != nil {
		t.Fatal(err)
	}
	if got, ok := st.DeviceByID(dev.ID); !ok || !got.Revoked ||
		got.RevokedSource != store.RevokedSourceDeviceDeleted {
		t.Fatalf("删除设备墓碑来源应为 device_deleted，实际 %+v", got)
	}
	other, err := st.BlacklistDevice(store.Device{ID: "dev-blacklisted-2", TenantID: "tenant-default",
		Name: "被拒设备2", PubKeyB64: "pk-blacklisted-2"})
	if err != nil {
		t.Fatal(err)
	}
	if other.RevokedSource != store.RevokedSourceEnrollRejected {
		t.Fatalf("拉黑来源应为 enroll_rejected，实际 %+v", other)
	}
	// 黑名单按真拉黑时间倒序：删除设备墓碑的 revokedAt 是删除时刻
	// （不是原入网 createdAt）；显式旧/新拉黑时刻的墓碑应分别排尾/排首。
	if got, _ := st.DeviceByID(dev.ID); got.RevokedAt.IsZero() ||
		got.RevokedAt.Before(got.CreatedAt) {
		t.Fatalf("删除设备拉黑时间应为删除时刻，实际 created=%v revoked=%v", got.CreatedAt, got.RevokedAt)
	}
	oldTomb, err := st.BlacklistDevice(store.Device{ID: "dev-blacklisted-old", TenantID: "tenant-default",
		Name: "旧拉黑", PubKeyB64: "pk-blacklisted-old", CreatedAt: time.Now().Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	newTomb, err := st.BlacklistDevice(store.Device{ID: "dev-blacklisted-new", TenantID: "tenant-default",
		Name: "新拉黑", PubKeyB64: "pk-blacklisted-new", CreatedAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	_, j = pending(owner)
	blacklist, _ = j["blacklist"].([]any)
	if len(blacklist) != 4 ||
		blacklist[0].(map[string]any)["id"] != newTomb.ID ||
		blacklist[3].(map[string]any)["id"] != oldTomb.ID {
		t.Fatalf("黑名单应按拉黑时间倒序（新在前旧在后），实际 %v", j["blacklist"])
	}
	for i := 1; i < len(blacklist); i++ {
		prev := blacklist[i-1].(map[string]any)["revokedAt"].(float64)
		cur := blacklist[i].(map[string]any)["revokedAt"].(float64)
		if prev < cur {
			t.Fatalf("黑名单 revokedAt 应倒序，实际 %v", j["blacklist"])
		}
	}
	for _, e := range blacklist {
		m := e.(map[string]any)
		if m["id"] == dev.ID && m["lastSeen"] != float64(lastSeen.UnixMilli()) {
			t.Fatalf("删除设备黑名单 lastSeen 应为删除前最后在线，实际 %v", m)
		}
		if m["id"] == other.ID && m["lastSeen"] != float64(0) {
			t.Fatalf("入网拒绝黑名单 lastSeen 应为 0，实际 %v", m)
		}
	}
	batchBody, _ := json.Marshal(map[string]any{"ids": []string{dev.ID, other.ID, oldTomb.ID, newTomb.ID, dev.ID, "missing"}})
	w = httptest.NewRecorder()
	s.handleEnrollBlacklistUnblock(w, httptest.NewRequest(http.MethodPost,
		"https://example.com/api/enroll-blacklist/unblock", strings.NewReader(string(batchBody))), member)
	if w.Code != http.StatusForbidden {
		t.Fatalf("member 批量解除应 403，实际 %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.handleEnrollBlacklistUnblock(w, httptest.NewRequest(http.MethodPost,
		"https://example.com/api/enroll-blacklist/unblock", strings.NewReader(string(batchBody))), owner)
	var bj map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &bj)
	if w.Code != http.StatusOK || bj["unblocked"] != float64(4) || len(bj["failed"].([]any)) != 1 {
		t.Fatalf("批量解除应成功 4 条失败 1 条，实际 %d %v", w.Code, bj)
	}
	if _, ok := st.DeviceByID(dev.ID); ok {
		t.Fatal("批量解除后删除设备墓碑应删除")
	}
	if _, ok := st.DeviceByID(other.ID); ok {
		t.Fatal("批量解除后入网拒绝墓碑应删除")
	}

	// 待审按申请时间倒序；批量批准/拒绝逐条处理，混入重复/不存在 id
	// 只记 failed 不整批失败；member 批量不可操作。
	now := time.Now()
	s.enrollPending = map[string]*enrollPending{}
	for _, e := range []struct {
		pub string
		at  time.Time
	}{
		{"pk-pending-old", now.Add(-3 * time.Hour)},
		{"pk-pending-new", now.Add(-time.Hour)},
		{"pk-pending-mid", now.Add(-2 * time.Hour)},
		{"pk-pending-reject1", now.Add(-30 * time.Minute)},
		{"pk-pending-reject2", now.Add(-10 * time.Minute)},
	} {
		s.enrollPending[e.pub] = &enrollPending{
			dev: store.Device{Name: e.pub, PubKeyB64: e.pub}, ip: "10.0.0.1",
			firstAt: e.at, lastAt: e.at,
		}
	}
	_, j = pending(owner)
	items, _ = j["pending"].([]any)
	if len(items) != 5 ||
		items[0].(map[string]any)["name"] != "pk-pending-reject2" ||
		items[4].(map[string]any)["name"] != "pk-pending-old" {
		t.Fatalf("待审应按申请时间倒序（新在前旧在后），实际 %v", j["pending"])
	}
	for i := 1; i < len(items); i++ {
		prev := items[i-1].(map[string]any)["firstAt"].(float64)
		cur := items[i].(map[string]any)["firstAt"].(float64)
		if prev < cur {
			t.Fatalf("待审 firstAt 应倒序，实际 %v", j["pending"])
		}
	}
	batchDecide := func(sess *auth.Session, approve bool, ids []string) (int, map[string]any) {
		body, _ := json.Marshal(map[string]any{"ids": ids})
		w := httptest.NewRecorder()
		s.handleEnrollPendingDecide(w, httptest.NewRequest(http.MethodPost,
			"https://example.com/api/enroll-pending/x", strings.NewReader(string(body))), sess, approve)
		var bj map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &bj)
		return w.Code, bj
	}
	approveIDs := []string{enrollPendingID("pk-pending-old"), enrollPendingID("pk-pending-mid"),
		enrollPendingID("pk-pending-old"), "missing"}
	if c, _ := batchDecide(member, true, approveIDs); c != http.StatusForbidden {
		t.Fatalf("member 批量批准应 403，实际 %d", c)
	}
	if c, bj := batchDecide(owner, true, approveIDs); c != http.StatusOK ||
		bj["decided"] != float64(2) || len(bj["failed"].([]any)) != 1 {
		t.Fatalf("批量批准应成功 2 条失败 1 条，实际 %d %v", c, bj)
	}
	for _, pub := range []string{"pk-pending-old", "pk-pending-mid"} {
		if got, ok := st.DeviceByPubKey("tenant-default", pub); !ok || got.Revoked {
			t.Fatalf("批量批准后 %s 应落库，实际 ok=%v dev=%+v", pub, ok, got)
		}
	}
	rejectIDs := []string{enrollPendingID("pk-pending-reject1"), enrollPendingID("pk-pending-reject2"), "missing"}
	if c, _ := batchDecide(member, false, rejectIDs); c != http.StatusForbidden {
		t.Fatalf("member 批量拒绝应 403，实际 %d", c)
	}
	if c, bj := batchDecide(owner, false, rejectIDs); c != http.StatusOK ||
		bj["decided"] != float64(2) || len(bj["failed"].([]any)) != 1 {
		t.Fatalf("批量拒绝应成功 2 条失败 1 条，实际 %d %v", c, bj)
	}
	for _, pub := range []string{"pk-pending-reject1", "pk-pending-reject2"} {
		got, ok := st.DeviceByPubKey("tenant-default", pub)
		if !ok || !got.Revoked || got.RevokedSource != store.RevokedSourceEnrollRejected {
			t.Fatalf("批量拒绝后 %s 应落拉黑墓碑，实际 ok=%v dev=%+v", pub, ok, got)
		}
	}
	if _, j := pending(owner); len(j["pending"].([]any)) != 1 {
		t.Fatalf("批量处理后待审应只剩未选中的 1 条，实际 %v", j["pending"])
	}
}
