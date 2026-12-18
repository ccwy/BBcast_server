package httpserver

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"
)

// 采集兜底：前端切页/切设备/退出时已补发停止指令（pagehide beacon），但会话过期被
// 401 踢到登录页时 beacon 无权发送，浏览器崩溃/断网时也发不出来，设备采集会残留。
// 服务端因此记录每台设备的采集状态（模式 + 音频），当最后一个绑定该设备的浏览器
// WS 断开、且宽限期内没有新观看者连回时，下发 screen_stop 兜底停止。
//
// 观看者判据是「该租户下绑定该设备的浏览器 WS 数」：WS 在握手时绑定会话当前设备，
// 多个浏览器/标签同时看同一设备时任一在线都不停。其它页面（相机/定位等）的 WS
// 也算观看者——宁可晚停，不误停别人正在看的采集；等所有标签都关掉后仍会停。
//
// 停止指令只发 screen_stop 一条：设备端它连带停看屏、虚拟屏与音频
// （CommandRouter screen_stop），且未运行时各 stop 均不记日志、无副作用，
// 因此不需要按模式拼全套停止指令，正常 beacon 已停时也不会重复刷日志
// （beacon 成功会清掉这里的记录，兜底根本不会触发）。

// captureStopGrace 最后一个观看者断开后等待重连的宽限期。前端 WS 断开后固定
// 1.5s 重连（webassets/js/features/ws.js），10s 约容 6 次重连尝试，
// 短暂断网/代理抖动恢复后观看者连回即取消兜底，不误停正在看的采集。
const captureStopGrace = 10 * time.Second

// captureLeaseRetryDelay 租约全过期停止下发失败后的重试间隔：明显大于
// 下发超时（5s）与明确停止转发等待（20s），不刷设备也不与在途停止打架。
const captureLeaseRetryDelay = 30 * time.Second

type leaseStopError struct{ op, reason string }

func (e *leaseStopError) Error() string { return e.op + ": " + e.reason }

type captureState struct {
	tenant string
	mode   string // screen / shot / virtual，空表示只有音频
	audio  bool
	// serverRec 服务端录音占用同一路音频采集（见 api_recordings.go）：
	// 录音开始即置位并令 audio=true 进共享状态/广播，监听 join 直接接管
	// 不重启麦克风；录音停止只清本标记，有监听观看者时 audio 保留。
	// 设备离线清 mode/audio 残留时保留本标记（录音会话仍在服务端打开，
	// 只是麦克风已断），录音真正停止/上限自动停后由 finish/租约定时器清。
	serverRec bool
	// audioSource 当前音频来源（设备 actualSource 优先，如 mic/internal/
	// shell-output；WS 火发无响应时记请求 source，服务端录音记录音
	// source）：capture_share 广播 audioSource 供后打开浏览器同步
	// 来源下拉。音频停/离线清残留时清空，未知来源不覆盖已有记录。
	audioSource string
	// audioAac 当前音频是否为 AAC 裸帧（麦克风监听/对讲 aac=true）：
	// 服务端录音只写 PCM 帧、AAC 帧被跳过，监听中开服务端录音必须
	// 先切 PCM 再录，否则录出空文件（见 api_recordings.go 仲裁）。
	audioAac bool
	// viewers/audioViewers 多浏览器共享的观看者租约（前端 live 页实例 ID →
	// 过期时间，见 capture_share.go viewerLeaseTTL）：只用于计数显示与幽灵
	// 清理，不阻塞停止——任一浏览器点停止都真停并清全部观看者。
	viewers      map[string]time.Time
	audioViewers map[string]time.Time
	// viewersLeased/audioLeased 本轮画面/音频曾有带 viewerId 的浏览器
	// 登记租约：每浏览器独立租期自动续约，冻结/被清理无法续约到期
	// 只清本人；全部到期（或明确停止转发失败观看者已清）才由租约
	// 定时器停对应采集。无 viewerId 旧前端开启不置位、不误停。
	viewersLeased bool
	audioLeased   bool
	// sharedWsRouteAt 服务端最近一次为多浏览器共享向设备下发视频路由
	// WS（screen_video_route）+关键帧的时刻：切 WS 不能只靠先开的 A
	// 前端发 video_route，A 标签页被冻结/ctl 帧丢失时设备仍把帧只发
	// A 的 DataChannel，B 切入永远等不到第一帧。只下发一次也不够：
	// A 的 RTC 协商恰在下发后就绪、maybeReady 经 ctl 把路由切回 RTC，
	// 或催出的首个 IDR 被编码器合并，之后无人再纠正，B 永久 0fps 卡
	// “请求关键帧”。服务端在 live 页数>1 且采集在跑时按节流周期
	// 重申路由+催帧（见 ensureSharedWsRoute），回单人/停采集清零。
	sharedWsRouteAt time.Time
	// gen 采集启停代次：租约到期摘记录下发停止期间有新开启时，
	// 失败恢复不覆盖新一路。
	gen uint64
	// audioGen 音频会话代次：false→true 分配新代次，同轮复用/保留
	// 不变。前端凭代次区分迟到广播与另一端新开一轮（最新指令为准）。
	audioGen uint64
	// deferLogged 服务端录音期间推迟兜底只记一次日志，避免每轮宽限期刷屏。
	deferLogged bool
}

func (st *captureState) active() bool { return st.mode != "" || st.audio || st.serverRec }

func (st *captureState) describe() string {
	label := map[string]string{"screen": "屏幕采集", "shot": "看屏", "virtual": "虚拟屏"}[st.mode]
	if st.audio {
		if label != "" {
			label += "+音频"
		} else {
			label = "音频"
		}
	}
	if st.serverRec {
		if label != "" {
			label += "+服务端录音"
		} else {
			label = "服务端录音"
		}
	}
	return label
}

type captureGuard struct {
	srv   *Server
	grace time.Duration
	// sendStop 下发停止指令；默认走 hub.Request 等设备确认，测试可替换。
	sendStop func(deviceID string) error
	// sendLeaseStop 租约全过期时下发单项停止（画面/音频/扬声器分开，
	// 一端到期不连带停另一路）；默认 hub.Request，测试可替换记录 op。
	sendLeaseStop func(deviceID, op string) error
	// sendSharedWsRoute 多人共享时下发视频路由 WS+关键帧；测试可替换记录。
	sendSharedWsRoute func(deviceID string) error
	// leaseRetryDelay 租约停止下发失败/明确停止转发未落地时的重试间隔。
	leaseRetryDelay time.Duration
	// now 观看者租约时钟；测试可替换推进过期。
	now func() time.Time
	// online 设备在线判定；默认查 hub，测试可替换。join 接管前必须查：
	// 设备已离线时 mode/audio 是残留记录，不能恒报接管成功。
	online func(deviceID string) bool
	// leaseTTL 观看者租约时长；默认 viewerLeaseTTL，测试可缩短验证定时器。
	leaseTTL time.Duration

	mu     sync.Mutex
	states map[string]*captureState
	timers map[string]*time.Timer
	// leaseTimers 观看者租约过期主动清理定时器（按设备一条，见
	// capture_share.go refreshLeaseTimerLocked/leaseFire）：不靠前端轮询
	// share state / capture_join 才 prune 幽灵观看者。
	leaseTimers map[string]*time.Timer
	audioGenSeq map[string]uint64
	// captureSeq 画面采集会话序号：每次 screen/shot/virtual 成功开启
	// 递增且跨记录删除保持单调，HLS 据此识别停后重开并失效旧分片。
	captureSeq map[string]uint64
	// audioLocks 按设备的麦克风仲裁锁：audio start/stop、screen_stop、
	// 服务端/设备录音启停在服务端串行执行（relay+记状态同临界区），
	// 停止与接管/续租/录音启动竞态时按到达顺序定胜负——停止先到，
	// 后到的 join-only 续租只能看到已停状态、不得复活采集；录音先到，
	// 后到的 screen_stop 只能停画面、不得连带停麦克风打断录音。
	audioLocksMu sync.Mutex
	audioLocks   map[string]*sync.Mutex
}

// lockAudio 取得该设备的麦克风仲裁锁，返回解锁函数。锁序：
// audioLock -> guard.mu / share.mu，任何路径不得反序（持 guard/share
// 锁时不取 audioLock）。
func (s *Server) lockAudio(deviceID string) func() {
	g := s.capture()
	g.audioLocksMu.Lock()
	if g.audioLocks == nil {
		g.audioLocks = make(map[string]*sync.Mutex)
	}
	m := g.audioLocks[deviceID]
	if m == nil {
		m = &sync.Mutex{}
		g.audioLocks[deviceID] = m
	}
	g.audioLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}

func (s *Server) capture() *captureGuard {
	s.captureOnce.Do(func() {
		s.captureGuard = &captureGuard{
			srv:         s,
			grace:       captureStopGrace,
			now:         time.Now,
			states:      make(map[string]*captureState),
			timers:      make(map[string]*time.Timer),
			leaseTimers: make(map[string]*time.Timer),
			audioGenSeq: make(map[string]uint64),
			captureSeq:  make(map[string]uint64),
		}
		s.captureGuard.sendStop = func(deviceID string) error {
			_, err := s.H.Request(context.Background(), deviceID, "screen_stop", map[string]any{}, 5*time.Second)
			return err
		}
		s.captureGuard.sendLeaseStop = func(deviceID, op string) error {
			if s.H == nil {
				return context.DeadlineExceeded
			}
			res, err := s.H.Request(context.Background(), deviceID, op, map[string]any{}, 5*time.Second)
			if err != nil {
				return err
			}
			if !res.OK && res.Reason != "" {
				return &leaseStopError{op: op, reason: res.Reason}
			}
			return nil
		}
		s.captureGuard.sendSharedWsRoute = func(deviceID string) error {
			if s.H == nil {
				return context.DeadlineExceeded
			}
			// 先切路由再催关键帧：两条同走设备 WS 队列保序，IDR 必然
			// 经 WS 分发给全部 live 页，不会先被 RTC 路由吞给 A 一人。
			if err := s.H.SendFrame(deviceID, map[string]any{
				"t": "cmd", "op": "screen_video_route",
				"args": map[string]any{"route": "ws"},
			}); err != nil {
				return err
			}
			return s.H.SendFrame(deviceID, map[string]any{
				"t": "cmd", "op": "screen_keyframe", "args": map[string]any{},
			})
		}
	})
	return s.captureGuard
}

// nextAudioGenLocked 分配新音频代次（调用方持 g.mu）。
func (g *captureGuard) nextAudioGenLocked(deviceID string) uint64 {
	if g.audioGenSeq == nil {
		g.audioGenSeq = make(map[string]uint64)
	}
	g.audioGenSeq[deviceID]++
	return g.audioGenSeq[deviceID]
}
func (g *captureGuard) nowTime() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// noteOp 记录一条已下发的采集指令对设备状态的影响。delivered 表示指令确实送达
// 设备（中继 HTTP 200 / WS 转发成功）；未送达的停止指令不清记录，留给兜底重试。
func (s *Server) noteCaptureOp(tenant, deviceID, op string, delivered, ok bool, data json.RawMessage) {
	s.noteCaptureOpViewer(tenant, deviceID, op, delivered, ok, data, "")
}

// validAudioSource 归一化音频来源：超长/空白视为未知（不覆盖已有记录）。
func validAudioSource(source string) string {
	source = strings.TrimSpace(source)
	if len(source) > 64 {
		return ""
	}
	return source
}

// noteCaptureOpViewer 同 noteCaptureOp，另登记观看者并广播共享状态，
// 让其他浏览器同步模式/开停（见 capture_share.go）。
func (s *Server) noteCaptureOpViewer(tenant, deviceID, op string, delivered, ok bool, data json.RawMessage, viewer string) {
	s.noteCaptureOpViewerSource(tenant, deviceID, op, delivered, ok, data, viewer, "")
}

// noteCaptureOpViewerSource 同 noteCaptureOpViewer，另记录音频来源
// （audio_start 用：响应 data.actualSource 优先，source 为请求来源兜底，
// WS 火发无设备响应时靠它）；广播 capture_share 带 audioSource。
// aac 可选：本次 audio_start 是否 AAC 编码（服务端录音仲裁切 PCM 用），
// 未传时非 mic 来源恒 PCM、mic 来源保留已有记录不猜。
func (s *Server) noteCaptureOpViewerSource(tenant, deviceID, op string, delivered, ok bool, data json.RawMessage, viewer, source string, aac ...bool) {
	if deviceID == "" || !delivered {
		return
	}
	defer s.broadcastCaptureShare(tenant, deviceID)
	g := s.capture()
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.states[deviceID]
	ensure := func() *captureState {
		if st == nil {
			st = &captureState{tenant: tenant}
			g.states[deviceID] = st
		}
		return st
	}
	switch op {
	case "screen_start", "screen_shot_start", "screen_virtual_start":
		if !ok {
			return
		}
		mode := map[string]string{
			"screen_start": "screen", "screen_shot_start": "shot", "screen_virtual_start": "virtual",
		}[op]
		// screen_start 采集不可用时设备自动回退看屏，响应 mode=shot。
		var d struct {
			Mode string `json:"mode"`
		}
		if json.Unmarshal(data, &d) == nil && d.Mode == "shot" {
			mode = "shot"
		}
		ensure().mode = mode
		st.gen++
		if g.captureSeq == nil {
			g.captureSeq = make(map[string]uint64)
		}
		if len(g.captureSeq) > 4096 {
			// 防设备 ID 轮换无界增长：清掉无采集状态的旧条目
			for id := range g.captureSeq {
				if id != deviceID && g.states[id] == nil {
					delete(g.captureSeq, id)
				}
			}
		}
		g.captureSeq[deviceID]++
		st.addViewer(viewer, false, g.nowTime(), g.leaseTTLValue())
		g.cancelTimerLocked(deviceID) // 新采集已开启，旧的待停兜底作废
	case "audio_start":
		if !ok {
			return
		}
		// 设备端 audio_start 失败时 ok 仍为 true、started=false，不能误记在采。
		var d struct {
			Started      *bool  `json:"started"`
			ActualSource string `json:"actualSource"`
			Source       string `json:"source"`
		}
		if json.Unmarshal(data, &d) == nil && d.Started != nil && !*d.Started {
			return
		}
		ensure()
		if !st.audio {
			st.audioGen = g.nextAudioGenLocked(deviceID)
		}
		st.audio = true
		st.gen++
		// 实际来源优先于请求来源（auto/shell 会回退到实际生效模式）；
		// 两者都未知时保留已有记录（录音停失败恢复在采记录等场景）。
		if src := validAudioSource(d.ActualSource); src != "" {
			st.audioSource = src
		} else if src := validAudioSource(d.Source); src != "" {
			st.audioSource = src
		} else if src := validAudioSource(source); src != "" {
			st.audioSource = src
		}
		if len(aac) > 0 {
			st.audioAac = aac[0] && (st.audioSource == "mic" || st.audioSource == "")
		} else if st.audioSource != "mic" {
			st.audioAac = false // 内录恒 PCM
		}
		st.addViewer(viewer, true, g.nowTime(), g.leaseTTLValue())
		g.cancelTimerLocked(deviceID)
	case "screen_stop":
		// 设备端 screen_stop 连带停音频：mode/audio 清空；服务端录音会话
		// 仍打开时保留 serverRec 标记（共享状态仍显示录音中、录音停止
		// 接口据此收尾），不能整条记录删掉让录音状态凭空消失。
		if st != nil && st.serverRec {
			st.mode = ""
			st.audio = false
			st.audioSource = ""
			st.audioAac = false
			st.viewers = nil
			st.audioViewers = nil
			st.viewersLeased = false
			st.audioLeased = false
			st.gen++
		} else {
			delete(g.states, deviceID)
		}
		g.cancelTimerLocked(deviceID)
	case "screen_shot_stop":
		if st != nil && st.mode == "shot" {
			st.mode = ""
			st.viewers = nil
			st.viewersLeased = false
			st.gen++
		}
	case "screen_virtual_stop":
		// 设备端该指令停的是 ScreenStreamer，屏幕采集与虚拟屏都停（音频/看屏不动）。
		if st != nil && (st.mode == "virtual" || st.mode == "screen") {
			st.mode = ""
			st.viewers = nil
			st.viewersLeased = false
			st.gen++
		}
	case "audio_stop":
		if st != nil {
			st.audio = false
			st.audioSource = ""
			st.audioAac = false
			st.audioViewers = nil
			st.audioLeased = false
			st.gen++
			// serverRec 保留：监听停止转发到设备会停麦克风，但录音会话
			// 本身未停，共享状态不能把录音也报成已停（转发拦截见
			// noteAudioListenerStop，调用方配合后本分支不会在录音中走到）。
		}
	default:
		return
	}
	if st = g.states[deviceID]; st != nil && !st.active() {
		delete(g.states, deviceID)
		g.cancelTimerLocked(deviceID)
	}
	g.refreshLeaseTimerLocked(deviceID)
}

// browserGone live 页 WS 断开后调用：该设备已无 live 页且采集仍在跑时，
// 宽限期后兜底停止；期间有 live 页连回（browserBack）则取消。只认
// live 页：全部浏览器切到其它页面后其它页 WS 仍绑定同一设备，此前按
// 全部页面计数永不停止，A 切回实时画面采集还在播放（播放未释放）。
func (s *Server) captureBrowserGone(tenant, deviceID string) {
	if deviceID == "" {
		return
	}
	g := s.capture()
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.states[deviceID]
	if st == nil || !st.active() || st.tenant != tenant {
		return
	}
	if s.H.BrowserCountPages(tenant, deviceID, "live") > 0 {
		return // 还有其它 live 页在看，不能停
	}
	g.armTimerLocked(deviceID)
}

// browserBack 新浏览器 WS 连上该设备：取消待执行的兜底停止（重连恢复观看）。
func (s *Server) captureBrowserBack(deviceID string) {
	if deviceID == "" {
		return
	}
	g := s.capture()
	g.mu.Lock()
	g.cancelTimerLocked(deviceID)
	g.mu.Unlock()
}

// dropDevice 删除设备时清其采集状态与待执行的兜底停止定时器：
// 设备已断开吊销，定时器再触发也下发不了停止指令。
func (s *Server) captureDropDevice(deviceID string) {
	g := s.capture()
	g.mu.Lock()
	delete(g.states, deviceID)
	g.cancelTimerLocked(deviceID)
	g.cancelLeaseTimerLocked(deviceID)
	g.mu.Unlock()
}

func (g *captureGuard) armTimerLocked(deviceID string) {
	g.cancelTimerLocked(deviceID)
	if g.timers == nil {
		g.timers = make(map[string]*time.Timer)
	}
	g.timers[deviceID] = time.AfterFunc(g.grace, func() { g.fire(deviceID) })
}

func (g *captureGuard) leaseRetryDelayValue() time.Duration {
	if g.leaseRetryDelay > 0 {
		return g.leaseRetryDelay
	}
	return captureLeaseRetryDelay
}

// leaseTTLValue 观看者租约时长（未注入时用默认值）。
func (g *captureGuard) leaseTTLValue() time.Duration {
	if g.leaseTTL > 0 {
		return g.leaseTTL
	}
	return viewerLeaseTTL
}

// deviceOnline 设备当前是否在线（join 接管/录音复用音频前判定残留状态）。
func (g *captureGuard) deviceOnline(deviceID string) bool {
	if g.online != nil {
		return g.online(deviceID)
	}
	return g.srv != nil && g.srv.H != nil && g.srv.H.IsOnline(deviceID)
}

// clearOfflineCaptureLocked 设备已离线：mode/audio/观看者都是残留记录，
// 清掉并取消兜底停止定时器（停止指令下发不了，设备重连后也不能误停
// 新采集）；serverRec 保留（录音会话仍在服务端，见 captureState 注释），
// 无其它活动时整条记录删除。调用方持 guard 锁，返回是否清掉了残留。
func (g *captureGuard) clearOfflineCaptureLocked(deviceID string, st *captureState) bool {
	if st == nil || (!st.active() && len(st.viewers) == 0 && len(st.audioViewers) == 0) {
		return false
	}
	changed := st.mode != "" || st.audio || len(st.viewers) > 0 || len(st.audioViewers) > 0
	st.mode = ""
	st.audio = false
	st.audioSource = ""
	st.audioAac = false
	st.viewers = nil
	st.audioViewers = nil
	st.viewersLeased = false
	st.audioLeased = false
	st.gen++
	g.cancelTimerLocked(deviceID)
	if !st.active() {
		delete(g.states, deviceID)
	}
	g.refreshLeaseTimerLocked(deviceID)
	return changed
}

func (g *captureGuard) cancelTimerLocked(deviceID string) {
	if t, ok := g.timers[deviceID]; ok {
		t.Stop()
		delete(g.timers, deviceID)
	}
}

func (g *captureGuard) fire(deviceID string) {
	// 进麦克风仲裁串行：与录音启动竞态时按到达顺序定胜负，录音先
	// 拉起则下面 Rec.Active 检查推迟停止，兜底 screen_stop 先到则
	// 录音启动等停止落地后再正常拉起，不互相打断/录空文件。
	if g.srv != nil {
		defer g.srv.lockAudio(deviceID)()
	}
	tenant0, serverRec0 := "", false
	g.mu.Lock()
	if st0 := g.states[deviceID]; st0 != nil {
		tenant0, serverRec0 = st0.tenant, st0.serverRec
	}
	g.mu.Unlock()
	keepAudio := tenant0 != "" && g.srv != nil && g.srv.keepAudioOnLiveLeave(tenant0, deviceID, serverRec0)
	g.mu.Lock()
	delete(g.timers, deviceID)
	st := g.states[deviceID]
	if st == nil || !st.active() {
		g.mu.Unlock()
		return
	}
	if g.srv.H.BrowserCountPages(st.tenant, deviceID, "live") > 0 {
		g.mu.Unlock()
		return // 宽限期内 live 页已连回
	}
	// 音频另有占用（服务端/设备录音、对讲、录音页监听）时只停画面、
	// 不连带停音频：全部离开实时画面采集画面应结束，但录音/监听不打断。
	if keepAudio {
		mode := st.mode
		if mode == "" {
			g.mu.Unlock()
			return
		}
		st.mode = ""
		st.viewers = nil
		st.viewersLeased = false
		st.gen++
		g.refreshLeaseTimerLocked(deviceID)
		tenant := st.tenant
		g.mu.Unlock()
		g.srv.broadcastCaptureShare(tenant, deviceID)
		op := "screen_virtual_stop"
		if mode == "shot" {
			op = "screen_shot_stop"
		}
		if err := g.sendLeaseStop(deviceID, op); err != nil {
			log.Printf("[采集兜底] 设备 %s 无 live 页，下发 %s 失败：%v（将重试）", deviceID, op, err)
			g.mu.Lock()
			if cur := g.states[deviceID]; cur == st && st.mode == "" {
				st.mode = mode
				st.viewersLeased = true
				g.refreshLeaseTimerLocked(deviceID)
				if g.srv.H.BrowserCountPages(tenant, deviceID, "live") == 0 {
					g.armTimerLocked(deviceID)
				}
			}
			g.mu.Unlock()
			g.srv.broadcastCaptureShare(tenant, deviceID)
		}
		return
	}
	// 先摘掉记录再下发，避免与新的 start/stop 记录竞态重复下发。
	delete(g.states, deviceID)
	g.cancelLeaseTimerLocked(deviceID)
	desc := st.describe()
	g.mu.Unlock()

	if err := g.sendStop(deviceID); err != nil {
		log.Printf("[采集兜底] 设备 %s 无观看者，下发 screen_stop 失败：%v（采集可能仍在运行）", deviceID, err)
		// 下发失败保留记录并在宽限期后自动重试（观看者断开事件可能已
		// 在下发窗口内发生、不会再来一次），不静默当作已停；期间有
		// 观看者连回则不重试，设备离线残留由租约定时器清理并取消重试。
		g.mu.Lock()
		if _, exists := g.states[deviceID]; !exists {
			g.states[deviceID] = st
			g.refreshLeaseTimerLocked(deviceID)
			if g.srv == nil || g.srv.H == nil || g.srv.H.BrowserCountPages(st.tenant, deviceID, "live") == 0 {
				g.armTimerLocked(deviceID)
			}
		}
		g.mu.Unlock()
		return
	}
	log.Printf("[采集兜底] 设备 %s 无观看者，已下发 screen_stop 停止%s", deviceID, desc)
}
