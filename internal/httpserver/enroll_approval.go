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
// 拒绝只删内存条目，客户端下次重试可重新申请（不落墓碑）。
// 客户端零改动：待审返回 403，客户端现有入网重试循环会持续重试，
// 批准后下一次重试命中已入网复用路径拿到 deviceId 正常握手上报。
// 服务端重启待审丢失，客户端重试自动重建申请。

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

// handleEnrollPendingList 待审列表（登录鉴权）：开关状态 + 待审申请。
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
	sort.Slice(items, func(i, j int) bool { return items[i]["firstAt"].(int64) < items[j]["firstAt"].(int64) })
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "approval": s.enrollApprovalOn(sess.TenantID),
		"canApprove": sess.Role == "owner", "pending": items,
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

// handleEnrollPendingDecide 批准/拒绝一条待审申请（owner）。
// 批准才落库；拒绝删内存条目，客户端重试可重新申请。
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
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.ID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	now := time.Now()
	s.enrollPendingMu.Lock()
	s.pruneEnrollPendingLocked(now)
	var found *enrollPending
	for _, p := range s.enrollPending {
		if enrollPendingID(p.dev.PubKeyB64) == req.ID {
			found = p
			break
		}
	}
	if found == nil {
		s.enrollPendingMu.Unlock()
		writeErr(w, http.StatusNotFound, "待审申请不存在或已过期")
		return
	}
	if !approve {
		delete(s.enrollPending, found.dev.PubKeyB64)
		s.enrollPendingMu.Unlock()
		s.St.Audit("enroll.reject", map[string]any{"tenantId": sess.TenantID, "name": found.dev.Name, "ip": found.ip})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	dev := found.dev
	s.enrollPendingMu.Unlock()
	dev.TenantID = sess.TenantID
	dev.CreatedAt, dev.LastSeen = now, now
	out, created, err := s.St.EnrollDevice(dev, maxDevicesPerTenant)
	if err != nil {
		switch err {
		case store.ErrDeviceLimit:
			// 保留待审条目，删掉不用的设备后可再批准。
			writeErr(w, http.StatusForbidden, "设备数量已达上限（500 台），请先删除不用的设备")
		case store.ErrDeviceRevoked:
			s.dropEnrollPending(dev.PubKeyB64)
			writeErr(w, http.StatusForbidden, "设备已被吊销，请联系管理员")
		default:
			writeErr(w, http.StatusInternalServerError, "创建设备失败")
		}
		return
	}
	s.dropEnrollPending(dev.PubKeyB64)
	if created {
		s.St.Audit("device.enroll", map[string]any{"tenantId": sess.TenantID, "deviceId": out.ID, "approved": true})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deviceId": out.ID})
}
