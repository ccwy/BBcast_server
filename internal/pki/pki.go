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
//   - pending/：前端生成自签或上传的待更换证书，未点击更换前不生效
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
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	m, err := materialFrom(cert, []*x509.Certificate{cert}, key)
	if err != nil {
		return nil, err
	}
	if err := p.writePendingLocked(m); err != nil {
		return nil, err
	}
	log.Printf("[证书] 已生成待更换自签证书（有效期%d年）指纹=%s，未生效", years, m.fingerprint)
	return m.info(), nil
}

// UploadPending 上传用户在其他位置签发的证书+私钥：按内容识别（任意后缀，PEM/DER，
// ECC/RSA，证书可带链），校验配对与有效期后规范化存 pending/，未点击更换前不生效。
// 校验全部通过才写文件，失败不覆盖已有待更换证书。
func (p *PKI) UploadPending(certBytes, keyBytes []byte) (*Info, error) {
	chain, err := parseCertChainBytes(certBytes)
	if err != nil {
		return nil, fmt.Errorf("证书无法识别（须为 PEM/DER 内容，cer/crt/pem 等后缀均可）: %w", err)
	}
	key, err := parsePrivateKeyBytes(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("私钥无法识别（须为未加密 PEM/DER 内容，key 等后缀均可）: %w", err)
	}
	// 叶子证书 = 链中与私钥配对的那张（全链文件通常叶子在前，但不依赖顺序）
	var leaf *x509.Certificate
	for _, c := range chain {
		if checkPair(c, key) == nil {
			leaf = c
			break
		}
	}
	if leaf == nil {
		return nil, fmt.Errorf("证书与私钥不配对")
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) {
		return nil, fmt.Errorf("证书尚未生效（生效时间 %s）", leaf.NotBefore.Format("2006-01-02 15:04"))
	}
	if now.After(leaf.NotAfter) {
		return nil, fmt.Errorf("证书已过期（到期时间 %s）", leaf.NotAfter.Format("2006-01-02 15:04"))
	}
	m, err := materialFrom(leaf, chain, key)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if m.fingerprint == p.cur.fingerprint {
		return nil, fmt.Errorf("上传的证书与当前证书相同，无需更换")
	}
	if err := p.writePendingLocked(m); err != nil {
		return nil, err
	}
	log.Printf("[证书] 已上传待更换证书指纹=%s 到期=%s，未生效", m.fingerprint, leaf.NotAfter.Format("2006-01-02"))
	return m.info(), nil
}

// writePendingLocked 把待更换证书规范化写 pending/server.crt|key（证书保留全链，叶子在前）。
func (p *PKI) writePendingLocked(m *material) error {
	dir := filepath.Join(p.dir, "pending")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "server.crt"), m.certPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "server.key"), m.keyPEM, 0o600); err != nil {
		return err
	}
	m.certPath = filepath.Join(dir, "server.crt")
	m.keyPath = filepath.Join(dir, "server.key")
	p.pending = m
	return nil
}

// materialFrom 由叶子证书+全链+私钥组装 material（certPEM 叶子在前、其后中间证书）。
func materialFrom(leaf *x509.Certificate, chain []*x509.Certificate, key crypto.Signer) (*material, error) {
	var certPEM []byte
	certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})...)
	for _, c := range chain {
		if c == leaf {
			continue
		}
		certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	pk8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk8})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(leaf.Raw)
	return &material{
		cert: leaf, certPEM: certPEM, keyPEM: keyPEM,
		fingerprint: fingerprint(sum[:]), tls: tlsCert, priv: key,
	}, nil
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
		path  string
		chain []*x509.Certificate
		key   crypto.Signer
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
		if chain, err := parseCertChainBytes(b); err == nil {
			certs = append(certs, cand{path: path, chain: chain})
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
			for _, leaf := range c.chain {
				if checkPair(leaf, k.key) != nil {
					continue
				}
				m, err := materialFrom(leaf, c.chain, k.key)
				if err != nil {
					continue
				}
				m.certPath, m.keyPath = c.path, k.path
				return m, nil
			}
		}
	}
	return nil, fmt.Errorf("目录 %s 证书与私钥不配对", dir)
}

// parseCertChainBytes 按内容识别：PEM（可带中间证书链与任意伴随块）或 DER 单张。
func parseCertChainBytes(b []byte) ([]*x509.Certificate, error) {
	if strings.Contains(string(b), "-----BEGIN") {
		var chain []*x509.Certificate
		rest := b
		for {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if block.Type != "CERTIFICATE" {
				continue
			}
			c, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, err
			}
			chain = append(chain, c)
		}
		if len(chain) == 0 {
			return nil, fmt.Errorf("PEM 中无 CERTIFICATE 块")
		}
		return chain, nil
	}
	c, err := x509.ParseCertificate(b)
	if err != nil {
		return nil, err
	}
	return []*x509.Certificate{c}, nil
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
