package pki

import (
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 证书文件名候选：优先 server.crt，兼容 server.cer。
var certFileNames = []string{"server.crt", "server.cer"}

// 私钥文件名固定为 server.key。
const keyFileName = "server.key"

// PKI 只使用 data 目录下「既有」的证书与私钥：
//   - 传输层(TLS)：用这对证书提供 HTTPS / WSS；
//   - 应用层：用私钥对设备随机数签名，客户端用打包进 APK 的同一张证书的公钥验签。
//
// 本包**不生成、不覆盖**任何密钥材料：文件缺失、无法解析或证书与私钥不配对时一律返回错误，
// 由 main 拒绝启动。历史实现会在加载失败时静默重建一套新证书并覆盖原文件，
// 结果是把所有已分发客户端的内置公钥作废（表现为「服务端身份校验失败」死循环），这里已彻底移除。
type PKI struct {
	Cert        *x509.Certificate
	CertPEM     []byte
	CertPath    string
	KeyPath     string
	Fingerprint string
	TLS         tls.Certificate
	priv        crypto.Signer
}

// Ensure 加载并校验 data 目录下的证书与私钥（server.crt / server.cer + server.key）。
// 无论成功还是失败都会打印明确日志，便于在 docker logs 里直接定位问题。
func Ensure(dir string) (*PKI, error) {
	certPath, certPEM, cert, err := loadCert(dir)
	if err != nil {
		log.Printf("[证书] 加载失败: %v", err)
		return nil, err
	}

	keyPath := filepath.Join(dir, keyFileName)
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		err = fmt.Errorf("缺少私钥 %s（已找到证书 %s）。证书与私钥必须成对放入证书目录（默认 data/certs），"+
			"服务端不会自动生成；请把 server.key 放到同一目录后重启: %w", keyPath, certPath, err)
		log.Printf("[证书] 加载失败: %v", err)
		return nil, err
	}

	key, err := parsePrivateKey(keyPEM)
	if err != nil {
		err = fmt.Errorf("私钥 %s 无法解析（支持未加密的 PKCS#8 / PKCS#1(RSA) / SEC1(EC) PEM）: %w", keyPath, err)
		log.Printf("[证书] 加载失败: %v", err)
		return nil, err
	}

	if err := checkPair(cert, key); err != nil {
		err = fmt.Errorf("证书 %s 与私钥 %s 不配对: %w", certPath, keyPath, err)
		log.Printf("[证书] 校验失败: %v", err)
		return nil, err
	}

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		err = fmt.Errorf("证书 %s 与私钥 %s 无法组成 TLS 证书对: %w", certPath, keyPath, err)
		log.Printf("[证书] 校验失败: %v", err)
		return nil, err
	}

	sum := sha256.Sum256(cert.Raw)
	p := &PKI{
		Cert:        cert,
		CertPEM:     certPEM,
		CertPath:    certPath,
		KeyPath:     keyPath,
		Fingerprint: fingerprint(sum[:]),
		TLS:         tlsCert,
		priv:        key,
	}
	p.logLoaded()
	return p, nil
}

// Sign 用服务端私钥对 nonce 签名（先 SHA-256，再由私钥签名）。
// ECDSA 产出 ASN.1(DER) 签名（Java 用 SHA256withECDSA 验），RSA 产出 PKCS#1 v1.5 签名（Java 用 SHA256withRSA 验）。
func (p *PKI) Sign(nonce []byte) ([]byte, error) {
	if p.priv == nil {
		return nil, fmt.Errorf("服务端私钥不可用")
	}
	h := sha256.Sum256(nonce)
	return p.priv.Sign(rand.Reader, h[:], crypto.SHA256)
}

// logLoaded 打印一份完整、可直接与客户端内置证书对照的身份信息。
func (p *PKI) logLoaded() {
	log.Printf("[证书] 已加载 %s 与 %s，证书与私钥配对校验通过", p.CertPath, p.KeyPath)
	log.Printf("[证书] Subject=%s Issuer=%s", p.Cert.Subject.String(), p.Cert.Issuer.String())
	log.Printf("[证书] 序列号=%s 生效=%s 到期=%s",
		p.Cert.SerialNumber.Text(16),
		p.Cert.NotBefore.Format("2006-01-02 15:04:05 MST"),
		p.Cert.NotAfter.Format("2006-01-02 15:04:05 MST"))
	log.Printf("[证书] 密钥类型=%s 签名算法=%s", describePublicKey(p.Cert.PublicKey), p.Cert.SignatureAlgorithm)
	log.Printf("[证书] SHA-256 指纹: %s", p.Fingerprint)
	log.Printf("[证书] 客户端 APK 内置的 server_pubkey.crt 必须是这一张，否则设备握手验签会被拒绝")

	now := time.Now()
	switch {
	case now.Before(p.Cert.NotBefore):
		log.Printf("[证书] 警告：证书尚未生效（本机时间 %s），设备会报证书无效；请先校正服务器时间",
			now.Format("2006-01-02 15:04:05 MST"))
	case now.After(p.Cert.NotAfter):
		log.Printf("[证书] 警告：证书已过期（本机时间 %s），设备会报证书无效；请更换证书并重新打包客户端",
			now.Format("2006-01-02 15:04:05 MST"))
	}
}

// loadCert 依次尝试 server.crt / server.cer，读取并解析第一张证书。
func loadCert(dir string) (string, []byte, *x509.Certificate, error) {
	var tried []string
	for _, name := range certFileNames {
		p := filepath.Join(dir, name)
		tried = append(tried, p)
		pemBytes, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		cert, err := parseCert(pemBytes)
		if err != nil {
			return "", nil, nil, fmt.Errorf("证书文件 %s 无法解析: %w", p, err)
		}
		return p, pemBytes, cert, nil
	}
	return "", nil, nil, fmt.Errorf("data 目录下没有证书文件（已尝试 %s）。请把证书放成 %s、"+
		"私钥放成 %s 后重启，服务端不会自动生成",
		strings.Join(tried, "、"), filepath.Join(dir, certFileNames[0]), filepath.Join(dir, keyFileName))
}

func parseCert(pemBytes []byte) (*x509.Certificate, error) {
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, fmt.Errorf("未找到 CERTIFICATE PEM 块（文件需以 -----BEGIN CERTIFICATE----- 开头）")
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		return cert, nil
	}
}

// parsePrivateKey 兼容 PKCS#8 / PKCS#1(RSA) / SEC1(EC) 三种未加密私钥编码。
// 逐个跳过非私钥块：openssl 生成的 EC 私钥前常带一段 "EC PARAMETERS"，不能因此判定文件非法。
func parsePrivateKey(pemBytes []byte) (crypto.Signer, error) {
	var seen []string
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		seen = append(seen, block.Type)
		if strings.Contains(block.Type, "ENCRYPTED") || x509.IsEncryptedPEMBlock(block) {
			return nil, fmt.Errorf("私钥被口令加密，请提供未加密的私钥 PEM")
		}
		switch block.Type {
		case "PRIVATE KEY":
			k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("PKCS#8 私钥解析失败: %w", err)
			}
			s, ok := k.(crypto.Signer)
			if !ok {
				return nil, fmt.Errorf("PKCS#8 私钥类型 %T 不支持签名", k)
			}
			return s, nil
		case "RSA PRIVATE KEY":
			return x509.ParsePKCS1PrivateKey(block.Bytes)
		case "EC PRIVATE KEY":
			return x509.ParseECPrivateKey(block.Bytes)
		case "EC PARAMETERS", "CERTIFICATE":
			// 常见的伴随块，跳过
		default:
			// 未知块先跳过，文件末尾若仍无结果再报错
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("未找到 PRIVATE KEY PEM 块（文件需以 -----BEGIN PRIVATE KEY----- 开头）")
	}
	return nil, fmt.Errorf("未找到可用的私钥块（文件中的 PEM 块依次为 %s）", strings.Join(seen, "、"))
}

// checkPair 校验证书公钥与私钥是否为一对：比较两者的 PKIX DER 编码。
func checkPair(cert *x509.Certificate, key crypto.Signer) error {
	certDER, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return fmt.Errorf("导出证书公钥失败: %w", err)
	}
	keyDER, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return fmt.Errorf("导出私钥公钥失败: %w", err)
	}
	if string(certDER) != string(keyDER) {
		return fmt.Errorf("证书公钥(%s) 与私钥公钥(%s) 不一致",
			describePublicKey(cert.PublicKey), describePublicKey(key.Public()))
	}
	return nil
}

func describePublicKey(pub crypto.PublicKey) string {
	if pub == nil {
		return "nil"
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return fmt.Sprintf("%T", pub)
	}
	sum := sha256.Sum256(der)
	return fmt.Sprintf("%T/%s", pub, fingerprint(sum[:])[:23])
}

func fingerprint(b []byte) string {
	h := strings.ToUpper(hex.EncodeToString(b))
	parts := make([]string, 0, len(h)/2)
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}
