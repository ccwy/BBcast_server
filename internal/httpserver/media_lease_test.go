package httpserver

import (
	"errors"
	"testing"
	"time"
)

func TestMediaLeaseRestartInvalidatesTask(t *testing.T) {
	st := newMediaLeaseStore()
	taskID, token, _ := st.CreateTask("dev-1", "camera_photo")
	if _, err := st.Validate(token, "dev-1", "camera_photo"); err != nil {
		t.Fatalf("初始租约应有效: %v", err)
	}

	// 模拟服务端重启：内存表全空，旧 taskId/token 都不存在。
	restarted := newMediaLeaseStore()
	if _, err := restarted.Validate(token, "dev-1", "camera_photo"); !errors.Is(err, errTaskGone) {
		t.Fatalf("重启后旧租约应返回 task gone，实际 %v", err)
	}
	if _, _, err := restarted.Claim(taskID, "dev-1", "camera_photo"); !errors.Is(err, errTaskGone) {
		t.Fatalf("重启后旧任务不应允许续租，实际 %v", err)
	}
}

func TestMediaLeaseClaimAfterExpiry(t *testing.T) {
	st := newMediaLeaseStore()
	taskID, token, _ := st.CreateTask("dev-1", "files_fetch")
	st.mu.Lock()
	st.leases[hashToken(token)].ExpiresAt = time.Now().Add(-time.Second)
	st.mu.Unlock()

	if _, err := st.Validate(token, "dev-1", "files_fetch"); !errors.Is(err, errLeaseExpired) {
		t.Fatalf("过期租约应返回 expired，实际 %v", err)
	}
	newToken, _, err := st.Claim(taskID, "dev-1", "files_fetch")
	if err != nil {
		t.Fatalf("任务仍在内存时应允许换租约: %v", err)
	}
	if _, err := st.Validate(newToken, "dev-1", "files_fetch"); err != nil {
		t.Fatalf("新租约应有效: %v", err)
	}
	if _, err := st.Validate(token, "dev-1", "files_fetch"); !errors.Is(err, errTaskGone) {
		t.Fatalf("换租约后旧 token 应立即失效，实际 %v", err)
	}
}

func TestInjectMediaLeaseOnlyForUploadCommands(t *testing.T) {
	if got := injectMediaLease("dev-1", "sms_list", map[string]any{}); len(got.(map[string]any)) != 0 {
		t.Fatal("非上传命令不应注入租约")
	}
	got := injectMediaLease("dev-1", "camera_photo", nil).(map[string]any)
	if got["_taskId"] == "" || got["_lease"] == "" {
		t.Fatalf("上传命令必须带 taskId 和 lease: %+v", got)
	}
}
