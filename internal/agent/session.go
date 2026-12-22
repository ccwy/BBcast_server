package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/clientip"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/logx"
	"bbcast/server/internal/pki"
	"bbcast/server/internal/store"
)

// AudioSink 接收设备实时上报的 PCM16 音频；用于服务端录音等服务端侧消费音频的场景。
// 它不能阻塞设备 WebSocket 读循环太久，实现方应快速返回。
type AudioSink interface {
	WriteAudio(deviceID, tenantID string, pcm []byte, sampleRate int)
}

// ScreenRecordSink 接收设备服务端录屏实时帧（kind=5，24 字节头，
// 见 hub.ScreenRecordFrame）。帧只进服务端录制会话缓冲，不转发浏览器；
// 实现方须快速返回且自行复制 payload（raw 缓冲可能复用）。
type ScreenRecordSink interface {
	WriteScreenRecordFrame(deviceID, tenantID string, raw []byte)
}

// CertStep 过渡链一环：CertPEM 由上一环证书私钥签名。
type CertStep struct {
	CertPEM string
	Sig     []byte
}

type Server struct {
	St *store.Store
	H  *hub.Hub
	// Sign 用服务端私钥对客户端随机数签名，向设备证明服务端身份（应用层证书校验/方案B）。
	Sign func([]byte) ([]byte, error)
	// AudioSink 可选：设备音频除转发给浏览器外，再交给服务端录音器落盘。
	AudioSink AudioSink
	// ScreenRecordSink 可选：服务端录屏 kind=5 帧交给录制会话缓冲。
	ScreenRecordSink ScreenRecordSink
	// OnDeviceOffline 设备连接真正断开（未被新连接替换）时回调
	// （deviceID, tenantID），供清理服务端录屏会话等内存状态。
	// 同步调用，回调须快、不得等设备响应。
	OnDeviceOffline func(deviceID, tenantID string)
	// DiagLogLines 诊断日志条数，随握手 cfg 下发给客户端（<=0 用默认 200）
	DiagLogLines int
	// OnNotifyClosed 客户端弹窗被用户关闭时回调（deviceID, 通知 id），供服务端标记已发送记录。
	OnNotifyClosed func(deviceID, id string)
	// OnPushTerminal 设备回报推送终态（INSTALLED/FAILED/CANCELED）且
	// 已落库后回调（pushID），供 httpserver 定内存制品释放时机：
	// 成功立即落 tmp、失败保留 10 分钟。回调须快（落盘异步在制品层）。
	OnPushTerminal func(pushID string)
	// ArtifactAvailable 判定推送制品本体是否还在（内存/tmp/持久目录），
	// 供 BuildBrowserState 下发 artifactAvailable：服务端重启后内存与
	// tmp 包丢失，网页据此隐藏「重新推送」（点了也下不到包）。
	ArtifactAvailable func(artifactID string) bool
	// OnDeviceOnline 设备握手上线后回调（deviceID），供推送离线期间的待发通知等；
	// 在独立 goroutine 调用，回调内等设备响应不会堵住本会话读循环。
	OnDeviceOnline func(deviceID string)
	// OnReplayPushes 握手同步序列回调（deviceID）：Serve 在
	// replayPendingPushes（push_cancel/补偿下发）之后、push_sync_done
	// 标记帧之前同步调用，供 httpserver 重发 push_delete 删除墓碑。
	// 客户端收到标记帧即释放重启恢复的 WAITING 安装，故墓碑必须在此
	// 标记前全部入队，不能再走 OnDeviceOnline 的无序 goroutine。
	// 回调在读循环开始前同步执行：只能入队帧（如 hub.SendFrame），
	// 不得等设备响应、不得长时间阻塞。
	OnReplayPushes func(deviceID string)
	// CertTransition 换证过渡链，welcome 携带供离线设备逐环验签换证。
	CertTransition func() ([]CertStep, bool)
	// OnCertRotated 客户端确认已保存新证书时回调。
	OnCertRotated func(deviceID, fingerprint string)
	// TrustedProxies 可信反向代理 IP/CIDR；只有 RemoteAddr 命中才信任转发头。
	TrustedProxies string
	// RTCDisabled WebRTC 全局开关已关闭（环境变量 RTC_ENABLED=false 或 webrtc 管道关）：
	// 握手 cfg 下发 rtcEnabled=false，caps 强制 ws，设备 rtc 信令直接丢弃。
	// 零值=启用，与未配置该字段的旧构造一致。
	RTCDisabled bool

	// cfgLocks 每设备 cfg 下发串行锁：握手 cfg 与管理员改开关后的 cfg
	// 都在锁内「重读 DB 最新期望 + 入队」，队列顺序与期望新旧一致，
	// 旧快照不会后入队覆盖新值（Pending 卡死竞态根除，见 SendDeviceCfg）。
	// 引用计数：无持有/等待者即删条目，删掉的设备不永久留一把锁在表里；
	// 直接删条目会让并发取锁者拿到两把不同的锁，必须等 refs 归零。
	cfgMu    sync.Mutex
	cfgLocks map[string]*cfgLockEntry

	// cfgRetries 每设备至多一个待重试 cfg（入队超时后退避重发，见
	// scheduleCfgRetryLocked）；cfgRetryMu 只护本表，锁序恒为
	// 设备 cfg 锁 -> cfgRetryMu，重试回调不得反序持锁。
	cfgRetryMu sync.Mutex
	cfgRetries map[string]*cfgRetry
	// cfgSeqs 每设备 cfg 帧序号（force 送达确认用）：cfg 帧带 cfgSeq，
	// 客户端应用后回 cfg_ack，服务端凭 ack 才清除待确认 force——
	// 入队成功不等于送达，连接在客户端处理前断开时 force 不丢。
	cfgSeqs map[string]int64
	// 以下仅供测试注入（零值用生产默认：入队超时 2s、退避 5/15/45s、
	// force ack 超时 10s）。
	cfgEnqueueTimeout time.Duration
	cfgRetryDelays    []time.Duration
	cfgAckTimeout     time.Duration
}

// cfgRetry 一台设备待重试的 cfg：extra 为合并后的 force 类标记
// （期望值本身不缓存，重试时在 cfg 锁内重读 DB 最新期望）；
// attempt 为下一次重试在退避表中的下标；timer 为 nil 表示重试
// 回调已触发、正等 cfg 锁或正在尝试（此时新失败只合并 extra，
// 回调拿到 cfg 锁后按最新 extra 尝试，不另起定时器）。
type cfgRetry struct {
	extra   map[string]any
	attempt int
	timer   *time.Timer
	// ackSeq >0 表示带 force 的 cfg 已入队、等客户端 cfg_ack 确认
	// （timer 为 ack 超时）；0 表示尚未入队（退避重试中或离线保留
	// force 等握手合并）。ackTries 为已发生的 ack 超时重发次数，
	// 上限与退避表长度相同，耗尽放弃并记日志（防老客户端永不 ack
	// 时无限重发；force 随放弃丢失为已知残余，期望本身已落库）。
	ackSeq   int64
	ackTries int
	// fired 定时器回调已触发、正等 cfg 锁：与离线保留态（timer=nil
	// 且未触发）区分，合并新失败时不重复起定时器。
	fired bool
}

var defaultCfgRetryDelays = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second}

func (s *Server) cfgTimeout() time.Duration {
	if s.cfgEnqueueTimeout > 0 {
		return s.cfgEnqueueTimeout
	}
	return 2 * time.Second
}

func (s *Server) cfgAckWait() time.Duration {
	if s.cfgAckTimeout > 0 {
		return s.cfgAckTimeout
	}
	return 10 * time.Second
}

func (s *Server) cfgDelays() []time.Duration {
	if len(s.cfgRetryDelays) > 0 {
		return s.cfgRetryDelays
	}
	return defaultCfgRetryDelays
}

type cfgLockEntry struct {
	mu   sync.Mutex
	refs int
}

// lockCfg 取得某设备的 cfg 下发锁并返回释放函数。refs 在 cfgMu
// 下增减：等待者先登记 refs 再等 mu，释放者 refs 归零才删条目，
// 保证同一时刻同设备只有一个锁对象在用。
func (s *Server) lockCfg(deviceID string) (unlock func()) {
	s.cfgMu.Lock()
	if s.cfgLocks == nil {
		s.cfgLocks = make(map[string]*cfgLockEntry)
	}
	e, ok := s.cfgLocks[deviceID]
	if !ok {
		e = &cfgLockEntry{}
		s.cfgLocks[deviceID] = e
	}
	e.refs++
	s.cfgMu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		s.cfgMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(s.cfgLocks, deviceID)
		}
		s.cfgMu.Unlock()
	}
}

// WithCfgLock 在设备 cfg 锁内执行 fn：改名等「写期望 + 下发指令」需与
// 握手 cfg 的「读期望 + 入队」互斥时用（fn 内不得等待设备响应）。
func (s *Server) WithCfgLock(deviceID string, fn func()) {
	unlock := s.lockCfg(deviceID)
	defer unlock()
	fn()
}

// SendDeviceCfg 在线时下发全量 cfg（锁内重读 DB 最新期望，extra 只带
// force 类标记合并）。管理员改任一开关都走这里发全量而非增量：
// 增量帧与握手全量帧交错时旧全量会覆盖新值；全量+锁内重读后，
// 后入队的帧读到的期望必然不旧于先入队帧，竞态根除。
// 返回首次尝试是否已入队：true=已入队；false=离线/已吊销，或入队
// 超时——超时不静默丢弃，后台按 5/15/45s 退避有限次重试（重读最新
// 期望+保留 force 标记，见 deliverCfgLocked），调用方仍按未送达
// 计数/展示，不假装成功。带 force 的帧入队后等客户端 cfg_ack
// 确认才清除待确认（入队≠送达，超时重发）；离线保留 force 待
// 重连握手合并下发，不再丢失。
func (s *Server) SendDeviceCfg(deviceID string, extra map[string]any) bool {
	unlock := s.lockCfg(deviceID)
	defer unlock()
	return s.deliverCfgLocked(deviceID, extra) == cfgSent
}

// cfgSendResult 一次 cfg 下发尝试的结果分类（决定重试/停止/关连接）。
type cfgSendResult int

const (
	cfgSent    cfgSendResult = iota // 已入队
	cfgTimeout                      // 入队超时（队列满）：排退避重试
	cfgOffline                      // 设备离线/连接已关：不排新重试
	cfgRevoked                      // 设备不存在/已吊销：取消待重试，握手侧关连接
)

// deliverCfgLocked 在设备 cfg 锁内尝试下发全量 cfg，并维护待重试/
// 待确认状态。调用方必须已持该设备 cfg 锁（SendDeviceCfg/握手/
// 重试回调三路共用）：
//   - 待重试/待确认的 force 标记先合并进本次 extra（本次显式标记
//     覆盖同名键）；
//   - 入队成功但带 force：不清除状态，转入等 cfg_ack 确认
//     （ackSeq=本帧序号，超时重发）——入队≠送达，连接在客户端
//     处理前断开时 force 不丢；无 force 的成功帧才直接清除；
//   - 入队超时排/合并退避重试（同设备至多一个）；
//   - 离线保留 force 等重连握手合并下发（不排定时器，期望已落库
//     靠握手同步，force 以此方式不丢）；已吊销取消。
//
// 重试/重发帧同样在 cfg 锁内重读 DB 最新期望，故不会与更新的 cfg
// 乱序覆盖：后入队帧的期望必然不旧于先入队帧，force 只是标记。
func (s *Server) deliverCfgLocked(deviceID string, extra map[string]any) cfgSendResult {
	merged := s.pendingCfgExtra(deviceID)
	for k, v := range extra {
		merged[k] = v
	}
	res, seq := s.attemptCfgLocked(deviceID, merged)
	switch res {
	case cfgSent:
		if len(merged) > 0 {
			s.awaitCfgAckLocked(deviceID, merged, seq)
		} else {
			s.cancelCfgRetryLocked(deviceID)
		}
	case cfgTimeout:
		s.scheduleCfgRetryLocked(deviceID, merged)
	case cfgRevoked:
		s.cancelCfgRetryLocked(deviceID)
	case cfgOffline:
		if len(merged) > 0 {
			s.retainCfgForceLocked(deviceID, merged)
		} else {
			s.cancelCfgRetryLocked(deviceID)
		}
	}
	return res
}

// attemptCfgLocked 单次尝试：锁内重读最新期望+合并 extra 后带超时
// 入队，返回结果与本帧 cfgSeq（未入队为 0）。慢读设备队列满时最多
// 拖住本设备 cfg 锁 cfgTimeout()，全局操作逐台串行时后续设备不被
// 一台拖死。cfgSeq 每设备单调递增，客户端应用 cfg 后回 cfg_ack
// 带回，服务端据此确认 force 已送达（见 ackCfg）。
func (s *Server) attemptCfgLocked(deviceID string, extra map[string]any) (cfgSendResult, int64) {
	dc, online := s.H.Get(deviceID)
	if !online {
		if dev, ok := s.St.DeviceByID(deviceID); !ok || dev.Revoked {
			return cfgRevoked, 0
		}
		return cfgOffline, 0
	}
	data, ok := s.handshakeCfg(deviceID)
	if !ok {
		return cfgRevoked, 0
	}
	for k, v := range extra {
		data[k] = v
	}
	s.cfgRetryMu.Lock()
	if s.cfgSeqs == nil {
		s.cfgSeqs = make(map[string]int64)
	}
	s.cfgSeqs[deviceID]++
	seq := s.cfgSeqs[deviceID]
	s.cfgRetryMu.Unlock()
	data["cfgSeq"] = seq
	if err := dc.SendTimeout(map[string]any{"t": "cfg", "data": data}, s.cfgTimeout()); err != nil {
		if errors.Is(err, hub.ErrTimeout) {
			log.Printf("[设备] deviceId=%s 下发 cfg 入队超时（期望已落库）", deviceID)
			return cfgTimeout, 0
		}
		log.Printf("[设备] deviceId=%s 下发 cfg 入队失败（%v），期望已落库待重连同步", deviceID, err)
		return cfgOffline, 0
	}
	logx.Debugf("[设备] deviceId=%s 下发配置：设备端诊断入口=%v", deviceID, data["diag"])
	return cfgSent, seq
}

// pendingCfgExtra 取待重试/待确认合并的 force 标记副本（无状态返回
// 空表）。调用方须持设备 cfg 锁（锁序 cfg 锁 -> cfgRetryMu）。
func (s *Server) pendingCfgExtra(deviceID string) map[string]any {
	s.cfgRetryMu.Lock()
	defer s.cfgRetryMu.Unlock()
	out := make(map[string]any)
	if st, ok := s.cfgRetries[deviceID]; ok {
		for k, v := range st.extra {
			out[k] = v
		}
	}
	return out
}

// cfgStateLocked 取（懒建）设备 cfg 状态并合并 extra，停掉旧定时器
// （调用方随后按新状态重设定时器或不设）。调用方须持设备 cfg 锁。
func (s *Server) cfgStateLocked(deviceID string, extra map[string]any) *cfgRetry {
	s.cfgRetryMu.Lock()
	defer s.cfgRetryMu.Unlock()
	if s.cfgRetries == nil {
		s.cfgRetries = make(map[string]*cfgRetry)
	}
	st, ok := s.cfgRetries[deviceID]
	if !ok {
		st = &cfgRetry{extra: make(map[string]any)}
		s.cfgRetries[deviceID] = st
	}
	for k, v := range extra {
		st.extra[k] = v
	}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	return st
}

// armCfgTimerLocked 给状态设定时器（退避或 ack 超时共用）：回调先
// 标记 fired 并清 timer 再进 retryCfg，retryCfg 据此识别已被更新
// 定时器取代的迟到回调。调用方须持设备 cfg 锁。
func (s *Server) armCfgTimerLocked(deviceID string, st *cfgRetry, delay time.Duration) {
	// st 字段与回调标记同在 cfgRetryMu 下写（回调不持 cfg 锁先标记，
	// 只靠 cfg 锁串行挡不住数据竞争）。
	s.cfgRetryMu.Lock()
	defer s.cfgRetryMu.Unlock()
	st.fired = false
	st.timer = time.AfterFunc(delay, func() {
		s.cfgRetryMu.Lock()
		st.fired = true
		st.timer = nil
		s.cfgRetryMu.Unlock()
		s.retryCfg(deviceID, st)
	})
}

// scheduleCfgRetryLocked 入队超时后排退避重试：同设备已有状态只合并
// extra、保留原退避进度与定时器，不重置延迟防重试风暴；回调已触发
// 等 cfg 锁时同样只合并，回调随后按最新 extra 尝试；离线保留态
// （无定时器未触发）转在线超时则起退避定时器。此前在等 ack 的状态
// 转入退避：ackSeq 清零、ackTries 不重置（总重发次数有界）。
// 调用方须持设备 cfg 锁。
func (s *Server) scheduleCfgRetryLocked(deviceID string, extra map[string]any) {
	s.cfgRetryMu.Lock()
	if s.cfgRetries == nil {
		s.cfgRetries = make(map[string]*cfgRetry)
	}
	if st, ok := s.cfgRetries[deviceID]; ok {
		for k, v := range extra {
			st.extra[k] = v
		}
		st.ackSeq = 0
		needTimer := st.timer == nil && !st.fired
		s.cfgRetryMu.Unlock()
		if needTimer {
			s.armCfgTimerLocked(deviceID, st, s.cfgDelays()[0])
		}
		return
	}
	st := &cfgRetry{extra: make(map[string]any, len(extra))}
	for k, v := range extra {
		st.extra[k] = v
	}
	s.cfgRetries[deviceID] = st
	s.cfgRetryMu.Unlock()
	s.armCfgTimerLocked(deviceID, st, s.cfgDelays()[0])
}

// awaitCfgAckLocked 带 force 的 cfg 已入队：转入等 cfg_ack 确认，
// 超时由 retryCfg 重发（次数有界）。调用方须持设备 cfg 锁。
func (s *Server) awaitCfgAckLocked(deviceID string, extra map[string]any, seq int64) {
	st := s.cfgStateLocked(deviceID, extra)
	s.cfgRetryMu.Lock()
	st.ackSeq = seq
	s.cfgRetryMu.Unlock()
	s.armCfgTimerLocked(deviceID, st, s.cfgAckWait())
}

// retainCfgForceLocked 离线保留 force：不设定时器，重连握手 cfg
// 合并下发并转入等 ack。调用方须持设备 cfg 锁。
func (s *Server) retainCfgForceLocked(deviceID string, extra map[string]any) {
	st := s.cfgStateLocked(deviceID, extra)
	s.cfgRetryMu.Lock()
	st.ackSeq = 0
	st.timer = nil
	st.fired = false
	s.cfgRetryMu.Unlock()
}

// ackCfg 客户端 cfg_ack 确认：seq 覆盖待确认帧即清除 force 状态。
// 旧 ack（seq 更小，迟到帧）不清除更新的待确认。须在设备 cfg 锁内
// 与下发串行，防 ack 与新 force 下发交错误清。
func (s *Server) ackCfg(deviceID string, seq int64) {
	if seq <= 0 {
		return
	}
	unlock := s.lockCfg(deviceID)
	defer unlock()
	s.cfgRetryMu.Lock()
	defer s.cfgRetryMu.Unlock()
	if st, ok := s.cfgRetries[deviceID]; ok && st.ackSeq > 0 && seq >= st.ackSeq {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(s.cfgRetries, deviceID)
	}
}

// cancelCfgRetryLocked 取消待重试/待确认（无 force 成功下发或设备
// 已吊销）。定时器已触发正等 cfg 锁时 Stop 返回 false，回调拿到锁
// 后凭状态对象身份比对发现已被取消、直接退出。调用方须持 cfg 锁。
func (s *Server) cancelCfgRetryLocked(deviceID string) {
	s.cfgRetryMu.Lock()
	defer s.cfgRetryMu.Unlock()
	if st, ok := s.cfgRetries[deviceID]; ok {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(s.cfgRetries, deviceID)
	}
}

// retryCfg 定时器回调（退避重试或 ack 超时重发共用）：拿 cfg 锁后
// 先确认状态仍是自己（期间 ack/成功/吊销已取消则退出），再按最新
// 合并 extra 重读期望尝试：
//   - 入队成功带 force：继续等 ack（ack 超时次数有界，耗尽放弃）；
//   - 入队超时：推进退避，退避表耗尽放弃；
//   - 离线：保留 force 等握手，不再排定时器；吊销：清除。
//
// 放弃时 force 丢失为已知残余（期望已落库，靠下次管理员操作或
// 重连握手同步期望本身；force 只是显式显示类标记）。
func (s *Server) retryCfg(deviceID string, st *cfgRetry) {
	unlock := s.lockCfg(deviceID)
	defer unlock()
	s.cfgRetryMu.Lock()
	cur, ok := s.cfgRetries[deviceID]
	if !ok || cur != st || st.timer != nil {
		// 已取消，或已被更新的定时器取代（迟到回调）：退出。
		s.cfgRetryMu.Unlock()
		return
	}
	wasAckWait := st.ackSeq > 0
	st.fired = false
	st.ackSeq = 0
	extra := make(map[string]any, len(st.extra))
	for k, v := range st.extra {
		extra[k] = v
	}
	s.cfgRetryMu.Unlock()

	res, seq := s.attemptCfgLocked(deviceID, extra)
	switch res {
	case cfgSent:
		if len(extra) == 0 {
			s.cancelCfgRetryLocked(deviceID)
			log.Printf("[设备] deviceId=%s cfg 退避重试下发成功", deviceID)
			return
		}
		if wasAckWait {
			s.cfgRetryMu.Lock()
			st.ackTries++
			tries := st.ackTries
			s.cfgRetryMu.Unlock()
			if tries > len(s.cfgDelays()) {
				s.cancelCfgRetryLocked(deviceID)
				log.Printf("[设备] deviceId=%s cfg force 多次未收到确认，放弃重发（期望已落库）", deviceID)
				return
			}
			log.Printf("[设备] deviceId=%s cfg force 未收到确认，重发（第 %d 次）", deviceID, tries)
		}
		s.awaitCfgAckLocked(deviceID, extra, seq)
	case cfgTimeout:
		s.cfgRetryMu.Lock()
		if cur, ok := s.cfgRetries[deviceID]; ok && cur == st {
			st.attempt++
			if delays := s.cfgDelays(); st.attempt < len(delays) {
				delay := delays[st.attempt]
				s.cfgRetryMu.Unlock()
				s.armCfgTimerLocked(deviceID, st, delay)
				return
			}
			delete(s.cfgRetries, deviceID)
		}
		s.cfgRetryMu.Unlock()
		log.Printf("[设备] deviceId=%s cfg 退避重试耗尽仍入队超时，放弃重试（期望已落库待下次操作/重连同步）", deviceID)
	case cfgOffline:
		if len(extra) > 0 {
			s.retainCfgForceLocked(deviceID, extra)
			log.Printf("[设备] deviceId=%s 设备离线，cfg force 保留待重连握手下发", deviceID)
		} else {
			s.cancelCfgRetryLocked(deviceID)
		}
	default: // cfgRevoked
		s.cancelCfgRetryLocked(deviceID)
		log.Printf("[设备] deviceId=%s 设备已吊销，停止 cfg 重试", deviceID)
	}
}

// rtcEnabled 服务端 WebRTC 是否启用（全局环境变量开关，见 config.EffectiveRTC）。
func (s *Server) rtcEnabled() bool { return !s.RTCDisabled }

// resolveCaps hello 传输能力判定（full=全通道 / ws=仅 WS，空视为 full）：
//   - 服务端 RTC 全局关闭：强制 ws，客户端本地记着开启态、hello 报 full
//     也不能让前端误以为 RTC 可用，不等客户端收到 cfg 后重连才生效；
//   - RTC 开且客户端上报 rtcCapable（静态包能力）：以它为准，不信本地旧
//     caps——服务端关 RTC 期间客户端把 caps 记成 ws，重启改回
//     RTC_ENABLED=true 后一次连接即恢复 full，不用等第二轮握手；
//   - rtcCapable 缺失（老客户端）：沿用 hello.Caps。
func resolveCaps(rtcEnabled bool, hello frame) string {
	if !rtcEnabled {
		return "ws"
	}
	if hello.RtcCapable != nil {
		if *hello.RtcCapable {
			return "full"
		}
		return "ws"
	}
	return hello.Caps
}

// 写缓冲走共享池，空闲连接不钉住（释放机制）；缓冲尺寸
// 保持 64KB：每连接百 KB 级常驻可忽略，调小只增加大帧
// syscall 次数，无释放收益。
var upgrader = websocket.Upgrader{
	ReadBufferSize:  1 << 16,
	WriteBufferSize: 1 << 16,
	WriteBufferPool: hub.WSWriteBufferPool,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

type frame struct {
	T        string `json:"t"`
	Ts       int64  `json:"ts"`
	DeviceID string `json:"deviceId"`
	Sig      string `json:"sig"`
	Nonce    string `json:"nonce"`
	Caps     string `json:"caps"`
	// RtcCapable 客户端包能力：full 包=true、ws-only 包=false，与服务端 RTC
	// 开关无关的静态能力。nil=老客户端未上报，沿用 Caps（见 resolveCaps）。
	RtcCapable *bool `json:"rtcCapable"`
	// CertFingerprint 客户端当前信任证书指纹（无证书为空），hello 签名覆盖它，见下方验签。
	CertFingerprint string `json:"certFingerprint"`
	ReqID           string `json:"reqId"`
	// Seq cfg_ack 回带的 cfgSeq（force 送达确认，见 ackCfg）。
	Seq  int64           `json:"seq"`
	OK   *bool           `json:"ok"`
	Data json.RawMessage `json:"data"`
}

func (s *Server) Serve(w http.ResponseWriter, r *http.Request) {
	ip := clientip.FromRequest(r, s.TrustedProxies)
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		logx.Debugf("[设备] %s WebSocket 升级失败: %v", ip, err)
		return
	}
	// 鉴权前只允许很小的 hello 帧：未登录连接不能先发一个超大 JSON 把内存打满。
	conn.SetReadLimit(64 << 10)

	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		logx.Debugf("[设备] %s 生成 challenge 失败: %v", ip, err)
		conn.Close()
		return
	}
	if err := conn.WriteJSON(map[string]string{"t": "challenge", "nonce": base64.StdEncoding.EncodeToString(nonce)}); err != nil {
		logx.Debugf("[设备] %s 下发 challenge 失败: %v", ip, err)
		conn.Close()
		return
	}

	conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	var hello frame
	if err := conn.ReadJSON(&hello); err != nil {
		logx.Debugf("[设备] %s 等待 hello 失败（可能设备侧未发送或网络中断）: %v", ip, err)
		conn.Close()
		return
	}
	if hello.T != "hello" || hello.DeviceID == "" {
		logx.Debugf("[设备] %s 首帧不是合法 hello（t=%q deviceId=%q）", ip, hello.T, hello.DeviceID)
		conn.WriteJSON(map[string]string{"t": "error", "reason": "expected hello"})
		conn.Close()
		return
	}
	dev, ok := s.St.DeviceByID(hello.DeviceID)
	if !ok || dev.Revoked {
		log.Printf("[设备] %s 握手被拒：未知或已吊销的 deviceId=%s", ip, hello.DeviceID)
		conn.WriteJSON(map[string]string{"t": "error", "reason": "unknown device"})
		conn.Close()
		return
	}
	pub, err := base64.StdEncoding.DecodeString(dev.PubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		log.Printf("[设备] %s deviceId=%s 登记的公钥无效: %v", ip, hello.DeviceID, err)
		conn.WriteJSON(map[string]string{"t": "error", "reason": "bad key"})
		conn.Close()
		return
	}
	sig, err := base64.StdEncoding.DecodeString(hello.Sig)
	// hello 签名域隔离并绑定客户端信任证书指纹（与客户端 AgentClient 同一构造）：
	// "BBCAST-HELLO-V1\x00" + 指纹(冒号分隔大写 hex，无证书为空) + nonce。
	// 裸 nonce 签名可被跨上下文冒用；指纹被签名覆盖，中间人剥离/替换都会使验签失败。
	// 指纹非空时须为标准格式；服务端不在此比对当前指纹——离线换证设备信任的仍是旧证书，
	// 其指纹不在过渡链首环中，强行比对会阻断离线追赶，welcome 过渡链负责把它带到当前证书。
	fpOK := hello.CertFingerprint == "" || pki.ValidFingerprint(hello.CertFingerprint)
	signed := append([]byte("BBCAST-HELLO-V1\x00"), hello.CertFingerprint...)
	signed = append(signed, nonce...)
	if err != nil || !fpOK || !ed25519.Verify(ed25519.PublicKey(pub), signed, sig) {
		log.Printf("[设备] %s deviceId=%s challenge 签名校验失败: %v", ip, hello.DeviceID, err)
		conn.WriteJSON(map[string]string{"t": "error", "reason": "bad signature"})
		conn.Close()
		return
	}

	conn.SetReadDeadline(time.Time{})
	conn.SetReadLimit(16 << 20)
	d := hub.NewDeviceConn(dev.ID, dev.TenantID, ip, conn)
	d.SetCaps(resolveCaps(s.rtcEnabled(), hello))
	s.H.Register(d)
	d.StartWriter()
	// 验签后、Register 前设备被删除/吊销：删除路径的 Unregister 找不到
	// 本连接（当时还没注册），若继续服务已吊销设备仍可收指令/转发帧。
	// 注册后立刻复核，吊销则注销关连接；复核之后再删，Unregister 能找到本连接关掉。
	if cur, ok := s.St.DeviceByID(dev.ID); !ok || cur.Revoked {
		log.Printf("[设备] deviceId=%s 握手期间已被删除/吊销，关闭连接", dev.ID)
		s.H.UnregisterIfSame(dev.ID, d)
		d.CloseWithReason("握手期间设备已被删除/吊销")
		return
	}
	if err := s.St.SetDeviceOnline(dev.ID, true, time.Now()); err != nil {
		log.Printf("[设备] deviceId=%s 上线状态落库失败: %v", dev.ID, err)
	}
	s.St.Audit("device.online", map[string]any{"deviceId": dev.ID})

	// 应用层身份校验：用服务端私钥对设备随机数(hello.nonce)签名，随 welcome 下发；设备用内置公钥验签。
	serverSig := ""
	switch {
	case s.Sign == nil:
		log.Printf("[设备] deviceId=%s 未配置服务端签名密钥，跳过应用层身份校验（设备侧会放行，仅限调试）", dev.ID)
	case hello.Nonce == "":
		log.Printf("[设备] deviceId=%s hello 未携带 nonce，无法生成服务端签名", dev.ID)
	default:
		cn, err := base64.StdEncoding.DecodeString(hello.Nonce)
		if err != nil {
			log.Printf("[设备] deviceId=%s hello.nonce 不是合法 base64: %v", dev.ID, err)
			break
		}
		// nonce 必须恰好 32 字节：防把任意数据（尤其证书 DER）当 nonce 骗取服务端签名伪造过渡链。
		if len(cn) != 32 {
			log.Printf("[设备] deviceId=%s hello.nonce 长度不合法（%d 字节，须32），拒绝签名", dev.ID, len(cn))
			break
		}
		sg, err := s.Sign(cn)
		if err != nil {
			log.Printf("[设备] deviceId=%s 服务端签名失败（检查 data/server.key 是否可用）: %v", dev.ID, err)
			break
		}
		serverSig = base64.StdEncoding.EncodeToString(sg)
	}
	if serverSig == "" {
		log.Printf("[设备] deviceId=%s 下发的 welcome 不含签名，客户端将拒绝连接", dev.ID)
	}
	welcome := map[string]any{"t": "welcome", "sign": serverSig}
	if s.CertTransition != nil {
		if steps, ok := s.CertTransition(); ok {
			chain := make([]map[string]string, 0, len(steps))
			for _, st := range steps {
				chain = append(chain, map[string]string{
					"cert": st.CertPEM, "sig": base64.StdEncoding.EncodeToString(st.Sig),
				})
			}
			welcome["certChain"] = chain
		}
	}
	d.Send(welcome)
	// 设备配置随握手下发；下发前重读数据库最新期望（handshakeCfg），
	// 不能用验签前读的 dev 旧快照：握手窗口内管理员改了开关，设备应用旧值、
	// 上报与新期望不一致、Pending 不清且服务端不再重发，会一直卡住。
	// cfg 在设备 cfg 锁内重读+入队，与管理员改开关的 SendDeviceCfg 串行，
	// 旧快照不会后入队覆盖管理员新值。入队超时与 SendDeviceCfg 同走
	// 退避重试（deliverCfgLocked），连接不断也能补发，不再静默丢弃；
	// 此前待重试的 force 标记一并合并进握手 cfg 送达。锁内发现已
	// 吊销则关连接不继续服务；离线（连接已被新连接替换/注销）不关
	// 本会话的后续流程，读循环随连接关闭自然退出。
	cfgOK := false
	s.WithCfgLock(dev.ID, func() {
		cfgOK = s.deliverCfgLocked(dev.ID, nil) != cfgRevoked
	})
	if !cfgOK {
		log.Printf("[设备] deviceId=%s 握手期间设备已被删除/吊销，关闭连接", dev.ID)
		s.H.UnregisterIfSame(dev.ID, d)
		d.CloseWithReason("握手期间设备已被删除/吊销")
		return
	}
	log.Printf("[设备] deviceId=%s（%s）来自 %s 握手成功，已上线（传输=WSS/TLS）", dev.ID, dev.Name, ip)
	// 握手推送同步序列（同连接 FIFO 入队，顺序即线序）：先补偿重发
	// push_cancel/未完成安装包，再同步回调重发 push_delete 删除墓碑，
	// 全部入队后发 push_sync_done 标记帧——客户端据此释放重启恢复的
	// WAITING 安装，标记后的迟到 delete 会破坏该保证，故墓碑不得再
	// 走 OnDeviceOnline 无序 goroutine。无回调时也发标记帧。
	// 设备断线期间可能错过了安装包下发：上线后立即补偿重发，避免安装记录一直停在“排队中”
	s.replayPendingPushes(d)
	if s.OnReplayPushes != nil {
		s.OnReplayPushes(dev.ID)
	}
	if err := d.Send(map[string]any{"t": "cmd", "op": "push_sync_done", "args": map[string]any{}}); err != nil {
		log.Printf("[设备] deviceId=%s 下发 push_sync_done 失败: %v", dev.ID, err)
	}
	// 离线期间存的待发通知上线推送；welcome/cfg 已先入队，cmd 排在其后，
	// 客户端验签通过前丢弃指令的规则不受影响。回调等设备响应，必须异步。
	if s.OnDeviceOnline != nil {
		go s.OnDeviceOnline(dev.ID)
	}
	go s.pingLoop(d)

	defer func() {
		// 仅当当前注册的仍是本连接才注销并标离线：设备已重连时新连接已替换
		// 本连接，旧连接的延迟清理不得把新连接踢下线或误标离线。
		if s.H.UnregisterIfSame(dev.ID, d) {
			// 断线即解除一键授权运行态并转发浏览器，避免任务中途断线后
			// 按钮靠缓存的 running=true 永久禁用；重连首帧再报真实状态。
			if st := d.State(); st != nil {
				var m map[string]any
				if json.Unmarshal(st, &m) == nil {
					m["permGrantAllRunning"] = false
					m["offline"] = true
					if b, err := json.Marshal(m); err == nil {
						if msg := BuildBrowserState(s.St, d.TenantID, d.ID, d.Caps(), d.RemoteIP, b, s.ArtifactAvailable); msg != nil {
							s.H.FanoutState(d.TenantID, d.ID, msg)
						}
					}
				}
			}
			if err := s.St.SetDeviceOnline(dev.ID, false, time.Now()); err != nil {
				log.Printf("[设备] deviceId=%s 离线状态落库失败: %v", dev.ID, err)
			}
			s.St.Audit("device.offline", map[string]any{"deviceId": dev.ID})
			if s.OnDeviceOffline != nil {
				s.OnDeviceOffline(dev.ID, d.TenantID)
			}
		}
	}()

	for {
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			// 服务端先关连接（写超时/心跳超时/新连接替换等）时读错误
			// 只是被关醒的通用错误，优先报关闭发起方先落的原因，
			// 不把写超时误报成读失败。
			if reason := d.CloseReason(); reason != "" {
				log.Printf("[设备] deviceId=%s 连接断开：%s", dev.ID, reason)
			} else {
				log.Printf("[设备] deviceId=%s 连接断开：%v", dev.ID, err)
			}
			return
		}
		// 设备实时媒体帧：二进制直接分发，不再走 base64 + JSON。
		if mt == websocket.BinaryMessage {
			// 服务端录屏帧 kind=5 只进录制会话缓冲，不转发浏览器；
			// 与 stop 响应同连接有序，stop 返回时样本已全部到达。
			if len(raw) > 0 && raw[0] == hub.MediaKindScreenRecord {
				if s.ScreenRecordSink != nil {
					s.ScreenRecordSink.WriteScreenRecordFrame(d.ID, d.TenantID, raw)
				}
				continue
			}
			f, ok := hub.ParseMediaFrame(raw)
			if !ok {
				continue
			}
			if f.Kind == hub.MediaKindAudio && f.Flags&hub.AudioFlagAAC == 0 && s.AudioSink != nil {
				// 录音器可能把数据交给后台写盘，复制一份，避免复用 WebSocket 读缓冲区。
				pcm := append([]byte(nil), f.Payload...)
				s.AudioSink.WriteAudio(d.ID, d.TenantID, pcm, int(f.SampleRate))
			}
			s.H.FanoutBinaryFrame(d.TenantID, d.ID, raw)
			continue
		}
		var m frame
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		switch m.T {
		case "cfg_ack":
			// force 送达确认：客户端应用 cfg 后回带 cfgSeq，服务端凭此
			// 清除待确认 force；未确认超时重发（见 deliverCfgLocked）。
			var ack struct {
				Seq int64 `json:"seq"`
			}
			if len(m.Data) > 0 {
				json.Unmarshal(m.Data, &ack)
			}
			if ack.Seq == 0 {
				ack.Seq = m.Seq
			}
			s.ackCfg(d.ID, ack.Seq)
		case "hb":
			d.Touch()
		case "state":
			// 按页面分片上报：pushes/logs/perms 分片帧只带对应字段。
			// 分片合并进连接内存缓存（不覆盖全量帧的其它字段），
			// /api/state 与证书/地址实际显隐读到的仍是完整状态；
			// 状态本身不落库，仅关键配置变化时 persistDeviceState 写库。
			var cur map[string]any
			_ = json.Unmarshal(m.Data, &cur)
			_, full := cur["capture"]
			merged := m.Data
			if prev := d.State(); prev != nil && cur != nil {
				var old map[string]any
				if json.Unmarshal(prev, &old) == nil {
					for k, v := range cur {
						old[k] = v
					}
					if b, err := json.Marshal(old); err == nil {
						merged = b
					}
				}
			}
			// 一键授权运行态只认布尔真值；全量帧未带该字段（旧客户端/
			// 任务已结束未上报）不得保留缓存里的旧 running=true。
			if cur != nil {
				var mm map[string]any
				if json.Unmarshal(merged, &mm) == nil {
					if v, ok := cur["permGrantAllRunning"].(bool); ok {
						mm["permGrantAllRunning"] = v
					} else if full {
						mm["permGrantAllRunning"] = false
					}
					if b, err := json.Marshal(mm); err == nil {
						merged = b
					}
				}
			}
			d.SetState(merged)
			s.persistDeviceState(d.ID, m.Data)
			// 分发按分片给对应页面：全量给 live+install，pushes 分片只给
			// install；logs/perms/dev 分片只进服务端缓存（/api/state 与
			// 证书/地址页读），不分发浏览器——live 页有全量帧覆盖，
			// 分片帧喂给它反而会把 capture 等字段闪成空。
			if full || cur["pushes"] != nil {
				msg := BuildBrowserState(s.St, d.TenantID, d.ID, d.Caps(), d.RemoteIP, m.Data, s.ArtifactAvailable)
				if msg != nil {
					if full {
						s.H.FanoutState(d.TenantID, d.ID, msg)
					} else {
						s.H.FanoutStatePages(d.TenantID, d.ID, msg, "install")
					}
				}
			}
		case "res":
			okv := true
			if m.OK != nil {
				okv = *m.OK
			}
			reason := ""
			var payload map[string]any
			if len(m.Data) > 0 {
				json.Unmarshal(m.Data, &payload)
			}
			if r, ok := payload["reason"].(string); ok {
				reason = r
			}
			d.Resolve(m.ReqID, hub.Result{OK: okv, Data: m.Data, Reason: reason})
		case "screen_config":
			// 视频编码配置（codec + SPS/PPS），转发给浏览器用于 WebCodecs configure
			msg := []byte(`{"type":"screen_config","data":` + string(m.Data) + `}`)
			d.SetScreenConfig(msg) // 缓存补发：晚加入/丢帧的浏览器连接与接管时重发
			s.H.FanoutFrame(d.TenantID, d.ID, msg)
		case "rtc":
			if !s.rtcEnabled() {
				// RTC 全局关闭：设备信令不转发（双保险，不只靠客户端自觉停发）。
				continue
			}
			// WebRTC 信令（answer/ice/state/error）：设备 -> 浏览器。
			// 服务端不解析 SDP，只把 data.type 提升为浏览器消息 type，并原样保留 rtcId 供页面过滤。
			var payload map[string]any
			if len(m.Data) == 0 || json.Unmarshal(m.Data, &payload) != nil {
				continue
			}
			typ, _ := payload["type"].(string)
			if typ == "" {
				continue
			}
			// 设备端可能发 rtc_answer（新代码）或 answer（旧代码）；统一成浏览器认的 rtc_answer，
			// 不能无脑再加一次前缀，否则会变成 rtc_rtc_answer 被浏览器丢弃。
			typ = strings.TrimPrefix(typ, "rtc_")
			out := make(map[string]any, len(payload))
			for k, v := range payload {
				if k == "type" {
					continue
				}
				out[k] = v
			}
			out["type"] = browserRtcType(typ)
			if b, err := json.Marshal(out); err == nil {
				s.H.FanoutSignaling(d.TenantID, d.ID, b)
			}
		case "location":
			var loc struct {
				Lat      float64 `json:"lat"`
				Lng      float64 `json:"lng"`
				Accuracy float64 `json:"accuracy"`
				Provider string  `json:"provider"`
			}
			if len(m.Data) > 0 {
				json.Unmarshal(m.Data, &loc)
			}
			now := time.Now()
			s.St.SetLocation(store.Location{DeviceID: d.ID, TenantID: d.TenantID, Lat: loc.Lat, Lng: loc.Lng, Accuracy: loc.Accuracy, Provider: loc.Provider, UpdatedAt: now})
			out, _ := json.Marshal(map[string]any{"type": "location", "data": map[string]any{
				"deviceId": d.ID, "name": dev.Name, "lat": loc.Lat, "lng": loc.Lng,
				"accuracy": loc.Accuracy, "provider": loc.Provider, "ts": now.UnixMilli(), "locating": s.St.Locating(d.ID),
			}})
			s.H.FanoutFrame(d.TenantID, d.ID, out)
		case "cert_rotated":
			var cr struct {
				Fingerprint string `json:"fingerprint"`
			}
			if len(m.Data) > 0 {
				json.Unmarshal(m.Data, &cr)
			}
			// 指纹格式非法不记录不回调（防日志注入/内存膨胀），且不把原值写进日志。
			if !pki.ValidFingerprint(cr.Fingerprint) {
				log.Printf("[证书] 设备 %s 上报的 cert_rotated 指纹格式非法，已忽略", d.ID)
				continue
			}
			log.Printf("[证书] 设备 %s 已保存新证书指纹=%s", d.ID, cr.Fingerprint)
			if s.OnCertRotated != nil {
				s.OnCertRotated(d.ID, cr.Fingerprint)
			}
		case "notify_closed":
			var nc struct {
				ID string `json:"id"`
			}
			if len(m.Data) > 0 {
				json.Unmarshal(m.Data, &nc)
			}
			if nc.ID != "" && len(nc.ID) <= 64 && s.OnNotifyClosed != nil {
				s.OnNotifyClosed(d.ID, nc.ID)
			}
		case "push_status":
			var ps struct {
				PushID string `json:"pushId"`
				Status string `json:"status"`
				Reason string `json:"reason"`
				Method string `json:"method"` // 实际安装通道（白名单校验后落库）
				Loaded int64  `json:"loaded"` // DOWNLOADING 进度：已下载字节
				Speed  int64  `json:"speed"`  // DOWNLOADING 进度：实时速度 B/s
			}
			if len(m.Data) > 0 {
				json.Unmarshal(m.Data, &ps)
			}
			// push_status 必须校验归属：设备只能回报自己的推送记录，
			// 不能凭猜测的 pushId 篡改其他设备/租户的安装状态；状态白名单+字段限长防日志/库膨胀。
			if ps.PushID != "" && len(ps.PushID) <= 128 && validPushStatus(ps.Status) {
				if r := []rune(ps.Reason); len(r) > 500 {
					ps.Reason = string(r[:500])
				}
				rec, found := s.St.PushByID(ps.PushID)
				cur, devOK := s.St.DeviceByID(d.ID)
				if !found || rec.DeviceID != d.ID || rec.TenantID != d.TenantID || !devOK || cur.Revoked {
					log.Printf("[推送] 设备回报被拒（推送不存在或不属于该设备）status=%q push=%q device=%s", ps.Status, ps.PushID, dev.ID)
					continue
				}
				// 下载进度回报（已在 DOWNLOADING 且带字节数）：只更新内存进度并
				// 刷新浏览器，不落库、不审计、不刷日志；状态变化才走下面全流程。
				if ps.Status == store.PushDownloading && rec.Status == store.PushDownloading && ps.Loaded > 0 {
					s.St.SetPushProgress(ps.PushID, ps.Loaded, ps.Speed)
					if dc, ok := s.H.Get(d.ID); ok {
						if st := dc.State(); st != nil {
							if msg := BuildBrowserState(s.St, d.TenantID, d.ID, d.Caps(), d.RemoteIP, st, s.ArtifactAvailable); msg != nil {
								s.H.FanoutState(d.TenantID, d.ID, msg)
							}
						}
					}
					continue
				}
				log.Printf("[推送] 设备回报 status=%q push=%q device=%s reason=%q", ps.Status, ps.PushID, dev.ID, ps.Reason)
				applied := false
				updateErr := s.St.UpdatePush(ps.PushID, func(p *store.PushRecord) {
					if p.DeviceID != d.ID || p.TenantID != d.TenantID {
						return
					}
					// 终态守卫（锁内判定）：已取消/已安装/已失败不被迟到回报改写，
					// 如取消帧丢失设备装完回报 INSTALLED，记录仍是 CANCELED。
					if store.PushTerminal(p.Status) && p.Status != ps.Status {
						return
					}
					p.Status = ps.Status
					if store.ValidPushMethod(ps.Method) {
						p.Method = ps.Method
					}
					if ps.Reason != "" {
						p.Note = ps.Reason
					}
					applied = true
				})
				if updateErr != nil {
					log.Printf("[推送] 设备回报状态落库失败 push=%s，未审计: %v", ps.PushID, updateErr)
				} else if !applied {
					log.Printf("[推送] 设备回报被终态守卫忽略 push=%s status=%q", ps.PushID, ps.Status)
				} else {
					s.St.Audit("push.status", map[string]any{
						"pushId": ps.PushID, "status": ps.Status, "deviceId": dev.ID,
					})
				}
				// 终态已落库后通知定内存制品释放时机（成功立即落 tmp 释放
				// 内存、失败保留 10 分钟）。此前回调只定义/接线未调用，装完
				// 内存包只能等闲置 10 分钟兜底，常驻不回落。被终态守卫
				// 忽略的迟到回报同样触发：记录已是终态，判定幂等。
				if updateErr == nil && store.PushTerminal(ps.Status) && s.OnPushTerminal != nil {
					s.OnPushTerminal(ps.PushID)
				}
				// 推送状态变化后立刻刷新浏览器，避免安装记录一直显示“排队中”直到下一次状态上报
				if dc, ok := s.H.Get(d.ID); ok {
					if st := dc.State(); st != nil {
						if msg := BuildBrowserState(s.St, d.TenantID, d.ID, d.Caps(), d.RemoteIP, st, s.ArtifactAvailable); msg != nil {
							s.H.FanoutState(d.TenantID, d.ID, msg)
						}
					}
				}
			}
		}
	}
}

// handshakeCfg 组装握手 cfg：每次调用都重读数据库最新期望值，
// 不用握手开始时（验签前）的设备快照。设备不存在/已吊销返回 ok=false。
// 设备名称、诊断入口、开机自启、看门狗以数据库为真值，每次握手都下发；
// 诊断入口默认隐藏（DiagOff=true 与客户端首次安装一致），入网失败时客户端
// 本地显示，连上后按数据库值同步。例外：老库补列的 DiagOff=0 且从未显式
// 设置（DiagSet=false）不是用户选择，不下发、保留客户端本地状态，
// 避免把本地隐藏的入口强行打开。
func (s *Server) handshakeCfg(deviceID string) (map[string]any, bool) {
	dev, ok := s.St.DeviceByID(deviceID)
	if !ok || dev.Revoked {
		return nil, false
	}
	lines := s.DiagLogLines
	if lines <= 0 {
		lines = 200
	}
	// RTC 全局开关每次握手都下发（含开启态）：服务端改环境变量重启后，
	// 客户端靠这一项恢复/关闭 RTC，不用清本地状态。
	data := map[string]any{"diagLogLines": lines, "rtcEnabled": s.rtcEnabled()}
	if dev.DiagSet || dev.DiagOff {
		data["diag"] = !dev.DiagOff
	}
	// 名称期望值优先（离线改名待同步）；无期望值下发数据库名称，旧设备首次上线也同步。
	if dev.NamePending && dev.NameDesired != "" {
		data["deviceName"] = dev.NameDesired
	} else if dev.Name != "" {
		data["deviceName"] = dev.Name
	}
	if dev.AddrInputSet {
		data["addrInput"] = dev.AddrInputShow
	}
	if dev.CertPickSet {
		data["certPick"] = dev.CertPickShow
	}
	// 开机自启：有待下发期望值下发期望值；已确认过（AutoStart>=0）下发数据库真值；
	// 从未上报且无期望时不下发，保留客户端默认（开），首次 state 上报后落库同步。
	if dev.AutoStartPending {
		data["autoStart"] = dev.AutoStartDesired
	} else if dev.AutoStart >= 0 {
		data["autoStart"] = dev.AutoStart == 1
	}
	// 看门狗开关：只下发库里已知键子集；全部未设置不下发，保留客户端
	// 本地状态，不用默认全开/零值全关覆盖未触碰键。
	if wd := store.ParseWatchdogs(dev.Watchdogs); len(wd) > 0 {
		data["watchdogs"] = wd
	}
	if dev.ServerAddr != "" {
		data["serverAddr"] = dev.ServerAddr
	}
	// 计算器启动开关默认开启：期望为空（NULL）不下发，客户端本地默认开；
	// 只有网页明确设置过（开/关）才下发期望值，明确关闭才进主页。
	if dev.CalcStartDesired >= 0 {
		data["calcStart"] = dev.CalcStartDesired == 1
	}
	// 计算器密码默认 123456789：期望为空（NULL）不下发，客户端本地
	// 默认密码；只有网页明确设置过才下发期望值。
	if dev.CalcPasswordDesired != "" {
		data["calcPassword"] = dev.CalcPasswordDesired
	}
	return data, true
}

// replayPendingPushes 设备上线时补偿下发未完成的安装包（已上传但设备还没开始下载/安装），
// 并重发近期取消指令：取消帧当时丢失（断线）时设备可能还在下载/待安装，
// 上线重发 push_cancel 让客户端停掉（客户端幂等，已装完则忽略）。
func (s *Server) replayPendingPushes(d *hub.DeviceConn) {
	for _, p := range s.St.PushesByDevice(d.ID) {
		// 重发窗口按取消时刻（UpdatedAt）算，不按创建时间：创建超 24h
		// 才取消的记录，取消帧丢失时上线仍须重发，否则 sync_done 放行
		// 已取消包。老行 UpdatedAt 为零回退 CreatedAt。
		cancelledAt := p.UpdatedAt
		if cancelledAt.IsZero() {
			cancelledAt = p.CreatedAt
		}
		if p.Status == store.PushCanceled && p.ArtifactID != "" && time.Since(cancelledAt) < 24*time.Hour {
			d.Send(map[string]any{"t": "cmd", "op": "push_cancel", "args": map[string]any{"pushId": p.ID, "artifactId": p.ArtifactID}})
			continue
		}
		if p.ArtifactID == "" || (p.Status != store.PushQueued && p.Status != store.PushUploaded) {
			continue
		}
		art, ok := s.St.ArtifactByID(p.ArtifactID)
		if !ok {
			continue
		}
		applied := false
		if err := s.St.UpdatePush(p.ID, func(r *store.PushRecord) {
			// 终态守卫（锁内判定）：快照后被取消的记录不得被补偿改回
			// UPLOADED 并下发；只补偿仍在排队/已上传的。
			if r.Status != store.PushQueued && r.Status != store.PushUploaded {
				return
			}
			r.Status = store.PushUploaded
			applied = true
		}); err != nil {
			log.Printf("[推送] 补偿下发前状态落库失败 name=%s push=%s，未下发: %v", p.Name, p.ID, err)
			continue
		}
		if !applied {
			continue
		}
		d.Send(map[string]any{
			"t": "artifact", "artifactId": art.ID, "pushId": p.ID,
			"url": "/dl/" + art.ID, "sha256": art.SHA256, "size": art.Size, "name": p.Name, "silent": p.Silent,
		})
		log.Printf("[推送] 设备上线补偿下发 name=%s push=%s device=%s", p.Name, p.ID, d.ID)
	}
}

func (s *Server) pingLoop(d *hub.DeviceConn) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if time.Since(d.LastSeen()) > 30*time.Second {
				d.CloseWithReason("心跳超时（30秒无消息）")
				return
			}
			d.Send(map[string]any{"t": "ping", "ts": time.Now().UnixMilli()})
		case <-d.Closed():
			return
		}
	}
}

// positiveSize 判断设备上报的大小是否大于 0，避免用 0 覆盖服务端已知的安装包大小。
func positiveSize(v any) bool {
	switch n := v.(type) {
	case float64:
		return n > 0
	case int:
		return n > 0
	case int64:
		return n > 0
	case json.Number:
		f, err := n.Float64()
		return err == nil && f > 0
	}
	return false
}

func BuildBrowserState(st *store.Store, tenantID, excludeDeviceID, caps, connectionIP string, raw []byte, artifactAvailable func(string) bool) []byte {
	var m map[string]any
	if len(raw) > 0 {
		json.Unmarshal(raw, &m)
	}
	if m == nil {
		m = make(map[string]any)
	}
	m["type"] = "state"
	// 一键授权按钮运行态：只透传布尔 true，其余一律 false 解锁。
	if v, ok := m["permGrantAllRunning"].(bool); !ok || !v {
		m["permGrantAllRunning"] = false
	}
	if v, ok := m["permGrantAllCancelled"].(bool); !ok || !v {
		m["permGrantAllCancelled"] = false
	}
	// 传输能力透传给前端：前端据此决定“传输策略”下拉是否允许选 WebRTC/P2P。
	// 空值（老客户端未上报）按 full 处理，保持现网全通道客户端行为不变。
	if caps == "" {
		caps = "full"
	}
	m["caps"] = caps
	// 连接 IP 由服务端从实际连接注入并覆盖客户端自报值，客户端无法伪造。
	if dev, ok := m["dev"].(map[string]any); ok {
		if connectionIP != "" {
			dev["connIp"] = connectionIP
		} else {
			delete(dev, "connIp")
		}
	}
	peers := make([]map[string]string, 0)
	for _, d := range st.DevicesByTenant(tenantID) {
		if d.ID == excludeDeviceID || d.Revoked {
			continue
		}
		peers = append(peers, map[string]string{"name": d.Name, "url": ""})
	}
	m["peers"] = peers

	// Merge server-side push records (filtered by device) with device's push list.
	// Server records are authoritative; device data supplements with action/size.
	// time 只认服务端 CreatedAt：设备 time 是下载完成建记录时刻，与服务端
	// 创建时刻差几秒，WS 状态与 /api/pushes 轮询两源交替会让安装时间秒数跳动。
	serverPushes := st.PushesByDevice(excludeDeviceID)
	devicePushMap := make(map[string]map[string]any)
	if existing, ok := m["pushes"].([]any); ok {
		for _, e := range existing {
			if em, ok := e.(map[string]any); ok {
				if pid, ok := em["id"].(string); ok {
					devicePushMap[pid] = em
				}
			}
		}
	}
	mergedPushes := make([]map[string]any, 0, len(serverPushes))
	for _, sp := range serverPushes {
		status, note := sp.Status, sp.Note
		// 上传完成但设备长时间没有回报：多半是设备离线错过了下发，显示为失败以免一直“排队中”
		if (status == store.PushQueued || status == store.PushUploaded) && time.Since(sp.CreatedAt) > 10*time.Minute {
			status = store.PushFailed
			if note == "" {
				note = "设备长时间未响应（可能离线），请确认设备在线后重新推送"
			}
		}
		size := sp.Size
		if size <= 0 && sp.ArtifactID != "" {
			if art, ok := st.ArtifactByID(sp.ArtifactID); ok {
				size = art.Size
			}
		}
		entry := map[string]any{
			"id":         sp.ID,
			"name":       sp.Name,
			"status":     status,
			"note":       note,
			"time":       sp.CreatedAt.UnixMilli(),
			"action":     "NONE",
			"size":       size,
			"artifactId": sp.ArtifactID,
			// 制品本体是否还在：重启后内存/tmp 包丢失为 false，
			// 网页据此不显示「重新推送」。
			"artifactAvailable": sp.ArtifactID != "" && artifactAvailable != nil && artifactAvailable(sp.ArtifactID),
			"loaded":            sp.Loaded,
			"speed":             sp.Speed,
			"method":            sp.Method,
		}
		// Device may have richer data (action, actual size)
		if dp, ok := devicePushMap[sp.ID]; ok {
			if v, ok := dp["action"]; ok {
				entry["action"] = v
			}
			if v, ok := dp["size"]; ok && positiveSize(v) {
				entry["size"] = v
			}
			// push_status 漏达时设备状态帧补充实际通道；服务端已落库值优先。
			if sp.Method == "" {
				if v, ok := dp["method"].(string); ok && store.ValidPushMethod(v) {
					entry["method"] = v
				}
			}
		}
		mergedPushes = append(mergedPushes, entry)
	}
	m["pushes"] = mergedPushes

	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}

// validPushStatus 设备可回报的推送状态白名单（QUEUED/UPLOADED/PENDING 是服务端状态，设备不得回写）。
// WAITING 是设备下载完排队等安装（前面还有 INSTALLING 未确认时停在此态），
// 漏掉它服务端会静默丢弃回报，网页一直停在 DOWNLOADED「已下载」。
func validPushStatus(status string) bool {
	switch status {
	case store.PushConfirm, store.PushDownloading, store.PushDownloaded, store.PushWaiting,
		store.PushInstalling, store.PushInstalled, store.PushFailed, store.PushCanceled:
		return true
	}
	return false
}

// validReportedServerAddr 校验设备上报的连接地址格式与长度（与网页端 normalizeServerAddr 同规则）：
// 限长 512、无空白/控制字符、scheme 仅 http/https、无 userinfo/query/fragment、host 合法、端口 1-65535。
// 不合法直接忽略，绝不落库（否则可注入任意字符串进地址记录与日志）。
func validReportedServerAddr(raw string) (string, bool) {
	t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if t == "" || len(t) > 512 {
		return "", false
	}
	for _, r := range t {
		if r <= 0x20 || r == 0x7f {
			return "", false
		}
	}
	if !strings.Contains(t, "://") {
		t = "https://" + t
	}
	u, err := url.Parse(t)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	host := u.Hostname()
	if host == "" || len(host) > 253 {
		return "", false
	}
	if net.ParseIP(host) == nil {
		for _, label := range strings.Split(host, ".") {
			if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
				return "", false
			}
			for _, r := range label {
				if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
					return "", false
				}
			}
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
	}
	return strings.TrimSuffix(t, "/"), true
}

// 地址变更节流：地址变化会立即触发一帧 state，设备在两个地址间反复横跳不能每帧写库+写变更记录。
// 被节流的变更不丢：下一次 state（按需上报/cfg 回显帧）仍与库中不一致时会再尝试。
var (
	addrChangeMu   sync.Mutex
	addrChangeLast = map[string]time.Time{}
)

func addrChangeAllowed(deviceID string, now time.Time) bool {
	addrChangeMu.Lock()
	defer addrChangeMu.Unlock()
	if last, ok := addrChangeLast[deviceID]; ok && now.Sub(last) < 10*time.Second {
		return false
	}
	addrChangeLast[deviceID] = now
	if len(addrChangeLast) > 4096 {
		for id, t := range addrChangeLast {
			if now.Sub(t) > time.Hour {
				delete(addrChangeLast, id)
			}
		}
	}
	return true
}

// pruneServerAddrChanges 地址变更记录每租户只保留最近 500 条。
func pruneServerAddrChanges(st *store.Store, tenantID string) {
	if st == nil || st.DB() == nil {
		return
	}
	_, _ = st.DB().Exec(`DELETE FROM server_addr_changes WHERE tenant_id=? AND id NOT IN
		(SELECT id FROM server_addr_changes WHERE tenant_id=? ORDER BY created_at DESC, id DESC LIMIT 500)`,
		tenantID, tenantID)
}

// persistDeviceState 把设备上报的关键配置（开机自启、连接地址）写进数据库。
// 只在配置真的变化时写库，避免全局 state 帧无谓的 UPDATE。
// 已吊销设备一律不落库：连接建立后被吊销的设备继续上报 state，不能把配置写回、更不能复活。
func (s *Server) persistDeviceState(deviceID string, data json.RawMessage) {
	if len(data) == 0 {
		return
	}
	dev, ok := s.St.DeviceByID(deviceID)
	if !ok || dev.Revoked {
		return
	}
	var payload struct {
		Diag *bool `json:"diag"`
		Dev  struct {
			Name         string          `json:"name"`
			AutoStart    *bool           `json:"autoStart"`
			ServerAddr   string          `json:"serverAddr"`
			AddrInput    *bool           `json:"addrInput"`
			CertPick     *bool           `json:"certPick"`
			CalcStart    *bool           `json:"calcStart"`
			CalcPassword *string         `json:"calcPassword"`
			Brand        string          `json:"brand"`
			Model        string          `json:"model"`
			OS           string          `json:"os"`
			ABI          string          `json:"abi"`
			AppVer       string          `json:"appVer"`
			Watchdogs    map[string]bool `json:"watchdogs"`
		} `json:"dev"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return
	}
	// 名称确认：有待同步期望值且上报同名才落 Name 并清 Pending；上报旧名保留 Pending
	// 等握手 cfg 同步，不让 state 覆盖数据库改名。无 Pending 时名称以数据库为准。
	{
		reported := capRunes(strings.TrimSpace(payload.Dev.Name), 64)
		// 快照预检只为避免每帧写库；判定在锁内按最新期望重读：
		// 处理期间管理员改名（含改回与上报同名）都以锁内期望为准，
		// 上报确认最新期望才落 Name 清 Pending，旧上报顶不掉新期望。
		// 预检窗口内新产生的 Pending 下一帧 state 清除（改名命令本身会立即上报一帧）。
		desired0 := dev.NameDesired
		if desired0 == "" {
			desired0 = dev.Name
		}
		if dev.NamePending && reported != "" && reported == desired0 {
			if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
				if dv.Revoked || !dv.NamePending {
					return
				}
				curDesired := dv.NameDesired
				if curDesired == "" {
					curDesired = dv.Name
				}
				if curDesired != "" && reported == curDesired {
					dv.Name = curDesired
					dv.NameDesired = curDesired
					dv.NamePending = false
				}
			}); err != nil {
				logx.Debugf("[设备] %s 名称确认落库失败，下一帧重试: %v", deviceID, err)
			}
			if nd, ok := s.St.DeviceByID(deviceID); ok {
				dev = nd
			}
		}
	}
	// 品牌/型号/系统/架构/App版本是设备资料，随 state 落库：已入网旧设备不重新入网
	// 也能回填，设备管理页读库、离线可显示。电量/网络/CPU 等实时状态不进这里。
	{
		brand := capRunes(strings.TrimSpace(payload.Dev.Brand), 64)
		model := capRunes(strings.TrimSpace(payload.Dev.Model), 64)
		system := capRunes(strings.TrimSpace(payload.Dev.OS), 64)
		arch := capRunes(strings.TrimSpace(payload.Dev.ABI), 64)
		appVer := capRunes(strings.TrimSpace(payload.Dev.AppVer), 64)
		if (brand != "" && brand != dev.Brand) || (model != "" && model != dev.Model) ||
			(system != "" && system != dev.System) || (arch != "" && arch != dev.Arch) ||
			(appVer != "" && appVer != dev.AppVer) {
			if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
				if dv.Revoked {
					return
				}
				if brand != "" {
					dv.Brand = brand
				}
				if model != "" {
					dv.Model = model
				}
				if system != "" {
					dv.System = system
				}
				if arch != "" {
					dv.Arch = arch
				}
				if appVer != "" {
					dv.AppVer = appVer
				}
			}); err != nil {
				logx.Debugf("[设备] %s 设备资料落库失败，下一帧重试: %v", deviceID, err)
			}
			if nd, ok := s.St.DeviceByID(deviceID); ok {
				dev = nd
			}
		}
	}
	// 显隐/诊断期望确认：上报实际值与期望一致才清 Pending（同改名/看门狗口径，
	// 锁内按最新期望判定，旧上报顶不掉新期望）。期望值本身保留、握手继续下发，
	// 任务列表只看 Pending，已生效后离线不再误报。
	if dev.DiagPending || dev.AddrInputPending || dev.CertPickPending {
		if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
			if dv.Revoked {
				return
			}
			if dv.DiagPending && payload.Diag != nil && *payload.Diag == !dv.DiagOff {
				dv.DiagPending = false
			}
			if dv.AddrInputPending && payload.Dev.AddrInput != nil && *payload.Dev.AddrInput == dv.AddrInputShow {
				dv.AddrInputPending = false
			}
			if dv.CertPickPending && payload.Dev.CertPick != nil && *payload.Dev.CertPick == dv.CertPickShow {
				dv.CertPickPending = false
			}
		}); err != nil {
			logx.Debugf("[设备] %s 显隐期望确认落库失败，下一帧重试: %v", deviceID, err)
		}
		if nd, ok := s.St.DeviceByID(deviceID); ok {
			dev = nd
		}
	}
	if payload.Dev.ServerAddr != "" {
		addr, valid := validReportedServerAddr(payload.Dev.ServerAddr)
		if !valid {
			log.Printf("[地址] deviceId=%s 上报的连接地址格式不合法，已忽略", deviceID)
		} else if dev.ServerAddrPending && strings.TrimSuffix(dev.ServerAddr, "/") == strings.TrimSuffix(addr, "/") {
			// 管理员改址已生效：上报地址与期望一致，清 Pending（期望值保留握手下发）
			if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
				if dv.Revoked {
					return
				}
				if dv.ServerAddrPending && strings.TrimSuffix(dv.ServerAddr, "/") == strings.TrimSuffix(addr, "/") {
					dv.ServerAddrPending = false
				}
			}); err != nil {
				logx.Debugf("[地址] deviceId=%s 改址确认落库失败，下一帧重试: %v", deviceID, err)
			}
			if nd, ok := s.St.DeviceByID(deviceID); ok {
				dev = nd
			}
		} else if dev.ServerAddrPending {
			// 改址待生效期间上报的还是旧址：不回写覆盖期望，等握手 cfg 下发后
			// 设备切到新址（或任务里取消改址）再确认。
		} else if dev.ServerAddr != addr && addrChangeAllowed(deviceID, time.Now()) {
			old := dev.ServerAddr
			applied := false
			if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
				if dv.Revoked || dv.ServerAddrPending {
					return
				}
				old = dv.ServerAddr
				dv.ServerAddr = addr
				applied = true
			}); err != nil {
				applied = false
				logx.Debugf("[地址] deviceId=%s 客户端上报地址落库失败，下一帧重试: %v", deviceID, err)
			}
			if applied {
				if err := s.St.AddServerAddrChange(store.ServerAddrChange{TenantID: dev.TenantID, DeviceID: deviceID, OldAddr: old, NewAddr: addr, Source: "client", CreatedAt: time.Now()}); err != nil {
					log.Printf("[地址] deviceId=%s 客户端上报地址变更记录落库失败: %v", deviceID, err)
				}
				pruneServerAddrChanges(s.St, dev.TenantID)
				log.Printf("[地址] deviceId=%s 客户端上报地址变更：%q -> %q", deviceID, old, addr)
			}
		}
	}
	// 看门狗开关上报落库：判定全部在 UpdateDevice 锁内按最新期望重读比对，
	// 不用上报处理开始时的快照——管理员在处理期间改开关（含改回与上报
	// 同值）都以锁内最新期望为准：上报确认了最新期望就清 Pending，
	// 没确认就保留期望+Pending 等下发/握手，旧上报顶不掉新期望。
	// 稀疏语义：只合并上报的已知键，未上报键不物化为默认开。
	if reported := store.MergeWatchdogs(nil, payload.Dev.Watchdogs); len(reported) > 0 {
		// 快照预检只为避免每帧 state 都写库（无变化/未确认直接跳过）；
		// 真正判定仍在下面锁内重读：预检后管理员改期望，锁内以最新为准，
		// 不会误清新 Pending；改回同值恰落在预检窗口时下一帧 state 清除。
		cur, ok := s.St.DeviceByID(deviceID)
		desired0 := store.ParseWatchdogs(cur.Watchdogs)
		noop := ok && !cur.Revoked &&
			((cur.WatchdogsPending && !store.WatchdogsConfirmed(desired0, reported)) ||
				(!cur.WatchdogsPending && store.EncodeWatchdogs(store.MergeWatchdogs(desired0, reported)) == cur.Watchdogs))
		if ok && !cur.Revoked && !noop {
			applied := ""
			if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
				if dv.Revoked {
					return
				}
				desired := store.ParseWatchdogs(dv.Watchdogs)
				if dv.WatchdogsPending && !store.WatchdogsConfirmed(desired, reported) {
					// 设备还没应用最新期望（或上报缺期望键无法确认）：保留期望，
					// 在线 cfg 已推/离线握手继续下发；未触碰键的本地变化等
					// Pending 清除后的下一帧 state 再同步，不丢。
					return
				}
				// 无待下发：上报键即真值，合并进已知子集；
				// 有待下发且已确认：清 Pending，上报多出的键一并记为已知。
				enc := store.EncodeWatchdogs(store.MergeWatchdogs(desired, reported))
				if enc == dv.Watchdogs && !dv.WatchdogsPending {
					return
				}
				dv.Watchdogs = enc
				dv.WatchdogsPending = false
				applied = enc
			}); err != nil {
				applied = ""
				logx.Debugf("[设备] %s 看门狗开关落库失败，下一帧重试: %v", deviceID, err)
			}
			if applied != "" {
				logx.Debugf("[设备] %s 看门狗开关已入库：%s", deviceID, applied)
			}
		}
	}
	// 计算器启动开关上报确认：实际值落库（供前端回显），上报与期望一致清
	// Pending；期望为空（默认开）不因上报物化，保持 NULL。
	if payload.Dev.CalcStart != nil {
		reported := *payload.Dev.CalcStart
		want := 0
		if reported {
			want = 1
		}
		if nd, ok := s.St.DeviceByID(deviceID); ok && !nd.Revoked &&
			(nd.CalcStart != want || (nd.CalcStartPending && nd.CalcStartDesired == want)) {
			if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
				if dv.Revoked {
					return
				}
				dv.CalcStart = want
				if dv.CalcStartPending && dv.CalcStartDesired == want {
					dv.CalcStartPending = false
				}
			}); err != nil {
				logx.Debugf("[设备] %s 计算器开关入库失败，下一帧重试: %v", deviceID, err)
			}
		}
	}
	// 计算器密码上报确认：实际值落库（供前端回显），上报与期望一致清
	// Pending；期望为空（默认密码）不因上报物化，保持 NULL。
	// 日志不记录密码明文。非法上报（非数字）忽略，不落库。
	if payload.Dev.CalcPassword != nil && store.ValidCalcPassword(*payload.Dev.CalcPassword) {
		reported := *payload.Dev.CalcPassword
		if nd, ok := s.St.DeviceByID(deviceID); ok && !nd.Revoked &&
			(nd.CalcPassword != reported || (nd.CalcPasswordPending && nd.CalcPasswordDesired == reported)) {
			if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
				if dv.Revoked {
					return
				}
				dv.CalcPassword = reported
				if dv.CalcPasswordPending && dv.CalcPasswordDesired == reported {
					dv.CalcPasswordPending = false
				}
			}); err != nil {
				logx.Debugf("[设备] %s 计算器密码入库失败，下一帧重试: %v", deviceID, err)
			}
		}
	}
	if payload.Dev.AutoStart == nil {
		return
	}
	want := 0
	if *payload.Dev.AutoStart {
		want = 1
	}
	dev, ok = s.St.DeviceByID(deviceID)
	if !ok || dev.Revoked {
		return
	}
	// 数据库为真值：判定在锁内按最新期望重读，不用处理开始时的快照——
	// 管理员在处理期间改期望（含改回与上报同值）都以锁内最新为准：
	// 无待下发时上报值即真值同步 Desired（本地改动回写数据库）；
	// 有待下发且上报确认最新期望才清 Pending；上报仍是旧值保留
	// 期望+Pending 等下发/握手，旧上报顶不掉新期望（同看门狗修法）。
	// 快照预检只为避免每帧写库，预检窗口内新期望下一帧 state 处理。
	reported := *payload.Dev.AutoStart
	noop := dev.AutoStart == want &&
		!(dev.AutoStartPending && dev.AutoStartDesired == reported) &&
		!(!dev.AutoStartPending && dev.AutoStartDesired != reported)
	if noop {
		return
	}
	applied := false
	if err := s.St.UpdateDevice(deviceID, func(dv *store.Device) {
		if dv.Revoked {
			return
		}
		before := *dv
		dv.AutoStart = want
		if dv.AutoStartPending {
			if dv.AutoStartDesired == reported {
				dv.AutoStartPending = false
			}
			// 上报未确认最新期望：保留 Desired+Pending 不动
		} else {
			dv.AutoStartDesired = reported
		}
		applied = *dv != before
	}); err != nil {
		logx.Debugf("[设备] %s 开机自启配置入库失败: %v", deviceID, err)
		return
	}
	if applied {
		logx.Debugf("[设备] %s 开机自启配置已入库：%v", deviceID, *payload.Dev.AutoStart)
	}
}

// browserRtcType 把设备回报的 rtc_answer/answer 统一成浏览器认的 rtc_answer，
// 避免把已经带 rtc_ 前缀的类型再加一次。
func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func browserRtcType(deviceType string) string {
	return "rtc_" + strings.TrimPrefix(deviceType, "rtc_")
}
