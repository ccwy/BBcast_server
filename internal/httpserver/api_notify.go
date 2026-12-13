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
// - 设备通知栏消息走 relay（notify_list/notify_clear），服务端不存储（中转原则）。
// - 服务端发送的通知记录只存内存（重启清空），供网页查看已发送并远程关闭。
type sentNotify struct {
	ID         string `json:"id"`
	DeviceID   string `json:"deviceId"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Popup      bool   `json:"popup"`
	Bar        bool   `json:"bar"`
	AllowCopy  bool   `json:"allowCopy"`
	AllowClose bool   `json:"allowClose"`
	Time       int64  `json:"time"`
	Closed     bool   `json:"closed"`
}

var (
	sentMu         sync.Mutex
	sentNotifyList []sentNotify
)

const sentNotifyMax = 200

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
	s.relayData(w, r, sess, "notify_clear", map[string]any{"key": req.Key}, 15000)
}

// handleNotifySend 发送通知到当前设备：可选弹窗/通知栏，记录到内存已发送列表。
func (s *Server) handleNotifySend(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Title      string `json:"title"`
		Body       string `json:"body"`
		Popup      *bool  `json:"popup"`
		Bar        *bool  `json:"bar"`
		AllowCopy  *bool  `json:"allowCopy"`
		AllowClose *bool  `json:"allowClose"`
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
	popup, bar, allowCopy, allowClose := true, true, true, true
	if req.Popup != nil {
		popup = *req.Popup
	}
	if req.Bar != nil {
		bar = *req.Bar
	}
	if req.AllowCopy != nil {
		allowCopy = *req.AllowCopy
	}
	if req.AllowClose != nil {
		allowClose = *req.AllowClose
	}
	if !popup && !bar {
		writeErr(w, http.StatusUnprocessableEntity, "弹窗和通知栏至少选一个")
		return
	}
	deviceID, _ := s.currentDeviceID(sess)
	id := newNotifyID()
	res, code, reason := s.doRelay(r, sess, "notify_show", map[string]any{
		"id": id, "title": req.Title, "body": req.Body, "popup": popup, "bar": bar, "allowCopy": allowCopy, "allowClose": allowClose,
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
		Popup: popup, Bar: bar, AllowCopy: allowCopy, AllowClose: allowClose, Time: time.Now().UnixMilli()}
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

// handleNotifyClose 远程关闭已发送通知的弹窗并撤通知栏（relay notify_close）。
func (s *Server) handleNotifyClose(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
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
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || len(req.IDs) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "缺少通知 ID")
		return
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
