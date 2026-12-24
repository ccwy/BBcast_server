package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

var (
	ErrOffline = errors.New("device offline")
	ErrTimeout = errors.New("device timeout")
)

// WSWriteBufferPool WebSocket 写缓冲共享池：不设池时每条连接
// 独占一块写缓冲直到断开，长连接多时纯属常驻浪费；设池后缓冲
// 只在写消息时借用，池中存量由并发写数决定、GC 可回收。
// 两个升级点（设备 /agent、浏览器 /ws）共用同一池与同一
// WriteBufferSize（gorilla 要求一池一尺寸）。
var WSWriteBufferPool = &sync.Pool{}

const (
	// 每个观察者允许积压的视频帧数（24fps 下约 1 秒）。6 帧阈值
	// 太紧：催帧/编码器重建爆发时 IDR 大帧集中到达，约 250ms 抖动
	// 就进重同步等关键帧，而静止画面软编恰恰不出 IDR。超过才判定
	// “链路跟不上”进入重同步，只放行关键帧（断链 delta 永不放行，
	// 放行只会让解码器连错进终态）。
	maxQueuedVideo = 24
	// 等关键帧期间服务端周期催设备出 IDR 的间隔：与浏览器催帧同
	// 口径约 2 秒一次，三处催帧不叠加连发加重软编负担。
	keyframeUrgeInterval = 2 * time.Second
	// 最近关键帧缓存供新浏览器立即补发首帧：GOP 最长约 2 秒，5 秒外
	// 的帧多半已停采/换源，宁可等新 IDR 也不补发过期画面。单帧上限
	// 与图片帧一致，异常超大关键帧不缓存、仍走请求关键帧路径。
	screenReplayMaxAge     = 5 * time.Second
	maxScreenKeyFrameCache = 8 << 20
	// 二进制媒体帧头见 media_frame.go：byte0 媒体类型，byte1 flags(bit0=关键帧)，
	// 其后为负载。非视频帧不进入视频重同步队列，直接透传。
)

// resyncNotice 告诉浏览器上游已丢帧、参考链断裂：跳过 delta，只等关键帧恢复。
var resyncNotice = []byte(`{"type":"screen_resync"}`)

// closeReason 记录连接由谁、为何先被关闭。写协程写超时先关 socket 时，
// 读协程醒来只拿到通用读错误（use of closed network connection），诊断
// 日志会把写超时误报成读失败；故关闭发起方须先落原因再关连接，读侧
// 日志优先报该原因。首个原因胜出，后续关闭不覆盖。
type closeReason struct {
	mu     sync.Mutex
	reason string
}

func (c *closeReason) set(r string) {
	c.mu.Lock()
	if c.reason == "" {
		c.reason = r
	}
	c.mu.Unlock()
}

func (c *closeReason) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reason
}

// writeFailReason 把写错误格式化为关闭原因，写截止到期单列写超时，
// 与对端断开/链路错误区分，慢读定位直接看日志即可定层。
func writeFailReason(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Sprintf("写超时（对端慢读/链路跟不上）: %v", err)
	}
	return fmt.Sprintf("写失败: %v", err)
}

type Result struct {
	OK     bool
	Data   json.RawMessage
	Reason string
}

// outMsg 是一条待发送的 WebSocket 消息。
// bin=false：以 TextMessage 发送（JSON 控制消息）；
// bin=true ：以 BinaryMessage 发送（媒体帧，二进制透传）。
type outMsg struct {
	bin  bool
	data []byte

	// 视频帧标记：只有媒体帧会置 video，控制/音频消息不受重同步状态机影响
	video bool
	key   bool
	epoch uint64
}

type DeviceConn struct {
	ID       string
	TenantID string
	// RemoteIP 客户端连接服务端时服务端看到的来源 IP（内存态，断开即消失）。
	RemoteIP string
	conn     *websocket.Conn

	sendMu sync.Mutex
	send   chan outMsg

	pendingMu sync.Mutex
	pending   map[string]chan Result

	stateMu  sync.RWMutex
	state    []byte
	stateAt  time.Time // 最近一帧 state 到达时刻（按需上报后判断缓存是否新鲜）
	lastSeen time.Time

	closed chan struct{}
	once   sync.Once
	why    closeReason

	capsMu sync.RWMutex
	caps   string

	// 最近一份 screen_config（codec+SPS/PPS 的浏览器帧）与最近关键帧：
	// 新浏览器进入时按快照->config->关键帧立即补发首帧，不等下一 GOP
	// 的 IDR（此前只补 config，新连接 awaitingKey 把 delta 全丢，画面
	// 黑到第二帧/下一关键帧才出）。screenKeyCfg 是该关键帧到达时的
	// config 配对，之后 config 变化不拿新配置解旧帧。
	// screenMu 同时串行视频分发与新连接注册补发：补发与注册原子完成，
	// 否则新帧/delta 可能插到补发帧前，参考链交叉花屏。
	screenMu     sync.Mutex
	screenCfg    []byte
	screenKey    []byte
	screenKeyCfg []byte
	screenKeyAt  time.Time
}

// SetCaps / Caps 保存并读取设备连接的传输能力（"full"=全通道，"ws"=仅 WS）。
// 握手时设置一次，之后可被其它 goroutine 并发读取，故用读写锁保护。
func (d *DeviceConn) SetCaps(c string) {
	d.capsMu.Lock()
	d.caps = c
	d.capsMu.Unlock()
}

func (d *DeviceConn) Caps() string {
	d.capsMu.RLock()
	defer d.capsMu.RUnlock()
	return d.caps
}

// SetScreenConfig / ScreenConfig 保存并读取最近一份编码配置浏览器帧。
func (d *DeviceConn) SetScreenConfig(msg []byte) {
	d.screenMu.Lock()
	d.screenCfg = append(d.screenCfg[:0], msg...)
	d.screenMu.Unlock()
}

func (d *DeviceConn) screenConfigLocked() []byte {
	if len(d.screenCfg) == 0 {
		return nil
	}
	return append([]byte(nil), d.screenCfg...)
}

func (d *DeviceConn) ScreenConfig() []byte {
	d.screenMu.Lock()
	defer d.screenMu.Unlock()
	return d.screenConfigLocked()
}

// cacheScreenKeyFrameLocked 缓存最近关键帧及到达时的 config 配对。
// raw 来自设备 WS 读缓冲，后续读会复用，必须复制；超上限不缓存。
// 调用方持 screenMu（与视频分发/新连接补发串行）。
func (d *DeviceConn) cacheScreenKeyFrameLocked(raw []byte, now time.Time) {
	if len(raw) == 0 || len(raw) > maxScreenKeyFrameCache {
		return
	}
	d.screenKey = append(d.screenKey[:0], raw...)
	d.screenKeyCfg = append(d.screenKeyCfg[:0], d.screenCfg...)
	d.screenKeyAt = now
}

// screenReplayLocked 取可补发的 config+关键帧配对；过期即清缓存释放
// 内存并返回 false，调用方退回只补 config+请求新关键帧。
// 调用方持 screenMu。
func (d *DeviceConn) screenReplayLocked(now time.Time) (cfg, key []byte, ok bool) {
	if len(d.screenKey) == 0 || d.screenKeyAt.IsZero() || now.Sub(d.screenKeyAt) > screenReplayMaxAge {
		d.screenKey, d.screenKeyCfg, d.screenKeyAt = nil, nil, time.Time{}
		return nil, nil, false
	}
	cfg = d.screenKeyCfg
	if len(cfg) == 0 {
		cfg = d.screenCfg // 关键帧先于 config 到达时用当前配置兜底
	}
	if len(cfg) == 0 {
		return nil, nil, false
	}
	return append([]byte(nil), cfg...), append([]byte(nil), d.screenKey...), true
}

func NewDeviceConn(id, tenant, remoteIP string, conn *websocket.Conn) *DeviceConn {
	return &DeviceConn{
		ID:       id,
		TenantID: tenant,
		RemoteIP: remoteIP,
		conn:     conn,
		send:     make(chan outMsg, 256),
		pending:  make(map[string]chan Result),
		lastSeen: time.Now(),
		closed:   make(chan struct{}),
	}
}

func (d *DeviceConn) StartWriter() {
	go func() {
		for {
			select {
			case msg := <-d.send:
				d.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				mt := websocket.TextMessage
				if msg.bin {
					mt = websocket.BinaryMessage
				}
				if err := d.conn.WriteMessage(mt, msg.data); err != nil {
					d.CloseWithWriteError(err)
					return
				}
			case <-d.closed:
				return
			}
		}
	}()
}

func (d *DeviceConn) Send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return d.SendRaw(b)
}

func (d *DeviceConn) SendRaw(b []byte) error {
	select {
	case d.send <- outMsg{data: b}:
		return nil
	case <-d.closed:
		return ErrOffline
	}
}

// SendTimeout 带超时入队：队列满（设备慢读/假死，写协程卡在 10 秒写截止里）
// 时最多等 timeout 就返回 ErrTimeout，不无限阻塞调用方。cfg 下发持每设备
// cfg 锁入队、改名持全局 renameMu 入队，一台慢读设备不能拖住其全部 cfg
// 与全局操作后续设备。超时未入队的 cfg 由 agent 退避重试补发
// （见 agent.deliverCfgLocked），不假装送达；
// 连接本身由写协程写截止到期后关闭、客户端重连恢复。
func (d *DeviceConn) SendTimeout(v any, timeout time.Duration) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case d.send <- outMsg{data: b}:
		return nil
	case <-d.closed:
		return ErrOffline
	case <-timer.C:
		return ErrTimeout
	}
}

// SendBinary 以二进制帧发送（保留与浏览器方向的对称能力；下发控制命令仍为文本）。
func (d *DeviceConn) SendBinary(b []byte) error {
	select {
	case d.send <- outMsg{bin: true, data: b}:
		return nil
	case <-d.closed:
		return ErrOffline
	}
}

// TrySendBinary 以二进制帧非阻塞发送。对讲音频是实时流，设备发送队列满时宁可丢这一小段，
// 也不能让浏览器 WS 读循环被阻塞，否则会把控制消息一起拖住。
func (d *DeviceConn) TrySendBinary(b []byte) bool {
	select {
	case d.send <- outMsg{bin: true, data: b}:
		return true
	case <-d.closed:
		return false
	default:
		return false
	}
}

func (d *DeviceConn) Touch() {
	d.stateMu.Lock()
	d.lastSeen = time.Now()
	d.stateMu.Unlock()
}

func (d *DeviceConn) LastSeen() time.Time {
	d.stateMu.RLock()
	defer d.stateMu.RUnlock()
	return d.lastSeen
}

func (d *DeviceConn) SetState(b []byte) {
	cp := make([]byte, len(b))
	copy(cp, b)
	d.stateMu.Lock()
	d.state = cp
	d.stateAt = time.Now()
	d.lastSeen = d.stateAt
	d.stateMu.Unlock()
}

// StateAt 最近一帧 state 的到达时刻；从未上报为零值。
func (d *DeviceConn) StateAt() time.Time {
	d.stateMu.RLock()
	defer d.stateMu.RUnlock()
	return d.stateAt
}

func (d *DeviceConn) State() []byte {
	d.stateMu.RLock()
	defer d.stateMu.RUnlock()
	if d.state == nil {
		return nil
	}
	cp := make([]byte, len(d.state))
	copy(cp, d.state)
	return cp
}

func (d *DeviceConn) Expect(reqID string) chan Result {
	ch := make(chan Result, 1)
	d.pendingMu.Lock()
	d.pending[reqID] = ch
	d.pendingMu.Unlock()
	return ch
}

func (d *DeviceConn) Forget(reqID string) {
	d.pendingMu.Lock()
	delete(d.pending, reqID)
	d.pendingMu.Unlock()
}

func (d *DeviceConn) Resolve(reqID string, r Result) {
	d.pendingMu.Lock()
	ch, ok := d.pending[reqID]
	if ok {
		delete(d.pending, reqID)
	}
	d.pendingMu.Unlock()
	if ok {
		select {
		case ch <- r:
		default:
		}
	}
}

func (d *DeviceConn) Close() {
	d.once.Do(func() {
		close(d.closed)
		if d.conn != nil {
			d.conn.Close()
		}
	})
}

// CloseWithReason 先落关闭原因再关连接：读协程被关醒后凭 CloseReason
// 报真实原因，不把写超时/心跳超时/被替换误报成读失败。
func (d *DeviceConn) CloseWithReason(reason string) {
	d.why.set(reason)
	d.Close()
}

// CloseWithWriteError 写失败关连接，原因按写超时/写失败格式化。
func (d *DeviceConn) CloseWithWriteError(err error) {
	d.CloseWithReason(writeFailReason(err))
}

// CloseReason 返回先落的关闭原因；对端主动断开等无发起方原因时为空。
func (d *DeviceConn) CloseReason() string { return d.why.get() }

type Browser struct {
	TenantID string
	DeviceID string
	// Page 前端页面（live/install/location/camera/recordings，空=未声明）。
	// 分发按页面过滤：定位页不收状态/视频帧、相机页只收相机帧等，
	// 避免无关页面解析大帧占前端内存与带宽。空值保持全收（兼容旧连接）。
	Page string

	conn *websocket.Conn
	send chan outMsg
	mu   sync.Mutex

	// 视频重同步状态机（对齐 DD-Remote OutboundQueue）：
	// 链路跟不上时不是简单丢一帧 delta（后续 delta 会全部引用断裂 → 整屏花屏），
	// 而是进入 awaitingKey，跳过积压 delta 只放行关键帧，IDR 到达后自动恢复。
	vmu           sync.Mutex
	awaitingKey   bool
	awaitingSince time.Time
	// awaitingUrgent：重同步/补发后等关键帧（采集在跑），服务端
	// 周期催设备 screen_keyframe；新连接初始等待不催（可能未开采集）。
	awaitingUrgent bool
	urgerStarted   atomic.Bool
	queuedVideo    int
	epoch          uint64
	resyncPending  atomic.Bool
	resyncs        int // 进入重同步次数（计数日志定层，vmu 保护）

	closed chan struct{}
	once   sync.Once
	why    closeReason
}

func NewBrowser(tenant, device string, conn *websocket.Conn) *Browser {
	return &Browser{
		TenantID: tenant, DeviceID: device, conn: conn,
		// 队列 256：视频积压另有 maxQueuedVideo 上限，音频/状态
		// 满时丢帧刷新即可；512 的 channel backing array 本身
		// 每浏览器常驻约 24KB，减半无行为差异。
		send: make(chan outMsg, 256), closed: make(chan struct{}),
		// 新观察者没有任何参考帧，delta 对它无意义：先等关键帧
		awaitingKey: true, awaitingSince: time.Now(),
	}
}

func (b *Browser) StartWriter() {
	go func() {
		for {
			// 重同步通知优先于积压数据发出：队列满时 TrySend 会失败，但浏览器必须知道要等关键帧
			if b.resyncPending.CompareAndSwap(true, false) {
				if err := b.writeMsg(outMsg{data: resyncNotice}); err != nil {
					b.CloseWithWriteError(err)
					return
				}
			}
			select {
			case msg := <-b.send:
				if msg.video && !b.claimVideo(msg) {
					continue // 已被更新的关键帧取代：丢弃，不再占用带宽
				}
				if err := b.writeMsg(msg); err != nil {
					b.CloseWithWriteError(err)
					return
				}
			case <-b.closed:
				return
			}
		}
	}()
}

func (b *Browser) writeMsg(msg outMsg) error {
	b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	mt := websocket.TextMessage
	if msg.bin {
		mt = websocket.BinaryMessage
	}
	return b.conn.WriteMessage(mt, msg.data)
}

// claimVideo 出队时校验视频帧是否仍有效：重同步期间入队的旧 delta（epoch 过期）直接丢弃，
// 让后续关键帧更快到达，而不是把过时的画面继续塞给浏览器。
func (b *Browser) claimVideo(msg outMsg) bool {
	b.vmu.Lock()
	if b.queuedVideo > 0 {
		b.queuedVideo--
	}
	valid := msg.key || msg.epoch == b.epoch
	b.vmu.Unlock()
	return valid
}

// VideoOffer 是一次视频帧投递的结果。
type VideoOffer int

const (
	VideoQueued  VideoOffer = iota // 已入队，稍后发送
	VideoDropped                   // 重同步中：delta 无参考帧，静默丢弃
	VideoResync                    // 队列溢出：已进入重同步，需要通知浏览器
)

// OfferVideo 把一帧 H.264 交给该观察者的发送队列。
// 关键帧永远放行（它是参考链的起点），delta 在重同步期间一律丢弃。
func (b *Browser) OfferVideo(packet []byte, key bool) VideoOffer {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	now := time.Now()
	wasAwaiting := b.awaitingKey
	if b.awaitingKey {
		if !key {
			// 断链 delta 永不放行：放行只会让解码器连错进终态。
			// 等不到 IDR 由服务端周期催设备+设备重建编码器兜底。
			return VideoDropped
		}
		b.awaitingKey = false
		b.awaitingSince = time.Time{}
		b.awaitingUrgent = false
	}
	if !key && b.queuedVideo >= maxQueuedVideo {
		b.resyncs++
		log.Printf("[画面] 浏览器队列积压进入重同步 device=%s resyncs=%d queued=%d", b.DeviceID, b.resyncs, b.queuedVideo)
		b.awaitingKey = true
		b.awaitingUrgent = true
		b.awaitingSince = now
		b.resyncPending.Store(true)
		return VideoResync
	}
	if key && wasAwaiting {
		// 重同步结束：epoch 自增，使队列里尚未发出的旧 delta 全部作废
		b.epoch++
	}
	select {
	case b.send <- outMsg{bin: true, data: packet, video: true, key: key, epoch: b.epoch}:
		b.queuedVideo++
		return VideoQueued
	case <-b.closed:
		return VideoDropped
	default:
		b.resyncs++
		log.Printf("[画面] 浏览器队列满进入重同步 device=%s resyncs=%d", b.DeviceID, b.resyncs)
		b.awaitingKey = true
		b.awaitingUrgent = true
		b.awaitingSince = now
		b.resyncPending.Store(true)
		return VideoResync
	}
}

// OfferReplayKeyFrame 把缓存关键帧作为新连接首帧入队。补发帧之后的
// delta 引用的是补发帧与当前帧之间已错过的中间帧，参考链不完整：
// 入队后保持 awaitingKey，后续 delta 继续丢弃，直到设备新 IDR 到达
// 才恢复——先出首帧画面，不拿断链 delta 花屏。epoch 自增作废队列里
// 尚未发出的旧 delta。
func (b *Browser) OfferReplayKeyFrame(packet []byte) VideoOffer {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	b.epoch++
	b.awaitingKey = true
	b.awaitingUrgent = true
	b.awaitingSince = time.Now()
	select {
	case b.send <- outMsg{bin: true, data: packet, video: true, key: true, epoch: b.epoch}:
		b.queuedVideo++
		return VideoQueued
	case <-b.closed:
		return VideoDropped
	default:
		b.resyncPending.Store(true)
		return VideoResync
	}
}

func (b *Browser) Send(v any) error {
	bb, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.SendRaw(bb)
}

func (b *Browser) SendRaw(msg []byte) error {
	select {
	case b.send <- outMsg{data: msg}:
		return nil
	case <-b.closed:
		return errors.New("browser closed")
	}
}

func (b *Browser) Close() {
	b.once.Do(func() {
		close(b.closed)
		if b.conn != nil {
			b.conn.Close()
		}
	})
}

// CloseWithReason 先落关闭原因再关连接（同 DeviceConn.CloseWithReason）。
func (b *Browser) CloseWithReason(reason string) {
	b.why.set(reason)
	b.Close()
}

// CloseWithWriteError 写失败关连接，原因按写超时/写失败格式化。
func (b *Browser) CloseWithWriteError(err error) {
	b.CloseWithReason(writeFailReason(err))
}

// CloseReason 返回先落的关闭原因；浏览器主动断开时为空。
func (b *Browser) CloseReason() string { return b.why.get() }

// TrySend 尝试发送消息，如果缓冲区满则丢弃（用于实时帧，不阻塞）
func (b *Browser) TrySend(msg []byte) bool {
	select {
	case b.send <- outMsg{data: msg}:
		return true
	case <-b.closed:
		return false
	default:
		return false // 缓冲区满，丢帧
	}
}

// TrySendBinary 尝试发送一帧二进制媒体数据（缓冲区满则丢帧，不阻塞）
func (b *Browser) TrySendBinary(msg []byte) bool {
	select {
	case b.send <- outMsg{bin: true, data: msg}:
		return true
	case <-b.closed:
		return false
	default:
		return false
	}
}

type Hub struct {
	mu       sync.RWMutex
	devices  map[string]*DeviceConn
	browsers map[*Browser]struct{}
}

func New() *Hub {
	return &Hub{devices: make(map[string]*DeviceConn), browsers: make(map[*Browser]struct{})}
}

func (h *Hub) Register(d *DeviceConn) {
	h.mu.Lock()
	if old, ok := h.devices[d.ID]; ok {
		old.CloseWithReason("设备新连接替换旧连接")
	}
	h.devices[d.ID] = d
	h.mu.Unlock()
}

func (h *Hub) Unregister(id string) {
	h.mu.Lock()
	if d, ok := h.devices[id]; ok {
		delete(h.devices, id)
		d.CloseWithReason("服务端注销连接（设备删除/吊销）")
	}
	h.mu.Unlock()
}

// UnregisterIfSame 仅当当前注册的连接正是 d 时才注销并关闭，返回是否注销了 d。
// 设备重连时新连接已替换旧连接，旧连接的延迟清理（defer）不得把新连接踢下线、
// 也不得把设备标成离线；agent 会话结束时应调用本方法而不是 Unregister，
// 且仅返回 true 时才 SetDeviceOnline(false)。
func (h *Hub) UnregisterIfSame(id string, d *DeviceConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur, ok := h.devices[id]; ok && cur == d {
		delete(h.devices, id)
		cur.Close()
		return true
	}
	return false
}

func (h *Hub) Get(id string) (*DeviceConn, bool) {
	h.mu.RLock()
	d, ok := h.devices[id]
	h.mu.RUnlock()
	return d, ok
}

func (h *Hub) IsOnline(id string) bool {
	_, ok := h.Get(id)
	return ok
}

func (h *Hub) AddBrowser(b *Browser) {
	// 未绑定设备的浏览器不订阅任何设备推送：否则它会收到租户下全部设备的
	// 状态/画面（跨设备信息泄漏），且无法判断消息属于哪台设备。
	if b.DeviceID == "" {
		return
	}
	h.mu.Lock()
	h.browsers[b] = struct{}{}
	h.mu.Unlock()
	h.startKeyframeUrger(b)
}

// startKeyframeUrger 等关键帧期间周期催设备出 IDR：冻结恢复后
// 前端催帧可能发往死通道/被节流吞掉，服务端按重同步状态催，
// 不依赖浏览器。仅 live 页、仅重同步/补发后等待（采集在跑），
// 新连接初始等待与未开采集不催。浏览器关闭即退出。
func (h *Hub) startKeyframeUrger(b *Browser) {
	if b.Page != "live" || !b.urgerStarted.CompareAndSwap(false, true) {
		return
	}
	go func() {
		t := time.NewTicker(keyframeUrgeInterval)
		defer t.Stop()
		for {
			select {
			case <-b.closed:
				return
			case <-t.C:
				b.vmu.Lock()
				urge := b.awaitingKey && b.awaitingUrgent
				b.vmu.Unlock()
				if urge {
					_ = h.SendFrame(b.DeviceID, map[string]any{
						"t": "cmd", "op": "screen_keyframe", "args": map[string]any{},
					})
				}
			}
		}
	}()
}

// AddBrowserWithScreenReplay 注册新 live 浏览器并立即补发首帧：
// 持设备 screenMu 完成注册->快照->config->缓存关键帧入队，与视频
// 分发（FanoutBinaryFrame 同锁）串行，期间到达的新帧只能排在补发
// 之后，不会插队到快照/config 前被前端因未进入播放态丢弃，也不会
// 出现补发旧帧覆盖已入队新帧的参考链交叉。snapshot 回调在锁内
// 调用（组装共享状态，含注册后的 liveBrowsers 计数），返回快照帧
// 与是否补发关键帧（仅 screen/virtual 采集在跑时 true；shot/未采集
// 只补 config）。无缓存/缓存过期时只补 config，前端请求新关键帧兜底。
// 锁序 screenMu -> hub.mu / 采集状态锁，视频分发同序，不得反序。
func (h *Hub) AddBrowserWithScreenReplay(b *Browser, snapshot func() ([]byte, bool)) {
	if b.DeviceID == "" {
		return
	}
	d, online := h.Get(b.DeviceID)
	if !online || d.TenantID != b.TenantID {
		h.AddBrowser(b)
		if snapshot != nil {
			if msg, _ := snapshot(); msg != nil {
				b.SendRaw(msg)
			}
		}
		return
	}
	d.screenMu.Lock()
	defer d.screenMu.Unlock()
	h.AddBrowser(b)
	if snapshot == nil {
		return
	}
	msg, replay := snapshot()
	if msg != nil {
		b.SendRaw(msg)
	}
	if replay {
		if cfg, key, ok := d.screenReplayLocked(time.Now()); ok {
			b.SendRaw(cfg)
			b.OfferReplayKeyFrame(key)
			return
		}
	}
	if cfg := d.screenConfigLocked(); cfg != nil {
		b.SendRaw(cfg)
	}
}

func (h *Hub) RemoveBrowser(b *Browser) {
	h.mu.Lock()
	delete(h.browsers, b)
	h.mu.Unlock()
}

// BrowserCount 返回绑定指定设备的浏览器连接数（采集兜底判断是否还有观看者）。
// DeviceID 为空的连接（握手时租户下无设备）不绑定任何设备，不计入：
// 它发不出设备指令，也不是某台设备的观看者。
func (h *Hub) BrowserCount(tenant, deviceID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for b := range h.browsers {
		if b.TenantID == tenant && b.DeviceID == deviceID {
			n++
		}
	}
	return n
}

// BrowserCountPages 只数指定页面的浏览器连接（状态上报需求判断用：
// 只有 live/install 页消费 state 帧，定位/相机/录音页开着不算需求）。
func (h *Hub) BrowserCountPages(tenant, deviceID string, pages ...string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for b := range h.browsers {
		if b.TenantID != tenant || b.DeviceID != deviceID {
			continue
		}
		for _, pg := range pages {
			if b.Page == pg {
				n++
			}
		}
	}
	return n
}

// fanoutTargets 取绑定指定设备的浏览器（精确匹配，空设备浏览器不订阅）。
func (h *Hub) fanoutTargets(tenant, deviceID string) []*Browser {
	return h.fanoutTargetsPages(tenant, deviceID)
}

// fanoutTargetsPages 同 fanoutTargets，但只取指定页面（空 Page 全收兼容）。
func (h *Hub) fanoutTargetsPages(tenant, deviceID string, pages ...string) []*Browser {
	if deviceID == "" {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	targets := make([]*Browser, 0)
	for b := range h.browsers {
		if b.TenantID != tenant || b.DeviceID != deviceID {
			continue
		}
		if len(pages) > 0 && b.Page != "" {
			ok := false
			for _, pg := range pages {
				if b.Page == pg {
					ok = true
				}
			}
			if !ok {
				continue
			}
		}
		targets = append(targets, b)
	}
	return targets
}

// FanoutState 非阻塞推送设备状态：某个浏览器队列满时丢弃本次状态（下一次
// 状态上报会刷新），绝不阻塞设备会话读循环拖住整台设备。
func (h *Hub) FanoutState(tenant, deviceID string, msg []byte) {
	// state 帧只有实时画面/安装页消费，其它页面不收。
	for _, b := range h.fanoutTargetsPages(tenant, deviceID, "live", "install") {
		b.TrySend(msg)
	}
}

// FanoutStatePages 按页面分发状态帧：pushes 分片只给安装页、
// logs/perms 分片只给实时画面页（诊断/权限面板），不整帧广播。
func (h *Hub) FanoutStatePages(tenant, deviceID string, msg []byte, pages ...string) {
	for _, b := range h.fanoutTargetsPages(tenant, deviceID, pages...) {
		b.TrySend(msg)
	}
}

// FanoutSignaling 发送 WebRTC 信令到指定设备的浏览器。同样非阻塞：
// 队列已满的浏览器链路已跟不上，阻塞只会拖住设备会话；信令丢失时
// 浏览器侧有超时重连/重协商兜底。
func (h *Hub) FanoutSignaling(tenant, deviceID string, msg []byte) {
	for _, b := range h.fanoutTargetsPages(tenant, deviceID, "live") {
		b.TrySend(msg)
	}
}

// FanoutFrame 发送实时帧到正在观看指定设备的浏览器（缓冲区满时丢帧，不阻塞）
func (h *Hub) FanoutFrame(tenant, deviceID string, msg []byte) {
	// 按帧类型分页面：location 只给定位页，screen_config 只给实时画面页。
	pages := []string{"live", "location"}
	if strings.HasPrefix(string(msg), `{"type":"location"`) {
		pages = []string{"location"}
	} else if strings.HasPrefix(string(msg), `{"type":"screen_config"`) {
		pages = []string{"live"}
	}
	for _, b := range h.fanoutTargetsPages(tenant, deviceID, pages...) {
		b.TrySend(msg)
	}
}

// FanoutBinaryFrame 以二进制帧把媒体数据透传给正在观看指定设备的浏览器（零拷贝、不阻塞）。
// 视频帧走重同步状态机：积压超限时不是丢掉一帧了事，而是进入 awaitingKey 只放行关键帧，
// 并通过 resyncPending 让浏览器跳过 delta 等待 IDR —— 全程不会出现参考链断裂的花屏。
// 视频分发持设备 screenMu 与新连接补发串行，关键帧同时缓存供新浏览器
// 立即补发首帧（见 AddBrowserWithScreenReplay）。
func (h *Hub) FanoutBinaryFrame(tenant, deviceID string, raw []byte) {
	f, ok := ParseMediaFrame(raw)
	if !ok {
		return
	}
	isVideo := f.Kind == MediaKindVideo
	key := isVideo && f.Flags&1 != 0
	if isVideo {
		if d, online := h.Get(deviceID); online && d.TenantID == tenant {
			d.screenMu.Lock()
			defer d.screenMu.Unlock()
			if key {
				d.cacheScreenKeyFrameLocked(raw, time.Now())
			}
		}
	}

	// 媒体按页面分发：视频/看屏只给实时画面，相机只给相机页，
	// 音频给实时画面（监听）与录音页（监听/对讲）。
	var pages []string
	switch f.Kind {
	case MediaKindVideo, MediaKindScreenJPEG:
		pages = []string{"live"}
	case MediaKindCamera:
		pages = []string{"camera"}
	case MediaKindAudio:
		pages = []string{"live", "recordings"}
	}
	targets := h.fanoutTargetsPages(tenant, deviceID, pages...)

	for _, b := range targets {
		if !isVideo {
			// 音频/相机/截屏都是独立小帧，不进入视频重同步状态机。
			b.TrySendBinary(raw)
			continue
		}
		// 重同步通知由 OfferVideo 内部置位、写协程优先发出，这里无需再判断返回值
		b.OfferVideo(raw, key)
	}
}

// FanoutTalkAudio 多方对讲内存中转：把一位参与者的上行音频帧转发给
// 同设备其他录音页浏览器（排除发送者防自听），与下发设备同一帧在
// 内存里转发、不落盘；各浏览器按帧 flags slot 分路解码混音播放。
func (h *Hub) FanoutTalkAudio(tenant, deviceID string, raw []byte, exclude *Browser) {
	for _, b := range h.fanoutTargetsPages(tenant, deviceID, "recordings") {
		if b == exclude {
			continue
		}
		b.TrySendBinary(raw)
	}
}

// SendBinary 把二进制帧下发给设备（浏览器→设备实时对讲）。
func (h *Hub) SendBinary(deviceID string, raw []byte) error {
	d, ok := h.Get(deviceID)
	if !ok {
		return ErrOffline
	}
	return d.SendBinary(raw)
}

// TrySendBinary 非阻塞下发实时音频；队列满时丢弃，不阻塞浏览器读循环。
func (h *Hub) TrySendBinary(deviceID string, raw []byte) bool {
	d, ok := h.Get(deviceID)
	if !ok {
		return false
	}
	return d.TrySendBinary(raw)
}

func (h *Hub) SendFrame(deviceID string, v any) error {
	d, ok := h.Get(deviceID)
	if !ok {
		return ErrOffline
	}
	return d.Send(v)
}

// RequestAsync 同步入队指令并返回结果通道：调用方可在锁内完成入队、
// 锁外等响应（如改名与握手 cfg 串行时不持锁等设备确认）。
func (h *Hub) RequestAsync(deviceID, op string, args any) (chan Result, string, error) {
	ch, reqID, _, err := h.requestAsyncConn(deviceID, op, args)
	return ch, reqID, err
}

// requestAsyncConn 同 RequestAsync，另返回实际承载请求的连接，
// 供 Request 在连接断开时快速失败（pending 永不 resolve，不等满超时）。
func (h *Hub) requestAsyncConn(deviceID, op string, args any) (chan Result, string, *DeviceConn, error) {
	d, ok := h.Get(deviceID)
	if !ok {
		return nil, "", nil, ErrOffline
	}
	var rb [12]byte
	rand.Read(rb[:])
	reqID := hex.EncodeToString(rb[:])
	ch := d.Expect(reqID)
	frame := map[string]any{"t": "cmd", "reqId": reqID, "op": op, "args": args}
	// 入队带超时：改名在 cfg 锁+renameMu 内调本方法，慢读设备队列满时
	// 不能无限持锁拖住全局改名与该设备 cfg 下发。
	if err := d.SendTimeout(frame, 3*time.Second); err != nil {
		d.Forget(reqID)
		return nil, "", nil, ErrOffline
	}
	return ch, reqID, d, nil
}

// ForgetRequest 放弃等待 RequestAsync 的结果（超时/取消后清理 pending）。
func (h *Hub) ForgetRequest(deviceID, reqID string) {
	if d, ok := h.Get(deviceID); ok {
		d.Forget(reqID)
	}
}

func (h *Hub) Request(ctx context.Context, deviceID, op string, args any, timeout time.Duration) (Result, error) {
	ch, reqID, d, err := h.requestAsyncConn(deviceID, op, args)
	if err != nil {
		return Result{}, err
	}
	defer h.ForgetRequest(deviceID, reqID)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r, nil
	case <-d.Closed():
		// 连接断开/被新连接替换/设备删除：响应永不到达，快速失败
		// （如录屏 stop 中途断线不挂满超时才清会话）。
		return Result{}, ErrOffline
	case <-timer.C:
		return Result{}, ErrTimeout
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (h *Hub) TenantDevices(tenant string) []*DeviceConn {
	h.mu.RLock()
	out := make([]*DeviceConn, 0)
	for _, d := range h.devices {
		if d.TenantID == tenant {
			out = append(out, d)
		}
	}
	h.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (d *DeviceConn) Closed() <-chan struct{} { return d.closed }

// FanoutLive 把共享采集状态帧发给绑定该设备的实时画面页浏览器（多浏览器共享同步）。
func (h *Hub) FanoutLive(tenant, deviceID string, msg []byte) {
	for _, b := range h.fanoutTargetsPages(tenant, deviceID, "live") {
		b.TrySend(msg)
	}
}

// FanoutLocation 把定位共享状态帧发给绑定该设备的定位页浏览器（多浏览器同步开停）。
func (h *Hub) FanoutLocation(tenant, deviceID string, msg []byte) {
	for _, b := range h.fanoutTargetsPages(tenant, deviceID, "location") {
		b.TrySend(msg)
	}
}
