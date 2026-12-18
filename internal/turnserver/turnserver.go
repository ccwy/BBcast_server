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
	"errors"
	"fmt"
	"io"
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
	// PublicIP 是公网地址：可以填 IPv4、IPv6 或域名。
	// 域名同时有 A/AAAA 时会同时启动 IPv4/IPv6 监听，并把域名写进下发给浏览器的 turn: URL。
	PublicIP string
	Realm    string
	Secret   string
	CredTTL  time.Duration
	MinPort  int
	MaxPort  int
}

// publicAddress 是 TURN_PUBLIC_IP 的解析结果。域名可能同时有 A 和 AAAA。
type publicAddress struct {
	host string
	v4   net.IP
	v6   net.IP
}

// Server 持有 TURN 实例；未启用时为零值，所有方法都可安全调用。
type Server struct {
	cfg Config

	// initMu 串行化 EnsureStarted 的重试初始化，防并发请求重复绑定监听。
	initMu sync.Mutex
	// stateMu 保护下面这组初始化状态：重试成功时整组替换，
	// 与并发的 Enabled/ICEConfig/SelfCheck 读取不能竞态。
	stateMu    sync.RWMutex
	closed     bool
	srv        *turn.Server
	publicHost string
	port       int
	secret     string
	realm      string
	credTTL    time.Duration
	families   []int
	generators []*relayGenerator
	minPort    int
	maxPort    int
	initErr    string

	checkMu      sync.Mutex
	healthMu     sync.Mutex
	lastChecks   []CheckResult
	lastCheckErr string
	lastCheckAt  time.Time
}

// New 启动 UDP + TCP 的 TURN 监听；IPv4/IPv6 按 TURN_PUBLIC_IP 自动启用。
// UDP 是 WebRTC 首选；TCP 用于 UDP 被运营商封掉的网络，二者共用同一端口。
func New(cfg Config) (*Server, error) {
	return newWithResolveAttempts(cfg, 3)
}

// newWithResolveAttempts 是 New 的本体；attempts 是 TURN_PUBLIC_IP 解析尝试次数
// （启动时 3 次短暂退避，运行中重试初始化只试 1 次，失败等下一次请求再试）。
func newWithResolveAttempts(cfg Config, attempts int) (*Server, error) {
	if !cfg.Enabled || strings.TrimSpace(cfg.PublicIP) == "" {
		return &Server{cfg: cfg}, nil
	}
	publicHost := strings.TrimSpace(cfg.PublicIP)
	// Docker 启动瞬间 127.0.0.11 内置 DNS 可能还没就绪；之前这里一次解析失败就
	// log.Fatalf，容器退出后被 restart 拉起才恢复。这里先短暂重试，仍失败则让
	// 服务端继续启动（仅 STUN），不要把整个容器打崩。
	resolved, err := resolvePublicWithRetry(publicHost, attempts)
	if err != nil {
		log.Printf("[TURN] 解析 TURN_PUBLIC_IP=%q 失败，TURN 暂不启用（仅 STUN），健康检查/下发 ICE 配置时重试初始化：%v", publicHost, err)
		return &Server{cfg: cfg, initErr: err.Error()}, nil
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

	loggerFactory := logging.NewDefaultLoggerFactory()
	loggerFactory.DefaultLogLevel = logging.LogLevelWarn

	if cfg.MinPort <= 0 {
		cfg.MinPort = 49160
	}
	if cfg.MaxPort < cfg.MinPort {
		cfg.MaxPort = cfg.MinPort + 39 // 默认 49160-49199，49200 留给 TURN 监听
	}
	if cfg.MaxPort > 65535 {
		return nil, fmt.Errorf("TURN_MAX_PORT 超出 65535: %d", cfg.MaxPort)
	}

	families := make([]int, 0, 2)
	if resolved.v4 != nil {
		families = append(families, 4)
	}
	if resolved.v6 != nil {
		families = append(families, 6)
	}
	isLiteral := net.ParseIP(normalizeHost(publicHost)) != nil

	var packetConfigs []turn.PacketConnConfig
	var listenerConfigs []turn.ListenerConfig
	var opened []io.Closer
	var activeFamilies []int
	var activeGenerators []*relayGenerator
	var firstErr error
	for _, family := range families {
		ip := resolved.v4
		if family == 6 {
			ip = resolved.v6
		}
		relay := newRelayGenerator(publicHost, ip, family, cfg.MinPort, cfg.MaxPort)
		packetCfg, listenerCfg, err := openFamily(cfg.Port, family, relay)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			// 域名同时有 A/AAAA 时，某一种协议族不可用（例如内核关闭 IPv6）不应拖垮另一种；
			// 但用户明确填了 IPv4/IPv6 字面量时，绑定失败必须报错，不能悄悄降级。
			if isLiteral || len(families) == 1 {
				closeClosers(opened)
				return nil, err
			}
			log.Printf("[TURN] IPv%d 监听不可用，继续使用其他协议族: %v", family, err)
			continue
		}
		packetConfigs = append(packetConfigs, packetCfg)
		listenerConfigs = append(listenerConfigs, listenerCfg)
		opened = append(opened, packetCfg.PacketConn, listenerCfg.Listener)
		activeFamilies = append(activeFamilies, family)
		activeGenerators = append(activeGenerators, relay)
	}
	if len(packetConfigs) == 0 {
		if firstErr != nil {
			return nil, fmt.Errorf("TURN 没有可用监听: %w", firstErr)
		}
		return nil, fmt.Errorf("TURN 没有可用监听")
	}

	srv, err := turn.NewServer(turn.ServerConfig{
		Realm:             cfg.Realm,
		AuthHandler:       turn.LongTermTURNRESTAuthHandler(secret, loggerFactory.NewLogger("turn")),
		PacketConnConfigs: packetConfigs,
		ListenerConfigs:   listenerConfigs,
	})
	if err != nil {
		closeClosers(opened)
		return nil, fmt.Errorf("TURN 启动失败: %w", err)
	}

	ips := make([]string, 0, 2)
	if resolved.v4 != nil {
		ips = append(ips, resolved.v4.String())
	}
	if resolved.v6 != nil {
		ips = append(ips, resolved.v6.String())
	}
	relayDesc := publicHost
	if publicHost != strings.Join(ips, ", ") {
		relayDesc = fmt.Sprintf("%s (%s)", publicHost, strings.Join(ips, ", "))
	}
	log.Printf("TURN 已启动: udp/tcp :%d, 公网 relay %s, relay 端口 %d-%d", cfg.Port, relayDesc, cfg.MinPort, cfg.MaxPort)

	return &Server{
		cfg:        cfg,
		srv:        srv,
		publicHost: resolved.host,
		port:       cfg.Port,
		secret:     secret,
		realm:      cfg.Realm,
		credTTL:    cfg.CredTTL,
		families:   activeFamilies,
		generators: activeGenerators,
		minPort:    cfg.MinPort,
		maxPort:    cfg.MaxPort,
	}, nil
}

// openFamily 打开一个协议族的 UDP/TCP 监听；任一个失败都会关掉已经打开的另一个。
func openFamily(port, family int, relay *relayGenerator) (turn.PacketConnConfig, turn.ListenerConfig, error) {
	udpNetwork, tcpNetwork, bind := "udp4", "tcp4", "0.0.0.0:%d"
	if family == 6 {
		udpNetwork, tcpNetwork, bind = "udp6", "tcp6", "[::]:%d"
	}
	udp, err := net.ListenPacket(udpNetwork, fmt.Sprintf(bind, port))
	if err != nil {
		return turn.PacketConnConfig{}, turn.ListenerConfig{}, fmt.Errorf("TURN IPv%d UDP 监听失败: %w", family, err)
	}
	tcp, err := net.Listen(tcpNetwork, fmt.Sprintf(bind, port))
	if err != nil {
		_ = udp.Close()
		return turn.PacketConnConfig{}, turn.ListenerConfig{}, fmt.Errorf("TURN IPv%d TCP 监听失败: %w", family, err)
	}
	return turn.PacketConnConfig{
		PacketConn:            udp,
		RelayAddressGenerator: relay,
	}, turn.ListenerConfig{
		Listener:              tcp,
		RelayAddressGenerator: relay,
	}, nil
}

func closeClosers(closers []io.Closer) {
	for _, c := range closers {
		_ = c.Close()
	}
}

// EnsureStarted 在 TURN 未启用时重试初始化一次：启动时 TURN_PUBLIC_IP 解析失败
// 不再永久禁用，健康检查/下发 ICE 配置时调用，DNS 恢复后即启用，不用重启服务端。
// 串行执行防并发重复绑定；不加定时器不加缓存，失败就等下一次请求再试。
// TURN_ENABLED=false、RTC_ENABLED=false（main 传入 Enabled=false）或 TURN_PUBLIC_IP 为空是用户明确关闭，不重试。
func (s *Server) EnsureStarted() {
	if s == nil {
		return
	}
	s.initMu.Lock()
	defer s.initMu.Unlock()
	s.stateMu.RLock()
	retry := !s.closed && s.srv == nil && s.cfg.Enabled && strings.TrimSpace(s.cfg.PublicIP) != ""
	cfg := s.cfg
	s.stateMu.RUnlock()
	if !retry {
		return
	}
	fresh, err := newWithResolveAttempts(cfg, 1)
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.closed {
		if fresh != nil {
			_ = fresh.Close()
		}
		return
	}
	if err != nil {
		s.initErr = err.Error()
		return
	}
	if !fresh.Enabled() {
		s.initErr = fresh.InitError()
		return
	}
	s.srv, s.publicHost, s.port = fresh.srv, fresh.publicHost, fresh.port
	s.secret, s.realm, s.credTTL = fresh.secret, fresh.realm, fresh.credTTL
	s.families, s.generators = fresh.families, fresh.generators
	s.minPort, s.maxPort = fresh.minPort, fresh.maxPort
	s.initErr = ""
	log.Printf("[TURN] 重试初始化成功，TURN 已启用")
}

// InitError 返回阻止 TURN 启用的原因（目前主要是 DNS 解析失败）。
// 非空时 TURN 未运行，但服务端其他功能正常。
func (s *Server) InitError() string {
	if s == nil {
		return ""
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.initErr
}

// Enabled 表示 TURN 是否真正在运行。
func (s *Server) Enabled() bool {
	if s == nil {
		return false
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.srv != nil
}

// ICEConfig 返回可直接交给 RTCPeerConnection 的 iceServers。
// 使用 TURN REST 临时凭据：有效期短、可轮换，不把长期密码写进前端。
func (s *Server) ICEConfig() ([]ICEServer, error) {
	if s == nil {
		return nil, nil
	}
	s.stateMu.RLock()
	enabled, secret, credTTL := s.srv != nil, s.secret, s.credTTL
	publicHost, port := s.publicHost, s.port
	s.stateMu.RUnlock()
	if !enabled {
		return nil, nil
	}
	username, password, err := turn.GenerateLongTermCredentials(secret, credTTL)
	if err != nil {
		return nil, err
	}
	host := net.JoinHostPort(publicHost, strconv.Itoa(port))
	return []ICEServer{{
		URLs: []string{
			"turn:" + host + "?transport=udp",
			"turn:" + host + "?transport=tcp",
		},
		Username:   username,
		Credential: password,
	}}, nil
}

// CheckResult 是一次 TURN 自检的结果。
type CheckResult struct {
	Family string `json:"family"`
	Relay  string `json:"relay"`
}

// SelfCheck 用下发给前端的同一套临时凭据，向本机 TURN 申请一次 relay。
// 这能验证：监听已建立、REST 凭据可认证、relay 端口可分配。
// 注意：容器内无法验证公网端口映射/防火墙，外部可达性仍需从外网探测。
func (s *Server) SelfCheck(ctx context.Context) ([]CheckResult, error) {
	if !s.Enabled() {
		return nil, errors.New("TURN 未启用")
	}
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	s.stateMu.RLock()
	families := append([]int(nil), s.families...)
	generators := append([]*relayGenerator(nil), s.generators...)
	publicHost, port, realm := s.publicHost, s.port, s.realm
	s.stateMu.RUnlock()
	// 自检前强制重解析 TURN_PUBLIC_IP 域名（绕过 relayGenerator 的 1 分钟缓存）：
	// DDNS 换 IP 后健康检查日志要显示当前 relay 地址，不能停在启动自检的旧 IP。
	// DNS 失败时 generator 保留旧地址，自检照常进行。
	for _, g := range generators {
		_, _ = g.currentForce(true)
	}
	ice, err := s.ICEConfig()
	if err != nil {
		return nil, fmt.Errorf("生成 TURN 临时凭据失败: %w", err)
	}
	if len(ice) == 0 || ice[0].Username == "" || ice[0].Credential == "" {
		return nil, errors.New("TURN 凭据为空")
	}

	var results []CheckResult
	var errs []error
	for _, family := range families {
		res, err := s.checkFamily(ctx, family, ice[0], publicHost, port, realm)
		if err != nil {
			errs = append(errs, fmt.Errorf("IPv%d: %w", family, err))
			continue
		}
		results = append(results, res)
	}
	checkErr := errors.Join(errs...)
	s.healthMu.Lock()
	s.lastChecks = append([]CheckResult(nil), results...)
	if checkErr != nil {
		s.lastCheckErr = checkErr.Error()
	} else {
		s.lastCheckErr = ""
	}
	s.lastCheckAt = time.Now()
	s.healthMu.Unlock()
	if len(results) == 0 {
		return nil, checkErr
	}
	return results, checkErr
}

// LastCheck 返回最近一次自检的结果快照（启动时与每次 /api/rtc/health 现检都会更新）。
func (s *Server) LastCheck() ([]CheckResult, string, time.Time) {
	if s == nil {
		return nil, "TURN 未初始化", time.Time{}
	}
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	return append([]CheckResult(nil), s.lastChecks...), s.lastCheckErr, s.lastCheckAt
}

// RelayPorts 返回配置的 relay 端口范围。
func (s *Server) RelayPorts() (int, int) {
	if s == nil {
		return 0, 0
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.minPort, s.maxPort
}

func (s *Server) checkFamily(ctx context.Context, family int, ice ICEServer, publicHost string, port int, realm string) (CheckResult, error) {
	if family == 6 {
		// pion turn 客户端写死 udp4 解析，无法做 IPv6 自检；监听已建立即视为可用
		ip, err := resolveFamily(publicHost, 6)
		if err != nil {
			return CheckResult{}, err
		}
		return CheckResult{Family: "IPv6", Relay: net.JoinHostPort(ip.String(), strconv.Itoa(port))}, nil
	}
	if err := ctx.Err(); err != nil {
		return CheckResult{}, err
	}
	host := "127.0.0.1"
	network := "udp4"
	if family == 6 {
		host = "::1"
		network = "udp6"
	}
	bindHost := host
	if family == 6 {
		if ip, err := resolveFamily(publicHost, 6); err == nil {
			bindHost = ip.String()
		}
	}
	conn, err := net.ListenPacket(network, net.JoinHostPort(bindHost, "0"))
	if err != nil {
		return CheckResult{}, fmt.Errorf("创建本机 UDP socket 失败: %w", err)
	}
	defer conn.Close()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if family == 6 {
		// pion turn 客户端不接受 [::1] 形式，用公网 IPv6 地址自检
		if ip, err := resolveFamily(publicHost, 6); err == nil {
			addr = net.JoinHostPort(ip.String(), strconv.Itoa(port))
		}
	}
	loggerFactory := logging.NewDefaultLoggerFactory()
	loggerFactory.DefaultLogLevel = logging.LogLevelError
	client, err := turn.NewClient(&turn.ClientConfig{
		STUNServerAddr: addr,
		TURNServerAddr: addr,
		Conn:           conn,
		Username:       ice.Username,
		Password:       ice.Credential,
		Realm:          realm,
		RTO:            500 * time.Millisecond,
		LoggerFactory:  loggerFactory,
	})
	if err != nil {
		return CheckResult{}, fmt.Errorf("创建 TURN 客户端失败: %w", err)
	}
	defer client.Close()
	if err := client.Listen(); err != nil {
		return CheckResult{}, fmt.Errorf("启动 TURN 客户端失败: %w", err)
	}
	relay, err := client.Allocate()
	if err != nil {
		return CheckResult{}, fmt.Errorf("申请 relay 失败（检查 UDP/TCP %d 与 relay 端口 %d-%d）: %w", port, s.minPort, s.maxPort, err)
	}
	defer relay.Close()
	relayAddr := ""
	if relay.LocalAddr() != nil {
		relayAddr = relay.LocalAddr().String()
	}
	if relayAddr == "" {
		return CheckResult{}, errors.New("relay 地址为空")
	}
	return CheckResult{Family: fmt.Sprintf("IPv%d", family), Relay: relayAddr}, nil
}

// Close 停止 TURN 并释放 relay 端口。
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	s.stateMu.Lock()
	s.closed = true
	srv := s.srv
	s.srv = nil
	s.stateMu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Close()
}

func normalizeHost(raw string) string {
	host := strings.TrimSpace(raw)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return host
}

// resolvePublicWithRetry 在容器刚启动、Docker 内置 DNS 尚未就绪时做短暂退避重试。
// 每次 resolvePublic 自己带 5s 超时；这里总等待时间可控，避免启动被长时间挂住。
// resolvePublicFn 可替换，测试用它模拟启动时 DNS 失败、之后恢复。
var resolvePublicFn = resolvePublic

func resolvePublicWithRetry(raw string, attempts int) (publicAddress, error) {
	if attempts < 1 {
		attempts = 1
	}
	var last error
	for i := 0; i < attempts; i++ {
		addr, err := resolvePublicFn(raw)
		if err == nil {
			return addr, nil
		}
		last = err
		if i+1 < attempts {
			time.Sleep(time.Duration(i+1) * time.Second)
		}
	}
	return publicAddress{}, last
}

// resolvePublic 解析 TURN_PUBLIC_IP：IPv4/IPv6 字面量或域名。
// 域名可能同时返回 A 和 AAAA；调用方会按可用协议族分别启动监听。
func resolvePublic(raw string) (publicAddress, error) {
	host := normalizeHost(raw)
	if host == "" {
		return publicAddress{}, fmt.Errorf("TURN_PUBLIC_IP 为空")
	}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return publicAddress{host: v4.String(), v4: v4}, nil
		}
		return publicAddress{host: ip.String(), v6: ip}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return publicAddress{}, fmt.Errorf("解析 TURN_PUBLIC_IP 域名 %q 失败: %w", raw, err)
	}
	out := publicAddress{host: host}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			if out.v4 == nil {
				out.v4 = v4
			}
			continue
		}
		if out.v6 == nil {
			out.v6 = ip
		}
	}
	if out.v4 == nil && out.v6 == nil {
		return publicAddress{}, fmt.Errorf("TURN_PUBLIC_IP 域名 %q 没有 A/AAAA 记录", raw)
	}
	return out, nil
}

// resolveFamily 在运行中重新解析某一协议族；DNS 抖动时由 relayGenerator 保留旧地址。
func resolveFamily(raw string, family int) (net.IP, error) {
	host := normalizeHost(raw)
	if host == "" {
		return nil, fmt.Errorf("TURN_PUBLIC_IP 为空")
	}
	if ip := net.ParseIP(host); ip != nil {
		if family == 4 {
			if v4 := ip.To4(); v4 != nil {
				return v4, nil
			}
			return nil, fmt.Errorf("TURN_PUBLIC_IP 不是 IPv4: %q", raw)
		}
		if ip.To4() != nil {
			return nil, fmt.Errorf("TURN_PUBLIC_IP 不是 IPv6: %q", raw)
		}
		return ip, nil
	}

	network := "ip4"
	if family == 6 {
		network = "ip6"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, network, host)
	if err != nil {
		return nil, fmt.Errorf("解析 TURN_PUBLIC_IP 域名 %q 的 IPv%d 地址失败: %w", raw, family, err)
	}
	for _, ip := range ips {
		if family == 4 {
			if v4 := ip.To4(); v4 != nil {
				return v4, nil
			}
		} else if ip.To4() == nil {
			return ip, nil
		}
	}
	return nil, fmt.Errorf("TURN_PUBLIC_IP 域名 %q 没有 IPv%d 地址", raw, family)
}

// relayGenerator 在每次需要分配 relay 时检查域名解析结果。
// 缓存 1 分钟，避免每个 ICE allocation 都打 DNS；解析失败时保留上一次成功的地址，
// 不让一次 DNS 抖动把正在工作的 TURN 直接打挂。
type relayGenerator struct {
	host        string
	family      int
	bindAddress string
	minPort     int
	maxPort     int
	ttl         time.Duration
	resolve     func(string, int) (net.IP, error)

	mu          sync.Mutex
	generator   *turn.RelayAddressGeneratorPortRange
	lastAttempt time.Time
}

func newRelayGenerator(host string, ip net.IP, family, minPort, maxPort int) *relayGenerator {
	bindAddress := "0.0.0.0"
	if family == 6 {
		bindAddress = "[::]"
	}
	return &relayGenerator{
		host:        host,
		family:      family,
		bindAddress: bindAddress,
		minPort:     minPort,
		maxPort:     maxPort,
		ttl:         time.Minute,
		resolve:     resolveFamily,
		generator: &turn.RelayAddressGeneratorPortRange{
			RelayAddress: ip,
			Address:      bindAddress,
			MinPort:      uint16(minPort),
			MaxPort:      uint16(maxPort),
			MaxRetries:   32,
		},
		lastAttempt: time.Now(),
	}
}

func (g *relayGenerator) current() (*turn.RelayAddressGeneratorPortRange, error) {
	return g.currentForce(false)
}

// currentForce 同 current；force=true 时绕过 TTL 缓存立即重解析域名（自检用）。
func (g *relayGenerator) currentForce(force bool) (*turn.RelayAddressGeneratorPortRange, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !force && g.generator != nil && time.Since(g.lastAttempt) < g.ttl {
		if err := g.generator.Validate(); err != nil {
			return nil, err
		}
		return g.generator, nil
	}
	// 先记下尝试时间：DNS 失败时下个 allocation 不会立刻再阻塞一次，
	// 而是继续用上一次成功的地址，等 TTL 后再试。
	g.lastAttempt = time.Now()
	ip, err := g.resolve(g.host, g.family)
	if err != nil {
		if g.generator != nil {
			return g.generator, nil
		}
		return nil, err
	}
	if g.generator == nil || !g.generator.RelayAddress.Equal(ip) {
		g.generator = &turn.RelayAddressGeneratorPortRange{
			RelayAddress: ip,
			Address:      g.bindAddress,
			MinPort:      uint16(g.minPort),
			MaxPort:      uint16(g.maxPort),
			MaxRetries:   32,
		}
		log.Printf("[TURN] IPv%d 公网地址更新: %s -> %s", g.family, g.host, ip)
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
