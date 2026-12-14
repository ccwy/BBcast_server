package httpserver

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

func normalizeServerAddr(raw string) (string, bool) {
	t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if t == "" || len(t) > 512 || strings.ContainsAny(t, " \t\r\n") {
		return "", false
	}
	if !strings.Contains(t, "://") {
		t = "https://" + t
	}
	u, err := url.Parse(t)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return "", false
	}
	return strings.TrimSuffix(t, "/"), true
}

func (s *Server) handleServerAddr(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method == http.MethodGet {
		type item struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Online        bool   `json:"online"`
			ServerAddr    string `json:"serverAddr"`
			AddrInputShow bool   `json:"addrInputShow"`
			AddrInputSet  bool   `json:"addrInputSet"`
			// AddrInputActual 客户端当前实际是否显示（状态上报 dev.addrInput）：
			// 服务端开启后客户端点确认只临时隐藏，实际为 false 而 AddrInputShow 仍为 true，
			// 前端按钮按实际状态渲染，点击才能再次开启；离线/未上报为 nil，前端回退 AddrInputShow
			AddrInputActual *bool `json:"addrInputActual"`
		}
		items := []item{}
		for _, d := range s.St.DevicesByTenant(sess.TenantID) {
			if d.Revoked {
				continue
			}
			dc, online := s.H.Get(d.ID)
			var actual *bool
			if online {
				var st struct {
					Dev struct {
						AddrInput *bool `json:"addrInput"`
					} `json:"dev"`
				}
				if json.Unmarshal(dc.State(), &st) == nil {
					actual = st.Dev.AddrInput
				}
			}
			items = append(items, item{d.ID, d.Name, online, d.ServerAddr, d.AddrInputShow, d.AddrInputSet, actual})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"devices": items, "changes": s.St.ServerAddrChanges(sess.TenantID, 200)}})
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID         string `json:"id"`
		AddrInput  *bool  `json:"addrInput"`
		ServerAddr string `json:"serverAddr"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.ID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	d, ok := s.St.DeviceByID(req.ID)
	if !ok || d.TenantID != sess.TenantID || d.Revoked {
		writeErr(w, http.StatusNotFound, "unknown device")
		return
	}
	data := map[string]any{}
	if req.AddrInput != nil {
		_ = s.St.UpdateDevice(req.ID, func(dv *store.Device) { dv.AddrInputSet = true; dv.AddrInputShow = *req.AddrInput })
		data["addrInput"] = *req.AddrInput
		// 地址页显式操作带 force：开启时客户端清掉确认保存后的临时隐藏重新显示；
		// 握手 cfg 重放不带 force，不顶掉临时隐藏
		data["addrInputForce"] = true
		s.St.Audit("device.addr_input", map[string]any{"deviceId": req.ID, "show": *req.AddrInput})
		log.Printf("[地址] deviceId=%s 服务端%s客户端地址输入框", req.ID, map[bool]string{true: "显示", false: "隐藏"}[*req.AddrInput])
	}
	if strings.TrimSpace(req.ServerAddr) != "" {
		addr, valid := normalizeServerAddr(req.ServerAddr)
		if !valid {
			writeErr(w, http.StatusUnprocessableEntity, "invalid server address")
			return
		}
		old := d.ServerAddr
		_ = s.St.UpdateDevice(req.ID, func(dv *store.Device) {
			dv.ServerAddr = addr
			dv.AddrInputSet = true
			dv.AddrInputShow = false
		})
		_ = s.St.AddServerAddrChange(store.ServerAddrChange{TenantID: sess.TenantID, DeviceID: req.ID, OldAddr: old, NewAddr: addr, Source: "server", Actor: sess.UserID, CreatedAt: time.Now()})
		s.St.Audit("device.server_addr", map[string]any{"deviceId": req.ID, "old": old, "new": addr})
		log.Printf("[地址] deviceId=%s 服务端修改连接地址：%s -> %s", req.ID, old, addr)
		data["serverAddr"] = addr
		data["addrInput"] = false
	}
	if len(data) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "nothing to update")
		return
	}
	sent := false
	if dc, online := s.H.Get(req.ID); online {
		sent = dc.Send(map[string]any{"t": "cfg", "data": data}) == nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"sent": sent}})
}
