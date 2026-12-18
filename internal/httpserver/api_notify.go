package httpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// 通知管理：
//   - 设备通知栏消息走 relay（notify_list/notify_clear），服务端不存储（中转原则）。
//   - 服务端发送的通知记录存 SQLite（已投递+待发同表，重启不失效），供网页查看并远程关闭。
//   - 设备离线时发送的通知存待发（Pending），设备上线后由 DeliverPendingNotify 推送；
//     删除设备时记录随 DeleteDevice 事务级联删除。
//   - 弹窗允许复制/允许关闭是实时设置：默认值保存在客户端并随 state 上报，服务端内存按设备
//     首次同步上报值；网页修改后存内存并 relay notify_settings 给客户端保存生效。
type sentNotify struct {
	ID       string `json:"id"`
	DeviceID string `json:"deviceId"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Popup    bool   `json:"popup"`
	Bar      bool   `json:"bar"`
	Time     int64  `json:"time"`
	Closed   bool   `json:"closed"`
	// Pending 设备离线时存待发：true 表示尚未推送到设备，上线后投递并置 false。
	Pending bool `json:"pending,omitempty"`
}

// notifySettings 弹窗实时设置（服务端内存，按设备一份；客户端保存值为初始来源）。
type notifySettings struct {
	AllowCopy  bool `json:"allowCopy"`
	AllowClose bool `json:"allowClose"`
}

var (
	notifySettingsMu   sync.Mutex
	notifySettingsOpMu sync.Mutex
	notifySettingsMem  = map[string]notifySettings{}
)

// syncNotifySettingsFromState 客户端 state 上报后同步设置到服务端内存。
// 只在内存尚无该设备设置时同步（服务端重启后首次）；之后以网页修改为准，
// 避免修改后、客户端新 state 到达前被旧上报值覆盖回滚。
func (s *Server) syncNotifySettingsFromState(deviceID string) (notifySettings, bool) {
	notifySettingsMu.Lock()
	defer notifySettingsMu.Unlock()
	if cur, ok := notifySettingsMem[deviceID]; ok {
		return cur, true
	}
	dc, online := s.H.Get(deviceID)
	if online {
		var st struct {
			NotifySettings *notifySettings `json:"notifySettings"`
		}
		if json.Unmarshal(dc.State(), &st) == nil && st.NotifySettings != nil {
			notifySettingsMem[deviceID] = *st.NotifySettings
			return *st.NotifySettings, true
		}
	}
	return notifySettings{AllowCopy: true, AllowClose: true}, false
}

// handleNotifySettings GET 读当前设备弹窗设置（内存，首次从客户端上报同步）；
// POST 修改：存内存并 relay notify_settings 给客户端保存，立即生效。
func (s *Server) handleNotifySettings(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	deviceID, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	switch r.Method {
	case http.MethodGet:
		cur, synced := s.syncNotifySettingsFromState(deviceID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
			"allowCopy": cur.AllowCopy, "allowClose": cur.AllowClose, "synced": synced}})
	case http.MethodPost:
		var req struct {
			AllowCopy  *bool `json:"allowCopy"`
			AllowClose *bool `json:"allowClose"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil ||
			(req.AllowCopy == nil && req.AllowClose == nil) {
			writeErr(w, http.StatusUnprocessableEntity, "请求无效")
			return
		}
		notifySettingsOpMu.Lock()
		defer notifySettingsOpMu.Unlock()
		cur, _ := s.syncNotifySettingsFromState(deviceID)
		if req.AllowCopy != nil {
			cur.AllowCopy = *req.AllowCopy
		}
		if req.AllowClose != nil {
			cur.AllowClose = *req.AllowClose
		}
		res, code, reason := s.doRelay(r, sess, "notify_settings", map[string]any{
			"allowCopy": cur.AllowCopy, "allowClose": cur.AllowClose,
		}, 15000)
		if code != http.StatusOK {
			writeErr(w, code, reason)
			return
		}
		if !res.OK {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": res.Reason})
			return
		}
		notifySettingsMu.Lock()
		notifySettingsMem[deviceID] = cur
		notifySettingsMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
			"allowCopy": cur.AllowCopy, "allowClose": cur.AllowClose, "synced": true}})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

const sentNotifyMax = 200

// pendingNotifyMaxPerDevice 单设备待发上限：离线期间无限堆积会撑爆记录，超限明确报错不静默丢弃。
const pendingNotifyMaxPerDevice = 200

func (r sentNotify) toStore(tenantID string) store.NotifyRecord {
	return store.NotifyRecord{ID: r.ID, TenantID: tenantID, DeviceID: r.DeviceID, Title: r.Title,
		Body: r.Body, Popup: r.Popup, Bar: r.Bar, Time: r.Time, Closed: r.Closed, Pending: r.Pending}
}

func sentNotifyFromStore(r store.NotifyRecord) sentNotify {
	return sentNotify{ID: r.ID, DeviceID: r.DeviceID, Title: r.Title, Body: r.Body,
		Popup: r.Popup, Bar: r.Bar, Time: r.Time, Closed: r.Closed, Pending: r.Pending}
}

// addSentNotify 已投递记录落库；裁剪同租户已投递至 sentNotifyMax（待发不裁）。
func (s *Server) addSentNotify(tenantID string, rec sentNotify) error {
	_, err := s.St.CreateNotify(rec.toStore(tenantID), sentNotifyMax, pendingNotifyMaxPerDevice)
	return err
}

// queuePendingNotify 离线待发落库；该设备待发已达上限返回 false（调用方明确报错）。
func (s *Server) queuePendingNotify(tenantID string, rec sentNotify) (bool, error) {
	return s.St.CreateNotify(rec.toStore(tenantID), sentNotifyMax, pendingNotifyMaxPerDevice)
}

// oldestPendingNotify 取该设备最早一条待发，保证按发送顺序投递。
func (s *Server) oldestPendingNotify(deviceID string) (sentNotify, bool) {
	r, ok := s.St.OldestPendingNotify(deviceID)
	return sentNotifyFromStore(r), ok
}

// dropNotifySettings 删除设备时清其弹窗设置内存缓存。
func dropNotifySettings(deviceID string) {
	notifySettingsMu.Lock()
	delete(notifySettingsMem, deviceID)
	notifySettingsMu.Unlock()
}

var (
	notifyDeliverMu  sync.Mutex
	notifyDelivering = map[string]bool{}
)

// DeliverPendingNotify 设备上线后按发送顺序推送离线期间的待发通知（agent 上线回调注入）。
// 推送删除墓碑重发不在此（见函数内注释，已并入握手同步序列）。
// 投递失败（又掉线/超时/设备拒绝）保留待发等下次上线，不静默丢弃；
// 设备已确认但响应丢失时下次上线会重投，可能重复弹窗（至少一次投递）。
func (s *Server) DeliverPendingNotify(deviceID string) {
	// 推送删除墓碑不在此重发：已并入 agent 握手同步序列
	// （OnReplayPushes -> ReplayDeletedPushes，push_sync_done 标记帧
	// 之前同步入队）。此处是无序 goroutine，标记后迟到的 push_delete
	// 会破坏客户端「标记后无迟到 delete」的保证。
	notifyDeliverMu.Lock()
	if notifyDelivering[deviceID] {
		notifyDeliverMu.Unlock()
		return
	}
	notifyDelivering[deviceID] = true
	notifyDeliverMu.Unlock()
	defer func() {
		notifyDeliverMu.Lock()
		delete(notifyDelivering, deviceID)
		notifyDeliverMu.Unlock()
	}()
	for {
		if d, ok := s.St.DeviceByID(deviceID); !ok || d.Revoked {
			if n := s.St.DropPendingNotify(deviceID); n > 0 {
				log.Printf("[通知] 设备已删除/吊销，丢弃待发通知 %d 条 device=%s", n, deviceID)
			}
			return
		}
		rec, ok := s.oldestPendingNotify(deviceID)
		if !ok || !s.H.IsOnline(deviceID) {
			return
		}
		res, err := s.H.Request(context.Background(), deviceID, "notify_show", map[string]any{
			"id": rec.ID, "title": rec.Title, "body": rec.Body, "popup": rec.Popup, "bar": rec.Bar,
		}, 15*time.Second)
		if err != nil || !res.OK {
			log.Printf("[通知] 待发通知投递失败，保留等下次上线 id=%s device=%s err=%v reason=%s", rec.ID, deviceID, err, res.Reason)
			return
		}
		if err := s.St.MarkNotifyDelivered(rec.ID); err != nil {
			log.Printf("[通知] 待发投递成功但清 pending 失败，下次上线可能重投 id=%s err=%v", rec.ID, err)
		}
		log.Printf("[通知] 设备上线已推送待发通知 id=%s device=%s", rec.ID, deviceID)
	}
}

// 通知标题/正文限长与发送限频：弹窗直接打到设备屏幕，无限长+无限频可刷屏骚扰并撑爆记录。
const (
	notifyTitleMaxRunes = 200
	notifyBodyMaxRunes  = 2000
	notifySendMaxPerMin = 10
)

var (
	notifyRateMu   sync.Mutex
	notifyRateHits = map[string][]time.Time{}
)

// notifySendAllowed 按 租户+用户+设备 做 1 分钟滑动窗口限频；超限返回 false。
func notifySendAllowed(key string, now time.Time) bool {
	notifyRateMu.Lock()
	defer notifyRateMu.Unlock()
	cutoff := now.Add(-time.Minute)
	hits := notifyRateHits[key][:0]
	for _, t := range notifyRateHits[key] {
		if t.After(cutoff) {
			hits = append(hits, t)
		}
	}
	if len(hits) >= notifySendMaxPerMin {
		notifyRateHits[key] = hits
		return false
	}
	notifyRateHits[key] = append(hits, now)
	// 防 map 无界增长：键过多时清掉窗口外无命中的键。
	if len(notifyRateHits) > 4096 {
		for k, v := range notifyRateHits {
			alive := false
			for _, t := range v {
				if t.After(cutoff) {
					alive = true
					break
				}
			}
			if !alive {
				delete(notifyRateHits, k)
			}
		}
	}
	return true
}

func newNotifyID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// handleNotifyList 实时读取设备通知栏消息（relay notify_list）。
func (s *Server) handleNotifyList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "notify_list", map[string]any{"limit": queryLimit(r, 100, 200)}, 15000)
}

// handleNotifyClear 清理设备通知栏通知并清已读列表（relay notify_clear，设备端经监听服务取消系统通知）。
func (s *Server) handleNotifyClear(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	if len(req.Key) > 512 {
		writeErr(w, http.StatusUnprocessableEntity, "key 过长")
		return
	}
	s.relayData(w, r, sess, "notify_clear", map[string]any{"key": req.Key}, 15000)
}

// notifySendResult 单台设备的发送结果：多选/全部发送时逐台汇报，
// 在线已投递、离线已存待发、失败带原因，不因一台失败丢掉其他设备的结果。
type notifySendResult struct {
	DeviceID string      `json:"deviceId"`
	Queued   bool        `json:"queued,omitempty"`
	Item     *sentNotify `json:"item,omitempty"`
	Reason   string      `json:"reason,omitempty"`
	code     int
}

// handleNotifySend 发送通知到设备：可选弹窗/通知栏，记录落库。
// deviceIds 不传/为空发送全部（本租户未吊销）设备，可单选多选；
// 每台独立处理：在线直接投递，离线存待发（queued），上线后 DeliverPendingNotify 推送。
// 指定的设备不存在/不属于本租户/已吊销整体 404 不发送，不静默跳过。
func (s *Server) handleNotifySend(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Title     string   `json:"title"`
		Body      string   `json:"body"`
		Popup     *bool    `json:"popup"`
		Bar       *bool    `json:"bar"`
		DeviceIDs []string `json:"deviceIds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "请求无效")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Body = strings.TrimSpace(req.Body)
	if req.Title == "" && req.Body == "" {
		writeErr(w, http.StatusUnprocessableEntity, "标题和内容不能都为空")
		return
	}
	if len([]rune(req.Title)) > notifyTitleMaxRunes || len([]rune(req.Body)) > notifyBodyMaxRunes {
		writeErr(w, http.StatusUnprocessableEntity, "标题或内容过长")
		return
	}
	popup, bar := true, true
	if req.Popup != nil {
		popup = *req.Popup
	}
	if req.Bar != nil {
		bar = *req.Bar
	}
	if !popup && !bar {
		writeErr(w, http.StatusUnprocessableEntity, "弹窗和通知栏至少选一个")
		return
	}
	// 目标设备：未选择=全部；选择了逐个校验归属并去重，任一无效整体拒绝。
	var targets []string
	if len(req.DeviceIDs) == 0 {
		for _, d := range s.St.DevicesByTenant(sess.TenantID) {
			if !d.Revoked {
				targets = append(targets, d.ID)
			}
		}
	} else {
		seen := map[string]bool{}
		for _, id := range req.DeviceIDs {
			id = strings.TrimSpace(id)
			if id == "" || len(id) > 128 {
				writeErr(w, http.StatusUnprocessableEntity, "设备 ID 无效")
				return
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			d, ok := s.St.DeviceByID(id)
			if !ok || d.TenantID != sess.TenantID || d.Revoked {
				writeErr(w, http.StatusNotFound, "no device")
				return
			}
			targets = append(targets, id)
		}
	}
	if len(targets) == 0 {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	// 逐台并行投递：一台超时不拖住其他设备，结果保持目标顺序。
	results := make([]notifySendResult, len(targets))
	var wg sync.WaitGroup
	for i, deviceID := range targets {
		wg.Add(1)
		go func(i int, deviceID string) {
			defer wg.Done()
			results[i] = s.sendNotifyToDevice(r, sess.TenantID, deviceID, req.Title, req.Body, popup, bar)
		}(i, deviceID)
	}
	wg.Wait()
	items := make([]sentNotify, 0, len(results))
	queued, failed := 0, 0
	var firstFail *notifySendResult
	for i := range results {
		if results[i].Item != nil {
			items = append(items, *results[i].Item)
			if results[i].Queued {
				queued++
			}
		} else {
			failed++
			if firstFail == nil {
				firstFail = &results[i]
			}
		}
	}
	if len(items) == 0 && firstFail != nil {
		// 全部失败：按首个失败原因整体报错（单设备时与原行为一致）。
		if firstFail.code != http.StatusOK {
			writeErr(w, firstFail.code, firstFail.Reason)
		} else {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": firstFail.Reason})
		}
		return
	}
	data := map[string]any{
		"items": items, "results": results,
		"sent": len(items) - queued, "queuedCount": queued, "failed": failed,
		// 兼容单设备旧字段：queued 表示全部目标都离线待发。
		"queued": queued > 0 && queued == len(items),
	}
	if len(items) == 1 {
		data["item"] = items[0]
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
}

// sendNotifyToDevice 向单台设备发送：在线 relay 投递，离线/刚掉线存待发。
func (s *Server) sendNotifyToDevice(r *http.Request, tenantID, deviceID, title, body string, popup, bar bool) notifySendResult {
	id := newNotifyID()
	rec := sentNotify{ID: id, DeviceID: deviceID, Title: title, Body: body,
		Popup: popup, Bar: bar, Time: time.Now().UnixMilli()}
	if s.H.IsOnline(deviceID) {
		res, code, reason := s.relayTo(r, deviceID, "notify_show", map[string]any{
			"id": id, "title": title, "body": body, "popup": popup, "bar": bar,
		}, 15000)
		switch {
		case code == http.StatusOK && res.OK:
			if err := s.addSentNotify(tenantID, rec); err != nil {
				log.Printf("[通知] 已投递但记录落库失败 id=%s device=%s err=%v", id, deviceID, err)
				return notifySendResult{DeviceID: deviceID, Reason: "通知已发送但记录保存失败", code: http.StatusInternalServerError}
			}
			return notifySendResult{DeviceID: deviceID, Item: &rec}
		case code == http.StatusConflict && reason == "device offline":
			// 在线判定与 relay 之间刚掉线：与离线发送同等处理，存待发不报错。
		case code != http.StatusOK:
			return notifySendResult{DeviceID: deviceID, Reason: reason, code: code}
		default:
			return notifySendResult{DeviceID: deviceID, Reason: res.Reason, code: http.StatusOK}
		}
	}
	rec.Pending = true
	queued, err := s.queuePendingNotify(tenantID, rec)
	if err != nil {
		log.Printf("[通知] 待发落库失败 id=%s device=%s err=%v", id, deviceID, err)
		return notifySendResult{DeviceID: deviceID, Reason: "待发通知保存失败", code: http.StatusInternalServerError}
	}
	if !queued {
		return notifySendResult{DeviceID: deviceID, Reason: "待发通知过多，请等设备上线后再发送", code: http.StatusUnprocessableEntity}
	}
	log.Printf("[通知] 设备离线，通知存待发 id=%s device=%s", id, deviceID)
	return notifySendResult{DeviceID: deviceID, Queued: true, Item: &rec}
}

// handleNotifySent 已发送记录（落库，最新在前，本租户）。
func (s *Server) handleNotifySent(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rows, err := s.St.NotifyList(sess.TenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取通知记录失败")
		return
	}
	items := make([]sentNotify, 0, len(rows))
	for _, row := range rows {
		items = append(items, sentNotifyFromStore(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"items": items}})
}

// MarkNotifyClosed 客户端弹窗被用户关闭后标记落库记录 Closed（agent 回调注入）。
func (s *Server) MarkNotifyClosed(deviceID, id string) {
	if err := s.St.MarkNotifyClosedByDevice(deviceID, id); err != nil {
		log.Printf("[通知] 标记已关闭落库失败 id=%s device=%s err=%v", id, deviceID, err)
	}
}

// handleNotifyClose 远程关闭已发送通知的弹窗并撤通知栏（relay notify_close）。
// 尚未投递的待发通知直接取消队列，不 relay（设备离线也关得掉，上线不再推送）。
func (s *Server) handleNotifyClose(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" || len(req.ID) > 64 {
		writeErr(w, http.StatusUnprocessableEntity, "缺少通知 ID")
		return
	}
	cancelled, err := s.St.CancelPendingNotify(sess.TenantID, req.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取消待发通知失败")
		return
	}
	if cancelled {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"cancelled": true}})
		return
	}
	// 多设备发送后关闭必须发到记录所属设备，不能发到当前选中设备。
	deviceID, found := s.St.NotifyDeviceID(sess.TenantID, req.ID)
	if !found {
		writeErr(w, http.StatusNotFound, "通知记录不存在")
		return
	}
	res, code, reason := s.relayTo(r, deviceID, "notify_close", map[string]any{"id": req.ID}, 15000)
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": res.Reason})
		return
	}
	if err := s.St.MarkNotifyClosed(req.ID); err != nil {
		log.Printf("[通知] 远程关闭成功但标记落库失败 id=%s err=%v", req.ID, err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"cancelled": false}})
}

// handleNotifySentDelete 删除落库已发送记录（单条/批量，ids 数组）。
// 待发记录即队列本身，删除待发等于取消投递，上线不再推送。
func (s *Server) handleNotifySentDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || len(req.IDs) == 0 || len(req.IDs) > sentNotifyMax {
		writeErr(w, http.StatusUnprocessableEntity, "缺少通知 ID")
		return
	}
	for _, id := range req.IDs {
		if len(id) > 64 {
			writeErr(w, http.StatusUnprocessableEntity, "通知 ID 过长")
			return
		}
	}
	removed, err := s.St.DeleteNotifyByIDs(sess.TenantID, req.IDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "删除通知记录失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"removed": removed}})
}
