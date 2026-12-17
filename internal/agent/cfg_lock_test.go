package agent

import (
	"sync"
	"testing"
)

// cfg 锁引用计数：并发同设备互斥，且无持有者后条目删除不常驻。
func TestCfgLockRefcount(t *testing.T) {
	s := &Server{}
	var wg sync.WaitGroup
	counter := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.WithCfgLock("dev-1", func() { counter++ })
		}()
	}
	wg.Wait()
	if counter != 50 {
		t.Fatalf("互斥失效 counter=%d", counter)
	}
	s.cfgMu.Lock()
	n := len(s.cfgLocks)
	s.cfgMu.Unlock()
	if n != 0 {
		t.Fatalf("无持有者后 cfgLocks 应为空，实际 %d 条", n)
	}
	// 不同设备互不阻塞、各自清理
	unlock := s.lockCfg("dev-a")
	s.WithCfgLock("dev-b", func() {})
	unlock()
	s.cfgMu.Lock()
	n = len(s.cfgLocks)
	s.cfgMu.Unlock()
	if n != 0 {
		t.Fatalf("释放后 cfgLocks 应为空，实际 %d 条", n)
	}
}
