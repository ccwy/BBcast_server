package hub

import (
	"errors"
	"strings"
	"testing"
)

type fakeTimeoutError struct{}

func (fakeTimeoutError) Error() string   { return "i/o timeout" }
func (fakeTimeoutError) Timeout() bool   { return true }
func (fakeTimeoutError) Temporary() bool { return true }

// 写超时关连接须先落原因：读协程被关醒后凭 CloseReason 报写超时，
// 不误报通用读错误；首个原因胜出，后续关闭不覆盖。
func TestCloseReasonWriteTimeoutFirstWins(t *testing.T) {
	d := NewDeviceConn("dev-1", "t1", "127.0.0.1", nil)
	d.CloseWithWriteError(fakeTimeoutError{})
	if got := d.CloseReason(); !strings.Contains(got, "写超时") {
		t.Fatalf("写超时原因未落: %q", got)
	}
	select {
	case <-d.Closed():
	default:
		t.Fatal("落原因后连接应已关闭")
	}
	d.CloseWithReason("心跳超时（30秒无消息）")
	if got := d.CloseReason(); !strings.Contains(got, "写超时") {
		t.Fatalf("首个原因应胜出，实际 %q", got)
	}
}

// 非超时写错误记写失败；浏览器侧同口径。
func TestCloseReasonWriteFailure(t *testing.T) {
	b := NewBrowser("t1", "dev-1", nil)
	b.CloseWithWriteError(errors.New("connection reset by peer"))
	got := b.CloseReason()
	if !strings.Contains(got, "写失败") || strings.Contains(got, "写超时") {
		t.Fatalf("非超时写错误应记写失败，实际 %q", got)
	}
	// 对端主动断开无发起方原因，保持为空，读侧才报原始读错误。
	d := NewDeviceConn("dev-2", "t1", "127.0.0.1", nil)
	if d.CloseReason() != "" {
		t.Fatalf("未关闭连接原因应为空，实际 %q", d.CloseReason())
	}
}
