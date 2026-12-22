package httpserver

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/hub"
	"bbcast/server/internal/media"
)

// 录屏停止上传租约预期：MP4 只收 video/mp4、GIF 只收 photo/gif，来源锁定。
func TestScreenRecordingLeaseExpectation(t *testing.T) {
	kinds, source, exts := mediaExpectation("screen_record_stop", map[string]any{"format": "mp4"})
	if source != "screen-recording" || len(kinds) != 1 || kinds[0] != "video" ||
		len(exts) != 1 || exts[0] != "mp4" {
		t.Fatalf("mp4 expectation = %v %q %v", kinds, source, exts)
	}
	kinds, source, exts = mediaExpectation("screen_record_stop", map[string]any{"format": "gif"})
	if source != "screen-recording" || len(kinds) != 1 || kinds[0] != "photo" ||
		len(exts) != 1 || exts[0] != "gif" {
		t.Fatalf("gif expectation = %v %q %v", kinds, source, exts)
	}
	if !mediaUploadOps["screen_record_stop"] {
		t.Fatal("screen_record_stop 未登记媒体上传租约")
	}
	// server 模式停止不发上传租约；client 模式发。
	args := injectMediaLease("d1", "screen_record_stop",
		map[string]any{"mode": "server", "format": "mp4"}).(map[string]any)
	if _, has := args["_taskId"]; has {
		t.Fatal("server 模式不应发上传租约")
	}
	args = injectMediaLease("d1", "screen_record_stop",
		map[string]any{"mode": "client", "format": "mp4"}).(map[string]any)
	if _, has := args["_taskId"]; !has {
		t.Fatal("client 模式应发上传租约")
	}
}

// 录屏只两种模式：server/client 合法，device 语义已删除。
func TestValidScreenRecordingModes(t *testing.T) {
	base := screenRecordingRequest{Format: "mp4", Channel: "projection"}
	for _, mode := range []string{"server", "client"} {
		req := base
		req.Mode = mode
		if !validScreenRecording(req) {
			t.Fatalf("mode %s 应合法", mode)
		}
	}
	for _, mode := range []string{"device", "", "gallery"} {
		req := base
		req.Mode = mode
		if validScreenRecording(req) {
			t.Fatalf("mode %q 应拒绝", mode)
		}
	}
	// 声音来源：none/shell/screen 合法，旧 sound 布尔映射 screen/none，
	// 两者冲突拒绝；GIF 带任何声音来源拒绝。
	for _, src := range []string{"none", "shell", "screen"} {
		req := base
		req.Mode, req.SoundSource = "server", src
		if !req.normalize() || req.SoundSource != src || req.sound() != (src != "none") {
			t.Fatalf("soundSource %s 归一化失败: %+v", src, req)
		}
	}
	yes, no := true, false
	req := base
	req.Mode, req.Sound = "server", &yes
	if !req.normalize() || req.SoundSource != "screen" {
		t.Fatalf("sound=true 应映射 screen: %+v", req)
	}
	req = base
	req.Mode, req.Sound = "server", &no
	if !req.normalize() || req.SoundSource != "none" {
		t.Fatalf("sound=false 应映射 none: %+v", req)
	}
	req = base
	req.Mode, req.Sound, req.SoundSource = "server", &yes, "none"
	if req.normalize() {
		t.Fatal("sound 与 soundSource 冲突应拒绝")
	}
	req = base
	req.Mode, req.SoundSource = "server", "mic"
	if req.normalize() {
		t.Fatal("未知 soundSource 应拒绝")
	}
	for _, src := range []string{"shell", "screen"} {
		req = base
		req.Mode, req.Format, req.SoundSource = "server", "gif", src
		if req.normalize() {
			t.Fatalf("gif + %s 应拒绝", src)
		}
	}
	req = base
	req.Mode, req.Format, req.Sound = "server", "gif", &yes
	if req.normalize() {
		t.Fatal("gif + sound=true 应拒绝")
	}
}

// ---- 测试样本 ----

var (
	testSPS = []byte{0x67, 0x42, 0x00, 0x1e, 0xda, 0x02, 0x80, 0xb7}
	testPPS = []byte{0x68, 0xce, 0x38, 0x80}
	testIDR = []byte{0x65, 0x88, 0x84, 0x00, 0x33}
	testP   = []byte{0x41, 0x9a, 0x22}
	testASC = []byte{0x12, 0x10} // AAC LC 44100Hz stereo
)

func annexB(nals ...[]byte) []byte {
	var out []byte
	for _, n := range nals {
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
}

func srFrame(track, flags byte, ptsUs int64, payload []byte) hub.ScreenRecordFrame {
	return hub.ScreenRecordFrame{Track: track, Flags: flags, PtsUs: ptsUs, Payload: payload}
}

// feedMP4Session 灌一组合法 MP4 样本：视频 3 帧（首帧关键），音频 2 帧，
// 音频比视频晚 20ms 起（验 edts 偏移）。
func feedMP4Session(t *testing.T, s *screenRecSession) {
	t.Helper()
	frames := []hub.ScreenRecordFrame{
		{Track: hub.ScreenRecordTrackH264, Flags: hub.ScreenRecordFlagConfig,
			Width: 640, Height: 480, Payload: annexB(testSPS, testPPS)},
		{Track: hub.ScreenRecordTrackAAC, Flags: hub.ScreenRecordFlagConfig,
			Channels: 2, SampleRate: 44100, Payload: testASC},
		{Track: hub.ScreenRecordTrackH264, Flags: hub.ScreenRecordFlagKey,
			Width: 640, Height: 480, DurationUs: 33333, Payload: annexB(testSPS, testPPS, testIDR)},
		{Track: hub.ScreenRecordTrackAAC, Channels: 2, SampleRate: 44100,
			PtsUs: 20000, DurationUs: 23220, Payload: []byte{0xff, 0xf1, 0x01, 0x02}},
		{Track: hub.ScreenRecordTrackH264, Width: 640, Height: 480,
			PtsUs: 33333, DurationUs: 33333, Payload: annexB(testP)},
		{Track: hub.ScreenRecordTrackAAC, Channels: 2, SampleRate: 44100,
			PtsUs: 43220, DurationUs: 23220, Payload: []byte{0xff, 0xf1, 0x03}},
		{Track: hub.ScreenRecordTrackH264, Width: 640, Height: 480,
			PtsUs: 66666, DurationUs: 33333, Payload: annexB(testP)},
	}
	for _, f := range frames {
		if err := s.addFrame(f); err != nil {
			t.Fatalf("addFrame track=%d pts=%d: %v", f.Track, f.PtsUs, err)
		}
	}
}

// mp4Boxes 递归收集 box 类型 -> 内容（不含头），容器 box 继续下钻。
func mp4Boxes(t *testing.T, b []byte, out map[string][][]byte) {
	t.Helper()
	for len(b) >= 8 {
		size := int(binary.BigEndian.Uint32(b[0:4]))
		typ := string(b[4:8])
		head := 8
		if size == 1 {
			if len(b) < 16 {
				t.Fatalf("box %s largesize 头截断", typ)
			}
			size = int(binary.BigEndian.Uint64(b[8:16]))
			head = 16
		}
		if size < head || size > len(b) {
			t.Fatalf("box %s size=%d 超出剩余 %d", typ, size, len(b))
		}
		out[typ] = append(out[typ], b[head:size])
		switch typ {
		case "moov", "trak", "mdia", "minf", "stbl", "edts", "dinf":
			mp4Boxes(t, b[head:size], out)
		case "stsd": // fullbox 头 4 + entry_count 4 后是样本条目 box
			mp4Boxes(t, b[head+8:size], out)
		case "avc1": // VisualSampleEntry 定长头 78 字节后是 avcC
			mp4Boxes(t, b[head+78:size], out)
		case "mp4a": // AudioSampleEntry 定长头 28 字节后是 esds
			mp4Boxes(t, b[head+28:size], out)
		}
		b = b[size:]
	}
	if len(b) != 0 {
		t.Fatalf("box 解析后残留 %d 字节", len(b))
	}
}

// MP4 封装：ftyp/moov/mdat 顺序、双轨 box 齐全、样本 AVCC 化、
// co64 偏移指向样本、stss/elst/esds/avcC 内容正确。
func TestScreenRecMuxMP4(t *testing.T) {
	sess := newScreenRecSession("mp4", true)
	feedMP4Session(t, sess)
	reader, kind, ext, err := sess.finish()
	if err != nil {
		t.Fatal(err)
	}
	if kind != "video" || ext != "mp4" {
		t.Fatalf("kind/ext = %s/%s", kind, ext)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	// 顶层顺序 ftyp -> moov -> mdat（moov 在前可直接播放）。
	if string(data[4:8]) != "ftyp" {
		t.Fatalf("首 box = %s, want ftyp", data[4:8])
	}
	boxes := map[string][][]byte{}
	mp4Boxes(t, data, boxes)
	for _, typ := range []string{"ftyp", "moov", "mdat", "mvhd", "tkhd", "mdhd",
		"hdlr", "vmhd", "smhd", "stsd", "stts", "stss", "stsc", "stsz", "co64",
		"avc1", "avcC", "mp4a", "esds", "elst"} {
		if len(boxes[typ]) == 0 {
			t.Fatalf("缺 box %s", typ)
		}
	}
	if len(boxes["trak"]) != 2 || len(boxes["co64"]) != 2 {
		t.Fatalf("trak/co64 数 = %d/%d, want 2/2", len(boxes["trak"]), len(boxes["co64"]))
	}
	// avcC 含 SPS/PPS。
	if !bytes.Contains(boxes["avcC"][0], testSPS) || !bytes.Contains(boxes["avcC"][0], testPPS) {
		t.Fatal("avcC 未含 SPS/PPS")
	}
	// esds 含 ASC。
	if !bytes.Contains(boxes["esds"][0], testASC) {
		t.Fatal("esds 未含 AudioSpecificConfig")
	}
	// stss 只标首帧关键。
	stss := boxes["stss"][0]
	if got := binary.BigEndian.Uint32(stss[4:8]); got != 1 ||
		binary.BigEndian.Uint32(stss[8:12]) != 1 {
		t.Fatalf("stss = %v, want [1]", stss)
	}
	// elst：音频轨空编辑延迟 20ms（movie timescale 1000 -> 20）。
	foundElst := false
	for _, elst := range boxes["elst"] {
		if binary.BigEndian.Uint32(elst[4:8]) == 2 &&
			binary.BigEndian.Uint32(elst[8:12]) == 20 &&
			binary.BigEndian.Uint32(elst[12:16]) == 0xffffffff {
			foundElst = true
		}
	}
	if !foundElst {
		t.Fatal("音频轨缺 20ms 空编辑 elst")
	}
	// co64 偏移指向 AVCC 样本：视频首样本 = 长度前缀 + IDR（SPS/PPS 已剥离）。
	videoOff := int(binary.BigEndian.Uint64(boxes["co64"][0][8:16]))
	if videoOff+4+len(testIDR) > len(data) ||
		int(binary.BigEndian.Uint32(data[videoOff:videoOff+4])) != len(testIDR) ||
		!bytes.Equal(data[videoOff+4:videoOff+4+len(testIDR)], testIDR) {
		t.Fatalf("视频 chunk 偏移 %d 未指向 AVCC IDR 样本", videoOff)
	}
	// 音频 chunk 紧随视频样本之后，内容为 raw AAC。
	audioOff := int(binary.BigEndian.Uint64(boxes["co64"][1][8:16]))
	if !bytes.Equal(data[audioOff:audioOff+4], []byte{0xff, 0xf1, 0x01, 0x02}) {
		t.Fatalf("音频 chunk 偏移 %d 未指向 raw AAC 样本", audioOff)
	}
	// stsz 样本数：视频 3、音频 2。
	var counts []uint32
	for _, stsz := range boxes["stsz"] {
		counts = append(counts, binary.BigEndian.Uint32(stsz[8:12]))
	}
	if len(counts) != 2 || counts[0] != 3 || counts[1] != 2 {
		t.Fatalf("stsz 样本数 = %v, want [3 2]", counts)
	}
}

// MP4 无声音：只有视频轨；开启声音却无音频样本明确报错。
func TestScreenRecMuxMP4NoSoundAndMissingAudio(t *testing.T) {
	sess := newScreenRecSession("mp4", false)
	feed := []hub.ScreenRecordFrame{
		{Track: hub.ScreenRecordTrackH264, Flags: hub.ScreenRecordFlagConfig,
			Width: 320, Height: 240, Payload: annexB(testSPS, testPPS)},
		{Track: hub.ScreenRecordTrackH264, Flags: hub.ScreenRecordFlagKey,
			Width: 320, Height: 240, DurationUs: 100000, Payload: annexB(testIDR)},
	}
	for _, f := range feed {
		if err := sess.addFrame(f); err != nil {
			t.Fatal(err)
		}
	}
	// 未开声音收到音频帧：协议不匹配报错（粘性）。
	if err := sess.addFrame(srFrame(hub.ScreenRecordTrackAAC, 0, 0, []byte{1})); err == nil {
		t.Fatal("无声会话收到音频帧应报错")
	}
	if _, _, _, err := sess.finish(); err == nil {
		t.Fatal("错误会话 finish 应报错")
	}

	sess = newScreenRecSession("mp4", true)
	for _, f := range feed {
		if err := sess.addFrame(f); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := sess.finish(); err == nil ||
		!strings.Contains(err.Error(), "音频") {
		t.Fatalf("开启声音无音频应明确报错, got %v", err)
	}
}

// GIF 封装：JPEG 解码后量化编码，帧数/延时/尺寸正确，可被 gif 解码。
func TestScreenRecEncodeGIF(t *testing.T) {
	mkJPEG := func(c color.RGBA) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 16, 12))
		for y := 0; y < 12; y++ {
			for x := 0; x < 16; x++ {
				img.SetRGBA(x, y, color.RGBA{
					uint8(int(c.R) + x*4), uint8(int(c.G) + y*4), c.B, 0xff})
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	sess := newScreenRecSession("gif", false)
	frames := []hub.ScreenRecordFrame{
		{Track: hub.ScreenRecordTrackJPEG, DurationUs: 100000, Payload: mkJPEG(color.RGBA{200, 30, 30, 0xff})},
		{Track: hub.ScreenRecordTrackJPEG, PtsUs: 100000, DurationUs: 200000, Payload: mkJPEG(color.RGBA{30, 30, 200, 0xff})},
	}
	for _, f := range frames {
		if err := sess.addFrame(f); err != nil {
			t.Fatal(err)
		}
	}
	reader, kind, ext, err := sess.finish()
	if err != nil {
		t.Fatal(err)
	}
	if kind != "photo" || ext != "gif" {
		t.Fatalf("kind/ext = %s/%s", kind, ext)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("GIF 不可解码: %v", err)
	}
	if len(g.Image) != 2 || g.Config.Width != 16 || g.Config.Height != 12 {
		t.Fatalf("GIF 帧数/尺寸 = %d %dx%d", len(g.Image), g.Config.Width, g.Config.Height)
	}
	if g.Delay[0] != 10 || g.Delay[1] != 20 {
		t.Fatalf("GIF 延时 = %v, want [10 20]cs", g.Delay)
	}
	// gif 会话收到 H264 帧报错；坏 JPEG 报错。
	sess = newScreenRecSession("gif", false)
	if err := sess.addFrame(srFrame(hub.ScreenRecordTrackH264, 0, 0, annexB(testIDR))); err == nil {
		t.Fatal("gif 会话收到 H264 应报错")
	}
	sess = newScreenRecSession("gif", false)
	_ = sess.addFrame(srFrame(hub.ScreenRecordTrackJPEG, 0, 0, []byte("not-jpeg")))
	if _, _, _, err := sess.finish(); err == nil {
		t.Fatal("坏 JPEG 应报错")
	}
}

// ---- 集成：假设备 + start/stop ----

type fakeScreenDevice struct {
	mu      sync.Mutex
	ops     []string
	args    []map[string]any
	handler func(op string, args map[string]any) (bool, string)
}

func (f *fakeScreenDevice) lastArgs(op string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.ops) - 1; i >= 0; i-- {
		if f.ops[i] == op {
			return f.args[i]
		}
	}
	return nil
}

func (f *fakeScreenDevice) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, o := range f.ops {
		if o == op {
			n++
		}
	}
	return n
}

func startFakeScreenDevice(t *testing.T, s *Server,
	handler func(op string, args map[string]any) (bool, string)) *fakeScreenDevice {
	t.Helper()
	connCh := make(chan *websocket.Conn, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			connCh <- c
		}
	}))
	t.Cleanup(wsSrv.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	dc := hub.NewDeviceConn("d1", "t1", "127.0.0.1", <-connCh)
	dc.StartWriter()
	s.H.Register(dc)
	t.Cleanup(dc.Close)
	f := &fakeScreenDevice{handler: handler}
	go func() {
		for {
			var frame struct {
				ReqID string         `json:"reqId"`
				Op    string         `json:"op"`
				Args  map[string]any `json:"args"`
			}
			if err := client.ReadJSON(&frame); err != nil {
				return
			}
			f.mu.Lock()
			f.ops = append(f.ops, frame.Op)
			f.args = append(f.args, frame.Args)
			f.mu.Unlock()
			ok, data := true, `{"started":true}`
			if f.handler != nil {
				ok, data = f.handler(frame.Op, frame.Args)
			}
			dc.Resolve(frame.ReqID, hub.Result{OK: ok, Data: json.RawMessage(data)})
		}
	}()
	return f
}

// server 模式全链：start 先建会话、帧按 tenant/device 门控缓冲、
// stop 封装落盘 screen-recordings、会话释放、结果 done。
func TestServerScreenRecordingStopSaves(t *testing.T) {
	s, st, sess := shareTestServer(t)
	dir := t.TempDir()
	mediaStore, err := media.New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	s.Media = mediaStore
	dev := startFakeScreenDevice(t, s, nil)

	post := func(action, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleScreenRecordings(rec, httptest.NewRequest(http.MethodPost,
			"/api/screen-recordings/"+action, strings.NewReader(body)), sess, action)
		return rec
	}
	// device 模式已删除：422 且不下发。
	if rec := post("start", `{"mode":"device","format":"mp4","channel":"projection","deviceId":"d1"}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("device 模式应 422, got %d %s", rec.Code, rec.Body.String())
	}
	if dev.count("screen_record_start") != 0 {
		t.Fatal("device 模式不应下发")
	}
	if rec := post("start", `{"mode":"server","format":"mp4","channel":"projection","soundSource":"shell","name":"服务端录屏","deviceId":"d1"}`); rec.Code != http.StatusOK {
		t.Fatalf("start code=%d body=%s", rec.Code, rec.Body.String())
	}
	if args := dev.lastArgs("screen_record_start"); args["soundSource"] != "shell" || args["sound"] != true {
		t.Fatalf("start 转发声音来源 = %v, want shell/true", args)
	}
	if active, _ := s.screenRecSnapshot("t1", "d1"); active == nil ||
		active.SoundSource != "shell" || !active.Sound {
		t.Fatalf("active 声音来源 = %+v, want shell", active)
	}
	// 错误 tenant 的帧丢弃（JPEG 进 MP4 会话本会报错，成功落盘即证明门控）。
	s.WriteScreenRecordFrame("d1", "other-tenant", hub.BuildScreenRecordFrame(
		srFrame(hub.ScreenRecordTrackJPEG, 0, 0, []byte{0xff, 0xd8})))
	// 正确帧经 kind=5 协议进会话。
	frames := []hub.ScreenRecordFrame{
		{Track: hub.ScreenRecordTrackH264, Flags: hub.ScreenRecordFlagConfig,
			Width: 640, Height: 480, Payload: annexB(testSPS, testPPS)},
		{Track: hub.ScreenRecordTrackAAC, Flags: hub.ScreenRecordFlagConfig,
			Channels: 2, SampleRate: 44100, Payload: testASC},
		{Track: hub.ScreenRecordTrackH264, Flags: hub.ScreenRecordFlagKey,
			Width: 640, Height: 480, DurationUs: 33333, Payload: annexB(testIDR)},
		{Track: hub.ScreenRecordTrackAAC, Channels: 2, SampleRate: 44100,
			DurationUs: 23220, Payload: []byte{0xff, 0xf1, 0x01}},
	}
	for _, f := range frames {
		s.WriteScreenRecordFrame("d1", "t1", hub.BuildScreenRecordFrame(f))
	}
	// 实时流量：active.received 累计帧字节（24 字节帧头 + payload），
	// 错误 tenant 的帧不计入。
	var wantReceived int64
	for _, f := range frames {
		wantReceived += int64(len(f.Payload)) + 24
	}
	if active, _ := s.screenRecSnapshot("t1", "d1"); active == nil ||
		active.Received != wantReceived {
		t.Fatalf("active.received = %+v, want %d", active, wantReceived)
	}
	rec := post("stop", `{"deviceId":"d1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop code=%d body=%s", rec.Code, rec.Body.String())
	}
	if dev.count("screen_record_stop") != 1 {
		t.Fatal("stop 应 relay 客户端一次")
	}
	items := mediaStore.List("screen-recording")
	if len(items) != 1 || items[0].Ext != "mp4" || items[0].Name != "服务端录屏.mp4" {
		t.Fatalf("落盘 items = %+v", items)
	}
	_, path, ok := mediaStore.Get(items[0].ID)
	if !ok || !strings.Contains(path, "screen-recordings") {
		t.Fatalf("落盘路径 = %s ok=%v", path, ok)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data[4:8]) != "ftyp" {
		t.Fatalf("落盘文件不是 MP4: err=%v head=%q", err, data[:min(8, len(data))])
	}
	// 会话与 active 已释放，结果 done/server。
	if active, result := s.screenRecSnapshot("t1", "d1"); active != nil ||
		result == nil || result.State != "done" || result.Mode != "server" {
		t.Fatalf("stop 后 active/result = %+v %+v", active, result)
	}
	s.screenRecMu.Lock()
	left := len(s.screenRecSessions)
	s.screenRecMu.Unlock()
	if left != 0 {
		t.Fatalf("会话未释放, 剩 %d", left)
	}
}

// server stop 无样本：明确报错清会话、不落盘；start 失败回滚会话。
func TestServerScreenRecordingFailuresClearSession(t *testing.T) {
	s, st, sess := shareTestServer(t)
	dir := t.TempDir()
	mediaStore, err := media.New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	s.Media = mediaStore
	startFakeScreenDevice(t, s, nil)
	post := func(action, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleScreenRecordings(rec, httptest.NewRequest(http.MethodPost,
			"/api/screen-recordings/"+action, strings.NewReader(body)), sess, action)
		return rec
	}
	if rec := post("start", `{"mode":"server","format":"gif","channel":"adb","deviceId":"d1"}`); rec.Code != http.StatusOK {
		t.Fatalf("start code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := post("stop", `{"deviceId":"d1"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "JPEG") {
		t.Fatalf("无样本 stop 应明确报错, got %d %s", rec.Code, rec.Body.String())
	}
	if active, result := s.screenRecSnapshot("t1", "d1"); active != nil ||
		result == nil || result.State != "error" {
		t.Fatalf("失败后 active/result = %+v %+v", active, result)
	}
	if items := mediaStore.List("screen-recording"); len(items) != 0 {
		t.Fatalf("失败不应落盘, items=%+v", items)
	}

	// start 下发失败回滚：换假设备 handler 拒绝 start。
	s2, _, sess2 := shareTestServer(t)
	startFakeScreenDevice(t, s2, func(op string, args map[string]any) (bool, string) {
		return false, `{"reason":"channel_unavailable"}`
	})
	rec2 := httptest.NewRecorder()
	s2.handleScreenRecordings(rec2, httptest.NewRequest(http.MethodPost,
		"/api/screen-recordings/start",
		strings.NewReader(`{"mode":"server","format":"mp4","channel":"adb","deviceId":"d1"}`)), sess2, "start")
	if rec2.Code != http.StatusConflict {
		t.Fatalf("start 失败 code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	s2.screenRecMu.Lock()
	leftActive, leftSess := len(s2.screenRec), len(s2.screenRecSessions)
	s2.screenRecMu.Unlock()
	if leftActive != 0 || leftSess != 0 {
		t.Fatalf("start 失败未回滚 active=%d sessions=%d", leftActive, leftSess)
	}
}

// adopt：client 模式接管；server 模式不接管、停孤儿后重新开始。
func TestScreenRecordingAdoptClientNotServer(t *testing.T) {
	// client 接管
	s, _, sess := shareTestServer(t)
	dev := startFakeScreenDevice(t, s, func(op string, args map[string]any) (bool, string) {
		switch op {
		case "screen_record_start":
			return false, `{"reason":"already_recording"}`
		case "screen_record_status":
			return true, `{"recording":true,"mode":"client","format":"mp4","channel":"adb","startedAt":123}`
		}
		return true, `{}`
	})
	rec := httptest.NewRecorder()
	s.handleScreenRecordings(rec, httptest.NewRequest(http.MethodPost,
		"/api/screen-recordings/start",
		strings.NewReader(`{"mode":"client","format":"mp4","channel":"adb","deviceId":"d1"}`)), sess, "start")
	if rec.Code != http.StatusOK {
		t.Fatalf("client adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	if active, _ := s.screenRecSnapshot("t1", "d1"); active == nil || active.Mode != "client" {
		t.Fatalf("adopt active = %+v", active)
	}
	if dev.count("screen_record_stop") != 0 {
		t.Fatal("client adopt 不应停设备录制")
	}

	// server 孤儿：不接管，停掉后本次 start 重新下发成功。
	s2, _, sess2 := shareTestServer(t)
	starts := 0
	dev2 := startFakeScreenDevice(t, s2, func(op string, args map[string]any) (bool, string) {
		switch op {
		case "screen_record_start":
			starts++
			if starts == 1 {
				return false, `{"reason":"already_recording"}`
			}
			return true, `{"started":true}`
		case "screen_record_status":
			return true, `{"recording":true,"mode":"server","format":"mp4","channel":"adb","startedAt":123}`
		case "screen_record_stop":
			if args["mode"] != "server" {
				t.Errorf("孤儿 stop mode = %v", args["mode"])
			}
			if _, has := args["_taskId"]; has {
				t.Error("孤儿 server stop 不应带上传租约")
			}
			return true, `{}`
		}
		return true, `{}`
	})
	rec2 := httptest.NewRecorder()
	s2.handleScreenRecordings(rec2, httptest.NewRequest(http.MethodPost,
		"/api/screen-recordings/start",
		strings.NewReader(`{"mode":"server","format":"mp4","channel":"adb","deviceId":"d1"}`)), sess2, "start")
	if rec2.Code != http.StatusOK {
		t.Fatalf("server 孤儿重启 code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if dev2.count("screen_record_stop") != 1 || dev2.count("screen_record_start") != 2 {
		t.Fatalf("孤儿处理 ops stop=%d start=%d, want 1/2",
			dev2.count("screen_record_stop"), dev2.count("screen_record_start"))
	}
	if active, _ := s2.screenRecSnapshot("t1", "d1"); active == nil || active.Mode != "server" {
		t.Fatalf("重启后 active = %+v", active)
	}
	s2.screenRecMu.Lock()
	hasSess := s2.screenRecSessions[screenRecKey("t1", "d1")] != nil
	s2.screenRecMu.Unlock()
	if !hasSess {
		t.Fatal("重启后应有新 server 会话")
	}
}

// 断线清 server 会话（client 保留）；删除设备清任务/会话/结果；
// client 模式帧不缓冲。
func TestScreenRecordingDisconnectAndDropCleanup(t *testing.T) {
	s, _, sess := shareTestServer(t)
	startFakeScreenDevice(t, s, nil)
	post := func(action, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleScreenRecordings(rec, httptest.NewRequest(http.MethodPost,
			"/api/screen-recordings/"+action, strings.NewReader(body)), sess, action)
		return rec
	}
	if rec := post("start", `{"mode":"server","format":"mp4","channel":"adb","deviceId":"d1"}`); rec.Code != http.StatusOK {
		t.Fatalf("start server code=%d", rec.Code)
	}
	s.OnScreenRecordDeviceOffline("d1", "t1")
	if active, result := s.screenRecSnapshot("t1", "d1"); active != nil ||
		result == nil || result.State != "error" {
		t.Fatalf("断线后 active/result = %+v %+v", active, result)
	}
	s.screenRecMu.Lock()
	left := len(s.screenRecSessions)
	s.screenRecMu.Unlock()
	if left != 0 {
		t.Fatal("断线后 server 会话未清")
	}

	// client 模式：断线保留，帧不缓冲，删除设备清干净。
	if rec := post("start", `{"mode":"client","format":"mp4","channel":"adb","deviceId":"d1"}`); rec.Code != http.StatusOK {
		t.Fatalf("start client code=%d body=%s", rec.Code, rec.Body.String())
	}
	s.WriteScreenRecordFrame("d1", "t1", hub.BuildScreenRecordFrame(
		srFrame(hub.ScreenRecordTrackJPEG, 0, 0, []byte{0xff, 0xd8})))
	s.OnScreenRecordDeviceOffline("d1", "t1")
	if active, _ := s.screenRecSnapshot("t1", "d1"); active == nil || active.Mode != "client" {
		t.Fatalf("client 断线应保留 active, got %+v", active)
	}
	s.screenRecDropDevice("d1")
	if active, result := s.screenRecSnapshot("t1", "d1"); active != nil || result != nil {
		t.Fatalf("删除设备后 active/result = %+v %+v", active, result)
	}
}
