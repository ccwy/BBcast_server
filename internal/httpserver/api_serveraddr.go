package httpserver

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// normalizeServerAddr 校验并规范化服务端地址：限长 512、无空白/控制字符、
// scheme 仅 https（客户端第一层 TLS 系统信任校验，http/IP 过不了）、
// 无 userinfo/query/fragment、host 为合法域名（须含点、非 IP）、端口 1-65535。
func normalizeServerAddr(raw string) (string, bool) {
	t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if t == "" || len(t) > 512 {
		return "", false
	}
	for _, r := range t {
		if r <= 0x20 || r == 0x7f {
			return "", false
		}
	}
	if !strings.Contains(t, "://") {
		t = "https://" + t
	}
	u, err := url.Parse(t)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	host := u.Hostname()
	if host == "" || len(host) > 253 || net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return "", false
	}
	// 域名：标签为字母数字与连字符、不以连字符开头结尾、无空标签；末段不得全数字（防 IP 变体）。
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return "", false
			}
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return "", false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
	}
	return strings.TrimSuffix(t, "/"), true
}

// pruneServerAddrChanges 地址变更记录每租户只保留最近 500 条（store 无删除接口，
// 经其导出的 DB() 直接清理；设备反复翻地址不能把表写爆）。
func pruneServerAddrChanges(st *store.Store, tenantID string) {
	if st == nil || st.DB() == nil {
		return
	}
	_, _ = st.DB().Exec(`DELETE FROM server_addr_changes WHERE tenant_id=? AND id NOT IN
		(SELECT id FROM server_addr_changes WHERE tenant_id=? ORDER BY created_at DESC, id DESC LIMIT 500)`,
		tenantID, tenantID)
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
		All        bool   `json:"all"` // 全局下发：本租户全部未吊销设备
		AddrInput  *bool  `json:"addrInput"`
		ServerAddr string `json:"serverAddr"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if json.NewDecoder(r.Body).Decode(&req) != nil || (!req.All && req.ID == "") || len(req.ID) > 128 || len(req.ServerAddr) > 512 {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	// 先校验全部输入再落库：地址不合法时 addrInput 也不得先行写入造成半更新。
	addr := ""
	if strings.TrimSpace(req.ServerAddr) != "" {
		var valid bool
		addr, valid = normalizeServerAddr(req.ServerAddr)
		if !valid {
			writeErr(w, http.StatusUnprocessableEntity, "invalid server address")
			return
		}
	}
	if req.AddrInput == nil && addr == "" {
		writeErr(w, http.StatusUnprocessableEntity, "nothing to update")
		return
	}
	if req.All && req.AddrInput != nil && addr == "" {
		// 全局显隐：逐台落库+审计，在线立即推 cfg（带 force 清临时隐藏），离线握手 cfg 同步。
		// 落库失败不审计、不下发、不计 sent/offline；部分失败继续其余台，最后整体 500
		// 带计数，已成功不回滚；全局快照后被吊销的台剔除计数（同看门狗接口）。
		total, sent, offline, failed := 0, 0, 0, 0
		for _, d := range s.St.DevicesByTenant(sess.TenantID) {
			if d.Revoked {
				continue
			}
			total++
			applied := false
			err := s.St.UpdateDevice(d.ID, func(dv *store.Device) {
				if dv.Revoked {
					return
				}
				dv.AddrInputSet = true
				dv.AddrInputShow = *req.AddrInput
				applied = true
			})
			if err != nil || !applied {
				if err == nil {
					total--
					continue
				}
				failed++
				log.Printf("[地址] deviceId=%s 地址输入框显隐落库失败，未审计未下发: %v", d.ID, err)
				continue
			}
			s.St.Audit("device.addr_input", map[string]any{"deviceId": d.ID, "show": *req.AddrInput, "all": true})
			if dc, online := s.H.Get(d.ID); online && dc.Send(map[string]any{"t": "cfg", "data": map[string]any{"addrInput": *req.AddrInput, "addrInputForce": true}}) == nil {
				sent++
			} else {
				offline++
			}
		}
		log.Printf("[地址] 全局%s客户端地址输入框：共 %d 台，在线已下发 %d 台，离线下次连接生效 %d 台，失败 %d 台", map[bool]string{true: "显示", false: "隐藏"}[*req.AddrInput], total, sent, offline, failed)
		if failed > 0 {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "reason": "地址输入框显隐保存失败", "total": total, "sent": sent, "offline": offline, "failed": failed})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"total": total, "sent": sent, "offline": offline, "failed": 0}})
		return
	}
	if req.All {
		if addr == "" || req.AddrInput != nil {
			writeErr(w, http.StatusUnprocessableEntity, "nothing to update")
			return
		}
		// 全局下发：逐台落库+修改记录+审计，在线立即推 cfg 重连；
		// 离线保存新地址，设备下次连接本服务端握手时 cfg 重放下发。
		total, sent, offline, failed := 0, 0, 0, 0
		for _, d := range s.St.DevicesByTenant(sess.TenantID) {
			if d.Revoked {
				continue
			}
			total++
			old := d.ServerAddr
			applied := false
			err := s.St.UpdateDevice(d.ID, func(dv *store.Device) {
				if dv.Revoked {
					return
				}
				old = dv.ServerAddr // 锁内现值作变更记录旧址，不用快照
				dv.ServerAddr = addr
				dv.AddrInputSet = true
				dv.AddrInputShow = false
				applied = true
			})
			if err != nil || !applied {
				if err == nil {
					total--
					continue
				}
				failed++
				log.Printf("[地址] deviceId=%s 全局改址落库失败，未审计未下发: %v", d.ID, err)
				continue
			}
			if err := s.St.AddServerAddrChange(store.ServerAddrChange{TenantID: sess.TenantID, DeviceID: d.ID, OldAddr: old, NewAddr: addr, Source: "server", Actor: sess.UserID, CreatedAt: time.Now()}); err != nil {
				// 期望值已落库但变更记录失败：不审计、不下发、计失败报 500，
				// 离线握手仍会按库中新址下发，不假装全成功。
				failed++
				log.Printf("[地址] deviceId=%s 全局改址变更记录落库失败，未审计未下发: %v", d.ID, err)
				continue
			}
			s.St.Audit("device.server_addr", map[string]any{"deviceId": d.ID, "old": old, "new": addr, "all": true})
			if dc, online := s.H.Get(d.ID); online {
				if dc.Send(map[string]any{"t": "cfg", "data": map[string]any{"serverAddr": addr, "addrInput": false}}) == nil {
					sent++
				} else {
					offline++
				}
			} else {
				offline++
			}
		}
		pruneServerAddrChanges(s.St, sess.TenantID)
		log.Printf("[地址] 全局修改连接地址 -> %q：共 %d 台，在线已下发 %d 台，离线待下次连接下发 %d 台，失败 %d 台", addr, total, sent, offline, failed)
		if failed > 0 {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "reason": "全局修改连接地址保存失败", "total": total, "sent": sent, "offline": offline, "failed": failed})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"total": total, "sent": sent, "offline": offline, "failed": 0}})
		return
	}
	d, ok := s.St.DeviceByID(req.ID)
	if !ok || d.TenantID != sess.TenantID || d.Revoked {
		writeErr(w, http.StatusNotFound, "unknown device")
		return
	}
	data := map[string]any{}
	old := d.ServerAddr
	applied := false
	if err := s.St.UpdateDevice(req.ID, func(dv *store.Device) {
		if dv.Revoked {
			return
		}
		old = dv.ServerAddr
		if req.AddrInput != nil {
			dv.AddrInputSet = true
			dv.AddrInputShow = *req.AddrInput
		}
		if addr != "" {
			dv.ServerAddr = addr
			dv.AddrInputSet = true
			dv.AddrInputShow = false
		}
		applied = true
	}); err != nil || !applied {
		// 落库失败/并发吊销：不审计、不下发、不报成功（同看门狗接口）
		log.Printf("[地址] deviceId=%s 地址设置落库失败，未审计未下发: err=%v applied=%v", req.ID, err, applied)
		if err == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "unknown device", "failed": 1})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "reason": "地址设置保存失败", "failed": 1})
		}
		return
	}
	if req.AddrInput != nil {
		data["addrInput"] = *req.AddrInput
		// 地址页显式操作带 force：开启时客户端清掉确认保存后的临时隐藏重新显示；
		// 握手 cfg 重放不带 force，不顶掉临时隐藏
		data["addrInputForce"] = true
		s.St.Audit("device.addr_input", map[string]any{"deviceId": req.ID, "show": *req.AddrInput})
		log.Printf("[地址] deviceId=%s 服务端%s客户端地址输入框", req.ID, map[bool]string{true: "显示", false: "隐藏"}[*req.AddrInput])
	}
	if addr != "" {
		if err := s.St.AddServerAddrChange(store.ServerAddrChange{TenantID: sess.TenantID, DeviceID: req.ID, OldAddr: old, NewAddr: addr, Source: "server", Actor: sess.UserID, CreatedAt: time.Now()}); err != nil {
			// 期望值已落库但变更记录失败：不审计、不下发、报 500 不假装成功，
			// 握手仍会按库中新址下发。显隐审计在上方已记（该项本身已落库）。
			log.Printf("[地址] deviceId=%s 改址变更记录落库失败，未审计未下发: %v", req.ID, err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "reason": "地址变更记录保存失败", "failed": 1})
			return
		}
		pruneServerAddrChanges(s.St, sess.TenantID)
		s.St.Audit("device.server_addr", map[string]any{"deviceId": req.ID, "old": old, "new": addr})
		log.Printf("[地址] deviceId=%s 服务端修改连接地址：%q -> %q", req.ID, old, addr)
		data["serverAddr"] = addr
		data["addrInput"] = false
	}
	sent := false
	if dc, online := s.H.Get(req.ID); online {
		sent = dc.Send(map[string]any{"t": "cfg", "data": data}) == nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"sent": sent}})
}
