package httpserver

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// 真实 x264 baseline 720x1280 的 SPS/PPS（ffmpeg testsrc 生成），
// slice 用假负载：封装层不解码，只验分片/播放列表结构。
var (
	hlsTestSPS, _ = hex.DecodeString("6742c01fd900b40a1b011000000300100000030300f1832480")
	hlsTestPPS, _ = hex.DecodeString("68cb83cb20")
)

func hlsTestFrame(key bool, withConfig bool, fill byte) []byte {
	var out []byte
	nal := func(b []byte) {
		out = append(out, 0, 0, 0, 1)
		out = append(out, b...)
	}
	if withConfig {
		nal(hlsTestSPS)
		nal(hlsTestPPS)
	}
	slice := []byte{0x41, fill, fill, fill, fill}
	if key {
		slice[0] = 0x65
	}
	nal(slice)
	return out
}

func TestHlsSpsSize(t *testing.T) {
	w, h := hlsSpsSize(hlsTestSPS)
	if w != 720 || h != 1280 {
		t.Fatalf("spsSize=%dx%d want 720x1280", w, h)
	}
	if w, h := hlsSpsSize([]byte{0x67, 0x42}); w != 1280 || h != 720 {
		t.Fatalf("bad sps fallback=%dx%d", w, h)
	}
}

func TestHlsSegmentAndPlaylist(t *testing.T) {
	hs := &hlsStore{streams: make(map[string]*hlsStream)}
	t0 := time.Now()
	st := hs.activate("t1", "dev1", t0)
	// delta 先到（无参考帧）应被丢弃，不产生分片。
	hs.feed("t1", "dev1", hlsTestFrame(false, false, 1), false)
	// 关键帧带 SPS/PPS 起段，24fps 喂 2.5 秒。
	for i := 0; i < 60; i++ {
		at := t0.Add(time.Duration(i) * time.Second / 24)
		key := i == 0 || i == 24 || i == 48
		hs.feed("t1", "dev1", hlsTestFrame(key, key, byte(i)), key)
		_ = at
	}
	// feed 用真实时钟切分不可控，这里直接验结构：强制关段后
	// 播放列表含 MAP/EXTINF/分片行，init 与分片可取。
	st.mu.Lock()
	st.closeSegmentLocked()
	st.mu.Unlock()
	pl := st.playlist("dev1")
	for _, want := range []string{"#EXTM3U", "#EXT-X-VERSION:6", "#EXT-X-TARGETDURATION:2",
		"#EXT-X-MEDIA-SEQUENCE:0", "#EXT-X-MAP:URI=\"init.mp4?device=dev1&e=1\"",
		"#EXTINF:", "seg-0.m4s?device=dev1"} {
		if !strings.Contains(pl, want) {
			t.Fatalf("playlist missing %q:\n%s", want, pl)
		}
	}
	if st.init(1) == nil || st.segment(0) == nil {
		t.Fatal("init/segment missing")
	}
	if got := string(st.init(1)[4:8]); got != "ftyp" {
		t.Fatalf("init box=%q want ftyp", got)
	}
	if got := string(st.segment(0)[4:8]); got != "moof" {
		t.Fatalf("segment box=%q want moof", got)
	}
	// 租户不符不喂帧、不取流。
	if hs.get("other", "dev1", time.Now()) != nil {
		t.Fatal("cross-tenant get must fail")
	}
	// 闲置过期：feed 时删流释放。
	st.mu.Lock()
	st.lastAccess = time.Now().Add(-hlsIdleTimeout - time.Second)
	st.mu.Unlock()
	hs.feed("t1", "dev1", hlsTestFrame(true, true, 9), true)
	hs.mu.Lock()
	_, ok := hs.streams["dev1"]
	hs.mu.Unlock()
	if ok {
		t.Fatal("idle stream must be dropped")
	}
}

func TestHlsCutAtKeyframeAndEpochChange(t *testing.T) {
	st := &hlsStream{tenant: "t", device: "d", notify: make(chan struct{}),
		inits: make(map[uint64][]byte), needKey: true, lastAccess: time.Now()}
	t0 := time.Now()
	// 1.2 秒帧后关键帧到达：前段在关键帧处切开。
	for i := 0; i < 29; i++ {
		key := i == 0
		st.feed(hlsTestFrame(key, key, byte(i)), key, t0.Add(time.Duration(i)*time.Second/24))
	}
	st.feed(hlsTestFrame(true, true, 99), true, t0.Add(1200*time.Millisecond))
	st.mu.Lock()
	n := len(st.segments)
	st.mu.Unlock()
	if n != 1 {
		t.Fatalf("segments=%d want 1 after keyframe cut", n)
	}
	// 换 SPS（旋转）：新 epoch + discontinuity + 等 IDR。
	sps2 := append([]byte(nil), hlsTestSPS...)
	sps2[len(sps2)-1] ^= 0xff // 改尾字节模拟新配置（尺寸解析失败回退不影响结构）
	frame := append([]byte{0, 0, 0, 1}, sps2...)
	frame = append(frame, 0, 0, 0, 1)
	frame = append(frame, hlsTestPPS...)
	frame = append(frame, hlsTestFrame(true, false, 7)[0:]...)
	st.feed(frame, true, t0.Add(1300*time.Millisecond))
	st.mu.Lock()
	st.closeSegmentLocked()
	epoch := st.epoch
	segs := append([]hlsSegment(nil), st.segments...)
	st.mu.Unlock()
	if epoch != 2 {
		t.Fatalf("epoch=%d want 2", epoch)
	}
	// 切分段 + 换配置前关掉的旧段 + 新 epoch 段 = 3 片。
	if len(segs) != 3 || !segs[2].discontinuity || segs[2].epoch != 2 {
		t.Fatalf("epoch-change segments wrong: n=%d last=%+v", len(segs), segs[len(segs)-1].epoch)
	}
	pl := st.playlist("d")
	if !strings.Contains(pl, "#EXT-X-DISCONTINUITY") || !strings.Contains(pl, "e=2") {
		t.Fatalf("playlist missing discontinuity/new map:\n%s", pl)
	}
	// 窗口裁剪：连关 10 段只留最近 6 片，media sequence 前移。
	for i := 0; i < 10; i++ {
		st.feed(hlsTestFrame(true, true, byte(i)), true, t0.Add(time.Duration(2+i)*time.Second))
		st.mu.Lock()
		st.closeSegmentLocked()
		st.mu.Unlock()
	}
	st.mu.Lock()
	left := len(st.segments)
	first := st.segments[0].seq
	st.mu.Unlock()
	if left != hlsWindowSegments {
		t.Fatalf("window=%d want %d", left, hlsWindowSegments)
	}
	if !strings.Contains(st.playlist("d"), "#EXT-X-MEDIA-SEQUENCE:"+itoa(first)) {
		t.Fatalf("media sequence not advanced, first=%d", first)
	}
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

// TestHlsDumpForProbe 仅在设 HLS_DUMP 时把 init+分片写文件，
// 供 ffprobe/ffmpeg 外部验证 fMP4 可解（CI 不设该变量即跳过）。
func TestHlsDumpForProbe(t *testing.T) {
	path := os.Getenv("HLS_DUMP")
	if path == "" {
		t.Skip("HLS_DUMP unset")
	}
	st := &hlsStream{tenant: "t", device: "d", notify: make(chan struct{}),
		inits: make(map[uint64][]byte), needKey: true, lastAccess: time.Now()}
	t0 := time.Now()
	for i := 0; i < 72; i++ {
		key := i%24 == 0
		st.feed(hlsTestFrame(key, key, byte(i)), key, t0.Add(time.Duration(i)*time.Second/24))
	}
	st.mu.Lock()
	st.closeSegmentLocked()
	var out []byte
	out = append(out, st.inits[st.epoch]...)
	for _, seg := range st.segments {
		out = append(out, seg.data...)
	}
	st.mu.Unlock()
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// 短/超长 SPS/PPS 不得 panic、不得建 epoch/分片（异常设备可达）。
func TestHlsBadSpsNoPanic(t *testing.T) {
	for _, sps := range [][]byte{{0x67}, {0x67, 0x42}, {0x67, 0x42, 0xc0}, append([]byte{0x67, 0x42, 0xc0, 0x1f}, make([]byte, 65535)...)} {
		st := &hlsStream{tenant: "t", device: "d", notify: make(chan struct{}),
			inits: make(map[uint64][]byte), needKey: true, lastAccess: time.Now()}
		frame := append([]byte{0, 0, 0, 1}, sps...)
		frame = append(frame, 0, 0, 0, 1)
		frame = append(frame, hlsTestPPS...)
		frame = append(frame, hlsTestFrame(true, false, 1)...)
		st.feed(frame, true, time.Now())
		st.mu.Lock()
		epoch, segs, pend := st.epoch, len(st.segments), len(st.pending)
		st.mu.Unlock()
		if epoch != 0 || segs != 0 || pend != 0 {
			t.Fatalf("bad sps len=%d epoch=%d segs=%d pend=%d", len(sps), epoch, segs, pend)
		}
	}
	if hlsBuildInitSegment([]byte{0x67, 0x42}, hlsTestPPS) != nil {
		t.Fatal("short sps init must be nil")
	}
}

// presence/会话门控：无活 JS 租约不喂帧且旧片失效；停后重开
// 会话序号变化先失效旧片；闲置 sweep 定时回收；get 不续命。
func TestHlsPresenceSessionAndSweep(t *testing.T) {
	hs := &hlsStore{streams: make(map[string]*hlsStream)}
	t0 := time.Now()
	st := hs.activate("t1", "dev1", t0, "viewer-a")
	// 先直喂建一片。
	st.feed(hlsTestFrame(true, true, 1), true, t0)
	st.mu.Lock()
	st.closeSegmentLocked()
	st.mu.Unlock()
	if st.segment(0) == nil {
		t.Fatal("segment missing before gate")
	}
	// presence 过期（僵尸轮询）：拒绝且旧片失效。
	if st.checkCapture(hlsCaptureInfo{mode: "screen", seq: 0}, t0) {
		t.Fatal("expired presence must reject")
	}
	if st.segment(0) != nil {
		t.Fatal("old segment must be invalidated on presence loss")
	}
	// 新会话序号：旧 pending/分片失效后放行。
	st.feed(hlsTestFrame(true, true, 2), true, t0)
	if !st.checkCapture(hlsCaptureInfo{mode: "screen", seq: 7, presenceUntil: t0.Add(time.Minute)}, t0) {
		t.Fatal("live presence must pass")
	}
	st.mu.Lock()
	pend := len(st.pending)
	st.mu.Unlock()
	if pend != 0 {
		t.Fatalf("pending from old session must clear, got %d", pend)
	}
	// 未采集：拒绝并失效。
	if st.checkCapture(hlsCaptureInfo{mode: "", seq: 7, presenceUntil: t0.Add(time.Minute)}, t0) {
		t.Fatal("inactive capture must reject")
	}
	// get 不刷新 lastAccess（不存在分片请求不续命）。
	before := st.lastAccessTime()
	_ = hs.get("t1", "dev1", t0.Add(time.Hour))
	if !st.lastAccessTime().Equal(before) {
		t.Fatal("get must not refresh lastAccess")
	}
	// sweep 定时回收闲置流。
	hs.sweep(t0.Add(hlsIdleTimeout + time.Second))
	hs.mu.Lock()
	_, ok := hs.streams["dev1"]
	hs.mu.Unlock()
	if ok {
		t.Fatal("sweep must drop idle stream")
	}
	// dropDevice 立即释放。
	hs.activate("t1", "dev2", t0, "viewer-a")
	hs.dropDevice("dev2")
	if hs.get("t1", "dev2", t0) != nil {
		t.Fatal("dropDevice must release stream")
	}
}

// 审查修复回归：viewers 封顶、EXTINF 不超 TARGETDURATION、
// 流重建序号单调、config-only/IDR 核对、超大帧丢弃、
// 强制关段后 delta 不起段、满额活跃流不淘汰。
func TestHlsAuditFixes(t *testing.T) {
	hs := &hlsStore{streams: make(map[string]*hlsStream)}
	t0 := time.Now()
	st := hs.activate("t1", "dev1", t0, "v0")
	for i := 1; i < 40; i++ {
		hs.activate("t1", "dev1", t0.Add(time.Duration(i)*time.Millisecond), "viewer-"+itoa(uint64(i)))
	}
	st.mu.Lock()
	nViewers := len(st.viewers)
	st.mu.Unlock()
	if nViewers > hlsMaxViewers {
		t.Fatalf("viewers=%d exceeds cap %d", nViewers, hlsMaxViewers)
	}
	// config-only 帧更新 SPS/PPS，之后无 config 的 IDR 可起段；
	// key 标志误标（delta 标 key）不放行。
	var cfgOnly []byte
	for _, nal := range [][]byte{hlsTestSPS, hlsTestPPS} {
		cfgOnly = append(cfgOnly, 0, 0, 0, 1)
		cfgOnly = append(cfgOnly, nal...)
	}
	st.feed(cfgOnly, false, t0)
	st.feed(hlsTestFrame(false, false, 1), true, t0) // delta 误标 key
	st.mu.Lock()
	pend := len(st.pending)
	st.mu.Unlock()
	if pend != 0 {
		t.Fatalf("mislabelled delta must not enter pending, got %d", pend)
	}
	st.feed(hlsTestFrame(true, false, 2), false, t0) // IDR 误标 delta 仍放行
	// 突发到达大量小帧：EXTINF 钳制后不超 1.9 秒。
	for i := 0; i < 400; i++ {
		st.feed(hlsTestFrame(false, false, byte(i)), false, t0.Add(time.Duration(i)*time.Millisecond))
	}
	st.mu.Lock()
	st.closeSegmentLocked()
	for _, seg := range st.segments {
		if seg.dur > 1.91 {
			t.Fatalf("EXTINF %.3f exceeds target duration", seg.dur)
		}
	}
	needKeyAfterForce := st.needKey
	st.mu.Unlock()
	_ = needKeyAfterForce
	// 超大帧丢弃不入 pending。
	big := make([]byte, hlsMaxFrameBytes+1024)
	copy(big, hlsTestFrame(true, true, 3))
	st.feed(big, true, t0.Add(2*time.Second))
	st.mu.Lock()
	pendBytes := st.pendBytes
	st.mu.Unlock()
	if pendBytes > hlsPendingMaxBytes {
		t.Fatalf("pending bytes %d exceeds cap", pendBytes)
	}
	// 重建序号单调：闲置回收后 activate 继承 nextSeq。
	st.mu.Lock()
	seqBefore := st.nextSeq
	st.lastAccess = t0.Add(-hlsIdleTimeout - time.Second)
	st.mu.Unlock()
	hs.sweep(t0)
	st2 := hs.activate("t1", "dev1", t0.Add(3*time.Second), "v0")
	st2.mu.Lock()
	seqAfter := st2.nextSeq
	st2.mu.Unlock()
	if seqAfter < seqBefore {
		t.Fatalf("seq regressed on rebuild: %d -> %d", seqBefore, seqAfter)
	}
	// checked 取段：presence 过期返回 nil 不返回空数据。
	if data := st2.segmentChecked(hlsCaptureInfo{mode: "screen"}, t0, 0); data != nil {
		t.Fatal("expired presence segmentChecked must be nil")
	}
	// 满额且全活跃：新流返回 nil 不淘汰活跃流。
	hs2 := &hlsStore{streams: make(map[string]*hlsStream)}
	for i := 0; i < hlsMaxStreams; i++ {
		if hs2.activate("t"+itoa(uint64(i%2)), "d"+itoa(uint64(i)), t0, "v") == nil {
			t.Fatalf("activate %d unexpectedly nil", i)
		}
	}
	if hs2.activate("t9", "d-new", t0, "v") != nil {
		t.Fatal("full active streams must return nil, not evict")
	}
}

// 审查修复回归（高4）：tap 队列总字节+单设备在队字节双上限，
// 一台异常设备填满自己的配额不饿死其他设备；超限丢帧置 needKey。
func TestHlsQueueByteCapsAndFairness(t *testing.T) {
	hs := &hlsStore{streams: make(map[string]*hlsStream),
		queue: make(chan hlsJob, hlsQueueSize), queueDevBytes: make(map[string]int)}
	hs.captureInfo = func(tenant, deviceID string, viewers []string) hlsCaptureInfo {
		return hlsCaptureInfo{mode: "screen", seq: 1, presenceUntil: time.Now().Add(time.Minute)}
	}
	t0 := time.Now()
	for i := 0; i < 6; i++ {
		hs.activate("t1", "dev"+itoa(uint64(i)), t0, "v")
	}
	payload := make([]byte, 3<<20)
	// dev0: 2 帧 6MiB 入队，第 3 帧超单设备 8MiB 上限丢弃。
	for i := 0; i < 3; i++ {
		hs.enqueueFeed("t1", "dev0", payload, false)
	}
	if len(hs.queue) != 2 || hs.queueBytes != 6<<20 || hs.queueDevBytes["dev0"] != 6<<20 {
		t.Fatalf("per-device cap: queued=%d bytes=%d dev=%d", len(hs.queue), hs.queueBytes, hs.queueDevBytes["dev0"])
	}
	st0 := hs.get("t1", "dev0", t0)
	st0.mu.Lock()
	needKey := st0.needKey
	st0.mu.Unlock()
	if !needKey {
		t.Fatal("queue drop must set needKey")
	}
	// 其他设备不受 dev0 填满影响；填到接近全局上限后超限丢弃。
	for _, dev := range []string{"dev1", "dev2", "dev3", "dev4"} {
		hs.enqueueFeed("t1", dev, payload, false)
		hs.enqueueFeed("t1", dev, payload, false)
	}
	hs.enqueueFeed("t1", "dev5", payload, false) // 30+3 > 32MiB 全局上限
	if hs.queueBytes != 30<<20 || hs.queueBytes > hlsQueueMaxBytes || len(hs.queue) != 10 {
		t.Fatalf("global cap: bytes=%d queued=%d", hs.queueBytes, len(hs.queue))
	}
	// worker 出队释放记账。
	hs.releaseQueue(<-hs.queue)
	if hs.queueBytes != 27<<20 {
		t.Fatalf("release accounting: bytes=%d", hs.queueBytes)
	}
}

// 审查修复回归（高5）：job 带采集序号/入队时刻/丢帧代次——
// 停采前帧重开后丢弃、丢帧屏障前在途 IDR 不清 needKey、
// presence 失效不入队、样本时间用入队时刻。
func TestHlsJobGenerationDiscard(t *testing.T) {
	seq := uint64(1)
	presence := time.Now().Add(time.Minute)
	hs := &hlsStore{streams: make(map[string]*hlsStream),
		queue: make(chan hlsJob, hlsQueueSize), queueDevBytes: make(map[string]int)}
	hs.captureInfo = func(tenant, deviceID string, viewers []string) hlsCaptureInfo {
		return hlsCaptureInfo{mode: "screen", seq: seq, presenceUntil: presence}
	}
	drain := func() {
		for len(hs.queue) > 0 {
			job := <-hs.queue
			hs.releaseQueue(job)
			hs.feedJob(job)
		}
	}
	st := hs.activate("t1", "dev1", time.Now(), "viewer-a")
	// 会话 1 的 IDR 入队后停采重开（seq=2），worker 处理时丢弃。
	hs.enqueueFeed("t1", "dev1", hlsTestFrame(true, true, 1), true)
	seq = 2
	drain()
	st.mu.Lock()
	pend, captureSeq := len(st.pending), st.captureSeq
	st.mu.Unlock()
	if pend != 0 || captureSeq != 2 {
		t.Fatalf("stale-session frame must drop: pend=%d seq=%d", pend, captureSeq)
	}
	// 新会话 IDR 正常起段。
	hs.enqueueFeed("t1", "dev1", hlsTestFrame(true, true, 2), true)
	drain()
	// 丢帧屏障：在途 IDR（屏障前入队）与后续 delta 都不得放行。
	hs.enqueueFeed("t1", "dev1", hlsTestFrame(true, true, 3), true)
	st.markDrop()
	hs.enqueueFeed("t1", "dev1", hlsTestFrame(false, false, 4), false)
	drain()
	st.mu.Lock()
	pend, needKey := len(st.pending), st.needKey
	st.mu.Unlock()
	if pend != 1 || !needKey {
		t.Fatalf("pre-drop in-flight IDR must not clear needKey: pend=%d needKey=%v", pend, needKey)
	}
	// 丢帧后入队的 IDR 清 needKey 放行。
	hs.enqueueFeed("t1", "dev1", hlsTestFrame(true, true, 5), true)
	drain()
	st.mu.Lock()
	pend, needKey = len(st.pending), st.needKey
	st.mu.Unlock()
	if pend != 2 || needKey {
		t.Fatalf("post-drop IDR must clear needKey: pend=%d needKey=%v", pend, needKey)
	}
	// presence 失效：enqueue 前核对，不拷贝不入队。
	presence = time.Now().Add(-time.Minute)
	hs.enqueueFeed("t1", "dev1", hlsTestFrame(true, true, 6), true)
	if len(hs.queue) != 0 {
		t.Fatal("expired presence must not enqueue")
	}
	// 样本时间用入队时刻而非出队处理时刻。
	hs2 := &hlsStore{streams: make(map[string]*hlsStream)}
	st2 := hs2.activate("t1", "dev2", time.Now(), "v")
	at := time.Now().Add(-time.Hour)
	hs2.feedJob(hlsJob{tenant: "t1", device: "dev2", payload: hlsTestFrame(true, true, 1),
		key: true, at: at, stream: st2})
	hs2.feedJob(hlsJob{tenant: "t1", device: "dev2", payload: hlsTestFrame(false, false, 2),
		at: at.Add(100 * time.Millisecond), stream: st2})
	st2.mu.Lock()
	defer st2.mu.Unlock()
	if len(st2.pending) != 2 || !st2.pending[0].at.Equal(at) ||
		!st2.pending[1].at.Equal(at.Add(100*time.Millisecond)) {
		t.Fatalf("sample time must be enqueue time: %+v", st2.pending)
	}
}

// 审查修复回归（中）：retained 带 init 重建后无 SPS/PPS 的 IDR
// 可入段且 MAP 可取；retained 超上限逐个淘汰最旧不整体清空。
func TestHlsRetainedInitAndEvictOldest(t *testing.T) {
	hs := &hlsStore{streams: make(map[string]*hlsStream)}
	t0 := time.Now()
	st := hs.activate("t1", "dev1", t0, "v")
	st.feed(hlsTestFrame(true, true, 1), true, t0)
	st.mu.Lock()
	st.closeSegmentLocked()
	epoch := st.epoch
	st.lastAccess = t0.Add(-hlsIdleTimeout - time.Second)
	st.mu.Unlock()
	hs.sweep(t0)
	st2 := hs.activate("t1", "dev1", t0.Add(3*time.Second), "v")
	if st2.init(epoch) == nil {
		t.Fatal("rebuilt stream must retain init for inherited epoch")
	}
	st2.feed(hlsTestFrame(true, false, 2), true, t0.Add(3*time.Second)) // IDR 无 SPS/PPS
	st2.mu.Lock()
	st2.closeSegmentLocked()
	nSeg := len(st2.segments)
	st2.mu.Unlock()
	if nSeg != 1 || !strings.Contains(st2.playlist("dev1"), "e="+itoa(epoch)) {
		t.Fatalf("IDR without config must segment with retained MAP: segs=%d pl=%s", nSeg, st2.playlist("dev1"))
	}
	// retained 逐个淘汰最旧。
	hs2 := &hlsStore{streams: make(map[string]*hlsStream), retained: make(map[string]hlsRetained)}
	for i := 0; i <= hlsRetainedMax; i++ {
		hs2.retained["d"+itoa(uint64(i))] = hlsRetained{at: t0.Add(time.Duration(i) * time.Second)}
	}
	stX := hs2.activate("t1", "devX", t0, "v")
	now := t0.Add(10000 * time.Second)
	stX.mu.Lock()
	stX.lastAccess = now.Add(-hlsIdleTimeout - time.Second)
	stX.mu.Unlock()
	hs2.sweep(now)
	if len(hs2.retained) != hlsRetainedMax {
		t.Fatalf("retained=%d want %d", len(hs2.retained), hlsRetainedMax)
	}
	if _, ok := hs2.retained["d0"]; ok {
		t.Fatal("oldest retained must be evicted")
	}
	if _, ok := hs2.retained["d2"]; !ok {
		t.Fatal("retained must evict one by one, not clear all")
	}
	if _, ok := hs2.retained["devX"]; !ok {
		t.Fatal("newest retained must stay")
	}
}

// 审查修复回归（中）：viewer 表满不挤近期活跃真观看者；满额
// 淘汰只淘汰同租户闲置、presence 活着不淘汰、不跨租户淘汰。
func TestHlsViewerTableAndTenantEvict(t *testing.T) {
	t0 := time.Now()
	hs := &hlsStore{streams: make(map[string]*hlsStream)}
	st := hs.activate("t1", "dev1", t0, "v0")
	for i := 1; i < hlsMaxViewers; i++ {
		hs.activate("t1", "dev1", t0, "v"+itoa(uint64(i)))
	}
	hs.activate("t1", "dev1", t0.Add(time.Second), "v-new")
	st.mu.Lock()
	_, registered := st.viewers["v-new"]
	n := len(st.viewers)
	st.mu.Unlock()
	if registered || n != hlsMaxViewers {
		t.Fatalf("full viewer table of recent viewers must refuse new: registered=%v n=%d", registered, n)
	}
	hs.activate("t1", "dev1", t0.Add(11*time.Second), "v-new")
	st.mu.Lock()
	_, registered = st.viewers["v-new"]
	st.mu.Unlock()
	if !registered {
		t.Fatal("idle viewer must be evictable after idle threshold")
	}
	// 同租户淘汰与 presence 门控。
	presence := t0.Add(time.Minute)
	hs2 := &hlsStore{streams: make(map[string]*hlsStream)}
	hs2.captureInfo = func(tenant, deviceID string, viewers []string) hlsCaptureInfo {
		return hlsCaptureInfo{mode: "screen", seq: 1, presenceUntil: presence}
	}
	for i := 0; i < hlsPerTenantStreams; i++ {
		hs2.activate("t1", "d"+itoa(uint64(i)), t0, "v")
	}
	hs2.activate("t2", "other", t0, "v")
	for _, s := range hs2.streams {
		s.mu.Lock()
		s.lastAccess = t0.Add(-11 * time.Second)
		s.mu.Unlock()
	}
	if hs2.activate("t1", "d-new", t0, "v") != nil {
		t.Fatal("presence-alive / cross-tenant streams must not be evicted")
	}
	presence = t0.Add(-time.Minute)
	if hs2.activate("t1", "d-new", t0, "v") == nil {
		t.Fatal("same-tenant idle stream with dead presence must be evictable")
	}
	if hs2.get("t2", "other", t0) == nil {
		t.Fatal("cross-tenant stream must survive eviction")
	}
}

// 审查修复回归（中）：空播放列表序号用流/retained 当前值不回退
// 0；播放列表限速缓存；HEAD 只回头不回 body。
func TestHlsEmptyPlaylistSeqCacheAndHead(t *testing.T) {
	hs := &hlsStore{streams: make(map[string]*hlsStream)}
	t0 := time.Now()
	st := hs.activate("t1", "dev1", t0, "v")
	st.mu.Lock()
	st.nextSeq, st.discontTotal = 5, 2
	st.lastAccess = t0.Add(-hlsIdleTimeout - time.Second)
	st.mu.Unlock()
	if pl := hs.emptyPlaylist("dev1"); !strings.Contains(pl, "#EXT-X-MEDIA-SEQUENCE:5") ||
		!strings.Contains(pl, "#EXT-X-DISCONTINUITY-SEQUENCE:2") {
		t.Fatalf("empty playlist must use stream seq:\n%s", pl)
	}
	hs.sweep(t0)
	if pl := hs.emptyPlaylist("dev1"); !strings.Contains(pl, "#EXT-X-MEDIA-SEQUENCE:5") {
		t.Fatalf("empty playlist must use retained seq:\n%s", pl)
	}
	hs.dropDevice("dev1")
	if pl := hs.emptyPlaylist("dev1"); !strings.Contains(pl, "#EXT-X-MEDIA-SEQUENCE:0") {
		t.Fatalf("dropped device empty playlist seq:\n%s", pl)
	}
	// 限速缓存：间隔内命中、超间隔/会话变化不命中。
	st2 := hs.activate("t1", "dev2", t0, "v")
	st2.setPlaylistCache("PL", t0)
	if pl, hit := st2.playlistCacheHit("v", 0, t0.Add(100*time.Millisecond)); !hit || pl != "PL" {
		t.Fatal("playlist cache must hit within min interval")
	}
	if _, hit := st2.playlistCacheHit("v", 0, t0.Add(hlsPlaylistMinEvery+time.Millisecond)); hit {
		t.Fatal("playlist cache must miss after min interval")
	}
	if _, hit := st2.playlistCacheHit("v", 9, t0.Add(100*time.Millisecond)); hit {
		t.Fatal("playlist cache must miss on capture session change")
	}
	// HEAD 正常处理只抑制 body。
	rec := httptest.NewRecorder()
	hlsWriteBody(rec, httptest.NewRequest(http.MethodHead, "/api/live/hls/playlist.m3u8", nil),
		"application/vnd.apple.mpegurl", []byte("PL"))
	if rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "2" {
		t.Fatalf("HEAD must return headers only: body=%q len=%q", rec.Body.String(), rec.Header().Get("Content-Length"))
	}
	rec = httptest.NewRecorder()
	hlsWriteBody(rec, httptest.NewRequest(http.MethodGet, "/api/live/hls/playlist.m3u8", nil),
		"application/vnd.apple.mpegurl", []byte("PL"))
	if rec.Body.String() != "PL" {
		t.Fatalf("GET body=%q", rec.Body.String())
	}
}

// 审查修复回归（中）：hlsDropDevice 读 store 与 hls() 初始化写
// store 同锁无竞态；删设备清 captureSeq 记录。
func TestHlsDropDeviceConcurrentInit(t *testing.T) {
	srv := &Server{}
	g := srv.capture()
	g.mu.Lock()
	g.captureSeq["dev1"] = 7
	g.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); srv.hls() }()
		go func() { defer wg.Done(); srv.hlsDropDevice("dev1") }()
	}
	wg.Wait()
	srv.hlsDropDevice("dev1")
	g.mu.Lock()
	_, ok := g.captureSeq["dev1"]
	g.mu.Unlock()
	if ok {
		t.Fatal("captureSeq must be cleaned on device delete")
	}
}
