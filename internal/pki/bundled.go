package pki

import (
	"embed"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

// 打包时生成的自签证书（工作流 cert job 用 openssl 生成，10 年有效）：
//   - 证书公钥同时内置进客户端 assets/server_pubkey.crt，替代旧的 SERVER_PUBKEY 下载；
//   - 证书+私钥放进 bundled/ 后随服务端二进制内嵌（Docker 镜像 / SPK / 裸二进制都带），
//     首次启动释放到证书目录供服务端调用，之后换证走控制台「证书」页的既有流程。
//
// 仓库里 bundled/ 只有 .gitkeep（本地源码构建无内嵌证书，行为与以前一致：
// 证书目录缺证书仍拒绝启动）；生成文件被 .gitignore 忽略，不得提交私钥到仓库。
//
//go:embed all:bundled
var bundledFS embed.FS

// ReleaseBundled 证书目录为空时，把打包内嵌的证书+私钥释放为 server.crt/server.key。
// 已有任一文件（哪怕只有一张）绝不覆盖；无内嵌证书（源码构建）返回 (false, nil)。
// 调用方须先确认旧布局（数据根目录）也没有证书，避免内嵌证书盖掉旧安装的现用证书。
func ReleaseBundled(dir string) (bool, error) {
	certPEM, err := bundledFS.ReadFile("bundled/server.crt")
	if err != nil || len(certPEM) == 0 {
		return false, nil
	}
	keyPEM, err := bundledFS.ReadFile("bundled/server.key")
	if err != nil || len(keyPEM) == 0 {
		return false, fmt.Errorf("打包内嵌证书缺私钥，拒绝释放")
	}
	return releaseBundled(dir, certPEM, keyPEM)
}

func releaseBundled(dir string, certPEM, keyPEM []byte) (bool, error) {
	// 先校验配对再落盘：坏证书不写进证书目录，避免把可恢复的空目录变成半套文件。
	chain, err := parseCertChainBytes(certPEM)
	if err != nil {
		return false, fmt.Errorf("打包内嵌证书无法识别: %w", err)
	}
	key, err := parsePrivateKeyBytes(keyPEM)
	if err != nil {
		return false, fmt.Errorf("打包内嵌私钥无法识别: %w", err)
	}
	paired := false
	for _, c := range chain {
		if checkPair(c, key) == nil {
			paired = true
			break
		}
	}
	if !paired {
		return false, fmt.Errorf("打包内嵌证书与私钥不配对，拒绝释放")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	for _, p := range []string{certPath, keyPath} {
		if _, err := os.Lstat(p); err == nil {
			return false, nil // 已有证书不覆盖
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		return false, err
	}
	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		_ = os.Remove(certPath) // 回滚，避免留下无私钥的半套证书挡住下次释放
		return false, err
	}
	log.Printf("[证书] 已释放打包内嵌自签证书到 %s（首次启动）", dir)
	return true, nil
}
