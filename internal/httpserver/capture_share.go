package httpserver

import (
	"encoding/json"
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

// pruneViewers 清理采集观看者与音频观看者的过期租约。观看者全过期不直接
// 停设备（浏览器全关由 captureBrowserGone 宽限兜底），只让计数归零、
// 不再阻塞任何人的停止。
func (st *captureState) pruneViewers(now time.Time) {
	pruneViewerLeases(st.viewers, now)
	pruneViewerLeases(st.audioViewers, now)
}

// captureShare 是发给 live 页的共享采集状态帧。
type captureShare struct {
	Type         string `json:"type"`
	Mode         string `json:"mode"` // screen / shot / virtual，空=未采集
	Audio        bool   `json:"audio"`
	Viewers      int    `json:"viewers"`
	AudioViewers int    `json:"audioViewers"`
	LiveBrowsers int    `json:"liveBrowsers"`
}

// shareSnapshotLocked 在 guard 锁内组装快照（liveBrowsers 走 hub 自己的锁，
// 与 guard 锁无反序：hub 方法不回调 guard）。计数前先 prune 过期租约。
func (s *Server) shareSnapshotLocked(tenant, deviceID string, st *captureState, now time.Time) captureShare {
	sh := captureShare{Type: "capture_share", LiveBrowsers: s.H.BrowserCountPages(tenant, deviceID, "live")}
	if st != nil {
		st.pruneViewers(now)
		sh.Mode = st.mode
		sh.Audio = st.audio
		sh.Viewers = len(st.viewers)
		sh.AudioViewers = len(st.audioViewers)
	}
	return sh
}

// broadcastCaptureShare 把当前共享状态发给该设备全部 live 页。
func (s *Server) broadcastCaptureShare(tenant, deviceID string) {
	if deviceID == "" {
		return
	}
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
	g := s.capture()
	g.mu.Lock()
	sh := s.shareSnapshotLocked(tenant, deviceID, g.states[deviceID], g.nowTime())
	g.mu.Unlock()
	b, _ := json.Marshal(sh)
	return b
}

// addViewer 登记/续租观看者（noteCaptureOp 的 viewer 版入口调用）：
// start 加入对应集合，已在集合里则刷新过期时间。登记前先 prune 过期租约。
func (st *captureState) addViewer(viewer string, audio bool, now time.Time) {
	st.pruneViewers(now)
	if viewer == "" {
		return
	}
	if audio {
		if st.audioViewers == nil {
			st.audioViewers = make(map[string]time.Time)
		}
		st.audioViewers[viewer] = now.Add(viewerLeaseTTL)
		return
	}
	if st.viewers == nil {
		st.viewers = make(map[string]time.Time)
	}
	st.viewers[viewer] = now.Add(viewerLeaseTTL)
}

// captureJoin 后打开的浏览器接管已有采集时登记观看者，不向设备下发指令；
// 已在观看的浏览器周期调用即续租。无采集在跑时返回当前快照，前端据此不接管。
func (s *Server) captureJoin(tenant, deviceID, viewer string) captureShare {
	g := s.capture()
	g.mu.Lock()
	now := g.nowTime()
	st := g.states[deviceID]
	if st != nil && st.tenant == tenant {
		st.pruneViewers(now)
		if st.mode != "" {
			st.addViewer(viewer, false, now)
			g.cancelTimerLocked(deviceID)
		}
	}
	sh := s.shareSnapshotLocked(tenant, deviceID, st, now)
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
	defer g.mu.Unlock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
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
	}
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

// captureAudioJoin 音频已在采时登记/续租新观看者并返回 true（接管不重启采集）。
func (s *Server) captureAudioJoin(tenant, deviceID, viewer string) bool {
	if deviceID == "" || viewer == "" {
		return false
	}
	g := s.capture()
	g.mu.Lock()
	now := g.nowTime()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant || !st.audio {
		if st != nil && st.tenant == tenant {
			st.pruneViewers(now)
		}
		g.mu.Unlock()
		return false
	}
	st.addViewer(viewer, true, now)
	g.cancelTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return true
}
