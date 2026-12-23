package store

import "encoding/json"

// WatchdogKeys 客户端看门狗开关键（与客户端 Watchdogs.KEYS 一致）。
// 服务端下载停滞看门狗不在内：它在服务端进程里、与具体设备无关，
// 不随设备开关下发，关掉只会让停滞下载挂死，无控制价值。
// 收帧/握手/音频输出为常开功能、无开关：存量库中 frame/handshake/audio
// 关值不在已知键内，解析/下发时忽略，客户端强制开启。
var WatchdogKeys = []string{"keepAlive", "accessibility", "usbDebug", "screenAuto", "silentInstall", "adbGrant"}

// WatchdogDefault 各键默认值：只有 adbGrant（上线自动一键授权整链）
// 默认关，涉及批量授权须管理员显式开启；实时画面手动一键授权不受
// 开关控制，root 已授权时走 root 静默。其余默认开。
func WatchdogDefault(key string) bool { return key != "adbGrant" }

// 稀疏语义：库中 JSON 只存「已知」键子集——设备上报过或管理员改过的键。
// 缺键 = 未设置（客户端本地默认全开，但服务端不物化）：部分键上报不得把
// 未上报键写成默认值落库，管理员改一键不得顺带改未触碰键（设备本地
// 可能已改、只是还没上报确认）。空串 = 全部未设置。网页展示时缺键按
// 各键默认值显示（adbGrant 缺键=关，其余缺键=开），不回写库。

// DefaultWatchdogs 客户端各键默认值（仅作默认参照，不用于补齐落库）。
func DefaultWatchdogs() map[string]bool {
	out := make(map[string]bool, len(WatchdogKeys))
	for _, k := range WatchdogKeys {
		out[k] = WatchdogDefault(k)
	}
	return out
}

// ParseWatchdogs 解析库中 JSON 期望值，只保留已知键子集；
// 空串/损坏返回空 map（全部未设置）。
func ParseWatchdogs(s string) map[string]bool {
	out := make(map[string]bool)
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

// MergeWatchdogs 在 base 上叠加 patch（只认已知键），返回稀疏子集：
// base/patch 都没有的键不出现，不按默认开补齐。
func MergeWatchdogs(base, patch map[string]bool) map[string]bool {
	out := make(map[string]bool)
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

// EncodeWatchdogs 稀疏子集编码为库中 JSON（键序由 encoding/json 定序）；
// 无已知键返回空串，保留「全部未设置」语义，不写 "{}"。
func EncodeWatchdogs(m map[string]bool) string {
	sub := MergeWatchdogs(m, nil)
	if len(sub) == 0 {
		return ""
	}
	b, err := json.Marshal(sub)
	if err != nil {
		return ""
	}
	return string(b)
}

// WatchdogsEqual 两组开关稀疏逐键一致：缺键与显式值不等（未设置≠已确认）。
func WatchdogsEqual(a, b map[string]bool) bool {
	ma, mb := MergeWatchdogs(a, nil), MergeWatchdogs(b, nil)
	if len(ma) != len(mb) {
		return false
	}
	for k, v := range ma {
		if mb[k] != v {
			return false
		}
	}
	return true
}

// WatchdogsConfirmed 期望值是否已被上报确认：desired 每个键都出现在
// reported 且值一致。reported 多出的键（设备实际状态）不影响确认；
// desired 有键未上报则未确认，Pending 不得清除。
func WatchdogsConfirmed(desired, reported map[string]bool) bool {
	for _, k := range WatchdogKeys {
		want, ok := desired[k]
		if !ok {
			continue
		}
		if got, ok := reported[k]; !ok || got != want {
			return false
		}
	}
	return true
}
