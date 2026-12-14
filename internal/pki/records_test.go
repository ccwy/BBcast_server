package pki

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func recordStatus(p *PKI, fp string) string {
	for _, r := range p.Records() {
		if r.Fingerprint == fp {
			return r.Status
		}
	}
	return ""
}

// 记录生命周期：生成未使用 → 更换使用中、旧的已使用 → 重启状态保留 →
// 更换回旧记录证书（过渡链继续）→ 打包下载含证书+私钥。
func TestCertRecordsLifecycle(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, "old")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	oldFP := p.Fingerprint()
	if got := recordStatus(p, oldFP); got != "in_use" {
		t.Fatalf("初始证书状态应 in_use，实际 %q", got)
	}
	info, err := p.GeneratePending(10, "test-cert")
	if err != nil {
		t.Fatal(err)
	}
	if got := recordStatus(p, info.Fingerprint); got != "unused" {
		t.Fatalf("生成后状态应 unused，实际 %q", got)
	}
	// 记录持久化目录含证书+私钥+meta，私钥 0600
	recDir := filepath.Join(dir, "records", recordDirName(info.Fingerprint))
	for _, name := range []string{"server.crt", "server.key", "meta.json"} {
		if _, err := os.Stat(filepath.Join(recDir, name)); err != nil {
			t.Fatalf("记录文件 %s 缺失: %v", name, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(recDir, "server.key")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("记录私钥权限应 0600，实际 %o", fi.Mode().Perm())
	}
	if _, err := p.Rotate(); err != nil {
		t.Fatal(err)
	}
	if got := recordStatus(p, info.Fingerprint); got != "in_use" {
		t.Fatalf("更换后新证书应 in_use，实际 %q", got)
	}
	if got := recordStatus(p, oldFP); got != "used" {
		t.Fatalf("更换后旧证书应 used，实际 %q", got)
	}
	// 重启状态保留
	p2, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	if recordStatus(p2, info.Fingerprint) != "in_use" || recordStatus(p2, oldFP) != "used" {
		t.Fatal("重启后记录状态应保留")
	}
	// 打包下载：证书+私钥都在
	certB, keyB, ok := p2.Bundle("record", oldFP)
	if !ok || !strings.Contains(string(certB), "CERTIFICATE") || !strings.Contains(string(keyB), "PRIVATE KEY") {
		t.Fatal("记录打包应含证书+私钥")
	}
	if _, _, ok := p2.Bundle("record", "bad"); ok {
		t.Fatal("非法指纹应拒绝")
	}
	// 更换回旧记录证书
	steps, err := p2.RotateToRecord(oldFP)
	if err != nil {
		t.Fatal(err)
	}
	if p2.Fingerprint() != oldFP || len(steps) == 0 {
		t.Fatal("更换回旧记录后当前指纹应为旧证书且有过渡链")
	}
	if recordStatus(p2, oldFP) != "in_use" || recordStatus(p2, info.Fingerprint) != "used" {
		t.Fatal("换回后状态应互换")
	}
	if _, err := p2.RotateToRecord(oldFP); err == nil {
		t.Fatal("更换为正在使用的证书应报错")
	}
}

// 删除记录：使用中拒绝；待更换记录删除同时清 pending；已使用历史记录删除后
// 重启不复活，但 history 过渡链保留。
func TestDeleteCertRecord(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := mkPair(t, "old.example.com")
	writeFile(t, dir, "server.crt", certPEM)
	writeFile(t, dir, "server.key", keyPEM)
	p, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	oldFP := p.Fingerprint()
	if err := p.DeleteRecord(oldFP); err == nil {
		t.Fatal("使用中证书不应可删除")
	}
	if err := p.DeleteRecord("bad"); err == nil {
		t.Fatal("非法指纹应拒绝")
	}
	info, err := p.GeneratePending(10, "test-cert")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteRecord(info.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if recordStatus(p, info.Fingerprint) != "" {
		t.Fatal("删除后记录不应存在")
	}
	if _, pending, _ := p.Status(); pending != nil {
		t.Fatal("删除待更换记录应同时清掉 pending")
	}
	if _, err := os.Stat(filepath.Join(dir, "records", recordDirName(info.Fingerprint))); !os.IsNotExist(err) {
		t.Fatalf("记录目录应删除，stat err=%v", err)
	}
	p2, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	if recordStatus(p2, info.Fingerprint) != "" {
		t.Fatal("重启后已删除待更换记录不应复活")
	}
	// 换证后旧证书变已使用，删除其记录：重启不复活，过渡链仍在。
	info2, err := p2.GeneratePending(10, "test-cert")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p2.Rotate(); err != nil {
		t.Fatal(err)
	}
	if recordStatus(p2, oldFP) != "used" {
		t.Fatal("旧证书应为已使用")
	}
	if err := p2.DeleteRecord(oldFP); err != nil {
		t.Fatal(err)
	}
	p3, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	if recordStatus(p3, oldFP) != "" {
		t.Fatal("重启后已删除历史记录不应复活")
	}
	if recordStatus(p3, info2.Fingerprint) != "in_use" {
		t.Fatal("当前证书记录应保留")
	}
	if steps, ok := p3.Transition(); !ok || len(steps) == 0 {
		t.Fatal("删历史记录不应破坏 history 过渡链")
	}
	if err := p3.DeleteRecord(oldFP); err == nil {
		t.Fatal("重复删除不存在记录应报错")
	}
}
