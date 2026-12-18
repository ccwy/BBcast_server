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
	"context"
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
	hlsTimescale         = 90000
	hlsSegmentTarget     = 1 * time.Second
	hlsSegmentMax        = 1900 * time.Millisecond
	hlsWindowSegments    = 6
	hlsWindowMaxBytes    = 12 << 20
	hlsPendingMaxBytes   = 4 << 20
	hlsIdleTimeout       = 20 * time.Second
	hlsMaxStreams        = 16
	hlsKeyframeEvery     = 900 * time.Millisecond
	hlsRouteEvery        = 3 * time.Second
	hlsFirstSegWait      = 3 * time.Second
	hlsMaxFrameBytes     = 4 << 20 // 单帧上限：超限丢帧等关键帧，防单帧绕过内存上限
	hlsPendingMaxSamples = 240
	hlsMaxViewers        = 16
	hlsQueueSize         = 128
	hlsQueueMaxBytes     = 32 << 20 // tap 队列总字节上限（条数上限之外）
	hlsQueuePerDevice    = 8 << 20  // 单设备在队字节上限，防一台填满饿死其他
	hlsPerTenantStreams  = 8
	hlsMaxWaiters        = 4
	hlsEvictIdle         = 10 * time.Second // 满额淘汰/ viewer 表淘汰的闲置门槛
	hlsPlaylistMinEvery  = 300 * time.Millisecond
	hlsRetainedMax       = 4096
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
	keyStart      bool   // 首帧 IDR：窗口首段须独立可解
	discontBefore uint64 // 本段之前的 discontinuity 总数（DISCONTINUITY-SEQUENCE）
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
	captureSeq   uint64
	lastSPS      []byte // 最近 SPS/PPS（可分帧到达/config-only 更新）
	lastPPS      []byte
	lastEpochAt  time.Time
	discontTotal uint64
	waiters      int
	// dropGen/needKeyGen 入队侧丢帧代次屏障：丢帧（队列满/超限/
	// 超大帧）或 presence 失效在 worker 之外置 needKey 时递增
	// dropGen 并记 needKeyGen；job 带入队时 gen，只有 gen>=
	// needKeyGen 的 IDR（即丢帧之后入队的 IDR）能清 needKey，
	// 在途旧 IDR/delta 不得放行参考链已断的后续 delta 花屏。
	dropGen    uint64
	needKeyGen uint64
	// 播放列表限速缓存：同流最小间隔内重复轮询回缓存，不重复
	// activate/重申路由/催关键帧。
	plCache   string
	plCacheAt time.Time
}

type hlsJob struct {
	tenant, device string
	payload        []byte
	key            bool
	// seq 入队时采集会话序号（seqKnown=false 为直喂路径不核对）；
	// at 入队时刻，样本时间/gap/EXTINF 以此为准不被积压压缩；
	// gen 入队时丢帧代次；stream 入队时流对象，流已删/重建后
	// 在途旧 job 直接丢弃不混入新流。
	seq      uint64
	seqKnown bool
	at       time.Time
	gen      uint64
	stream   *hlsStream
}

// hlsRetained 流重建跨代保留的序号状态：同一 AVPlayer 会话看到
// MEDIA-SEQUENCE/tfdt 单调不回退、URI 不复用旧内容。
type hlsRetained struct {
	nextSeq, epoch, decodeAt, discontTotal uint64
	// init/spsKey/SPS/PPS 随 epoch 一并保留：重建后无 SPS/PPS 的
	// IDR 入段时 MAP 指向的 init 仍存在，不产恒 404 的坏 MAP。
	init   []byte
	spsKey string
	sps    []byte
	pps    []byte
	at     time.Time // 淘汰最旧 retained 的依据
}

type hlsStore struct {
	mu       sync.Mutex
	streams  map[string]*hlsStream // deviceID -> stream
	retained map[string]hlsRetained
	queue    chan hlsJob
	// queueBytes/queueDevBytes 队列在队字节记账（入队前预留、
	// worker 出队释放），与条数上限共同封顶 tap 内存。
	queueBytes    int
	queueDevBytes map[string]int
	// captureInfo 查采集模式/会话序号/HLS viewer 的 JS 租约到期；
	// nil 时（单测直喂）不做 presence/会话门控。
	captureInfo func(tenant, deviceID string, viewers []string) hlsCaptureInfo
}

// hlsCaptureInfo 一次采集状态核对结果。
type hlsCaptureInfo struct {
	mode          string
	seq           uint64
	presenceUntil time.Time // HLS viewer JS 观看租约最晚到期，零=无活观看者
	offline       bool      // 设备已离线：mode 是残留记录，不 served 旧段
}

// hlsStoreMu 保护 s.hlsStore 字段的写（hls 初始化）与读
// （hlsDropDevice 未用过 HLS 时不初始化）：裸读与 Once 内写竞态。
var hlsStoreMu sync.Mutex

// hls 返回 HLS 流存储（单例），首次调用时注册 hub 视频旁路。
func (s *Server) hls() *hlsStore {
	s.hlsOnce.Do(func() {
		store := &hlsStore{streams: make(map[string]*hlsStream), retained: make(map[string]hlsRetained), queue: make(chan hlsJob, hlsQueueSize), queueDevBytes: make(map[string]int)}
		store.captureInfo = s.hlsCaptureInfo
		hlsStoreMu.Lock()
		s.hlsStore = store
		hlsStoreMu.Unlock()
		// 封装 worker：tap 在 hub screenMu 内只拷贝入队，NAL 解析/
		// 关段/presence 核对全在 worker，不阻塞视频分发与设备读循环。
		go func() {
			for job := range store.queue {
				store.releaseQueue(job)
				store.feedJob(job)
			}
		}()
		if s.H != nil {
			s.H.SetVideoTap(store.enqueueFeed)
		}
		// 定时回收闲置流：停采离开后无帧无请求也要释放分片内存，
		// 不靠下一次 feed/activate 顺手清理。
		go func() {
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for now := range t.C {
				store.sweep(now)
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
	offline := !g.deviceOnline(deviceID)
	g.mu.Lock()
	defer g.mu.Unlock()
	info := hlsCaptureInfo{seq: g.captureSeq[deviceID], offline: offline}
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

// removeStreamLocked 删流并保留序号/init 状态供重建继承（调用方持 hs.mu）。
func (hs *hlsStore) removeStreamLocked(deviceID string, now time.Time) {
	st := hs.streams[deviceID]
	if st == nil {
		return
	}
	delete(hs.streams, deviceID)
	if hs.retained == nil {
		hs.retained = make(map[string]hlsRetained)
	}
	st.mu.Lock()
	hs.retained[deviceID] = hlsRetained{
		nextSeq: st.nextSeq, epoch: st.epoch, decodeAt: st.decodeAt, discontTotal: st.discontTotal,
		init: st.inits[st.epoch], spsKey: st.spsKey, sps: st.lastSPS, pps: st.lastPPS, at: now,
	}
	st.mu.Unlock()
	// 防设备 ID 轮换无界增长：超上限逐个淘汰最旧，不整体清空
	// 让全部在播会话序号回退。
	for len(hs.retained) > hlsRetainedMax {
		var oldestID string
		var oldest time.Time
		for id, r := range hs.retained {
			if oldestID == "" || r.at.Before(oldest) {
				oldestID, oldest = id, r.at
			}
		}
		delete(hs.retained, oldestID)
	}
}

// sweep 删除闲置超时的流（定时器与测试共用）。
func (hs *hlsStore) sweep(now time.Time) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for id, st := range hs.streams {
		if now.Sub(st.lastAccessTime()) > hlsIdleTimeout {
			hs.removeStreamLocked(id, now)
		}
	}
}

// dropDevice 删除设备时立即释放该设备 HLS 流与 retained（设备
// 已删不保留序号供重建；在队 job 由流对象核对丢弃、字节记账
// 由 worker 出队释放）。
func (hs *hlsStore) dropDevice(deviceID string) {
	hs.mu.Lock()
	delete(hs.streams, deviceID)
	delete(hs.retained, deviceID)
	hs.mu.Unlock()
}

// hlsDropDevice 删除设备时清 HLS 流与采集会话序号记录；未用过
// HLS 时不初始化 store/tap/sweep（store 字段读与初始化写同锁）。
func (s *Server) hlsDropDevice(deviceID string) {
	g := s.capture()
	g.mu.Lock()
	delete(g.captureSeq, deviceID)
	g.mu.Unlock()
	hlsStoreMu.Lock()
	store := s.hlsStore
	hlsStoreMu.Unlock()
	if store != nil {
		store.dropDevice(deviceID)
	}
}

// enqueueFeed hub tap 入口（screenMu 内）：拷贝前先核 presence/
// 采集会话（无活观看者/已停采不做无谓拷贝），再按队列总字节与
// 单设备在队字节预留后拷贝入队；超限丢帧置代次屏障等丢帧后
// 的下一 IDR，不阻塞分发。job 带入队时刻与采集会话序号。
func (hs *hlsStore) enqueueFeed(tenant, deviceID string, payload []byte, key bool) {
	now := time.Now()
	hs.mu.Lock()
	st := hs.streams[deviceID]
	hs.mu.Unlock()
	if st == nil || st.tenant != tenant {
		return
	}
	if len(payload) > hlsMaxFrameBytes {
		st.markDrop()
		return
	}
	job := hlsJob{tenant: tenant, device: deviceID, key: key, at: now, stream: st}
	if hs.captureInfo != nil {
		info := hs.captureInfo(tenant, deviceID, st.viewerIDs())
		job.seq, job.seqKnown = info.seq, true
		if !st.checkCapture(info, now) {
			return // 无活观看者/已停采：不拷贝不入队，旧片已失效
		}
	}
	job.gen = st.currentGen()
	if hs.queue == nil {
		job.payload = payload // 直喂：入段时拷贝，payload 仅本调用内有效
		hs.feedJob(job)
		return
	}
	hs.mu.Lock()
	if hs.streams[deviceID] != st {
		hs.mu.Unlock()
		return // 流已删/重建，旧帧不入新流
	}
	if hs.queueBytes+len(payload) > hlsQueueMaxBytes ||
		hs.queueDevBytes[deviceID]+len(payload) > hlsQueuePerDevice {
		hs.mu.Unlock()
		st.markDrop()
		return
	}
	if hs.queueDevBytes == nil {
		hs.queueDevBytes = make(map[string]int)
	}
	hs.queueBytes += len(payload)
	hs.queueDevBytes[deviceID] += len(payload)
	hs.mu.Unlock()
	job.payload = append([]byte(nil), payload...)
	select {
	case hs.queue <- job:
	default:
		hs.releaseQueue(job)
		st.markDrop()
	}
}

// releaseQueue worker 出队（或入队失败）释放队列字节记账。
func (hs *hlsStore) releaseQueue(job hlsJob) {
	hs.mu.Lock()
	hs.queueBytes -= len(job.payload)
	if hs.queueBytes < 0 {
		hs.queueBytes = 0
	}
	if n := hs.queueDevBytes[job.device] - len(job.payload); n > 0 {
		hs.queueDevBytes[job.device] = n
	} else {
		delete(hs.queueDevBytes, job.device)
	}
	hs.mu.Unlock()
}

// markDrop 入队侧丢帧：置 needKey 并推进代次屏障，只有丢帧后
// 入队的 IDR 能清 needKey（在途旧帧不清）。
func (st *hlsStream) markDrop() {
	st.mu.Lock()
	st.dropGen++
	st.needKeyGen = st.dropGen
	st.needKey = true
	st.mu.Unlock()
}

func (st *hlsStream) currentGen() uint64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.dropGen
}

// feed 直喂入口（单测/无队列）：只喂已激活的流。
func (hs *hlsStore) feed(tenant, deviceID string, payload []byte, key bool) {
	now := time.Now()
	hs.mu.Lock()
	st := hs.streams[deviceID]
	hs.mu.Unlock()
	if st == nil || st.tenant != tenant {
		return
	}
	hs.feedJob(hlsJob{tenant: tenant, device: deviceID, payload: payload, key: key,
		at: now, gen: st.currentGen(), stream: st})
}

// feedJob worker 处理一帧：流已删/重建、观看者离开、采集会话
// 序号与入队时不一致（停采前帧混入重开后会话）一律丢弃；
// presence 按处理时刻核对，样本时间用入队时刻。
func (hs *hlsStore) feedJob(job hlsJob) {
	now := time.Now()
	hs.mu.Lock()
	st := hs.streams[job.device]
	if st != nil && st == job.stream && now.Sub(st.lastAccessTime()) > hlsIdleTimeout {
		// 观看者已离开：删流释放内存，不再封装没人看的画面。
		hs.removeStreamLocked(job.device, now)
		st = nil
	}
	hs.mu.Unlock()
	if st == nil || st != job.stream || st.tenant != job.tenant {
		return
	}
	if hs.captureInfo != nil {
		info := hs.captureInfo(job.tenant, job.device, st.viewerIDs())
		if job.seqKnown && info.seq != job.seq {
			st.checkCapture(info, now) // 失效旧片并对齐新会话序号
			return
		}
		// 核对与入段同一临界区：停采重开/presence 过期瞬间旧帧
		// 不混入新会话。
		st.feedChecked(info, job.payload, job.key, job.at, now, job.gen)
		return
	}
	st.feedGen(job.payload, job.key, job.at, job.gen)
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
	return st.checkCaptureLocked(info, now)
}

func (st *hlsStream) checkCaptureLocked(info hlsCaptureInfo, now time.Time) bool {
	if info.seq != st.captureSeq {
		// 会话切换靠 job 序号核对丢旧帧，不推进代次屏障：
		// 新会话已入队的 IDR 仍可清 needKey 起段。
		st.resetContentLocked(false)
		st.captureSeq = info.seq
	}
	if info.offline || (info.mode != "screen" && info.mode != "virtual") ||
		!info.presenceUntil.After(now) {
		// 同会话失效（停采/presence 过期）：推进代次屏障，
		// 在途旧帧不得在恢复后清 needKey 放行花屏。
		st.resetContentLocked(true)
		return false
	}
	return true
}

// feedChecked presence/会话核对与入段原子完成（同一 st.mu）；
// sampleAt 为入队时刻（样本时间），checkNow 为处理时刻（presence）。
func (st *hlsStream) feedChecked(info hlsCaptureInfo, payload []byte, key bool, sampleAt, checkNow time.Time, gen uint64) {
	sample, sps, pps, idr := hlsFrameToSample(payload)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.checkCaptureLocked(info, checkNow) {
		return
	}
	st.feedSampleLocked(sample, sps, pps, idr, key, sampleAt, gen)
}

// resetContentLocked 失效旧分片/待封装帧（停采、重开、presence
// 丢失）：seq/tfdt 保持单调，下一片带 discontinuity 衔接。
func (st *hlsStream) resetContentLocked(barrier bool) {
	st.segments = nil
	st.pending = nil
	st.pendBytes = 0
	st.pendSince = time.Time{}
	st.lastFrameAt = time.Time{}
	st.needKey = true
	st.discont = true
	st.plCache = ""
	if barrier {
		st.dropGen++
		st.needKeyGen = st.dropGen
	}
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
			hs.removeStreamLocked(id, now)
		}
	}
	if st := hs.streams[deviceID]; st != nil && st.tenant == tenant {
		st.mu.Lock()
		st.lastAccess = now
		st.noteViewerLocked(viewer, now)
		st.mu.Unlock()
		return st
	}
	if st := hs.streams[deviceID]; st != nil {
		hs.removeStreamLocked(deviceID, now) // 设备换租户残留
		delete(hs.retained, deviceID)        // 旧租户序号/init 不继承给新租户
	}
	tenantStreams := 0
	for _, st := range hs.streams {
		if st.tenant == tenant {
			tenantStreams++
		}
	}
	if len(hs.streams) >= hlsMaxStreams || tenantStreams >= hlsPerTenantStreams {
		// 满额只淘汰同租户已闲置（>10 秒未访问）且 presence
		// 已失效的最旧流：不跨租户淘汰（否则单租户可绕过
		// per-tenant 上限挤掉他人），presence 活着不淘汰；
		// 无可淘汰时返回 nil 让 handler 503。
		var oldestID string
		var oldest time.Time
		for id, st := range hs.streams {
			if st.tenant != tenant {
				continue
			}
			at := st.lastAccessTime()
			if now.Sub(at) <= hlsEvictIdle || (oldestID != "" && !at.Before(oldest)) {
				continue
			}
			if hs.captureInfo != nil &&
				hs.captureInfo(tenant, id, st.viewerIDs()).presenceUntil.After(now) {
				continue
			}
			oldestID, oldest = id, at
		}
		if oldestID == "" {
			return nil
		}
		hs.removeStreamLocked(oldestID, now)
	}
	st := &hlsStream{
		tenant: tenant, device: deviceID,
		notify: make(chan struct{}), inits: make(map[uint64][]byte),
		needKey: true, lastAccess: now, viewers: make(map[string]time.Time),
	}
	if r, ok := hs.retained[deviceID]; ok {
		delete(hs.retained, deviceID)
		st.nextSeq, st.epoch, st.decodeAt, st.discontTotal = r.nextSeq, r.epoch, r.decodeAt, r.discontTotal
		st.discont = true
		if r.epoch > 0 && len(r.init) > 0 {
			st.inits[r.epoch] = r.init
			st.spsKey, st.lastSPS, st.lastPPS = r.spsKey, r.sps, r.pps
		}
		// retained epoch 无 init 时不恢复 spsKey：入段守卫挡住
		// 无 init 的段，等带 SPS/PPS 的帧换新 epoch 建 init。
	}
	st.noteViewerLocked(viewer, now)
	hs.streams[deviceID] = st
	return st
}

// noteViewerLocked 登记 HLS 观看者，返回是否登记成功。表满时
// 只淘汰闲置超门槛的最旧者；全是近期活跃真观看者时拒绝登记
// 新 viewer，不让伪造 viewerId 挤掉真观看者。
func (st *hlsStream) noteViewerLocked(viewer []string, now time.Time) bool {
	if len(viewer) == 0 || viewer[0] == "" {
		return false
	}
	if st.viewers == nil {
		st.viewers = make(map[string]time.Time)
	}
	// 先 prune 再入表并封顶：viewerId 轮换不能无限膨胀/放大每帧扫描。
	for v, at := range st.viewers {
		if now.Sub(at) > hlsIdleTimeout {
			delete(st.viewers, v)
		}
	}
	if _, ok := st.viewers[viewer[0]]; !ok && len(st.viewers) >= hlsMaxViewers {
		var oldestV string
		var oldest time.Time
		for v, at := range st.viewers {
			if oldestV == "" || at.Before(oldest) {
				oldestV, oldest = v, at
			}
		}
		if now.Sub(oldest) <= hlsEvictIdle {
			return false
		}
		delete(st.viewers, oldestV)
	}
	st.viewers[viewer[0]] = now
	return true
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

// feed 把一帧 Annex-B 入段（直喂/单测路径；worker 走 feedChecked）。
func (st *hlsStream) feed(payload []byte, key bool, now time.Time) {
	st.feedGen(payload, key, now, st.currentGen())
}

func (st *hlsStream) feedGen(payload []byte, key bool, now time.Time, gen uint64) {
	sample, sps, pps, idr := hlsFrameToSample(payload)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.feedSampleLocked(sample, sps, pps, idr, key, now, gen)
}

// feedSampleLocked 入段核心（调用方持 st.mu）。切分规则见文件头；
// 换 SPS/PPS 先关旧段、换 epoch+init、等新 IDR。强制关段后
// needKey：下一段必须 IDR 起头独立可解，不产 delta 起头段。
func (st *hlsStream) feedSampleLocked(sample, sps, pps []byte, idr, key bool, now time.Time, gen uint64) {
	// key 标志与 IDR NAL 核对：误标 delta 不清 needKey，误标 key
	// 的 IDR 仍放行。
	key = idr
	if sps != nil {
		st.lastSPS = sps
	}
	if pps != nil {
		st.lastPPS = pps
	}
	if st.lastSPS != nil && st.lastPPS != nil {
		k := hlsConfigKey(st.lastSPS, st.lastPPS)
		if k != st.spsKey {
			// epoch 变化限频：异常设备交替 SPS 不能每帧建 init 放大 CPU。
			if st.spsKey == "" || now.Sub(st.lastEpochAt) >= 500*time.Millisecond {
				st.closeSegmentLocked()
				st.epoch++
				st.inits[st.epoch] = hlsBuildInitSegment(st.lastSPS, st.lastPPS)
				st.spsKey = k
				st.lastEpochAt = now
				st.needKey = true
				st.discont = true
				st.pruneInitsLocked()
			}
		}
	}
	if sample == nil {
		return // config-only 帧已更新 SPS/PPS 缓存
	}
	if len(sample) > hlsMaxFrameBytes {
		st.needKey = true
		return
	}
	if len(st.inits[st.epoch]) == 0 {
		st.needKey = true
		return // 无 init 不入段（epoch 0/重建继承 epoch 无 init），防坏 MAP 恒 404
	}
	if st.needKey && !(key && gen >= st.needKeyGen) {
		// 无参考帧的 delta 入段只会花屏；丢帧屏障前的在途
		// IDR 同样不清 needKey，等丢帧后入队的 IDR。
		return
	}
	if len(st.pending) > 0 {
		gap := now.Sub(st.lastFrameAt)
		switch {
		case gap > 600*time.Millisecond:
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
		case st.pendingDurLocked(now) >= hlsSegmentMax:
			// 累计时长到上限先关段，保证 EXTINF 不超 TARGETDURATION。
			st.closeSegmentLocked()
			if !key {
				st.needKey = true
				return
			}
		}
	}
	if len(st.pending) >= hlsPendingMaxSamples || st.pendBytes+len(sample) > hlsPendingMaxBytes {
		st.closeSegmentLocked()
		if !key {
			st.needKey = true
			return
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
		st.needKey = true // 强制关段：下一段等 IDR 起头
	}
}

// pendingDurLocked 估算 pending 已累计时长（到达间隔钳制口径）。
func (st *hlsStream) pendingDurLocked(now time.Time) time.Duration {
	if len(st.pending) == 0 {
		return 0
	}
	d := now.Sub(st.pending[0].at)
	if d < 0 {
		return 0
	}
	return d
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
	// EXTINF 硬上限：钳制后总时长仍超 TARGETDURATION 时按比例
	// 压样本时长（突发到达 8ms 钳制累积），不违 HLS 约束。
	if maxTicks := uint64(hlsSegmentMax.Seconds() * hlsTimescale); totalTicks > maxTicks {
		for i := range durs {
			durs[i] = uint32(uint64(durs[i]) * maxTicks / totalTicks)
			if durs[i] == 0 {
				durs[i] = 1
			}
		}
		totalTicks = maxTicks
	}
	data := hlsBuildMediaSegment(uint32(st.nextSeq+1), st.decodeAt, st.pending, durs)
	keyStart := len(st.pending) > 0 && st.pending[0].key
	st.decodeAt += totalTicks
	if len(data) <= hlsWindowMaxBytes {
		seg := hlsSegment{
			seq: st.nextSeq, epoch: st.epoch,
			dur: float64(totalTicks) / hlsTimescale, data: data,
			discontinuity: st.discont, keyStart: keyStart,
			discontBefore: st.discontTotal,
		}
		if st.discont {
			st.discontTotal++
		}
		st.segments = append(st.segments, seg)
	} else {
		st.needKey = true // 单段超窗口上限不入窗，防内存绕过
	}
	st.nextSeq++
	st.pending = nil
	st.pendBytes = 0
	st.discont = false
	// 窗口裁剪：片数与总字节双上限（至少留 1 片）；首段须 IDR
	// 起头，后面有 keyStart 段时裁掉不可独立解的 delta 起头段。
	for len(st.segments) > hlsWindowSegments ||
		(len(st.segments) > 1 && st.windowBytesLocked() > hlsWindowMaxBytes) {
		st.segments = append([]hlsSegment(nil), st.segments[1:]...)
	}
	for len(st.segments) > 1 && !st.segments[0].keyStart {
		hasKey := false
		for _, seg := range st.segments[1:] {
			if seg.keyStart {
				hasKey = true
				break
			}
		}
		if !hasKey {
			break
		}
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
		st.needKey = true // 轮询驱动强制关段：下一段等 IDR 起头
	}
	st.mu.Unlock()
}

// waitFirstSegment 等首片就绪（上限 hlsFirstSegWait）：空播放列表
// 会让 AVPlayer 直接报错，宁可阻塞几秒等关键帧+首段。响应请求
// 取消、等待者封顶、等待期间到龄自动关段（静止单帧不多等）。
func (st *hlsStream) waitFirstSegment(ctx context.Context) {
	st.mu.Lock()
	if len(st.segments) > 0 || st.waiters >= hlsMaxWaiters {
		st.mu.Unlock()
		return
	}
	st.waiters++
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		st.waiters--
		st.mu.Unlock()
	}()
	deadline := time.Now().Add(hlsFirstSegWait)
	for {
		now := time.Now()
		st.maybeClosePending(now)
		st.mu.Lock()
		if len(st.segments) > 0 {
			st.mu.Unlock()
			return
		}
		ch := st.notify
		pendSince := st.pendSince
		st.mu.Unlock()
		remain := time.Until(deadline)
		if remain <= 0 {
			return
		}
		wait := remain
		if !pendSince.IsZero() {
			if d := time.Until(pendSince.Add(hlsSegmentTarget)); d > 0 && d < wait {
				wait = d
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ch:
		case <-time.After(wait):
		}
	}
}

// seqsLocked 当前播放列表序号（空窗时用 nextSeq/discontTotal，
// 不回退硬编码 0 让 AVPlayer 会话序号倒退）。
func (st *hlsStream) seqsLocked() (mediaSeq, discontSeq uint64) {
	if len(st.segments) > 0 {
		return st.segments[0].seq, st.segments[0].discontBefore
	}
	return st.nextSeq, st.discontTotal
}

func hlsEmptyPlaylist(mediaSeq, discontSeq uint64) string {
	return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", mediaSeq, discontSeq)
}

// emptyPlaylist 空/失效播放列表：序号取流当前值，无流取 retained。
func (hs *hlsStore) emptyPlaylist(deviceID string) string {
	hs.mu.Lock()
	st := hs.streams[deviceID]
	r, hasRetained := hs.retained[deviceID]
	hs.mu.Unlock()
	if st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		return hlsEmptyPlaylist(st.seqsLocked())
	}
	if hasRetained {
		return hlsEmptyPlaylist(r.nextSeq, r.discontTotal)
	}
	return hlsEmptyPlaylist(0, 0)
}

func (st *hlsStream) emptyPlaylist() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return hlsEmptyPlaylist(st.seqsLocked())
}

// playlistCacheHit 限速缓存命中：同流最小间隔内的重复轮询回
// 缓存（AVPlayer 正常约 1 秒轮询不受影响）；命中仍续命并登记
// 观看者。会话序号已变化不回旧缓存。
func (st *hlsStream) playlistCacheHit(viewer string, seq uint64, now time.Time) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.plCache == "" || st.captureSeq != seq || now.Sub(st.plCacheAt) >= hlsPlaylistMinEvery {
		return "", false
	}
	st.lastAccess = now
	st.noteViewerLocked([]string{viewer}, now)
	return st.plCache, true
}

func (st *hlsStream) setPlaylistCache(pl string, now time.Time) {
	st.mu.Lock()
	st.plCache, st.plCacheAt = pl, now
	st.mu.Unlock()
}

func (st *hlsStream) playlist(deviceID string) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.playlistLocked(deviceID)
}

func (st *hlsStream) playlistLocked(deviceID string) string {
	var b strings.Builder
	target := 2
	for _, seg := range st.segments {
		if int(seg.dur+0.999) > target {
			target = int(seg.dur + 0.999)
		}
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:%d\n", target)
	mediaSeq, discontSeq := st.seqsLocked()
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", mediaSeq, discontSeq)
	dev := url.QueryEscape(deviceID)
	var prevEpoch uint64
	for i, seg := range st.segments {
		if i == 0 || seg.discontinuity || seg.epoch != prevEpoch {
			if seg.discontinuity || (i > 0 && seg.epoch != prevEpoch) {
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

// playlistChecked/segmentChecked/initChecked 核对与取数据同一
// 临界区，只取一次：停采/裁剪竞态不返回空 200/旧数据。
func (st *hlsStream) playlistChecked(info hlsCaptureInfo, now time.Time, deviceID string) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.checkCaptureLocked(info, now) {
		return "", false
	}
	return st.playlistLocked(deviceID), true
}

func (st *hlsStream) segmentChecked(info hlsCaptureInfo, now time.Time, seq uint64) []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.checkCaptureLocked(info, now) {
		return nil
	}
	for _, seg := range st.segments {
		if seg.seq == seq {
			return seg.data
		}
	}
	return nil
}

func (st *hlsStream) initChecked(info hlsCaptureInfo, now time.Time, epoch uint64) []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.checkCaptureLocked(info, now) {
		return nil
	}
	return st.inits[epoch]
}

// assertRoute 采集在跑时确保设备视频路由在 WS 并催关键帧：HLS
// 帧源是服务端 WS 分发，路由被 RTC 占走就断粮。节流重申同
// ensureSharedWsRoute 口径；发送走 goroutine 不阻塞播放列表请求
// （设备发送队列满时 SendFrame 会等，播放列表不能陪等）。
// hlsAssertRoute 返回本流当前是否可播（采集在跑且有活 HLS
// 观看者）；僵尸播放列表轮询返回 false，不抢路由不催帧。
func (s *Server) hlsAssertRoute(tenant, deviceID string, st *hlsStream, now time.Time, viewer string) bool {
	// 带上请求者本人 viewer：viewer 表满被拒登记的真观看者
	// 仍以自己活租约通过核对，不借用他人租约。
	info := s.hlsCaptureInfo(tenant, deviceID, append(st.viewerIDs(), viewer))
	if !st.checkCapture(info, now) {
		return false
	}
	st.mu.Lock()
	// 只在断粮时重申路由：帧正稳定经 WS 到达时不周期性强制
	// route+IDR（码率尖峰/压制 RTC）；无帧/等关键帧才断言。
	starving := st.needKey || st.lastFrameAt.IsZero() || now.Sub(st.lastFrameAt) > 2*time.Second
	route := starving && now.Sub(st.lastRouteAt) >= hlsRouteEvery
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
				if err := send(deviceID); err != nil {
					// 失败清节流，下轮轮询重试（同 ensureSharedWsRoute 口径）
					st.mu.Lock()
					st.lastRouteAt = time.Time{}
					st.mu.Unlock()
				}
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

// hlsWriteBody 写 HLS 响应：HEAD 只回头（含 Content-Length）不回 body。
func hlsWriteBody(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(body)
}

func hlsWriteErr(w http.ResponseWriter, r *http.Request, status int, reason string) {
	if r.Method == http.MethodHead {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		return
	}
	writeErr(w, status, reason)
}

// handleLiveHLS HLS 播放列表/init/分片统一入口（已过 withAuth，
// <video> 同源请求带会话 Cookie）。device 参数缺省用会话当前设备；
// 显式设备必须属本租户且未吊销，不跨租户取流。
func (s *Server) handleLiveHLS(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	// HEAD 与 GET 同路径正常处理（状态/头与 GET 一致），只在
	// 写出时抑制 body，不再恒 200。
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hlsWriteErr(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	deviceID := r.URL.Query().Get("device")
	if deviceID == "" {
		id, ok := s.currentDeviceID(sess)
		if !ok {
			hlsWriteErr(w, r, http.StatusNotFound, "no device")
			return
		}
		deviceID = id
	}
	if d, ok := s.St.DeviceByID(deviceID); !ok || d.TenantID != sess.TenantID || d.Revoked {
		hlsWriteErr(w, r, http.StatusNotFound, "no device")
		return
	}
	if !s.pipelineEnabled("media") {
		hlsWriteErr(w, r, http.StatusServiceUnavailable, "media pipeline disabled")
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/live/hls/")
	now := time.Now()
	switch {
	case name == "playlist.m3u8":
		viewer := validViewerID(r.URL.Query().Get("viewerId"))
		// presence 只认请求自带 viewerId 的 JS 观看租约：无
		// viewerId/未知 viewerId 不借用流上真观看者的活租约
		// （真观看者先经 capture_join 登记租约再请求播放列表）。
		// 先核 presence/采集再 activate：僵尸轮询不建流、不续命、不占槽。
		viewers := []string{}
		if viewer != "" {
			viewers = []string{viewer}
		}
		info := s.hlsCaptureInfo(sess.TenantID, deviceID, viewers)
		active := !info.offline && (info.mode == "screen" || info.mode == "virtual") && info.presenceUntil.After(now)
		if !active {
			// 仅当流自身观看者也全部失效才失效旧分片：无
			// viewerId 的轮询不能打掉真观看者正在看的流。
			if existing := s.hls().get(sess.TenantID, deviceID, now); existing != nil {
				sInfo := s.hlsCaptureInfo(sess.TenantID, deviceID, existing.viewerIDs())
				if sInfo.offline || (sInfo.mode != "screen" && sInfo.mode != "virtual") ||
					!sInfo.presenceUntil.After(now) {
					existing.checkCapture(sInfo, now)
				}
			}
			hlsWriteBody(w, r, "application/vnd.apple.mpegurl", []byte(s.hls().emptyPlaylist(deviceID)))
			return
		}
		// 同流最小间隔内重复轮询回缓存限速，不重复重申路由/催帧。
		if existing := s.hls().get(sess.TenantID, deviceID, now); existing != nil {
			if pl, hit := existing.playlistCacheHit(viewer, info.seq, now); hit {
				hlsWriteBody(w, r, "application/vnd.apple.mpegurl", []byte(pl))
				return
			}
		}
		st := s.hls().activate(sess.TenantID, deviceID, now, viewer)
		if st == nil {
			hlsWriteErr(w, r, http.StatusServiceUnavailable, "too many HLS streams")
			return
		}
		if s.hlsAssertRoute(sess.TenantID, deviceID, st, now, viewer) {
			st.maybeClosePending(now)
			st.waitFirstSegment(r.Context())
			st.maybeClosePending(time.Now())
			s.hlsAssertRoute(sess.TenantID, deviceID, st, time.Now(), viewer)
		}
		pl, ok := st.playlistChecked(s.hlsCaptureInfo(sess.TenantID, deviceID, append(st.viewerIDs(), viewer)), time.Now(), deviceID)
		if !ok {
			pl = st.emptyPlaylist()
		} else {
			st.setPlaylistCache(pl, time.Now())
		}
		hlsWriteBody(w, r, "application/vnd.apple.mpegurl", []byte(pl))
	case name == "init.mp4":
		epoch, err := strconv.ParseUint(r.URL.Query().Get("e"), 10, 64)
		if err != nil {
			hlsWriteErr(w, r, http.StatusBadRequest, "bad epoch")
			return
		}
		st := s.hls().get(sess.TenantID, deviceID, now)
		var data []byte
		if st != nil {
			data = st.initChecked(s.hlsCaptureInfo(sess.TenantID, deviceID, st.viewerIDs()), now, epoch)
		}
		if data == nil {
			hlsWriteErr(w, r, http.StatusNotFound, "init gone")
			return
		}
		st.touch(now)
		hlsWriteBody(w, r, "video/mp4", data)
	case strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".m4s"):
		seq, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".m4s"), 10, 64)
		if err != nil {
			hlsWriteErr(w, r, http.StatusBadRequest, "bad segment")
			return
		}
		st := s.hls().get(sess.TenantID, deviceID, now)
		var data []byte
		if st != nil {
			data = st.segmentChecked(s.hlsCaptureInfo(sess.TenantID, deviceID, st.viewerIDs()), now, seq)
		}
		if data == nil {
			hlsWriteErr(w, r, http.StatusNotFound, "segment gone")
			return
		}
		st.touch(now)
		hlsWriteBody(w, r, "video/iso.segment", data)
	default:
		hlsWriteErr(w, r, http.StatusNotFound, "not found")
	}
}

// ---------- Annex-B / fMP4 封装（与前端 mse.js 同构，服务端版） ----------

// hlsFrameToSample Annex-B 一帧转 AVCC sample 并回 SPS/PPS 与是否
// IDR（拷贝，原缓冲会被设备读循环复用）。流式扫描不建全量
// starts/nals 切片，NAL 数封顶防异常帧放大内存/CPU。
// 无 slice 返回 sample=nil（config-only 帧仍回 SPS/PPS）。
func hlsFrameToSample(b []byte) (sample, sps, pps []byte, idr bool) {
	const maxNals = 4096
	var slices [][]byte
	nalCount := 0
	emit := func(nal []byte) {
		if len(nal) == 0 {
			return
		}
		nalCount++
		switch nal[0] & 31 {
		case 7:
			if len(nal) >= 4 && len(nal) <= 65535 {
				sps = append([]byte(nil), nal...)
			}
		case 8:
			if len(nal) >= 1 && len(nal) <= 65535 {
				pps = append([]byte(nil), nal...)
			}
		case 5:
			idr = true
			slices = append(slices, nal)
		case 1:
			slices = append(slices, nal)
		}
	}
	start := -1
	for i := 0; i+3 <= len(b) && nalCount <= maxNals; {
		sc := 0
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			sc = 3
		} else if i+4 <= len(b) && b[i] == 0 && b[i+1] == 0 && b[i+2] == 0 && b[i+3] == 1 {
			sc = 4
		}
		if sc == 0 {
			i++
			continue
		}
		if start >= 0 {
			emit(b[start:i])
		}
		i += sc
		start = i
	}
	if start >= 0 && nalCount <= maxNals {
		emit(b[start:])
	}
	if nalCount > maxNals || len(slices) == 0 {
		return nil, sps, pps, idr
	}
	n := 0
	for _, nal := range slices {
		n += 4 + len(nal)
	}
	if n > hlsMaxFrameBytes {
		return nil, sps, pps, idr
	}
	sample = make([]byte, 0, n)
	var lb [4]byte
	for _, nal := range slices {
		binary.BigEndian.PutUint32(lb[:], uint32(len(nal)))
		sample = append(sample, lb[:]...)
		sample = append(sample, nal...)
	}
	return sample, sps, pps, idr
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
