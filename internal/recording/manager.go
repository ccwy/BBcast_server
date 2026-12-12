// Package recording 把设备实时上报的 PCM16 音频写成 WAV，并登记到服务端媒体库。
// 与“设备端录音后上传”不同，这里的文件由服务端持续落盘，网页关闭也不会中断。
package recording

import (
	"encoding/binary"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"bbcast/server/internal/media"
)

const (
	defaultSampleRate = 44100
	channels          = 1
	bits              = 16
)

type session struct {
	tenantID string
	deviceID string
	name     string
	path     string
	file     *os.File
	bytes    int64
	// sampleRate 取第一帧上报的实际采样率（麦克风/投屏 44.1kHz，shell 内录 48kHz），
	// 写 WAV 头时用它，不能写死，否则时长/音调都会错。
	sampleRate int
	started    time.Time
}

// Manager 一台设备同一时间只允许一个服务端录音会话。
type Manager struct {
	media    *media.Store
	dir      string
	mu       sync.Mutex
	sessions map[string]*session
}

func New(dir string, store *media.Store) (*Manager, error) {
	if store == nil {
		return nil, errors.New("recording: 缺少媒体库")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Manager{media: store, dir: dir, sessions: map[string]*session{}}, nil
}

func (m *Manager) Active(deviceID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.sessions[deviceID]
	return ok
}

// Start 创建临时 WAV 文件。音频真正到达后再由 Write 追加，Stop 时补头并入库。
func (m *Manager) Start(tenantID, deviceID, name string) error {
	if deviceID == "" {
		return errors.New("缺少设备")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[deviceID]; ok {
		return errors.New("该设备已在服务端录音")
	}
	if name == "" {
		name = "录音-" + time.Now().Format("20060102-150405")
	}
	f, err := os.CreateTemp(m.dir, "rec-*.wav")
	if err != nil {
		return err
	}
	if _, err := f.Write(wavHeader(0, defaultSampleRate)); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	m.sessions[deviceID] = &session{
		tenantID: tenantID, deviceID: deviceID, name: name,
		path: f.Name(), file: f, started: time.Now(),
	}
	log.Printf("[录音] 服务端录音开始 device=%s name=%s", deviceID, name)
	return nil
}

// WriteAudio 实现 agent.AudioSink。
func (m *Manager) WriteAudio(deviceID, tenantID string, pcm []byte, sr int) {
	m.Write(deviceID, tenantID, pcm, sr)
}

// Write 由设备音频帧回调调用；没有对应会话时直接忽略。
func (m *Manager) Write(deviceID, tenantID string, pcm []byte, sr int) {
	if len(pcm) == 0 {
		return
	}
	m.mu.Lock()
	s := m.sessions[deviceID]
	if s == nil || (tenantID != "" && s.tenantID != tenantID) {
		m.mu.Unlock()
		return
	}
	if s.sampleRate == 0 && sr >= 8000 && sr <= 48000 {
		s.sampleRate = sr
	}
	_, err := s.file.Write(pcm)
	if err == nil {
		s.bytes += int64(len(pcm))
	}
	m.mu.Unlock()
	if err != nil {
		log.Printf("[录音] 写入失败 device=%s: %v", deviceID, err)
	}
}

// Stop 结束会话，补 WAV 头并保存到媒体库。第二个返回值表示是否真的有会话。
func (m *Manager) Stop(tenantID, deviceID string) (media.Item, bool, error) {
	m.mu.Lock()
	s := m.sessions[deviceID]
	if s == nil || (tenantID != "" && s.tenantID != tenantID) {
		m.mu.Unlock()
		return media.Item{}, false, nil
	}
	delete(m.sessions, deviceID)
	m.mu.Unlock()

	if err := finalizeWAV(s); err != nil {
		s.file.Close()
		os.Remove(s.path)
		return media.Item{}, true, err
	}
	f, err := os.Open(s.path)
	if err != nil {
		os.Remove(s.path)
		return media.Item{}, true, err
	}
	item, err := m.media.Save(s.name, "audio", "recording-server", "wav", f, 0)
	f.Close()
	os.Remove(s.path)
	if err != nil {
		return media.Item{}, true, err
	}
	log.Printf("[录音] 服务端录音完成 device=%s name=%s size=%d", deviceID, item.Name, item.Size)
	return item, true, nil
}

func finalizeWAV(s *session) error {
	if err := s.file.Sync(); err != nil {
		return err
	}
	if _, err := s.file.Seek(0, 0); err != nil {
		return err
	}
	sr := s.sampleRate
	if sr == 0 {
		sr = defaultSampleRate
	}
	if _, err := s.file.Write(wavHeader(uint32(s.bytes), sr)); err != nil {
		return err
	}
	return s.file.Close()
}

func wavHeader(dataLen uint32, sampleRate int) []byte {
	const headerLen = 44
	b := make([]byte, headerLen)
	copy(b[0:4], "RIFF")
	binary.LittleEndian.PutUint32(b[4:8], uint32(headerLen-8)+dataLen)
	copy(b[8:12], "WAVE")
	copy(b[12:16], "fmt ")
	binary.LittleEndian.PutUint32(b[16:20], 16)
	binary.LittleEndian.PutUint16(b[20:22], 1)
	binary.LittleEndian.PutUint16(b[22:24], channels)
	binary.LittleEndian.PutUint32(b[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(b[28:32], uint32(sampleRate*channels*bits/8))
	binary.LittleEndian.PutUint16(b[32:34], channels*bits/8)
	binary.LittleEndian.PutUint16(b[34:36], bits)
	copy(b[36:40], "data")
	binary.LittleEndian.PutUint32(b[40:44], dataLen)
	return b
}

// DefaultDir 返回录音临时目录；正式文件仍由媒体库写入 data/media。
func DefaultDir(dataDir string) string {
	return filepath.Join(dataDir, "recordings-tmp")
}
