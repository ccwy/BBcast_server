package httpserver

import (
	"testing"
	"time"

	"bbcast/server/internal/store"
)

func TestArtifactSpillDecision(t *testing.T) {
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.Local)
	mk := func(dev, status string, created, updated time.Time) store.PushRecord {
		return store.PushRecord{DeviceID: dev, Status: status, CreatedAt: created, UpdatedAt: updated}
	}
	// 全部成功：立即落
	if imm, at := artifactSpillDecision([]store.PushRecord{
		mk("a", store.PushInstalled, now.Add(-time.Hour), now),
		mk("b", store.PushInstalled, now.Add(-time.Hour), now),
	}, now); !imm || !at.IsZero() {
		t.Fatalf("全部成功应立即落 imm=%v at=%v", imm, at)
	}
	// 任一未终态（未点安装）：保留到状态更新+10分钟超时落盘
	if imm, at := artifactSpillDecision([]store.PushRecord{
		mk("a", store.PushFailed, now.Add(-time.Hour), now),
		mk("b", store.PushInstalling, now.Add(-time.Hour), now),
	}, now); imm || !at.Equal(now.Add(pushWaitRetain)) {
		t.Fatalf("有未终态应定时落 imm=%v at=%v want=%v", imm, at, now.Add(pushWaitRetain))
	}
	// 未终态超时已过（一直没点安装）：立即落盘清内存
	if imm, _ := artifactSpillDecision([]store.PushRecord{
		mk("b", store.PushWaiting, now.Add(-time.Hour), now.Add(-11*time.Minute)),
	}, now); !imm {
		t.Fatal("未终态超时应立即落")
	}
	// 全部终态、一台失败：保留到失败+10分钟
	failAt := now.Add(-3 * time.Minute)
	if imm, at := artifactSpillDecision([]store.PushRecord{
		mk("a", store.PushFailed, now.Add(-time.Hour), failAt),
		mk("b", store.PushInstalled, now.Add(-time.Hour), now),
	}, now); imm || !at.Equal(failAt.Add(pushFailRetain)) {
		t.Fatalf("失败应定时落 imm=%v at=%v want=%v", imm, at, failAt.Add(pushFailRetain))
	}
	// 失败窗口已过：立即落
	if imm, _ := artifactSpillDecision([]store.PushRecord{
		mk("a", store.PushFailed, now.Add(-time.Hour), now.Add(-11*time.Minute)),
	}, now); !imm {
		t.Fatal("失败窗口已过应立即落")
	}
	// 同设备旧失败被重试成功取代：立即落
	if imm, _ := artifactSpillDecision([]store.PushRecord{
		mk("a", store.PushFailed, now.Add(-time.Hour), now.Add(-5*time.Minute)),
		mk("a", store.PushInstalled, now.Add(-4*time.Minute), now),
	}, now); !imm {
		t.Fatal("重试成功取代旧失败应立即落")
	}
	// 取消：立即落
	if imm, _ := artifactSpillDecision([]store.PushRecord{
		mk("a", store.PushCanceled, now.Add(-time.Hour), now),
	}, now); !imm {
		t.Fatal("取消应立即落")
	}
}
