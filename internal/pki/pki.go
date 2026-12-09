package pki

import (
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

type PKI struct {
	CACertPEM   []byte
	Fingerprint string
	TLS         tls.Certificate
}

func Ensure(dir string) (*PKI, error) {
	if err := applyEnvCA(dir); err != nil {
		return nil, err
	}
	caCertPath := filepath.Join(dir, "ca.crt")
	caKeyPath := filepath.Join(dir, "ca.key")
	srvCertPath := filepath.Join(dir, "server.crt")
	srvKeyPath := filepath.Join(dir, "server.key")

	caCert, caKey, err := loadOrCreateCA(caCertPath, caKeyPath)
	if err != nil {
		return nil, err
	}

	var tlsCert tls.Certificate
	if _, err := os.Stat(srvCertPath); err == nil {
		if _, err := os.Stat(srvKeyPath); err == nil {
			tlsCert, err = tls.LoadX509KeyPair(srvCertPath, srvKeyPath)
			if err != nil {
				return nil, err
			}
		}
	}
	if len(tlsCert.Certificate) == 0 {
		tlsCert, err = issueServerCert(caCert, caKey, srvCertPath, srvKeyPath)
		if err != nil {
			return nil, err
		}
	}

	caPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(caCert.Raw)
	return &PKI{CACertPEM: caPEM, Fingerprint: fingerprint(sum[:]), TLS: tlsCert}, nil
}

// applyEnvCA 支持托管环境通过环境变量注入固定 CA（证书与 PKCS8 私钥均为 PEM 的 Base64），
// 使部署/实例重建后设备入网用的 CA 指纹保持不变。注入值写入数据目录后沿用原有加载逻辑。
func applyEnvCA(dir string) error {
	certB64 := strings.TrimSpace(os.Getenv("BBCAST_CA_CERT_B64"))
	keyB64 := strings.TrimSpace(os.Getenv("BBCAST_CA_KEY_B64"))
	if certB64 == "" && keyB64 == "" {
		return nil
	}
	if certB64 == "" || keyB64 == "" {
		return fmt.Errorf("BBCAST_CA_CERT_B64 与 BBCAST_CA_KEY_B64 必须同时设置")
	}
	certPEM, err := base64.StdEncoding.DecodeString(certB64)
	if err != nil {
		return fmt.Errorf("CA 证书 Base64 无效: %w", err)
	}
	keyPEM, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil {
		return fmt.Errorf("CA 私钥 Base64 无效: %w", err)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return fmt.Errorf("CA 证书 PEM 无效")
	}
	if _, err := x509.ParseCertificate(certBlock.Bytes); err != nil {
		return fmt.Errorf("CA 证书解析失败: %w", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return fmt.Errorf("CA 私钥 PEM 无效")
	}
	if _, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err != nil {
		return fmt.Errorf("CA 私钥解析失败: %w", err)
	}

	certPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")
	old, _ := os.ReadFile(certPath)
	changed := string(old) != string(certPEM)
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return err
	}
	if changed {
		// 旧服务端证书由旧 CA 签发，CA 变化后必须重新签发。
		_ = os.Remove(filepath.Join(dir, "server.crt"))
		_ = os.Remove(filepath.Join(dir, "server.key"))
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

func loadOrCreateCA(certPath, keyPath string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	if certPEM, err := os.ReadFile(certPath); err == nil {
		keyPEM, err := os.ReadFile(keyPath)
		if err == nil {
			block, _ := pem.Decode(certPEM)
			keyBlock, _ := pem.Decode(keyPEM)
			if block != nil && keyBlock != nil {
				cert, err := x509.ParseCertificate(block.Bytes)
				if err == nil {
					keyAny, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
					if err == nil {
						if key, ok := keyAny.(*ecdsa.PrivateKey); ok {
							return cert, key, nil
						}
					}
				}
			}
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "BB Cast Central CA", Organization: []string{"BB Cast"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

// localIPs 返回写入服务器证书 SAN 的 IP 列表：始终包含 IPv4/IPv6 环回，
// 并加入本机所有网卡地址（含全局 IPv6），使客户端用 IP 字面量（如 [2001:db8::1]）直连时也能通过主机名校验。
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

func issueServerCert(caCert *x509.Certificate, caKey *ecdsa.PrivateKey, certPath, keyPath string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	host, _ := os.Hostname()
	dnsNames := []string{"localhost"}
	if host != "" && host != "localhost" {
		dnsNames = append(dnsNames, host)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "bbcast-server", Organization: []string{"BB Cast"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(5, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  localIPs(),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}
