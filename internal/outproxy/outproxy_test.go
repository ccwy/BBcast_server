package outproxy

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func req(raw string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, raw, nil)
	return r
}

func TestParseSynologyProxyConf(t *testing.T) {
	// 启用 + https 分离 + 认证
	httpP, httpsP, err := parseSynologyProxyConf(strings.NewReader(
		"proxy_enabled=yes\nhttp_host=192.168.1.2\nhttp_port=7890\n" +
			"https_host=proxy.example.com\nhttps_port=8443\n" +
			"auth_enabled=yes\nproxy_user=u1\nproxy_pwd=p=ss\n"))
	if err != nil {
		t.Fatal(err)
	}
	if httpP == nil || httpP.Host != "192.168.1.2:7890" || httpP.Scheme != "http" {
		t.Fatalf("httpP=%v", httpP)
	}
	if httpsP == nil || httpsP.Host != "proxy.example.com:8443" {
		t.Fatalf("httpsP=%v", httpsP)
	}
	if pw, _ := httpsP.User.Password(); httpsP.User.Username() != "u1" || pw != "p=ss" {
		t.Fatalf("auth=%v", httpsP.User)
	}
	if strings.Contains(Redacted(httpsP), "p=ss") || strings.Contains(Redacted(httpsP), "u1") {
		t.Fatalf("Redacted 泄露认证: %s", Redacted(httpsP))
	}

	// 未启用
	httpP, httpsP, err = parseSynologyProxyConf(strings.NewReader(
		"proxy_enabled=no\nhttp_host=192.168.1.2\nhttp_port=7890\n"))
	if err != nil || httpP != nil || httpsP != nil {
		t.Fatalf("disabled: %v %v %v", httpP, httpsP, err)
	}

	// 只配 http、无认证、无端口：https 目标用同一代理（DSM 默认 HTTPS 与 HTTP 相同）
	httpP, httpsP, err = parseSynologyProxyConf(strings.NewReader(
		"proxy_enabled=yes\nhttp_host=proxy.local\n"))
	if err != nil || httpP == nil || httpP.Host != "proxy.local" || httpP.User != nil ||
		httpsP == nil || httpsP.Host != "proxy.local" {
		t.Fatalf("http only: %v %v %v", httpP, httpsP, err)
	}

	// 坏行报错且不回显内容
	if _, _, err = parseSynologyProxyConf(strings.NewReader("proxy_pwd secret\n")); err == nil ||
		strings.Contains(err.Error(), "secret") {
		t.Fatalf("bad line err=%v", err)
	}
}

func withProxyConf(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proxy.conf")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := synologyProxyConfPath
	synologyProxyConfPath = path
	synoCache.Lock()
	synoCache.loaded = false
	synoCache.Unlock()
	t.Cleanup(func() {
		synologyProxyConfPath = old
		synoCache.Lock()
		synoCache.loaded = false
		synoCache.Unlock()
	})
}

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
}

func TestProxyForRequestSynologyAndBypassLocal(t *testing.T) {
	clearProxyEnv(t)
	withProxyConf(t, "proxy_enabled=yes\nhttp_host=192.168.1.2\nhttp_port=7890\nhttps_host=192.168.1.3\nhttps_port=7891\n")

	p, err := ProxyForRequest(req("https://github.com/x.apk"))
	if err != nil || p == nil || p.Host != "192.168.1.3:7891" {
		t.Fatalf("https target: %v %v", p, err)
	}
	p, err = ProxyForRequest(req("http://example.com/x.apk"))
	if err != nil || p == nil || p.Host != "192.168.1.2:7890" {
		t.Fatalf("http target: %v %v", p, err)
	}
	for _, local := range []string{"http://127.0.0.1:8080/x", "http://192.168.1.10/x",
		"http://10.0.0.5/x", "http://nas.local/x", "http://localhost/x", "http://[::1]/x"} {
		p, err = ProxyForRequest(req(local))
		if err != nil || p != nil {
			t.Fatalf("local %s should bypass: %v %v", local, p, err)
		}
	}
	if !IsProxyEndpoint("192.168.1.3:7891") || IsProxyEndpoint("192.168.1.3:9999") ||
		IsProxyEndpoint("github.com:443") {
		t.Fatal("IsProxyEndpoint mismatch")
	}
}

func TestEnvProxyPriorityAndNoProxy(t *testing.T) {
	clearProxyEnv(t)
	withProxyConf(t, "proxy_enabled=yes\nhttp_host=192.168.1.2\nhttp_port=7890\nhttps_host=192.168.1.2\nhttps_port=7890\n")
	t.Setenv("HTTPS_PROXY", "http://user:secret@10.0.0.9:3128")
	t.Setenv("NO_PROXY", "example.com,10.0.0.0/8,.internal.test")

	p, err := ProxyForRequest(req("https://github.com/x.apk"))
	if err != nil || p == nil || p.Host != "10.0.0.9:3128" {
		t.Fatalf("env should win over proxy.conf: %v %v", p, err)
	}
	for _, bypass := range []string{"https://example.com/x", "https://a.example.com/x",
		"https://10.1.2.3/x", "https://svc.internal.test/x", "https://localhost/x"} {
		p, err = ProxyForRequest(req(bypass))
		if err != nil || p != nil {
			t.Fatalf("NO_PROXY %s: %v %v", bypass, p, err)
		}
	}
	if !IsProxyEndpoint("10.0.0.9:3128") || IsProxyEndpoint("192.168.1.2:7890") {
		t.Fatal("env proxy endpoint mismatch")
	}
	// 无 scheme 的环境代理
	t.Setenv("HTTPS_PROXY", "10.0.0.9:3128")
	p, err = ProxyForRequest(req("https://github.com/x.apk"))
	if err != nil || p == nil || p.Scheme != "http" || p.Host != "10.0.0.9:3128" {
		t.Fatalf("schemeless env proxy: %v %v", p, err)
	}
}
