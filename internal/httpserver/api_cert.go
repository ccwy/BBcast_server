package httpserver

import (
	"encoding/base64"
	"log"
	"net/http"
	"sync"
	"time"

	"bbcast/server/internal/auth"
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
	info, err := s.Pki.GeneratePending()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成自签证书失败: "+err.Error())
		return
	}
	s.St.Audit("cert.generate", map[string]any{"tenantId": sess.TenantID, "fingerprint": info.Fingerprint})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.certStatus(sess)})
}

// pushCertRotate 把新证书（旧私钥过渡签名）经已认证 WSS 下发给在线设备。
func (s *Server) pushCertRotate(sess *auth.Session, certPEM string, sig []byte) int {
	sent := 0
	for _, dc := range s.H.TenantDevices(sess.TenantID) {
		err := dc.Send(map[string]any{
			"t": "cert_rotate",
			"data": map[string]string{
				"cert": certPEM, "sig": base64.StdEncoding.EncodeToString(sig),
			},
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
	certPEM, sig, err := s.Pki.Rotate()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.St.Audit("cert.rotate", map[string]any{"tenantId": sess.TenantID, "fingerprint": s.Pki.Fingerprint()})
	sent := s.pushCertRotate(sess, certPEM, sig)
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
	certPEM, sig, ok := s.Pki.Transition()
	if !ok {
		writeErr(w, http.StatusBadRequest, "尚未换过证书，无过渡证明可下发")
		return
	}
	sent := s.pushCertRotate(sess, certPEM, sig)
	out := s.certStatus(sess)
	out["pushed"] = sent
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": out})
}
