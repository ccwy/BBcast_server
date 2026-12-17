package httpserver

import (
	"sync"
	"time"

	"bbcast/server/internal/hub"
)

// 状态上报按需门控：设备状态帧（权限/诊断日志/设备状态面板）只在有人看时
// 才有消费者——前端页面打开（浏览器 WS 绑定该设备）或前端轮询 /api/state
// （诊断浮窗展开等）。无人看时客户端不上报，省射频与 CPU；服务端没有调用
// 时上报到内存缓存也无人读，纯耗电。
//
// 机制是租约：有需求时服务端下发 state_watch{on:true, leaseSec}，客户端
// 在租约内每 2 秒密集上报全帧；需求持续期间服务端定期续租；需求消失
// （最后一个浏览器 WS 断开且 /api/state 不再轮询）宽限期后下发 on:false，
// 客户端立即停。租约到期未续（服务端重启/帧丢失）客户端自动停，不会
// 永久密集上报。例外帧不受门控：上线首帧、cfg/命令后的 publishNow
// （服务端调用的回显确认），见客户端 StatePublisher。
const (
	// stateWatchLease 下发给客户端的租约时长；需求持续时服务端在到期前续租。
	stateWatchLease = 30 * time.Second
	// stateWatchRefresh 续租帧最小间隔：/api/state 每 2 秒轮询一次，
	// 不必每次都给设备发帧，10 秒续一次足够（租约 30 秒）。
	stateWatchRefresh = 10 * time.Second
	// stateWatchAPIDemand /api/state 一次调用续的需求时长：浮窗展开时
	// 2 秒一轮询，关掉后 15 秒内停；单次调用（遥控状态等）也够拿到新帧。
	stateWatchAPIDemand = 15 * time.Second
	// stateWatchGrace 最后一个浏览器 WS 断开后的宽限：前端 WS 1.5 秒重连，
	// 切页也会新建 WS，宽限内不下发停止，避免上报反复启停。
	stateWatchGrace = 10 * time.Second
)

// 状态分片范围：按实际使用页面对应上报，不整帧全报。
// live=实时画面全量（采集/音量/权限/设备状态/日志），pushes=安装页推送记录，
// logs+perms=诊断浮窗/权限查询（/api/state）。定位/相机/录音页不消费
// state 帧，不登记需求。
const (
	scopeLive   = "live"
	scopePushes = "pushes"
	scopeLogs   = "logs"
	scopePerms  = "perms"
	scopeDev    = "dev" // 证书/地址页读实际显隐（dev.addrInput/certPick）
)

type stateWatchEntry struct {
	tenant string
	// scopes 分片 -> 需求截止；并集下发，过期分片自动收缩。
	scopes   map[string]time.Time
	lastSent time.Time
	lastKey  string          // 上次下发的分片集合，变化即重发不等续租间隔
	conn     *hub.DeviceConn // 上次下发租约的设备连接；重连换连接必须重发
	timer    *time.Timer
}

func (e *stateWatchEntry) until() time.Time {
	var max time.Time
	for _, t := range e.scopes {
		if t.After(max) {
			max = t
		}
	}
	return max
}

func (e *stateWatchEntry) scopeList(now time.Time) []string {
	out := []string{}
	for _, sc := range []string{scopeLive, scopePushes, scopeLogs, scopePerms, scopeDev} {
		if t, ok := e.scopes[sc]; ok && t.After(now) {
			out = append(out, sc)
		}
	}
	return out
}

type stateWatcher struct {
	srv *Server
	// send 下发一帧 state_watch；默认走 hub，测试可替换。
	send func(deviceID string, on bool, scopes []string) error

	mu      sync.Mutex
	entries map[string]*stateWatchEntry
}

func (s *Server) stateWatch() *stateWatcher {
	s.stateWatchOnce.Do(func() {
		s.stateWatcher = &stateWatcher{srv: s, entries: make(map[string]*stateWatchEntry)}
		s.stateWatcher.send = func(deviceID string, on bool, scopes []string) error {
			return s.H.SendFrame(deviceID, map[string]any{
				"t": "state_watch",
				"data": map[string]any{"on": on, "leaseSec": int(stateWatchLease / time.Second),
					"scopes": scopes},
			})
		}
	})
	return s.stateWatcher
}

// demandStateWatch 登记一次状态需求并确保租约已下发：浏览器 WS 连上/心跳
// 续租、/api/state 调用时调。demand 为本次需求续的时长。
func (s *Server) demandStateWatch(tenant, deviceID string, demand time.Duration, scopes ...string) {
	if deviceID == "" || s.H == nil {
		return
	}
	w := s.stateWatch()
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.entries[deviceID]
	if e == nil {
		e = &stateWatchEntry{tenant: tenant, scopes: make(map[string]time.Time)}
		w.entries[deviceID] = e
	}
	e.tenant = tenant
	until := time.Now().Add(demand)
	for _, sc := range scopes {
		if until.After(e.scopes[sc]) {
			e.scopes[sc] = until
		}
	}
	w.maybeSendLocked(deviceID, e)
	w.armLocked(deviceID, e)
}

// releaseStateWatch 浏览器 WS 断开时调：无其它观看者则把需求截止压到
// 宽限期后（API 轮询需求更晚则保留其截止），到期定时器下发停止。
func (s *Server) releaseStateWatch(tenant, deviceID string) {
	if deviceID == "" || s.H == nil {
		return
	}
	if s.H.BrowserCountPages(tenant, deviceID, "live", "install") > 0 {
		return // 还有其它标签在看
	}
	w := s.stateWatch()
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.entries[deviceID]
	if e == nil {
		return
	}
	// WS 分片（live/pushes）压回宽限期；API 分片（logs/perms）保留其截止，
	// 不误停正在轮询的诊断浮窗。
	grace := time.Now().Add(stateWatchGrace)
	for _, sc := range []string{scopeLive, scopePushes} {
		if e.scopes[sc].After(grace) {
			e.scopes[sc] = grace
		}
	}
	w.armLocked(deviceID, e)
}

// maybeSendLocked 需求在有效期内且距上次下发够久（或设备换了连接）时
// 下发/续租。设备离线不发也不记 lastSent：上线后下一次需求触达
// （WS 心跳 10 秒内、/api/state 下一轮轮询）会补发。
func (w *stateWatcher) maybeSendLocked(deviceID string, e *stateWatchEntry) {
	dc, online := w.srv.H.Get(deviceID)
	if !online {
		return
	}
	now := time.Now()
	scopes := e.scopeList(now)
	if len(scopes) == 0 {
		return
	}
	key := ""
	for _, sc := range scopes {
		key += sc + ","
	}
	if e.conn == dc && e.lastKey == key && now.Sub(e.lastSent) < stateWatchRefresh {
		return
	}
	if err := w.send(deviceID, true, scopes); err == nil {
		e.lastSent = now
		e.lastKey = key
		e.conn = dc
	}
}

func (w *stateWatcher) armLocked(deviceID string, e *stateWatchEntry) {
	if e.timer != nil {
		e.timer.Stop()
	}
	// 定时器排在最早到期的分片：分片过期即收缩集合下发，不等全部到期。
	next := e.until()
	now := time.Now()
	for _, t := range e.scopes {
		if t.After(now) && t.Before(next) {
			next = t
		}
	}
	d := time.Until(next)
	if d < 0 {
		d = 0
	}
	e.timer = time.AfterFunc(d, func() { w.fire(deviceID) })
}

// fire 需求到期：仍有浏览器观看者则续租再等一轮；API 需求被续过则
// 按新截止重排；都无则下发停止并删条目。
func (w *stateWatcher) fire(deviceID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.entries[deviceID]
	if e == nil {
		return
	}
	now := time.Now()
	// 仍有 live/install 页面开着：续其分片（API 分片靠轮询自续，不在此续）。
	renewed := false
	if w.srv.H.BrowserCountPages(e.tenant, deviceID, "live") > 0 {
		e.scopes[scopeLive] = now.Add(stateWatchLease)
		renewed = true
	}
	if w.srv.H.BrowserCountPages(e.tenant, deviceID, "install") > 0 {
		e.scopes[scopePushes] = now.Add(stateWatchLease)
		renewed = true
	}
	if renewed {
		w.maybeSendLocked(deviceID, e)
		w.armLocked(deviceID, e)
		return
	}
	if now.Before(e.until()) {
		// 部分分片刚过期、集合收缩：立即下发新集合，不等续租间隔。
		w.maybeSendLocked(deviceID, e)
		w.armLocked(deviceID, e)
		return
	}
	delete(w.entries, deviceID)
	// 设备离线时停止帧发不出也无妨：客户端租约到期自动停。
	_ = w.send(deviceID, false, nil)
}

// dropStateWatch 删除设备时清需求条目与定时器：设备已吊销，
// 定时器再触发也下发不了停止帧。
func (s *Server) dropStateWatch(deviceID string) {
	w := s.stateWatch()
	w.mu.Lock()
	if e := w.entries[deviceID]; e != nil && e.timer != nil {
		e.timer.Stop()
	}
	delete(w.entries, deviceID)
	w.mu.Unlock()
}
