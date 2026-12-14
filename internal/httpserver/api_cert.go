package httpserver

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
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

// handleCertUpload 上传用户在其他位置签发的证书+私钥（multipart 字段 cert/key，任意后缀，
// 按内容识别 PEM/DER、ECC/RSA），校验配对与有效期后存 pending，走手动更换+下发流程。
func (s *Server) handleCertUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "上传解析失败（证书与私钥合计上限 2MB）: "+err.Error())
		return
	}
	certBytes, err := readUploadFile(r, "cert")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	keyBytes, err := readUploadFile(r, "key")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := s.Pki.UploadPending(certBytes, keyBytes)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.St.Audit("cert.upload", map[string]any{"tenantId": sess.TenantID, "fingerprint": info.Fingerprint})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.certStatus(sess)})
}

func readUploadFile(r *http.Request, field string) ([]byte, error) {
	f, _, err := r.FormFile(field)
	if err != nil {
		return nil, fmt.Errorf("缺少%s文件", map[string]string{"cert": "证书", "key": "私钥"}[field])
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("上传文件为空")
	}
	if len(b) > 1<<20 {
		return nil, fmt.Errorf("上传文件过大（上限 1MB）")
	}
	return b, nil
}
