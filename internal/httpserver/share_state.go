package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
)

// 多浏览器共享状态（相机/对讲/录音/传输）：同一用户 A/B 两个浏览器同开时，
// B 打开页面应能看到 A 已开启的相机预览/录像、设备录音与进行中的传输，
// 而不是各自维护一份本地状态互相打架。状态只在内存（服务端是中转不是存储），
// 重启后清零，前端据此重新发起即可。
//
//   - GET /api/share/state：当前设备的相机/音频/对讲/录音状态 +
//     进行中的客户端下载与同租户文件传输任务（带 mine），前端轮询同步 UI；
//   - POST /api/share/talk：对讲共享参与者租约，A 开启后 B 打开页面
//     直接加入同一场对讲（听设备麦克风 + 浏览器麦克风上行分路播放），
//     任一参与者点结束全场结束；参与者周期续租，崩溃后租约过期自动退出。

// talkLeaseTTL 对讲参与者租约时长：每浏览器独立租期，前端对讲期间
// 每 3 秒 POST on=true 自动续租；冻结/被清理无法续约到期只清本人、
// 不影响其他参与者，全部到期整场结束并停设备扬声器/麦克风。
// 点结束发 on=false 全场结束，关页/切设备发 on=false+leaveOnly
// 只退出本人（最后一人退出同样收尾设备端）。
const talkLeaseTTL = 10 * time.Second

// cameraStopRetryDelay 相机观看者已清/全过期但 camera_preview_stop
// 下发失败（或主动停止转发失败）后的定时重试间隔：不靠前端轮询
// share state 才重试，间隔明显大于下发超时（5s）不刷设备。
const cameraStopRetryDelay = 15 * time.Second

type cameraShareState struct {
	tenant    string
	preview   bool
	recording bool
	facing    string // back / front，未预览过为空；停止后保留上次朝向供 UI 同步
	// viewers 观看者租约（页面实例 ID → 过期时间，viewerLeaseTTL）：
	// 只用于计数显示与幽灵清理，不阻塞停止——任一浏览器停预览都真停。
	viewers map[string]time.Time
	// leasedViewers 本轮预览曾有带 viewerId 的观看者登记：全过期后
	// share state 兜底下发 camera_preview_stop。无 viewerId 的旧前端
	// 开启不置位，避免刚开启就被误停；主动停止转发失败时置位供重试。
	leasedViewers bool
	// stopPending 已收到明确停预览指令（任一停全停、最新指令为准）：
	// 即使录像中、停预览转发失败，定时器/share state 也重试停预览
	// 并清录像状态；仅租约过期（无明确指令）时录像中不兜底停。
	// 新的预览开启/接管/录像开始（最新指令）清位。
	stopPending bool
	// previewGen 预览启停代次：过期兜底停止下发期间若有新的启停，
	// 失败恢复不得覆盖新状态。下发给前端区分前后两路预览：A 停后
	// B 在 A 轮询窗口内重开，A 凭代次变化识别新一路并重新接管，
	// 接管/续租带代次时与当前不符即迟到指令、不复活已停的预览。
	previewGen uint64
	// shooting 拍照进行中（执行端在设备、状态在服务端）：任一浏览器
	// 点拍照后全部相机页同步显示拍照中，重复拍照不重复下发；
	// photoSeq 成功拍照计数，前端凭递增同步成功提示并刷新媒体列表。
	shooting     bool
	photoSeq     uint64
	photoFailSeq uint64
	photoError   string
	// shootingOwner/recordingOwner 发起拍照/录像的页面实例：拍照中
	// 其他浏览器按钮禁用、录像中其他浏览器拍照/朝向禁用（前端按
	// mineShooting/mineRecording 判定），但停止录像/关预览任一端
	// 可用、最新指令为准；完成/停止后清位全部释放同步。
	shootingOwner  string
	recordingOwner string
}

// talkParticipant 一名对讲参与者：租约过期自动退出；slot 是上行音频
// 分路号（0-7，写进媒体帧 flags bits1-3），设备端按 slot 分路解码
// 分路播放，多人同时说话不串音。超过 8 人 slot=-1 只听不说。
type talkParticipant struct {
	expires time.Time
	slot    int
}

// talkLease 一场对讲：gen 代次区分前后两场，续租/加入/结束带 gen
// 时与当前场不符即视为迟到指令，不复活已结束的对讲、不误停新一场。
type talkLease struct {
	tenant       string
	gen          uint64
	participants map[string]*talkParticipant
	// seen 本场曾参与的全部页面：先到期者音频观看者租约可能还没
	// 过期，整场收尾按 seen 清，不留幽灵监听计数挡住停麦克风。
	seen map[string]bool
}

type recordingResult struct {
	tenant string
	seq    uint64
	state  string
	reason string
}
type deviceRecordingState struct {
	tenant string
	active bool
	name   string // 设备录音名称（启动时填写），停止后清空
}

// shareStateStore 按设备保存共享状态；与 captureGuard 一样按需初始化，
// 避免每个测试构造都带后台状态。now 可替换供测试推进租约过期。
type shareStateStore struct {
	mu         sync.Mutex
	cameras    map[string]*cameraShareState
	talks      map[string]*talkLease
	talkGenSeq uint64
	deviceRecs map[string]*deviceRecordingState
	recResults map[string]*recordingResult
	// locMsgs 定位页共享消息（与录音页 recResults 同款序号机制）：
	// 任一浏览器开/关定位、开/停轨迹的消息统一记序号，随
	// location_share 广播推送全部定位页，不只同步按钮。
	locMsgs map[string]*recordingResult
	now     func() time.Time
	// sendCameraStop 相机观看者全过期时下发 camera_preview_stop；
	// 默认走 hub.Request 等设备确认（同 capture guard sendStop），测试可替换。
	sendCameraStop func(deviceID, facing string) error
	// cameraTimers 相机观看者租约过期定时器（按设备一条）：到期主动
	// 走 cameraShareSnapshot 停预览，不靠前端轮询 share state 触发；
	// 观看者续租/启停时重设，无租约预览/已停时取消。
	cameraTimers map[string]*time.Timer
	// talkTimers 对讲参与者租约过期定时器（按设备一条）：到期主动
	// 清过期参与者，不靠前端轮询 share state；仍有参与者只清本人，
	// 全过期整场结束收尾设备扬声器/麦克风。
	talkTimers map[string]*time.Timer
	// talkLeaseTTLValue 测试可缩短验证定时器全过期收尾。
	talkLeaseTTLValue time.Duration
	// cameraLeaseTTL / cameraRetryDelay 默认 viewerLeaseTTL /
	// cameraStopRetryDelay，测试可缩短验证定时器主动停与失败重试。
	cameraLeaseTTL   time.Duration
	cameraRetryDelay time.Duration
}

func (s *Server) share() *shareStateStore {
	s.shareOnce.Do(func() {
		s.shareState = &shareStateStore{
			cameras:      make(map[string]*cameraShareState),
			talks:        make(map[string]*talkLease),
			deviceRecs:   make(map[string]*deviceRecordingState),
			recResults:   make(map[string]*recordingResult),
			locMsgs:      make(map[string]*recordingResult),
			now:          time.Now,
			cameraTimers: make(map[string]*time.Timer),
			talkTimers:   make(map[string]*time.Timer),
		}
		s.shareState.sendCameraStop = func(deviceID, facing string) error {
			if s.H == nil {
				return errors.New("hub unavailable")
			}
			res, err := s.H.Request(context.Background(), deviceID, "camera_preview_stop",
				map[string]any{"facing": facing}, 5*time.Second)
			if err != nil {
				return err
			}
			if !res.OK {
				if res.Reason != "" {
					return errors.New(res.Reason)
				}
				return errors.New("camera_preview_stop failed")
			}
			return nil
		}
	})
	return s.shareState
}

func (st *shareStateStore) nowTime() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

func (st *shareStateStore) cameraLeaseTTLValue() time.Duration {
	if st.cameraLeaseTTL > 0 {
		return st.cameraLeaseTTL
	}
	return viewerLeaseTTL
}

func (st *shareStateStore) cameraRetryDelayValue() time.Duration {
	if st.cameraRetryDelay > 0 {
		return st.cameraRetryDelay
	}
	return cameraStopRetryDelay
}

// cancelCameraTimerLocked 取消设备的相机租约定时器（调用方持 share 锁）。
func (st *shareStateStore) cancelCameraTimerLocked(deviceID string) {
	if t, ok := st.cameraTimers[deviceID]; ok {
		t.Stop()
		delete(st.cameraTimers, deviceID)
	}
}

// refreshCameraTimerLocked 按当前相机状态重设定时器（调用方持 share 锁）：
// 有观看者时在最早租约过期时触发；观看者已清/全过期但预览仍在
// （主动停止转发失败、下发失败恢复）时按重试间隔触发；未预览或
// 无 viewerId 旧前端开启（leasedViewers=false）不设定时器、不误停。
// 录像中且无明确停指令时不设定时器：预览租约过期不得下发
// camera_preview_stop 杀录像（设备停预览会关相机引擎、录像文件丢失）；
// 录像停止时 noteCameraRecording 重新按观看者租约设定，观看者已
// 全过期则随后兜底停。明确停预览（stopPending）录像中也设定时重试。
func (s *Server) refreshCameraTimerLocked(st *shareStateStore, deviceID string) {
	st.cancelCameraTimerLocked(deviceID)
	cam := st.cameras[deviceID]
	if cam == nil || !cam.preview || !cam.leasedViewers || (cam.recording && !cam.stopPending) {
		return
	}
	now := st.nowTime()
	cam.pruneViewers(now)
	delay := st.cameraRetryDelayValue()
	if len(cam.viewers) > 0 {
		var earliest time.Time
		for _, expires := range cam.viewers {
			if earliest.IsZero() || expires.Before(earliest) {
				earliest = expires
			}
		}
		delay = earliest.Sub(now)
		if delay < 0 {
			delay = 0
		}
		// 留一点余量，避免定时器在过期时刻前一瞬触发、prune 不掉又重设。
		delay += 5 * time.Millisecond
	}
	if st.cameraTimers == nil {
		st.cameraTimers = make(map[string]*time.Timer)
	}
	st.cameraTimers[deviceID] = time.AfterFunc(delay, func() { s.cameraTimerFire(deviceID) })
}

// cameraTimerFire 相机租约定时器触发：主动走 cameraShareSnapshot——
// 观看者仍有未过期时只重设定时器，全过期/已清时下发
// camera_preview_stop 真停预览，下发失败恢复并按重试间隔再试。
// 浏览器全关/崩溃后不靠任何前端轮询 share state 也能停设备相机。
func (s *Server) cameraTimerFire(deviceID string) {
	st := s.share()
	st.mu.Lock()
	delete(st.cameraTimers, deviceID)
	cam := st.cameras[deviceID]
	if cam == nil {
		st.mu.Unlock()
		return
	}
	tenant := cam.tenant
	st.mu.Unlock()
	s.cameraShareSnapshot(tenant, deviceID)
}

// shareDropDevice 删除设备时清其共享状态与相机定时器：设备已吊销，
// 定时器再触发也下发不了停止、失败重试会永久空转。
func (s *Server) shareDropDevice(deviceID string) {
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.cancelCameraTimerLocked(deviceID)
	st.cancelTalkTimerLocked(deviceID)
	delete(st.cameras, deviceID)
	delete(st.talks, deviceID)
	delete(st.deviceRecs, deviceID)
	s.screenRecMu.Lock()
	delete(s.screenRec, deviceID)
	delete(s.screenRecResults, deviceID)
	s.screenRecMu.Unlock()
}

// ---- 相机预览观看者租约 ----

// pruneViewers 清理相机观看者的过期租约（调用方持 share 锁）。
func (cam *cameraShareState) pruneViewers(now time.Time) {
	pruneViewerLeases(cam.viewers, now)
}

// cameraJoin 已在预览且朝向相同时登记/续租观看者并返回 joined=true，
// 调用方直接回成功、不重复向设备下发 start（重复 start 会重启采集闪断画面）。
// 前端观看期间周期以同朝向 preview on 调用即续租。计数前先 prune 过期租约；
// 观看者全过期但预览尚未被定时器/share state 兜底停时，续租仍可接管不重启。
// explicit 是用户明确点开启（非 joinOnly 接管/续租）：停指令未落地
// （stopPending，观看者已被 cameraLeave 清空）或观看者全过期只剩
// preview 缓存时不许 join 幽灵预览——join 成功却不下发 start，设备
// 相机不会被触发、前端只能等帧超时，刷新页面靠停/开两步才恢复。
// 拒绝 join 让调用方真下发 camera_preview_start 重新触发设备；
// joinOnly 在 stopPending 时同样拒绝，迟到续租不复活正在停的预览。
// 录像中不拒绝：显式开启同朝向是接管，重启采集会杀录像。
func (s *Server) cameraJoin(tenant, deviceID, facing, viewer string, explicit bool) (joined bool, viewers int) {
	if deviceID == "" || viewer == "" {
		return false, 0
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		return false, 0
	}
	now := st.nowTime()
	cam.pruneViewers(now)
	if !cam.preview || cam.facing != facing || cam.stopPending ||
		(explicit && cam.leasedViewers && len(cam.viewers) == 0 && !cam.recording) {
		// prune 可能清掉最早租约：按剩余观看者重设定时器。
		s.refreshCameraTimerLocked(st, deviceID)
		return false, 0
	}
	if cam.viewers == nil {
		cam.viewers = make(map[string]time.Time)
	}
	cam.viewers[viewer] = now.Add(st.cameraLeaseTTLValue())
	cam.leasedViewers = true
	cam.stopPending = false // 最新 preview on 指令取消未落地的停预览重试
	s.refreshCameraTimerLocked(st, deviceID)
	return true, len(cam.viewers)
}

// cameraLeave 停止预览时清全部观看者：任一浏览器点停止都真停，
// 不再按观看者引用计数拦截，调用方恒转发 stop，
// 另一浏览器靠 share state 轮询同步 preview=false。切设备/pagehide 的
// beacon stop 与主动停止后端无法区分，统一真停（与 captureLeave 一致）。
// leasedViewers 置位：stop 转发失败时 preview 保留，定时器/share state
// 判定观看者为空可重试下发 camera_preview_stop，不留幽灵预览。
// viewer 参数保留签名兼容调用方，不再决定是否拦截。
func (s *Server) cameraLeave(tenant, deviceID, viewer string) {
	if deviceID == "" {
		return
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant || !cam.preview {
		return
	}
	cam.viewers = nil
	cam.leasedViewers = true
	cam.stopPending = true // 明确停指令：录像中也全停，失败重试不被录像守卫挡
	// 转发成功后 noteCameraPreview(off) 会取消；转发失败/迟迟未回时
	// 定时器按重试间隔主动再下发 stop，不靠前端轮询。
	s.refreshCameraTimerLocked(st, deviceID)
}

// cameraLeaveOnly 只清本页观看者租约，不真停预览：前端开启等帧
// 超时/启动失败时清自己的缓存登记，其他浏览器在看不受影响；
// 本页是最后一个观看者时返回 true，调用方立即走 cameraShareSnapshot
// 下发 stop 清掉 preview 缓存，不等租约过期/定时重试——否则幽灵
// preview 残留，下次点开启只 join 缓存、不触发设备相机。
func (s *Server) cameraLeaveOnly(tenant, deviceID, viewer string) bool {
	if deviceID == "" || viewer == "" {
		return false
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant || !cam.preview {
		return false
	}
	delete(cam.viewers, viewer)
	cam.pruneViewers(st.nowTime())
	s.refreshCameraTimerLocked(st, deviceID)
	return cam.leasedViewers && len(cam.viewers) == 0 && (!cam.recording || cam.stopPending)
}

// noteCameraPreview 预览 start/stop 已在设备端成功后更新共享状态。
// start 登记/续租观看者（切换朝向时未过期观看者保留，画面朝向随之同步）；
// 无 viewerId 的旧前端 start 不置 leasedViewers，本轮预览不走过期兜底停。
// stop 清预览与观看者，朝向保留供另一浏览器 UI 回显。
func (s *Server) noteCameraPreview(tenant, deviceID string, on bool, facing, viewer string) {
	if deviceID == "" {
		return
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		cam = &cameraShareState{tenant: tenant}
		st.cameras[deviceID] = cam
	}
	cam.previewGen++
	if on {
		now := st.nowTime()
		cam.pruneViewers(now)
		cam.preview = true
		cam.facing = facing
		cam.stopPending = false
		cam.leasedViewers = viewer != ""
		if viewer != "" {
			if cam.viewers == nil {
				cam.viewers = make(map[string]time.Time)
			}
			cam.viewers[viewer] = now.Add(st.cameraLeaseTTLValue())
		}
		s.refreshCameraTimerLocked(st, deviceID)
		return
	}
	cam.preview = false
	cam.viewers = nil
	cam.leasedViewers = false
	cam.stopPending = false
	// 任一停全停：预览已在设备端停掉则录像必然已随相机引擎关闭，
	// 同步清 recording，不留 preview=false+recording=true 永久残留。
	cam.recording = false
	cam.recordingOwner = ""
	s.refreshCameraTimerLocked(st, deviceID)
}

// cameraShareSnapshot share state 的相机视图（相机租约定时器到期也走
// 这里主动停）：计数前 prune 过期租约；观看者全过期（或主动停止转发
// 失败后观看者已清）且 preview 仍在时，清理 preview 并下发
// camera_preview_stop 兜底停，避免浏览器崩溃后设备相机残留。下发不持
// share 锁（同 capture guard sendStop 先摘记录再下发）；下发失败恢复
// preview+leasedViewers 并按重试间隔设定时器再试，share state 轮询
// 也可提前重试。下发期间有新的预览启停时不恢复、不覆盖新状态。
func (s *Server) cameraShareSnapshot(tenant, deviceID string, viewers ...string) shareCameraView {
	viewer := ""
	if len(viewers) > 0 {
		viewer = viewers[0]
	}
	if deviceID == "" {
		return shareCameraView{}
	}
	st := s.share()
	st.mu.Lock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		st.mu.Unlock()
		return shareCameraView{}
	}
	cam.pruneViewers(st.nowTime())
	// 录像中仅租约过期不兜底停预览：停预览会关设备相机引擎杀录像，
	// preview/recording 状态保留供重新打开的浏览器接管并停录像；
	// 录像停止后 noteCameraRecording 重设定时器再兜底停预览。
	// 已有明确停指令（stopPending，任一停全停）则录像中也重试停。
	if !cam.preview || !cam.leasedViewers || len(cam.viewers) > 0 || (cam.recording && !cam.stopPending) {
		view := cam.viewLocked(viewer)
		// 定时器提前触发但仍有观看者时按最早租约重设；已停/无租约取消。
		s.refreshCameraTimerLocked(st, deviceID)
		st.mu.Unlock()
		return view
	}
	// 先摘掉预览记录再下发，避免并发 share state/定时器重复下发。
	facing := cam.facing
	gen := cam.previewGen
	cam.previewGen++
	cam.preview = false
	cam.viewers = nil
	cam.leasedViewers = false
	st.cancelCameraTimerLocked(deviceID)
	send := st.sendCameraStop
	st.mu.Unlock()

	var err error
	if send == nil {
		err = errors.New("camera stop sender unavailable")
	} else {
		err = send(deviceID, facing)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	cam = st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		return shareCameraView{}
	}
	if err != nil && cam.previewGen == gen+1 && !cam.preview {
		// 下发失败保留可重试：恢复预览标记，观看者仍为空，
		// 定时器按重试间隔再下发（share state 轮询也可提前重试）。
		cam.preview = true
		cam.leasedViewers = true
		log.Printf("[采集共享] 设备 %s 相机观看者为空，下发 camera_preview_stop 失败：%v（将定时重试）", deviceID, err)
	} else if err == nil && cam.previewGen == gen+1 {
		// 任一停全停：停预览成功则录像已随相机引擎关闭，清 recording
		// 与 stopPending，防 preview=false+recording=true 永久残留。
		if cam.recording && !cam.preview {
			cam.recording = false
			cam.recordingOwner = ""
			log.Printf("[采集共享] 设备 %s 停预览已全停，清理录像状态", deviceID)
		}
		cam.stopPending = false
		log.Printf("[采集共享] 设备 %s 相机观看者为空，已下发 camera_preview_stop 停止预览", deviceID)
	}
	cam.pruneViewers(st.nowTime())
	// 失败恢复后设定时重试；成功已停取消；下发期间新启停按新状态重设。
	s.refreshCameraTimerLocked(st, deviceID)
	return cam.viewLocked(viewer)
}

// viewLocked 相机共享视图（调用方持 share 锁）。mine* 只回布尔不
// 下发发起页 viewerId：本页发起或发起页租约已过期（关页无人接管）
// 时为 true 可操作，其他浏览器进行中按钮禁用、完成后同步释放。
func (cam *cameraShareState) viewLocked(viewer string) shareCameraView {
	mine := func(active bool, owner string) bool {
		if !active {
			return false
		}
		if owner == "" || owner == viewer {
			return true
		}
		_, ownerAlive := cam.viewers[owner]
		return !ownerAlive
	}
	return shareCameraView{
		Preview: cam.preview, Recording: cam.recording,
		Facing: cam.facing, Viewers: len(cam.viewers),
		Gen: cam.previewGen, Shooting: cam.shooting, PhotoSeq: cam.photoSeq,
		PhotoFailSeq: cam.photoFailSeq, PhotoError: cam.photoError,
		MineShooting:  mine(cam.shooting, cam.shootingOwner),
		MineRecording: mine(cam.recording, cam.recordingOwner),
	}
}

// cameraPhotoBegin 登记拍照开始：已在拍照返回 false，调用方回 409
// 不重复下发（多浏览器同时点拍照只执行一次，全部同步拍照中）。
func (s *Server) cameraPhotoBegin(tenant, deviceID, viewer string) bool {
	if deviceID == "" {
		return false
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		cam = &cameraShareState{tenant: tenant}
		st.cameras[deviceID] = cam
	}
	if cam.shooting {
		return false
	}
	cam.shooting = true
	cam.shootingOwner = viewer
	return true
}

// cameraPhotoFinish 拍照结束：清拍照中，成功递增 photoSeq 供其他
// 相机页同步成功提示/刷新媒体；失败不递增，前端只清拍照中状态。
func (s *Server) cameraPhotoFinish(tenant, deviceID string, ok bool, reason ...string) {
	if deviceID == "" {
		return
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		return
	}
	cam.shooting = false
	cam.shootingOwner = ""
	if ok {
		cam.photoSeq++
	} else {
		cam.photoFailSeq++
		cam.photoError = ""
		if len(reason) > 0 {
			cam.photoError = reason[0]
		}
	}
}

// cameraViewerRegistered 观看者是否已登记在当前预览：自己开启后
// 前端尚未轮询到新代次时续租带旧 gen，已登记观看者放行续租；
// 另一端停后重开时旧观看者已被清，不放行、不复活/不串入新一路
// （串入由 share state 代次同步后重新接管）。
func (s *Server) cameraViewerRegistered(tenant, deviceID, viewer string) bool {
	if deviceID == "" || viewer == "" {
		return false
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant || !cam.preview {
		return false
	}
	_, ok := cam.viewers[viewer]
	return ok
}

// cameraPreviewGen 当前预览代次（租户不符/无状态为 0）：joinOnly
// 接管/续租带代次校验，迟到指令不复活已停/已换的预览。
func (s *Server) cameraPreviewGen(tenant, deviceID string) uint64 {
	if deviceID == "" {
		return 0
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		return 0
	}
	return cam.previewGen
}

// noteCameraRecording 相机录像 start/stop 已在设备端成功后更新共享状态。
// 开始录像取消预览租约定时器（租约过期不杀录像）；停止录像按当前
// 观看者租约重设定时器：观看者已全过期时随后兜底停预览，不残留。
func (s *Server) noteCameraRecording(tenant, deviceID string, on bool, viewers ...string) {
	if deviceID == "" {
		return
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		cam = &cameraShareState{tenant: tenant}
		st.cameras[deviceID] = cam
	}
	cam.recording = on
	if on {
		cam.stopPending = false // 最新录像开始指令取消未落地的停预览重试
		if len(viewers) > 0 && viewers[0] != "" && cam.recordingOwner == "" {
			cam.recordingOwner = viewers[0]
		}
	} else {
		cam.recordingOwner = ""
	}
	s.refreshCameraTimerLocked(st, deviceID)
}

// cameraRecordingState 读相机预览/录像/朝向共享状态（租户不符按无状态）：
// handleCameraPreview 录像中先停录像再执行最新预览指令用。
func (s *Server) cameraRecordingState(tenant, deviceID string) (preview, recording bool, facing string) {
	if deviceID == "" {
		return false, false, ""
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant {
		return false, false, ""
	}
	return cam.preview, cam.recording, cam.facing
}

// ---- 对讲共享租约 ----

// talkReq 一次对讲指令：On 开/续/加入或结束/退出；JoinOnly 只加入
// 已在进行的对讲（B 打开页面自动加入、参与者续租），绝不拉起新一场；
// LeaveOnly 只退出本人（关页/切设备），否则 On=false 是任一参与者
// 点结束、全场结束；Gen 非 0 时须与当前场代次一致，迟到指令作废。
type talkReq struct {
	On        bool
	JoinOnly  bool
	LeaveOnly bool
	Gen       uint64
}

// talkResult 对讲指令结果：Active 当前是否在对讲；Gone 本次加入/续租
// 的那场已结束（前端同步停本地，不复活）；Gen 当前场代次（已结束为
// 结束的那场代次）；Participants 当前参与者数。
type talkResult struct {
	Active       bool
	Gone         bool
	Gen          uint64
	Participants int
	// ended 本次指令使整场结束（任一结束/最后一人退出）：调用方在
	// share 锁外收尾设备扬声器/麦克风；endedViewers 为结束时参与者。
	ended        bool
	endedViewers []string
}

// pruneTalkLocked 清过期参与者只清本人，参与者全过期整场删除并
// 异步收尾设备扬声器/麦克风（调用方持 share 锁；轮询/slot 抢在
// 定时器前 prune 时也不能留幽灵，新一场代次校验防误停）。
func (s *Server) pruneTalkLocked(st *shareStateStore, deviceID string, now time.Time) *talkLease {
	lease := st.talks[deviceID]
	if lease == nil {
		return nil
	}
	var expired []string
	for viewer, part := range lease.participants {
		if !now.Before(part.expires) {
			expired = append(expired, viewer)
			delete(lease.participants, viewer)
		}
	}
	if len(lease.participants) == 0 {
		tenant, gen := lease.tenant, lease.gen
		viewers := expired
		if len(lease.seen) > 0 {
			viewers = viewers[:0]
			for v := range lease.seen {
				viewers = append(viewers, v)
			}
		}
		delete(st.talks, deviceID)
		st.cancelTalkTimerLocked(deviceID)
		if len(expired) > 0 {
			go s.endTalkGhost(tenant, deviceID, gen, viewers)
		}
		return nil
	}
	if len(expired) > 0 {
		s.refreshTalkTimerLocked(st, deviceID)
	}
	return lease
}

func (st *shareStateStore) talkTTL() time.Duration {
	if st.talkLeaseTTLValue > 0 {
		return st.talkLeaseTTLValue
	}
	return talkLeaseTTL
}

func (st *shareStateStore) cancelTalkTimerLocked(deviceID string) {
	if t, ok := st.talkTimers[deviceID]; ok {
		t.Stop()
		delete(st.talkTimers, deviceID)
	}
}

// refreshTalkTimerLocked 按最早参与者租约过期重设定时器（调用方持
// share 锁）：每浏览器独立租期，某端冻结到期只清本人，其他参与者
// 继续；全部到期整场结束收尾。无参与者取消。
func (s *Server) refreshTalkTimerLocked(st *shareStateStore, deviceID string) {
	st.cancelTalkTimerLocked(deviceID)
	lease := st.talks[deviceID]
	if lease == nil || len(lease.participants) == 0 {
		return
	}
	now := st.nowTime()
	var earliest time.Time
	for _, part := range lease.participants {
		if earliest.IsZero() || part.expires.Before(earliest) {
			earliest = part.expires
		}
	}
	delay := earliest.Sub(now)
	if delay < 0 {
		delay = 0
	}
	delay += 5 * time.Millisecond
	if st.talkTimers == nil {
		st.talkTimers = make(map[string]*time.Timer)
	}
	st.talkTimers[deviceID] = time.AfterFunc(delay, func() { s.talkTimerFire(deviceID) })
}

// talkTimerFire 参与者租约到期：清过期本人，仍有参与者只重设定时器
// 不影响他人对讲；全部到期整场结束，锁外停设备扬声器/麦克风。
func (s *Server) talkTimerFire(deviceID string) {
	st := s.share()
	st.mu.Lock()
	delete(st.talkTimers, deviceID)
	lease := st.talks[deviceID]
	if lease == nil {
		st.mu.Unlock()
		return
	}
	tenant, gen := lease.tenant, lease.gen
	now := st.nowTime()
	var expired []string
	for viewer, part := range lease.participants {
		if !now.Before(part.expires) {
			expired = append(expired, viewer)
			delete(lease.participants, viewer)
		}
	}
	if len(lease.participants) > 0 {
		s.refreshTalkTimerLocked(st, deviceID)
		st.mu.Unlock()
		return
	}
	viewers := expired
	if len(lease.seen) > 0 {
		viewers = viewers[:0]
		for v := range lease.seen {
			viewers = append(viewers, v)
		}
	}
	delete(st.talks, deviceID)
	st.mu.Unlock()
	s.endTalkGhost(tenant, deviceID, gen, viewers)
}

// endTalkGhost 整场对讲已结束（全过期/最后一人退出/任一结束）后收尾
// 设备端：停扬声器；麦克风无其他监听观看者且无录音占用才停，有
// 监听/录音保留同一路采集不影响他人。新一场已开启时不误停。
func (s *Server) endTalkGhost(tenant, deviceID string, gen uint64, viewers []string) {
	if deviceID == "" {
		return
	}
	defer s.lockAudio(deviceID)()
	if active, curGen, _ := s.talkSnapshot(tenant, deviceID); active && curGen != gen {
		return // 已开新一场，迟到收尾不误停
	}
	// 对讲整场结束（任一结束/最后退出/租约全过期）：全部录音页同步
	// 清对讲提示消息，不留已结束对讲的提示冒充进行中。启动失败的
	// error 消息保留不被收尾清掉，两端都看到失败原因。
	if _, kind, _ := s.recordingResultSnapshot(tenant, deviceID); kind != "error" {
		s.noteRecordingMsg(tenant, deviceID, "stopped", "")
	}
	deviceRecOn, _ := s.deviceRecordingSnapshot(tenant, deviceID)
	g := s.capture()
	g.mu.Lock()
	st := g.states[deviceID]
	stopAudio := false
	audioSource, audioAac := "", false
	if st != nil && st.tenant == tenant {
		st.pruneViewers(g.nowTime())
		for _, viewer := range viewers {
			delete(st.audioViewers, viewer)
		}
		if st.audio && len(st.audioViewers) == 0 && !st.serverRec && !deviceRecOn {
			stopAudio = true
			audioSource, audioAac = st.audioSource, st.audioAac
			st.audio = false
			st.audioSource = ""
			st.audioAac = false
			st.audioLeased = false
			st.gen++
		}
		if !st.active() {
			delete(g.states, deviceID)
			g.cancelTimerLocked(deviceID)
		}
		g.refreshLeaseTimerLocked(deviceID)
	}
	g.mu.Unlock()
	s.broadcastCaptureShare(tenant, deviceID)
	// 扬声器恒停（对讲上行播放），麦克风按上面判定分路停。
	ops := []string{"audio_play_stop"}
	if stopAudio {
		ops = append(ops, "audio_stop")
	}
	for _, op := range ops {
		var err error
		if g.sendLeaseStop == nil {
			err = errLeaseStopUnavailable
		} else {
			err = g.sendLeaseStop(deviceID, op)
		}
		if err != nil {
			log.Printf("[采集共享] 设备 %s 对讲结束下发 %s 失败：%v", deviceID, op, err)
			if op == "audio_stop" {
				// 恢复在采记录，租约定时器按全过期重试停麦克风。
				g.mu.Lock()
				cur := g.states[deviceID]
				if cur == nil {
					cur = &captureState{tenant: tenant}
					g.states[deviceID] = cur
				}
				if !cur.audio && !cur.serverRec {
					cur.audio = true
					cur.audioSource = audioSource
					cur.audioAac = audioAac
					cur.audioLeased = true
				}
				g.refreshLeaseTimerLocked(deviceID)
				g.mu.Unlock()
				s.broadcastCaptureShare(tenant, deviceID)
			}
		}
	}
}

// talkSet 处理对讲开/加入/续租/结束/退出，开停以最新指令为准：
//   - On 且非 JoinOnly：无对讲则开新一场（新 gen），已有对讲则加入
//     同一场——A 开启后 B 点对讲/打开页面都是加入，不再互斥 409；
//   - On 且 JoinOnly：只加入/续租当前场，Gen 不符或无对讲回 Gone，
//     迟到的自动加入/续租不复活已结束的对讲；
//   - 非 On 且 LeaveOnly：只删本人参与者（关页/切设备不误停他人）；
//   - 非 On 且非 LeaveOnly：任一参与者点结束，整场删除全结束；
//     Gen 不符是上一场的迟到结束，不误停新一场。
func (s *Server) talkSet(tenant, deviceID, viewer string, req talkReq) talkResult {
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.nowTime()
	lease := st.talks[deviceID]
	if lease != nil && lease.tenant != tenant {
		delete(st.talks, deviceID)
		lease = nil
	}
	lease = s.pruneTalkLocked(st, deviceID, now)
	if !req.On {
		if lease == nil {
			st.cancelTalkTimerLocked(deviceID)
			return talkResult{Gone: true, Gen: req.Gen}
		}
		if req.Gen != 0 && req.Gen != lease.gen {
			s.refreshTalkTimerLocked(st, deviceID)
			return talkResult{Active: true, Gen: lease.gen, Participants: len(lease.participants)}
		}
		if req.LeaveOnly {
			gen := lease.gen
			viewers := []string{viewer}
			if len(lease.seen) > 0 {
				viewers = viewers[:0]
				for v := range lease.seen {
					viewers = append(viewers, v)
				}
			}
			delete(lease.participants, viewer)
			lease = s.pruneTalkLocked(st, deviceID, now)
			if lease == nil {
				st.cancelTalkTimerLocked(deviceID)
				return talkResult{Gone: true, Gen: gen, ended: true, endedViewers: viewers}
			}
			s.refreshTalkTimerLocked(st, deviceID)
			return talkResult{Active: true, Gen: lease.gen, Participants: len(lease.participants)}
		}
		gen := lease.gen
		viewers := make([]string, 0, len(lease.seen))
		for v := range lease.seen {
			viewers = append(viewers, v)
		}
		if len(viewers) == 0 {
			for v := range lease.participants {
				viewers = append(viewers, v)
			}
		}
		delete(st.talks, deviceID)
		st.cancelTalkTimerLocked(deviceID)
		return talkResult{Gone: true, Gen: gen, ended: true, endedViewers: viewers}
	}
	if lease == nil {
		if req.JoinOnly {
			return talkResult{Gone: true, Gen: req.Gen}
		}
		st.talkGenSeq++
		lease = &talkLease{tenant: tenant, gen: st.talkGenSeq, participants: make(map[string]*talkParticipant), seen: make(map[string]bool)}
		st.talks[deviceID] = lease
	} else if req.Gen != 0 && req.Gen != lease.gen {
		// 加入/续租的是上一场：那场已结束，不自动串进新一场，
		// 前端下一轮轮询看到新场再按最新指令加入。
		return talkResult{Active: true, Gone: true, Gen: lease.gen, Participants: len(lease.participants)}
	}
	part := lease.participants[viewer]
	if part == nil {
		used := make(map[int]bool, len(lease.participants))
		for _, other := range lease.participants {
			if other.slot >= 0 {
				used[other.slot] = true
			}
		}
		slot := -1
		for i := 0; i < 8; i++ {
			if !used[i] {
				slot = i
				break
			}
		}
		part = &talkParticipant{slot: slot}
		lease.participants[viewer] = part
	}
	part.expires = now.Add(st.talkTTL())
	if lease.seen == nil {
		lease.seen = make(map[string]bool)
	}
	lease.seen[viewer] = true
	s.refreshTalkTimerLocked(st, deviceID)
	return talkResult{Active: true, Gen: lease.gen, Participants: len(lease.participants)}
}

func (s *Server) talkActive(tenant, deviceID string) bool {
	active, _, _ := s.talkSnapshot(tenant, deviceID)
	return active
}

// talkSnapshot 当前对讲状态（活跃/代次/参与者数），计数前清过期参与者。
func (s *Server) talkSnapshot(tenant, deviceID string) (active bool, gen uint64, participants int) {
	if deviceID == "" {
		return false, 0, 0
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	lease := st.talks[deviceID]
	if lease == nil || lease.tenant != tenant {
		if lease != nil {
			delete(st.talks, deviceID)
		}
		return false, 0, 0
	}
	lease = s.pruneTalkLocked(st, deviceID, st.nowTime())
	if lease == nil {
		return false, 0, 0
	}
	return true, lease.gen, len(lease.participants)
}

// talkSlot 校验上行音频发送者是当前对讲参与者并返回其分路号：
// 非参与者（未加入/已结束/租约过期）返回 ok=false，服务端丢弃帧，
// 任一端结束对讲后迟到的上行帧不再播到设备扬声器。
func (s *Server) talkSlot(tenant, deviceID, viewer string) (slot int, ok bool) {
	if deviceID == "" || viewer == "" {
		return -1, false
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	lease := st.talks[deviceID]
	if lease == nil || lease.tenant != tenant {
		return -1, false
	}
	lease = s.pruneTalkLocked(st, deviceID, st.nowTime())
	if lease == nil {
		return -1, false
	}
	part := lease.participants[viewer]
	if part == nil || part.slot < 0 {
		return -1, false
	}
	return part.slot, true
}

// ---- 设备录音状态 ----

// noteDeviceRecording 设备录音 start/stop 成功后更新；服务端录音不走这里，
// 直接读 Rec.Active/Bytes（见 handleShareState），避免两份状态不一致。
func (s *Server) noteDeviceRecording(tenant, deviceID string, active bool, name string) {
	if deviceID == "" {
		return
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	if !active {
		delete(st.deviceRecs, deviceID)
		return
	}
	st.deviceRecs[deviceID] = &deviceRecordingState{tenant: tenant, active: true, name: name}
}

func (s *Server) deviceRecordingSnapshot(tenant, deviceID string) (bool, string) {
	if deviceID == "" {
		return false, ""
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	rec := st.deviceRecs[deviceID]
	if rec == nil || rec.tenant != tenant || !rec.active {
		return false, ""
	}
	return true, rec.name
}

func (s *Server) noteRecordingResult(tenant, deviceID, state, reason string) {
	if deviceID == "" {
		return
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.recResults == nil {
		st.recResults = make(map[string]*recordingResult)
	}
	r := st.recResults[deviceID]
	if r == nil || r.tenant != tenant {
		r = &recordingResult{tenant: tenant}
		st.recResults[deviceID] = r
	}
	r.seq++
	r.state = state
	r.reason = reason
}
func (s *Server) recordingResultSnapshot(tenant, deviceID string) (uint64, string, string) {
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	if r := st.recResults[deviceID]; r != nil && r.tenant == tenant {
		return r.seq, r.state, r.reason
	}
	return 0, "", ""
}

// noteLocationMsg 记一条定位页共享消息（只记序号不广播，调用方随后
// broadcastLocationShare 一并推送；kind 见前端 map.js 映射）。
func (s *Server) noteLocationMsg(tenant, deviceID, kind, reason string) {
	if deviceID == "" {
		return
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.locMsgs == nil {
		st.locMsgs = make(map[string]*recordingResult)
	}
	r := st.locMsgs[deviceID]
	if r == nil || r.tenant != tenant {
		r = &recordingResult{tenant: tenant}
		st.locMsgs[deviceID] = r
	}
	r.seq++
	r.state = kind
	r.reason = reason
}

func (s *Server) locationMsgSnapshot(tenant, deviceID string) (uint64, string, string) {
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	if r := st.locMsgs[deviceID]; r != nil && r.tenant == tenant {
		return r.seq, r.state, r.reason
	}
	return 0, "", ""
}

// ---- 共享状态接口 ----

type shareCameraView struct {
	Preview       bool   `json:"preview"`
	Recording     bool   `json:"recording"`
	Facing        string `json:"facing"`
	Viewers       int    `json:"viewers"`
	Gen           uint64 `json:"gen"`
	Shooting      bool   `json:"shooting"`
	PhotoSeq      uint64 `json:"photoSeq"`
	PhotoFailSeq  uint64 `json:"photoFailSeq"`
	PhotoError    string `json:"photoError"`
	MineShooting  bool   `json:"mineShooting"`
	MineRecording bool   `json:"mineRecording"`
}

type shareAudioView struct {
	Active  bool   `json:"active"`
	Viewers int    `json:"viewers"`
	Gen     uint64 `json:"gen"`
}

type shareTalkView struct {
	Active       bool   `json:"active"`
	Gen          uint64 `json:"gen"`
	Participants int    `json:"participants"`
}

type shareRecordingView struct {
	ServerActive   bool   `json:"serverActive"`
	ServerReceived int64  `json:"serverReceived"`
	DeviceActive   bool   `json:"deviceActive"`
	DeviceName     string `json:"deviceName"`
	ResultSeq      uint64 `json:"resultSeq"`
	ResultState    string `json:"resultState"`
	ResultReason   string `json:"resultReason"`
}

type shareClientDownloadView struct {
	ID string `json:"id"`
	// Mine 本会话发起；false 为同租户他人发起。客户端下载是服务端
	// 下载，同租户任一浏览器都可取消，mine 只标发起者。会话哈希不下发。
	Mine   bool   `json:"mine"`
	Status string `json:"status"`
	Stage  string `json:"stage"`
	Read   int64  `json:"read"`
	Total  int64  `json:"total"`
	Name   string `json:"name"`
}

type shareTransferView struct {
	Kind string `json:"kind"` // fetch / upload / paste / gallery
	ID   string `json:"id"`
	// Mine 本会话发起（可取消）；false 只看进度。会话哈希不下发。
	Mine      bool   `json:"mine"`
	State     string `json:"state"`
	Op        string `json:"op"`
	Name      string `json:"name"`
	Received  int64  `json:"received"`
	Served    int64  `json:"served"`
	Size      int64  `json:"size"`
	DeviceID  string `json:"deviceId"`
	Reason    string `json:"reason"`
	UpdatedAt int64  `json:"updatedAt"`
}

// shareDeviceID 当前选中设备；依赖未注入（个别测试构造）时返回空，
// 状态接口仍返回传输/下载列表，不因无设备整页报错。
func (s *Server) shareDeviceID(sess *auth.Session) string {
	if s.Auth == nil || s.St == nil || s.H == nil {
		return ""
	}
	id, _ := s.currentDeviceID(sess)
	return id
}

// handleShareState GET /api/share/state：当前设备共享状态快照。
// 数组恒为 [] 不为 null，前端可直接遍历。
func (s *Server) handleShareState(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	deviceID := s.shareDeviceID(sess)

	// 相机观看者全过期时在此判定清理 preview 并兜底下发 stop（见
	// cameraShareSnapshot）；采集观看者全过期不直接停设备，只 prune 计数。
	camera := s.cameraShareSnapshot(sess.TenantID, deviceID, validViewerID(r.URL.Query().Get("viewerId")))

	// 音频读 capture 状态（与 live 页 capture_share 同一份记录）。
	audio := shareAudioView{}
	if deviceID != "" {
		g := s.capture()
		g.mu.Lock()
		if cs := g.states[deviceID]; cs != nil && cs.tenant == sess.TenantID {
			cs.pruneViewers(g.nowTime())
			audio = shareAudioView{Active: cs.audio, Viewers: len(cs.audioViewers), Gen: cs.audioGen}
		}
		g.mu.Unlock()
	}

	recording := shareRecordingView{}
	if deviceID != "" && s.Rec != nil {
		recording.ServerReceived, recording.ServerActive = s.Rec.Bytes(deviceID)
	}
	recording.DeviceActive, recording.DeviceName = s.deviceRecordingSnapshot(sess.TenantID, deviceID)
	recording.ResultSeq, recording.ResultState, recording.ResultReason = s.recordingResultSnapshot(sess.TenantID, deviceID)

	downloads := make([]shareClientDownloadView, 0)
	for _, j := range clientDownloadJobs.listActiveFor(clientDownloadOwner(sess)) {
		downloads = append(downloads, shareClientDownloadView{
			ID: j.ID, Mine: j.mine(sess), Status: j.Status, Stage: j.Stage,
			Read: j.Read, Total: j.Total, Name: j.Name,
		})
	}
	// 与其它接口一致的 {ok,data} 信封：前端 getData 直接取 data。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": map[string]any{
			"deviceId": deviceID,
			"camera":   camera,
			"audio":    audio,
			"talk": func() shareTalkView {
				active, gen, participants := s.talkSnapshot(sess.TenantID, deviceID)
				return shareTalkView{Active: active, Gen: gen, Participants: participants}
			}(),
			"recording":       recording,
			"clientDownloads": downloads,
			"transfers":       listShareTransfers(browserIdentityOf(sess)),
		},
	})
}

// listShareTransfers 同租户进行中的中转传输：relayFetchJobs（设备→服务端
// 抓取/相册/粘贴/录音上传）+ relayUploadProgress（服务端→设备写入）。
// 条目带 mine：本会话发起可取消，他人只看进度；跨租户不列。
// 只列 active：done/error 由发起页自己的轮询收尾，另一浏览器不应看到
// 滞留 30 分钟 TTL 的历史任务。received/served 两键同值，前端按 kind 取用。
func listShareTransfers(identity browserIdentity) []shareTransferView {
	type pending struct {
		view    shareTransferView
		taskID  string
		updated time.Time
	}
	var list []pending
	relayProgressMu.Lock()
	for id, j := range relayFetchJobs {
		if !identity.visible(j.tenant) {
			continue
		}
		kind := "fetch"
		switch j.op {
		case "gallery_fetch":
			kind = "gallery"
		case "files_paste":
			kind = "paste"
		}
		list = append(list, pending{
			view: shareTransferView{
				Kind: kind, ID: id, Mine: identity.mine(j.tenant, j.sessionHash),
				State: func() string {
					if j.cancelled && j.state == "active" {
						return "canceled"
					}
					return j.state
				}(), Op: j.op, Name: j.name, DeviceID: j.deviceID, Reason: j.reason, UpdatedAt: j.updated.UnixMilli(),
			},
			taskID:  j.taskID,
			updated: j.updated,
		})
	}
	for id, p := range relayProgressByUpload {
		if !identity.visible(p.tenant) {
			continue
		}
		list = append(list, pending{
			view: shareTransferView{
				Kind: "upload", ID: id, Mine: identity.mine(p.tenant, p.sessionHash),
				State: func() string {
					if p.cancelled && p.state == "active" {
						return "canceled"
					}
					return p.state
				}(), Op: "files_write_url",
				Name: p.name, Received: p.served, Served: p.served,
				Size: p.size, DeviceID: p.deviceID, Reason: p.reason, UpdatedAt: p.updated.UnixMilli(),
			},
			updated: p.updated,
		})
	}
	relayProgressMu.Unlock()

	// 抓取已接收字节只读任务精确绑定的租约（与 transfer/progress
	// 同口径）；未绑定（刚登记未下发）received 恒 0，不退回
	// LatestTask 串读同设备同 op 另一个浏览器的抓取进度。
	// 粘贴是设备内复制、无租约，received 恒 0。锁外读租约避免锁序耦合。
	for i := range list {
		v := &list[i].view
		if v.Kind == "paste" || v.DeviceID == "" || v.Op == "" || list[i].taskID == "" {
			continue
		}
		if task, found := mediaLeases.Task(list[i].taskID); found {
			v.Received, v.Served = task.Received, task.Received
			if task.Total > 0 {
				v.Size = task.Total
			}
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].updated.Equal(list[j].updated) {
			return list[i].updated.Before(list[j].updated)
		}
		return list[i].view.ID < list[j].view.ID
	})
	out := make([]shareTransferView, 0, len(list))
	for _, p := range list {
		out = append(out, p.view)
	}
	return out
}

// targetDeviceID 解析请求体 deviceId：带了按该设备处理（须属本租户且
// 未吊销，否则 ok=false），不带用会话当前设备。前端续租/stop 带目标
// deviceId 时防切设备竞态误停/误续刚切换的新设备。
func (s *Server) targetDeviceID(sess *auth.Session, requested string) (string, bool) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return s.shareDeviceID(sess), true
	}
	if s.St == nil {
		return "", false
	}
	d, ok := s.St.DeviceByID(requested)
	if !ok || d.TenantID != sess.TenantID || d.Revoked {
		return "", false
	}
	return d.ID, true
}

// handleShareTalk POST /api/share/talk {viewerId,on,deviceId?,joinOnly?,leaveOnly?,gen?}：
// 对讲共享：开启/加入/续租/结束/退出（语义见 talkSet）。加入/续租的
// 那场已结束回 409+active=false，前端同步停本地、不复活；其余成功回
// {ok,active,gen,participants}。deviceId 带了按目标设备，不带按会话当前设备。
func (s *Server) handleShareTalk(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ViewerID  string `json:"viewerId"`
		On        bool   `json:"on"`
		DeviceID  string `json:"deviceId"`
		JoinOnly  bool   `json:"joinOnly"`
		LeaveOnly bool   `json:"leaveOnly"`
		Gen       uint64 `json:"gen"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	viewer := strings.TrimSpace(req.ViewerID)
	if viewer == "" || len(viewer) > 64 {
		writeErr(w, http.StatusUnprocessableEntity, "missing viewerId")
		return
	}
	deviceID, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if deviceID == "" {
		writeErr(w, http.StatusConflict, "no device")
		return
	}
	res := s.talkSet(sess.TenantID, deviceID, viewer, talkReq{
		On: req.On, JoinOnly: req.JoinOnly, LeaveOnly: req.LeaveOnly, Gen: req.Gen,
	})
	if res.ended {
		// 整场结束后端收尾设备扬声器/麦克风（前端已停时重复停无副作用，
		// 最后一人关页/退出时靠这里不留幽灵采集）。
		s.endTalkGhost(sess.TenantID, deviceID, res.Gen, res.endedViewers)
	}
	if req.On && res.Gone {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "active": res.Active, "gen": res.Gen,
			"participants": res.Participants, "reason": "对讲已结束",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "active": res.Active, "gen": res.Gen,
		"participants": res.Participants, "leaseMs": talkLeaseTTL.Milliseconds(),
	})
}

// validViewerID 归一化前端页面实例 ID：超长视为无 ID（旧前端行为）。
func validViewerID(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 64 {
		return ""
	}
	return v
}
