package store

import "encoding/json"

// WatchdogKeys 客户端 5 个看门狗的开关键（与客户端 Watchdogs.KEYS 一致）。
// 服务端下载停滞看门狗不在内：它在服务端进程里、与具体设备无关，
// 不随设备开关下发，关掉只会让停滞下载挂死，无控制价值。
var WatchdogKeys = []string{"keepAlive", "frame", "handshake", "audio", "accessibility"}

// DefaultWatchdogs 客户端默认全部开启。
func DefaultWatchdogs() map[string]bool {
	out := make(map[string]bool, len(WatchdogKeys))
	for _, k := range WatchdogKeys {
		out[k] = true
	}
	return out
}

// ParseWatchdogs 解析库中 JSON 期望值：空串/损坏返回默认全开（调用方据
// 原始字符串是否为空区分「从未上报/设置」与「已确认全开」）。
func ParseWatchdogs(s string) map[string]bool {
	out := DefaultWatchdogs()
	if s == "" {
		return out
	}
	var m map[string]bool
	if json.Unmarshal([]byte(s), &m) != nil {
		return out
	}
	for _, k := range WatchdogKeys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

// MergeWatchdogs 在 base 上叠加 patch（只认已知键），返回完整 5 键 map。
func MergeWatchdogs(base, patch map[string]bool) map[string]bool {
	out := DefaultWatchdogs()
	for _, k := range WatchdogKeys {
		if v, ok := base[k]; ok {
			out[k] = v
		}
		if v, ok := patch[k]; ok {
			out[k] = v
		}
	}
	return out
}

// EncodeWatchdogs 完整 5 键 map 编码为库中 JSON（键序由 encoding/json 定序）。
func EncodeWatchdogs(m map[string]bool) string {
	b, err := json.Marshal(MergeWatchdogs(m, nil))
	if err != nil {
		return ""
	}
	return string(b)
}

// WatchdogsEqual 两组开关是否逐键一致（缺键按默认开比）。
func WatchdogsEqual(a, b map[string]bool) bool {
	ma, mb := MergeWatchdogs(a, nil), MergeWatchdogs(b, nil)
	for _, k := range WatchdogKeys {
		if ma[k] != mb[k] {
			return false
		}
	}
	return true
}
