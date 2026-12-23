package store

import "testing"

// 稀疏语义：缺键=未设置，任何一步都不得把未触碰键物化为默认开。
func TestWatchdogsSparse(t *testing.T) {
	if got := ParseWatchdogs(""); len(got) != 0 {
		t.Fatalf("空串应为全部未设置，实际 %v", got)
	}
	if got := ParseWatchdogs("{损坏"); len(got) != 0 {
		t.Fatalf("损坏 JSON 应为全部未设置，实际 %v", got)
	}
	if got := ParseWatchdogs(`{"keepAlive":false,"nope":true}`); len(got) != 1 || got["keepAlive"] {
		t.Fatalf("部分键解析应只保留已知键，实际 %v", got)
	}
	// 管理员对未上报设备改一键：其余键仍未设置
	merged := MergeWatchdogs(ParseWatchdogs(""), map[string]bool{"accessibility": false})
	if len(merged) != 1 || merged["accessibility"] {
		t.Fatalf("单键合并物化了未触碰键: %v", merged)
	}
	if enc := EncodeWatchdogs(merged); enc != `{"accessibility":false}` {
		t.Fatalf("部分键编码不对: %s", enc)
	}
	if enc := EncodeWatchdogs(nil); enc != "" {
		t.Fatalf("无已知键应编码为空串，实际 %q", enc)
	}
	if enc := EncodeWatchdogs(map[string]bool{"nope": true}); enc != "" {
		t.Fatalf("只有未知键应编码为空串，实际 %q", enc)
	}
	// 存量常开项关值忽略：frame/handshake/audio 不解析、不下发
	if got := ParseWatchdogs(`{"frame":false,"handshake":false,"audio":false,"keepAlive":true}`); len(got) != 1 || !got["keepAlive"] {
		t.Fatalf("存量常开项关值应忽略，实际 %v", got)
	}
	// 缺键与已确认开不等
	if WatchdogsEqual(map[string]bool{"accessibility": true}, nil) {
		t.Fatal("缺键不应等于 true")
	}
	if !WatchdogsEqual(map[string]bool{"accessibility": false}, map[string]bool{"accessibility": false}) {
		t.Fatal("同子集应相等")
	}
}

// Pending 确认条件：期望键全部上报且一致才确认，多报不影响，缺报不确认。
func TestWatchdogsConfirmed(t *testing.T) {
	desired := map[string]bool{"keepAlive": false}
	if !WatchdogsConfirmed(desired, map[string]bool{"keepAlive": false, "accessibility": true}) {
		t.Fatal("期望键已确认、多报键不应阻止清除 Pending")
	}
	if WatchdogsConfirmed(desired, map[string]bool{"accessibility": true}) {
		t.Fatal("期望键未上报不应确认")
	}
	if WatchdogsConfirmed(desired, map[string]bool{"keepAlive": true}) {
		t.Fatal("上报旧值不应确认")
	}
	if !WatchdogsConfirmed(nil, map[string]bool{"accessibility": false}) {
		t.Fatal("无期望键应视为已确认")
	}
}
