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
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PKI 只维护「一套自签证书」（server.crt + server.key），作为服务端的应用层身份密钥（方案B）。
//   - server.crt：自签 X.509（可以是 ECDSA 或 RSA）。其公钥就是客户端打包时内置、用于校验服务端身份的「公钥」。
//   - server.key：私钥，服务端用它对外「对随机数签名」，客户端用内置公钥验签。
//
// 私钥只存在于服务端 -data 目录（或环境变量注入），绝不下发客户端。
// 一旦更换证书/私钥，老客户端内置公钥验签会失败，必须重打包注入新公钥的客户端才能连上——正是要求的严格验证。
type PKI struct {
	CertPEM     []byte
	Fingerprint string
	TLS         tls.Certificate
	priv        crypto.Signer // 支持 ECDSA / RSA 等（由注入或生成的证书决定）
}

func Ensure(dir string) (*PKI, error) {
	if err := applyEnvCert(dir); err != nil {
		return nil, err
	}
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")

	cert, key, tlsCert, certPEM, err := loadOrCreateSelfSigned(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(cert.Raw)
	return &PKI{CertPEM: certPEM, Fingerprint: fingerprint(sum[:]), TLS: tlsCert, priv: key}, nil
}

// Sign 用服务端私钥对 nonce 签名（SHA-256）。
// 通过 crypto.Signer + crypto.SHA256 统一处理：ECDSA 产出 ASN.1(DER) 签名（Java 用 SHA256withECDSA 验），
// RSA 产出 PKCS1v15 签名（Java 用 SHA256withRSA 验）。客户端按公钥类型选择对应验签算法。
func (p *PKI) Sign(nonce []byte) ([]byte, error) {
	if p.priv == nil {
		return nil, fmt.Errorf("服务端私钥不可用")
	}
	h := sha256.Sum256(nonce)
	return p.priv.Sign(rand.Reader, h[:], crypto.SHA256)
}

// applyEnvCert 支持用环境变量注入固定证书/私钥（PEM 的 base64，需同时设置），
// 便于部署时直接使用自己已有的证书（自签或第三方签发、RSA 或 ECDSA 均可），而非首启随机生成。
func applyEnvCert(dir string) error {
	certB64 := strings.TrimSpace(os.Getenv("BBCAST_CERT_B64"))
	keyB64 := strings.TrimSpace(os.Getenv("BBCAST_KEY_B64"))
	if certB64 == "" && keyB64 == "" {
		return nil
	}
	if certB64 == "" || keyB64 == "" {
		return fmt.Errorf("BBCAST_CERT_B64 与 BBCAST_KEY_B64 必须同时设置")
	}
	certPEM, err := base64.StdEncoding.DecodeString(certB64)
	if err != nil {
		return fmt.Errorf("证书 Base64 无效: %w", err)
	}
	keyPEM, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil {
		return fmt.Errorf("私钥 Base64 无效: %w", err)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return fmt.Errorf("证书 PEM 无效")
	}
	if _, err := x509.ParseCertificate(certBlock.Bytes); err != nil {
		return fmt.Errorf("证书解析失败: %w", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return fmt.Errorf("私钥 PEM 无效")
	}
	if _, err := parsePrivateKey(keyBlock.Bytes); err != nil {
		return fmt.Errorf("私钥解析失败: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.crt"), certPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "server.key"), keyPEM, 0o600); err != nil {
		return err
	}
	return nil
}

// parsePrivateKey 兼容 PKCS8 / PKCS1(RSA) / SEC1(EC) 三种私钥编码。
func parsePrivateKey(der []byte) (crypto.Signer, error) {
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, nil
		}
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	if k, err := x509.ParseECPrivateKey(der); err == nil {
		return k, nil
	}
	return nil, fmt.Errorf("无法解析私钥（支持 PKCS8 / PKCS1 / EC）")
}

func fingerprint(b []byte) string {
	h := strings.ToUpper(hex.EncodeToString(b))
	parts := make([]string, 0, len(h)/2)
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}

func loadOrCreateSelfSigned(certPath, keyPath string) (*x509.Certificate, crypto.Signer, tls.Certificate, []byte, error) {
	// 优先加载已有证书 + 私钥
	if certPEM, err := os.ReadFile(certPath); err == nil {
		if keyPEM, err := os.ReadFile(keyPath); err == nil {
			if cert, key, ok := parseCertAndKey(certPEM, keyPEM); ok {
				if tlsCert, err := tls.X509KeyPair(certPEM, keyPEM); err == nil {
					return cert, key, tlsCert, certPEM, nil
				}
			}
		}
	}
	// 生成新的自签证书（ECDSA P-256）
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, tls.Certificate{}, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	host, _ := os.Hostname()
	dnsNames := []string{"localhost"}
	if host != "" && host != "localhost" {
		dnsNames = append(dnsNames, host)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "bbcast-server", Organization: []string{"BB Cast"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              dnsNames,
		IPAddresses:           localIPs(),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, tls.Certificate{}, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, tls.Certificate{}, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, tls.Certificate{}, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return nil, nil, tls.Certificate{}, nil, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return nil, nil, tls.Certificate{}, nil, err
	}
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, tls.Certificate{}, nil, err
	}
	return cert, key, tlsCert, certPEM, nil
}

func parseCertAndKey(certPEM, keyPEM []byte) (*x509.Certificate, crypto.Signer, bool) {
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyPEM)
	if cb == nil || kb == nil {
		return nil, nil, false
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, false
	}
	key, err := parsePrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil, false
	}
	return cert, key, true
}

// localIPs 返回写入证书 SAN 的 IP 列表（方案B下不用于 TLS 握手，但保留便于 -tls=true 直连场景）。
func localIPs() []net.IP {
	seen := make(map[string]bool)
	out := make([]net.IP, 0, 8)
	add := func(ip net.IP) {
		if ip == nil || ip.IsUnspecified() {
			return
		}
		k := ip.String()
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, ip)
	}
	add(net.ParseIP("127.0.0.1"))
	add(net.ParseIP("::1"))
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok {
				add(ipnet.IP)
			}
		}
	}
	return out
}
