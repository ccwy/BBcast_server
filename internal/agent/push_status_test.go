package agent

import (
	"testing"

	"bbcast/server/internal/store"
)

// 客户端实际回报的状态必须全部在白名单内：WAITING 曾被漏掉，
// 设备下载完排队等安装时服务端静默丢弃，网页一直停在「已下载」。
func TestValidPushStatusCoversClientReports(t *testing.T) {
	for _, status := range []string{
		store.PushDownloading, store.PushDownloaded, store.PushWaiting,
		store.PushInstalling, store.PushInstalled, store.PushFailed,
	} {
		if !validPushStatus(status) {
			t.Fatalf("客户端回报状态 %q 不在白名单，服务端会静默丢弃", status)
		}
	}
	for _, status := range []string{store.PushPending, store.PushQueued, store.PushUploaded, "", "BOGUS"} {
		if validPushStatus(status) {
			t.Fatalf("服务端状态/非法状态 %q 不应允许设备回写", status)
		}
	}
}
