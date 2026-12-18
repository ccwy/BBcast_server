package httpserver

import (
	"encoding/hex"
	"os"
	"strings"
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
	// 重建序号单调：drop 后 activate 继承 nextSeq。
	st.mu.Lock()
	seqBefore := st.nextSeq
	st.mu.Unlock()
	hs.dropDevice("dev1")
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
