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
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v4"
)

// Config 是内嵌 TURN 的启动参数。
type Config struct {
	Enabled bool
	Port    int
	// PublicIP 是公网地址：可以填 IPv4，也可以填域名。填域名时会解析成 IPv4
	// 作为 relay 地址，并把域名写进下发给浏览器的 turn: URL，DNS 变了客户端也能重新解析。
	PublicIP string
	Realm    string
	Secret   string
	CredTTL  time.Duration
	MinPort  int
	MaxPort  int
}

// Server 持有 TURN 实例；未启用时为零值，所有方法都可安全调用。
type Server struct {
	srv        *turn.Server
	publicHost string
	relay      *relayGenerator
	port       int
	secret     string
	realm      string
	credTTL    time.Duration
}

// New 启动 UDP + TCP 两个 TURN 监听。
// UDP 是 WebRTC 首选；TCP 用于 UDP 被运营商封掉的网络，二者共用同一端口。
func New(cfg Config) (*Server, error) {
	if !cfg.Enabled || strings.TrimSpace(cfg.PublicIP) == "" {
		return &Server{}, nil
	}
	publicHost := strings.TrimSpace(cfg.PublicIP)
	ip, err := resolveIPv4(publicHost)
	if err != nil {
		return nil, err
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
	// 域名会周期性重新解析：IP 变了以后新分配走新地址，旧连接由客户端重连恢复。
	relay := newRelayGenerator(publicHost, ip, cfg.MinPort, cfg.MaxPort)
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

	relayDesc := publicHost
	if publicHost != ip.String() {
		relayDesc = fmt.Sprintf("%s (%s)", publicHost, ip)
	}
	log.Printf("TURN 已启动: udp/tcp :%d, 公网 relay %s, relay 端口 %d-%d", cfg.Port, relayDesc, cfg.MinPort, cfg.MaxPort)
	return &Server{
		srv:        srv,
		publicHost: publicHost,
		relay:      relay,
		port:       cfg.Port,
		secret:     secret,
		realm:      cfg.Realm,
		credTTL:    cfg.CredTTL,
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
	host := net.JoinHostPort(s.publicHost, strconv.Itoa(s.port))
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

// resolveIPv4 把 TURN_PUBLIC_IP 解析成 IPv4。
// TURN 的 UDP/TCP 监听目前都是 ipv4，IPv6 字面量会被明确拒绝，避免启动后才出现不可达的 relay 地址。
func resolveIPv4(raw string) (net.IP, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return nil, fmt.Errorf("TURN_PUBLIC_IP 为空")
	}
	if ip := net.ParseIP(host); ip != nil {
		v4 := ip.To4()
		if v4 == nil {
			return nil, fmt.Errorf("TURN_PUBLIC_IP 目前只支持 IPv4: %q", raw)
		}
		return v4, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, fmt.Errorf("解析 TURN_PUBLIC_IP 域名 %q 失败: %w", raw, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("TURN_PUBLIC_IP 域名 %q 没有 A 记录", raw)
	}
	v4 := ips[0].To4()
	if v4 == nil {
		return nil, fmt.Errorf("TURN_PUBLIC_IP 域名 %q 没有可用的 IPv4 地址", raw)
	}
	return v4, nil
}

// relayGenerator 在每次需要分配 relay 时检查域名解析结果。
// 缓存 1 分钟，避免每个 ICE allocation 都打 DNS；解析失败时保留上一次成功的地址，
// 不让一次 DNS 抖动把正在工作的 TURN 直接打挂。
type relayGenerator struct {
	host    string
	minPort int
	maxPort int
	ttl     time.Duration
	resolve func(string) (net.IP, error)

	mu          sync.Mutex
	generator   *turn.RelayAddressGeneratorPortRange
	lastAttempt time.Time
}

func newRelayGenerator(host string, ip net.IP, minPort, maxPort int) *relayGenerator {
	return &relayGenerator{
		host:    host,
		minPort: minPort,
		maxPort: maxPort,
		ttl:     time.Minute,
		resolve: resolveIPv4,
		generator: &turn.RelayAddressGeneratorPortRange{
			RelayAddress: ip,
			Address:      "0.0.0.0",
			MinPort:      uint16(minPort),
			MaxPort:      uint16(maxPort),
			MaxRetries:   32,
		},
		lastAttempt: time.Now(),
	}
}

func (g *relayGenerator) current() (*turn.RelayAddressGeneratorPortRange, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.generator != nil && time.Since(g.lastAttempt) < g.ttl {
		if err := g.generator.Validate(); err != nil {
			return nil, err
		}
		return g.generator, nil
	}
	// 先记下尝试时间：DNS 失败时下个 allocation 不会立刻再阻塞一次，
	// 而是继续用上一次成功的地址，等 TTL 后再试。
	g.lastAttempt = time.Now()
	ip, err := g.resolve(g.host)
	if err != nil {
		if g.generator != nil {
			return g.generator, nil
		}
		return nil, err
	}
	if g.generator == nil || !g.generator.RelayAddress.Equal(ip) {
		g.generator = &turn.RelayAddressGeneratorPortRange{
			RelayAddress: ip,
			Address:      "0.0.0.0",
			MinPort:      uint16(g.minPort),
			MaxPort:      uint16(g.maxPort),
			MaxRetries:   32,
		}
		log.Printf("[TURN] 公网地址更新: %s -> %s", g.host, ip)
	}
	if err := g.generator.Validate(); err != nil {
		return nil, err
	}
	return g.generator, nil
}

func (g *relayGenerator) Validate() error {
	_, err := g.current()
	return err
}

func (g *relayGenerator) AllocatePacketConn(network string, requestedPort int) (net.PacketConn, net.Addr, error) {
	gen, err := g.current()
	if err != nil {
		return nil, nil, err
	}
	return gen.AllocatePacketConn(network, requestedPort)
}

func (g *relayGenerator) AllocateConn(network string, requestedPort int) (net.Conn, net.Addr, error) {
	gen, err := g.current()
	if err != nil {
		return nil, nil, err
	}
	return gen.AllocateConn(network, requestedPort)
}

// ICEServer 与浏览器 RTCIceServer 字段一一对应。
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}
