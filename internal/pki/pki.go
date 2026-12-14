package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// 证书目录布局：
//   - 根目录：当前证书/私钥（文件名任意，后缀任意，按内容识别 PEM/DER）
//   - pending/：前端生成的新自签证书，未点击更换前不生效
//   - history/NNNNNN/：历次更换前的旧证书/私钥（按更换顺序），仅用于给离线已入网客户端签过渡链
//
// 换证信任链：旧私钥对新证书 DER 签名，客户端用已信任的旧公钥验签后才保存新证书。
// 这样离线设备上线时即使 welcome 已是新私钥签名，也能凭过渡证明完成换证。
type material struct {
	cert        *x509.Certificate
	certPEM     []byte
	keyPEM      []byte
	certPath    string
	keyPath     string
	fingerprint string
	tls         tls.Certificate
	priv        crypto.Signer
}

type PKI struct {
	mu      sync.RWMutex
	dir     string
	cur     *material
	history []*material
	pending *material
}

// Step 过渡链一环：CertPEM 由上一环证书的私钥签名（第一环由客户端当前信任证书的私钥签）。
type Step struct {
	CertPEM string
	Sig     []byte
}

// Info 证书摘要，供前端展示。
type Info struct {
	Subject     string   `json:"subject"`
	Issuer      string   `json:"issuer"`
	Serial      string   `json:"serial"`
	NotBefore   int64    `json:"notBefore"`
	NotAfter    int64    `json:"notAfter"`
	Fingerprint string   `json:"fingerprint"`
	DNSNames    []string `json:"dnsNames"`
}

func (m *material) info() *Info {
	if m == nil {
		return nil
	}
	return &Info{
		Subject: m.cert.Subject.String(), Issuer: m.cert.Issuer.String(),
		Serial:    m.cert.SerialNumber.Text(16),
		NotBefore: m.cert.NotBefore.UnixMilli(), NotAfter: m.cert.NotAfter.UnixMilli(),
		Fingerprint: m.fingerprint, DNSNames: m.cert.DNSNames,
	}
}

// Ensure 加载当前证书，并顺带加载 pending/previous（存在时）。
// 当前证书缺失/不配对仍拒绝启动，绝不静默生成覆盖。
func Ensure(dir string) (*PKI, error) {
	cur, err := loadMaterial(dir)
	if err != nil {
		log.Printf("[证书] 加载失败: %v", err)
		return nil, err
	}
	p := &PKI{dir: dir, cur: cur}
	if entries, err := os.ReadDir(filepath.Join(dir, "history")); err == nil {
		names := []string{}
		for _, e := range entries {
			if e.IsDir() {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			if m, err := loadMaterial(filepath.Join(dir, "history", name)); err == nil {
				p.history = append(p.history, m)
			}
		}
	}
	if len(p.history) == 0 {
		if m, err := loadMaterial(filepath.Join(dir, "previous")); err == nil {
			p.history = append(p.history, m)
		}
	}
	if m, err := loadMaterial(filepath.Join(dir, "pending")); err == nil {
		p.pending = m
	}
	p.logLoaded()
	return p, nil
}

func (p *PKI) Fingerprint() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cur.fingerprint
}

func (p *PKI) CertPath() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cur.certPath
}

// GetCertificate TLS 热加载：每次握手取当前证书，更换后新连接立即生效。
func (p *PKI) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	c := p.cur.tls
	return &c, nil
}

// Sign 当前私钥签名（welcome 身份证明）。
func (p *PKI) Sign(nonce []byte) ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return signData(p.cur.priv, nonce)
}

func signData(priv crypto.Signer, data []byte) ([]byte, error) {
	if priv == nil {
		return nil, fmt.Errorf("服务端私钥不可用")
	}
	h := sha256.Sum256(data)
	return priv.Sign(rand.Reader, h[:], crypto.SHA256)
}

// Transition 离线换证过渡链：从最早的旧证书逐环签到当前证书。
// 离线期间连换多次的设备，凭链逐环验签即可追上当前证书；从未换证时 ok=false。
func (p *PKI) Transition() ([]Step, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.transitionLocked()
}

func (p *PKI) transitionLocked() ([]Step, bool) {
	if len(p.history) == 0 || p.history[len(p.history)-1].fingerprint == p.cur.fingerprint {
		return nil, false
	}
	certs := append(append([]*material{}, p.history[1:]...), p.cur)
	steps := make([]Step, 0, len(certs))
	for i, m := range certs {
		sig, err := signData(p.history[i].priv, m.cert.Raw)
		if err != nil {
			return nil, false
		}
		steps = append(steps, Step{CertPEM: string(m.certPEM), Sig: sig})
	}
	return steps, true
}

// Status 当前/待更换/上一张证书摘要。
func (p *PKI) Status() (cur, pending, prev *Info) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.history) > 0 {
		prev = p.history[len(p.history)-1].info()
	}
	return p.cur.info(), p.pending.info(), prev
}

// GeneratePending 生成指定年限自签证书放 pending/，不替换当前证书。
// 复制当前证书 Subject 与 SAN，保证域名/IP 不变。
func (p *PKI) GeneratePending(years int) (*Info, error) {
	if years < 1 || years > 50 {
		return nil, fmt.Errorf("证书年限须为1-50年")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               p.cur.cert.Subject,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(years, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              p.cur.cert.DNSNames,
		IPAddresses:           p.cur.cert.IPAddresses,
	}
	if tpl.Subject.CommonName == "" && len(tpl.DNSNames) == 0 {
		tpl.Subject = pkix.Name{CommonName: "BB Cast", Organization: []string{"BB Cast"}}
		tpl.DNSNames = []string{"localhost"}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	pk8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(p.dir, "pending")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk8})
	if err := os.WriteFile(filepath.Join(dir, "server.crt"), certPEM, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "server.key"), keyPEM, 0o600); err != nil {
		return nil, err
	}
	m, err := loadMaterial(dir)
	if err != nil {
		return nil, err
	}
	p.pending = m
	log.Printf("[证书] 已生成待更换自签证书（有效期%d年）指纹=%s，未生效", years, m.fingerprint)
	return m.info(), nil
}

// Rotate 把 pending 换成当前证书：旧的存入 history/，新连接 TLS 与 welcome 签名立即用新证书。
// 返回完整过渡链，供在线客户端下发（离线设备上线时 welcome 同样携带）。
func (p *PKI) Rotate() (steps []Step, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		return nil, fmt.Errorf("没有待更换证书，请先生成")
	}
	old := p.cur
	// 历次旧证书按更换顺序存 history/NNNNNN/（含本次的 old），过渡链重启后仍完整
	chain := append(append([]*material{}, p.history...), old)
	for i, m := range chain {
		histDir := filepath.Join(p.dir, "history", fmt.Sprintf("%06d", i+1))
		if err := os.MkdirAll(histDir, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(histDir, "server.crt"), m.certPEM, 0o644); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(histDir, "server.key"), m.keyPEM, 0o600); err != nil {
			return nil, err
		}
	}
	// 新证书写根目录（统一 server.crt/server.key），删旧的异名文件避免残留私钥
	if err := os.WriteFile(filepath.Join(p.dir, "server.crt"), p.pending.certPEM, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(p.dir, "server.key"), p.pending.keyPEM, 0o600); err != nil {
		return nil, err
	}
	for _, f := range []string{old.certPath, old.keyPath} {
		base := filepath.Base(f)
		if base != "server.crt" && base != "server.key" {
			_ = os.Remove(f)
		}
	}
	// 旧的 server.cer 若存在会与新 server.crt 并存，扫描优先 server.crt，但删掉免混淆
	if old.certPath != filepath.Join(p.dir, "server.crt") {
		_ = os.Remove(old.certPath)
	}
	p.history = chain
	p.cur = p.pending
	p.cur.certPath = filepath.Join(p.dir, "server.crt")
	p.cur.keyPath = filepath.Join(p.dir, "server.key")
	p.pending = nil
	_ = os.RemoveAll(filepath.Join(p.dir, "pending"))
	log.Printf("[证书] 已更换并热加载，新指纹=%s，旧证书保留作离线换证过渡链", p.cur.fingerprint)
	steps, _ = p.transitionLocked()
	return steps, nil
}

func (p *PKI) logLoaded() {
	m := p.cur
	log.Printf("[证书] 已加载 %s 与 %s，配对校验通过，指纹=%s 到期=%s",
		m.certPath, m.keyPath, m.fingerprint, m.cert.NotAfter.Format("2006-01-02"))
	if len(p.history) > 0 {
		log.Printf("[证书] 存在 %d 张历史证书，离线已入网设备上线可凭过渡链自动换证", len(p.history))
	}
	if p.pending != nil {
		log.Printf("[证书] 存在待更换证书（未生效），可在证书页点击更换")
	}
}

// loadMaterial 按内容扫描目录：任意后缀（cer/crt/pem/key/der 等），PEM 或 DER 都识别。
// 证书与私钥按公钥配对；优先 server.* 文件名。
func loadMaterial(dir string) (*material, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("证书目录 %s 不可读: %w", dir, err)
	}
	type cand struct {
		path string
		cert *x509.Certificate
		key  crypto.Signer
	}
	var certs, keys []cand
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool {
		pi := strings.HasPrefix(names[i], "server.")
		pj := strings.HasPrefix(names[j], "server.")
		if pi != pj {
			return pi
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		path := filepath.Join(dir, name)
		b, err := os.ReadFile(path)
		if err != nil || len(b) == 0 || len(b) > 1<<20 {
			continue
		}
		if c, err := parseCertBytes(b); err == nil {
			certs = append(certs, cand{path: path, cert: c})
			continue
		}
		if k, err := parsePrivateKeyBytes(b); err == nil {
			keys = append(keys, cand{path: path, key: k})
		}
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("目录 %s 没有可识别的证书（PEM/DER 内容，cer/crt/pem 等后缀均可）", dir)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("目录 %s 没有可识别的私钥（PEM/DER 内容，key 等后缀均可，未加密）", dir)
	}
	for _, c := range certs {
		for _, k := range keys {
			if checkPair(c.cert, k.key) != nil {
				continue
			}
			certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw})
			pk8, err := x509.MarshalPKCS8PrivateKey(k.key)
			if err != nil {
				continue
			}
			keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk8})
			tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(c.cert.Raw)
			return &material{
				cert: c.cert, certPEM: certPEM, keyPEM: keyPEM,
				certPath: c.path, keyPath: k.path,
				fingerprint: fingerprint(sum[:]), tls: tlsCert, priv: k.key,
			}, nil
		}
	}
	return nil, fmt.Errorf("目录 %s 证书与私钥不配对", dir)
}

// parseCertBytes 按内容识别：PEM（任意伴随块）或 DER。
func parseCertBytes(b []byte) (*x509.Certificate, error) {
	if strings.Contains(string(b), "-----BEGIN") {
		rest := b
		for {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if block.Type == "CERTIFICATE" {
				return x509.ParseCertificate(block.Bytes)
			}
		}
		return nil, fmt.Errorf("PEM 中无 CERTIFICATE 块")
	}
	return x509.ParseCertificate(b)
}

// parsePrivateKeyBytes 按内容识别：PEM（PKCS#8/PKCS#1/SEC1）或 DER（同三类）。
func parsePrivateKeyBytes(b []byte) (crypto.Signer, error) {
	if strings.Contains(string(b), "-----BEGIN") {
		rest := b
		for {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if strings.Contains(block.Type, "ENCRYPTED") || x509.IsEncryptedPEMBlock(block) {
				return nil, fmt.Errorf("私钥被口令加密，请提供未加密私钥")
			}
			if s, err := parseKeyDER(block.Bytes); err == nil {
				return s, nil
			}
		}
		return nil, fmt.Errorf("PEM 中无可用私钥块")
	}
	return parseKeyDER(b)
}

func parseKeyDER(der []byte) (crypto.Signer, error) {
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, nil
		}
		return nil, fmt.Errorf("私钥类型 %T 不支持签名", k)
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	return x509.ParseECPrivateKey(der)
}

func checkPair(cert *x509.Certificate, key crypto.Signer) error {
	certDER, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return err
	}
	if string(certDER) != string(keyDER) {
		return fmt.Errorf("公钥不一致")
	}
	return nil
}

func fingerprint(b []byte) string {
	h := strings.ToUpper(hex.EncodeToString(b))
	parts := make([]string, 0, len(h)/2)
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}
