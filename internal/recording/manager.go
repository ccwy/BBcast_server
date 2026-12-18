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
	// 服务端录音 PCM 上限 2GB：到限自动停并保存，不等用户手动 Stop 把磁盘写满。
	maxRecordingBytes = int64(2) << 30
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
	// capped 到达 2GB 上限后自动收尾；done 在收尾（补头+入库）完成后关闭，
	// item/err 为收尾结果，供随后用户点 Stop 时取回。
	capped bool
	done   chan struct{}
	item   media.Item
	err    error
}

// Manager 一台设备同一时间只允许一个服务端录音会话。
type cappedResult struct {
	tenantID string
	item     media.Item
	err      error
}

type Manager struct {
	media    *media.Store
	dir      string
	mu       sync.Mutex
	sessions map[string]*session
	// cappedResults 已自动停并保存、等用户 Stop 取回结果的录音（按设备一份）。
	cappedResults map[string]cappedResult
	// OnAutoStop 2GB 自动停收尾完成回调（锁外调用）：httpserver 据此
	// 停麦克风/广播/记终态，与手动停同一收尾路径。
	OnAutoStop func(tenantID, deviceID string, err error)
}

// New 只登记统一临时目录不预建：首次开始录音时懒创建。
func New(dir string, store *media.Store) (*Manager, error) {
	if store == nil {
		return nil, errors.New("recording: 缺少媒体库")
	}
	return &Manager{media: store, dir: dir, sessions: map[string]*session{}, cappedResults: map[string]cappedResult{}}, nil
}

// Bytes 当前服务端录音已接收音频字节（前端轮询算实时传输速度）；未在录音返回 false。
func (m *Manager) Bytes(deviceID string) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[deviceID]
	if !ok {
		return 0, false
	}
	return s.bytes, true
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
	delete(m.cappedResults, deviceID)
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(m.dir, 0o700)
	f, err := os.CreateTemp(m.dir, "rec-*.wav")
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	if _, err := f.Write(wavHeader(0, defaultSampleRate)); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	m.sessions[deviceID] = &session{
		tenantID: tenantID, deviceID: deviceID, name: name,
		path: f.Name(), file: f, started: time.Now(), done: make(chan struct{}),
	}
	log.Printf("[录音] 服务端录音开始 device=%s name=%q", deviceID, name)
	return nil
}

// WriteAudio 实现 agent.AudioSink。
func (m *Manager) WriteAudio(deviceID, tenantID string, pcm []byte, sr int) {
	m.Write(deviceID, tenantID, pcm, sr)
}

// Write 由设备音频帧回调调用；没有对应会话时直接忽略。
// 累计 PCM 到达 2GB 上限时截断本帧、自动停并在后台保存（不阻塞音频读循环）。
func (m *Manager) Write(deviceID, tenantID string, pcm []byte, sr int) {
	if len(pcm) == 0 {
		return
	}
	m.mu.Lock()
	s := m.sessions[deviceID]
	if s == nil || s.capped || (tenantID != "" && s.tenantID != tenantID) {
		m.mu.Unlock()
		return
	}
	if s.sampleRate == 0 && sr >= 8000 && sr <= 48000 {
		s.sampleRate = sr
	}
	remain := maxRecordingBytes - s.bytes
	capped := false
	if int64(len(pcm)) >= remain {
		pcm = pcm[:remain]
		capped = true
		s.capped = true
	}
	var err error
	if len(pcm) > 0 {
		_, err = s.file.Write(pcm)
		if err == nil {
			s.bytes += int64(len(pcm))
		}
	}
	m.mu.Unlock()
	if err != nil {
		log.Printf("[录音] 写入失败 device=%s: %v", deviceID, err)
	}
	if capped {
		log.Printf("[录音] 服务端录音到达上限 %d 字节，自动停止并保存 device=%s name=%q", maxRecordingBytes, deviceID, s.name)
		go m.finishCapped(deviceID, s)
	}
}

// finishCapped 自动停的收尾：补 WAV 头入库，结果留给用户 Stop 取回，设备随即恢复可录。
func (m *Manager) finishCapped(deviceID string, s *session) {
	item, err := m.saveSession(s)
	m.mu.Lock()
	if m.sessions[deviceID] == s {
		delete(m.sessions, deviceID)
	}
	s.item, s.err = item, err
	if m.cappedResults == nil {
		m.cappedResults = map[string]cappedResult{}
	}
	m.cappedResults[deviceID] = cappedResult{tenantID: s.tenantID, item: item, err: err}
	m.mu.Unlock()
	close(s.done)
	if m.OnAutoStop != nil {
		m.OnAutoStop(s.tenantID, deviceID, err)
	}
	if err != nil {
		log.Printf("[录音] 自动停止保存失败 device=%s: %v", deviceID, err)
	} else {
		log.Printf("[录音] 自动停止保存完成 device=%s name=%q size=%d", deviceID, item.Name, item.Size)
	}
}

// saveSession 补头并把临时 WAV 存入媒体库（上限 2GB+头）。
func (m *Manager) saveSession(s *session) (media.Item, error) {
	if err := finalizeWAV(s); err != nil {
		s.file.Close()
		os.Remove(s.path)
		return media.Item{}, err
	}
	f, err := os.Open(s.path)
	if err != nil {
		os.Remove(s.path)
		return media.Item{}, err
	}
	item, err := m.media.Save(s.deviceID, s.name, "audio", "recording-server", "wav", f, maxRecordingBytes+44)
	f.Close()
	os.Remove(s.path)
	return item, err
}

// Stop 结束会话，补 WAV 头并保存到媒体库。第二个返回值表示是否真的有会话。
// 已因 2GB 上限自动停的会话，Stop 取回自动保存的结果（只取一次）。
func (m *Manager) Stop(tenantID, deviceID string) (media.Item, bool, error) {
	m.mu.Lock()
	s := m.sessions[deviceID]
	if s == nil {
		res, ok := m.cappedResults[deviceID]
		if ok && (tenantID == "" || res.tenantID == tenantID) {
			delete(m.cappedResults, deviceID)
			m.mu.Unlock()
			return res.item, true, res.err
		}
		m.mu.Unlock()
		return media.Item{}, false, nil
	}
	if tenantID != "" && s.tenantID != tenantID {
		m.mu.Unlock()
		return media.Item{}, false, nil
	}
	if s.capped {
		done := s.done
		m.mu.Unlock()
		<-done
		m.mu.Lock()
		delete(m.cappedResults, deviceID)
		item, err := s.item, s.err
		m.mu.Unlock()
		return item, true, err
	}
	delete(m.sessions, deviceID)
	m.mu.Unlock()

	item, err := m.saveSession(s)
	if err != nil {
		return media.Item{}, true, err
	}
	log.Printf("[录音] 服务端录音完成 device=%s name=%q size=%d", deviceID, item.Name, item.Size)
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

// DefaultDir 返回录音临时目录（统一临时目录 <data>/tmp）；正式文件仍由媒体库写入 data/media。
func DefaultDir(dataDir string) string {
	return filepath.Join(dataDir, "tmp")
}
