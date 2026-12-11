// Package turnserver 在服务端进程内嵌入一个 TURN 中继。
//
// 为什么需要它：STUN 只能帮助双方发现公网地址，遇到对称 NAT、运营商级 NAT
// 或 UDP 被封的网络时仍然打不通。TURN 是 WebRTC 标准里的最后一跳，
// 由服务器分配 relay 地址并转发媒体，保证“任何网络都能连上”。
//
// 这里的实现跟随 DD-Remote 的思路：服务端不解析 SDP，只负责把 ICE 配置
// （STUN + TURN 临时凭据）下发给浏览器；浏览器把同一份配置放进 offer，
// Android answer 端直接复用，双方看到的是完全一致的 ICE 服务器列表。
package turnserver

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"strconv"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v4"
)

// Config 是内嵌 TURN 的启动参数。
type Config struct {
	Enabled  bool
	Port     int
	PublicIP string
	Realm    string
	Secret   string
	CredTTL  time.Duration
	MinPort  int
	MaxPort  int
}

// Server 持有 TURN 实例；未启用时为零值，所有方法都可安全调用。
type Server struct {
	srv      *turn.Server
	publicIP string
	port     int
	secret   string
	realm    string
	credTTL  time.Duration
}

// New 启动 UDP + TCP 两个 TURN 监听。
// UDP 是 WebRTC 首选；TCP 用于 UDP 被运营商封掉的网络，二者共用同一端口。
func New(cfg Config) (*Server, error) {
	if !cfg.Enabled || cfg.PublicIP == "" {
		return &Server{}, nil
	}
	ip := net.ParseIP(cfg.PublicIP)
	if ip == nil {
		return nil, fmt.Errorf("TURN_PUBLIC_IP 不是合法 IP: %q", cfg.PublicIP)
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("TURN_PORT 非法: %d", cfg.Port)
	}
	if cfg.Realm == "" {
		cfg.Realm = "bbcast"
	}
	if cfg.CredTTL <= 0 {
		cfg.CredTTL = time.Hour
	}
	secret := cfg.Secret
	if secret == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return nil, fmt.Errorf("生成 TURN 密钥失败: %w", err)
		}
		secret = hex.EncodeToString(buf)
	}

	udp, err := net.ListenPacket("udp4", "0.0.0.0:"+strconv.Itoa(cfg.Port))
	if err != nil {
		return nil, fmt.Errorf("TURN UDP 监听失败: %w", err)
	}
	tcp, err := net.Listen("tcp4", "0.0.0.0:"+strconv.Itoa(cfg.Port))
	if err != nil {
		_ = udp.Close()
		return nil, fmt.Errorf("TURN TCP 监听失败: %w", err)
	}

	loggerFactory := logging.NewDefaultLoggerFactory()
	loggerFactory.DefaultLogLevel = logging.LogLevelWarn

	if cfg.MinPort <= 0 {
		cfg.MinPort = 49160
	}
	if cfg.MaxPort < cfg.MinPort {
		cfg.MaxPort = cfg.MinPort + 40
	}
	if cfg.MaxPort > 65535 {
		return nil, fmt.Errorf("TURN_MAX_PORT 超出 65535: %d", cfg.MaxPort)
	}
	// 固定 relay 端口范围，Docker/路由器才能按范围做端口映射；
	// 随机端口在容器桥接网络下会因为外层没有映射而不可达。
	relay := &turn.RelayAddressGeneratorPortRange{
		RelayAddress: ip,
		Address:      "0.0.0.0",
		MinPort:      uint16(cfg.MinPort),
		MaxPort:      uint16(cfg.MaxPort),
		MaxRetries:   32,
	}
	srv, err := turn.NewServer(turn.ServerConfig{
		Realm:       cfg.Realm,
		AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, loggerFactory.NewLogger("turn")),
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn:            udp,
			RelayAddressGenerator: relay,
		}},
		ListenerConfigs: []turn.ListenerConfig{{
			Listener:              tcp,
			RelayAddressGenerator: relay,
		}},
	})
	if err != nil {
		_ = udp.Close()
		_ = tcp.Close()
		return nil, fmt.Errorf("TURN 启动失败: %w", err)
	}

	log.Printf("TURN 已启动: udp/tcp :%d, 公网 relay %s, relay 端口 %d-%d", cfg.Port, ip, cfg.MinPort, cfg.MaxPort)
	return &Server{
		srv:      srv,
		publicIP: ip.String(),
		port:     cfg.Port,
		secret:   secret,
		realm:    cfg.Realm,
		credTTL:  cfg.CredTTL,
	}, nil
}

// Enabled 表示 TURN 是否真正在运行。
func (s *Server) Enabled() bool { return s != nil && s.srv != nil }

// ICEConfig 返回可直接交给 RTCPeerConnection 的 iceServers。
// 使用 TURN REST 临时凭据：有效期短、可轮换，不把长期密码写进前端。
func (s *Server) ICEConfig() ([]ICEServer, error) {
	if !s.Enabled() {
		return nil, nil
	}
	username, password, err := turn.GenerateLongTermCredentials(s.secret, s.credTTL)
	if err != nil {
		return nil, err
	}
	host := net.JoinHostPort(s.publicIP, strconv.Itoa(s.port))
	return []ICEServer{{
		URLs: []string{
			"turn:" + host + "?transport=udp",
			"turn:" + host + "?transport=tcp",
		},
		Username:   username,
		Credential: password,
	}}, nil
}

// Close 停止 TURN 并释放 relay 端口。
func (s *Server) Close() error {
	if !s.Enabled() {
		return nil
	}
	return s.srv.Close()
}

// ICEServer 与浏览器 RTCIceServer 字段一一对应。
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}
