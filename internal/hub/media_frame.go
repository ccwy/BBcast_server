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
