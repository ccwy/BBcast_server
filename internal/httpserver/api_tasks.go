package httpserver

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// 待完成任务聚合：通知待发（DB pending）、安装推送未终态、设备期望值未确认
// （改名/开机自启/看门狗 pending）、证书/地址/显隐期望未生效、待更换证书。
// 只读聚合现有数据，不新增存储；点开任务弹窗时前端拉一次。

type pendingTask struct {
	Kind       string `json:"kind"`
	DeviceID   string `json:"deviceId,omitempty"`
	DeviceName string `json:"deviceName,omitempty"`
	Online     bool   `json:"online"`
	Title      string `json:"title,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Status     string `json:"status,omitempty"`
	Desired    *bool  `json:"desired,omitempty"`
	Actual     *bool  `json:"actual,omitempty"`
	Time       int64  `json:"time,omitempty"` // UnixMilli
}

func boolPtr(b bool) *bool { return &b }

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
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
		tasks = append(tasks, t)
	}

	// 通知待发（DB pending，重启不失效，上线投递）
	if recs, err := s.St.NotifyList(sess.TenantID); err == nil {
		for _, n := range recs {
			if n.Pending {
				add(pendingTask{Kind: "notify", DeviceID: n.DeviceID, Title: n.Title, Detail: n.Body, Time: n.Time})
			}
		}
	}

	// 安装推送未终态
	for _, p := range s.St.PushesByTenant(sess.TenantID) {
		switch p.Status {
		case store.PushInstalled, store.PushFailed, store.PushCanceled:
			continue
		}
		add(pendingTask{Kind: "push", DeviceID: p.DeviceID, Title: p.Name, Status: p.Status,
			Detail: p.Note, Time: p.CreatedAt.UnixMilli()})
	}

	// 待更换证书（已生成/上传未点更换）
	if s.Pki != nil {
		cur, pending, _ := s.Pki.Status()
		if pending != nil {
			add(pendingTask{Kind: "cert_pending", Title: pending.Name, Detail: pending.Fingerprint})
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
			add(pendingTask{Kind: "name_pending", DeviceID: d.ID, Detail: desired})
		}
		if d.AutoStartPending {
			add(pendingTask{Kind: "autostart_pending", DeviceID: d.ID, Desired: boolPtr(d.AutoStartDesired)})
		}
		if d.WatchdogsPending {
			add(pendingTask{Kind: "watchdogs_pending", DeviceID: d.ID})
		}

		// 显隐/地址期望未生效：在线比实际值（状态上报 dev 分片），
		// 离线无实际值，期望已设置即待上线同步。
		var actual struct {
			Dev struct {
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
		if d.AddrInputSet && (!online || (hasActual && actual.Dev.AddrInput != nil && *actual.Dev.AddrInput != d.AddrInputShow)) {
			t := pendingTask{Kind: "addr_input", DeviceID: d.ID, Desired: boolPtr(d.AddrInputShow)}
			if online {
				t.Actual = actual.Dev.AddrInput
			}
			add(t)
		}
		if d.CertPickSet && (!online || (hasActual && actual.Dev.CertPick != nil && *actual.Dev.CertPick != d.CertPickShow)) {
			t := pendingTask{Kind: "cert_pick", DeviceID: d.ID, Desired: boolPtr(d.CertPickShow)}
			if online {
				t.Actual = actual.Dev.CertPick
			}
			add(t)
		}
		if d.ServerAddr != "" && (!online || (hasActual && actual.Dev.ServerAddr != "" &&
			strings.TrimSuffix(actual.Dev.ServerAddr, "/") != strings.TrimSuffix(d.ServerAddr, "/"))) {
			add(pendingTask{Kind: "server_addr", DeviceID: d.ID, Detail: d.ServerAddr})
		}
	}

	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].Kind != tasks[j].Kind {
			return tasks[i].Kind < tasks[j].Kind
		}
		return tasks[i].Time > tasks[j].Time
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"tasks": tasks, "total": len(tasks),
	}})
}
