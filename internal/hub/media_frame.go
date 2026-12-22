package hub

import "encoding/binary"

// 实时媒体二进制帧。控制/状态/信令仍然走 JSON 文本，只有媒体走二进制：
//
//	[0] kind
//	[1] flags（视频 bit0=关键帧）
//	[2..] payload
//
// 音频额外带 4 字节采样率（小端）：
//
//	[0]=3 [1]=flags [2:6]=sampleRate uint32 LE [6:] 载荷
//
// flags bit0=1 表示载荷是 AAC-LC 裸帧（麦克风监听/对讲编码传输），
// bit0=0 表示 PCM16LE（内录/录屏/服务端录音）。
//
// 屏幕视频、截屏沿用原有 [kind][flags][payload]，不改变已有视频链路。
const (
	MediaKindVideo      byte = 1 // H.264 Annex-B
	MediaKindScreenJPEG byte = 2 // 看屏模式 JPEG
	MediaKindAudio      byte = 3 // 音频，带采样率；flags 区分 PCM/AAC
	MediaKindCamera     byte = 4 // 相机预览 JPEG
	// MediaKindScreenRecord 服务端录屏实时帧（设备→服务端，不转发浏览器），
	// 24 字节头见 ScreenRecordFrame；解析走 ParseScreenRecordFrame，
	// ParseMediaFrame 明确拒绝，避免误入浏览器媒体分发。
	MediaKindScreenRecord byte = 5
)

// 服务端录屏帧 track 与 flags。
const (
	ScreenRecordTrackH264 byte = 1 // 视频 config AnnexB SPS/PPS、样本 AnnexB
	ScreenRecordTrackAAC  byte = 2 // 音频 config AudioSpecificConfig、样本 raw AAC
	ScreenRecordTrackJPEG byte = 3 // GIF 帧 JPEG（durationUs 为帧时长）

	ScreenRecordFlagKey    byte = 1 << 0 // 关键帧
	ScreenRecordFlagConfig byte = 1 << 1 // 编码配置（非样本）
)

// AudioFlagAAC 是音频帧 flags bit0：载荷为 AAC-LC 裸帧（单声道）。
const AudioFlagAAC byte = 1

const (
	mediaHeaderBytes      = 2
	mediaAudioHeaderBytes = 6
	// 单帧音频上限 256KB（44.1k 单声道约 3 秒），避免异常客户端用超大“音频帧”占用内存。
	maxAudioPayload = 256 << 10
	// 相机/截屏 JPEG 上限 8MB；视频仍受 WebSocket 16MB 读限制约束。
	maxImagePayload = 8 << 20
)

// MediaFrame 是解析后的媒体帧。Payload 直接指向原始缓冲区，不做拷贝。
type MediaFrame struct {
	Kind       byte
	Flags      byte
	SampleRate uint32
	Payload    []byte
}

// ParseMediaFrame 解析并校验媒体帧。失败时调用方必须直接丢弃，不能按其他类型猜测。
func ParseMediaFrame(raw []byte) (MediaFrame, bool) {
	if len(raw) < mediaHeaderBytes {
		return MediaFrame{}, false
	}
	f := MediaFrame{Kind: raw[0], Flags: raw[1]}
	switch f.Kind {
	case MediaKindVideo:
		if len(raw) <= mediaHeaderBytes {
			return MediaFrame{}, false
		}
		f.Payload = raw[mediaHeaderBytes:]
	case MediaKindScreenJPEG, MediaKindCamera:
		if len(raw) <= mediaHeaderBytes || len(raw)-mediaHeaderBytes > maxImagePayload {
			return MediaFrame{}, false
		}
		f.Payload = raw[mediaHeaderBytes:]
	case MediaKindAudio:
		if len(raw) < mediaAudioHeaderBytes {
			return MediaFrame{}, false
		}
		f.SampleRate = binary.LittleEndian.Uint32(raw[2:6])
		if f.SampleRate < 8000 || f.SampleRate > 48000 {
			return MediaFrame{}, false
		}
		payload := raw[mediaAudioHeaderBytes:]
		if len(payload) == 0 || len(payload) > maxAudioPayload {
			return MediaFrame{}, false
		}
		// PCM 必须是偶数字节；AAC 裸帧长度任意。未知 flags 直接拒绝，不猜测。
		if f.Flags&^AudioFlagAAC != 0 {
			return MediaFrame{}, false
		}
		if f.Flags&AudioFlagAAC == 0 && len(payload)%2 != 0 {
			return MediaFrame{}, false
		}
		f.Payload = payload
	default:
		return MediaFrame{}, false
	}
	return f, true
}

// ScreenRecordHeaderBytes 服务端录屏帧头长度（固定 24 字节）。
const ScreenRecordHeaderBytes = 24

// ScreenRecordFrame 服务端录屏实时帧（kind=5，24 字节头 + payload）：
//
//	[0]=5 [1]=track(1 H264,2 AAC,3 JPEG) [2]=flags(bit0 key,bit1 config)
//	[3]=channels [4:12]=ptsUs int64 LE [12:14]=width u16 LE [14:16]=height u16 LE
//	[16:20]=sampleRate u32 LE [20:24]=durationUs u32 LE [24:]=payload
//
// 视频 config 为 AnnexB SPS/PPS、样本 AnnexB；音频 config 为
// AudioSpecificConfig、样本 raw AAC；GIF 为 JPEG + durationUs。
// Payload 直接指向原始缓冲区，不做拷贝（缓冲方须自行复制）。
type ScreenRecordFrame struct {
	Track      byte
	Flags      byte
	Channels   byte
	PtsUs      int64
	Width      uint16
	Height     uint16
	SampleRate uint32
	DurationUs uint32
	Payload    []byte
}

func (f ScreenRecordFrame) Key() bool    { return f.Flags&ScreenRecordFlagKey != 0 }
func (f ScreenRecordFrame) Config() bool { return f.Flags&ScreenRecordFlagConfig != 0 }

// ParseScreenRecordFrame 解析并校验服务端录屏帧。只做协议层校验
// （头长/track/flags/非空 payload/pts 非负）；格式与会话的匹配
// （mp4 只收 H264/AAC、gif 只收 JPEG 等）由接收会话判定。
func ParseScreenRecordFrame(raw []byte) (ScreenRecordFrame, bool) {
	if len(raw) <= ScreenRecordHeaderBytes || raw[0] != MediaKindScreenRecord {
		return ScreenRecordFrame{}, false
	}
	f := ScreenRecordFrame{
		Track:      raw[1],
		Flags:      raw[2],
		Channels:   raw[3],
		PtsUs:      int64(binary.LittleEndian.Uint64(raw[4:12])),
		Width:      binary.LittleEndian.Uint16(raw[12:14]),
		Height:     binary.LittleEndian.Uint16(raw[14:16]),
		SampleRate: binary.LittleEndian.Uint32(raw[16:20]),
		DurationUs: binary.LittleEndian.Uint32(raw[20:24]),
		Payload:    raw[ScreenRecordHeaderBytes:],
	}
	if f.Track != ScreenRecordTrackH264 && f.Track != ScreenRecordTrackAAC &&
		f.Track != ScreenRecordTrackJPEG {
		return ScreenRecordFrame{}, false
	}
	if f.Flags&^(ScreenRecordFlagKey|ScreenRecordFlagConfig) != 0 {
		return ScreenRecordFrame{}, false
	}
	// JPEG 无编码配置概念；config 只属于 H264/AAC。
	if f.Config() && f.Track == ScreenRecordTrackJPEG {
		return ScreenRecordFrame{}, false
	}
	if f.PtsUs < 0 {
		return ScreenRecordFrame{}, false
	}
	return f, true
}

// BuildScreenRecordFrame 按 24 字节头构造服务端录屏帧（测试与工具用）。
func BuildScreenRecordFrame(f ScreenRecordFrame) []byte {
	out := make([]byte, ScreenRecordHeaderBytes+len(f.Payload))
	out[0] = MediaKindScreenRecord
	out[1] = f.Track
	out[2] = f.Flags
	out[3] = f.Channels
	binary.LittleEndian.PutUint64(out[4:12], uint64(f.PtsUs))
	binary.LittleEndian.PutUint16(out[12:14], f.Width)
	binary.LittleEndian.PutUint16(out[14:16], f.Height)
	binary.LittleEndian.PutUint32(out[16:20], f.SampleRate)
	binary.LittleEndian.PutUint32(out[20:24], f.DurationUs)
	copy(out[ScreenRecordHeaderBytes:], f.Payload)
	return out
}

// BuildAudioFrame 构造设备→浏览器或浏览器→设备的 PCM16 音频帧。
func BuildAudioFrame(sampleRate uint32, pcm []byte) []byte {
	out := make([]byte, mediaAudioHeaderBytes+len(pcm))
	out[0] = MediaKindAudio
	binary.LittleEndian.PutUint32(out[2:6], sampleRate)
	copy(out[mediaAudioHeaderBytes:], pcm)
	return out
}

// BuildCameraFrame 构造相机预览 JPEG 帧。
func BuildCameraFrame(jpeg []byte) []byte {
	out := make([]byte, mediaHeaderBytes+len(jpeg))
	out[0] = MediaKindCamera
	copy(out[mediaHeaderBytes:], jpeg)
	return out
}
