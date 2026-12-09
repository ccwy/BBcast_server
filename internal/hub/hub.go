package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var (
	ErrOffline = errors.New("device offline")
	ErrTimeout = errors.New("device timeout")
)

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
}

type DeviceConn struct {
	ID       string
	TenantID string
	conn     *websocket.Conn

	sendMu sync.Mutex
	send   chan outMsg

	pendingMu sync.Mutex
	pending   map[string]chan Result

	stateMu  sync.RWMutex
	state    []byte
	lastSeen time.Time

	closed chan struct{}
	once   sync.Once
}

func NewDeviceConn(id, tenant string, conn *websocket.Conn) *DeviceConn {
	return &DeviceConn{
		ID:       id,
		TenantID: tenant,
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
					d.Close()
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

// SendBinary 以二进制帧发送（保留与浏览器方向的对称能力；当前下发命令均为文本）。
func (d *DeviceConn) SendBinary(b []byte) error {
	select {
	case d.send <- outMsg{bin: true, data: b}:
		return nil
	case <-d.closed:
		return ErrOffline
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
	d.lastSeen = time.Now()
	d.stateMu.Unlock()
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
		d.conn.Close()
	})
}

type Browser struct {
	TenantID string
	DeviceID string

	conn *websocket.Conn
	send chan outMsg
	mu   sync.Mutex

	closed chan struct{}
	once   sync.Once
}

func NewBrowser(tenant, device string, conn *websocket.Conn) *Browser {
	return &Browser{TenantID: tenant, DeviceID: device, conn: conn, send: make(chan outMsg, 512), closed: make(chan struct{})}
}

func (b *Browser) StartWriter() {
	go func() {
		for {
			select {
			case msg := <-b.send:
				b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				mt := websocket.TextMessage
				if msg.bin {
					mt = websocket.BinaryMessage
				}
				if err := b.conn.WriteMessage(mt, msg.data); err != nil {
					b.Close()
					return
				}
			case <-b.closed:
				return
			}
		}
	}()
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
		b.conn.Close()
	})
}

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
		old.Close()
	}
	h.devices[d.ID] = d
	h.mu.Unlock()
}

func (h *Hub) Unregister(id string) {
	h.mu.Lock()
	if d, ok := h.devices[id]; ok {
		delete(h.devices, id)
		d.Close()
	}
	h.mu.Unlock()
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
	h.mu.Lock()
	h.browsers[b] = struct{}{}
	h.mu.Unlock()
}

func (h *Hub) RemoveBrowser(b *Browser) {
	h.mu.Lock()
	delete(h.browsers, b)
	h.mu.Unlock()
}

func (h *Hub) FanoutState(tenant, deviceID string, msg []byte) {
	h.mu.RLock()
	targets := make([]*Browser, 0)
	for b := range h.browsers {
		if b.TenantID == tenant && (b.DeviceID == "" || b.DeviceID == deviceID) {
			targets = append(targets, b)
		}
	}
	h.mu.RUnlock()
	for _, b := range targets {
		b.SendRaw(msg)
	}
}

// FanoutFrame 发送实时帧到正在观看指定设备的浏览器（缓冲区满时丢帧，不阻塞）
func (h *Hub) FanoutFrame(tenant, deviceID string, msg []byte) {
	h.mu.RLock()
	for b := range h.browsers {
		if b.TenantID == tenant && (b.DeviceID == "" || b.DeviceID == deviceID) {
			b.TrySend(msg)
		}
	}
	h.mu.RUnlock()
}

// FanoutBinaryFrame 以二进制帧把媒体数据透传给正在观看指定设备的浏览器（零拷贝、不阻塞，满则丢帧）
func (h *Hub) FanoutBinaryFrame(tenant, deviceID string, msg []byte) {
	h.mu.RLock()
	for b := range h.browsers {
		if b.TenantID == tenant && (b.DeviceID == "" || b.DeviceID == deviceID) {
			if !b.TrySendBinary(msg) {
				// 缓冲满丢帧会打断 H.264 参考链（后续 delta 引用被丢帧）→ 通知浏览器进入重同步：
				// 跳过 delta 等下一个关键帧，避免花屏（对齐 DD-Remote 的 RESYNC 策略）
				b.TrySend([]byte(`{"type":"screen_resync"}`))
			}
		}
	}
	h.mu.RUnlock()
}

func (h *Hub) SendFrame(deviceID string, v any) error {
	d, ok := h.Get(deviceID)
	if !ok {
		return ErrOffline
	}
	return d.Send(v)
}

func (h *Hub) Request(ctx context.Context, deviceID, op string, args any, timeout time.Duration) (Result, error) {
	d, ok := h.Get(deviceID)
	if !ok {
		return Result{}, ErrOffline
	}
	var rb [12]byte
	rand.Read(rb[:])
	reqID := hex.EncodeToString(rb[:])
	ch := d.Expect(reqID)
	defer d.Forget(reqID)

	frame := map[string]any{"t": "cmd", "reqId": reqID, "op": op, "args": args}
	if err := d.Send(frame); err != nil {
		return Result{}, ErrOffline
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r, nil
	case <-timer.C:
		return Result{}, ErrTimeout
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (h *Hub) TenantDevices(tenant string) []*DeviceConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*DeviceConn, 0)
	for _, d := range h.devices {
		if d.TenantID == tenant {
			out = append(out, d)
		}
	}
	return out
}

func (d *DeviceConn) Closed() <-chan struct{} { return d.closed }
