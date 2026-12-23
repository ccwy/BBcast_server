package httpserver

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// 待完成任务聚合：通知待发（DB pending）、安装推送未终态、设备期望值未确认
// （改名/开机自启/看门狗 pending）、诊断入口/证书/地址/显隐期望未生效、待更换证书。
// 只读聚合现有数据，不新增存储；点开任务弹窗时前端拉一次。

type pendingTask struct {
	Kind        string `json:"kind"`
	ID          string `json:"id,omitempty"` // notify/push 记录 ID，取消时定位
	Cancellable bool   `json:"cancellable"`
	// NoteKey 已生效无法撤回等明示文案的 i18n 键（不可取消时前端显示）
	NoteKey    string `json:"noteKey,omitempty"`
	DeviceID   string `json:"deviceId,omitempty"`
	DeviceName string `json:"deviceName,omitempty"`
	Online     bool   `json:"online"`
	Title      string `json:"title,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Status     string `json:"status,omitempty"`
	Desired    *bool  `json:"desired,omitempty"`
	Actual     *bool  `json:"actual,omitempty"`
	Time       int64  `json:"time,omitempty"` // UnixMilli
	// Source 发起页面标识（notify/install/devices/serveraddr/cert），
	// 前端拼 tab_<source> 显示页面名。任务种类与发起页面一一对应，
	// 由 taskSource 按 kind 派生，不另存。
	Source string `json:"source,omitempty"`
}

// taskSource 任务种类 → 发起页面：通知页发通知、安装页下发安装、
// 设备管理页改名/自启/看门狗/诊断入口、服务器地址页显隐与改址、
// 证书页证书显隐与更换。
func taskSource(kind string) string {
	switch kind {
	case "notify":
		return "notify"
	case "push":
		return "install"
	case "name_pending", "autostart_pending", "watchdogs_pending", "diag_entry", "calc_start_pending", "calc_password_pending":
		return "devices"
	case "addr_input", "server_addr":
		return "serveraddr"
	case "cert_pick", "cert_pending", "cert_stale":
		return "cert"
	}
	return ""
}

func boolPtr(b bool) *bool { return &b }

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tasks := s.collectTasks(sess)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"tasks": tasks, "total": len(tasks),
	}})
}

func (s *Server) collectTasks(sess *auth.Session) []pendingTask {
	devices := s.St.DevicesByTenant(sess.TenantID)
	byID := map[string]store.Device{}
	for _, d := range devices {
		if !d.Revoked {
			byID[d.ID] = d
		}
	}
	tasks := []pendingTask{}
	add := func(t pendingTask) {
		if t.DeviceID != "" {
			d, ok := byID[t.DeviceID]
			if !ok {
				return // 已删除/吊销设备不展示
			}
			t.DeviceName = d.Name
			t.Online = s.H.IsOnline(d.ID)
		}
		t.Source = taskSource(t.Kind)
		if t.Kind != "cert_stale" {
			t.Cancellable = true
		} else {
			// 证书已更换生效，过渡链不可撤回，离线设备上线自动追赶
			t.NoteKey = "tasks_cancel_cert_stale_note"
		}
		tasks = append(tasks, t)
	}

	// 通知待发（DB pending，重启不失效，上线投递）
	if recs, err := s.St.NotifyList(sess.TenantID); err == nil {
		for _, n := range recs {
			if n.Pending {
				add(pendingTask{Kind: "notify", ID: n.ID, DeviceID: n.DeviceID, Title: n.Title, Detail: n.Body, Time: n.Time})
			}
		}
	}

	// 安装推送未终态
	for _, p := range s.St.PushesByTenant(sess.TenantID) {
		switch p.Status {
		case store.PushInstalled, store.PushFailed, store.PushCanceled:
			continue
		}
		var pushTime int64
		if !p.CreatedAt.IsZero() {
			pushTime = p.CreatedAt.UnixMilli()
		}
		add(pendingTask{Kind: "push", ID: p.ID, DeviceID: p.DeviceID, Title: p.Name, Status: p.Status,
			Detail: p.Note, Time: pushTime})
	}

	// 待更换证书（已生成/上传未点更换）
	if s.Pki != nil {
		cur, pending, _ := s.Pki.Status()
		if pending != nil {
			var pendingTime int64
			for _, rec := range s.Pki.Records() {
				if rec.Fingerprint == pending.Fingerprint {
					pendingTime = rec.CreatedAt
					break
				}
			}
			add(pendingTask{Kind: "cert_pending", Title: pending.Name, Detail: pending.Fingerprint, Time: pendingTime})
		}
		// 已知未换到当前证书的设备（ack 指纹与当前不一致）
		if cur != nil {
			certAckMu.Lock()
			acks := make(map[string]certAck, len(certAcks))
			for id, a := range certAcks {
				acks[id] = a
			}
			certAckMu.Unlock()
			for id, a := range acks {
				if a.Fingerprint != cur.Fingerprint {
					add(pendingTask{Kind: "cert_stale", DeviceID: id, Time: a.Time})
				}
			}
		}
	}

	for _, d := range devices {
		if d.Revoked {
			continue
		}
		online := s.H.IsOnline(d.ID)
		if d.NamePending {
			desired := d.NameDesired
			if desired == "" {
				desired = d.Name
			}
			add(pendingTask{Kind: "name_pending", DeviceID: d.ID, Detail: desired, Time: d.PendingTime("name_pending")})
		}
		if d.AutoStartPending {
			add(pendingTask{Kind: "autostart_pending", DeviceID: d.ID, Desired: boolPtr(d.AutoStartDesired), Time: d.PendingTime("autostart_pending")})
		}
		if d.WatchdogsPending && len(store.ParseWatchdogs(d.Watchdogs)) > 0 {
			add(pendingTask{Kind: "watchdogs_pending", DeviceID: d.ID, Time: d.PendingTime("watchdogs_pending")})
		}
		if d.CalcStartPending {
			add(pendingTask{Kind: "calc_start_pending", DeviceID: d.ID, Desired: boolPtr(d.CalcStartDesired == 1), Time: d.PendingTime("calc_start_pending")})
		}
		if d.CalcPasswordPending {
			// 详情不带密码明文
			add(pendingTask{Kind: "calc_password_pending", DeviceID: d.ID, Time: d.PendingTime("calc_password_pending")})
		}

		// 显隐/地址期望未生效：只认管理员写入的 Pending（上报确认后清）。
		// 期望值本身长期保留、ServerAddr 还会被客户端上报自动回写，
		// 拿期望值判任务会让没操作/已生效的离线设备常驻误报。
		// 在线再比实际值：已匹配（确认帧未落库）不列。
		var actual struct {
			Diag *bool `json:"diag"`
			Dev  struct {
				AddrInput  *bool  `json:"addrInput"`
				CertPick   *bool  `json:"certPick"`
				ServerAddr string `json:"serverAddr"`
			} `json:"dev"`
		}
		hasActual := false
		if dc, ok := s.H.Get(d.ID); ok {
			s.demandStateWatch(sess.TenantID, d.ID, stateWatchAPIDemand, scopeDev)
			hasActual = json.Unmarshal(dc.State(), &actual) == nil
		}
		// 诊断入口：同上只认 Pending，默认隐藏/已确认不列。
		if d.DiagPending && (!online || !hasActual || actual.Diag == nil || *actual.Diag == d.DiagOff) {
			t := pendingTask{Kind: "diag_entry", DeviceID: d.ID, Desired: boolPtr(!d.DiagOff), Time: d.PendingTime("diag_entry")}
			if online {
				t.Actual = actual.Diag
			}
			add(t)
		}
		if d.AddrInputPending && (!online || !hasActual || actual.Dev.AddrInput == nil || *actual.Dev.AddrInput != d.AddrInputShow) {
			t := pendingTask{Kind: "addr_input", DeviceID: d.ID, Desired: boolPtr(d.AddrInputShow), Time: d.PendingTime("addr_input")}
			if online {
				t.Actual = actual.Dev.AddrInput
			}
			add(t)
		}
		if d.CertPickPending && (!online || !hasActual || actual.Dev.CertPick == nil || *actual.Dev.CertPick != d.CertPickShow) {
			t := pendingTask{Kind: "cert_pick", DeviceID: d.ID, Desired: boolPtr(d.CertPickShow), Time: d.PendingTime("cert_pick")}
			if online {
				t.Actual = actual.Dev.CertPick
			}
			add(t)
		}
		if d.ServerAddrPending && d.ServerAddr != "" && (!online || !hasActual || actual.Dev.ServerAddr == "" ||
			strings.TrimSuffix(actual.Dev.ServerAddr, "/") != strings.TrimSuffix(d.ServerAddr, "/")) {
			add(pendingTask{Kind: "server_addr", DeviceID: d.ID, Detail: d.ServerAddr, Time: d.PendingTime("server_addr")})
		}
	}

	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].Kind != tasks[j].Kind {
			return tasks[i].Kind < tasks[j].Kind
		}
		return tasks[i].Time > tasks[j].Time
	})
	return tasks
}

// 任务取消：通知待发删记录（真取消）；推送未终态置取消并下发 push_cancel；
// 期望值类清除 pending/期望（上线不再同步；已在设备生效的无法撤回，
// 下次握手 cfg 不再带该期望）；待更换证书删 pending 记录；
// cert_stale 已更换生效不可撤回，明示跳过。
type taskCancelReq struct {
	All      bool   `json:"all"`
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	DeviceID string `json:"deviceId"`
}

func (s *Server) handleTasksCancel(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req taskCancelReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	var targets []pendingTask
	if req.All {
		targets = s.collectTasks(sess)
	} else {
		targets = []pendingTask{{Kind: req.Kind, ID: req.ID, DeviceID: req.DeviceID}}
	}
	cancelled, skipped := 0, 0
	var firstErr error
	for _, t := range targets {
		applied, err := s.cancelTask(sess, t)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			skipped++
			continue
		}
		if applied {
			cancelled++
		} else {
			skipped++ // 已终态/已生效不可撤回/不存在
		}
	}
	if firstErr != nil && cancelled == 0 && !req.All {
		writeErr(w, http.StatusInternalServerError, firstErr.Error())
		return
	}
	if firstErr != nil {
		log.Printf("[任务] 取消部分失败 cancelled=%d skipped=%d err=%v", cancelled, skipped, firstErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"cancelled": cancelled, "skipped": skipped,
	}})
}

func (s *Server) cancelTask(sess *auth.Session, t pendingTask) (bool, error) {
	switch t.Kind {
	case "notify":
		// 只删待发记录，已投递的不动
		recs, err := s.St.NotifyList(sess.TenantID)
		if err != nil {
			return false, err
		}
		for _, n := range recs {
			if n.ID == t.ID && n.Pending {
				_, err := s.St.DeleteNotifyByIDs(sess.TenantID, []string{t.ID})
				return err == nil, err
			}
		}
		return false, nil
	case "push":
		rec, ok := s.St.PushByID(t.ID)
		if !ok || rec.TenantID != sess.TenantID {
			return false, nil
		}
		applied := false
		if err := s.St.UpdatePush(rec.ID, func(p *store.PushRecord) {
			if store.PushTerminal(p.Status) {
				return
			}
			p.Status = store.PushCanceled
			applied = true
		}); err != nil {
			return false, err
		}
		if !applied {
			return false, nil
		}
		os.Remove(pushPartPath(rec.ID))
		s.OnPushTerminal(rec.ID)
		// 离线取消帧丢失靠上线 replay 重发补偿
		_ = s.H.SendFrame(rec.DeviceID, map[string]any{"t": "cmd", "op": "push_cancel",
			"args": map[string]any{"pushId": rec.ID, "artifactId": rec.ArtifactID}})
		return true, nil
	case "cert_pending":
		if s.Pki == nil {
			return false, nil
		}
		_, pending, _ := s.Pki.Status()
		if pending == nil {
			return false, nil
		}
		// 删记录连带清 pending/，删后不能再点更换生效
		if err := s.Pki.DeleteRecord(pending.Fingerprint); err != nil {
			return false, err
		}
		return true, nil
	case "cert_stale":
		return false, nil // 已更换生效不可撤回
	case "name_pending", "autostart_pending", "watchdogs_pending",
		"diag_entry", "addr_input", "cert_pick", "server_addr", "calc_start_pending", "calc_password_pending":
		d, ok := s.St.DeviceByID(t.DeviceID)
		if !ok || d.TenantID != sess.TenantID || d.Revoked {
			return false, nil
		}
		applied := false
		err := s.St.UpdateDevice(t.DeviceID, func(d *store.Device) {
			switch t.Kind {
			case "name_pending":
				if d.NamePending {
					d.NamePending, d.NameDesired = false, ""
					applied = true
				}
			case "autostart_pending":
				if d.AutoStartPending {
					d.AutoStartPending = false
					applied = true
				}
			case "calc_start_pending":
				if d.CalcStartPending {
					// 取消待下发期望：期望恢复空=默认开启，握手不再下发，
					// 客户端保持当前状态，前端按上报实际值回显
					d.CalcStartDesired, d.CalcStartPending = -1, false
					applied = true
				}
			case "calc_password_pending":
				if d.CalcPasswordPending {
					// 取消待下发期望：期望恢复空=默认密码，握手不再下发，
					// 客户端保持当前密码，前端按上报实际值回显
					d.CalcPasswordDesired, d.CalcPasswordPending = "", false
					applied = true
				}
			case "watchdogs_pending":
				if d.WatchdogsPending {
					// cfg 每次握手都带期望子集，只清 pending 上线仍会下发
					d.WatchdogsPending, d.Watchdogs = false, ""
					applied = true
				}
			case "diag_entry":
				if d.DiagPending {
					// 清显式标记且 DiagOff=false：握手不再下发 diag，
					// 客户端保持当前显隐（已生效的不回滚）
					d.DiagSet, d.DiagOff, d.DiagPending = false, false, false
					applied = true
				}
			case "addr_input":
				if d.AddrInputPending {
					d.AddrInputSet, d.AddrInputPending = false, false
					applied = true
				}
			case "cert_pick":
				if d.CertPickPending {
					d.CertPickSet, d.CertPickPending = false, false
					applied = true
				}
			case "server_addr":
				if d.ServerAddrPending {
					// 清期望地址握手不再下发新址，客户端保持当前地址；
					// 已确认的 ServerAddr 是实际地址记录，不在此清。
					d.ServerAddr, d.ServerAddrPending = "", false
					applied = true
				}
			}
		})
		return applied, err
	}
	return false, nil
}
