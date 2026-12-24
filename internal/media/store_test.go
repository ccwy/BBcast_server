package media

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/store"
)

// newTestStore 用临时目录里的真库建表，媒体索引与线上一致地落在 SQLite。
func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m, err := New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestStoreSaveListGetDelete(t *testing.T) {
	s := newTestStore(t)
	it, err := s.Save("dev-1", "a.jpg", "photo", "camera", "jpg", strings.NewReader("hello"), 1<<20)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if it.ID == "" || it.Size != 5 || it.Kind != "photo" {
		t.Fatalf("unexpected item: %+v", it)
	}
	list := s.List("camera")
	if len(list) != 1 || list[0].ID != it.ID {
		t.Fatalf("list = %+v", list)
	}
	if got := s.List("gallery"); len(got) != 0 {
		t.Fatalf("source filter failed: %+v", got)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("get failed")
	}
	if !strings.HasSuffix(full, "."+it.Ext) {
		t.Fatalf("path = %s", full)
	}
	if !s.Delete(it.ID) {
		t.Fatal("delete failed")
	}
	if s.Delete(it.ID) {
		t.Fatal("second delete should fail")
	}
	if len(s.List("")) != 0 {
		t.Fatal("索引未清理")
	}
}

func TestStoreRejectsTooLargeAndBadKind(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Save("dev-1", "x", "photo", "camera", "jpg", bytes.NewReader(make([]byte, 32)), 8); err != ErrTooLarge {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	if _, err := s.Save("dev-1", "x", "script", "camera", "mp3", strings.NewReader("x"), 8); err == nil {
		t.Fatal("bad kind should fail")
	}
	if _, err := s.Save("dev-1", "x", "photo", "camera", "../x", strings.NewReader("x"), 8); err == nil {
		t.Fatal("bad ext should fail")
	}
}

func TestAudioStoredInRecordingsSubdir(t *testing.T) {
	s := newTestStore(t)
	it, err := s.Save("dev-1", "r", "audio", "recording-device", "wav", strings.NewReader("hello"), 1<<20)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("get failed")
	}
	if !strings.Contains(full, string(filepath.Separator)+"recordings"+string(filepath.Separator)) {
		t.Fatalf("audio path = %s, want recordings subdir", full)
	}
	if !s.Delete(it.ID) {
		t.Fatal("delete failed")
	}
}

func TestAudioUsesOriginalFileNameAndRenameMovesFile(t *testing.T) {
	s := newTestStore(t)
	it, err := s.Save("dev-1", "设备录音-20261211-120000.wav", "audio", "recording-device", "wav", strings.NewReader("hello"), 1<<20)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if it.Name != "设备录音-20261211-120000.wav" {
		t.Fatalf("name = %q", it.Name)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("get failed")
	}
	if got := filepath.Base(full); got != it.Name {
		t.Fatalf("disk name = %q, want %q", got, it.Name)
	}
	if !s.Rename(it.ID, "重命名后的录音.wav") {
		t.Fatal("rename failed")
	}
	// 直存录音重命名后 ID 随文件名变化，从列表取新 ID
	list := s.ListKind("audio")
	if len(list) != 1 || list[0].Name != "重命名后的录音.wav" {
		t.Fatalf("renamed list=%+v", list)
	}
	it2, full2, ok := s.Get(list[0].ID)
	if !ok || it2.Name != "重命名后的录音.wav" || filepath.Base(full2) != "重命名后的录音.wav" {
		t.Fatalf("renamed item=%+v path=%s", it2, full2)
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatalf("old file still exists: %s", full)
	}
}

func TestAudioNameCollisionGetsSuffix(t *testing.T) {
	s := newTestStore(t)
	a, err := s.Save("dev-1", "同名录音.wav", "audio", "recording-server", "wav", strings.NewReader("a"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Save("dev-1", "同名录音.wav", "audio", "recording-server", "wav", strings.NewReader("b"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "同名录音.wav" || b.Name != "同名录音-2.wav" {
		t.Fatalf("names = %q, %q", a.Name, b.Name)
	}
}

func TestCameraSubdirAndGalleryTempCleanup(t *testing.T) {
	s := newTestStore(t)
	cam, err := s.Save("dev-1", "camera-1.jpg", "photo", "camera", "jpg", strings.NewReader("x"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	_, full, ok := s.Get(cam.ID)
	if !ok || !strings.Contains(full, filepath.Join("media", "dev-1", "camera")+string(filepath.Separator)) {
		t.Fatalf("camera path = %s ok=%v", full, ok)
	}
	gal, err := s.Save("dev-1", "gallery-1.jpg", "photo", "gallery", "jpg", strings.NewReader("y"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// 相册预览走内存，不落盘
	if _, data, ok := s.GetMem(gal.ID); !ok || string(data) != "y" {
		t.Fatalf("gallery mem preview ok=%v data=%q", ok, data)
	}
	if !s.Delete(gal.ID) {
		t.Fatal("gallery mem delete failed")
	}
	if _, _, ok := s.GetMem(gal.ID); ok {
		t.Fatal("gallery mem not deleted")
	}
	if _, _, ok := s.Get(cam.ID); !ok {
		t.Fatal("camera item wrongly cleaned")
	}
}

func TestMediaLazyCreateAndPreviewTmpUnified(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mediaDir := filepath.Join(dir, "media")
	tmpDir := filepath.Join(dir, "tmp")
	s, err := New(mediaDir, tmpDir, st.DB())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{mediaDir, tmpDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("New 不应预建 %s", d)
		}
	}
	// 预览超内存限额走统一 tmp/preview-*，不建 media/
	big := make([]byte, memPreviewCap+1)
	it, err := s.SaveSized("dev-1", "big.jpg", "photo", "gallery", "jpg", bytes.NewReader(big), int64(len(big)))
	if err != nil {
		t.Fatal(err)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("预览文件应可取")
	}
	if filepath.Dir(full) != tmpDir || !strings.HasPrefix(filepath.Base(full), "preview-") {
		t.Fatalf("预览溢出落点=%s, want %s/preview-*", full, tmpDir)
	}
	if _, err := os.Stat(mediaDir); !os.IsNotExist(err) {
		t.Fatal("预览溢出不应建 media/")
	}
	if !s.Delete(it.ID) {
		t.Fatal("删除预览应成功")
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatal("删除后预览文件应不存在")
	}
	// 成品保存才懒建 media/<deviceId>/camera
	if _, err := s.Save("dev-1", "a.jpg", "photo", "camera", "jpg", strings.NewReader("hi"), 1<<20); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(mediaDir, "dev-1", "camera")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("media/dev-1/camera perm err=%v", err)
	}
}

func TestMediaPerDeviceDirs(t *testing.T) {
	s := newTestStore(t)
	// 两台设备同名录音各自落自己目录，不再混放加后缀
	a, err := s.Save("dev-a", "同名.wav", "audio", "recording-device", "wav", strings.NewReader("a"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Save("dev-b", "同名.wav", "audio", "recording-device", "wav", strings.NewReader("bb"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "同名.wav" || b.Name != "同名.wav" || a.DeviceID != "dev-a" || b.DeviceID != "dev-b" {
		t.Fatalf("a=%+v b=%+v", a, b)
	}
	_, fullA, okA := s.Get(a.ID)
	_, fullB, okB := s.Get(b.ID)
	if !okA || !okB ||
		!strings.Contains(fullA, filepath.Join("media", "dev-a", "recordings")+string(filepath.Separator)) ||
		!strings.Contains(fullB, filepath.Join("media", "dev-b", "recordings")+string(filepath.Separator)) {
		t.Fatalf("paths %s %s", fullA, fullB)
	}
	// 相机/截屏同样按设备
	cam, err := s.Save("dev-a", "p.jpg", "photo", "camera", "jpg", strings.NewReader("x"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	shot, err := s.Save("dev-b", "s.png", "photo", "screenshot", "png", strings.NewReader("y"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if cam.DeviceID != "dev-a" || shot.DeviceID != "dev-b" {
		t.Fatalf("cam=%+v shot=%+v", cam, shot)
	}
	// 相机列表只含相机文件（dev-a）；截屏（dev-b）归录屏页列表。
	list := s.List("camera")
	if len(list) != 1 || list[0].DeviceID != "dev-a" || list[0].Source != "camera" {
		t.Fatalf("camera list=%+v", list)
	}
	if got := s.List("screen-recording"); len(got) != 1 || got[0].DeviceID != "dev-b" || got[0].Source != "screenshot" {
		t.Fatalf("screen-recording list=%+v", got)
	}
	if got := s.ListKind("audio"); len(got) != 2 {
		t.Fatalf("audio list=%+v", got)
	}
	// 重命名只在原设备目录内
	if !s.Rename(a.ID, "改名.wav") {
		t.Fatal("rename failed")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(fullA), "改名.wav")); err != nil {
		t.Fatalf("renamed file not in dev-a dir: %v", err)
	}
	// 删除一台的不影响另一台
	if !s.Delete(b.ID) {
		t.Fatal("delete b failed")
	}
	if _, _, ok := s.Get(shot.ID); !ok {
		t.Fatal("dev-b screenshot wrongly deleted")
	}
	// 非法 deviceId 拒绝，不落错目录
	if _, err := s.Save("../evil", "x.wav", "audio", "recording-device", "wav", strings.NewReader("z"), 1<<20); err == nil {
		t.Fatal("bad deviceId should fail")
	}
	if _, err := s.Save("recordings", "x.wav", "audio", "recording-device", "wav", strings.NewReader("z"), 1<<20); err == nil {
		t.Fatal("reserved deviceId should fail")
	}
}

func TestLegacyMixedMediaMigration(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mediaDir := filepath.Join(dir, "media")
	// 旧混放文件 + 截屏数据库索引（file_name=screenshots/...）
	for sub, name := range map[string]string{"recordings": "旧录音.wav", "camera": "old.jpg", "screenshots": "旧截屏.png"} {
		if err := os.MkdirAll(filepath.Join(mediaDir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mediaDir, sub, name), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DB().Exec(
		`INSERT INTO media(id,name,kind,source,ext,file_name,size,created_at) VALUES('shot1','旧截屏.png','photo','screenshot','png','screenshots/旧截屏.png',4,1)`); err != nil {
		t.Fatal(err)
	}
	s, err := New(mediaDir, filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	// 文件迁到 unknown/<sub>/，旧混放目录清空
	for sub, name := range map[string]string{"recordings": "旧录音.wav", "camera": "old.jpg", "screenshots": "旧截屏.png"} {
		if _, err := os.Stat(filepath.Join(mediaDir, "unknown", sub, name)); err != nil {
			t.Fatalf("migrated %s/%s missing: %v", sub, name, err)
		}
		if _, err := os.Stat(filepath.Join(mediaDir, sub, name)); !os.IsNotExist(err) {
			t.Fatalf("legacy %s/%s still exists", sub, name)
		}
	}
	// 旧直存 ID（recordings/<base>）仍可读，归属 unknown
	oldID := directID("recordings/旧录音.wav")
	it, full, ok := s.Get(oldID)
	if !ok || it.DeviceID != "unknown" || !strings.Contains(full, filepath.Join("unknown", "recordings")) {
		t.Fatalf("legacy id get it=%+v full=%s ok=%v", it, full, ok)
	}
	// 截屏索引 file_name 已更新、列表可见
	shot, _, ok := s.Get("shot1")
	if !ok || shot.DeviceID != "unknown" || shot.FileName != "unknown/screenshots/旧截屏.png" {
		t.Fatalf("shot=%+v ok=%v", shot, ok)
	}
	if got := s.ListKind("audio"); len(got) != 1 || got[0].DeviceID != "unknown" {
		t.Fatalf("audio list=%+v", got)
	}
	// 截屏文件夹归录屏页：相机列表只剩相机文件，录屏列表含旧截屏。
	if got := s.List("camera"); len(got) != 1 || got[0].Name != "old.jpg" {
		t.Fatalf("camera list=%+v", got)
	}
	if got := s.List("screen-recording"); len(got) != 1 || got[0].Source != "screenshot" || got[0].Name != "旧截屏.png" {
		t.Fatalf("screen-recording list=%+v", got)
	}
	// 旧 ID 删除删的是迁移后的文件
	if !s.Delete(oldID) {
		t.Fatal("legacy delete failed")
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "unknown", "recordings", "旧录音.wav")); !os.IsNotExist(err) {
		t.Fatal("migrated file not deleted via legacy id")
	}
}

// 内存预览过期由 sweep 主动释放；额度占满后新预览走 tmp 不进内存。
func TestMemPreviewSweepAndCap(t *testing.T) {
	s := newTestStore(t)
	big := bytes.Repeat([]byte("h"), 100000)
	it, err := s.SaveSized("dev-1", "a.jpg", "photo", "gallery", "jpg", bytes.NewReader(big), int64(len(big)))
	if err != nil {
		t.Fatal(err)
	}
	// 精确拷贝：cap 只许 size class 取整余量，不许 ReadAll 翻倍容量
	if _, data, ok := s.GetMem(it.ID); !ok || cap(data) > len(data)+4096 {
		t.Fatalf("内存预览应存在且 cap≈len，ok=%v cap=%d len=%d", ok, cap(data), len(data))
	}
	// 回拨过期后 sweep 释放
	s.memMu.Lock()
	m := s.mem[it.ID]
	m.at = m.at.Add(-memPreviewTTL - time.Minute)
	s.mem[it.ID] = m
	s.memMu.Unlock()
	if freed := s.sweepMemExpired(time.Now()); freed != int64(len(big)) {
		t.Fatalf("sweep 应释放 %d 字节，实际 %d", len(big), freed)
	}
	if _, _, ok := s.GetMem(it.ID); ok {
		t.Fatal("过期预览应已释放")
	}
	// 额度占满：已知大小超过可用额度直接落 tmp
	s.memMu.Lock()
	s.mem["m_fill"] = memItem{data: make([]byte, memPreviewCap), at: time.Now()}
	s.memBytes = memPreviewCap
	s.memMu.Unlock()
	it2, err := s.SaveSized("dev-1", "b.jpg", "photo", "gallery", "jpg", strings.NewReader("world"), 5)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(it2.ID, "m_") {
		t.Fatal("额度占满时预览不应再进内存")
	}
	if _, full, ok := s.Get(it2.ID); !ok || !strings.Contains(full, "preview-") {
		t.Fatalf("额度占满应落 tmp 预览，full=%s ok=%v", full, ok)
	}
}

// 录屏成品落新建的 screen-recordings 持久化子目录，MP4/GIF 均可列表/读取/删除。
func TestScreenRecordingStoredInOwnSubdir(t *testing.T) {
	s := newTestStore(t)
	mp4, err := s.Save("dev-1", "录屏-a.mp4", "video", "screen-recording", "mp4", strings.NewReader("mp4data"), 1<<20)
	if err != nil {
		t.Fatalf("save mp4: %v", err)
	}
	gif, err := s.Save("dev-1", "录屏-b.gif", "photo", "screen-recording", "gif", strings.NewReader("gifdata"), 1<<20)
	if err != nil {
		t.Fatalf("save gif: %v", err)
	}
	for _, it := range []Item{mp4, gif} {
		_, full, ok := s.Get(it.ID)
		if !ok {
			t.Fatalf("get %s failed", it.ID)
		}
		if !strings.Contains(full, string(filepath.Separator)+"screen-recordings"+string(filepath.Separator)) {
			t.Fatalf("path = %s, want screen-recordings subdir", full)
		}
		if it.DeviceID != "dev-1" {
			t.Fatalf("device = %q", it.DeviceID)
		}
	}
	// 截屏落 screenshots 目录、归录屏页列表，相机列表不含截屏。
	shot, err := s.Save("dev-1", "截屏-a.jpg", "photo", "screenshot", "jpg", strings.NewReader("jpgdata"), 1<<20)
	if err != nil {
		t.Fatalf("save screenshot: %v", err)
	}
	if _, full, ok := s.Get(shot.ID); !ok || !strings.Contains(full, string(filepath.Separator)+"screenshots"+string(filepath.Separator)) {
		t.Fatalf("screenshot path = %s ok=%v", full, ok)
	}
	if list := s.List("screen-recording"); len(list) != 3 {
		t.Fatalf("list = %+v", list)
	}
	if list := s.List("camera"); len(list) != 0 {
		t.Fatalf("camera list should exclude screenshot: %+v", list)
	}
	if !s.Delete(mp4.ID) || len(s.List("screen-recording")) != 2 {
		t.Fatal("delete failed")
	}
}
