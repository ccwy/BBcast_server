package turnserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v4"
)

func TestICEConfigDisabled(t *testing.T) {
	s, err := New(Config{Enabled: false, PublicIP: "127.0.0.1", Port: 49200})
	if err != nil {
		t.Fatal(err)
	}
	if s.Enabled() {
		t.Fatal("disabled server should not be enabled")
	}
	ice, err := s.ICEConfig()
	if err != nil || len(ice) != 0 {
		t.Fatalf("disabled ICEConfig = %v, %v", ice, err)
	}
	_ = s.Close()
}

func TestStartAndIssueTURNCredentials(t *testing.T) {
	// 拿一个空闲端口，避免和本机已有 TURN 冲突。
	ln, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.LocalAddr().(*net.UDPAddr).Port
	_ = ln.Close()

	s, err := New(Config{
		Enabled:  true,
		Port:     port,
		PublicIP: "127.0.0.1",
		Realm:    "bbcast-test",
		Secret:   "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.Enabled() {
		t.Fatal("server should be enabled")
	}
	ice, err := s.ICEConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(ice) != 1 || len(ice[0].URLs) != 2 {
		t.Fatalf("unexpected ICE config: %+v", ice)
	}
	if ice[0].Username == "" || ice[0].Credential == "" {
		t.Fatal("TURN credentials must not be empty")
	}
	for _, u := range ice[0].URLs {
		if !strings.Contains(u, "turn:127.0.0.1:") {
			t.Fatalf("unexpected TURN URL: %s", u)
		}
	}
}

// 用真实 TURN 客户端申请 relay，验证下发的临时凭据确实能完成 Allocate。
func TestTURNAllocationWithIssuedCredentials(t *testing.T) {
	ln, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.LocalAddr().(*net.UDPAddr).Port
	_ = ln.Close()

	s, err := New(Config{
		Enabled: true, Port: port, PublicIP: "127.0.0.1", Realm: "bbcast-test", Secret: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ice, err := s.ICEConfig()
	if err != nil || len(ice) != 1 {
		t.Fatalf("ICEConfig: %+v, %v", ice, err)
	}

	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	c, err := turn.NewClient(&turn.ClientConfig{
		STUNServerAddr: addr,
		TURNServerAddr: addr,
		Conn:           conn,
		Username:       ice[0].Username,
		Password:       ice[0].Credential,
		Realm:          "bbcast-test",
		LoggerFactory:  logging.NewDefaultLoggerFactory(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Listen(); err != nil {
		t.Fatal(err)
	}
	relay, err := c.Allocate()
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if relay.LocalAddr() == nil {
		t.Fatal("relay address is nil")
	}
	_ = relay.Close()
	time.Sleep(50 * time.Millisecond)
}

func TestTURNSelfCheck(t *testing.T) {
	ln, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.LocalAddr().(*net.UDPAddr).Port
	_ = ln.Close()

	s, err := New(Config{
		Enabled: true, Port: port, PublicIP: "127.0.0.1", Realm: "bbcast-test", Secret: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	results, err := s.SelfCheck(context.Background())
	if err != nil {
		t.Fatalf("SelfCheck failed: %v", err)
	}
	if len(results) != 1 || results[0].Relay == "" {
		t.Fatalf("unexpected self check results: %+v", results)
	}
}

func TestTURNDomainPublicHost(t *testing.T) {
	ln, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.LocalAddr().(*net.UDPAddr).Port
	_ = ln.Close()

	s, err := New(Config{
		Enabled: true, Port: port, PublicIP: "localhost", Realm: "bbcast-test", Secret: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ice, err := s.ICEConfig()
	if err != nil || len(ice) != 1 {
		t.Fatalf("ICEConfig: %+v, %v", ice, err)
	}
	for _, u := range ice[0].URLs {
		if !strings.Contains(u, "turn:localhost:") {
			t.Fatalf("域名应保留在 TURN URL 中，实际: %s", u)
		}
	}
}

func TestResolvePublicIPv4AndIPv6(t *testing.T) {
	addr, err := resolvePublic("127.0.0.1")
	if err != nil || addr.v4 == nil || addr.v6 != nil || addr.host != "127.0.0.1" {
		t.Fatalf("resolve 127.0.0.1 = %+v, %v", addr, err)
	}
	addr, err = resolvePublic("::1")
	if err != nil || addr.v4 != nil || addr.v6 == nil || addr.host != "::1" {
		t.Fatalf("resolve ::1 = %+v, %v", addr, err)
	}
	addr, err = resolvePublic("[::1]")
	if err != nil || addr.v6 == nil || addr.host != "::1" {
		t.Fatalf("resolve [::1] = %+v, %v", addr, err)
	}
	addr, err = resolvePublic("localhost")
	if err != nil || (addr.v4 == nil && addr.v6 == nil) {
		t.Fatalf("resolve localhost = %+v, %v", addr, err)
	}
	if ip, err := resolveFamily("::1", 6); err != nil || ip.To4() != nil {
		t.Fatalf("resolveFamily ::1/6 = %v, %v", ip, err)
	}
	if _, err := resolveFamily("::1", 4); err == nil {
		t.Fatal("IPv6 字面量不应被当成 IPv4")
	}
}

func TestRelayGeneratorRefreshesDomain(t *testing.T) {
	g := newRelayGenerator("turn.example.test", net.ParseIP("192.0.2.10"), 4, 49160, 49199)
	g.ttl = 0
	calls := 0
	g.resolve = func(string, int) (net.IP, error) {
		calls++
		if calls == 1 {
			return net.ParseIP("192.0.2.11"), nil
		}
		return nil, errors.New("dns down")
	}

	first, err := g.current()
	if err != nil || !first.RelayAddress.Equal(net.ParseIP("192.0.2.11")) {
		t.Fatalf("第一次解析: %v, %v", first, err)
	}
	// ttl=0 会立刻再解析；DNS 失败时保留上次成功地址，不能把 TURN 打挂。
	second, err := g.current()
	if err != nil || !second.RelayAddress.Equal(net.ParseIP("192.0.2.11")) {
		t.Fatalf("DNS 失败后应保留旧地址: %v, %v", second, err)
	}
	if calls != 2 {
		t.Fatalf("期望解析两次，实际 %d", calls)
	}
}

func TestTURNIpv6ListenerAndRelay(t *testing.T) {
	// 先确认内核支持 IPv6；CI/部分容器没有 ::1 时跳过，不影响 IPv4 用例。
	probe, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 unavailable: %v", err)
	}
	_ = probe.Close()

	ln, err := net.ListenPacket("udp6", "[::]:0")
	if err != nil {
		t.Skipf("IPv6 wildcard bind unavailable: %v", err)
	}
	port := ln.LocalAddr().(*net.UDPAddr).Port
	_ = ln.Close()

	s, err := New(Config{
		Enabled: true, Port: port, PublicIP: "::1", Realm: "bbcast-test", Secret: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ice, err := s.ICEConfig()
	if err != nil || len(ice) != 1 {
		t.Fatalf("ICEConfig: %+v, %v", ice, err)
	}
	for _, u := range ice[0].URLs {
		if !strings.Contains(u, "turn:[::1]:") {
			t.Fatalf("IPv6 TURN URL 格式错误: %s", u)
		}
	}

	// Pion 的 turn.Client 目前把 STUN/TURN 地址硬编码成 udp4，不能用来测 IPv6；
	// 这里直接验证 IPv6 relay 生成器能绑定 udp6 并返回 ::1 的 relay 地址。
	relay := newRelayGenerator("::1", net.ParseIP("::1"), 6, 49160, 49199)
	gen, err := relay.current()
	if err != nil {
		t.Fatal(err)
	}
	conn, addr, err := gen.AllocatePacketConn("udp6", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok || udpAddr.IP.To4() != nil || udpAddr.IP.String() != "::1" {
		t.Fatalf("IPv6 relay 地址错误: %v", addr)
	}
}

// DDNS 换 IP 后自检要绕过 1 分钟缓存立即重解析，否则健康日志停在旧 relay IP。
func TestRelayGeneratorForceRefreshBypassesTTL(t *testing.T) {
	g := newRelayGenerator("turn.example.test", net.ParseIP("192.0.2.10"), 4, 49160, 49199)
	calls := 0
	g.resolve = func(string, int) (net.IP, error) {
		calls++
		return net.ParseIP("192.0.2.11"), nil
	}
	// TTL 内普通分配不重解析，仍是旧地址。
	cur, err := g.current()
	if err != nil || !cur.RelayAddress.Equal(net.ParseIP("192.0.2.10")) || calls != 0 {
		t.Fatalf("TTL 内不应重解析: %v, %v, calls=%d", cur, err, calls)
	}
	// 强制刷新立即拿到新地址。
	cur, err = g.currentForce(true)
	if err != nil || !cur.RelayAddress.Equal(net.ParseIP("192.0.2.11")) || calls != 1 {
		t.Fatalf("强制刷新应更新地址: %v, %v, calls=%d", cur, err, calls)
	}
}

// 启动时 TURN_PUBLIC_IP 解析失败不再永久禁用：EnsureStarted 重试一次，
// DNS 恢复后启用；并发调用串行，只绑定一次。明确关闭（Enabled=false）不重试。
func TestEnsureStartedRetriesAfterDNSFailure(t *testing.T) {
	ln, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("UDP unavailable: %v", err)
	}
	port := ln.LocalAddr().(*net.UDPAddr).Port
	_ = ln.Close()

	orig := resolvePublicFn
	defer func() { resolvePublicFn = orig }()
	calls := 0
	resolvePublicFn = func(raw string) (publicAddress, error) {
		calls++
		if calls <= 3 { // New 的 3 次启动尝试全部失败
			return publicAddress{}, errors.New("dns down")
		}
		return publicAddress{host: "127.0.0.1", v4: net.ParseIP("127.0.0.1")}, nil
	}

	s, err := New(Config{Enabled: true, Port: port, PublicIP: "turn.example.test", Realm: "bbcast-test", Secret: "test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Enabled() || s.InitError() == "" {
		t.Fatalf("启动解析失败应未启用且有 initErr: enabled=%v initErr=%q", s.Enabled(), s.InitError())
	}

	done := make(chan struct{}, 8)
	for i := 0; i < 8; i++ {
		go func() { s.EnsureStarted(); done <- struct{}{} }()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if !s.Enabled() || s.InitError() != "" {
		t.Fatalf("重试后应启用且清 initErr: enabled=%v initErr=%q", s.Enabled(), s.InitError())
	}
	if calls != 4 {
		t.Fatalf("并发重试应只解析一次（串行），实际总调用 %d", calls)
	}
	ice, err := s.ICEConfig()
	if err != nil || len(ice) != 1 {
		t.Fatalf("重试启用后应下发 TURN ICE: %+v, %v", ice, err)
	}
	// 已启用再调用不重复初始化。
	s.EnsureStarted()
	if calls != 4 {
		t.Fatalf("已启用不应再解析，实际总调用 %d", calls)
	}

	off, err := New(Config{Enabled: false, Port: port, PublicIP: "turn.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	off.EnsureStarted()
	if off.Enabled() || calls != 4 {
		t.Fatalf("明确关闭不应重试: enabled=%v calls=%d", off.Enabled(), calls)
	}
}
