package httpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// 入网审核（独立模块）：开关 enroll.approval 开启时，新公钥入网不落库，
// 申请只存服务端内存待审表，管理员在设备页批准后才 EnrollDevice 落库；
// 拒绝则把申请写成 devices.revoked 墓碑永久拉黑（同一把公钥此后入网
// 一律 403、不再进待审），管理员在设备页黑名单区解除（删墓碑行）后
// 客户端下一次重试重新申请。删除已入网设备留下的吊销墓碑同列黑名单，
// 解除后同样可重新申请。
// 客户端零改动：待审/拉黑都返回 403，客户端现有入网重试循环会持续
// 重试，批准/解除后下一次重试命中复用或重新申请路径正常握手上报。
// 服务端重启待审丢失，客户端重试自动重建申请；黑名单落库不丢失。

const (
	enrollApprovalSettingKey = "enroll.approval"
	enrollPendingMax         = 100
	enrollPendingTTL         = 24 * time.Hour
)

type enrollPending struct {
	dev     store.Device // 待批准的设备草稿（批准时才落库）
	ip      string
	firstAt time.Time
	lastAt  time.Time
}

// enrollPendingID 待审条目对外标识：公钥哈希截断，不直接暴露完整公钥。
func enrollPendingID(pubKey string) string {
	sum := sha256.Sum256([]byte(pubKey))
	return hex.EncodeToString(sum[:8])
}

func (s *Server) enrollApprovalOn(tenant string) bool {
	v, ok := s.St.GetSetting(tenant, enrollApprovalSettingKey)
	return ok && v == "1"
}

// pruneEnrollPendingLocked 清理过期条目，调用方须持有 enrollPendingMu。
func (s *Server) pruneEnrollPendingLocked(now time.Time) {
	for k, p := range s.enrollPending {
		if now.Sub(p.lastAt) > enrollPendingTTL {
			delete(s.enrollPending, k)
		}
	}
}

// noteEnrollPending 记录/刷新一条待审申请。返回 (是否新建, 是否超上限拒绝)。
func (s *Server) noteEnrollPending(dev store.Device, ip string, now time.Time) (created, full bool) {
	s.enrollPendingMu.Lock()
	defer s.enrollPendingMu.Unlock()
	if s.enrollPending == nil {
		s.enrollPending = map[string]*enrollPending{}
	}
	s.pruneEnrollPendingLocked(now)
	if p, ok := s.enrollPending[dev.PubKeyB64]; ok {
		// 同公钥重试：刷新资料与最近申请时间，不占新名额。
		p.dev, p.ip, p.lastAt = dev, ip, now
		return false, false
	}
	if len(s.enrollPending) >= enrollPendingMax {
		return false, true
	}
	s.enrollPending[dev.PubKeyB64] = &enrollPending{dev: dev, ip: ip, firstAt: now, lastAt: now}
	return true, false
}

func (s *Server) dropEnrollPending(pubKey string) {
	s.enrollPendingMu.Lock()
	delete(s.enrollPending, pubKey)
	s.enrollPendingMu.Unlock()
}

// handleEnrollPendingList 待审列表（登录鉴权）：开关状态 + 待审申请 +
// 黑名单（本租户 revoked 墓碑：审核拒绝拉黑与删除设备吊销同列）。
func (s *Server) handleEnrollPendingList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	now := time.Now()
	s.enrollPendingMu.Lock()
	s.pruneEnrollPendingLocked(now)
	items := make([]map[string]any, 0, len(s.enrollPending))
	for _, p := range s.enrollPending {
		items = append(items, map[string]any{
			"id": enrollPendingID(p.dev.PubKeyB64), "name": p.dev.Name,
			"brand": p.dev.Brand, "model": p.dev.Model, "system": p.dev.System,
			"arch": p.dev.Arch, "sdk": p.dev.SDK, "appVer": p.dev.AppVer,
			"ip": p.ip, "firstAt": p.firstAt.UnixMilli(), "lastAt": p.lastAt.UnixMilli(),
		})
	}
	s.enrollPendingMu.Unlock()
	// 待审按申请时间（firstAt，页面展示的申请时间）倒序，最新申请在最前；
	// 同刻按最近重试时间/id 稳定排序。
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a["firstAt"].(int64) != b["firstAt"].(int64) {
			return a["firstAt"].(int64) > b["firstAt"].(int64)
		}
		if a["lastAt"].(int64) != b["lastAt"].(int64) {
			return a["lastAt"].(int64) > b["lastAt"].(int64)
		}
		return a["id"].(string) < b["id"].(string)
	})
	blacklist := make([]map[string]any, 0)
	for _, d := range s.St.DevicesByTenant(sess.TenantID) {
		if !d.Revoked {
			continue
		}
		var revokedAt, lastSeen int64
		if !d.RevokedAt.IsZero() {
			revokedAt = d.RevokedAt.UnixMilli()
		}
		// 最后在线：删除设备墓碑保留真值；入网拒绝从未入网在线，为 0，
		// 前端显示 -，不拿拉黑/申请时间冒充。
		if !d.LastSeen.IsZero() {
			lastSeen = d.LastSeen.UnixMilli()
		}
		blacklist = append(blacklist, map[string]any{
			"id": d.ID, "name": d.Name, "brand": d.Brand, "model": d.Model,
			"system": d.System, "arch": d.Arch, "sdk": d.SDK, "appVer": d.AppVer,
			"createdAt": d.CreatedAt.UnixMilli(), "revokedAt": revokedAt,
			"lastSeen": lastSeen, "source": d.RevokedSource,
		})
	}
	// 黑名单按真拉黑时间（revokedAt）倒序，最新拉黑在最前；旧记录无
	// 拉黑时间（0）排最后，不拿入网时间冒充。同刻按入网时间/id 稳定排序。
	sort.Slice(blacklist, func(i, j int) bool {
		a, b := blacklist[i], blacklist[j]
		if a["revokedAt"].(int64) != b["revokedAt"].(int64) {
			return a["revokedAt"].(int64) > b["revokedAt"].(int64)
		}
		if a["createdAt"].(int64) != b["createdAt"].(int64) {
			return a["createdAt"].(int64) > b["createdAt"].(int64)
		}
		return a["id"].(string) < b["id"].(string)
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "approval": s.enrollApprovalOn(sess.TenantID),
		"canApprove": sess.Role == "owner", "pending": items, "blacklist": blacklist,
	})
}

// handleEnrollApprovalToggle 开关入网审核（owner）。关时待审条目保留，
// 设备下次重试直接入网并清掉自己的条目；过期条目按 TTL 清理。
func (s *Server) handleEnrollApprovalToggle(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "owner only")
		return
	}
	var req struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	value := ""
	if req.On {
		value = "1"
	}
	if err := s.St.SetSetting(sess.TenantID, enrollApprovalSettingKey, value); err != nil {
		log.Printf("[入网审核] 保存开关失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "保存失败")
		return
	}
	s.St.Audit("enroll.approval.toggle", map[string]any{"tenantId": sess.TenantID, "on": req.On})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "approval": req.On})
}

// handleEnrollPendingDecide 批准/拒绝待审申请（owner，单条 id 或批量 ids）。
// 批准才落库入网；拒绝写 revoked 墓碑永久拉黑，黑名单区解除后
// 客户端重试才可重新申请。批量逐条处理，部分失败不整批失败。
func (s *Server) handleEnrollPendingDecide(w http.ResponseWriter, r *http.Request, sess *auth.Session, approve bool) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "owner only")
		return
	}
	var req struct {
		ID  string   `json:"id"`
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	batch := len(req.IDs) > 0
	ids := req.IDs
	if req.ID != "" {
		ids = append([]string{req.ID}, ids...)
	}
	// 去重保序，空 id 忽略；待审表上限 100，批量同限。
	seen := map[string]bool{}
	uniq := ids[:0]
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	ids = uniq
	if len(ids) == 0 || len(ids) > enrollPendingMax {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	decided, failed := 0, []string{}
	var deviceID string
	for _, id := range ids {
		outID, status, reason := s.decideEnrollPending(sess, id, approve)
		if status != http.StatusOK {
			if !batch {
				writeErr(w, status, reason)
				return
			}
			failed = append(failed, id)
			continue
		}
		decided++
		deviceID = outID
	}
	if !batch {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deviceId": deviceID})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "decided": decided, "failed": failed})
}

// decideEnrollPending 处理一条待审申请，返回 (deviceId, HTTP 状态, 失败原因)。
func (s *Server) decideEnrollPending(sess *auth.Session, id string, approve bool) (string, int, string) {
	now := time.Now()
	s.enrollPendingMu.Lock()
	s.pruneEnrollPendingLocked(now)
	var found *enrollPending
	for _, p := range s.enrollPending {
		if enrollPendingID(p.dev.PubKeyB64) == id {
			found = p
			break
		}
	}
	if found == nil {
		s.enrollPendingMu.Unlock()
		return "", http.StatusNotFound, "待审申请不存在或已过期"
	}
	dev := found.dev
	ip := found.ip
	name := found.dev.Name
	s.enrollPendingMu.Unlock()
	dev.TenantID = sess.TenantID
	dev.CreatedAt, dev.LastSeen = now, now
	if !approve {
		// 墓碑时刻 = 拉黑时刻，黑名单区展示。
		out, err := s.St.BlacklistDevice(dev)
		if err != nil {
			if err == store.ErrDeviceExists {
				// 并发批准已入网：待审条目已失效，清掉不误拉黑正常设备。
				s.dropEnrollPending(dev.PubKeyB64)
				return "", http.StatusConflict, "设备已入网，不能拉黑"
			}
			log.Printf("[入网审核] 拉黑落库失败: %v", err)
			return "", http.StatusInternalServerError, "拉黑失败，待审申请保留可重试"
		}
		s.dropEnrollPending(dev.PubKeyB64)
		s.St.Audit("enroll.reject", map[string]any{"tenantId": sess.TenantID, "deviceId": out.ID, "name": name, "ip": ip, "blacklisted": true})
		return out.ID, http.StatusOK, ""
	}
	out, created, err := s.St.EnrollDevice(dev, maxDevicesPerTenant)
	if err != nil {
		switch err {
		case store.ErrDeviceLimit:
			// 保留待审条目，删掉不用的设备后可再批准。
			return "", http.StatusForbidden, "设备数量已达上限（500 台），请先删除不用的设备"
		case store.ErrDeviceRevoked:
			s.dropEnrollPending(dev.PubKeyB64)
			return "", http.StatusForbidden, "设备已被吊销，请联系管理员"
		default:
			return "", http.StatusInternalServerError, "创建设备失败"
		}
	}
	s.dropEnrollPending(dev.PubKeyB64)
	if created {
		s.St.Audit("device.enroll", map[string]any{"tenantId": sess.TenantID, "deviceId": out.ID, "approved": true})
	}
	return out.ID, http.StatusOK, ""
}

// handleEnrollBlacklistUnblock 解除黑名单（owner，单条 id 或批量 ids）：删除 revoked 墓碑行，
// 同一把公钥下一次入网重试按新设备重新申请（审核开进待审、关直接入网）。
func (s *Server) handleEnrollBlacklistUnblock(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "owner only")
		return
	}
	var req struct {
		ID  string   `json:"id"`
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	ids := req.IDs
	if req.ID != "" {
		ids = append([]string{req.ID}, ids...)
	}
	// 去重保序，空 id 忽略；批量上限防滥用（黑名单量级远小于此）。
	seen := map[string]bool{}
	uniq := ids[:0]
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	ids = uniq
	if len(ids) == 0 || len(ids) > 500 {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	unblocked, failed := 0, []string{}
	for _, id := range ids {
		out, ok, err := s.St.RemoveRevokedDevice(sess.TenantID, id)
		if err != nil {
			log.Printf("[入网审核] 解除黑名单失败: %v", err)
			failed = append(failed, id)
			continue
		}
		if !ok {
			failed = append(failed, id)
			continue
		}
		unblocked++
		s.St.Audit("enroll.unblock", map[string]any{"tenantId": sess.TenantID, "deviceId": out.ID, "name": out.Name, "source": out.RevokedSource})
	}
	if unblocked == 0 {
		writeErr(w, http.StatusNotFound, "黑名单条目不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unblocked": unblocked, "failed": failed})
}
