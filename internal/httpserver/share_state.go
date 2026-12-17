package httpserver

import (
	"encoding/json"
	"io"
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
//     进行中的客户端下载与同 owner 的文件传输任务，前端轮询同步 UI；
//   - POST /api/share/talk：对讲互斥占用租约，一人对讲时另一人明确 409，
//     占用者周期续租，浏览器崩溃后租约过期自动释放。

// talkLeaseTTL 对讲占用租约时长：前端对讲期间周期 POST on=true 续租
// （间隔须明显小于 TTL），停止/关页发 on=false 立即释放。
const talkLeaseTTL = 10 * time.Second

type cameraShareState struct {
	tenant    string
	preview   bool
	recording bool
	facing    string // back / front，未预览过为空；停止后保留上次朝向供 UI 同步
	viewers   map[string]struct{}
}

type talkLease struct {
	tenant  string
	viewer  string
	expires time.Time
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
	deviceRecs map[string]*deviceRecordingState
	now        func() time.Time
}

func (s *Server) share() *shareStateStore {
	s.shareOnce.Do(func() {
		s.shareState = &shareStateStore{
			cameras:    make(map[string]*cameraShareState),
			talks:      make(map[string]*talkLease),
			deviceRecs: make(map[string]*deviceRecordingState),
			now:        time.Now,
		}
	})
	return s.shareState
}

// ---- 相机预览观看者引用计数 ----

// cameraJoin 已在预览且朝向相同时登记观看者并返回 joined=true，
// 调用方直接回成功、不重复向设备下发 start（重复 start 会重启采集闪断画面）。
func (s *Server) cameraJoin(tenant, deviceID, facing, viewer string) (joined bool, viewers int) {
	if deviceID == "" || viewer == "" {
		return false, 0
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant || !cam.preview || cam.facing != facing {
		return false, 0
	}
	if cam.viewers == nil {
		cam.viewers = make(map[string]struct{})
	}
	cam.viewers[viewer] = struct{}{}
	return true, len(cam.viewers)
}

// cameraLeave 停止预览时移除观看者：还有其他观看者时 hold=true，
// 调用方不向设备下发 stop（另一浏览器继续看）；最后一个离开才放行。
// 无 viewerId 的旧前端保持原行为直接转发（与 captureLeave 一致）。
func (s *Server) cameraLeave(tenant, deviceID, viewer string) (hold bool, viewers int, facing string) {
	if deviceID == "" || viewer == "" {
		return false, 0, ""
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	cam := st.cameras[deviceID]
	if cam == nil || cam.tenant != tenant || !cam.preview {
		return false, 0, ""
	}
	delete(cam.viewers, viewer)
	return len(cam.viewers) > 0, len(cam.viewers), cam.facing
}

// noteCameraPreview 预览 start/stop 已在设备端成功后更新共享状态。
// start 登记观看者（切换朝向时已有观看者保留，画面朝向随之同步）；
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
	if on {
		cam.preview = true
		cam.facing = facing
		if viewer != "" {
			if cam.viewers == nil {
				cam.viewers = make(map[string]struct{})
			}
			cam.viewers[viewer] = struct{}{}
		}
		return
	}
	cam.preview = false
	cam.viewers = nil
}

// noteCameraRecording 相机录像 start/stop 已在设备端成功后更新共享状态。
func (s *Server) noteCameraRecording(tenant, deviceID string, on bool) {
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
}

// ---- 对讲互斥租约 ----

// talkSet on=true 占用/续租、on=false 释放。返回 (当前是否有人占用, 是否冲突)：
// 他人占用未过期时占用与释放都冲突——释放不能踢掉别人的租约，
// 旧占用者租约过期被接管后迟到的 on=false 也不能误释放新占用者。
func (s *Server) talkSet(tenant, deviceID, viewer string, on bool) (active, conflict bool) {
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	lease := st.talks[deviceID]
	if lease != nil && (lease.tenant != tenant || !now.Before(lease.expires)) {
		delete(st.talks, deviceID)
		lease = nil
	}
	if on {
		if lease != nil && lease.viewer != viewer {
			return true, true
		}
		st.talks[deviceID] = &talkLease{tenant: tenant, viewer: viewer, expires: now.Add(talkLeaseTTL)}
		return true, false
	}
	if lease == nil {
		return false, false
	}
	if lease.viewer != viewer {
		return true, true
	}
	delete(st.talks, deviceID)
	return false, false
}

func (s *Server) talkActive(tenant, deviceID string) bool {
	if deviceID == "" {
		return false
	}
	st := s.share()
	st.mu.Lock()
	defer st.mu.Unlock()
	lease := st.talks[deviceID]
	if lease == nil {
		return false
	}
	if lease.tenant != tenant || !st.now().Before(lease.expires) {
		delete(st.talks, deviceID)
		return false
	}
	return true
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

// ---- 共享状态接口 ----

type shareCameraView struct {
	Preview   bool   `json:"preview"`
	Recording bool   `json:"recording"`
	Facing    string `json:"facing"`
	Viewers   int    `json:"viewers"`
}

type shareAudioView struct {
	Active  bool `json:"active"`
	Viewers int  `json:"viewers"`
}

type shareTalkView struct {
	Active bool `json:"active"`
}

type shareRecordingView struct {
	ServerActive   bool   `json:"serverActive"`
	ServerReceived int64  `json:"serverReceived"`
	DeviceActive   bool   `json:"deviceActive"`
	DeviceName     string `json:"deviceName"`
}

type shareClientDownloadView struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Stage  string `json:"stage"`
	Read   int64  `json:"read"`
	Total  int64  `json:"total"`
	Name   string `json:"name"`
}

type shareTransferView struct {
	Kind     string `json:"kind"` // fetch / upload / paste / gallery
	ID       string `json:"id"`
	State    string `json:"state"`
	Op       string `json:"op"`
	Name     string `json:"name"`
	Received int64  `json:"received"`
	Served   int64  `json:"served"`
	Size     int64  `json:"size"`
	DeviceID string `json:"deviceId"`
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

	camera := shareCameraView{}
	if deviceID != "" {
		st := s.share()
		st.mu.Lock()
		if cam := st.cameras[deviceID]; cam != nil && cam.tenant == sess.TenantID {
			camera = shareCameraView{
				Preview: cam.preview, Recording: cam.recording,
				Facing: cam.facing, Viewers: len(cam.viewers),
			}
		}
		st.mu.Unlock()
	}

	// 音频读 capture 状态（与 live 页 capture_share 同一份记录）。
	audio := shareAudioView{}
	if deviceID != "" {
		g := s.capture()
		g.mu.Lock()
		if cs := g.states[deviceID]; cs != nil && cs.tenant == sess.TenantID {
			audio = shareAudioView{Active: cs.audio, Viewers: len(cs.audioViewers)}
		}
		g.mu.Unlock()
	}

	recording := shareRecordingView{}
	if deviceID != "" && s.Rec != nil {
		recording.ServerReceived, recording.ServerActive = s.Rec.Bytes(deviceID)
	}
	recording.DeviceActive, recording.DeviceName = s.deviceRecordingSnapshot(sess.TenantID, deviceID)

	downloads := make([]shareClientDownloadView, 0)
	for _, j := range clientDownloadJobs.listActive() {
		downloads = append(downloads, shareClientDownloadView{
			ID: j.ID, Status: j.Status, Stage: j.Stage,
			Read: j.Read, Total: j.Total, Name: j.Name,
		})
	}

	owner := "browser:" + sess.TenantID + "\x00" + sess.UserID
	// 与其它接口一致的 {ok,data} 信封：前端 getData 直接取 data。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"data": map[string]any{
			"deviceId":        deviceID,
			"camera":          camera,
			"audio":           audio,
			"talk":            shareTalkView{Active: s.talkActive(sess.TenantID, deviceID)},
			"recording":       recording,
			"clientDownloads": downloads,
			"transfers":       listShareTransfers(owner),
		},
	})
}

// listShareTransfers 同 owner 进行中的中转传输：relayFetchJobs（设备→服务端
// 抓取/相册/粘贴/录音上传）+ relayUploadProgress（服务端→设备写入）。
// 只列 active：done/error 由发起页自己的轮询收尾，另一浏览器不应看到
// 滞留 30 分钟 TTL 的历史任务。received/served 两键同值，前端按 kind 取用。
func listShareTransfers(owner string) []shareTransferView {
	type pending struct {
		view    shareTransferView
		updated time.Time
	}
	var list []pending
	relayProgressMu.Lock()
	for id, j := range relayFetchJobs {
		if j.owner != owner || j.state != "active" || j.cancelled {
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
				Kind: kind, ID: id, State: j.state, Op: j.op,
				Name: j.name, DeviceID: j.deviceID,
			},
			updated: j.updated,
		})
	}
	for id, p := range relayProgressByUpload {
		if p.owner != owner || p.state != "active" || p.cancelled {
			continue
		}
		list = append(list, pending{
			view: shareTransferView{
				Kind: "upload", ID: id, State: p.state, Op: "files_write_url",
				Name: p.name, Received: p.served, Served: p.served,
				Size: p.size, DeviceID: p.deviceID,
			},
			updated: p.updated,
		})
	}
	relayProgressMu.Unlock()

	// 抓取已接收字节读对应租约任务（与 transfer/progress 同口径）；
	// 粘贴是设备内复制、无租约，received 恒 0。锁外读租约避免锁序耦合。
	for i := range list {
		v := &list[i].view
		if v.Kind == "paste" || v.DeviceID == "" || v.Op == "" {
			continue
		}
		if task, found := mediaLeases.LatestTask(v.DeviceID, v.Op); found {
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

// handleShareTalk POST /api/share/talk {viewerId,on}：对讲互斥占用。
// 占用/续租/释放成功回 {ok,active}；他人占用回 409 明示，不静默抢占。
func (s *Server) handleShareTalk(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ViewerID string `json:"viewerId"`
		On       bool   `json:"on"`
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
	deviceID := s.shareDeviceID(sess)
	if deviceID == "" {
		writeErr(w, http.StatusConflict, "no device")
		return
	}
	active, conflict := s.talkSet(sess.TenantID, deviceID, viewer, req.On)
	if conflict {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "active": true, "reason": "对讲已被其他浏览器占用",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "active": active, "leaseMs": talkLeaseTTL.Milliseconds(),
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
