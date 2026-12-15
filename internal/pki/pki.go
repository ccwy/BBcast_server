package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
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

// 签名域隔离：welcome 与换证过渡签名使用不同前缀，任一签名不能冒充另一用途。
// 否则已入网设备可把恶意证书 DER 当 hello.nonce 让服务端签名，伪造过渡链。
const (
	welcomeDomain  = "BBCAST-WELCOME-V1\x00"
	rotateDomain   = "BBCAST-CERT-ROTATE-V1\x00"
	maxChainCerts  = 10
	maxHistoryRing = 64
	maxScanFiles   = 128
)

type PKI struct {
	mu             sync.RWMutex
	dir            string
	cur            *material
	history        []*material
	pending        *material
	records        map[string]*recordEntry
	deletedRecords map[string]bool
	// 过渡链签名缓存，Rotate 时失效；避免每次 welcome 重签整条链。
	cachedSteps []Step
	cacheValid  bool
}

// Step 过渡链一环：CertPEM 由上一环证书的私钥签名（第一环由客户端当前信任证书的私钥签）。
type Step struct {
	CertPEM string
	Sig     []byte
}

// Info 证书摘要，供前端展示。Name 为证书名称（CN 优先，其次 DNS/IP SAN，
// 都没有时为空、前端显示默认名）；前端默认只显示名称，指纹折叠展开才看。
type Info struct {
	Name        string   `json:"name"`
	Subject     string   `json:"subject"`
	Issuer      string   `json:"issuer"`
	Serial      string   `json:"serial"`
	NotBefore   int64    `json:"notBefore"`
	NotAfter    int64    `json:"notAfter"`
	Fingerprint string   `json:"fingerprint"`
	DNSNames    []string `json:"dnsNames"`
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// certName 证书名称：CN → 首个 DNS SAN → 首个 IP SAN → 空（前端默认名）。
func certName(c *x509.Certificate) string {
	if c == nil {
		return ""
	}
	if cn := strings.TrimSpace(c.Subject.CommonName); cn != "" {
		return truncateRunes(cn, 128)
	}
	for _, d := range c.DNSNames {
		if d = strings.TrimSpace(d); d != "" {
			return truncateRunes(d, 128)
		}
	}
	for _, ip := range c.IPAddresses {
		if ip != nil {
			return ip.String()
		}
	}
	return ""
}

func (m *material) info() *Info {
	if m == nil {
		return nil
	}
	// 展示截断：超大 subject/SAN 不得把 status 响应撑爆。
	dns := m.cert.DNSNames
	if len(dns) > 32 {
		dns = dns[:32]
	}
	dnsOut := make([]string, len(dns))
	for i, d := range dns {
		dnsOut[i] = truncateRunes(d, 255)
	}
	return &Info{
		Name:      certName(m.cert),
		Subject:   truncateRunes(m.cert.Subject.String(), 256),
		Issuer:    truncateRunes(m.cert.Issuer.String(), 256),
		Serial:    truncateRunes(m.cert.SerialNumber.Text(16), 128),
		NotBefore: m.cert.NotBefore.UnixMilli(), NotAfter: m.cert.NotAfter.UnixMilli(),
		Fingerprint: m.fingerprint, DNSNames: dnsOut,
	}
}

// ValidFingerprint 标准 SHA256 指纹格式：95 字符大写 hex、冒号分隔（32 字节）。
func ValidFingerprint(s string) bool {
	if len(s) != 95 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i%3 == 2 {
			if c != ':' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// Ensure 加载当前证书，并顺带加载 pending/previous（存在时）。
// 当前证书缺失/不配对仍拒绝启动，绝不静默生成覆盖。
func Ensure(dir string) (*PKI, error) {
	cur, err := loadMaterial(dir, true)
	if err != nil {
		log.Printf("[证书] 加载失败: %v", err)
		return nil, err
	}
	p := &PKI{dir: dir, cur: cur}
	histDir := filepath.Join(dir, "history")
	if !isSymlink(histDir) {
		if entries, err := os.ReadDir(histDir); err == nil {
			names := []string{}
			for _, e := range entries {
				// 跳过符号链接子目录，避免历史私钥被指向目录外。
				if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			// 最多保留最近 64 环：更早的设备离线跨度放弃自动换证，防启动内存/链无限膨胀。
			if len(names) > maxHistoryRing {
				names = names[len(names)-maxHistoryRing:]
			}
			for _, name := range names {
				if m, err := loadMaterial(filepath.Join(histDir, name), false); err == nil {
					p.history = append(p.history, m)
				}
			}
		}
	}
	if len(p.history) == 0 && !isSymlink(filepath.Join(dir, "previous")) {
		if m, err := loadMaterial(filepath.Join(dir, "previous"), false); err == nil {
			p.history = append(p.history, m)
		}
	}
	// pending 为符号链接时不加载（防指向目录外私钥）。
	if !isSymlink(filepath.Join(dir, "pending")) {
		if m, err := loadMaterial(filepath.Join(dir, "pending"), false); err == nil {
			p.pending = m
		}
	}
	// 加载后收紧权限（best effort）：pending/history 目录 0700、私钥 0600；
	// 根目录私钥仅在非符号链接时 chmod（符号链接多为用户自管的外部证书，不动目标）。
	chmodDir0700(filepath.Join(dir, "pending"))
	chmodDir0700(histDir)
	for _, m := range p.history {
		chmodDir0700(filepath.Dir(m.keyPath))
		chmodKey0600(m.keyPath)
	}
	if p.pending != nil {
		chmodKey0600(p.pending.keyPath)
	}
	chmodKey0600(cur.keyPath)
	p.loadRecordsLocked()
	p.logLoaded()
	return p, nil
}

func isSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func chmodDir0700(dir string) {
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(dir, 0o700)
	}
}

func chmodKey0600(path string) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		_ = os.Chmod(path, 0o600)
	}
}

// ensureSecureDir 确保目录存在且权限 0700；已存在为符号链接或非目录时拒绝。
func ensureSecureDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("证书目录 %s 不是普通目录（符号链接已拒绝）", dir)
		}
		return os.Chmod(dir, 0o700)
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if os.IsExist(err) {
			return ensureSecureDir(dir)
		}
		return err
	}
	return os.Chmod(dir, 0o700)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// writeFileAtomic 临时文件+fsync+rename+目录 fsync 原子写；私钥写后显式 chmod 0600
// （os.WriteFile 对已存在文件不改权限，rename 后再 chmod 双保险）。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if perm == 0o600 {
		if err := os.Chmod(path, 0o600); err != nil {
			return err
		}
	}
	return syncDir(dir)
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

// Sign 当前私钥签名（welcome 身份证明）。nonce 必须恰好 32 字节且带域前缀，
// 防止把任意数据（尤其证书 DER）当 nonce 骗取可用于过渡链的签名。
func (p *PKI) Sign(nonce []byte) ([]byte, error) {
	if len(nonce) != 32 {
		return nil, fmt.Errorf("nonce 长度须为32字节，实际%d", len(nonce))
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return signData(p.cur.priv, append([]byte(welcomeDomain), nonce...))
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
	// 写锁：需要填充签名缓存。
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.transitionLocked()
}

func cloneSteps(steps []Step) []Step {
	if steps == nil {
		return nil
	}
	out := make([]Step, len(steps))
	for i, s := range steps {
		out[i] = Step{CertPEM: s.CertPEM, Sig: slices.Clone(s.Sig)}
	}
	return out
}

// transitionLocked 调用方须持有写锁（填充缓存）。
func (p *PKI) transitionLocked() ([]Step, bool) {
	if p.cacheValid {
		if len(p.cachedSteps) == 0 {
			return nil, false
		}
		return cloneSteps(p.cachedSteps), true
	}
	if len(p.history) == 0 || p.history[len(p.history)-1].fingerprint == p.cur.fingerprint {
		p.cachedSteps, p.cacheValid = nil, true
		return nil, false
	}
	certs := append(append([]*material{}, p.history[1:]...), p.cur)
	steps := make([]Step, 0, len(certs))
	for i, m := range certs {
		sig, err := signData(p.history[i].priv, append([]byte(rotateDomain), m.cert.Raw...))
		if err != nil {
			return nil, false
		}
		steps = append(steps, Step{CertPEM: string(m.certPEM), Sig: sig})
	}
	p.cachedSteps, p.cacheValid = steps, true
	return cloneSteps(steps), true
}

// Status 当前/待更换/上一张证书摘要。
func (p *PKI) Status() (cur, pending, prev *Info) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	// prev 与当前同指纹时无过渡链可下发（Transition 返回 false），不报 prev，
	// 使前端补发按钮禁用状态与后端一致，不出现可点却报错。
	if len(p.history) > 0 && p.history[len(p.history)-1].fingerprint != p.cur.fingerprint {
		prev = p.history[len(p.history)-1].info()
	}
	return p.cur.info(), p.pending.info(), prev
}

// 证书名称校验错误：前端/API 据此返回 400/409 而非 500。
var (
	ErrInvalidCertName   = fmt.Errorf("证书名称不合法")
	ErrDuplicateCertName = fmt.Errorf("证书名称已存在")
)

// ValidateCertName 校验手动输入的证书名称：去空白后 1-64 字、无控制字符。
func ValidateCertName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return "", fmt.Errorf("%w：须为1-64字", ErrInvalidCertName)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w：不能含控制字符", ErrInvalidCertName)
		}
	}
	return name, nil
}

// GeneratePending 生成指定年限自签证书放 pending/，不替换当前证书。
// CN 用手动输入的名称区分各张证书（同名拒绝，避免记录混淆）；
// IP SAN 固定 127.0.0.1、无 DNS SAN，不写服务端域名，避免证书文件泄漏域名。
// 客户端应用层只用公钥验签、不校验 CN/SAN；但直连服务端自签 TLS 且走系统信任时，
// 127.0.0.1 SAN 只匹配本机回环地址，公网域名/IP 直连会主机名不匹配（反代公共证书不受影响）。
func (p *PKI) GeneratePending(years int, name string) (*Info, error) {
	name, err := ValidateCertName(name)
	if err != nil {
		return nil, err
	}
	if years < 1 || years > 50 {
		return nil, fmt.Errorf("证书年限须为1-50年")
	}
	p.mu.RLock()
	full := len(p.records) >= maxCertRecords
	p.mu.RUnlock()
	if full {
		return nil, fmt.Errorf("证书记录已达上限 %d 条，请先删除旧记录", maxCertRecords)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	var serial *big.Int
	for serial == nil || serial.Sign() == 0 {
		serial, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
		if err != nil {
			return nil, err
		}
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name, Organization: []string{"BB Cast"}},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(years, 0, 0),
		// 叶子证书而非 CA：IsCA=false 且无 CertSign，私钥泄漏也不能签发其他证书冒充信任根。
		// 过渡链签名是应用层裸签名（不走 X.509 链校验），不依赖 CA 身份。
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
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
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.records) >= maxCertRecords {
		return nil, fmt.Errorf("证书记录已达上限 %d 条，请先删除旧记录", maxCertRecords)
	}
	// 同名拒绝：当前/待更换/历史/记录里已有同名证书时不生成，避免名称混淆。
	for _, e := range p.records {
		if e.m != nil && certName(e.m.cert) == name {
			return nil, fmt.Errorf("%w：%s，请换一个名称", ErrDuplicateCertName, name)
		}
	}
	for _, e := range []*material{p.cur, p.pending} {
		if e != nil && certName(e.cert) == name {
			return nil, fmt.Errorf("%w：%s，请换一个名称", ErrDuplicateCertName, name)
		}
	}
	if err := p.writePendingLocked(m); err != nil {
		return nil, err
	}
	p.registerRecordLocked(m, "generated", false, time.Now().UnixMilli())
	log.Printf("[证书] 已生成待更换自签证书 %q（有效期%d年）指纹=%s，未生效", name, years, m.fingerprint)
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
	if err := validateUploadLeaf(leaf, chain, key); err != nil {
		return nil, err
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
	if _, exists := p.records[m.fingerprint]; !exists && len(p.records) >= maxCertRecords {
		return nil, fmt.Errorf("证书记录已达上限 %d 条，请先删除旧记录", maxCertRecords)
	}
	if err := p.writePendingLocked(m); err != nil {
		return nil, err
	}
	p.registerRecordLocked(m, "uploaded", false, time.Now().UnixMilli())
	log.Printf("[证书] 已上传待更换证书指纹=%s 到期=%s，未生效", m.fingerprint, leaf.NotAfter.Format("2006-01-02"))
	return m.info(), nil
}

// validateUploadLeaf 上传叶子证书强度/用途校验：弱签名算法、弱密钥、非服务端用途一律拒绝，
// 不静默接受。Ed25519 等无法用 SHA256 摘要签名的类型也拒绝（welcome 签名必失败）。
func validateUploadLeaf(leaf *x509.Certificate, chain []*x509.Certificate, key crypto.Signer) error {
	if len(chain) > maxChainCerts {
		return fmt.Errorf("证书链过长（%d 张，上限 %d）", len(chain), maxChainCerts)
	}
	switch leaf.SignatureAlgorithm {
	case x509.MD2WithRSA, x509.MD5WithRSA, x509.SHA1WithRSA, x509.DSAWithSHA1, x509.ECDSAWithSHA1:
		return fmt.Errorf("证书签名算法过弱（%s），请重新签发", leaf.SignatureAlgorithm)
	}
	// 拒绝 CA 叶子：服务端证书不该有签发能力，CA 私钥放服务端泄漏面过大。
	if leaf.IsCA || leaf.KeyUsage&x509.KeyUsageCertSign != 0 {
		return fmt.Errorf("证书是 CA 证书（IsCA/CertSign），不能用作服务端叶子证书，请签发普通服务端证书")
	}
	if len(leaf.ExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		return fmt.Errorf("证书 ExtKeyUsage 不含 ServerAuth，不能用作服务端证书")
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return fmt.Errorf("证书 KeyUsage 不含 DigitalSignature，不能用作服务端证书")
	}
	switch k := key.(type) {
	case *rsa.PrivateKey:
		if k.N.BitLen() < 2048 || k.N.BitLen() > 8192 {
			return fmt.Errorf("RSA 密钥长度不合规（%d 位，须 2048-8192）", k.N.BitLen())
		}
		// 公钥指数校验：偶数/过小是无效或弱密钥，过大（>2^31-1）可被用来拖慢验签。
		if k.E < 3 || k.E%2 == 0 || k.E > 2147483647 {
			return fmt.Errorf("RSA 公钥指数不合规（%d，须为 3 到 2147483647 的奇数）", k.E)
		}
		if err := k.Validate(); err != nil {
			return fmt.Errorf("RSA 私钥校验失败: %w", err)
		}
	case *ecdsa.PrivateKey:
		switch k.Curve {
		case elliptic.P256(), elliptic.P384(), elliptic.P521():
		default:
			return fmt.Errorf("ECDSA 曲线不支持（仅 P-256/P-384/P-521）")
		}
	default:
		return fmt.Errorf("私钥类型 %T 不支持（仅 RSA/ECDSA）", key)
	}
	return nil
}

// writePendingLocked 把待更换证书规范化写 pending/server.crt|key（证书保留全链，叶子在前）。
func (p *PKI) writePendingLocked(m *material) error {
	dir := filepath.Join(p.dir, "pending")
	if err := ensureSecureDir(dir); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, "server.crt"), m.certPEM, 0o644); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, "server.key"), m.keyPEM, 0o600); err != nil {
		return err
	}
	m.certPath = filepath.Join(dir, "server.crt")
	m.keyPath = filepath.Join(dir, "server.key")
	p.pending = m
	return nil
}

// materialFrom 由叶子证书+全链+私钥组装 material（certPEM 叶子在前、其后中间证书）。
func materialFrom(leaf *x509.Certificate, chain []*x509.Certificate, key crypto.Signer) (*material, error) {
	// 仅 RSA/ECDSA 能用 SHA256 摘要签名（welcome/过渡链）；Ed25519 等在加载期就拒绝，
	// 避免能启动但 welcome 签名必失败。
	switch key.(type) {
	case *rsa.PrivateKey, *ecdsa.PrivateKey:
	default:
		return nil, fmt.Errorf("私钥类型 %T 不支持（仅 RSA/ECDSA）", key)
	}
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
	return p.rotateLocked()
}

// rotateLocked 调用方须持有写锁。
func (p *PKI) rotateLocked() (steps []Step, err error) {
	if p.pending == nil {
		return nil, fmt.Errorf("没有待更换证书，请先生成")
	}
	if p.pending.fingerprint == p.cur.fingerprint {
		return nil, fmt.Errorf("待更换证书与当前证书相同，无需更换")
	}
	old := p.cur
	// 历次旧证书按更换顺序存 history/NNNNNN/（含本次的 old），过渡链重启后仍完整；
	// 最多保留最近 64 环，更早的离线设备放弃自动换证（与 Ensure 加载上限一致）。
	chain := append(append([]*material{}, p.history...), old)
	if len(chain) > maxHistoryRing {
		chain = chain[len(chain)-maxHistoryRing:]
	}
	histRoot := filepath.Join(p.dir, "history")
	if err := ensureSecureDir(histRoot); err != nil {
		return nil, err
	}
	for i, m := range chain {
		histDir := filepath.Join(histRoot, fmt.Sprintf("%06d", i+1))
		if err := ensureSecureDir(histDir); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(filepath.Join(histDir, "server.crt"), m.certPEM, 0o644); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(filepath.Join(histDir, "server.key"), m.keyPEM, 0o600); err != nil {
			return nil, err
		}
	}
	// 新证书原子写根目录（统一 server.crt/server.key）；任一步失败尝试回滚旧 cert/key，
	// 内存状态不变，避免磁盘新旧混搭重启后加载失败。
	rootCert := filepath.Join(p.dir, "server.crt")
	rootKey := filepath.Join(p.dir, "server.key")
	if err := writeFileAtomic(rootCert, p.pending.certPEM, 0o644); err != nil {
		p.rollbackRootLocked(old, rootCert, rootKey)
		return nil, err
	}
	if err := writeFileAtomic(rootKey, p.pending.keyPEM, 0o600); err != nil {
		p.rollbackRootLocked(old, rootCert, rootKey)
		return nil, err
	}
	// 清理超出保留环数的陈旧 history 子目录，防止重启时旧环复活。
	if entries, err := os.ReadDir(histRoot); err == nil {
		for _, e := range entries {
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			var n int
			if len(e.Name()) == 6 && strings.Trim(e.Name(), "0123456789") == "" {
				fmt.Sscanf(e.Name(), "%06d", &n)
			}
			if n > len(chain) {
				if err := os.RemoveAll(filepath.Join(histRoot, e.Name())); err != nil {
					log.Printf("[证书] 清理陈旧 history 目录 %s 失败: %v", e.Name(), err)
				}
			}
		}
	}
	for _, f := range []string{old.certPath, old.keyPath} {
		if f == rootCert || f == rootKey {
			continue
		}
		// 删旧的异名文件（server.cer 等）避免残留私钥/混淆扫描
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			log.Printf("[证书] 删除旧证书文件 %s 失败: %v", f, err)
		}
	}
	p.history = chain
	p.cur = p.pending
	p.cur.certPath = rootCert
	p.cur.keyPath = rootKey
	p.pending = nil
	p.cachedSteps, p.cacheValid = nil, false
	if err := os.RemoveAll(filepath.Join(p.dir, "pending")); err != nil {
		log.Printf("[证书] 删除 pending 目录失败（新证书已生效，重启后 pending 可能残留）: %v", err)
	}
	p.registerRecordLocked(p.cur, "existing", true, time.Now().UnixMilli())
	p.markRotatedLocked(old.fingerprint, p.cur.fingerprint)
	log.Printf("[证书] 已更换并热加载，新指纹=%s，旧证书保留作离线换证过渡链", p.cur.fingerprint)
	steps, _ = p.transitionLocked()
	return steps, nil
}

// rollbackRootLocked Rotate 写根目录失败时把旧 cert/key 原子写回（best effort，失败记日志）。
func (p *PKI) rollbackRootLocked(old *material, rootCert, rootKey string) {
	if err := writeFileAtomic(rootCert, old.certPEM, 0o644); err != nil {
		log.Printf("[证书] Rotate 失败后回滚旧证书失败: %v", err)
	}
	if err := writeFileAtomic(rootKey, old.keyPEM, 0o600); err != nil {
		log.Printf("[证书] Rotate 失败后回滚旧私钥失败: %v", err)
	}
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
// 证书与私钥按公钥配对；优先 server.* 文件名。扫描文件数上限 128（server.* 优先）。
// allowSymlinkFiles 仅根目录为 true（用户自管外部证书链接）；pending/history 内拒绝符号链接文件。
func loadMaterial(dir string, allowSymlinkFiles bool) (*material, error) {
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
		if e.IsDir() {
			continue
		}
		if !allowSymlinkFiles && e.Type()&os.ModeSymlink != 0 {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Slice(names, func(i, j int) bool {
		pi := strings.HasPrefix(names[i], "server.")
		pj := strings.HasPrefix(names[j], "server.")
		if pi != pj {
			return pi
		}
		return names[i] < names[j]
	})
	if len(names) > maxScanFiles {
		names = names[:maxScanFiles]
	}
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
					// 已配对但类型不支持（如 Ed25519）：明确报错，不继续找别的配对掩盖问题。
					return nil, err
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
			if len(chain) > maxChainCerts {
				return nil, fmt.Errorf("证书链过长（上限 %d 张）", maxChainCerts)
			}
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
