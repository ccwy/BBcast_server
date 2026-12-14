package httpserver

import (
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/pki"
)

// 证书管理：生成自签（pending 不生效）→ 手动更换（热加载）→ WSS 下发在线设备。
// 离线已入网设备上线时 welcome 携带旧私钥签的过渡证明自动换证。
// 下发状态只存内存（重启后以设备重新确认/上线为准）。

type certAck struct {
	Fingerprint string
	Time        int64
}

var (
	certAckMu sync.Mutex
	certAcks  = map[string]certAck{}
)

// MarkCertRotated 客户端确认保存新证书（agent 回调）。
func MarkCertRotated(deviceID, fingerprint string) {
	certAckMu.Lock()
	certAcks[deviceID] = certAck{Fingerprint: fingerprint, Time: time.Now().UnixMilli()}
	certAckMu.Unlock()
}

func (s *Server) certStatus(sess *auth.Session) map[string]any {
	cur, pending, prev := s.Pki.Status()
	devices := []map[string]any{}
	for _, d := range s.St.DevicesByTenant(sess.TenantID) {
		if d.Revoked {
			continue
		}
		certAckMu.Lock()
		ack, hasAck := certAcks[d.ID]
		certAckMu.Unlock()
		rotated := hasAck && cur != nil && ack.Fingerprint == cur.Fingerprint
		devices = append(devices, map[string]any{
			"id": d.ID, "name": d.Name, "online": s.H.IsOnline(d.ID),
			"rotated": rotated, "ackTime": ack.Time,
		})
	}
	return map[string]any{
		"current": cur, "pending": pending, "previous": prev, "devices": devices,
	}
}

func (s *Server) handleCertStatus(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.certStatus(sess)})
}

func (s *Server) handleCertGenerate(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Years int `json:"years"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Years == 0 {
		req.Years = 10
	}
	if req.Years < 1 || req.Years > 50 {
		writeErr(w, http.StatusBadRequest, "证书年限须为1-50年")
		return
	}
	info, err := s.Pki.GeneratePending(req.Years)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成自签证书失败: "+err.Error())
		return
	}
	s.St.Audit("cert.generate", map[string]any{"tenantId": sess.TenantID, "fingerprint": info.Fingerprint, "years": req.Years})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.certStatus(sess)})
}

// pushCertRotate 把过渡链经已认证 WSS 下发给在线设备，客户端逐环验签后保存当前证书。
func (s *Server) pushCertRotate(sess *auth.Session, steps []pki.Step) int {
	chain := make([]map[string]string, 0, len(steps))
	for _, st := range steps {
		chain = append(chain, map[string]string{
			"cert": st.CertPEM, "sig": base64.StdEncoding.EncodeToString(st.Sig),
		})
	}
	sent := 0
	for _, dc := range s.H.TenantDevices(sess.TenantID) {
		err := dc.Send(map[string]any{
			"t":    "cert_rotate",
			"data": map[string]any{"chain": chain},
		})
		if err == nil {
			sent++
		}
	}
	log.Printf("[证书] 已向 %d 台在线设备下发换证指令（WSS）", sent)
	return sent
}

func (s *Server) handleCertRotate(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	steps, err := s.Pki.Rotate()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.St.Audit("cert.rotate", map[string]any{"tenantId": sess.TenantID, "fingerprint": s.Pki.Fingerprint()})
	sent := s.pushCertRotate(sess, steps)
	out := s.certStatus(sess)
	out["pushed"] = sent
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": out})
}

// handleCertPush 补发：对在线设备重发当前证书过渡证明（漏收/新上线手动触发）。
func (s *Server) handleCertPush(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	steps, ok := s.Pki.Transition()
	if !ok {
		writeErr(w, http.StatusBadRequest, "尚未换过证书，无过渡链可下发")
		return
	}
	sent := s.pushCertRotate(sess, steps)
	out := s.certStatus(sess)
	out["pushed"] = sent
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": out})
}
