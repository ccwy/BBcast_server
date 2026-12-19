package hub

import (
	"testing"
	"time"
)

func newTestBrowser() *Browser {
	// OfferVideo / claimVideo 不触碰连接，可脱离真实 WebSocket 测试状态机
	return NewBrowser("t", "d", nil)
}

var (
	testDelta = []byte{1, 0, 0x41}
	testKey   = []byte{1, 1, 0x65}
)

// 新观察者没有任何参考帧：delta 必须被丢弃，直到关键帧到达才恢复。
func TestOfferVideoWaitsForKeyFrame(t *testing.T) {
	b := newTestBrowser()
	if got := b.OfferVideo(testDelta, false); got != VideoDropped {
		t.Fatalf("新连接首个 delta 应被丢弃，实际 %v", got)
	}
	if got := b.OfferVideo(testKey, true); got != VideoQueued {
		t.Fatalf("关键帧应入队，实际 %v", got)
	}
	if got := b.OfferVideo(testDelta, false); got != VideoQueued {
		t.Fatalf("关键帧之后的 delta 应入队，实际 %v", got)
	}
}

// 积压超过上限：进入重同步（只放行关键帧），而不是继续堆积延迟。
func TestOfferVideoResyncOnBacklog(t *testing.T) {
	b := newTestBrowser()
	b.OfferVideo(testKey, true) // 解除初始等待
	for i := 0; i < maxQueuedVideo-1; i++ {
		if got := b.OfferVideo(testDelta, false); got != VideoQueued {
			t.Fatalf("第 %d 个 delta 应入队，实际 %v", i+1, got)
		}
	}
	if got := b.OfferVideo(testDelta, false); got != VideoResync {
		t.Fatalf("积压达到上限应触发重同步，实际 %v", got)
	}
	if !b.resyncPending.Load() {
		t.Fatal("重同步应置位 resyncPending，让写协程优先通知浏览器")
	}
	if got := b.OfferVideo(testDelta, false); got != VideoDropped {
		t.Fatalf("重同步中的 delta 应被丢弃，实际 %v", got)
	}
	if got := b.OfferVideo(testKey, true); got != VideoQueued {
		t.Fatalf("关键帧应能打断重同步，实际 %v", got)
	}
}

// 重同步结束后，队列里残留的旧 delta（epoch 过期）必须作废，不能再发给浏览器。
func TestClaimVideoDropsStaleDeltas(t *testing.T) {
	b := newTestBrowser()
	b.OfferVideo(testKey, true) // epoch 自增并解除等待
	if first := <-b.send; !b.claimVideo(first) {
		t.Fatal("首个关键帧应有效")
	}
	for i := 0; i < maxQueuedVideo; i++ {
		b.OfferVideo(testDelta, false)
	}
	if got := b.OfferVideo(testDelta, false); got != VideoResync {
		t.Fatalf("应触发重同步，实际 %v", got)
	}
	if got := b.OfferVideo(testKey, true); got != VideoQueued {
		t.Fatalf("关键帧应能结束重同步，实际 %v", got)
	}

	for {
		msg := <-b.send
		if msg.key {
			if !b.claimVideo(msg) {
				t.Fatal("关键帧应始终有效")
			}
			break
		}
		if b.claimVideo(msg) {
			t.Fatal("重同步前的旧 delta 应全部被判为过期并丢弃")
		}
	}
}

// 久等不到关键帧也不放行断链 delta（此前 3 秒安全阀放行，
// 解码器连错进终态，冻结恢复卡丢帧只能手动刷新）；
// 重同步等待置 urgent，服务端据此周期催设备出 IDR。
func TestOfferVideoNeverReleasesBrokenDelta(t *testing.T) {
	b := newTestBrowser()
	b.OfferVideo(testKey, true)
	for i := 0; i < maxQueuedVideo-1; i++ {
		b.OfferVideo(testDelta, false)
	}
	if got := b.OfferVideo(testDelta, false); got != VideoResync {
		t.Fatalf("积压应触发重同步，实际 %v", got)
	}
	if !b.awaitingUrgent {
		t.Fatal("重同步等待应置 awaitingUrgent 供服务端周期催帧")
	}
	b.awaitingSince = b.awaitingSince.Add(-time.Hour)
	if got := b.OfferVideo(testDelta, false); got != VideoDropped {
		t.Fatalf("久等后断链 delta 仍应丢弃，实际 %v", got)
	}
	if got := b.OfferVideo(testKey, true); got != VideoQueued {
		t.Fatalf("关键帧应恢复，实际 %v", got)
	}
	if b.awaitingUrgent {
		t.Fatal("关键帧到达后应清 awaitingUrgent")
	}
}
