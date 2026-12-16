package httpserver

import (
	"archive/zip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/pki"
	"bbcast/server/internal/store"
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

// MarkCertRotated 客户端确认保存新证书（agent 回调）。指纹格式非法不记录，
// 防日志注入/内存膨胀。
func MarkCertRotated(deviceID, fingerprint string) {
	if !pki.ValidFingerprint(fingerprint) {
		return
	}
	certAckMu.Lock()
	certAcks[deviceID] = certAck{Fingerprint: fingerprint, Time: time.Now().UnixMilli()}
	certAckMu.Unlock()
}

// dropCertAck 删除设备时清其换证确认内存状态。
func dropCertAck(deviceID string) {
	certAckMu.Lock()
	delete(certAcks, deviceID)
	certAckMu.Unlock()
}

// certOwnerOnly 证书 API 全部 owner-only；POST 另加同源校验防 CSRF：
// Origin 存在时 host 必须等于 r.Host，Sec-Fetch-Site=cross-site 拒绝；
// 非浏览器请求无 Origin 放行。
func certOwnerOnly(w http.ResponseWriter, r *http.Request, sess *auth.Session) bool {
	if sess == nil || sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "owner only")
		return false
	}
	if r.Method == http.MethodPost {
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			writeErr(w, http.StatusForbidden, "cross-site request rejected")
			return false
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
				writeErr(w, http.StatusForbidden, "cross-origin request rejected")
				return false
			}
		}
	}
	return true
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
		// 证书选择框实际显隐（客户端状态上报 dev.certPick）：导入后临时隐藏时实际为 false
		// 而服务端状态仍 true，前端按钮按实际渲染，点击才能再次开启；离线/未上报为 nil 回退服务端状态
		var certPickActual *bool
		if dc, online := s.H.Get(d.ID); online {
			var st struct {
				Dev struct {
					CertPick *bool `json:"certPick"`
				} `json:"dev"`
			}
			if json.Unmarshal(dc.State(), &st) == nil {
				certPickActual = st.Dev.CertPick
			}
		}
		devices = append(devices, map[string]any{
			"id": d.ID, "name": d.Name, "online": s.H.IsOnline(d.ID),
			"rotated": rotated, "ackTime": ack.Time,
			"certPickShow": d.CertPickShow, "certPickSet": d.CertPickSet, "certPickActual": certPickActual,
		})
	}
	return map[string]any{
		"current": cur, "pending": pending, "previous": prev, "devices": devices,
		"records": s.Pki.Records(),
	}
}

func (s *Server) handleCertStatus(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.certStatus(sess)})
}

// handleCertPick 控制客户端「证书选择框」显示/隐藏：落库 + 在线即时下发 cfg（带 force
// 清客户端导入后的临时隐藏），离线设备上线握手 cfg 同步。owner-only 同源，审计记录。
func (s *Server) handleCertPick(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID       string `json:"id"`
		All      bool   `json:"all"` // 全局下发：本租户全部未吊销设备
		CertPick *bool  `json:"certPick"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if json.NewDecoder(r.Body).Decode(&req) != nil || (!req.All && req.ID == "") || req.CertPick == nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	if req.All {
		// 逐台落库：失败（落库错误/并发吊销）不审计、不下发、不计 sent/offline。
		// 全局部分失败继续其余设备，最后整体 500 带计数，已成功不回滚；
		// 全局快照后被吊销的台剔除计数，不算失败（同看门狗接口）。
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
				dv.CertPickSet = true
				dv.CertPickShow = *req.CertPick
				applied = true
			})
			if err != nil || !applied {
				if err == nil {
					total-- // 全局快照后被吊销/删除：目标已不存在，剔除
					continue
				}
				failed++
				log.Printf("[证书] deviceId=%s 证书选择框显隐落库失败，未审计未下发: %v", d.ID, err)
				continue
			}
			s.St.Audit("device.cert_pick", map[string]any{"deviceId": d.ID, "show": *req.CertPick, "all": true})
			if dc, online := s.H.Get(d.ID); online && dc.Send(map[string]any{"t": "cfg", "data": map[string]any{"certPick": *req.CertPick, "certPickForce": true}}) == nil {
				sent++
			} else {
				offline++
			}
		}
		log.Printf("[证书] 全局%s客户端证书选择框：共 %d 台，在线已下发 %d 台，离线下次连接生效 %d 台，失败 %d 台", map[bool]string{true: "显示", false: "隐藏"}[*req.CertPick], total, sent, offline, failed)
		if failed > 0 {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "reason": "证书选择框显隐保存失败", "total": total, "sentCount": sent, "offline": offline, "failed": failed})
			return
		}
		out := s.certStatus(sess)
		out["total"], out["sentCount"], out["offline"], out["failed"] = total, sent, offline, 0
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": out})
		return
	}
	d, ok := s.St.DeviceByID(req.ID)
	if !ok || d.TenantID != sess.TenantID || d.Revoked {
		writeErr(w, http.StatusNotFound, "unknown device")
		return
	}
	applied := false
	if err := s.St.UpdateDevice(req.ID, func(dv *store.Device) {
		if dv.Revoked {
			return
		}
		dv.CertPickSet = true
		dv.CertPickShow = *req.CertPick
		applied = true
	}); err != nil || !applied {
		// 落库失败/并发吊销：不审计、不下发、不报成功（同看门狗接口）
		log.Printf("[证书] deviceId=%s 证书选择框显隐落库失败，未审计未下发: err=%v applied=%v", req.ID, err, applied)
		if err == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "unknown device", "failed": 1})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "reason": "证书选择框显隐保存失败", "failed": 1})
		}
		return
	}
	s.St.Audit("device.cert_pick", map[string]any{"deviceId": req.ID, "show": *req.CertPick})
	log.Printf("[证书] deviceId=%s 服务端%s客户端证书选择框", req.ID, map[bool]string{true: "显示", false: "隐藏"}[*req.CertPick])
	sent := false
	if dc, online := s.H.Get(req.ID); online {
		sent = dc.Send(map[string]any{"t": "cfg", "data": map[string]any{"certPick": *req.CertPick, "certPickForce": true}}) == nil
	}
	out := s.certStatus(sess)
	out["sent"] = sent
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": out})
}

func (s *Server) handleCertGenerate(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Years int    `json:"years"`
		Name  string `json:"name"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "请求体不合法")
		return
	}
	if req.Years == 0 {
		req.Years = 10
	}
	if req.Years < 1 || req.Years > 50 {
		writeErr(w, http.StatusBadRequest, "证书年限须为1-50年")
		return
	}
	info, err := s.Pki.GeneratePending(req.Years, req.Name)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, pki.ErrInvalidCertName) {
			code = http.StatusBadRequest
		} else if errors.Is(err, pki.ErrDuplicateCertName) {
			code = http.StatusConflict
		}
		writeErr(w, code, "生成自签证书失败: "+err.Error())
		return
	}
	s.St.Audit("cert.generate", map[string]any{"tenantId": sess.TenantID, "fingerprint": info.Fingerprint, "years": req.Years, "name": info.Name})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.certStatus(sess)})
}

func certRotateMsg(steps []pki.Step) map[string]any {
	chain := make([]map[string]string, 0, len(steps))
	for _, st := range steps {
		chain = append(chain, map[string]string{
			"cert": st.CertPEM, "sig": base64.StdEncoding.EncodeToString(st.Sig),
		})
	}
	return map[string]any{"t": "cert_rotate", "data": map[string]any{"chain": chain}}
}

// pushCertRotate 把过渡链经已认证 WSS 下发给在线设备，客户端逐环验签后保存当前证书。
func (s *Server) pushCertRotate(sess *auth.Session, steps []pki.Step) int {
	msg := certRotateMsg(steps)
	sent := 0
	for _, dc := range s.H.TenantDevices(sess.TenantID) {
		if dc.Send(msg) == nil {
			sent++
		}
	}
	log.Printf("[证书] 已向 %d 台在线设备下发换证指令（WSS）", sent)
	return sent
}

// pushCertRotateOne 只下发给指定一台设备。返回 sent/offline/send_failed 明示结果，
// 不静默当成功。调用方须已校验设备租户；此处再核连接租户防串发。
func (s *Server) pushCertRotateOne(sess *auth.Session, deviceID string, steps []pki.Step) string {
	dc, online := s.H.Get(deviceID)
	if !online || dc.TenantID != sess.TenantID {
		log.Printf("[证书] 单台补发未下发：deviceId=%s 离线", deviceID)
		return "offline"
	}
	if dc.Send(certRotateMsg(steps)) != nil {
		log.Printf("[证书] 单台补发未下发：deviceId=%s 连接异常", deviceID)
		return "send_failed"
	}
	log.Printf("[证书] 已向单台设备下发换证指令（WSS）：deviceId=%s", deviceID)
	return "sent"
}

func (s *Server) handleCertRotate(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Fingerprint string `json:"fingerprint"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "请求体不合法")
		return
	}
	var steps []pki.Step
	var err error
	if req.Fingerprint != "" {
		steps, err = s.Pki.RotateToRecord(req.Fingerprint)
	} else {
		steps, err = s.Pki.Rotate()
	}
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

// handleCertDeleteRecord 删除一条证书记录（使用中拒绝，PKI 层校验），owner-only 同源，审计记录。
func (s *Server) handleCertDeleteRecord(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Fingerprint string `json:"fingerprint"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不合法")
		return
	}
	if err := s.Pki.DeleteRecord(req.Fingerprint); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.St.Audit("cert.delete_record", map[string]any{"tenantId": sess.TenantID, "fingerprint": req.Fingerprint})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": s.certStatus(sess)})
}

// handleCertPush 补发：对在线设备重发当前证书过渡证明（漏收/新上线手动触发）。
// 请求体可选 {"deviceId":"..."}：带 deviceId 只补发该一台（校验租户/吊销，跨租户 404），
// 不带/为空补发全部在线设备。单台结果以 pushResult 明示 sent/offline/send_failed。
func (s *Server) handleCertPush(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		DeviceID string `json:"deviceId"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "请求体不合法")
		return
	}
	req.DeviceID = strings.TrimSpace(req.DeviceID)
	if req.DeviceID != "" {
		d, ok := s.St.DeviceByID(req.DeviceID)
		if !ok || d.TenantID != sess.TenantID || d.Revoked {
			writeErr(w, http.StatusNotFound, "unknown device")
			return
		}
	}
	steps, ok := s.Pki.Transition()
	if !ok {
		writeErr(w, http.StatusBadRequest, "尚未换过证书，无过渡链可下发")
		return
	}
	if req.DeviceID != "" {
		result := s.pushCertRotateOne(sess, req.DeviceID, steps)
		sent := 0
		if result == "sent" {
			sent = 1
		}
		s.St.Audit("cert.push", map[string]any{"tenantId": sess.TenantID, "deviceId": req.DeviceID,
			"fingerprint": s.Pki.Fingerprint(), "pushed": sent, "result": result})
		out := s.certStatus(sess)
		out["pushed"] = sent
		out["deviceId"] = req.DeviceID
		out["pushResult"] = result
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": out})
		return
	}
	sent := s.pushCertRotate(sess, steps)
	s.St.Audit("cert.push", map[string]any{"tenantId": sess.TenantID, "fingerprint": s.Pki.Fingerprint(), "pushed": sent})
	out := s.certStatus(sess)
	out["pushed"] = sent
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": out})
}

// handleCertUpload 上传用户在其他位置签发的证书+私钥（multipart 字段 cert/key，任意后缀，
// 按内容识别 PEM/DER、ECC/RSA），校验配对与有效期后存 pending，走手动更换+下发流程。
func (s *Server) handleCertUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "上传解析失败（证书与私钥合计上限 2MB）: "+err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
		fileCount := 0
		for _, files := range r.MultipartForm.File {
			fileCount += len(files)
		}
		if fileCount > 2 {
			writeErr(w, http.StatusBadRequest, "上传文件过多（仅证书与私钥两个文件）")
			return
		}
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

// handleCertDownload 证书+私钥打包 zip 下载（POST JSON which=current/pending/record，
// record 另带 fingerprint），owner-only 同源，审计记录。私钥随包下载，须妥善保管。
// 用 POST 而非 GET：GET 可被跨站 <img>/链接触发（CSRF 下载）且指纹进 URL 日志/历史。
func (s *Server) handleCertDownload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if !certOwnerOnly(w, r, sess) {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Which       string `json:"which"`
		Fingerprint string `json:"fingerprint"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		writeErr(w, http.StatusBadRequest, "请求体不合法")
		return
	}
	which := strings.TrimSpace(req.Which)
	fingerprint := strings.TrimSpace(req.Fingerprint)
	if which != "current" && which != "pending" && which != "record" {
		writeErr(w, http.StatusBadRequest, "which 不合法")
		return
	}
	if which == "record" && !pki.ValidFingerprint(fingerprint) {
		writeErr(w, http.StatusBadRequest, "证书指纹不合法")
		return
	}
	certPEM, keyPEM, ok := s.Pki.Bundle(which, fingerprint)
	if !ok {
		writeErr(w, http.StatusNotFound, "证书不存在")
		return
	}
	name := "bbcast-cert-" + which + ".zip"
	if which == "record" {
		name = "bbcast-cert-" + strings.ToLower(strings.ReplaceAll(fingerprint, ":", ""))[:12] + ".zip"
	}
	s.St.Audit("cert.download", map[string]any{"tenantId": sess.TenantID, "which": which, "fingerprint": fingerprint})
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	w.Header().Set("Cache-Control", "no-store")
	zw := zip.NewWriter(w)
	for _, f := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{{"server.crt", certPEM, 0o644}, {"server.key", keyPEM, 0o600}} {
		hdr := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		hdr.SetMode(f.mode)
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			log.Printf("[证书] 打包下载失败: %v", err)
			return
		}
		if _, err := fw.Write(f.data); err != nil {
			log.Printf("[证书] 打包下载失败: %v", err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		log.Printf("[证书] 打包下载失败: %v", err)
	}
}
