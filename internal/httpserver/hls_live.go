package httpserver

// 服务端 HLS 封装：低版本浏览器（Safari/iOS <16.4，无 WebCodecs、
// iPhone 无经典 MSE）走原生 HLS 播放实时画面。设备帧仍经 WS 到
// 服务端（hub 视频旁路 tap），这里只做 fMP4 封装分片（不转码、
// 不落盘、纯内存窗口），前端 <video src=playlist.m3u8> 原生解码。
// 高版本浏览器不走这里：WebCodecs 优先、无 WebCodecs 的非 Safari
// 浏览器走 MSE（见 webassets/js/features/hls.js 版本分流）。
//
// 分片策略：目标 1 秒、关键帧处切、1.9 秒强制切（EXT-X-TARGETDURATION=2）；
// 播放列表轮询时催关键帧（节流），让 IDR 尽量对齐分片边界。
// 窗口保留最近 6 片；无播放列表/分片访问 20 秒即删流释放内存，
// 没人看 HLS 时不封装、不占内存。延迟约 3~5 秒（HLS 固有），
// 触控仍走 WS 指令通道不受影响。音频不进 HLS，仍走原 WS 音频路径。

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
)

const (
	hlsTimescale       = 90000
	hlsSegmentTarget   = 1 * time.Second
	hlsSegmentMax      = 1900 * time.Millisecond
	hlsWindowSegments  = 6
	hlsWindowMaxBytes  = 12 << 20
	hlsPendingMaxBytes = 4 << 20
	hlsIdleTimeout     = 20 * time.Second
	hlsMaxStreams      = 16
	hlsKeyframeEvery   = 900 * time.Millisecond
	hlsRouteEvery      = 3 * time.Second
	hlsFirstSegWait    = 3 * time.Second
)

type hlsSample struct {
	data []byte // AVCC（长度前缀 slice NAL）
	at   time.Time
	key  bool
}

type hlsSegment struct {
	seq           uint64
	epoch         uint64
	dur           float64 // 秒，EXTINF
	data          []byte  // moof+mdat
	discontinuity bool
}

type hlsStream struct {
	tenant string
	device string

	mu        sync.Mutex
	notify    chan struct{} // 新分片关闭时广播，唤醒等首片的播放列表请求
	epoch     uint64
	inits     map[uint64][]byte // epoch -> init segment（ftyp+moov）
	spsKey    string
	needKey   bool
	discont   bool // 下一片带 EXT-X-DISCONTINUITY（换配置/长间隔）
	pending   []hlsSample
	pendBytes int
	pendSince time.Time
	segments  []hlsSegment
	nextSeq   uint64
	decodeAt  uint64 // tfdt 累计（hlsTimescale）

	lastFrameAt time.Time
	lastAccess  time.Time
	lastKeyReq  time.Time
	lastRouteAt time.Time
	// viewers 本流 HLS 观看者（播放列表 viewerId）；presence 不看
	// AVPlayer 轮询本身，只认这些 viewer 的 JS 观看租约是否还活着。
	viewers map[string]time.Time
	// captureSeq 当前分片所属采集会话；停后重开序号变化即失效旧片。
	captureSeq uint64
}

type hlsStore struct {
	mu      sync.Mutex
	streams map[string]*hlsStream // deviceID -> stream
	// captureInfo 查采集模式/会话序号/HLS viewer 的 JS 租约到期；
	// nil 时（单测直喂）不做 presence/会话门控。
	captureInfo func(tenant, deviceID string, viewers []string) hlsCaptureInfo
}

// hlsCaptureInfo 一次采集状态核对结果。
type hlsCaptureInfo struct {
	mode          string
	seq           uint64
	presenceUntil time.Time // HLS viewer JS 观看租约最晚到期，零=无活观看者
}

// hls 返回 HLS 流存储（单例），首次调用时注册 hub 视频旁路。
func (s *Server) hls() *hlsStore {
	s.hlsOnce.Do(func() {
		s.hlsStore = &hlsStore{streams: make(map[string]*hlsStream)}
		s.hlsStore.captureInfo = s.hlsCaptureInfo
		if s.H != nil {
			s.H.SetVideoTap(s.hlsStore.feed)
		}
		// 定时回收闲置流：停采离开后无帧无请求也要释放分片内存，
		// 不靠下一次 feed/activate 顺手清理。
		go func() {
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for now := range t.C {
				s.hlsStore.sweep(now)
			}
		}()
	})
	return s.hlsStore
}

// hlsCaptureInfo 核对采集模式/会话序号与 HLS viewer 的 JS 观看
// 租约：AVPlayer 僵尸轮询（JS 冻结、租约已过期）presenceUntil 为零，
// 不抢 WS 路由、不喂帧封装。
func (s *Server) hlsCaptureInfo(tenant, deviceID string, viewers []string) hlsCaptureInfo {
	g := s.capture()
	now := g.nowTime()
	g.mu.Lock()
	defer g.mu.Unlock()
	info := hlsCaptureInfo{seq: g.captureSeq[deviceID]}
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
		return info
	}
	st.pruneViewers(now)
	info.mode = st.mode
	for _, v := range viewers {
		if exp, ok := st.viewers[v]; ok && exp.After(info.presenceUntil) {
			info.presenceUntil = exp
		}
	}
	return info
}

// sweep 删除闲置超时的流（定时器与测试共用）。
func (hs *hlsStore) sweep(now time.Time) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for id, st := range hs.streams {
		if now.Sub(st.lastAccessTime()) > hlsIdleTimeout {
			delete(hs.streams, id)
		}
	}
}

// dropDevice 删除设备/吊销时立即释放该设备 HLS 流。
func (hs *hlsStore) dropDevice(deviceID string) {
	hs.mu.Lock()
	delete(hs.streams, deviceID)
	hs.mu.Unlock()
}

func (s *Server) hlsDropDevice(deviceID string) { s.hls().dropDevice(deviceID) }

// feed hub 视频旁路入口：只喂已激活（有人请求过播放列表）的流，
// 其余设备帧直接丢弃不封装。payload 指向设备读缓冲，入段时拷贝。
func (hs *hlsStore) feed(tenant, deviceID string, payload []byte, key bool) {
	now := time.Now()
	hs.mu.Lock()
	st := hs.streams[deviceID]
	if st != nil && (st.tenant != tenant || now.Sub(st.lastAccessTime()) > hlsIdleTimeout) {
		// 租户不符（设备换租户残留）或观看者已离开：删流释放内存，
		// 不再为没人看的画面封装分片。
		delete(hs.streams, deviceID)
		st = nil
	}
	hs.mu.Unlock()
	if st == nil {
		return
	}
	if hs.captureInfo != nil {
		info := hs.captureInfo(tenant, deviceID, st.viewerIDs())
		if !st.checkCapture(info, now) {
			return // 未采集/无活 HLS 观看者：不封装，旧片已失效
		}
	}
	st.feed(payload, key, now)
}

func (st *hlsStream) viewerIDs() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := make([]string, 0, len(st.viewers))
	for v := range st.viewers {
		ids = append(ids, v)
	}
	return ids
}

// checkCapture 按采集会话/presence 门控：模式非 screen/virtual 或
// HLS viewer JS 租约已过期时失效全部旧分片并拒绝；会话序号变化
// （停后重开/模式接管）先失效旧片再放行新会话帧。
func (st *hlsStream) checkCapture(info hlsCaptureInfo, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if info.seq != st.captureSeq {
		st.resetContentLocked()
		st.captureSeq = info.seq
	}
	if info.mode != "screen" && info.mode != "virtual" {
		st.resetContentLocked()
		return false
	}
	if !info.presenceUntil.After(now) {
		st.resetContentLocked()
		return false
	}
	return true
}

// resetContentLocked 失效旧分片/待封装帧（停采、重开、presence
// 丢失）：seq/tfdt 保持单调，下一片带 discontinuity 衔接。
func (st *hlsStream) resetContentLocked() {
	st.segments = nil
	st.pending = nil
	st.pendBytes = 0
	st.pendSince = time.Time{}
	st.lastFrameAt = time.Time{}
	st.needKey = true
	st.discont = true
	st.pruneInitsLocked()
}

func (st *hlsStream) lastAccessTime() time.Time {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.lastAccess
}

// activate 取或建流并刷新访问时间；顺手清闲置流、限总流数。
func (hs *hlsStore) activate(tenant, deviceID string, now time.Time, viewer ...string) *hlsStream {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for id, st := range hs.streams {
		if now.Sub(st.lastAccessTime()) > hlsIdleTimeout {
			delete(hs.streams, id)
		}
	}
	if st := hs.streams[deviceID]; st != nil && st.tenant == tenant {
		st.mu.Lock()
		st.lastAccess = now
		st.noteViewerLocked(viewer, now)
		st.mu.Unlock()
		return st
	}
	if len(hs.streams) >= hlsMaxStreams {
		// 满额淘汰最久未访问的一条（正常设备数远小于上限，纯防膨胀）。
		var oldestID string
		var oldest time.Time
		for id, st := range hs.streams {
			if at := st.lastAccessTime(); oldestID == "" || at.Before(oldest) {
				oldestID, oldest = id, at
			}
		}
		delete(hs.streams, oldestID)
	}
	st := &hlsStream{
		tenant: tenant, device: deviceID,
		notify: make(chan struct{}), inits: make(map[uint64][]byte),
		needKey: true, lastAccess: now, viewers: make(map[string]time.Time),
	}
	st.noteViewerLocked(viewer, now)
	hs.streams[deviceID] = st
	return st
}

func (st *hlsStream) noteViewerLocked(viewer []string, now time.Time) {
	if len(viewer) == 0 || viewer[0] == "" {
		return
	}
	if st.viewers == nil {
		st.viewers = make(map[string]time.Time)
	}
	st.viewers[viewer[0]] = now
	// 只留近期播放列表观看者，防 viewerId 轮换无限累积。
	for v, at := range st.viewers {
		if now.Sub(at) > hlsIdleTimeout {
			delete(st.viewers, v)
		}
	}
}

// get 取流不刷新访问时间：请求不存在的 init/segment 不能续命，
// 命中后由 handler touch。
func (hs *hlsStore) get(tenant, deviceID string, now time.Time) *hlsStream {
	hs.mu.Lock()
	st := hs.streams[deviceID]
	hs.mu.Unlock()
	if st == nil || st.tenant != tenant {
		return nil
	}
	return st
}

func (st *hlsStream) touch(now time.Time) {
	st.mu.Lock()
	st.lastAccess = now
	st.mu.Unlock()
}

// feed 把一帧 Annex-B 入段。切分规则见文件头；换 SPS/PPS（旋转/
// 分辨率变化）先关旧段、换 epoch+init、等新 IDR，播放列表以
// DISCONTINUITY+新 MAP 衔接，不拿旧配置解新帧。
func (st *hlsStream) feed(payload []byte, key bool, now time.Time) {
	sample, sps, pps := hlsFrameToSample(payload)
	if sample == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if sps != nil && pps != nil {
		k := hlsConfigKey(sps, pps)
		if k != st.spsKey {
			st.closeSegmentLocked()
			st.epoch++
			st.inits[st.epoch] = hlsBuildInitSegment(sps, pps)
			st.spsKey = k
			st.needKey = true
			st.discont = true
			st.pruneInitsLocked()
		}
	}
	if st.epoch == 0 {
		return // 无有效 SPS/PPS 建 init 前不入段，防 epoch 0 坏 MAP
	}
	if st.needKey && !key {
		return // 无参考帧的 delta 入段只会花屏，等 IDR
	}
	if len(st.pending) > 0 {
		gap := now.Sub(st.lastFrameAt)
		switch {
		case gap > 600*time.Millisecond:
			// 长间隔（采集暂停/路由切换）：先关段，时间线不硬凑；
			// 间隔过长标 discontinuity 让播放器重置缓冲。
			st.closeSegmentLocked()
			if gap > 1500*time.Millisecond {
				st.discont = true
			}
			if !key {
				st.needKey = true
				return
			}
		case key && now.Sub(st.pendSince) >= hlsSegmentTarget:
			st.closeSegmentLocked()
		}
	}
	if len(st.pending) == 0 {
		st.pendSince = now
	}
	st.pending = append(st.pending, hlsSample{data: sample, at: now, key: key})
	st.pendBytes += len(sample)
	st.needKey = false
	st.lastFrameAt = now
	if now.Sub(st.pendSince) >= hlsSegmentMax || st.pendBytes >= hlsPendingMaxBytes {
		st.closeSegmentLocked()
	}
}

// closeSegmentLocked 把 pending 封装成一片 fMP4 并进窗口。
// 样本时长按到达间隔推（钳制 8~500ms），末样本沿用上一间隔。
func (st *hlsStream) closeSegmentLocked() {
	if len(st.pending) == 0 {
		return
	}
	n := len(st.pending)
	durs := make([]uint32, n)
	var totalTicks uint64
	prev := uint32(hlsTimescale / 24)
	for i := 0; i < n; i++ {
		d := prev
		if i+1 < n {
			gap := st.pending[i+1].at.Sub(st.pending[i].at)
			if gap < 8*time.Millisecond {
				gap = 8 * time.Millisecond
			}
			if gap > 500*time.Millisecond {
				gap = 500 * time.Millisecond
			}
			d = uint32(gap.Seconds() * hlsTimescale)
			prev = d
		}
		durs[i] = d
		totalTicks += uint64(d)
	}
	data := hlsBuildMediaSegment(uint32(st.nextSeq+1), st.decodeAt, st.pending, durs)
	st.decodeAt += totalTicks
	st.segments = append(st.segments, hlsSegment{
		seq: st.nextSeq, epoch: st.epoch,
		dur: float64(totalTicks) / hlsTimescale, data: data,
		discontinuity: st.discont,
	})
	st.nextSeq++
	st.pending = nil
	st.pendBytes = 0
	st.discont = false
	// 窗口裁剪：片数与总字节双上限，至少留 2 片保播放连续。
	for len(st.segments) > hlsWindowSegments ||
		(len(st.segments) > 2 && st.windowBytesLocked() > hlsWindowMaxBytes) {
		st.segments = append([]hlsSegment(nil), st.segments[1:]...)
	}
	st.pruneInitsLocked()
	close(st.notify)
	st.notify = make(chan struct{})
}

func (st *hlsStream) windowBytesLocked() int {
	n := 0
	for _, seg := range st.segments {
		n += len(seg.data)
	}
	return n
}

// pruneInitsLocked 只留窗口内分片与当前 epoch 的 init，其余释放。
func (st *hlsStream) pruneInitsLocked() {
	keep := map[uint64]bool{st.epoch: true}
	for _, seg := range st.segments {
		keep[seg.epoch] = true
	}
	for e := range st.inits {
		if !keep[e] {
			delete(st.inits, e)
		}
	}
}

// maybeClosePending 播放列表轮询驱动关段：静止画面帧稀（2fps 保活）
// 时到达驱动切分不够，段龄到目标时长就关，保证播放列表持续更新。
func (st *hlsStream) maybeClosePending(now time.Time) {
	st.mu.Lock()
	if len(st.pending) > 0 && now.Sub(st.pendSince) >= hlsSegmentTarget {
		st.closeSegmentLocked()
	}
	st.mu.Unlock()
}

// waitFirstSegment 等首片就绪（上限 hlsFirstSegWait）：空播放列表
// 会让 AVPlayer 直接报错，宁可阻塞几秒等关键帧+首段。
func (st *hlsStream) waitFirstSegment() {
	deadline := time.Now().Add(hlsFirstSegWait)
	for {
		st.mu.Lock()
		if len(st.segments) > 0 {
			st.mu.Unlock()
			return
		}
		ch := st.notify
		st.mu.Unlock()
		remain := time.Until(deadline)
		if remain <= 0 {
			return
		}
		select {
		case <-ch:
		case <-time.After(remain):
			return
		}
	}
}

func (st *hlsStream) playlist(deviceID string) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n")
	mediaSeq := st.nextSeq
	if len(st.segments) > 0 {
		mediaSeq = st.segments[0].seq
	}
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", mediaSeq)
	dev := url.QueryEscape(deviceID)
	var prevEpoch uint64
	for i, seg := range st.segments {
		if i == 0 || seg.discontinuity || seg.epoch != prevEpoch {
			if i > 0 {
				b.WriteString("#EXT-X-DISCONTINUITY\n")
			}
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"init.mp4?device=%s&e=%d\"\n", dev, seg.epoch)
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\nseg-%d.m4s?device=%s\n", seg.dur, seg.seq, dev)
		prevEpoch = seg.epoch
	}
	return b.String()
}

func (st *hlsStream) segment(seq uint64) []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, seg := range st.segments {
		if seg.seq == seq {
			return seg.data
		}
	}
	return nil
}

func (st *hlsStream) init(epoch uint64) []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.inits[epoch]
}

// assertRoute 采集在跑时确保设备视频路由在 WS 并催关键帧：HLS
// 帧源是服务端 WS 分发，路由被 RTC 占走就断粮。节流重申同
// ensureSharedWsRoute 口径；发送走 goroutine 不阻塞播放列表请求
// （设备发送队列满时 SendFrame 会等，播放列表不能陪等）。
// hlsAssertRoute 返回本流当前是否可播（采集在跑且有活 HLS
// 观看者）；僵尸播放列表轮询返回 false，不抢路由不催帧。
func (s *Server) hlsAssertRoute(tenant, deviceID string, st *hlsStream, now time.Time) bool {
	info := s.hlsCaptureInfo(tenant, deviceID, st.viewerIDs())
	if !st.checkCapture(info, now) {
		return false
	}
	st.mu.Lock()
	route := now.Sub(st.lastRouteAt) >= hlsRouteEvery
	if route {
		st.lastRouteAt = now
	}
	key := st.wantKeyframeLocked(now) && now.Sub(st.lastKeyReq) >= hlsKeyframeEvery
	if key {
		st.lastKeyReq = now
	}
	st.mu.Unlock()
	if !route && !key {
		return true
	}
	go func() {
		if route {
			if send := s.capture().sendSharedWsRoute; send != nil {
				_ = send(deviceID) // route=ws + 关键帧（同队列保序）
				return
			}
		}
		if key && s.H != nil {
			_ = s.H.SendFrame(deviceID, map[string]any{
				"t": "cmd", "op": "screen_keyframe", "args": map[string]any{},
			})
		}
	}()
	return true
}

func (st *hlsStream) wantKeyframeLocked(now time.Time) bool {
	if st.needKey {
		return true
	}
	if len(st.pending) > 0 && now.Sub(st.pendSince) >= hlsSegmentTarget {
		return true
	}
	return !st.lastFrameAt.IsZero() && now.Sub(st.lastFrameAt) > 2*time.Second
}

// handleLiveHLS HLS 播放列表/init/分片统一入口（已过 withAuth，
// <video> 同源请求带会话 Cookie）。device 参数缺省用会话当前设备；
// 显式设备必须属本租户且未吊销，不跨租户取流。
func (s *Server) handleLiveHLS(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	deviceID := r.URL.Query().Get("device")
	if deviceID == "" {
		id, ok := s.currentDeviceID(sess)
		if !ok {
			writeErr(w, http.StatusNotFound, "no device")
			return
		}
		deviceID = id
	}
	if d, ok := s.St.DeviceByID(deviceID); !ok || d.TenantID != sess.TenantID || d.Revoked {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/live/hls/")
	now := time.Now()
	switch {
	case name == "playlist.m3u8":
		viewer := validViewerID(r.URL.Query().Get("viewerId"))
		st := s.hls().activate(sess.TenantID, deviceID, now, viewer)
		if s.hlsAssertRoute(sess.TenantID, deviceID, st, now) {
			st.maybeClosePending(now)
			st.waitFirstSegment()
			// 等首片期间段可能刚关，轮询驱动再关一次到龄段并催帧，
			// 让下一次轮询拿到更新的播放列表。
			st.maybeClosePending(time.Now())
			s.hlsAssertRoute(sess.TenantID, deviceID, st, time.Now())
		}
		// 未采集/presence 已过期：旧分片已被 checkCapture 失效，
		// 返回空播放列表，不先播停采前画面误报首帧。
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(st.playlist(deviceID)))
	case name == "init.mp4":
		epoch, err := strconv.ParseUint(r.URL.Query().Get("e"), 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad epoch")
			return
		}
		st := s.hls().get(sess.TenantID, deviceID, now)
		if st == nil || !st.checkCapture(s.hlsCaptureInfo(sess.TenantID, deviceID, st.viewerIDs()), now) || st.init(epoch) == nil {
			writeErr(w, http.StatusNotFound, "init gone")
			return
		}
		st.touch(now)
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(st.init(epoch))
	case strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".m4s"):
		seq, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".m4s"), 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad segment")
			return
		}
		st := s.hls().get(sess.TenantID, deviceID, now)
		if st == nil || !st.checkCapture(s.hlsCaptureInfo(sess.TenantID, deviceID, st.viewerIDs()), now) || st.segment(seq) == nil {
			writeErr(w, http.StatusNotFound, "segment gone")
			return
		}
		st.touch(now)
		w.Header().Set("Content-Type", "video/iso.segment")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(st.segment(seq))
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

// ---------- Annex-B / fMP4 封装（与前端 mse.js 同构，服务端版） ----------

func hlsParseNals(b []byte) [][]byte {
	var starts [][2]int
	for i := 0; i+3 <= len(b); {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			starts = append(starts, [2]int{i, 3})
			i += 3
		} else if i+4 <= len(b) && b[i] == 0 && b[i+1] == 0 && b[i+2] == 0 && b[i+3] == 1 {
			starts = append(starts, [2]int{i, 4})
			i += 4
		} else {
			i++
		}
	}
	nals := make([][]byte, 0, len(starts))
	for s, st := range starts {
		from := st[0] + st[1]
		to := len(b)
		if s+1 < len(starts) {
			to = starts[s+1][0]
		}
		if to > from {
			nals = append(nals, b[from:to])
		}
	}
	return nals
}

// hlsFrameToSample Annex-B 一帧转 AVCC sample 并回 SPS/PPS（拷贝，
// 原缓冲会被设备读循环复用）。无 slice 返回 sample=nil。
func hlsFrameToSample(b []byte) (sample, sps, pps []byte) {
	var slices [][]byte
	for _, nal := range hlsParseNals(b) {
		switch nal[0] & 31 {
		case 7:
			// SPS 至少含 profile/constraint/level 且长度须进 avcC
			// u16：短/超长 SPS 不采信，防建 init 越界 panic。
			if len(nal) >= 4 && len(nal) <= 65535 {
				sps = append([]byte(nil), nal...)
			}
		case 8:
			if len(nal) >= 1 && len(nal) <= 65535 {
				pps = append([]byte(nil), nal...)
			}
		case 1, 5:
			slices = append(slices, nal)
		}
	}
	if len(slices) == 0 {
		return nil, sps, pps
	}
	n := 0
	for _, nal := range slices {
		n += 4 + len(nal)
	}
	sample = make([]byte, 0, n)
	var lb [4]byte
	for _, nal := range slices {
		binary.BigEndian.PutUint32(lb[:], uint32(len(nal)))
		sample = append(sample, lb[:]...)
		sample = append(sample, nal...)
	}
	return sample, sps, pps
}

func hlsConfigKey(sps, pps []byte) string {
	h := fnv.New64a()
	h.Write(sps)
	h.Write(pps)
	return strconv.FormatUint(h.Sum64(), 16)
}

// hlsSpsSize 解析 SPS 宽高（Exp-Golomb，同 mse.js spsSize）；
// 失败回退 1280x720，播放器仍按码流实际尺寸解码。
func hlsSpsSize(sps []byte) (width, height int) {
	width, height = 1280, 720
	defer func() { _ = recover() }()
	var rbsp []byte
	for i := 1; i < len(sps); i++ {
		if i+2 < len(sps) && sps[i] == 0 && sps[i+1] == 0 && sps[i+2] == 3 {
			rbsp = append(rbsp, 0, 0)
			i += 2
		} else {
			rbsp = append(rbsp, sps[i])
		}
	}
	pos := 0
	bit := func() int {
		v := int(rbsp[pos>>3]>>(7-(pos&7))) & 1
		pos++
		return v
	}
	bits := func(n int) int {
		v := 0
		for k := 0; k < n; k++ {
			v = v*2 + bit()
		}
		return v
	}
	var ue func() int
	ue = func() int {
		z := 0
		for bit() == 0 {
			z++
			if z > 31 {
				panic("bad sps")
			}
		}
		return (1<<z - 1) + bits(z)
	}
	se := func() int {
		v := ue()
		if v&1 == 1 {
			return (v + 1) / 2
		}
		return -v / 2
	}
	profile := bits(8)
	bits(8)
	bits(8)
	ue()
	chroma := 1
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		chroma = ue()
		if chroma == 3 {
			bit()
		}
		ue()
		ue()
		bit()
		if bit() == 1 {
			n := 8
			if chroma == 3 {
				n = 12
			}
			for k := 0; k < n; k++ {
				if bit() == 1 {
					size := 64
					if k < 6 {
						size = 16
					}
					last, next := 8, 8
					for j := 0; j < size; j++ {
						if next != 0 {
							next = (last + se() + 256) % 256
						}
						last = next
						if last == 0 {
							last = 8
						}
					}
				}
			}
		}
	}
	ue()
	switch poc := ue(); poc {
	case 0:
		ue()
	case 1:
		bit()
		se()
		se()
		for c := ue(); c > 0; c-- {
			se()
		}
	}
	ue()
	bit()
	wMbs := ue() + 1
	hMap := ue() + 1
	frameMbsOnly := bit()
	if frameMbsOnly == 0 {
		bit()
	}
	bit()
	var cropL, cropR, cropT, cropB int
	if bit() == 1 {
		cropL, cropR, cropT, cropB = ue(), ue(), ue(), ue()
	}
	subW, subH := 1, 1
	if chroma == 1 || chroma == 2 {
		subW = 2
	}
	if chroma == 1 {
		subH = 2
	}
	cropUnitX, cropUnitY := subW, subH*(2-frameMbsOnly)
	if chroma == 0 {
		cropUnitX, cropUnitY = 1, 2-frameMbsOnly
	}
	width = wMbs*16 - (cropL+cropR)*cropUnitX
	height = (2-frameMbsOnly)*hMap*16 - (cropT+cropB)*cropUnitY
	if width > 0 && height > 0 && width <= 8192 && height <= 8192 {
		return width, height
	}
	return 1280, 720
}

func hlsBox(typ string, payload ...[]byte) []byte {
	n := 8
	for _, p := range payload {
		n += len(p)
	}
	out := make([]byte, 0, n)
	var lb [4]byte
	binary.BigEndian.PutUint32(lb[:], uint32(n))
	out = append(out, lb[:]...)
	out = append(out, typ...)
	for _, p := range payload {
		out = append(out, p...)
	}
	return out
}

func hlsFullBox(typ string, version byte, flags uint32, payload ...[]byte) []byte {
	head := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return hlsBox(typ, append([][]byte{head}, payload...)...)
}

func hlsU16(v int) []byte { return []byte{byte(v >> 8), byte(v)} }
func hlsU32(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}
func hlsU64(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return b[:]
}

var hlsMatrix = func() []byte {
	var out []byte
	for _, v := range []uint32{0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000} {
		out = append(out, hlsU32(v)...)
	}
	return out
}()

func hlsBuildInitSegment(sps, pps []byte) []byte {
	if len(sps) < 4 || len(sps) > 65535 || len(pps) < 1 || len(pps) > 65535 {
		return nil
	}
	width, height := hlsSpsSize(sps)
	avcC := hlsBox("avcC",
		[]byte{1, sps[1], sps[2], sps[3], 0xff, 0xe1},
		hlsU16(len(sps)), sps, []byte{1}, hlsU16(len(pps)), pps)
	avc1 := hlsBox("avc1",
		make([]byte, 6), hlsU16(1), hlsU16(0), hlsU16(0),
		hlsU32(0), hlsU32(0), hlsU32(0),
		hlsU16(width), hlsU16(height), hlsU32(0x00480000), hlsU32(0x00480000),
		hlsU32(0), hlsU16(1), make([]byte, 32), hlsU16(0x0018), hlsU16(0xffff), avcC)
	stbl := hlsBox("stbl",
		hlsFullBox("stsd", 0, 0, hlsU32(1), avc1),
		hlsFullBox("stts", 0, 0, hlsU32(0)),
		hlsFullBox("stsc", 0, 0, hlsU32(0)),
		hlsFullBox("stsz", 0, 0, hlsU32(0), hlsU32(0)),
		hlsFullBox("stco", 0, 0, hlsU32(0)))
	minf := hlsBox("minf",
		hlsFullBox("vmhd", 0, 1, hlsU16(0), hlsU16(0), hlsU16(0), hlsU16(0)),
		hlsBox("dinf", hlsFullBox("dref", 0, 0, hlsU32(1), hlsFullBox("url ", 0, 1))),
		stbl)
	mdia := hlsBox("mdia",
		hlsFullBox("mdhd", 0, 0, hlsU32(0), hlsU32(0), hlsU32(hlsTimescale), hlsU32(0), hlsU16(0x55c4), hlsU16(0)),
		hlsFullBox("hdlr", 0, 0, hlsU32(0), []byte("vide"), hlsU32(0), hlsU32(0), hlsU32(0), []byte("VideoHandler\x00")),
		minf)
	trak := hlsBox("trak",
		hlsFullBox("tkhd", 0, 3, hlsU32(0), hlsU32(0), hlsU32(1), hlsU32(0), hlsU32(0), hlsU32(0), hlsU32(0),
			hlsU16(0), hlsU16(0), hlsU16(0), hlsU16(0), hlsMatrix,
			hlsU32(uint32(width)<<16), hlsU32(uint32(height)<<16)),
		mdia)
	moov := hlsBox("moov",
		hlsFullBox("mvhd", 0, 0, hlsU32(0), hlsU32(0), hlsU32(1000), hlsU32(0),
			hlsU32(0x00010000), hlsU16(0x0100), hlsU16(0), hlsU32(0), hlsU32(0),
			hlsMatrix, make([]byte, 24), hlsU32(2)),
		trak,
		hlsBox("mvex", hlsFullBox("trex", 0, 0, hlsU32(1), hlsU32(1), hlsU32(0), hlsU32(0), hlsU32(0))))
	ftyp := hlsBox("ftyp", []byte("isom"), hlsU32(0x200), []byte("isom"), []byte("iso6"), []byte("avc1"), []byte("mp41"))
	return append(ftyp, moov...)
}

func hlsBuildMediaSegment(seq uint32, decodeAt uint64, samples []hlsSample, durs []uint32) []byte {
	trunSize := 8 + 4 + 4 + 4 + len(samples)*12
	moofSize := 8 + 16 + (8 + 16 + 20 + trunSize)
	trunParts := [][]byte{hlsU32(uint32(len(samples))), hlsU32(uint32(moofSize + 8))}
	for i, s := range samples {
		flags := uint32(0x01010000)
		if s.key {
			flags = 0x02000000
		}
		trunParts = append(trunParts, hlsU32(durs[i]), hlsU32(uint32(len(s.data))), hlsU32(flags))
	}
	moof := hlsBox("moof",
		hlsFullBox("mfhd", 0, 0, hlsU32(seq)),
		hlsBox("traf",
			hlsFullBox("tfhd", 0, 0x020000, hlsU32(1)),
			hlsFullBox("tfdt", 1, 0, hlsU64(decodeAt)),
			hlsFullBox("trun", 0, 0x701, trunParts...)))
	mdatParts := make([][]byte, len(samples))
	for i, s := range samples {
		mdatParts[i] = s.data
	}
	return append(moof, hlsBox("mdat", mdatParts...)...)
}
