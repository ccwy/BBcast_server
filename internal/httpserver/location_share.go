package httpserver

import "encoding/json"

// 多浏览器共享定位：执行端在后端（设备采集 + 服务端轨迹采样），前端只是
// 显示与发指令，开停以最新指令为准。A 开定位、B 打开定位页靠
// /api/locations 的权威 locating 跟随；但 B 关定位后设备不再上报定位帧，
// A 收不到任何帧、按钮会永远停在“关闭定位”。故 locating/轨迹变化时
// 广播 location_share 给该设备全部定位页，全部浏览器同步按钮状态；
// 前端 5 秒轮询再兜底校准（广播丢失/WS 断线重连后自愈）。

// locationShare 是发给定位页的共享状态帧。
type locationShare struct {
	Type     string `json:"type"`
	DeviceID string `json:"deviceId"`
	Locating bool   `json:"locating"`
	// TrackID 正在记录的轨迹 ID，空=未记录；变化时前端重拉轨迹列表，
	// 不等 5 秒轮询才同步轨迹按钮/列表。
	TrackID string `json:"trackId"`
	// MsgSeq/MsgKind/MsgReason 定位页共享消息：任一浏览器开/关定位、
	// 开/停轨迹（含失败）的消息统一推送全部定位页，前端按序号递增
	// 显示与发起端同一条；首次同步只建基线不误报历史消息。
	MsgSeq    uint64 `json:"msgSeq"`
	MsgKind   string `json:"msgKind"`
	MsgReason string `json:"msgReason"`
}

// locationShareSnapshot 组装当前权威状态（locating 内存态 + 轨迹落库态）。
func (s *Server) locationShareSnapshot(tenant, deviceID string) locationShare {
	sh := locationShare{Type: "location_share", DeviceID: deviceID, Locating: s.St.Locating(deviceID)}
	sh.MsgSeq, sh.MsgKind, sh.MsgReason = s.locationMsgSnapshot(tenant, deviceID)
	if t, ok := s.St.ActiveLocationTrackByDevice(deviceID); ok {
		sh.TrackID = t.ID
	}
	return sh
}

// broadcastLocationShare 把定位/轨迹权威状态发给该设备全部定位页。
// tenant 为空时按设备记录查（轨迹采样等无会话上下文的路径）。
func (s *Server) broadcastLocationShare(tenant, deviceID string) {
	if deviceID == "" || s.H == nil {
		return
	}
	if tenant == "" {
		d, ok := s.St.DeviceByID(deviceID)
		if !ok {
			return
		}
		tenant = d.TenantID
	}
	if b, err := json.Marshal(s.locationShareSnapshot(tenant, deviceID)); err == nil {
		s.H.FanoutLocation(tenant, deviceID, b)
	}
}
