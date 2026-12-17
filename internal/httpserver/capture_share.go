package httpserver

import "encoding/json"

// 多浏览器共享实时画面：同一用户 A/B 两个浏览器同开一台设备，A 开启
// 实时屏幕/看屏/虚拟屏后，B 打开实时画面应直接播放并可控制；一人关闭
// 只是离开，还有观看者时不向设备下发停止。
//
// 媒体帧本身已由 hub 按设备分发给全部 live 页浏览器（FanoutBinaryFrame），
// 这里补三件事：
//  1. 观看者引用计数：前端 live 页实例带 viewerId，start 加入、stop 离开，
//     最后一个离开才真正转发停止指令；
//  2. capture_share 状态广播：模式/音频/观看者数变化时通知全部 live 页，
//     后打开的浏览器据此自动接管播放（不重复下发 start 重启采集），
//     模式被另一端切换/停止时本页同步；
//  3. liveBrowsers 计数：设备 RTC 是单会话，多于一个 live 页时前端强制
//     走 WS 分发（见 live.js），否则视频只进 A 的 DataChannel、B 无画面。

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
// 与 guard 锁无反序：hub 方法不回调 guard）。
func (s *Server) shareSnapshotLocked(tenant, deviceID string, st *captureState) captureShare {
	sh := captureShare{Type: "capture_share", LiveBrowsers: s.H.BrowserCountPages(tenant, deviceID, "live")}
	if st != nil {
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
	sh := s.shareSnapshotLocked(tenant, deviceID, g.states[deviceID])
	g.mu.Unlock()
	if b, err := json.Marshal(sh); err == nil {
		s.H.FanoutLive(tenant, deviceID, b)
	}
}

// captureShareSnapshot 供新连上的 live 页 WS 直接下发一份当前状态。
func (s *Server) captureShareSnapshot(tenant, deviceID string) []byte {
	g := s.capture()
	g.mu.Lock()
	sh := s.shareSnapshotLocked(tenant, deviceID, g.states[deviceID])
	g.mu.Unlock()
	b, _ := json.Marshal(sh)
	return b
}

// noteCaptureViewer 在采集指令已送达后登记/移除观看者（noteCaptureOp 的
// viewer 版入口调用）。start 加入对应集合；stop 已真正转发时清集合。
func (st *captureState) addViewer(viewer string, audio bool) {
	if viewer == "" {
		return
	}
	if audio {
		if st.audioViewers == nil {
			st.audioViewers = make(map[string]struct{})
		}
		st.audioViewers[viewer] = struct{}{}
		return
	}
	if st.viewers == nil {
		st.viewers = make(map[string]struct{})
	}
	st.viewers[viewer] = struct{}{}
}

// captureJoin 后打开的浏览器接管已有采集时登记观看者，不向设备下发指令。
// 无采集在跑时返回当前快照，前端据此不接管。
func (s *Server) captureJoin(tenant, deviceID, viewer string) captureShare {
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st != nil && st.tenant == tenant && st.mode != "" {
		st.addViewer(viewer, false)
		g.cancelTimerLocked(deviceID)
	}
	sh := s.shareSnapshotLocked(tenant, deviceID, st)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return sh
}

// captureLeave 判断一条停止指令是否应被拦截（还有其他观看者）：
// 拦截时移除该观看者并广播，调用方直接回成功、不转发设备；
// 不拦截时调用方照常转发，转发后 noteCaptureOp 清理记录。
// 返回 (拦截, 是否需连带停音频)：screen_stop 被拦截但音频已无观看者时，
// 设备端音频不会被连带停，调用方需单独下发 audio_stop。
func (s *Server) captureLeave(tenant, deviceID, op, viewer string) (hold bool, stopAudio bool) {
	if viewer == "" || deviceID == "" {
		return false, false // 旧前端无 viewerId：保持原行为直接转发
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant {
		g.mu.Unlock()
		return false, false
	}
	switch op {
	case "audio_stop":
		delete(st.audioViewers, viewer)
		hold = len(st.audioViewers) > 0
	case "screen_stop", "screen_shot_stop", "screen_virtual_stop":
		delete(st.viewers, viewer)
		// 还有已登记观看者，或还有另一个 live 页开着（可能尚未完成接管登记，
		// 它打开就会自动播放）：都不停设备。最后一个 live 页关掉后由
		// captureBrowserGone 宽限兜底停止，不会残留采集。
		hold = len(st.viewers) > 0 || s.H.BrowserCountPages(tenant, deviceID, "live") > 1
		if hold && op == "screen_stop" {
			delete(st.audioViewers, viewer)
			stopAudio = st.audio && len(st.audioViewers) == 0
			if stopAudio {
				st.audio = false
			}
		}
	default:
		g.mu.Unlock()
		return false, false
	}
	g.mu.Unlock()
	if hold {
		s.broadcastCaptureShare(tenant, deviceID)
	}
	return hold, stopAudio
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

// captureAudioJoin 音频已在采时登记新观看者并返回 true（接管不重启采集）。
func (s *Server) captureAudioJoin(tenant, deviceID, viewer string) bool {
	if deviceID == "" || viewer == "" {
		return false
	}
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	if st == nil || st.tenant != tenant || !st.audio {
		g.mu.Unlock()
		return false
	}
	st.addViewer(viewer, true)
	g.cancelTimerLocked(deviceID)
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	return true
}
