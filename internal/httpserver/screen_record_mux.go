package httpserver

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"io"
	"sort"

	"bbcast/server/internal/hub"
)

// 服务端录屏（mode=server）会话：客户端实时帧 kind=5 在内存缓冲样本，
// 停止后纯 Go 封装 MP4（H264+AAC）或 GIF（JPEG 解码编码），落媒体库
// screen-recordings 持久化后释放。进行中不写盘；任何协议/封装失败
// 明确报错并清会话，不产出半成品、不静默降级。

type srSample struct {
	ptsUs      int64
	durationUs uint32
	key        bool
	data       []byte
}

type screenRecSession struct {
	format string // mp4 | gif
	sound  bool

	videoCfg   []byte // AnnexB SPS/PPS
	audioCfg   []byte // AudioSpecificConfig
	width      int
	height     int
	sampleRate uint32
	channels   int

	video []srSample
	audio []srSample
	jpeg  []srSample

	// received 累计已接收帧字节（24 字节帧头 + payload），
	// 前端录屏页实时流量/速度显示（同录音页 serverReceived 口径）；
	// fail 释放样本后仍保留累计，不回退。
	received int64

	// err 首个接收错误（粘性）：置位后立即释放已缓冲样本，后续帧只丢弃，
	// stop 时以此明确报错清会话。
	err error
}

func newScreenRecSession(format string, sound bool) *screenRecSession {
	return &screenRecSession{format: format, sound: sound}
}

// fail 记录首个错误并释放缓冲（错误会话不再占内存等 stop）。
func (s *screenRecSession) fail(err error) error {
	if s.err == nil {
		s.err = err
		s.video, s.audio, s.jpeg = nil, nil, nil
		s.videoCfg, s.audioCfg = nil, nil
	}
	return s.err
}

// addFrame 收一帧（调用方已确认 active mode=server 且 tenant/device 对应）。
// 接管 f.Payload 所有权，调用方不得再复用/修改该切片。
func (s *screenRecSession) addFrame(f hub.ScreenRecordFrame) error {
	if s.err != nil {
		return s.err
	}
	switch s.format {
	case "mp4":
		if f.Track == hub.ScreenRecordTrackJPEG {
			return s.fail(errors.New("服务端录屏 MP4 收到 JPEG 帧，协议不匹配"))
		}
	case "gif":
		if f.Track != hub.ScreenRecordTrackJPEG {
			return s.fail(errors.New("服务端录屏 GIF 收到非 JPEG 帧，协议不匹配"))
		}
	default:
		return s.fail(fmt.Errorf("服务端录屏格式无效: %s", s.format))
	}
	data := f.Payload
	s.received += int64(len(data)) + 24 // kind=5 帧头 24 字节
	switch f.Track {
	case hub.ScreenRecordTrackH264:
		if f.Width > 0 && f.Height > 0 {
			if s.width == 0 {
				s.width, s.height = int(f.Width), int(f.Height)
			} else if s.width != int(f.Width) || s.height != int(f.Height) {
				return s.fail(fmt.Errorf("服务端录屏视频尺寸中途变化 %dx%d -> %dx%d，无法封装",
					s.width, s.height, f.Width, f.Height))
			}
		}
		if f.Config() {
			if len(s.video) > 0 && !bytes.Equal(s.videoCfg, data) {
				return s.fail(errors.New("服务端录屏视频配置中途变化，无法封装"))
			}
			s.videoCfg = data
			return nil
		}
		if err := checkPts(s.video, f.PtsUs); err != nil {
			return s.fail(err)
		}
		s.video = append(s.video, srSample{ptsUs: f.PtsUs, durationUs: f.DurationUs, key: f.Key(), data: data})
	case hub.ScreenRecordTrackAAC:
		if !s.sound {
			return s.fail(errors.New("服务端录屏未开启声音却收到音频帧，协议不匹配"))
		}
		if f.SampleRate > 0 {
			if s.sampleRate == 0 {
				s.sampleRate = f.SampleRate
			} else if s.sampleRate != f.SampleRate {
				return s.fail(fmt.Errorf("服务端录屏音频采样率中途变化 %d -> %d，无法封装",
					s.sampleRate, f.SampleRate))
			}
		}
		if f.Channels > 0 {
			if s.channels == 0 {
				s.channels = int(f.Channels)
			} else if s.channels != int(f.Channels) {
				return s.fail(fmt.Errorf("服务端录屏音频声道中途变化 %d -> %d，无法封装",
					s.channels, f.Channels))
			}
		}
		if f.Config() {
			if len(s.audio) > 0 && !bytes.Equal(s.audioCfg, data) {
				return s.fail(errors.New("服务端录屏音频配置中途变化，无法封装"))
			}
			s.audioCfg = data
			return nil
		}
		if err := checkPts(s.audio, f.PtsUs); err != nil {
			return s.fail(err)
		}
		s.audio = append(s.audio, srSample{ptsUs: f.PtsUs, durationUs: f.DurationUs, data: data})
	case hub.ScreenRecordTrackJPEG:
		if err := checkPts(s.jpeg, f.PtsUs); err != nil {
			return s.fail(err)
		}
		s.jpeg = append(s.jpeg, srSample{ptsUs: f.PtsUs, durationUs: f.DurationUs, data: data})
	}
	return nil
}

// checkPts 样本 pts 须非递减（解码序=呈现序；Android 屏幕编码无 B 帧）。
// 倒退直接报错，不靠 ctts 猜测重排。
func checkPts(samples []srSample, ptsUs int64) error {
	if n := len(samples); n > 0 && ptsUs < samples[n-1].ptsUs {
		return fmt.Errorf("服务端录屏样本时间戳倒退 %d -> %d，无法封装", samples[n-1].ptsUs, ptsUs)
	}
	return nil
}

// finish 封装成品并返回可流式落盘的 reader 与 kind/ext。
// 调用后会话缓冲视为已消费（调用方随即删除会话释放内存）。
func (s *screenRecSession) finish() (io.Reader, string, string, error) {
	if s.err != nil {
		return nil, "", "", s.err
	}
	switch s.format {
	case "mp4":
		r, err := s.muxMP4()
		return r, "video", "mp4", err
	case "gif":
		b, err := s.encodeGIF()
		if err != nil {
			return nil, "", "", err
		}
		return bytes.NewReader(b), "photo", "gif", nil
	default:
		return nil, "", "", fmt.Errorf("服务端录屏格式无效: %s", s.format)
	}
}

// ---- AnnexB ----

// splitAnnexB 切 AnnexB NAL 单元（去掉起始码，保留 NAL 头与载荷）。
func splitAnnexB(b []byte) [][]byte {
	var starts []int // 每个起始码后的 NAL 起点
	var ends []int   // 每个起始码的起点
	for i := 0; i+2 < len(b); {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			ends = append(ends, i)
			starts = append(starts, i+3)
			i += 3
			continue
		}
		if i+3 < len(b) && b[i] == 0 && b[i+1] == 0 && b[i+2] == 0 && b[i+3] == 1 {
			ends = append(ends, i)
			starts = append(starts, i+4)
			i += 4
			continue
		}
		i++
	}
	var nals [][]byte
	for idx, st := range starts {
		en := len(b)
		if idx+1 < len(ends) {
			en = ends[idx+1]
		}
		// 去掉 NAL 尾部零字节填充（trailing_zero_8bits），但至少留 NAL 头。
		for en > st+1 && b[en-1] == 0 {
			en--
		}
		if en > st {
			nals = append(nals, b[st:en])
		}
	}
	return nals
}

func nalType(nal []byte) byte {
	if len(nal) == 0 {
		return 0
	}
	return nal[0] & 0x1f
}

// avcConfig 从视频 config AnnexB 提取 SPS/PPS 并组 avcC。
func avcConfig(cfg []byte) (avcC []byte, err error) {
	var sps, pps []byte
	for _, nal := range splitAnnexB(cfg) {
		switch nalType(nal) {
		case 7:
			if sps == nil {
				sps = nal
			}
		case 8:
			if pps == nil {
				pps = nal
			}
		}
	}
	if len(sps) < 4 || len(pps) == 0 {
		return nil, errors.New("服务端录屏视频配置缺少 SPS/PPS，无法封装 MP4")
	}
	avcC = []byte{1, sps[1], sps[2], sps[3], 0xff, 0xe1,
		byte(len(sps) >> 8), byte(len(sps))}
	avcC = append(avcC, sps...)
	avcC = append(avcC, 1, byte(len(pps)>>8), byte(len(pps)))
	avcC = append(avcC, pps...)
	return avcC, nil
}

// annexBToAVCC 样本转 AVCC（4 字节长度前缀）：去 AUD/SPS/PPS（已在 avcC），
// 其余 NAL（含 SEI/IDR/非 IDR）原样保留。转空报错。
func annexBToAVCC(sample []byte) ([]byte, error) {
	var out []byte
	for _, nal := range splitAnnexB(sample) {
		switch nalType(nal) {
		case 7, 8, 9: // SPS/PPS 已在 avcC、AUD 无意义，不进样本；SEI 保留
			continue
		}
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(nal)))
		out = append(out, lb[:]...)
		out = append(out, nal...)
	}
	if len(out) == 0 {
		return nil, errors.New("服务端录屏视频样本无有效 NAL，无法封装 MP4")
	}
	return out, nil
}

// ---- AudioSpecificConfig ----

var aacSampleRates = []uint32{96000, 88200, 64000, 48000, 44100, 32000,
	24000, 22050, 16000, 12000, 11025, 8000, 7350}

type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) read(n int) (uint32, bool) {
	var v uint32
	for i := 0; i < n; i++ {
		byteIdx := r.pos / 8
		if byteIdx >= len(r.b) {
			return 0, false
		}
		bit := (r.b[byteIdx] >> (7 - uint(r.pos%8))) & 1
		v = v<<1 | uint32(bit)
		r.pos++
	}
	return v, true
}

// parseASC 解析 AudioSpecificConfig 的采样率与声道（channelConfig=0 时声道为 0，
// 由帧头 channels 补）。对象类型只接受 AAC 家族常见值，其余明确报错。
func parseASC(asc []byte) (sampleRate uint32, channels int, err error) {
	r := &bitReader{b: asc}
	obj, ok := r.read(5)
	if !ok {
		return 0, 0, errors.New("服务端录屏音频配置过短，无法封装 MP4")
	}
	if obj == 31 {
		ext, ok := r.read(6)
		if !ok {
			return 0, 0, errors.New("服务端录屏音频配置过短，无法封装 MP4")
		}
		obj = 32 + ext
	}
	// 1=AAC Main 2=AAC LC 3=SSR 4=LTP 5=SBR(HE-AAC) 29=PS；其余不是可直接封装的 AAC。
	switch obj {
	case 1, 2, 3, 4, 5, 29:
	default:
		return 0, 0, fmt.Errorf("服务端录屏音频对象类型 %d 不是 AAC，无法封装 MP4", obj)
	}
	idx, ok := r.read(4)
	if !ok {
		return 0, 0, errors.New("服务端录屏音频配置过短，无法封装 MP4")
	}
	if idx == 15 {
		v, ok := r.read(24)
		if !ok || v == 0 {
			return 0, 0, errors.New("服务端录屏音频配置采样率无效，无法封装 MP4")
		}
		sampleRate = v
	} else if int(idx) < len(aacSampleRates) {
		sampleRate = aacSampleRates[idx]
	} else {
		return 0, 0, errors.New("服务端录屏音频配置采样率索引无效，无法封装 MP4")
	}
	ch, ok := r.read(4)
	if !ok {
		return 0, 0, errors.New("服务端录屏音频配置过短，无法封装 MP4")
	}
	if ch > 7 {
		return 0, 0, fmt.Errorf("服务端录屏音频声道配置 %d 无效，无法封装 MP4", ch)
	}
	channels = int(ch)
	if channels == 7 {
		channels = 8 // 7.1
	}
	return sampleRate, channels, nil
}

// ---- MP4 封装（ftyp/moov/mdat，moov 在前可直接播放/拖动） ----

func mp4Box(typ string, payload ...[]byte) []byte {
	size := 8
	for _, p := range payload {
		size += len(p)
	}
	out := make([]byte, 0, size)
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(size))
	copy(hdr[4:8], typ)
	out = append(out, hdr[:]...)
	for _, p := range payload {
		out = append(out, p...)
	}
	return out
}

func fullBox(typ string, version byte, flags uint32, payload ...[]byte) []byte {
	head := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return mp4Box(typ, append([][]byte{head}, payload...)...)
}

func u16be(v uint16) []byte { b := make([]byte, 2); binary.BigEndian.PutUint16(b, v); return b }
func u32be(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
func u64be(v uint64) []byte { b := make([]byte, 8); binary.BigEndian.PutUint64(b, v); return b }

var mp4Matrix = []byte{
	0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
	0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0,
	0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0,
}

// sampleDurations 由 pts 差算每样本时长（track timescale 单位），
// 末样本用 durationUs（无则沿用上一间隔/默认值）。
func sampleDurations(samples []srSample, timescale uint32, defaultUs int64) []uint32 {
	durs := make([]uint32, len(samples))
	conv := func(us int64) uint32 {
		if us <= 0 {
			return 1
		}
		v := (us*int64(timescale) + 500000) / 1000000
		if v < 1 {
			v = 1
		}
		if v > 0xffffffff {
			v = 0xffffffff
		}
		return uint32(v)
	}
	for i := range samples {
		switch {
		case i+1 < len(samples):
			durs[i] = conv(samples[i+1].ptsUs - samples[i].ptsUs)
		case samples[i].durationUs > 0:
			durs[i] = conv(int64(samples[i].durationUs))
		case i > 0:
			durs[i] = durs[i-1]
		default:
			durs[i] = conv(defaultUs)
		}
	}
	return durs
}

// stts 压缩连续相同 duration。
func sttsBox(durs []uint32) []byte {
	type run struct{ count, delta uint32 }
	var runs []run
	for _, d := range durs {
		if n := len(runs); n > 0 && runs[n-1].delta == d {
			runs[n-1].count++
		} else {
			runs = append(runs, run{1, d})
		}
	}
	payload := u32be(uint32(len(runs)))
	for _, r := range runs {
		payload = append(payload, u32be(r.count)...)
		payload = append(payload, u32be(r.delta)...)
	}
	return fullBox("stts", 0, 0, payload)
}

type mp4Track struct {
	id         uint32
	timescale  uint32
	samples    [][]byte // 已转换样本（AVCC / raw AAC）
	durs       []uint32
	keys       []bool // 视频关键帧标记；音频 nil
	offsetUs   int64  // 相对全局起点的起始偏移（edts 空编辑延迟）
	width      int
	height     int
	isAudio    bool
	sampleRate uint32
	channels   int
	avcC       []byte
	asc        []byte
}

func (t *mp4Track) durationUnits() uint64 {
	var sum uint64
	for _, d := range t.durs {
		sum += uint64(d)
	}
	return sum
}

// endUs 轨道结束时刻（相对全局起点，微秒）。
func (t *mp4Track) endUs() int64 {
	return t.offsetUs + int64(t.durationUnits()*1000000/uint64(t.timescale))
}

func (t *mp4Track) chunkBytes() int64 {
	var n int64
	for _, s := range t.samples {
		n += int64(len(s))
	}
	return n
}

// buildTrak 组 trak；chunkOffset 为本轨单 chunk 在文件中的绝对偏移（co64）。
func (t *mp4Track) buildTrak(chunkOffset uint64, movieTimescale uint32) []byte {
	durMovie := uint32((t.endUs()*int64(movieTimescale) + 500000) / 1000000)

	// tkhd
	tkhdPayload := u32be(0) // creation
	tkhdPayload = append(tkhdPayload, u32be(0)...)
	tkhdPayload = append(tkhdPayload, u32be(t.id)...)
	tkhdPayload = append(tkhdPayload, u32be(0)...)
	tkhdPayload = append(tkhdPayload, u32be(durMovie)...)
	tkhdPayload = append(tkhdPayload, make([]byte, 8)...) // reserved
	tkhdPayload = append(tkhdPayload, u16be(0)...)        // layer
	altGroup := uint16(0)
	volume := uint16(0)
	if t.isAudio {
		altGroup = 1
		volume = 0x0100
	}
	tkhdPayload = append(tkhdPayload, u16be(altGroup)...)
	tkhdPayload = append(tkhdPayload, u16be(volume)...)
	tkhdPayload = append(tkhdPayload, u16be(0)...) // reserved
	tkhdPayload = append(tkhdPayload, mp4Matrix...)
	tkhdPayload = append(tkhdPayload, u32be(uint32(t.width)<<16)...)
	tkhdPayload = append(tkhdPayload, u32be(uint32(t.height)<<16)...)
	tkhd := fullBox("tkhd", 0, 7, tkhdPayload)

	parts := [][]byte{tkhd}
	// edts/elst：起始偏移用空编辑（media_time=-1）延迟本轨，保 A/V 同步。
	if t.offsetUs > 0 {
		segMovie := uint32((t.offsetUs*int64(movieTimescale) + 500000) / 1000000)
		if segMovie == 0 {
			segMovie = 1
		}
		trackMovie := durMovie
		if trackMovie > segMovie {
			trackMovie -= segMovie
		}
		elstPayload := u32be(2)
		elstPayload = append(elstPayload, u32be(segMovie)...)
		elstPayload = append(elstPayload, u32be(0xffffffff)...) // media_time=-1
		elstPayload = append(elstPayload, u16be(0)...)          // rate integer（空编辑为 0）
		elstPayload = append(elstPayload, u16be(0)...)
		elstPayload = append(elstPayload, u32be(trackMovie)...)
		elstPayload = append(elstPayload, u32be(0)...) // media_time=0
		elstPayload = append(elstPayload, u16be(1)...) // rate 1.0
		elstPayload = append(elstPayload, u16be(0)...)
		parts = append(parts, mp4Box("edts", fullBox("elst", 0, 0, elstPayload)))
	}

	// mdhd（language und=0x55c4）
	mdhdPayload := u32be(0)
	mdhdPayload = append(mdhdPayload, u32be(0)...)
	mdhdPayload = append(mdhdPayload, u32be(t.timescale)...)
	mdhdPayload = append(mdhdPayload, u32be(uint32(t.durationUnits()))...)
	mdhdPayload = append(mdhdPayload, u16be(0x55c4)...)
	mdhdPayload = append(mdhdPayload, u16be(0)...)
	mdhd := fullBox("mdhd", 0, 0, mdhdPayload)

	handler := "vide"
	hdlrName := "VideoHandler\x00"
	if t.isAudio {
		handler = "soun"
		hdlrName = "SoundHandler\x00"
	}
	hdlrPayload := u32be(0)
	hdlrPayload = append(hdlrPayload, []byte(handler)...)
	hdlrPayload = append(hdlrPayload, make([]byte, 12)...)
	hdlrPayload = append(hdlrPayload, []byte(hdlrName)...)
	hdlr := fullBox("hdlr", 0, 0, hdlrPayload)

	var mediaHeader []byte
	if t.isAudio {
		smhdPayload := u16be(0) // balance
		smhdPayload = append(smhdPayload, u16be(0)...)
		mediaHeader = fullBox("smhd", 0, 0, smhdPayload)
	} else {
		vmhdPayload := u16be(0) // graphicsmode
		vmhdPayload = append(vmhdPayload, u16be(0)...)
		vmhdPayload = append(vmhdPayload, u16be(0)...)
		vmhdPayload = append(vmhdPayload, u16be(0)...)
		mediaHeader = fullBox("vmhd", 0, 1, vmhdPayload)
	}
	dinf := mp4Box("dinf", fullBox("dref", 0, 0,
		append(u32be(1), fullBox("url ", 0, 1)...)))

	// stsd
	var entry []byte
	if t.isAudio {
		entry = make([]byte, 6)
		entry = append(entry, u16be(1)...) // data reference index
		entry = append(entry, make([]byte, 8)...)
		entry = append(entry, u16be(uint16(t.channels))...)
		entry = append(entry, u16be(16)...) // sample size
		entry = append(entry, u16be(0)...)
		entry = append(entry, u16be(0)...)
		entry = append(entry, u32be(t.sampleRate<<16)...)
		entry = append(entry, mp4Box("esds", esdsPayload(t))...)
		entry = mp4Box("mp4a", entry)
	} else {
		entry = make([]byte, 6)
		entry = append(entry, u16be(1)...)
		entry = append(entry, u16be(0)...) // version
		entry = append(entry, u16be(0)...) // revision
		entry = append(entry, u32be(0)...) // vendor
		entry = append(entry, u32be(0)...) // temporal quality
		entry = append(entry, u32be(0)...) // spatial quality
		entry = append(entry, u16be(uint16(t.width))...)
		entry = append(entry, u16be(uint16(t.height))...)
		entry = append(entry, u32be(0x00480000)...) // horizresolution 72dpi
		entry = append(entry, u32be(0x00480000)...)
		entry = append(entry, u32be(0)...)         // reserved
		entry = append(entry, u16be(1)...)         // frame count
		entry = append(entry, make([]byte, 32)...) // compressorname
		entry = append(entry, u16be(0x0018)...)    // depth
		entry = append(entry, u16be(0xffff)...)    // pre_defined -1
		entry = append(entry, mp4Box("avcC", t.avcC)...)
		entry = mp4Box("avc1", entry)
	}
	stsd := fullBox("stsd", 0, 0, append(u32be(1), entry...))

	stblParts := [][]byte{stsd, sttsBox(t.durs)}
	// stss：全部样本皆关键帧时可省略；有非关键帧才写。
	if t.keys != nil {
		var keyIdx []uint32
		allKey := true
		for i, k := range t.keys {
			if k {
				keyIdx = append(keyIdx, uint32(i+1))
			} else {
				allKey = false
			}
		}
		if !allKey {
			payload := u32be(uint32(len(keyIdx)))
			for _, idx := range keyIdx {
				payload = append(payload, u32be(idx)...)
			}
			stblParts = append(stblParts, fullBox("stss", 0, 0, payload))
		}
	}
	// stsc：单 chunk 装全部样本。
	stscPayload := u32be(1)
	stscPayload = append(stscPayload, u32be(1)...)
	stscPayload = append(stscPayload, u32be(uint32(len(t.samples)))...)
	stscPayload = append(stscPayload, u32be(1)...)
	stblParts = append(stblParts, fullBox("stsc", 0, 0, stscPayload))
	// stsz
	stszPayload := u32be(0)
	stszPayload = append(stszPayload, u32be(uint32(len(t.samples)))...)
	for _, s := range t.samples {
		stszPayload = append(stszPayload, u32be(uint32(len(s)))...)
	}
	stblParts = append(stblParts, fullBox("stsz", 0, 0, stszPayload))
	// co64：长录屏文件可超 4GB，统一 64 位偏移。
	stblParts = append(stblParts, fullBox("co64", 0, 0,
		append(u32be(1), u64be(chunkOffset)...)))

	minf := mp4Box("minf", mediaHeader, dinf, mp4Box("stbl", stblParts...))
	mdia := mp4Box("mdia", mdhd, hdlr, minf)
	parts = append(parts, mdia)
	return mp4Box("trak", parts...)
}

// esdsPayload 组 esds 内容（version/flags + ES_Descriptor）。
func esdsPayload(t *mp4Track) []byte {
	desc := func(tag byte, body []byte) []byte {
		out := []byte{tag}
		// descriptor 长度 7-bit 变长编码
		n := len(body)
		var enc []byte
		for {
			enc = append([]byte{byte(n & 0x7f)}, enc...)
			n >>= 7
			if n == 0 {
				break
			}
		}
		for i := 0; i < len(enc)-1; i++ {
			enc[i] |= 0x80
		}
		out = append(out, enc...)
		out = append(out, body...)
		return out
	}
	var total int64
	for _, s := range t.samples {
		total += int64(len(s))
	}
	var bitrate uint32
	if dur := t.durationUnits(); dur > 0 {
		bitrate = uint32(uint64(total) * 8 * uint64(t.timescale) / dur)
	}
	decCfg := []byte{0x40, 0x15, 0, 0, 0} // objectType AAC, streamType audio, bufferSizeDB
	decCfg = append(decCfg, u32be(bitrate)...)
	decCfg = append(decCfg, u32be(bitrate)...)
	decCfg = append(decCfg, desc(0x05, t.asc)...)
	esBody := u16be(uint16(t.id))
	esBody = append(esBody, 0) // flags
	esBody = append(esBody, desc(0x04, decCfg)...)
	esBody = append(esBody, desc(0x06, []byte{0x02})...)
	out := []byte{0, 0, 0, 0} // version/flags
	out = append(out, desc(0x03, esBody)...)
	return out
}

// muxMP4 校验会话并组 MP4 reader（ftyp+moov+mdat，样本流式拼接不整文件复制）。
func (s *screenRecSession) muxMP4() (io.Reader, error) {
	if len(s.videoCfg) == 0 {
		return nil, errors.New("服务端录屏未收到视频配置，无法封装 MP4")
	}
	if len(s.video) == 0 {
		return nil, errors.New("服务端录屏未收到视频样本，无法封装 MP4")
	}
	if s.width <= 0 || s.height <= 0 {
		return nil, errors.New("服务端录屏视频尺寸未知，无法封装 MP4")
	}
	if !s.video[0].key {
		return nil, errors.New("服务端录屏首个视频样本不是关键帧，无法封装 MP4")
	}
	avcC, err := avcConfig(s.videoCfg)
	if err != nil {
		return nil, err
	}
	videoSamples := make([][]byte, len(s.video))
	keys := make([]bool, len(s.video))
	for i, smp := range s.video {
		conv, err := annexBToAVCC(smp.data)
		if err != nil {
			return nil, err
		}
		videoSamples[i] = conv
		keys[i] = smp.key
	}
	basePts := s.video[0].ptsUs
	var audioTrack *mp4Track
	if s.sound {
		if len(s.audioCfg) == 0 {
			return nil, errors.New("服务端录屏开启声音但未收到音频配置，无法封装 MP4")
		}
		if len(s.audio) == 0 {
			return nil, errors.New("服务端录屏开启声音但未收到音频样本，无法封装 MP4")
		}
		rate, channels, err := parseASC(s.audioCfg)
		if err != nil {
			return nil, err
		}
		if s.sampleRate != 0 && s.sampleRate != rate {
			return nil, fmt.Errorf("服务端录屏音频采样率帧头 %d 与配置 %d 不一致，无法封装 MP4",
				s.sampleRate, rate)
		}
		if channels == 0 {
			channels = s.channels
		}
		if channels <= 0 || channels > 8 {
			return nil, errors.New("服务端录屏音频声道未知，无法封装 MP4")
		}
		if s.channels != 0 && s.channels != channels {
			return nil, fmt.Errorf("服务端录屏音频声道帧头 %d 与配置 %d 不一致，无法封装 MP4",
				s.channels, channels)
		}
		audioSamples := make([][]byte, len(s.audio))
		for i, smp := range s.audio {
			audioSamples[i] = smp.data
		}
		if s.audio[0].ptsUs < basePts {
			basePts = s.audio[0].ptsUs
		}
		audioTrack = &mp4Track{
			id: 2, timescale: rate, samples: audioSamples,
			durs:       sampleDurations(s.audio, rate, 1024*1000000/int64(rate)),
			isAudio:    true,
			sampleRate: rate, channels: channels, asc: s.audioCfg,
		}
	}
	videoTrack := &mp4Track{
		id: 1, timescale: 1000000, samples: videoSamples,
		durs: sampleDurations(s.video, 1000000, 33333), keys: keys,
		width: s.width, height: s.height, avcC: avcC,
	}
	videoTrack.offsetUs = s.video[0].ptsUs - basePts
	tracks := []*mp4Track{videoTrack}
	if audioTrack != nil {
		audioTrack.offsetUs = s.audio[0].ptsUs - basePts
		tracks = append(tracks, audioTrack)
	}

	const movieTimescale = 1000
	var maxEndUs int64
	for _, t := range tracks {
		if e := t.endUs(); e > maxEndUs {
			maxEndUs = e
		}
	}
	mvhdPayload := u32be(0)
	mvhdPayload = append(mvhdPayload, u32be(0)...)
	mvhdPayload = append(mvhdPayload, u32be(movieTimescale)...)
	mvhdPayload = append(mvhdPayload, u32be(uint32((maxEndUs*movieTimescale+500000)/1000000))...)
	mvhdPayload = append(mvhdPayload, u32be(0x00010000)...) // rate 1.0
	mvhdPayload = append(mvhdPayload, u16be(0x0100)...)     // volume 1.0
	mvhdPayload = append(mvhdPayload, u16be(0)...)
	mvhdPayload = append(mvhdPayload, make([]byte, 8)...)
	mvhdPayload = append(mvhdPayload, mp4Matrix...)
	mvhdPayload = append(mvhdPayload, make([]byte, 24)...) // pre_defined
	mvhdPayload = append(mvhdPayload, u32be(uint32(len(tracks)+1))...)
	mvhd := fullBox("mvhd", 0, 0, mvhdPayload)

	ftyp := mp4Box("ftyp", []byte("isom"), u32be(0x200),
		[]byte("isomiso2avc1mp41"))
	// moov 长度与 co64 偏移值无关（定长 8 字节）：先占位量长，再填真实偏移重组。
	buildMoov := func(offsets []uint64) []byte {
		parts := [][]byte{mvhd}
		for i, t := range tracks {
			parts = append(parts, t.buildTrak(offsets[i], movieTimescale))
		}
		return mp4Box("moov", parts...)
	}
	moovLen := len(buildMoov(make([]uint64, len(tracks))))
	mdatHeader := 8
	var mdatSize int64 = int64(mdatHeader)
	for _, t := range tracks {
		mdatSize += t.chunkBytes()
	}
	if mdatSize > 0xffffffff {
		// mdat 超 4GB 需 64 位 largesize 头（16 字节），偏移随之 +8。
		mdatHeader = 16
	}
	offsets := make([]uint64, len(tracks))
	off := uint64(len(ftyp) + moovLen + mdatHeader)
	for i, t := range tracks {
		offsets[i] = off
		off += uint64(t.chunkBytes())
	}
	moov := buildMoov(offsets)
	if len(moov) != moovLen {
		return nil, errors.New("服务端录屏 MP4 moov 长度不一致，封装失败")
	}
	var mdatHead []byte
	if mdatHeader == 16 {
		mdatHead = u32be(1)
		mdatHead = append(mdatHead, []byte("mdat")...)
		mdatHead = append(mdatHead, u64be(uint64(mdatSize+8))...)
	} else {
		mdatHead = append(u32be(uint32(mdatSize)), []byte("mdat")...)
	}
	readers := []io.Reader{bytes.NewReader(ftyp), bytes.NewReader(moov),
		bytes.NewReader(mdatHead)}
	for _, t := range tracks {
		for _, smp := range t.samples {
			readers = append(readers, bytes.NewReader(smp))
		}
	}
	return io.MultiReader(readers...), nil
}

// ---- GIF 封装（JPEG 解码 + 每帧 256 色中位切分量化编码） ----

func (s *screenRecSession) encodeGIF() ([]byte, error) {
	if len(s.jpeg) == 0 {
		return nil, errors.New("服务端录屏未收到 JPEG 帧，无法封装 GIF")
	}
	frames := make([]*image.Paletted, 0, len(s.jpeg))
	delays := make([]int, 0, len(s.jpeg))
	disposals := make([]byte, 0, len(s.jpeg))
	maxW, maxH := 0, 0
	for i, smp := range s.jpeg {
		img, err := jpeg.Decode(bytes.NewReader(smp.data))
		if err != nil {
			return nil, fmt.Errorf("服务端录屏第 %d 帧 JPEG 解码失败: %w", i+1, err)
		}
		b := img.Bounds()
		if b.Dx() > maxW {
			maxW = b.Dx()
		}
		if b.Dy() > maxH {
			maxH = b.Dy()
		}
		frames = append(frames, quantizeMedianCut(img, 256))
		// 帧时长：durationUs 优先，无则用与下一帧 pts 差，末帧沿用上一帧/默认 100ms。
		var durUs int64
		switch {
		case smp.durationUs > 0:
			durUs = int64(smp.durationUs)
		case i+1 < len(s.jpeg):
			durUs = s.jpeg[i+1].ptsUs - smp.ptsUs
		case len(delays) > 0:
			durUs = int64(delays[len(delays)-1]) * 10000
		default:
			durUs = 100000
		}
		delay := int((durUs + 5000) / 10000) // centiseconds
		if delay < 2 {
			delay = 2 // 小于 2cs 多数浏览器按 100ms 处理，明确钳到可预期值
		}
		if delay > 65535 {
			delay = 65535
		}
		delays = append(delays, delay)
		disposals = append(disposals, gif.DisposalBackground)
	}
	var buf bytes.Buffer
	err := gif.EncodeAll(&buf, &gif.GIF{
		Image: frames, Delay: delays, Disposal: disposals, LoopCount: 0,
		Config: image.Config{Width: maxW, Height: maxH},
	})
	if err != nil {
		return nil, fmt.Errorf("服务端录屏 GIF 编码失败: %w", err)
	}
	return buf.Bytes(), nil
}

// quantizeMedianCut 把一帧量化到至多 maxColors 色（中位切分，无抖动：
// 屏幕内容抖动只会膨胀体积）。像素先抽样统计（大图隔行采样），
// 再按调色板最近色映射全图。
func quantizeMedianCut(img image.Image, maxColors int) *image.Paletted {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	// 抽样：总样本控制在约 65536 内。
	step := 1
	for (w/step)*(h/step) > 65536 {
		step++
	}
	type rgb struct{ r, g, b uint8 }
	var samples []rgb
	for y := b.Min.Y; y < b.Max.Y; y += step {
		for x := b.Min.X; x < b.Max.X; x += step {
			r, g, bl, _ := img.At(x, y).RGBA()
			samples = append(samples, rgb{uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8)})
		}
	}
	type box struct{ px []rgb }
	boxes := []box{{samples}}
	for len(boxes) < maxColors {
		// 挑颜色跨度最大的盒子切分。
		best, bestRange, bestCh := -1, 0, 0
		for i, bx := range boxes {
			if len(bx.px) < 2 {
				continue
			}
			var mn, mx [3]uint8
			mn = [3]uint8{255, 255, 255}
			for _, p := range bx.px {
				v := [3]uint8{p.r, p.g, p.b}
				for c := 0; c < 3; c++ {
					if v[c] < mn[c] {
						mn[c] = v[c]
					}
					if v[c] > mx[c] {
						mx[c] = v[c]
					}
				}
			}
			for c := 0; c < 3; c++ {
				if rng := int(mx[c]) - int(mn[c]); rng > bestRange {
					best, bestRange, bestCh = i, rng, c
				}
			}
		}
		if best < 0 || bestRange == 0 {
			break
		}
		px := boxes[best].px
		sort.Slice(px, func(i, j int) bool {
			a := [3]uint8{px[i].r, px[i].g, px[i].b}
			c := [3]uint8{px[j].r, px[j].g, px[j].b}
			return a[bestCh] < c[bestCh]
		})
		mid := len(px) / 2
		boxes[best] = box{px[:mid]}
		boxes = append(boxes, box{px[mid:]})
	}
	palette := make(color.Palette, 0, len(boxes))
	for _, bx := range boxes {
		var sr, sg, sb int
		for _, p := range bx.px {
			sr += int(p.r)
			sg += int(p.g)
			sb += int(p.b)
		}
		n := len(bx.px)
		if n == 0 {
			continue
		}
		palette = append(palette, color.RGBA{
			uint8(sr / n), uint8(sg / n), uint8(sb / n), 0xff})
	}
	if len(palette) == 0 {
		palette = color.Palette{color.RGBA{0, 0, 0, 0xff}}
	}
	out := image.NewPaletted(image.Rect(0, 0, w, h), palette)
	// 最近色映射带 5bit/通道缓存（32768 项），全图逐像素可接受。
	cache := make([]int16, 32*32*32)
	for i := range cache {
		cache[i] = -1
	}
	nearest := func(r, g, bl uint8) uint8 {
		key := int(r>>3)<<10 | int(g>>3)<<5 | int(bl>>3)
		if v := cache[key]; v >= 0 {
			return uint8(v)
		}
		best, bestDist := 0, 1<<30
		for i, c := range palette {
			pr, pg, pb, _ := c.RGBA()
			dr := int(r) - int(pr>>8)
			dg := int(g) - int(pg>>8)
			db := int(bl) - int(pb>>8)
			if d := dr*dr + dg*dg + db*db; d < bestDist {
				best, bestDist = i, d
			}
		}
		cache[key] = int16(best)
		return uint8(best)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			out.SetColorIndex(x, y, nearest(uint8(r>>8), uint8(g>>8), uint8(bl>>8)))
		}
	}
	return out
}
