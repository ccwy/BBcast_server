package httpserver

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
)

// 通知管理：
//   - 设备通知栏消息走 relay（notify_list/notify_clear），服务端不存储（中转原则）。
//   - 服务端发送的通知记录只存内存（重启清空），供网页查看已发送并远程关闭。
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
}

var (
	sentMu         sync.Mutex
	sentNotifyList []sentNotify
)

// notifySettings 弹窗实时设置（服务端内存，按设备一份；客户端保存值为初始来源）。
type notifySettings struct {
	AllowCopy  bool `json:"allowCopy"`
	AllowClose bool `json:"allowClose"`
}

var (
	notifySettingsMu  sync.Mutex
	notifySettingsMem = map[string]notifySettings{}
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

// 通知标题/正文限长与发送限频：弹窗直接打到设备屏幕，无限长+无限频可刷屏骚扰并撑爆内存记录。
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

// handleNotifyClear 清理设备端已读取的通知列表（relay notify_clear，不删系统通知栏本身）。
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

// handleNotifySend 发送通知到当前设备：可选弹窗/通知栏，记录到内存已发送列表。
func (s *Server) handleNotifySend(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Popup *bool  `json:"popup"`
		Bar   *bool  `json:"bar"`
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
	deviceID, _ := s.currentDeviceID(sess)
	if !notifySendAllowed(sess.TenantID+"\x00"+sess.UserID+"\x00"+deviceID, time.Now()) {
		writeErr(w, http.StatusTooManyRequests, "发送过于频繁，请稍后再试")
		return
	}
	id := newNotifyID()
	res, code, reason := s.doRelay(r, sess, "notify_show", map[string]any{
		"id": id, "title": req.Title, "body": req.Body, "popup": popup, "bar": bar,
	}, 15000)
	if code != http.StatusOK {
		writeErr(w, code, reason)
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": res.Reason})
		return
	}
	rec := sentNotify{ID: id, DeviceID: deviceID, Title: req.Title, Body: req.Body,
		Popup: popup, Bar: bar, Time: time.Now().UnixMilli()}
	sentMu.Lock()
	sentNotifyList = append([]sentNotify{rec}, sentNotifyList...)
	if len(sentNotifyList) > sentNotifyMax {
		sentNotifyList = sentNotifyList[:sentNotifyMax]
	}
	sentMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"item": rec}})
}

// handleNotifySent 已发送记录（内存，最新在前）。
func (s *Server) handleNotifySent(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	sentMu.Lock()
	items := make([]sentNotify, len(sentNotifyList))
	copy(items, sentNotifyList)
	sentMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"items": items}})
}

// MarkNotifyClosed 客户端弹窗被用户关闭后标记内存已发送记录 Closed（agent 回调注入）。
func MarkNotifyClosed(deviceID, id string) {
	sentMu.Lock()
	defer sentMu.Unlock()
	for i := range sentNotifyList {
		if sentNotifyList[i].ID == id && sentNotifyList[i].DeviceID == deviceID {
			sentNotifyList[i].Closed = true
		}
	}
}

// handleNotifyClose 远程关闭已发送通知的弹窗并撤通知栏（relay notify_close）。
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
	if !s.relayData(w, r, sess, "notify_close", map[string]any{"id": req.ID}, 15000) {
		return
	}
	sentMu.Lock()
	for i := range sentNotifyList {
		if sentNotifyList[i].ID == req.ID {
			sentNotifyList[i].Closed = true
		}
	}
	sentMu.Unlock()
}

// handleNotifySentDelete 删除内存已发送记录（单条/批量，ids 数组）。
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
	del := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		del[id] = true
	}
	sentMu.Lock()
	kept := sentNotifyList[:0]
	removed := 0
	for _, it := range sentNotifyList {
		if del[it.ID] {
			removed++
			continue
		}
		kept = append(kept, it)
	}
	sentNotifyList = kept
	sentMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"removed": removed}})
}
