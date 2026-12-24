package httpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// TrackManager 在服务端持续采样设备定位并落库。浏览器只是查看者，
// 关闭页面不会结束轨迹；服务重启后会从 RECORDING 状态恢复采样。
type TrackManager struct {
	s      *Server
	mu     sync.Mutex
	active map[string]*trackSession // deviceID -> session
	// 坐标名回填节流：列表 5 秒轮询，逆地理持续失败时不能每轮都打外部接口。
	nameMu    sync.Mutex
	nameRetry map[string]time.Time
}

type trackSession struct {
	mgr       *TrackManager
	track     store.LocationTrack
	stop      chan struct{}
	done      chan struct{}
	lastLat   float64
	lastLng   float64
	hasLast   bool
	lastPoint time.Time
	lastSeen  time.Time
	lastRetry time.Time
}

func NewTrackManager(s *Server) *TrackManager {
	return &TrackManager{s: s, active: make(map[string]*trackSession), nameRetry: make(map[string]time.Time)}
}

// Resume 服务启动时恢复所有 RECORDING 轨迹的后台采样。
func (m *TrackManager) Resume() {
	for _, t := range m.s.St.ActiveLocationTracks() {
		m.mu.Lock()
		if _, exists := m.active[t.DeviceID]; !exists {
			m.attachLocked(t)
		}
		m.mu.Unlock()
		if m.s.H.IsOnline(t.DeviceID) {
			m.sendLocationStart(t.DeviceID)
		}
		log.Printf("[轨迹] 恢复记录 %s（设备 %s）", t.ID, t.DeviceID)
	}
}

// Start 开始一条轨迹。已有 RECORDING 轨迹时直接复用，避免重复点击产生多条。
func (m *TrackManager) Start(tenantID, deviceID string) (store.LocationTrack, error) {
	m.mu.Lock()
	if sess := m.active[deviceID]; sess != nil {
		id := sess.track.ID
		m.mu.Unlock()
		m.sendLocationStart(deviceID)
		// 后台采样协程会持续更新会话里的 track，接口返回数据库快照，避免并发读写。
		if t, ok := m.s.St.LocationTrackByID(id); ok {
			return t, nil
		}
		return store.LocationTrack{ID: id}, nil
	}
	if t, ok := m.s.St.ActiveLocationTrackByDevice(deviceID); ok {
		sess := m.attachLocked(t)
		m.mu.Unlock()
		m.sendLocationStart(deviceID)
		return sess.track, nil
	}

	now := time.Now()
	t := store.LocationTrack{
		ID:        store.NewID(),
		TenantID:  tenantID,
		DeviceID:  deviceID,
		Name:      "轨迹 " + now.Format("01-02 15:04"),
		Status:    store.TrackRecording,
		StartedAt: now,
		CreatedAt: now,
	}
	if loc, ok := m.s.St.LocationByDevice(deviceID); ok {
		t.StartLat, t.StartLng = loc.Lat, loc.Lng
		t.EndLat, t.EndLng = loc.Lat, loc.Lng
		t.StartName = m.reverseName(tenantID, loc.Lat, loc.Lng)
		t.Name = trackName(t)
	}
	if err := m.s.St.CreateLocationTrack(t); err != nil {
		m.mu.Unlock()
		return store.LocationTrack{}, err
	}
	sess := m.attachLocked(t)
	// 有当前定位就先落起始点，保证即使设备之后不再上报也能看到起点。
	if loc, ok := m.s.St.LocationByDevice(deviceID); ok {
		m.addPoint(sess, loc.Lat, loc.Lng, loc.Accuracy, loc.Provider, loc.UpdatedAt)
	}
	m.mu.Unlock()

	m.sendLocationStart(deviceID)
	if t, ok := m.s.St.LocationTrackByID(sess.track.ID); ok {
		return t, nil
	}
	return store.LocationTrack{ID: sess.track.ID}, nil
}

// Stop 结束设备当前轨迹；会等最后一次定位/反向地理编码完成后再返回。
func (m *TrackManager) Stop(tenantID, deviceID, trackID string) (store.LocationTrack, error) {
	m.mu.Lock()
	sess := m.active[deviceID]
	if sess == nil {
		if trackID != "" {
			// 轨迹 ID 必须属于当前设备和租户，避免拿着别的设备的轨迹 ID 结束别人的记录。
			if t, ok := m.s.St.LocationTrackByID(trackID); ok && t.Status == store.TrackRecording &&
				t.DeviceID == deviceID && t.TenantID == tenantID {
				sess = m.attachLocked(t)
			}
		} else if t, ok := m.s.St.ActiveLocationTrackByDevice(deviceID); ok {
			sess = m.attachLocked(t)
		}
	}
	if sess == nil {
		m.mu.Unlock()
		return store.LocationTrack{}, fmt.Errorf("当前没有正在记录的轨迹")
	}
	if trackID != "" && sess.track.ID != trackID {
		m.mu.Unlock()
		return store.LocationTrack{}, fmt.Errorf("轨迹不属于当前设备")
	}
	delete(m.active, deviceID)
	id := sess.track.ID
	close(sess.stop)
	m.mu.Unlock()

	select {
	case <-sess.done:
	case <-time.After(30 * time.Second):
		log.Printf("[轨迹] 结束等待超时 %s", id)
	}
	if t, ok := m.s.St.LocationTrackByID(id); ok {
		return t, nil
	}
	return store.LocationTrack{}, fmt.Errorf("轨迹不存在")
}

// DropDevice 删除设备时结束其录制中轨迹的采样会话（不等待反向地理编码，
// 会话自行 finish 落库；DeleteDevice 事务已把 RECORDING 置 FINISHED 兜底）。
func (m *TrackManager) DropDevice(deviceID string) {
	m.mu.Lock()
	sess := m.active[deviceID]
	if sess != nil {
		delete(m.active, deviceID)
	}
	m.mu.Unlock()
	if sess != nil {
		close(sess.stop)
	}
}

func (m *TrackManager) attachLocked(t store.LocationTrack) *trackSession {
	sess := &trackSession{
		mgr:       m,
		track:     t,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
		lastPoint: time.Now(),
		lastSeen:  time.Now(),
		lastRetry: time.Now(),
	}
	if t.StartLat != 0 || t.StartLng != 0 {
		sess.lastLat, sess.lastLng, sess.hasLast = t.StartLat, t.StartLng, true
	}
	m.active[t.DeviceID] = sess
	go sess.run()
	return sess
}

func (s *trackSession) run() {
	defer close(s.done)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			s.finish()
			return
		case <-ticker.C:
			s.sample()
			s.retryCapture()
		}
	}
}

func (s *trackSession) sample() {
	loc, ok := s.mgr.s.St.LocationByDevice(s.track.DeviceID)
	if !ok {
		return
	}
	now := time.Now()
	if loc.UpdatedAt.After(s.lastSeen) {
		s.lastSeen = loc.UpdatedAt
	}
	if !s.hasLast {
		s.mgr.addPoint(s, loc.Lat, loc.Lng, loc.Accuracy, loc.Provider, loc.UpdatedAt)
		return
	}
	dist := haversineM(s.lastLat, s.lastLng, loc.Lat, loc.Lng)
	// 静止时的 GPS 抖动不落点，避免轨迹线变成一团。
	if dist < 3 {
		return
	}
	if now.Sub(s.lastPoint) < 2*time.Second {
		return
	}
	s.mgr.addPoint(s, loc.Lat, loc.Lng, loc.Accuracy, loc.Provider, loc.UpdatedAt)
}

// retryCapture 设备长时间没有新定位时，由服务端重新触发一次采集（例如客户端重连/定位被系统回收）。
func (s *trackSession) retryCapture() {
	if !s.mgr.s.H.IsOnline(s.track.DeviceID) {
		return
	}
	if time.Since(s.lastSeen) < 20*time.Second || time.Since(s.lastRetry) < 20*time.Second {
		return
	}
	s.lastRetry = time.Now()
	s.mgr.sendLocationStart(s.track.DeviceID)
	log.Printf("[轨迹] 设备 %s 定位超时，重新请求定位采集", s.track.DeviceID)
}

func (m *TrackManager) addPoint(s *trackSession, lat, lng, accuracy float64, provider string, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	if s.hasLast {
		d := haversineM(s.lastLat, s.lastLng, lat, lng)
		if d >= 0 {
			s.track.DistanceM += d
		}
	} else {
		// 第一个采样点就是轨迹起点；不补这里，轨迹结束后起点会一直是 0,0。
		s.track.StartLat, s.track.StartLng = lat, lng
	}
	p := store.LocationTrackPoint{
		TrackID: s.track.ID, Lat: lat, Lng: lng, Accuracy: accuracy,
		Provider: provider, RecordedAt: at,
	}
	if _, err := m.s.St.AddLocationTrackPoint(p); err != nil {
		log.Printf("[轨迹] 写入采样点失败 %s: %v", s.track.ID, err)
		return
	}
	s.track.PointCount++
	s.track.EndLat, s.track.EndLng = lat, lng
	s.track.Status = store.TrackRecording
	if err := m.s.St.UpdateLocationTrack(s.track); err != nil {
		log.Printf("[轨迹] 更新轨迹失败 %s: %v", s.track.ID, err)
	}
	s.lastLat, s.lastLng, s.hasLast = lat, lng, true
	s.lastPoint = time.Now()
}

func (s *trackSession) finish() {
	// 结束前再采一次最新位置，避免最后一个点落在 5 秒 ticker 之外。
	s.sample()
	s.track.Status = store.TrackFinished
	s.track.EndedAt = time.Now()
	m := s.mgr
	if (s.track.StartName == "" || isCoordinateName(s.track.StartName)) && (s.track.StartLat != 0 || s.track.StartLng != 0) {
		s.track.StartName = m.reverseName(s.track.TenantID, s.track.StartLat, s.track.StartLng)
	}
	if (s.track.EndName == "" || isCoordinateName(s.track.EndName)) && (s.track.EndLat != 0 || s.track.EndLng != 0) {
		s.track.EndName = m.reverseName(s.track.TenantID, s.track.EndLat, s.track.EndLng)
	}
	s.track.Name = trackName(s.track)
	if err := m.s.St.UpdateLocationTrack(s.track); err != nil {
		log.Printf("[轨迹] 结束保存失败 %s: %v", s.track.ID, err)
	}
	log.Printf("[轨迹] 已结束 %s：%s，%d 点，%.0f 米", s.track.ID, s.track.Name, s.track.PointCount, s.track.DistanceM)
}

func (m *TrackManager) sendLocationStart(deviceID string) {
	if !m.s.H.IsOnline(deviceID) {
		return
	}
	if err := m.s.H.SendFrame(deviceID, map[string]any{"t": "cmd", "op": "location_start", "args": map[string]any{}}); err == nil {
		m.s.St.SetLocating(deviceID, true)
		// 轨迹开始/恢复/采样重触发都会拉起定位采集，同步全部定位页按钮。
		m.s.broadcastLocationShare("", deviceID)
	}
}

func trackName(t store.LocationTrack) string {
	start, end := strings.TrimSpace(t.StartName), strings.TrimSpace(t.EndName)
	switch {
	case start != "" && end != "" && start != end:
		return trimRunes(start+" → "+end, 90)
	case start != "":
		return trimRunes(start, 90)
	case end != "":
		return trimRunes(end, 90)
	default:
		return "轨迹 " + t.StartedAt.Local().Format("01-02 15:04")
	}
}

func trimRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func haversineM(lat1, lng1, lat2, lng2 float64) float64 {
	const R = 6371000.0
	rad := math.Pi / 180
	dLat := (lat2 - lat1) * rad
	dLng := (lng2 - lng1) * rad
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return R * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// trackHTTP 反地理编码出站，直连不走代理。
var trackHTTP = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{Proxy: nil},
}

var coordinateNameRe = regexp.MustCompile(`^-?\d+\.\d{4}, -?\d+\.\d{4}$`)

// isCoordinateName 报告轨迹名是否为逆地理失败时回退的坐标串。
func isCoordinateName(s string) bool { return coordinateNameRe.MatchString(strings.TrimSpace(s)) }

// mapReverseConfig 返回逆地理用的地图源与 Web 服务 Key。
// 地图显示用 Web端(JS API) Key、服务端逆地理用 Web 服务 Key，两者不通用：
// 此前共用一把 Key，用户按引导换成 JS API Key 后逆地理必然失败、轨迹名变坐标。
// Web 服务 Key 未填时回退旧 Key，兼容此前一直填 Web 服务 Key 的存量设置。
func (m *TrackManager) mapReverseConfig(tenantID string) (provider, key string) {
	provider, _ = m.s.St.GetSetting(tenantID, "map.provider")
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		// 网页端默认 OpenStreetMap；服务端未配置时保持一致，避免“网页能看、轨迹名却要 Key”。
		provider = "osm"
	}
	if provider == "amap" || provider == "baidu" {
		key, _ = m.s.St.GetSetting(tenantID, "map.key."+provider+".webservice")
		if strings.TrimSpace(key) == "" {
			key, _ = m.s.St.GetSetting(tenantID, "map.key."+provider)
		}
	}
	return provider, strings.TrimSpace(key)
}

// reverseName 用当前地图源做反向地理编码；失败时退回坐标并记原因，不阻塞轨迹结束。
func (m *TrackManager) reverseName(tenantID string, lat, lng float64) string {
	if lat == 0 && lng == 0 {
		return ""
	}
	provider, key := m.mapReverseConfig(tenantID)
	var name, fail string
	switch provider {
	case "amap":
		if key == "" {
			fail = "未填高德 Web 服务 Key"
			break
		}
		g := wgs84ToGcj02(lat, lng)
		u := "https://restapi.amap.com/v3/geocode/regeo?output=JSON&radius=500&extensions=base" +
			"&key=" + url.QueryEscape(key) + fmt.Sprintf("&location=%.6f,%.6f", g.lng, g.lat)
		var r struct {
			Status    string `json:"status"`
			Info      string `json:"info"`
			Infocode  string `json:"infocode"`
			Regeocode struct {
				Formatted string `json:"formatted_address"`
			} `json:"regeocode"`
		}
		if err := getTrackJSON(u, &r); err != nil {
			fail = err.Error()
		} else if r.Status != "1" {
			fail = fmt.Sprintf("status=%s info=%s infocode=%s", r.Status, r.Info, r.Infocode)
		} else {
			name = r.Regeocode.Formatted
		}
	case "baidu":
		if key == "" {
			fail = "未填百度 Web 服务 AK"
			break
		}
		u := "https://api.map.baidu.com/reverse_geocoding/v3/?output=json&coordtype=wgs84ll" +
			"&ak=" + url.QueryEscape(key) + fmt.Sprintf("&location=%.6f,%.6f", lat, lng)
		var r struct {
			Status  int    `json:"status"`
			Message string `json:"message"`
			Result  struct {
				Formatted string `json:"formatted_address"`
			} `json:"result"`
		}
		if err := getTrackJSON(u, &r); err != nil {
			fail = err.Error()
		} else if r.Status != 0 {
			fail = fmt.Sprintf("status=%d message=%s", r.Status, r.Message)
		} else {
			name = r.Result.Formatted
		}
	case "osm":
		u := "https://nominatim.openstreetmap.org/reverse?format=jsonv2&accept-language=zh-CN" +
			fmt.Sprintf("&lat=%.6f&lon=%.6f", lat, lng)
		var r struct {
			Display string `json:"display_name"`
		}
		if err := getTrackJSON(u, &r); err != nil {
			fail = err.Error()
		} else {
			name = r.Display
		}
	default:
		fail = "未知地图源 " + provider
	}
	name = strings.Join(strings.Fields(strings.TrimSpace(name)), " ")
	if name == "" {
		if fail == "" {
			fail = "返回空地址"
		}
		// 只记地图源与失败原因，不记 Key；JS API Key 填进 Web 服务栏时
		// 高德会回 INVALID_USER_KEY 之类 infocode，靠这行定位。
		log.Printf("[轨迹] 逆地理失败（%s）：%s，轨迹名回退坐标", provider, fail)
		name = fmt.Sprintf("%.4f, %.4f", lat, lng)
	}
	return trimRunes(name, 60)
}

// applyBackfilledNames 把回填的起终点地名写进轨迹；用户重命名过的 Name 不覆盖。
func applyBackfilledNames(t *store.LocationTrack, start, end string) bool {
	changed := false
	if start != "" && !isCoordinateName(start) && isCoordinateName(t.StartName) {
		t.StartName = start
		changed = true
	}
	if end != "" && !isCoordinateName(end) && isCoordinateName(t.EndName) {
		t.EndName = end
		changed = true
	}
	return changed
}

// backfillCoordinateNames 列表打开时把存量坐标名轨迹重新逆地理（填好
// Web 服务 Key 后旧轨迹自动变地名）。每轮最多 2 条、失败 10 分钟内不重试；
// 换 Key 后指纹变化立即重试。记录中的轨迹不回填，结束时 finish 会重试。
func (m *TrackManager) backfillCoordinateNames(tenantID string, list []store.LocationTrack) []store.LocationTrack {
	provider, key := m.mapReverseConfig(tenantID)
	if provider != "osm" && key == "" {
		return list
	}
	sum := sha256.Sum256([]byte(provider + "|" + key))
	fp := hex.EncodeToString(sum[:4])
	done := 0
	for i := range list {
		if done >= 2 {
			break
		}
		t := &list[i]
		if t.Status == store.TrackRecording || (!isCoordinateName(t.StartName) && !isCoordinateName(t.EndName)) {
			continue
		}
		attemptKey := t.ID + "|" + fp
		m.nameMu.Lock()
		if last, ok := m.nameRetry[attemptKey]; ok && time.Since(last) < 10*time.Minute {
			m.nameMu.Unlock()
			continue
		}
		if len(m.nameRetry) > 500 {
			for k, v := range m.nameRetry {
				if time.Since(v) >= 10*time.Minute {
					delete(m.nameRetry, k)
				}
			}
		}
		m.nameRetry[attemptKey] = time.Now()
		m.nameMu.Unlock()
		done++
		oldDerived := trackName(*t)
		start, end := "", ""
		if isCoordinateName(t.StartName) && (t.StartLat != 0 || t.StartLng != 0) {
			start = m.reverseName(tenantID, t.StartLat, t.StartLng)
		}
		if isCoordinateName(t.EndName) && (t.EndLat != 0 || t.EndLng != 0) {
			end = m.reverseName(tenantID, t.EndLat, t.EndLng)
		}
		if applyBackfilledNames(t, start, end) {
			if t.Name == oldDerived {
				t.Name = trackName(*t)
			}
			if err := m.s.St.UpdateLocationTrack(*t); err != nil {
				log.Printf("[轨迹] 回填地名保存失败 %s: %v", t.ID, err)
			}
		}
	}
	return list
}

func getTrackJSON(u string, out any) error {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "BBcast-Server/1.0")
	resp, err := trackHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---- WGS-84 -> GCJ-02（高德逆地理编码需要 GCJ-02；库里仍保留 WGS-84）----
const (
	gcjA  = 6378245.0
	gcjEE = 0.00669342162296594323
)

func outOfChina(lat, lng float64) bool {
	return lng < 72.004 || lng > 137.8347 || lat < 0.8293 || lat > 55.8271
}

func transformLat(x, y float64) float64 {
	r := -100 + 2*x + 3*y + 0.2*y*y + 0.1*x*y + 0.2*math.Sqrt(math.Abs(x))
	r += (20*math.Sin(6*x*math.Pi) + 20*math.Sin(2*x*math.Pi)) * 2 / 3
	r += (20*math.Sin(y*math.Pi) + 40*math.Sin(y/3*math.Pi)) * 2 / 3
	r += (160*math.Sin(y/12*math.Pi) + 320*math.Sin(y*math.Pi/30)) * 2 / 3
	return r
}

func transformLng(x, y float64) float64 {
	r := 300 + x + 2*y + 0.1*x*x + 0.1*x*y + 0.1*math.Sqrt(math.Abs(x))
	r += (20*math.Sin(6*x*math.Pi) + 20*math.Sin(2*x*math.Pi)) * 2 / 3
	r += (20*math.Sin(x*math.Pi) + 40*math.Sin(x/3*math.Pi)) * 2 / 3
	r += (150*math.Sin(x/12*math.Pi) + 300*math.Sin(x/30*math.Pi)) * 2 / 3
	return r
}

func wgs84ToGcj02(lat, lng float64) struct{ lat, lng float64 } {
	if outOfChina(lat, lng) {
		return struct{ lat, lng float64 }{lat, lng}
	}
	dLat := transformLat(lng-105, lat-35)
	dLng := transformLng(lng-105, lat-35)
	radLat := lat / 180 * math.Pi
	magic := math.Sin(radLat)
	magic = 1 - gcjEE*magic*magic
	sqrtMagic := math.Sqrt(magic)
	dLat = (dLat * 180) / ((gcjA * (1 - gcjEE)) / (magic * sqrtMagic) * math.Pi)
	dLng = (dLng * 180) / (gcjA / sqrtMagic * math.Cos(radLat) * math.Pi)
	return struct{ lat, lng float64 }{lat + dLat, lng + dLng}
}

func msOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// handleLocationTracks 返回当前设备最近的轨迹列表。
func (s *Server) handleLocationTracks(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	list := s.tracks().backfillCoordinateNames(sess.TenantID, s.St.LocationTracksByDevice(id, queryLimit(r, 50, 200)))
	items := make([]map[string]any, 0, len(list))
	for _, t := range list {
		items = append(items, map[string]any{
			"id": t.ID, "name": t.Name, "startName": t.StartName, "endName": t.EndName,
			"status": t.Status, "distanceM": t.DistanceM, "pointCount": t.PointCount,
			"startedAt": msOrZero(t.StartedAt), "endedAt": msOrZero(t.EndedAt),
			"startLat": t.StartLat, "startLng": t.StartLng, "endLat": t.EndLat, "endLng": t.EndLng,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tracks": items})
}

// handleLocationTrackStart 开始当前设备的轨迹记录（服务端后台采样）。
func (s *Server) handleLocationTrackStart(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if !s.H.IsOnline(id) {
		s.noteLocationMsg(sess.TenantID, id, "track_error", "device offline")
		s.broadcastLocationShare(sess.TenantID, id)
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	t, err := s.tracks().Start(sess.TenantID, id)
	if err != nil {
		s.noteLocationMsg(sess.TenantID, id, "track_error", err.Error())
		s.broadcastLocationShare(sess.TenantID, id)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	log.Printf("[轨迹] 开始 %s（设备 %s）", t.ID, id)
	s.noteLocationMsg(sess.TenantID, id, "track_started", "")
	s.broadcastLocationShare(sess.TenantID, id)
	writeJSON(w, http.StatusOK, map[string]any{"track": t})
}

// handleLocationTrackStop 结束当前设备轨迹；trackId 可选，不传则结束当前活动轨迹。
func (s *Server) handleLocationTrackStop(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	t, err := s.tracks().Stop(sess.TenantID, id, strings.TrimSpace(req.ID))
	if err != nil {
		s.noteLocationMsg(sess.TenantID, id, "track_error", err.Error())
		s.broadcastLocationShare(sess.TenantID, id)
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	// 停轨迹不等于停定位：广播里 locating 保持权威值，其他端同步轨迹按钮与消息。
	s.noteLocationMsg(sess.TenantID, id, "track_stopped", "")
	s.broadcastLocationShare(sess.TenantID, id)
	writeJSON(w, http.StatusOK, map[string]any{"track": t})
}

// handleLocationTrackPoints 返回指定轨迹的采样点，用于地图画线。
func (s *Server) handleLocationTrackPoints(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	t, ok := s.St.LocationTrackByID(id)
	if !ok || t.TenantID != sess.TenantID {
		writeErr(w, http.StatusNotFound, "track not found")
		return
	}
	// 轨迹详情只允许当前选中的设备查看，避免同租户其他设备读到这台设备的轨迹。
	if dev, ok := s.currentDeviceID(sess); !ok || t.DeviceID != dev {
		writeErr(w, http.StatusNotFound, "track not found")
		return
	}
	points := s.St.LocationTrackPoints(id, 0)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": t.ID, "name": t.Name, "status": t.Status, "distanceM": t.DistanceM,
		"startedAt": msOrZero(t.StartedAt), "endedAt": msOrZero(t.EndedAt),
		"points": points,
	})
}

func (s *Server) trackForRequest(w http.ResponseWriter, r *http.Request, sess *auth.Session) (store.LocationTrack, string, bool) {
	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	t, ok := s.St.LocationTrackByID(strings.TrimSpace(req.ID))
	if !ok || t.TenantID != sess.TenantID {
		writeErr(w, http.StatusNotFound, "track not found")
		return t, "", false
	}
	if dev, ok := s.currentDeviceID(sess); !ok || t.DeviceID != dev {
		writeErr(w, http.StatusNotFound, "track not found")
		return t, "", false
	}
	return t, strings.TrimSpace(req.Name), true
}

func (s *Server) handleLocationTrackDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	t, _, ok := s.trackForRequest(w, r, sess)
	if !ok {
		return
	}
	if t.Status == "RECORDING" {
		writeErr(w, http.StatusConflict, "轨迹记录中，请先结束再删除")
		return
	}
	if err := s.St.DeleteLocationTrack(t.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLocationTrackRename(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	t, name, ok := s.trackForRequest(w, r, sess)
	if !ok {
		return
	}
	if name == "" {
		writeErr(w, http.StatusUnprocessableEntity, "name required")
		return
	}
	t.Name = name
	if err := s.St.UpdateLocationTrack(t); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}
