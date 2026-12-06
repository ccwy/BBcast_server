package config

import "flag"

type Config struct {
	DataDir   string
	HTTPAddr  string
	HTTPSAddr string
	AdminUser string
	AdminPass string
	WebAssets string
}

func Parse() *Config {
	c := &Config{}
	flag.StringVar(&c.DataDir, "data", "./data", "数据目录")
	flag.StringVar(&c.HTTPAddr, "http", "127.0.0.1:8080", "明文监听地址（空串=关闭）")
	flag.StringVar(&c.HTTPSAddr, "https", "0.0.0.0:8443", "TLS 监听地址（空串=关闭）")
	flag.StringVar(&c.AdminUser, "admin-user", "admin", "管理员用户名")
	flag.StringVar(&c.AdminPass, "admin-pass", "", "管理员密码（空则首次启动随机生成并打印一次）")
	flag.StringVar(&c.WebAssets, "webassets", "webassets", "web 静态资源目录")
	flag.Parse()
	return c
}
