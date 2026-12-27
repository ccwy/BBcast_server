package config

import (
	"flag"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config 服务端配置。网页控制台与设备 Agent 复用同一个监听端口（-addr），
// 通过在同一个端口上提供 HTTP(S)/WS(S) 来实现“登录端口 = 客户端链接端口”。
type Config struct {
	DataDir   string
	Addr      string
	TLS       bool
	AdminUser string
	AdminPass string
	WebAssets string
	// CertDir 证书目录：只放 server.crt（或 .cer）+ server.key，默认 <data>/certs，
	// 与数据库/媒体/制品分开，避免证书和运行数据混在一起。
	CertDir string
	// ClientAPKDir 客户端升级包目录：放要推给设备的 BB Cast APK，默认 <data>/client-apk
	ClientAPKDir string
	// ClientAPKURL 预置的客户端 APK 下载地址（普通直链或 GitHub Releases latest 页面），
	// 网页“客户端升级”卡片默认填入这个地址，也可以在页面里临时改。
	ClientAPKURL string
	// SoftwareDir 服务端下载软件目录：安装页下载的 APK 原始文件，默认 <data>/software
	SoftwareDir string
	// DownloadsDir 服务端文件目录：下载文件页保存的原始文件/文件夹，默认 <data>/downloads
	DownloadsDir string
	// DiagLogLines 诊断日志保留/展示条数（默认 200，环境变量 DIAG_LOG_LINES），
	// 下发给客户端统一应用：客户端内存/落盘/本地窗口与服务端网页都遵守。
	DiagLogLines int
	// TrustedProxies 可信反向代理 IP/CIDR（逗号分隔，环境变量 TRUSTED_PROXIES）。
	// 空=自动信任回环/私网/链路本地来源（如 Docker 网关）的 X-Forwarded-For/X-Real-IP；
	// 非空=只信任配置命中的来源；none=不信任转发头、只用 RemoteAddr。
	TrustedProxies string
	// LogLevel 日志等级：debug 输出全部（含每个请求的访问日志），info 只输出关键事件，warn/error 更少
	LogLevel string
	// RTCEnabled WebRTC 全局总开关（环境变量 RTC_ENABLED，默认 true）：
	// RTC 涉及 TURN 端口占用，只能在启动环境变量里确认，不做网页/设备级开关。
	// 关闭=整个 WebRTC 管线不启用：信令拒绝、ICE 不下发、TURN 不启动不占端口，
	// 实时画面走 WS 中继；TURNEnabled 只在 RTC 开时管 TURN 中继这一层。
	RTCEnabled bool
	// TURN 内嵌中转：跨网打洞失败时的兜底。公网地址未配置时不启动，只下发 STUN。
	// TURNPublicIP 可填 IPv4、IPv6 或域名；域名同时有 A/AAAA 时会同时启动 IPv4/IPv6 监听，
	// 并把域名写进下发的 turn: URL。
	TURNEnabled  bool
	TURNPort     int
	TURNPublicIP string
	TURNRealm    string
	TURNSecret   string
	TURNCredTTL  time.Duration
	TURNMinPort  int
	TURNMaxPort  int

	// 传输管道开关：每个通道可独立启用/禁用。
	// 禁用的管道对应的路由返回 503，WebSocket 不处理该类型消息。
	PipelineSignaling bool // 信令管道（WSS JSON 控制/信令）
	PipelineMedia     bool // 媒体管道（WSS 二进制帧）
	PipelineFile      bool // 文件管道（HTTP 二进制文件传输）
	PipelineWebRTC    bool // WebRTC 管道（P2P + TURN）
}

const defaultClientAPKURL = "https://cdn.gh-proxy.com/https://github.com/ccwy/BBcast_server/releases/latest"

func Parse() *Config {
	c := &Config{}
	flag.StringVar(&c.DataDir, "data", "./data", "数据目录")
	flag.StringVar(&c.Addr, "addr", ":23676",
		"统一监听地址：网页控制台与设备 Agent 复用同一端口。默认 :23676 为双栈(同时监听 IPv4/IPv6)；仅 IPv4 用 0.0.0.0:23676，仅 IPv6 用 [::]:23676")
	flag.BoolVar(&c.TLS, "tls", true,
		"启用 TLS（使用证书目录里的 server.crt/server.key）：公网明文 HTTP 308 跳转 HTTPS，私网/回环反代回源明文放行。关闭则明文全部放行，适合放在反向代理/沙箱预览后面")
	flag.StringVar(&c.AdminUser, "admin-user", "admin", "管理员用户名")
	flag.StringVar(&c.AdminPass, "admin-pass", "", "预置管理员密码（空则首次打开 /setup 向导创建）")
	flag.StringVar(&c.WebAssets, "webassets", "webassets", "web 静态资源目录")
	flag.StringVar(&c.CertDir, "cert-dir", "", "证书目录（默认 <data>/certs）：只需 server.crt|.cer + server.key")
	flag.StringVar(&c.ClientAPKDir, "client-apk-dir", "", "客户端升级包目录（默认 <data>/client-apk），放要推给设备的 APK")
	flag.StringVar(&c.SoftwareDir, "software-dir", "", "服务端下载软件目录（默认 <data>/software），安装页下载的 APK 原始文件")
	flag.StringVar(&c.DownloadsDir, "downloads-dir", "", "服务端文件目录（默认 <data>/downloads），下载文件页保存的原始文件")
	clientAPKURL := strings.TrimSpace(os.Getenv("CLIENT_APK_URL"))
	if clientAPKURL == "" {
		clientAPKURL = defaultClientAPKURL
	}
	flag.StringVar(&c.ClientAPKURL, "client-apk-url", clientAPKURL,
		"预置的客户端 APK 下载地址（默认经加速地址2 cdn.gh-proxy.com 的项目 GitHub Releases latest）；网页客户端下载卡片默认显示")
	// 日志等级：环境变量 LOG_LEVEL 或 -log-level 覆盖，默认 info（不打印每个请求）
	level := os.Getenv("LOG_LEVEL")
	if level == "" {
		level = "info"
	}
	flag.IntVar(&c.DiagLogLines, "diag-log-lines", envInt("DIAG_LOG_LINES", 200), "诊断日志保留/展示条数（默认 200，环境变量 DIAG_LOG_LINES）")
	flag.StringVar(&c.LogLevel, "log-level", level, "日志等级：debug（输出全部，含访问日志）/ info / warn / error")
	flag.StringVar(&c.TrustedProxies, "trusted-proxies", os.Getenv("TRUSTED_PROXIES"), "可信反向代理 IP/CIDR（逗号分隔，环境变量 TRUSTED_PROXIES）；空=自动信任回环/私网来源的 X-Forwarded-For/X-Real-IP，非空=只信任配置命中的来源，none=只用 RemoteAddr")

	// TURN：默认启用监听，但只有填了公网 IP 才会真正启动并向浏览器下发 turn: 地址。
	// 服务器在 NAT/容器后时，必须显式告诉客户端“从公网看我在哪个 IP”，否则 TURN 的 relay 地址不可达。
	turnPort := envInt("TURN_PORT", 49200)
	turnTTL := envDuration("TURN_CRED_TTL", time.Hour)
	flag.BoolVar(&c.RTCEnabled, "rtc", envBool("RTC_ENABLED", true), "启用 WebRTC 全局开关（环境变量 RTC_ENABLED）；关闭则信令/ICE/TURN 全不启用、不占 TURN 端口，实时画面走 WS 中继")
	flag.BoolVar(&c.TURNEnabled, "turn", envBool("TURN_ENABLED", true), "启用内嵌 TURN 中转（需要 -turn-public-ip；仅 RTC_ENABLED 开时生效）")
	flag.IntVar(&c.TURNPort, "turn-port", turnPort, "TURN UDP/TCP 监听端口")
	flag.StringVar(&c.TURNPublicIP, "turn-public-ip", os.Getenv("TURN_PUBLIC_IP"), "TURN 公网 IPv4/IPv6 或域名（必填才会启用；域名按 A/AAAA 双栈解析）")
	flag.StringVar(&c.TURNRealm, "turn-realm", envString("TURN_REALM", "bbcast"), "TURN realm")
	flag.StringVar(&c.TURNSecret, "turn-secret", os.Getenv("TURN_SECRET"), "TURN REST 共享密钥（空则随机生成，重启后旧凭据失效）")
	flag.DurationVar(&c.TURNCredTTL, "turn-cred-ttl", turnTTL, "TURN 临时凭据有效期")
	flag.IntVar(&c.TURNMinPort, "turn-min-port", envInt("TURN_MIN_PORT", 49160), "TURN relay 最小端口")
	flag.IntVar(&c.TURNMaxPort, "turn-max-port", envInt("TURN_MAX_PORT", 49199), "TURN relay 最大端口")
	// 传输管道开关：默认全部启用，可通过命令行参数或环境变量单独关闭
	flag.BoolVar(&c.PipelineSignaling, "pipeline-signaling", envBool("PIPELINE_SIGNALING", true), "启用信令管道（WSS JSON 控制/信令）")
	flag.BoolVar(&c.PipelineMedia, "pipeline-media", envBool("PIPELINE_MEDIA", true), "启用媒体管道（WSS 二进制帧）")
	flag.BoolVar(&c.PipelineFile, "pipeline-file", envBool("PIPELINE_FILE", true), "启用文件管道（HTTP 二进制文件传输）")
	flag.BoolVar(&c.PipelineWebRTC, "pipeline-webrtc", envBool("PIPELINE_WEBRTC", true), "启用 WebRTC 管道（P2P + TURN）")
	flag.Parse()
	if c.CertDir == "" {
		c.CertDir = filepath.Join(c.DataDir, "certs")
	}
	if c.ClientAPKDir == "" {
		c.ClientAPKDir = filepath.Join(c.DataDir, "client-apk")
	}
	if c.SoftwareDir == "" {
		c.SoftwareDir = filepath.Join(c.DataDir, "software")
	}
	if c.DownloadsDir == "" {
		c.DownloadsDir = filepath.Join(c.DataDir, "downloads")
	}
	return c
}

// EffectiveRTC WebRTC 是否真正启用：全局开关 RTC_ENABLED 与 webrtc 管道开关取与。
// 任一关闭，信令/ICE/TURN 都不启用（TURN 不启动、不占端口）。
func (c *Config) EffectiveRTC() bool {
	return c != nil && c.RTCEnabled && c.PipelineWebRTC
}

func envString(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

// envBool 解析布尔环境变量：去空白、大小写不敏感（False/false /FALSE 都关）。
// 非空但无法识别（如 disabled、flase）打警告并回落默认值——旧实现静默回落，
// SPK 向导自由文本填 False 以为关了 RTC，实际 TURN 照监听占端口。
func envBool(key string, def bool) bool {
	raw := os.Getenv(key)
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	log.Printf("[配置] 环境变量 %s=%q 无法识别为布尔值（可用 true/false），按默认值 %v 处理", key, raw, def)
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}
