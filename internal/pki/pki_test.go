package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mkPair 生成一对自签 ECDSA 证书/私钥 PEM。
func mkPair(t *testing.T, cn string) (certPEM, keyPEM []byte, cert *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"BB Cast"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  false,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pk8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk8}), cert
}

func writeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// 证书名称：CN 优先，其次 DNS/IP SAN，都没有为空（前端显示默认名）。
func TestCertName(t *testing.T) {
	cases := []struct {
		cert *x509.Certificate
		want string
	}{
		{&x509.Certificate{Subject: pkix.Name{CommonName: "example.com"}, DNSNames: []string{"a.example.com"}}, "example.com"},
		{&x509.Certificate{DNSNames: []string{"a.example.com"}, IPAddresses: []net.IP{net.ParseIP("10.0.0.1")}}, "a.example.com"},
		{&x509.Certificate{IPAddresses: []net.IP{net.ParseIP("10.0.0.1")}}, "10.0.0.1"},
		{&x509.Certificate{}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := certName(c.cert); got != c.want {
			t.Fatalf("certName=%q，期望 %q", got, c.want)
		}
	}
}

// 目录里什么都没有时必须报错，且不得生成任何文件（历史实现会静默生成一套新证书）。
func TestEnsureMissingFilesFails(t *testing.T) {
	dir := t.TempDir()
	if _, err := Ensure(dir); err == nil {
		t.Fatal("空目录应当报错")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("不应生成任何文件，实际生成了 %d 个", len(entries))
	}
}

// 只有证书没有私钥：报错，且证书内容必须原样保留（不允许覆盖）。
func TestEnsureMissingKeyFailsAndKeepsCert(t *testing.T) {
	dir := t.TempDir()
	certPEM, _, _ := mkPair(t, "only-cert")
	certPath := writeFile(t, dir, "server.crt", certPEM)

	if _, err := Ensure(dir); err == nil {
		t.Fatal("缺少 server.key 时应当报错")
	}
	after, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, certPEM) {
		t.Fatal("证书被改写了，应当保持原样")
	}
	if _, err := os.Stat(filepath.Join(dir, "server.key")); err == nil {
		t.Fatal("不应自动生成 server.key")
	}
}

// 只有私钥没有证书：报错。
func TestEnsureMissingCertFails(t *testing.T) {
	dir := t.TempDir()
	_, keyPEM, _ := mkPair(t, "only-key")
	writeFile(t, dir, "server.key", keyPEM)
	if _, err := Ensure(dir); err == nil {
		t.Fatal("缺少证书时应当报错")
	}
}

// 证书与私钥不配对：报错，且两个文件都不能被覆盖。
func TestEnsureMismatchedPairFails(t *testing.T) {
	dir := t.TempDir()
	certPEM, _, _ := mkPair(t, "cert-a")
	_, otherKeyPEM, _ := mkPair(t, "key-b")
	certPath := writeFile(t, dir, "server.crt", certPEM)
	keyPath := writeFile(t, dir, "server.key", otherKeyPEM)

	if _, err := Ensure(dir); err == nil {
		t.Fatal("证书与私钥不配对时应当报错")
	}
	afterCert, _ := os.ReadFile(certPath)
	afterKey, _ := os.ReadFile(keyPath)
	if !bytes.Equal(afterCert, certPEM) || !bytes.Equal(afterKey, otherKeyPEM) {
		t.Fatal("校验失败时不允许改写任何文件")
	}
}

// 配对正确：成功加载，指纹与证书一致，文件不被改写。
func TestEnsureValidPairOK(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, cert := mkPair(t, "bbcast-server")
	certPath := writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)

	p, err := Ensure(dir)
	if err != nil {
		t.Fatalf("配对正确应当加载成功: %v", err)
	}
	sum := sha256.Sum256(cert.Raw)
	if p.Fingerprint() != fingerprint(sum[:]) {
		t.Fatalf("指纹不匹配: %s != %s", p.Fingerprint(), fingerprint(sum[:]))
	}
	if p.CertPath() != certPath {
		t.Fatalf("证书路径不对: %s", p.CertPath())
	}
	after, _ := os.ReadFile(certPath)
	if !bytes.Equal(after, certPEM) {
		t.Fatal("加载成功时不应改写证书")
	}
}

// 兼容 server.cer 这个文件名。
func TestEnsureAcceptsCerExtension(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, "cer")
	writeFile(t, dir, "server.cer", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	if _, err := Ensure(dir); err != nil {
		t.Fatalf("server.cer 应当被接受: %v", err)
	}
}

// 证书内容不是 PEM：必须报错，不能重建。
func TestEnsureBadPEMFails(t *testing.T) {
	dir := t.TempDir()
	_, keyPEM, _ := mkPair(t, "junk")
	writeFile(t, dir, "server.crt", []byte("old"))
	writeFile(t, dir, "server.key", keyPEM)
	if _, err := Ensure(dir); err == nil {
		t.Fatal("非 PEM 证书应当报错")
	}
}

// 签名可被证书公钥验签（等价于客户端 SHA256withECDSA 的校验）。
func TestSignVerifiableByCert(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, cert := mkPair(t, "signer")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)

	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte("0123456789abcdef0123456789abcdef")
	sig, err := p.Sign(nonce)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(append([]byte(welcomeDomain), nonce...))
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		t.Fatal("公钥类型不是 ECDSA")
	}
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		t.Fatal("签名无法用证书公钥验证")
	}
}

// 内容识别：DER 证书 .cer + DER 私钥 .pem（后缀与内容无关）也能加载。
func TestEnsureDERContentAnyExtension(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, "der")
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyPEM)
	writeFile(t, dir, "whatever.cer", cb.Bytes)
	writeFile(t, dir, "private.pem", kb.Bytes)
	if _, err := Ensure(dir); err != nil {
		t.Fatalf("DER 内容任意后缀应当加载: %v", err)
	}
}

// 生成待更换（10年）不生效，点击 Rotate 后热加载切换，过渡签名可被旧公钥验。
func TestGenerateAndRotate(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, oldCert := mkPair(t, "old")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	oldFP := p.Fingerprint()
	info, err := p.GeneratePending(10, "test-cert")
	if err != nil {
		t.Fatal(err)
	}
	if p.Fingerprint() != oldFP {
		t.Fatal("生成待更换不应改变当前证书")
	}
	// CN 用手动输入名称；不复制旧证书域名：IP SAN 固定 127.0.0.1，无 DNS SAN。
	if p.pending.cert.Subject.CommonName != "test-cert" || len(p.pending.cert.DNSNames) != 0 ||
		len(p.pending.cert.IPAddresses) != 1 || !p.pending.cert.IPAddresses[0].Equal(net.ParseIP("127.0.0.1")) {
		t.Fatalf("自签 CN 应为输入名、SAN 应为 127.0.0.1，实际 CN=%q DNS=%v IP=%v",
			p.pending.cert.Subject.CommonName, p.pending.cert.DNSNames, p.pending.cert.IPAddresses)
	}
	if info.Name != "test-cert" {
		t.Fatalf("证书名称应取 CN test-cert，实际 %q", info.Name)
	}
	// 同名/空名拒绝，避免记录混淆。
	if _, err := p.GeneratePending(10, "test-cert"); !errors.Is(err, ErrDuplicateCertName) {
		t.Fatalf("同名应拒绝，实际 %v", err)
	}
	if _, err := p.GeneratePending(10, "  "); !errors.Is(err, ErrInvalidCertName) {
		t.Fatalf("空名应拒绝，实际 %v", err)
	}
	years := time.Until(time.UnixMilli(info.NotAfter)).Hours() / 24 / 365
	if years < 9.9 || years > 10.1 {
		t.Fatalf("有效期应约10年，实际 %.2f", years)
	}
	steps, err := p.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	if p.Fingerprint() == oldFP || p.Fingerprint() != info.Fingerprint {
		t.Fatal("Rotate 后当前指纹应为新证书")
	}
	// 过渡链一环：旧公钥验新证书 DER
	if len(steps) != 1 {
		t.Fatalf("首次换证过渡链应为1环，实际 %d", len(steps))
	}
	block, _ := pem.Decode([]byte(steps[0].CertPEM))
	digest := sha256.Sum256(append([]byte(rotateDomain), block.Bytes...))
	pub := oldCert.PublicKey.(*ecdsa.PublicKey)
	if !ecdsa.VerifyASN1(pub, digest[:], steps[0].Sig) {
		t.Fatal("过渡签名无法用旧公钥验证")
	}
	// 再换一次：离线设备（仍信任最初证书）凭两环链逐环追上
	if _, err := p.GeneratePending(10, "test-cert-2"); err != nil {
		t.Fatal(err)
	}
	steps, err = p.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("二次换证过渡链应为2环，实际 %d", len(steps))
	}
	// 第一环由最初证书签，第二环由第一环证书签
	b1, _ := pem.Decode([]byte(steps[0].CertPEM))
	d1 := sha256.Sum256(append([]byte(rotateDomain), b1.Bytes...))
	if !ecdsa.VerifyASN1(pub, d1[:], steps[0].Sig) {
		t.Fatal("过渡链第一环无法用最初公钥验证")
	}
	c1, err := x509.ParseCertificate(b1.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := pem.Decode([]byte(steps[1].CertPEM))
	d2 := sha256.Sum256(append([]byte(rotateDomain), b2.Bytes...))
	if !ecdsa.VerifyASN1(c1.PublicKey.(*ecdsa.PublicKey), d2[:], steps[1].Sig) {
		t.Fatal("过渡链第二环无法用第一环公钥验证")
	}
	// 重启后过渡链仍完整
	p2, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	steps, ok := p2.Transition()
	if !ok || len(steps) != 2 {
		t.Fatalf("重启后应保留2环过渡链，ok=%v 环数=%d", ok, len(steps))
	}
}

// 上传外部签发证书：RSA 证书 DER + PKCS#1 私钥 DER（内容识别）进 pending 不生效，
// Rotate 后热切换、过渡签名可验、重启后当前证书保留。
func TestUploadPendingRSA(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, oldCert := mkPair(t, "old")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	oldFP := p.Fingerprint()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "uploaded.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(2, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"uploaded.example.com"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &rsaKey.PublicKey, rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	// 带一张中间证书的链 PEM 上传（叶子在前），pending 应保留全链
	interPEM, _, _ := mkPair(t, "intermediate")
	chainPEM := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), interPEM...)
	info, err := p.UploadPending(chainPEM, x509.MarshalPKCS1PrivateKey(rsaKey))
	if err != nil {
		t.Fatalf("RSA 上传应当成功: %v", err)
	}
	if p.Fingerprint() != oldFP {
		t.Fatal("上传后未更换前当前证书不应变化")
	}
	sum := sha256.Sum256(der)
	if info.Fingerprint != fingerprint(sum[:]) {
		t.Fatal("待更换指纹应为叶子证书指纹")
	}
	pendingPEM, err := os.ReadFile(filepath.Join(dir, "pending", "server.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(pendingPEM), "BEGIN CERTIFICATE") != 2 {
		t.Fatal("pending 应保留证书链")
	}
	steps, err := p.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	if p.Fingerprint() != info.Fingerprint || len(steps) != 1 {
		t.Fatal("Rotate 后应切换到上传证书并给出过渡链")
	}
	b1, _ := pem.Decode([]byte(steps[0].CertPEM))
	d1 := sha256.Sum256(append([]byte(rotateDomain), b1.Bytes...))
	if !ecdsa.VerifyASN1(oldCert.PublicKey.(*ecdsa.PublicKey), d1[:], steps[0].Sig) {
		t.Fatal("过渡签名无法用旧公钥验证")
	}
	p2, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p2.Fingerprint() != info.Fingerprint {
		t.Fatal("重启后当前证书应为上传证书")
	}
	curPEM, _ := os.ReadFile(filepath.Join(dir, "server.crt"))
	if strings.Count(string(curPEM), "BEGIN CERTIFICATE") != 2 {
		t.Fatal("更换后根目录证书应保留全链")
	}
}

// 上传校验：不配对、已过期、与当前相同都拒绝，且不覆盖已有 pending。
func TestUploadPendingRejects(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, "cur")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	goodPEM, goodKeyPEM, _ := mkPair(t, "good")
	if _, err := p.UploadPending(goodPEM, goodKeyPEM); err != nil {
		t.Fatal(err)
	}
	_, pendingBefore, _ := p.Status()

	_, otherKeyPEM, _ := mkPair(t, "other")
	if _, err := p.UploadPending(goodPEM, otherKeyPEM); err == nil {
		t.Fatal("不配对应当拒绝")
	}
	if _, err := p.UploadPending(certPEM, keyPEM); err == nil {
		t.Fatal("与当前证书相同应当拒绝")
	}
	if _, err := p.UploadPending([]byte("junk"), goodKeyPEM); err == nil {
		t.Fatal("无法识别的证书应当拒绝")
	}
	// 已过期证书（配对正确）
	expKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	expTpl := &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "expired"},
		NotBefore:    time.Now().AddDate(-2, 0, 0),
		NotAfter:     time.Now().AddDate(-1, 0, 0),
	}
	expDER, err := x509.CreateCertificate(rand.Reader, expTpl, expTpl, &expKey.PublicKey, expKey)
	if err != nil {
		t.Fatal(err)
	}
	expPK8, _ := x509.MarshalPKCS8PrivateKey(expKey)
	expCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: expDER})
	expKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: expPK8})
	if _, err := p.UploadPending(expCertPEM, expKeyPEM); err == nil {
		t.Fatal("已过期证书应当拒绝")
	}
	// CA 叶子拒绝：IsCA/CertSign 的证书不能上传作服务端证书
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTpl := &x509.Certificate{
		SerialNumber: big.NewInt(8), Subject: pkix.Name{CommonName: "ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true, IsCA: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPK8, _ := x509.MarshalPKCS8PrivateKey(caKey)
	if _, err := p.UploadPending(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: caPK8})); err == nil {
		t.Fatal("CA 证书应当拒绝")
	}
	_, pendingAfter, _ := p.Status()
	if pendingAfter == nil || pendingAfter.Fingerprint != pendingBefore.Fingerprint {
		t.Fatal("校验失败不应覆盖已有待更换证书")
	}
}

// 域隔离：welcome 签名不能当 transition 验、transition 签名不能当 welcome 验；
// nonce 非 32 字节拒绝签名（防签名预言机）。
func TestDomainIsolation(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, cert := mkPair(t, "domain")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	pub := cert.PublicKey.(*ecdsa.PublicKey)
	nonce := make([]byte, 32)
	copy(nonce, []byte("0123456789abcdef0123456789abcdef"))
	sig, err := p.Sign(nonce)
	if err != nil {
		t.Fatal(err)
	}
	welcomeDigest := sha256.Sum256(append([]byte(welcomeDomain), nonce...))
	if !ecdsa.VerifyASN1(pub, welcomeDigest[:], sig) {
		t.Fatal("welcome 签名应可按 welcome 域验签")
	}
	rotateDigest := sha256.Sum256(append([]byte(rotateDomain), nonce...))
	if ecdsa.VerifyASN1(pub, rotateDigest[:], sig) {
		t.Fatal("welcome 签名不得当 transition 签名验过")
	}
	rawDigest := sha256.Sum256(nonce)
	if ecdsa.VerifyASN1(pub, rawDigest[:], sig) {
		t.Fatal("welcome 签名不得按无前缀摘要验过")
	}
	for _, bad := range [][]byte{nil, make([]byte, 31), make([]byte, 33), cert.Raw} {
		if _, err := p.Sign(bad); err == nil {
			t.Fatalf("nonce 长度 %d 应拒绝签名", len(bad))
		}
	}
	// transition 签名不能当 welcome 验
	if _, err := p.GeneratePending(1, "test-cert"); err != nil {
		t.Fatal(err)
	}
	steps, err := p.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(steps[0].CertPEM))
	td := sha256.Sum256(append([]byte(rotateDomain), block.Bytes...))
	if !ecdsa.VerifyASN1(pub, td[:], steps[0].Sig) {
		t.Fatal("transition 签名应可按 rotate 域验签")
	}
	wd := sha256.Sum256(append([]byte(welcomeDomain), block.Bytes...))
	if ecdsa.VerifyASN1(pub, wd[:], steps[0].Sig) {
		t.Fatal("transition 签名不得当 welcome 签名验过")
	}
	// 缓存返回副本：篡改返回值不影响下次 Transition
	steps[0].Sig[0] ^= 0xff
	again, ok := p.Transition()
	if !ok || !ecdsa.VerifyASN1(pub, td[:], again[0].Sig) {
		t.Fatal("Transition 缓存应返回副本，篡改返回值不得污染缓存")
	}
}

// 弱 RSA / Ed25519 上传拒绝；Ed25519 现有证书 Ensure 拒绝启动。
func TestUploadRejectsWeakAndEd25519(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, "cur")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	mkTpl := func(cn string) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			DNSNames:     []string{"localhost"},
		}
	}
	// 弱 RSA 1024
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weakDER, err := x509.CreateCertificate(rand.Reader, mkTpl("weak"), mkTpl("weak"), &weakKey.PublicKey, weakKey)
	if err != nil {
		t.Fatal(err)
	}
	weakCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: weakDER})
	weakKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(weakKey)})
	if _, err := p.UploadPending(weakCertPEM, weakKeyPEM); err == nil {
		t.Fatal("RSA 1024 上传应拒绝")
	}
	// Ed25519
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edDER, err := x509.CreateCertificate(rand.Reader, mkTpl("ed"), mkTpl("ed"), edPub, edPriv)
	if err != nil {
		t.Fatal(err)
	}
	edCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: edDER})
	edPK8, err := x509.MarshalPKCS8PrivateKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	edKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: edPK8})
	if _, err := p.UploadPending(edCertPEM, edKeyPEM); err == nil {
		t.Fatal("Ed25519 上传应拒绝")
	}
	// Ed25519 作为当前证书：Ensure 拒绝（welcome 签名必失败，不得静默启动）
	dir2 := t.TempDir()
	writeFile(t, dir2, "server.crt", edCertPEM)
	writeFile(t, dir2, "server.key", edKeyPEM)
	if _, err := Ensure(dir2); err == nil {
		t.Fatal("Ed25519 当前证书 Ensure 应拒绝")
	}
	// 链 >10 拒绝
	goodPEM, goodKeyPEM, _ := mkPair(t, "good")
	chain := goodPEM
	for i := 0; i < 10; i++ {
		chain = append(chain, goodPEM...)
	}
	if _, err := p.UploadPending(chain, goodKeyPEM); err == nil {
		t.Fatal("证书链 >10 应拒绝")
	}
}

// 私钥权限 0600 / pending、history 目录 0700（含已存在宽松权限文件被收紧）。
func TestCertFilePermissions(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, "perm")
	writeFile(t, dir, "server.crt", certPEM)
	rootKey := writeFile(t, dir, "server.key", keyPEM)
	if err := os.Chmod(rootKey, 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertPerm := func(path string, want os.FileMode) {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Fatalf("%s 权限=%o，期望 %o", path, fi.Mode().Perm(), want)
		}
	}
	// Ensure 加载后根私钥收紧
	assertPerm(rootKey, 0o600)
	// 预置宽松 pending 目录与私钥文件，生成后应收紧
	pendingDir := filepath.Join(dir, "pending")
	if err := os.MkdirAll(pendingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pendingDir, "server.key"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GeneratePending(1, "test-cert"); err != nil {
		t.Fatal(err)
	}
	assertPerm(pendingDir, 0o700)
	assertPerm(filepath.Join(pendingDir, "server.key"), 0o600)
	// Rotate 后 history 目录/子目录 0700、history 与根私钥 0600
	if err := os.Chmod(rootKey, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Rotate(); err != nil {
		t.Fatal(err)
	}
	assertPerm(filepath.Join(dir, "history"), 0o700)
	assertPerm(filepath.Join(dir, "history", "000001"), 0o700)
	assertPerm(filepath.Join(dir, "history", "000001", "server.key"), 0o600)
	assertPerm(rootKey, 0o600)
}

// 指纹格式校验与 Info 截断。
func TestValidFingerprintAndInfoTruncate(t *testing.T) {
	good := fingerprint([]byte(strings.Repeat("\xab", 32)))
	if len(good) != 95 || !ValidFingerprint(good) {
		t.Fatalf("标准指纹应通过: %q", good)
	}
	for _, bad := range []string{"", strings.ToLower(good), good + "A", good[:94],
		"AA:BB\ninjected", strings.Replace(good, ":", "-", 1)} {
		if ValidFingerprint(bad) {
			t.Fatalf("非法指纹应拒绝: %q", bad)
		}
	}
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, strings.Repeat("x", 500))
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	cur, _, _ := p.Status()
	if len([]rune(cur.Subject)) > 256 || len([]rune(cur.Issuer)) > 256 {
		t.Fatal("Subject/Issuer 应截断到 256 字符")
	}
}
