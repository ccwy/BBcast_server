package config

import (
	"flag"
	"os"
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
	// LogLevel 日志等级：debug 输出全部（含每个请求的访问日志），info 只输出关键事件，warn/error 更少
	LogLevel string
}

func Parse() *Config {
	c := &Config{}
	flag.StringVar(&c.DataDir, "data", "./data", "数据目录")
	flag.StringVar(&c.Addr, "addr", ":23676",
		"统一监听地址：网页控制台与设备 Agent 复用同一端口。默认 :23676 为双栈(同时监听 IPv4/IPv6)；仅 IPv4 用 0.0.0.0:23676，仅 IPv6 用 [::]:23676")
	flag.BoolVar(&c.TLS, "tls", true,
		"在 -addr 端口启用 TLS（使用 data 目录里的 server.crt/server.key）。关闭则为明文，适合放在反向代理/沙箱预览后面")
	flag.StringVar(&c.AdminUser, "admin-user", "admin", "管理员用户名")
	flag.StringVar(&c.AdminPass, "admin-pass", "", "管理员密码（空则首次随机生成并打印一次）")
	flag.StringVar(&c.WebAssets, "webassets", "webassets", "web 静态资源目录")
	// 日志等级：环境变量 LOG_LEVEL 或 -log-level 覆盖，默认 info（不打印每个请求）
	level := os.Getenv("LOG_LEVEL")
	if level == "" {
		level = "info"
	}
	flag.StringVar(&c.LogLevel, "log-level", level, "日志等级：debug（输出全部，含访问日志）/ info / warn / error")
	flag.Parse()
	return c
}
