package transport

import (
	"log"
)

// SignalingPipeline 管理 WebSocket JSON 控制/信令通道。
//
// 传输内容：设备状态上报、控制指令、心跳、WebRTC 信令、定位上报、推送状态。
// 编码方式：JSON 文本帧（WSS text frame）。
// 启用/禁用：禁用后设备与浏览器的控制信令都不再转发。
type SignalingPipeline struct {
	enabled bool
}

// NewSignalingPipeline 创建信令管道。
func NewSignalingPipeline(enabled bool) *SignalingPipeline {
	return &SignalingPipeline{enabled: enabled}
}

func (p *SignalingPipeline) Name() string    { return "signaling" }
func (p *SignalingPipeline) Enabled() bool   { return p.enabled }
func (p *SignalingPipeline) Start() error    { log.Printf("[传输] 信令管道已就绪（JSON 文本帧）"); return nil }
func (p *SignalingPipeline) Stop() error     { log.Printf("[传输] 信令管道已停止"); return nil }

// MediaPipeline 管理 WebSocket 二进制媒体帧通道。
//
// 传输内容：屏幕视频（H.264）、截屏 JPEG、实时音频（PCM16LE）、相机预览 JPEG。
// 编码方式：二进制帧（WSS binary frame），头部 [kind][flags][payload]。
// 启用/禁用：禁用后所有实时媒体帧都不再转发，控制信令不受影响。
type MediaPipeline struct {
	enabled bool
}

// NewMediaPipeline 创建媒体管道。
func NewMediaPipeline(enabled bool) *MediaPipeline {
	return &MediaPipeline{enabled: enabled}
}

func (p *MediaPipeline) Name() string    { return "media" }
func (p *MediaPipeline) Enabled() bool   { return p.enabled }
func (p *MediaPipeline) Start() error    { log.Printf("[传输] 媒体管道已就绪（WSS 二进制帧）"); return nil }
func (p *MediaPipeline) Stop() error     { log.Printf("[传输] 媒体管道已停止"); return nil }

// FilePipeline 管理 HTTP 二进制文件传输通道。
//
// 传输内容：浏览器→设备文件上传、设备→服务端媒体上传、服务端→浏览器文件下载。
// 编码方式：HTTP 二进制 body（Content-Type: application/octet-stream），元数据走 headers/query。
// 启用/禁用：禁用后文件上传/下载接口返回 503。
type FilePipeline struct {
	enabled bool
}

// NewFilePipeline 创建文件传输管道。
func NewFilePipeline(enabled bool) *FilePipeline {
	return &FilePipeline{enabled: enabled}
}

func (p *FilePipeline) Name() string    { return "file" }
func (p *FilePipeline) Enabled() bool   { return p.enabled }
func (p *FilePipeline) Start() error    { log.Printf("[传输] 文件管道已就绪（HTTP 二进制 body）"); return nil }
func (p *FilePipeline) Stop() error     { log.Printf("[传输] 文件管道已停止"); return nil }

// WebRTCPipeline 管理 WebRTC 中继通道。
//
// 传输内容：WebRTC SDP offer/answer、ICE candidate 交换。
// 编码方式：信令走 WSS JSON（复用信令管道），媒体走 P2P 直连（DTLS/SRTP 二进制）。
// 启用/禁用：禁用后 WebRTC 信令不再转发，浏览器回退到 WSS 中继媒体。
type WebRTCPipeline struct {
	enabled bool
}

// NewWebRTCPipeline 创建 WebRTC 管道。
func NewWebRTCPipeline(enabled bool) *WebRTCPipeline {
	return &WebRTCPipeline{enabled: enabled}
}

func (p *WebRTCPipeline) Name() string    { return "webrtc" }
func (p *WebRTCPipeline) Enabled() bool   { return p.enabled }
func (p *WebRTCPipeline) Start() error    { log.Printf("[传输] WebRTC 管道已就绪（P2P + WSS 信令）"); return nil }
func (p *WebRTCPipeline) Stop() error     { log.Printf("[传输] WebRTC 管道已停止"); return nil }
