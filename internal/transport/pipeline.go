// Package transport 定义 BBcast 的独立传输管道框架。
//
// 每个传输通道（WebSocket 信令、WebSocket 二进制媒体、HTTP 文件传输、WebRTC 中继）
// 都实现 Pipeline 接口，注册到 Registry 中，可独立启用/禁用。
//
// 使用方式：
//
//	reg := transport.NewRegistry()
//	reg.Register(transport.NewSignalingPipeline(true))
//	reg.Register(transport.NewMediaPipeline(true))
//	reg.Register(transport.NewFilePipeline(true))
//	reg.Register(transport.NewWebRTCPipeline(true))
//	reg.Start()           // 启动所有已启用的管道
//	reg.Stop()            // 停止所有管道
//	reg.Disable("media")  // 运行时禁用某个管道
package transport

import (
	"log"
	"sync"
)

// Pipeline 是每个传输通道必须实现的接口。
type Pipeline interface {
	// Name 返回管道唯一标识，如 "signaling"、"media"、"file"、"webrtc"。
	Name() string
	// Enabled 返回该管道是否已启用。
	Enabled() bool
	// Start 启动管道；已禁用的管道直接返回 nil。
	Start() error
	// Stop 停止管道，释放资源。
	Stop() error
}

// Registry 管理所有已注册的传输管道。
type Registry struct {
	mu       sync.RWMutex
	pipelines map[string]Pipeline
	started   bool
}

// NewRegistry 创建空的管道注册器。
func NewRegistry() *Registry {
	return &Registry{pipelines: make(map[string]Pipeline)}
}

// Register 注册一个管道；同名管道会被覆盖。
func (r *Registry) Register(p Pipeline) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pipelines[p.Name()] = p
}

// Get 按名称获取管道。
func (r *Registry) Get(name string) (Pipeline, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.pipelines[name]
	return p, ok
}

// Enable 启用指定管道。
func (r *Registry) Enable(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.pipelines[name]
	if !ok {
		return false
	}
	if sp, ok := p.(*togglePipeline); ok {
		sp.enabled = true
		return true
	}
	return false
}

// Disable 禁用指定管道。
func (r *Registry) Disable(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.pipelines[name]
	if !ok {
		return false
	}
	if sp, ok := p.(*togglePipeline); ok {
		sp.enabled = false
		return true
	}
	return false
}

// All 返回所有已注册管道的列表。
func (r *Registry) All() []Pipeline {
	r.mu.RLock()
	defer r.mu.RUnlock()
	list := make([]Pipeline, 0, len(r.pipelines))
	for _, p := range r.pipelines {
		list = append(list, p)
	}
	return list
}

// Start 启动所有已启用的管道。
func (r *Registry) Start() error {
	r.mu.Lock()
	r.started = true
	pipes := make([]Pipeline, 0, len(r.pipelines))
	for _, p := range r.pipelines {
		pipes = append(pipes, p)
	}
	r.mu.Unlock()

	for _, p := range pipes {
		if !p.Enabled() {
			log.Printf("[传输] 管道 %s 已禁用，跳过启动", p.Name())
			continue
		}
		if err := p.Start(); err != nil {
			log.Printf("[传输] 管道 %s 启动失败: %v", p.Name(), err)
			return err
		}
		log.Printf("[传输] 管道 %s 已启动", p.Name())
	}
	return nil
}

// Stop 停止所有管道。
func (r *Registry) Stop() {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, p := range r.pipelines {
		if err := p.Stop(); err != nil {
			log.Printf("[传输] 管道 %s 停止失败: %v", p.Name(), err)
		}
	}
}

// togglePipeline 包装一个管道，附加可切换的 enabled 标志。
type togglePipeline struct {
	inner   Pipeline
	enabled bool
}

func (t *togglePipeline) Name() string    { return t.inner.Name() }
func (t *togglePipeline) Enabled() bool   { return t.enabled }
func (t *togglePipeline) Start() error    { return t.inner.Start() }
func (t *togglePipeline) Stop() error     { return t.inner.Stop() }

// Wrap 用可切换的 enabled 开关包装一个管道，使其可在运行时启用/禁用。
func Wrap(p Pipeline, enabled bool) Pipeline {
	return &togglePipeline{inner: p, enabled: enabled}
}
