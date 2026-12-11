// Package version 保存构建时注入的服务端版本号。
// Docker 构建通过 -ldflags "-X bbcast/server/internal/version.Version=..." 写入；
// 本地普通 go build 未注入时显示 dev，便于区分开发版和发布版。
package version

var Version = "dev"

func String() string {
	if Version == "" {
		return "dev"
	}
	return Version
}
