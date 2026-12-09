package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 环境变量注入固定 CA 后，Ensure 必须使用该 CA，并删除旧 CA 签发的服务端证书。
func TestEnvCAOverride(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "BB Cast Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pk8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk8})

	dir := t.TempDir()
	// 预置一套旧证书，确认注入新 CA 后会被清理。
	if err := os.WriteFile(filepath.Join(dir, "server.crt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BBCAST_CA_CERT_B64", base64.StdEncoding.EncodeToString(certPEM))
	t.Setenv("BBCAST_CA_KEY_B64", base64.StdEncoding.EncodeToString(keyPEM))

	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	if p.Fingerprint != fingerprint(sum[:]) {
		t.Fatalf("指纹不匹配：%s != %s", p.Fingerprint, fingerprint(sum[:]))
	}
	srvPEM, err := os.ReadFile(filepath.Join(dir, "server.crt"))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(srvPEM)
	if block == nil {
		t.Fatal("server.crt 不是合法 PEM")
	}
	srvCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if srvCert.Issuer.CommonName != "BB Cast Test CA" {
		t.Fatalf("服务端证书应由注入的 CA 重新签发，实际签发者 %q", srvCert.Issuer.CommonName)
	}
}

func TestEnvCAIncompleteRejected(t *testing.T) {
	t.Setenv("BBCAST_CA_CERT_B64", "abc")
	t.Setenv("BBCAST_CA_KEY_B64", "")
	if err := applyEnvCA(t.TempDir()); err == nil {
		t.Fatal("只设置证书未设置私钥时应报错")
	}
	t.Setenv("BBCAST_CA_CERT_B64", "")
	t.Setenv("BBCAST_CA_KEY_B64", "")
	if err := applyEnvCA(t.TempDir()); err != nil {
		t.Fatalf("未设置环境变量时应直接跳过，实际 %v", err)
	}
}
