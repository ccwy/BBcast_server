package turnserver

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v4"
)

func TestICEConfigDisabled(t *testing.T) {
	s, err := New(Config{Enabled: false, PublicIP: "127.0.0.1", Port: 3478})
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
