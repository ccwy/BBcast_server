package httpserver

import (
	"encoding/json"
	"log"
	"time"
)

// 多浏览器共享实时画面：同一用户 A/B 两个浏览器同开一台设备，A 开启
// 实时屏幕/看屏/虚拟屏后，B 打开实时画面应直接播放并可控制；任一浏览器
// 点停止都是真停设备采集，全部浏览器同步停，不是引用计数离开。
//
// 媒体帧本身已由 hub 按设备分发给全部 live 页浏览器（FanoutBinaryFrame），
// 这里补三件事：
//  1. 观看者租约：前端 live 页实例带 viewerId，start/join 登记并周期续租，
//     只用于计数显示与幽灵清理（浏览器崩溃后过期自动消失），不阻塞停止；
//  2. capture_share 状态广播：模式/音频/观看者数变化时通知全部 live 页，
//     后打开的浏览器据此自动接管播放（不重复下发 start 重启采集），
//     模式被另一端切换/停止时本页同步；
//  3. liveBrowsers 计数：设备 RTC 是单会话，多于一个 live 页时前端强制
//     走 WS 分发（见 live.js），否则视频只进 A 的 DataChannel、B 无画面。

// viewerLeaseTTL 观看者租约时长：前端观看期间每 15 秒续租一次
// （capture_join / audio start join / camera preview on 同朝向 join），
// 连续 3 次没续租视为已离开，计数与幽灵清理按过期处理。
const viewerLeaseTTL = 45 * time.Second

// pruneViewerLeases 删除已过期的观看者租约（调用方持对应状态锁）。
func pruneViewerLeases(m map[string]time.Time, now time.Time) {
	for viewer, expires := range m {
		if !now.Before(expires) {
			delete(m, viewer)
		}
	}
}

// pruneViewers 清理采集观看者与音频观看者的过期租约：每浏览器独立
// 租期自动续约，冻结/被清理无法续约到期只清本人，不影响其他浏览器；
// 全部到期由租约定时器（leaseFire）停对应采集。这里是 join/快照时的
// 同步兜底，不再只靠前端轮询触发。
func (st *captureState) pruneViewers(now time.Time) {
	pruneViewerLeases(st.viewers, now)
	pruneViewerLeases(st.audioViewers, now)
}

// captureShare 是发给 live 页的共享采集状态帧。
type captureShare struct {
	Type  string `json:"type"`
	Mode  string `json:"mode"` // screen / shot / virtual，空=未采集
	Audio bool   `json:"audio"`
	// ServerRecording 服务端录音进行中（占用同一路音频）：录音开始/停止
	// 都广播，live 页据此知道 audio=true 是录音在采、监听 join 不重启；
	// 录音停但仍有监听观看者时 audio 保持 true、仅本字段变 false。
	ServerRecording bool `json:"serverRecording"`
	// AudioSource 当前音频来源（actualSource/请求 source/录音 source，
	// 见 captureState.audioSource）：后打开浏览器据此同步来源下拉，
	// 音频未在采时恒空串（字段恒在，前端不用猜缺失语义）。
	AudioSource  string `json:"audioSource"`
	AudioGen     uint64 `json:"audioGen"`
	Viewers      int    `json:"viewers"`
	AudioViewers int    `json:"audioViewers"`
	LiveBrowsers int    `json:"liveBrowsers"`
}

// shareSnapshotLocked 在 guard 锁内组装快照（liveBrowsers 走 hub 自己的锁，
// 与 guard 锁无反序：hub 方法不回调 guard）。计数前先 prune 过期租约。
func (s *Server) shareSnapshotLocked(tenant, deviceID string, st *captureState, now time.Time) captureShare {
	sh := captureShare{Type: "capture_share"}
	if s.H != nil {
		sh.LiveBrowsers = s.H.BrowserCountPages(tenant, deviceID, "live")
	}
	// 租户不符的残留记录不外泄模式/计数（设备换租户后旧记录未清时）。
	if st != nil && st.tenant == tenant {
		st.pruneViewers(now)
		sh.Mode = st.mode
		sh.Audio = st.audio
		sh.AudioGen = st.audioGen
		sh.ServerRecording = st.serverRec
		if st.audio {
			sh.AudioSource = st.audioSource
		}
		sh.Viewers = len(st.viewers)
		sh.AudioViewers = len(st.audioViewers)
	}
	return sh
}

// sharedWsRouteReassert 多人共享时重申 WS 路由+催关键帧的节流间隔：
// 广播/续租（每浏览器 15 秒）触发核对，距上次下发超过该间隔就重申。
// 一次性下发会被随后就绪的 A 端 RTC ctl 切回 RTC 覆盖、或首个 IDR
// 被编码器合并吞掉，B 端 0fps 永久卡“请求关键帧”；周期重申保证
// 路由最终停在 WS 且持续有 IDR 被催出。间隔取 3 秒：广播风暴时不
// 刷设备，卡住时最迟一轮续租内恢复。
const sharedWsRouteReassert = 3 * time.Second

// ensureSharedWsRoute 多人共享时服务端权威把设备视频路由切到 WS。
// 此前切 WS 只靠先开的 A 前端经 RTC ctl 发 video_route=ws：A 标签页
// 被浏览器冻结（JS 暂停、广播不处理）或 ctl 帧在 pc.close 前丢失时，
// 设备仍把帧只发 A 的 DataChannel，B 切入实时画面卡在“连接中（正在
// 请求关键帧）”永远等不到第一帧，直到 A 点击页面唤醒或离开（回单人
// B 重协商 RTC）才恢复。服务端在每次共享广播前核对：live 页>1 且
// screen/virtual 采集在跑，就按 sharedWsRouteReassert 节流下发
// route=ws+关键帧（同队列保序）；回单人/停采集/看屏清零，下一轮
// 多人立即重新下发。下发失败清零，下一次广播/续租重试，不永久卡住。
func (s *Server) ensureSharedWsRoute(tenant, deviceID string) {
	if deviceID == "" || s.H == nil {
		return
	}
	multi := s.H.BrowserCountPages(tenant, deviceID, "live") > 1
	g := s.capture()
	now := g.nowTime()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
		g.mu.Unlock()
		return
	}
	if !multi || (st.mode != "screen" && st.mode != "virtual") {
		st.sharedWsRouteAt = time.Time{}
		g.mu.Unlock()
		return
	}
	if !st.sharedWsRouteAt.IsZero() && now.Sub(st.sharedWsRouteAt) < sharedWsRouteReassert {
		g.mu.Unlock()
		return
	}
	st.sharedWsRouteAt = now
	send := g.sendSharedWsRoute
	g.mu.Unlock()
	if send == nil {
		return
	}
	if err := send(deviceID); err != nil {
		g.mu.Lock()
		if cur := g.states[deviceID]; cur == st {
			st.sharedWsRouteAt = time.Time{}
		}
		g.mu.Unlock()
	}
}

// broadcastCaptureShare 把当前共享状态发给该设备全部 live 页。
func (s *Server) broadcastCaptureShare(tenant, deviceID string) {
	if deviceID == "" {
		return
	}
	s.ensureSharedWsRoute(tenant, deviceID)
	g := s.capture()
	g.mu.Lock()
	sh := s.shareSnapshotLocked(tenant, deviceID, g.states[deviceID], g.nowTime())
	g.mu.Unlock()
	if b, err := json.Marshal(sh); err == nil {
		s.H.FanoutLive(tenant, deviceID, b)
	}
}

// captureShareSnapshot 供新连上的 live 页 WS 直接下发一份当前状态。
func (s *Server) captureShareSnapshot(tenant, deviceID string) []byte {
	b, _ := s.captureShareSnapshotMode(tenant, deviceID)
	return b
}

// captureShareSnapshotMode 同 captureShareSnapshot，另返回当前采集模式：
// 新连接补发缓存关键帧只限 screen/virtual（H.264），shot/未采集不补
// 旧视频帧。调用方可能持 hub 设备 screenMu（补发原子注册），锁序
// screenMu -> guard.mu，视频分发同序，不得反序。
func (s *Server) captureShareSnapshotMode(tenant, deviceID string) ([]byte, string) {
	g := s.capture()
	g.mu.Lock()
	sh := s.shareSnapshotLocked(tenant, deviceID, g.states[deviceID], g.nowTime())
	g.mu.Unlock()
	b, _ := json.Marshal(sh)
	return b, sh.Mode
}

// addViewer 登记/续租观看者（noteCaptureOp 的 viewer 版入口调用）：
// start 加入对应集合，已在集合里则刷新过期时间。登记前先 prune 过期租约。
func (st *captureState) addViewer(viewer string, audio bool, now time.Time, ttl time.Duration) {
	st.pruneViewers(now)
	if viewer == "" {
		return
	}
	if ttl <= 0 {
		ttl = viewerLeaseTTL
	}
	if audio {
		if st.audioViewers == nil {
			st.audioViewers = make(map[string]time.Time)
		}
		st.audioViewers[viewer] = now.Add(ttl)
		st.audioLeased = true
		return
	}
	if st.viewers == nil {
		st.viewers = make(map[string]time.Time)
	}
	st.viewers[viewer] = now.Add(ttl)
	st.viewersLeased = true
}

// captureJoin 后打开的浏览器接管已有采集时登记观看者，不向设备下发指令；
// 已在观看的浏览器周期调用即续租。无采集在跑时返回当前快照，前端据此不接管。
// 设备已离线时 mode/audio 是残留记录：清理后返回空快照并广播同步停，
// 不恒报接管成功让前端对着幽灵采集续租（serverRec 标记保留，见 guard）。
func (s *Server) captureJoin(tenant, deviceID, viewer string) captureShare {
	g := s.capture()
	g.mu.Lock()
	now := g.nowTime()
	st := g.states[deviceID]
	if st != nil && st.tenant == tenant {
		if !g.deviceOnline(deviceID) {
			g.clearOfflineCaptureLocked(deviceID, st)
		} else {
			st.pruneViewers(now)
			if st.mode != "" {
				st.addViewer(viewer, false, now, g.leaseTTLValue())
				g.cancelTimerLocked(deviceID)
			}
			g.refreshLeaseTimerLocked(deviceID)
		}
	}
	sh := s.shareSnapshotLocked(tenant, deviceID, g.states[deviceID], now)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return sh
}

// captureLeave 处理一条停止指令的观看者清理：任一浏览器点停止都真停，
// 不再按观看者引用计数拦截，调用方恒转发设备；这里清掉
// 全部对应观看者（screen_stop 连带停音频，两组都清；看屏/虚拟屏只清画面
// 观看者，audio_stop 只清音频观看者）。mode/audio 的清理与广播
// （mode 空 / audio false，全部浏览器同步停）由转发送达后的
// noteCaptureOpViewer 完成；未送达时保留采集记录，captureBrowserGone
// 宽限兜底仍能重试停止，不会误报已停。
// 切设备/pagehide 的 beacon stop 与主动点停止后端无法区分，按新语义
// 统一真停。viewer 参数保留签名兼容调用方，不再决定是否拦截；
// screen_stop 转发本身连带停音频，无需单独下发 audio_stop。
func (s *Server) captureLeave(tenant, deviceID, op, viewer string) {
	if deviceID == "" {
		return
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
		g.mu.Unlock()
		return
	}
	switch op {
	case "audio_stop":
		st.audioViewers = nil
	case "screen_stop":
		st.viewers = nil
		st.audioViewers = nil
	case "screen_shot_stop", "screen_virtual_stop":
		st.viewers = nil
	default:
		g.mu.Unlock()
		return
	}
	// 观看者已清：租约定时器改走无观看者的周期幽灵检查（转发失败时
	// mode/audio 残留靠它过期清理），并广播计数变化；mode/audio 的
	// 真停广播仍由转发后的 noteCaptureOpViewer 发。
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
}

// keepAudioOnLiveLeave 全部离开实时画面时音频是否另有占用须保留：
// 服务端/设备录音、对讲、录音页（监听/对讲）在开时只停画面不连带
// 停音频；其余情况画面+音频一并结束（播放释放）。
func (s *Server) keepAudioOnLiveLeave(tenant, deviceID string, serverRec bool) bool {
	if serverRec {
		return true
	}
	if s.Rec != nil && s.Rec.Active(deviceID) {
		return true
	}
	if s.H != nil && s.H.BrowserCountPages(tenant, deviceID, "recordings") > 0 {
		return true
	}
	if s.talkActive(tenant, deviceID) {
		return true
	}
	deviceRec, _ := s.deviceRecordingSnapshot(tenant, deviceID)
	return deviceRec
}

// captureViewerLeave live 页离开（切页/关页/切设备 pagehide beacon）：
// 只清本人观看者；仍有其他观看者采集继续（不误停他人），最后一个
// 观看者离开立即停画面（+无占用时停音频），A 切回不再还在播放、
// 须手动重新开启。崩溃/冻结无 beacon 时由 WS 断开宽限兜底与租约
// 过期收尾。调用方持麦克风仲裁锁（与录音启停串行）。
func (s *Server) captureViewerLeave(tenant, deviceID, viewer string) {
	if deviceID == "" || viewer == "" {
		return
	}
	g := s.capture()
	g.mu.Lock()
	serverRec := false
	if st0 := g.states[deviceID]; st0 != nil && st0.tenant == tenant {
		serverRec = st0.serverRec
	}
	g.mu.Unlock()
	keepAudio := s.keepAudioOnLiveLeave(tenant, deviceID, serverRec)
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
		g.mu.Unlock()
		return
	}
	st.pruneViewers(g.nowTime())
	delete(st.viewers, viewer)
	delete(st.audioViewers, viewer)
	if len(st.viewers) > 0 || (st.mode == "" && len(st.audioViewers) > 0) {
		g.refreshLeaseTimerLocked(deviceID)
		g.mu.Unlock()
		s.broadcastCaptureShare(tenant, deviceID)
		return
	}
	mode := st.mode
	stopAudio := st.audio && len(st.audioViewers) == 0 && !keepAudio
	audioSource, audioAac := st.audioSource, st.audioAac
	st.mode = ""
	st.viewers = nil
	st.viewersLeased = false
	if stopAudio {
		st.audio = false
		st.audioSource = ""
		st.audioAac = false
		st.audioViewers = nil
		st.audioLeased = false
	}
	st.gen++
	gen := st.gen
	if !st.active() {
		delete(g.states, deviceID)
		g.cancelTimerLocked(deviceID)
	}
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	if mode == "" && !stopAudio {
		return
	}
	type leaveStop struct {
		op    string
		audio bool
	}
	var ops []leaveStop
	if mode == "shot" {
		ops = append(ops, leaveStop{op: "screen_shot_stop"})
	} else if mode != "" {
		ops = append(ops, leaveStop{op: "screen_virtual_stop"})
	}
	if stopAudio {
		ops = append(ops, leaveStop{op: "audio_play_stop", audio: true},
			leaveStop{op: "audio_stop", audio: true})
	}
	failedMode, failedAudio := false, false
	for _, o := range ops {
		if err := g.sendLeaseStop(deviceID, o.op); err != nil {
			if o.op == "audio_play_stop" {
				continue
			}
			if o.audio {
				failedAudio = true
			} else {
				failedMode = true
			}
		}
	}
	if !failedMode && !failedAudio {
		return
	}
	// 下发失败恢复记录并 arm 宽限兜底重试，不静默当作已停。
	g.mu.Lock()
	st = g.states[deviceID]
	if st == nil {
		st = &captureState{tenant: tenant, gen: gen}
		g.states[deviceID] = st
	}
	if st.gen == gen {
		if failedMode && st.mode == "" {
			st.mode = mode
			st.viewersLeased = true
		}
		if failedAudio && !st.audio && !st.serverRec {
			st.audio = true
			st.audioSource = audioSource
			st.audioAac = audioAac
			st.audioLeased = true
		}
	}
	if !st.active() {
		delete(g.states, deviceID)
	} else if s.H == nil || s.H.BrowserCountPages(tenant, deviceID, "live") == 0 {
		g.armTimerLocked(deviceID)
	}
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
}

// viewerOf 从指令 args 里取前端 live 页实例 ID。
func viewerOf(args map[string]any) string {
	if args == nil {
		return ""
	}
	v, _ := args["viewerId"].(string)
	if len(v) > 64 {
		return ""
	}
	return v
}

// captureAudioJoin 接管/续租专用 join（join-only）：音频已在采才登记
// 观看者返回 true，未在采返回 false 且绝不拉起采集——开停以最新指令
// 为准，任一端停后另一端的接管/续租不得复活已停的同一路；用户新点
// 开启走 captureAudioJoinManual/正常 audio_start，可正常拉起。
func (s *Server) captureAudioJoin(tenant, deviceID, viewer string) bool {
	return s.captureAudioJoinMode(tenant, deviceID, viewer, true)
}

// captureAudioJoinManual 用户新点开启时的 join：音频已在采（含服务端
// 录音占用）登记观看者接管同一路、不重发 audio_start 打断录音；
// 未在采返回 false，调用方转发 audio_start 正常拉起。
func (s *Server) captureAudioJoinManual(tenant, deviceID, viewer string) bool {
	return s.captureAudioJoinMode(tenant, deviceID, viewer, false)
}

// captureAudioJoinMode joinOnly=true 为接管/续租：服务端录音进行中时
// 只允许已登记观看者续租，非成员一律拒绝——录音中任一端停监听会清
// 全部观看者，另一端迟到的续租/接管若能重新加入，停监听就同步不了
// 还会把已停的监听复活；录音中想听必须新点开启（manual join）。
// 非录音时接管/续租可加入已有监听（A 开 B 跟随）。
// 设备已离线时 audio 是残留：清理 mode/audio 并广播同步停、返回
// false，manual 调用方转发 audio_start 会明确报设备离线，不恒报已启动。
func (s *Server) captureAudioJoinMode(tenant, deviceID, viewer string, joinOnly bool) bool {
	if deviceID == "" || viewer == "" {
		return false
	}
	g := s.capture()
	g.mu.Lock()
	now := g.nowTime()
	st := g.states[deviceID]
	if st != nil && st.tenant == tenant && !g.deviceOnline(deviceID) {
		changed := g.clearOfflineCaptureLocked(deviceID, st)
		g.mu.Unlock()
		if changed {
			s.broadcastCaptureShare(tenant, deviceID)
		}
		return false
	}
	if st == nil || st.tenant != tenant || !st.audio {
		if st != nil && st.tenant == tenant {
			st.pruneViewers(now)
			g.refreshLeaseTimerLocked(deviceID)
		}
		g.mu.Unlock()
		return false
	}
	st.pruneViewers(now)
	if joinOnly && st.serverRec {
		if _, member := st.audioViewers[viewer]; !member {
			g.refreshLeaseTimerLocked(deviceID)
			g.mu.Unlock()
			return false
		}
	}
	st.addViewer(viewer, true, now, g.leaseTTLValue())
	g.cancelTimerLocked(deviceID)
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return true
}

// captureAudioSource 当前在采音频的来源（join 响应 actualSource 用，
// 与 capture_share 广播 audioSource 同一份记录）；未在采返回空串。
func (s *Server) captureAudioSource(tenant, deviceID string) string {
	if deviceID == "" {
		return ""
	}
	g := s.capture()
	g.mu.Lock()
	defer g.mu.Unlock()
	if st := g.states[deviceID]; st != nil && st.tenant == tenant && st.audio {
		return st.audioSource
	}
	return ""
}

func (s *Server) captureAudioGen(tenant, deviceID string) uint64 {
	g := s.capture()
	g.mu.Lock()
	defer g.mu.Unlock()
	if st := g.states[deviceID]; st != nil && st.tenant == tenant {
		return st.audioGen
	}
	return 0
}

// ---- 服务端录音占用音频 ----

// noteServerRecordingStart 服务端录音已启动：置 serverRec 并令 audio=true
// 进共享状态，广播 capture_share（serverRecording=true）。已有监听观看者
// 保留，录音与监听共用同一路麦克风帧，互不打断。source 为录音来源
// （mic/internal）：本次新拉起音频或原来源未知时记录进 audioSource
// 广播，复用已有监听音频时保留原 actualSource 不被请求值覆盖。
func (s *Server) noteServerRecordingStart(tenant, deviceID string, source ...string) {
	if deviceID == "" {
		return
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
		st = &captureState{tenant: tenant}
		g.states[deviceID] = st
	}
	st.pruneViewers(g.nowTime())
	if len(source) > 0 {
		if src := validAudioSource(source[0]); src != "" && (!st.audio || st.audioSource == "") {
			st.audioSource = src
		}
	}
	st.serverRec = true
	if !st.audio {
		st.audioGen = g.nextAudioGenLocked(deviceID)
	}
	st.audio = true
	st.audioAac = false // 录音只写 PCM：拉起/切 PCM 由调用方保证后才进这里
	st.deferLogged = false
	g.cancelTimerLocked(deviceID) // 录音在采，旧的无观看者兜底停止作废
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
}

// finishServerRecording 服务端录音已停止（会话已收尾）：清 serverRec 并
// 广播；仍有未过期监听观看者时保留 audio=true 并返回 true（调用方不要
// 下发 audio_stop 杀监听），无观看者时清 audio 返回 false（调用方下发
// audio_stop 停麦克风）。判定与清标记同锁完成，join 竞态不会接管到
// 即将被停的音频：判定后 audio=false 时新监听走正常 audio_start。
func (s *Server) finishServerRecording(tenant, deviceID string) (keepAudio, transitioned bool) {
	if deviceID == "" {
		return false, false
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil {
		g.mu.Unlock()
		s.broadcastCaptureShare(tenant, deviceID)
		return false, false
	}
	if st.tenant != tenant {
		g.mu.Unlock()
		return true, false
	}
	st.pruneViewers(g.nowTime())
	transitioned = st.serverRec
	st.serverRec = false
	keepAudio = st.audio && len(st.audioViewers) > 0
	if !keepAudio {
		st.audio = false
		st.audioSource = ""
		st.audioAac = false
		st.audioViewers = nil
		st.audioLeased = false
		st.gen++
	}
	if !st.active() {
		delete(g.states, deviceID)
		g.cancelTimerLocked(deviceID)
	}
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return keepAudio, transitioned
}

// captureAudioActive 当前音频采集状态（服务端录音启动前判定能否复用
// 已在采的麦克风而不重发 audio_start 打断监听；aac=true 时复用会
// 录出空文件，调用方必须先切 PCM）。设备离线时清残留
// mode/audio 并广播，返回未在采，调用方转发启动会明确报离线。
func (s *Server) captureAudioActive(tenant, deviceID string) (audio, serverRec, aac bool) {
	if deviceID == "" {
		return false, false, false
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
		g.mu.Unlock()
		return false, false, false
	}
	if !g.deviceOnline(deviceID) {
		changed := g.clearOfflineCaptureLocked(deviceID, st)
		serverRec := st.serverRec
		g.mu.Unlock()
		if changed {
			s.broadcastCaptureShare(tenant, deviceID)
		}
		return false, serverRec, false
	}
	st.pruneViewers(g.nowTime())
	g.refreshLeaseTimerLocked(deviceID)
	audio, serverRec, aac = st.audio, st.serverRec, st.audioAac
	g.mu.Unlock()
	return audio, serverRec, aac
}

// serverRecordingActive 服务端录音是否真在占用音频（标记在且录音会话
// 未结束；上限自动停后标记可能残留，以 Rec.Active 为准）。
func (s *Server) serverRecordingActive(tenant, deviceID string) bool {
	if deviceID == "" {
		return false
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	active := st != nil && st.tenant == tenant && st.serverRec
	g.mu.Unlock()
	return active && (s.Rec == nil || s.Rec.Active(deviceID))
}

// noteAudioListenerStop 监听停止且服务端录音进行中时调用：清全部监听
// 观看者（任一端停监听同步全部）但保留 audio/serverRec 并广播，返回
// true 表示调用方不要向设备下发 audio_stop（会停麦克风打断录音）、
// 也不要 noteCaptureOpViewer("audio_stop")。录音未进行时返回 false，
// 调用方走原真停转发。viewer 保留签名与 captureLeave 对齐。
func (s *Server) noteAudioListenerStop(tenant, deviceID, viewer string) bool {
	if !s.serverRecordingActive(tenant, deviceID) {
		return false
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant || !st.serverRec {
		g.mu.Unlock()
		return false
	}
	st.audioViewers = nil
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return true
}

// screenStopKeepRecording 服务端录音进行中收到 screen_stop 时调用：
// 设备端 screen_stop 连带停音频会打断录音（录出后半段空文件），调用方
// 据此改发 screen_virtual_stop+screen_shot_stop 只停画面，音频与监听
// 观看者保留（录音页监听不受 live 停画面影响，live 页靠 mode 空广播
// 同步停画面与本地音频）。这里先清画面观看者并广播，mode 由停止指令
// 送达后的 note 清。录音未进行返回 false，调用方走原 screen_stop 真停。
func (s *Server) screenStopKeepRecording(tenant, deviceID string) bool {
	if !s.serverRecordingActive(tenant, deviceID) {
		return false
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant || !st.serverRec {
		g.mu.Unlock()
		return false
	}
	st.viewers = nil
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return true
}

// ---- 观看者租约过期主动清理（定时器）----

// cancelLeaseTimerLocked 取消设备的租约清理定时器（调用方持 guard 锁）。
func (g *captureGuard) cancelLeaseTimerLocked(deviceID string) {
	if t, ok := g.leaseTimers[deviceID]; ok {
		t.Stop()
		delete(g.leaseTimers, deviceID)
	}
}

// refreshLeaseTimerLocked 按当前状态重设定时器：有观看者时在最早租约
// 过期时触发；无观看者但采集/录音仍 active（旧前端无 viewerId、停止
// 转发失败残留、录音上限自动停标记残留）时每 leaseTTL 周期检查一次
// 幽灵；无活动记录时取消。调用方持 guard 锁。
func (g *captureGuard) refreshLeaseTimerLocked(deviceID string) {
	g.cancelLeaseTimerLocked(deviceID)
	st := g.states[deviceID]
	if st == nil || !st.active() {
		return
	}
	now := g.nowTime()
	var earliest time.Time
	for _, m := range []map[string]time.Time{st.viewers, st.audioViewers} {
		for _, expires := range m {
			if earliest.IsZero() || expires.Before(earliest) {
				earliest = expires
			}
		}
	}
	delay := g.leaseTTLValue()
	// 曾有租约的画面/音频观看者已清（全过期或明确停止转发未落地）：
	// 按重试间隔触发 leaseFire 停对应采集，不等整周期幽灵检查。
	// 服务端录音占用音频时不因监听全过期提前触发停麦克风。
	if (st.mode != "" && st.viewersLeased && len(st.viewers) == 0) ||
		(st.audio && st.audioLeased && len(st.audioViewers) == 0 && !st.serverRec) {
		delay = g.leaseRetryDelayValue()
	}
	if !earliest.IsZero() {
		if d := earliest.Sub(now); d < delay {
			delay = d
		}
		if delay < 0 {
			delay = 0
		}
	}
	// 留一点余量，避免定时器在过期时刻前一瞬触发、prune 掉又立即重设。
	delay += 5 * time.Millisecond
	if g.leaseTimers == nil {
		g.leaseTimers = make(map[string]*time.Timer)
	}
	g.leaseTimers[deviceID] = time.AfterFunc(delay, func() { g.leaseFire(deviceID) })
}

// leaseFire 租约定时器触发：每浏览器独立租期自动续约，冻结/被清理
// 无法续约到期只清本人——仍有未过期观看者时只 prune+广播计数，
// 其他浏览器直播/监听不受影响；画面或音频观看者全部到期（且本轮
// 曾有租约）才停对应一路，当作标签已关闭。服务端录音/设备录音/
// 对讲占用音频时不因监听全过期停麦克风（录音对象在后端，一端掉线
// 不影响录音；对讲参与者另有租约定时器收尾）。设备已离线清残留；
// 服务端录音会话已结束清 serverRec 残留标记。停止先摘记录再下发，
// 下发失败恢复并定时重试，新开启不被失败恢复覆盖。
func (g *captureGuard) leaseFire(deviceID string) {
	srv := g.srv
	// 音频启停/录音启停同仲裁串行：与录音启动竞态按到达顺序定胜负。
	if srv != nil {
		defer srv.lockAudio(deviceID)()
	}
	// 对讲/设备录音占用判定在 guard 锁外（share 锁），audioLock 内
	// 对讲/录音启停不能交叉，判定结果到下发为止稳定。
	talkOn, deviceRecOn := false, false
	g.mu.Lock()
	tenant0 := ""
	if st0 := g.states[deviceID]; st0 != nil {
		tenant0 = st0.tenant
	}
	g.mu.Unlock()
	if srv != nil && tenant0 != "" {
		talkOn = srv.talkActive(tenant0, deviceID)
		deviceRecOn, _ = srv.deviceRecordingSnapshot(tenant0, deviceID)
	}

	g.mu.Lock()
	delete(g.leaseTimers, deviceID)
	st := g.states[deviceID]
	if st == nil {
		g.mu.Unlock()
		return
	}
	tenant := st.tenant
	beforeMode, beforeAudio, beforeRec := st.mode, st.audio, st.serverRec
	beforeViewers, beforeAudioViewers := len(st.viewers), len(st.audioViewers)
	st.pruneViewers(g.nowTime())
	if !g.deviceOnline(deviceID) {
		g.clearOfflineCaptureLocked(deviceID, st)
	} else if st.serverRec && srv != nil && srv.Rec != nil && !srv.Rec.Active(deviceID) {
		// 录音上限自动停/会话已收尾但标记残留：清标记广播，audio 与
		// 监听观看者保留（麦克风可能仍在采，停不停由监听租约决定）。
		st.serverRec = false
		if !st.active() {
			delete(g.states, deviceID)
			g.cancelTimerLocked(deviceID)
		}
	}
	// 全过期判定（摘记录）：单端到期但仍有观看者时两项均为 false。
	stopMode := ""
	if st.mode != "" && st.viewersLeased && len(st.viewers) == 0 && g.deviceOnline(deviceID) {
		stopMode = st.mode
		st.mode = ""
		st.viewersLeased = false
		st.gen++
	}
	stopAudio := false
	audioSource, audioAac := st.audioSource, st.audioAac
	if st.audio && st.audioLeased && len(st.audioViewers) == 0 &&
		!st.serverRec && !talkOn && !deviceRecOn && g.deviceOnline(deviceID) {
		stopAudio = true
		st.audio = false
		st.audioSource = ""
		st.audioAac = false
		st.audioLeased = false
		st.gen++
	}
	gen := st.gen
	changed := st.mode != beforeMode || st.audio != beforeAudio || st.serverRec != beforeRec ||
		len(st.viewers) != beforeViewers || len(st.audioViewers) != beforeAudioViewers
	if !st.active() {
		delete(g.states, deviceID)
		g.cancelTimerLocked(deviceID)
	}
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	if changed && srv != nil {
		srv.broadcastCaptureShare(tenant, deviceID)
	}
	if stopMode == "" && !stopAudio {
		return
	}
	// 分路下发：停画面用 virtual/shot stop 不连带停音频，停音频先停
	// 扬声器（对讲幽灵）再停麦克风；任一路失败只恢复该路重试。
	type leaseStop struct {
		op    string
		audio bool
	}
	var ops []leaseStop
	if stopMode == "shot" {
		ops = append(ops, leaseStop{op: "screen_shot_stop"})
	} else if stopMode != "" {
		ops = append(ops, leaseStop{op: "screen_virtual_stop"})
	}
	if stopAudio {
		ops = append(ops, leaseStop{op: "audio_play_stop", audio: true},
			leaseStop{op: "audio_stop", audio: true})
	}
	failedMode, failedAudio := false, false
	for _, o := range ops {
		var err error
		if g.sendLeaseStop == nil {
			err = errLeaseStopUnavailable
		} else {
			err = g.sendLeaseStop(deviceID, o.op)
		}
		if err == nil {
			continue
		}
		log.Printf("[采集共享] 设备 %s 观看者全过期，下发 %s 失败：%v（将定时重试）", deviceID, o.op, err)
		if o.op == "audio_play_stop" {
			continue // 扬声器停失败不恢复麦克风记录，audio_stop 结果为准
		}
		if o.audio {
			failedAudio = true
		} else {
			failedMode = true
		}
	}
	if !failedMode && !failedAudio {
		log.Printf("[采集共享] 设备 %s 观看者租约全过期，已停止 mode=%q audio=%v", deviceID, stopMode, stopAudio)
		return
	}
	g.mu.Lock()
	st = g.states[deviceID]
	if st == nil {
		st = &captureState{tenant: tenant, gen: gen}
		g.states[deviceID] = st
	}
	restored := false
	if st.gen == gen {
		if failedMode && st.mode == "" {
			st.mode = stopMode
			st.viewersLeased = true
			restored = true
		}
		if failedAudio && !st.audio && !st.serverRec {
			st.audio = true
			st.audioSource = audioSource
			st.audioAac = audioAac
			st.audioLeased = true
			restored = true
		}
	}
	if !st.active() {
		delete(g.states, deviceID)
	}
	g.refreshLeaseTimerLocked(deviceID)
	g.mu.Unlock()
	if restored && srv != nil {
		srv.broadcastCaptureShare(tenant, deviceID)
	}
}

var errLeaseStopUnavailable = &leaseStopError{op: "lease_stop", reason: "sender unavailable"}
