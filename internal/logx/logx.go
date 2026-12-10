// Package logx 给服务端日志加一个等级开关。
//
// 默认 info：只输出启动、握手、推送、错误这类关键事件；
// LOG_LEVEL=debug（或 -log-level=debug）才输出每个请求的访问日志、握手细节、状态入库这类高频日志，
// 避免请求日志把 docker logs 刷满、占用内存、量大会拖慢服务。
package logx

import (
	"log"
	"strings"
	"sync/atomic"
)

// Level 日志等级，数值越大越严重。
type Level int32

const (
	Debug Level = iota
	Info
	Warn
	Error
)

var cur atomic.Int32

// Parse 解析等级名（大小写不敏感），无法识别时按 info 处理。
func Parse(s string) Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug", "trace", "all":
		return Debug
	case "", "info":
		return Info
	case "warn", "warning":
		return Warn
	case "error", "fatal":
		return Error
	}
	return Info
}

// Name 返回等级名，用于启动时打印。
func Name(l Level) string {
	switch l {
	case Debug:
		return "debug"
	case Warn:
		return "warn"
	case Error:
		return "error"
	default:
		return "info"
	}
}

// SetLevel 设置当前等级（进程启动时调用一次）。
func SetLevel(l Level) { cur.Store(int32(l)) }

// Get 返回当前等级。
func Get() Level { return Level(cur.Load()) }

// Enabled 判断某等级是否会被输出。
func Enabled(l Level) bool { return l >= Get() }

// Debugf 输出调试日志，仅 LOG_LEVEL=debug 时可见。
func Debugf(format string, a ...any) {
	if Enabled(Debug) {
		log.Printf("[调试] "+format, a...)
	}
}

// Infof 输出常规日志。
func Infof(format string, a ...any) {
	if Enabled(Info) {
		log.Printf(format, a...)
	}
}

// Warnf 输出警告日志。
func Warnf(format string, a ...any) {
	if Enabled(Warn) {
		log.Printf("[警告] "+format, a...)
	}
}

// Errorf 输出错误日志。
func Errorf(format string, a ...any) {
	if Enabled(Error) {
		log.Printf("[错误] "+format, a...)
	}
}
