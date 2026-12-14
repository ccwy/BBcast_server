package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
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
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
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
	nonce := []byte("0123456789abcdef")
	sig, err := p.Sign(nonce)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(nonce)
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
	info, err := p.GeneratePending(10)
	if err != nil {
		t.Fatal(err)
	}
	if p.Fingerprint() != oldFP {
		t.Fatal("生成待更换不应改变当前证书")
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
	digest := sha256.Sum256(block.Bytes)
	pub := oldCert.PublicKey.(*ecdsa.PublicKey)
	if !ecdsa.VerifyASN1(pub, digest[:], steps[0].Sig) {
		t.Fatal("过渡签名无法用旧公钥验证")
	}
	// 再换一次：离线设备（仍信任最初证书）凭两环链逐环追上
	if _, err := p.GeneratePending(10); err != nil {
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
	d1 := sha256.Sum256(b1.Bytes)
	if !ecdsa.VerifyASN1(pub, d1[:], steps[0].Sig) {
		t.Fatal("过渡链第一环无法用最初公钥验证")
	}
	c1, err := x509.ParseCertificate(b1.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := pem.Decode([]byte(steps[1].CertPEM))
	d2 := sha256.Sum256(b2.Bytes)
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
