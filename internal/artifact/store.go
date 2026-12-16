package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"
)

type Store struct {
	// dir 持久制品目录 <data>/artifacts：仅离线排队/跨重启补发的推送包落这里，懒创建。
	dir string
	// tmpDir 统一临时目录 <data>/tmp：在线推送/中转超内存阈值时落这里，懒创建。
	tmpDir string

	// mem 中转文件内存存储：服务端只是中转不是存储，上传/下载中转优先内存。
	// 内存总量限额只是内存分界（不是文件大小上限），超限走 tmp 流式兜底。
	// 内存条目落 tmp 释放内存的时机（见 janitor/SpillNow/SpillAt）：
	// 推送安装成功立即落盘；安装失败保留到失败后 10 分钟（重试窗口）
	// 再落盘；未点安装（下发后无终态）同样 10 分钟超时落盘（Retain
	// 设定明确时刻，下载读取不延长）；其余中转条目闲置超过
	// memIdleTTL 落盘兜底，不无限期钉住常驻内存。落盘后重试/再下载
	// 走 Open 的 tmp 回退照常
	// 可用，删推送记录时 Remove 一并清掉。
	mu             sync.Mutex
	mem            map[string]*memEntry
	memBytes       int64
	janitorRunning bool
}

type memEntry struct {
	data    []byte
	lastUse time.Time
	// spillAt 非零时按此时刻落盘（安装失败的重试窗口到期），
	// 不受 lastUse 闲置计时影响；零值走闲置兜底。
	spillAt time.Time
}

const (
	// memRelayCap 内存中转总量上限：只是内存分界（不是文件大小上限），
	// 超限走 tmp 流式兜底。常驻回收靠 memIdleTTL 闲置落盘释放，
	// 不靠调低上限——上限调低只会让大包更早落盘、拖慢中转。
	memRelayCap = 512 << 20
	// memIdleTTL 内存条目保留/闲置落盘阈值 10 分钟：推送下发 Retain
	// 设定明确到期时刻（未点安装超时落 tmp，下载读取不延长）；
	// 无明确时刻的中转条目 10 分钟没再被读闲置落盘兜底。
	memIdleTTL = 10 * time.Minute
)

// New 只登记目录不预建：artifacts/tmp 都在首次真正写入时懒创建（0700）。
func New(dir, tmpDir string) (*Store, error) {
	return &Store{dir: dir, tmpDir: tmpDir}, nil
}

// ensureDir 懒创建目录并收紧 0700；已存在目录一并收紧（符号链接不 chmod 目标）。
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(dir, 0o700)
	}
	return nil
}

func (s *Store) Save(r io.Reader) (sha string, size int64, err error) {
	return s.save(r, s.dir)
}

// memThreshold SaveTemp 内存累积阈值：超过转 tmp 流式写，总大小不限。
const memThreshold = 64 << 20

// SaveTemp 中转文件存内存（服务端只是中转），用完由调用方 Remove 清理。
func (s *Store) SaveTemp(r io.Reader) (sha string, size int64, err error) {
	return s.SaveTempSized(r, readerSizeHint(r))
}

// readerSizeHint 从 *os.File / bytes.Reader 等已知长度的 reader 取大小，
// 未知返回 -1。已知大小时精确分配一次读完：旧实现 bytes.Buffer 翻倍
// 扩容（49MB 包 cap 涨到 64MB）再精确拷贝一份钉内存表，峰值多份拷贝
// 叠加 Go 堆目标翻倍，RSS 能涨到包大小的 3-4 倍。
func readerSizeHint(r io.Reader) int64 {
	if f, ok := r.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
			// 从当前偏移算剩余，避免已读一部分时高估。
			if off, err := f.Seek(0, io.SeekCurrent); err == nil && fi.Size() >= off {
				return fi.Size() - off
			}
			return fi.Size()
		}
		return -1
	}
	if lr, ok := r.(interface{ Len() int }); ok {
		return int64(lr.Len())
	}
	return -1
}

// SaveTempSized 同 SaveTemp，sizeHint 为预期大小（HTTP ContentLength，
// 未知传 -1）：已知且不超阈值时精确分配、单份拷贝进内存表；超阈值
// 直接流式落 tmp，不先在内存里攒满阈值再转。
func (s *Store) SaveTempSized(r io.Reader, sizeHint int64) (sha string, size int64, err error) {
	if sizeHint > memThreshold {
		return s.save(r, s.tmpDir)
	}
	if sizeHint >= 0 {
		data := make([]byte, sizeHint)
		n, rerr := io.ReadFull(r, data)
		if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
			return "", 0, rerr
		}
		data = data[:n]
		// hint 小于实际（ContentLength 不可信/分块续传）：剩余部分
		// 走通用路径拼回，不静默截断。实际多出的字节同样受阈值管。
		rest, rerr := io.ReadAll(io.LimitReader(r, memThreshold+1))
		if rerr != nil {
			return "", 0, rerr
		}
		if len(rest) > 0 {
			if int64(len(data))+int64(len(rest)) > memThreshold {
				return s.save(io.MultiReader(bytes.NewReader(data), bytes.NewReader(rest), r), s.tmpDir)
			}
			data = append(data, rest...)
		}
		sum := sha256.Sum256(data)
		return s.storeMem(hex.EncodeToString(sum[:]), data)
	}
	var buf bytes.Buffer
	h := sha256.New()
	var tmp *os.File
	var tmpName string
	cleanup := func() {
		if tmp != nil {
			tmp.Close()
		}
		if tmpName != "" {
			os.Remove(tmpName)
		}
	}
	chunk := make([]byte, 256<<10)
	for {
		n, rerr := r.Read(chunk)
		if n > 0 {
			h.Write(chunk[:n])
			size += int64(n)
			if tmp == nil && size > memThreshold {
				dir := s.tmpDir
				if err := ensureDir(dir); err != nil {
					return "", 0, err
				}
				tmp, err = os.CreateTemp(dir, "upload-*")
				if err != nil {
					return "", 0, err
				}
				tmpName = tmp.Name()
				if _, err := tmp.Write(buf.Bytes()); err != nil {
					cleanup()
					return "", 0, err
				}
				buf.Reset()
			}
			if tmp != nil {
				if _, err := tmp.Write(chunk[:n]); err != nil {
					cleanup()
					return "", 0, err
				}
			} else {
				buf.Write(chunk[:n])
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cleanup()
			return "", 0, rerr
		}
	}
	sha = hex.EncodeToString(h.Sum(nil))
	if tmp == nil {
		// cap 与 len 接近时直接钉 buf 底层数组，省一次整包拷贝；
		// 翻倍扩容余量大时才精确拷贝，避免多余容量常驻。
		data := buf.Bytes()
		if buf.Cap()-buf.Len() > max(1<<20, buf.Len()/8) {
			exact := make([]byte, buf.Len())
			copy(exact, data)
			data = exact
		}
		return s.storeMem(sha, data)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", 0, err
	}
	tmp = nil
	dest := filepath.Join(s.tmpDir, sha)
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return "", 0, err
	}
	return sha, size, nil
}

// storeMem 把已在内存的整包登记进内存表；总量超 memRelayCap 时
// 流式落 tmp（data 随之可被 GC），不把上限当文件大小上限拒绝。
func (s *Store) storeMem(sha string, data []byte) (string, int64, error) {
	size := int64(len(data))
	s.mu.Lock()
	if s.memBytes+size <= memRelayCap {
		if s.mem == nil {
			s.mem = map[string]*memEntry{}
		}
		if old, ok := s.mem[sha]; ok {
			s.memBytes -= int64(len(old.data))
		}
		s.mem[sha] = &memEntry{data: data, lastUse: time.Now()}
		s.memBytes += size
		s.ensureJanitorLocked()
		s.mu.Unlock()
		return sha, size, nil
	}
	s.mu.Unlock()
	return s.save(bytes.NewReader(data), s.tmpDir)
}

// AdoptLocalFile 接管磁盘上已有的文件（如 client-apk 升级包）作为中转
// 制品：流式算 sha 后硬链接到 tmp/<sha>，整包不进内存——升级包本来
// 就在磁盘上，再读进内存中转只会让 RSS 涨一个包大小且钉住到安装
// 终态。硬链接与源文件同 inode：源被新下载 rename 替换不影响已链接的
// 旧包内容，Remove 只删链接不伤源。跨文件系统硬链接失败时流式
// 复制落 tmp，内存仍有界。落 tmp 后下载走 Open 回退、重新推送照常，
// 服务端重启后 tmp 还在则包仍可用（比内存制品更耐久）。
func (s *Store) AdoptLocalFile(path string) (sha string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	size, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return "", 0, err
	}
	sha = hex.EncodeToString(h.Sum(nil))
	if err := ensureDir(s.tmpDir); err != nil {
		return "", 0, err
	}
	dest := filepath.Join(s.tmpDir, sha)
	if filepath.Clean(path) == filepath.Clean(dest) {
		return sha, size, nil
	}
	// 同 sha 已有 tmp 本体（同包重复推送/此前落盘）直接复用。
	if fi, err := os.Stat(dest); err == nil && fi.Size() == size {
		return sha, size, nil
	}
	_ = os.Remove(dest)
	if err := os.Link(path, dest); err == nil {
		return sha, size, nil
	}
	src, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer src.Close()
	return s.save(src, s.tmpDir)
}

// AdoptTempPath 接管已流式写好的临时文件（分片上传合并文件）：流式算
// sha 后改名到 tmp/<sha>，不整包读进内存。调用方不再删源路径。
func (s *Store) AdoptTempPath(path string) (sha string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	size, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return "", 0, err
	}
	sha = hex.EncodeToString(h.Sum(nil))
	return s.AdoptTempFile(path, sha, size)
}

// AdoptTempFile 接管已流式写好的临时文件作为中转制品：直接改名到统一临时目录 <data>/tmp/<sha>，
// 不整文件读进内存。sha/size 由调用方在写入时同步计算。
func (s *Store) AdoptTempFile(path, sha string, size int64) (string, int64, error) {
	dir := s.tmpDir
	if err := ensureDir(dir); err != nil {
		return "", 0, err
	}
	dest := filepath.Join(dir, sha)
	if filepath.Clean(path) != filepath.Clean(dest) {
		if err := os.Rename(path, dest); err != nil {
			// 跨文件系统改名失败时流式复制兜底，仍不整文件进内存。
			src, e := os.Open(path)
			if e != nil {
				return "", 0, err
			}
			_, _, e = s.save(src, dir)
			src.Close()
			if e != nil {
				return "", 0, e
			}
			os.Remove(path)
		}
	}
	return sha, size, nil
}

// OpenMem 返回内存中转内容，并刷新闲置计时（下载中的包不被落盘回收）。
func (s *Store) OpenMem(sha string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.mem[sha]
	if !ok {
		return nil, false
	}
	e.lastUse = time.Now()
	return e.data, true
}

// ensureJanitorLocked 内存表非空时保证闲置回收协程在跑；表空后协程
// 自行退出，下次存入再启动，不常驻空转。调用方须持有 s.mu。
func (s *Store) ensureJanitorLocked() {
	if s.janitorRunning {
		return
	}
	s.janitorRunning = true
	go s.janitor()
}

func (s *Store) janitor() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for range t.C {
		s.spillDue(time.Now())
		s.mu.Lock()
		if len(s.mem) == 0 {
			s.janitorRunning = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// spillDue 把到期内存条目落到 tmp/<sha> 后释放内存：内容不丢，
// 之后下载/重试走 Open 的 tmp 回退；落盘失败保留内存条目下轮再试。
func (s *Store) spillDue(now time.Time) int {
	type cand struct {
		sha string
		e   *memEntry
	}
	s.mu.Lock()
	var cands []cand
	for sha, e := range s.mem {
		if spillDueAt(e, now) {
			cands = append(cands, cand{sha, e})
		}
	}
	s.mu.Unlock()
	n := 0
	var freed int64
	for _, c := range cands {
		if f := s.spillOne(c.sha, c.e, now); f > 0 {
			n++
			freed += f
		}
	}
	// 按本轮合计判定：三个十几 MB 的失败包单包都够不到旧 32MB
	// 阈值，合计 40MB 却没人触发归还，堆页一直计入 RSS。
	releaseHeapIfLarge(freed)
	if n > 0 {
		log.Printf("[制品] %d 个内存制品已转临时文件，释放内存", n)
	}
	return n
}

// spillDueAt 条目是否到期落盘：spillAt 已设按其时刻（失败重试窗口），
// 未设按闲置兜底。调用方须持有 s.mu 或条目未被并发改（spillAt 只在锁内写）。
func spillDueAt(e *memEntry, now time.Time) bool {
	if !e.spillAt.IsZero() {
		return !now.Before(e.spillAt)
	}
	return now.Sub(e.lastUse) > memIdleTTL
}

// spillOne 把一个内存条目落 tmp 后删内存条目。now 非零时落盘前按
// now 复查到期（期间被读/被 Retain 的不落）；now 零值强制落盘
// （SpillNow）。落盘期间条目被 Remove 的
// 删掉刚写的 tmp，不复活孤儿；被同 sha 新内容覆盖的保留 tmp
// （内容寻址同内容，新条目下轮到期删内存即可）。
// spillOne 返回释放的内存字节数，未落盘返回 0。
func (s *Store) spillOne(sha string, e *memEntry, now time.Time) int64 {
	if _, _, err := s.save(bytes.NewReader(e.data), s.tmpDir); err != nil {
		log.Printf("[制品] 内存制品落盘失败，保留内存下轮重试 sha=%s: %v", sha, err)
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.mem[sha]
	if !ok {
		_ = os.Remove(filepath.Join(s.tmpDir, sha))
		return 0
	}
	if cur != e {
		return 0
	}
	if !now.IsZero() && !spillDueAt(cur, now) {
		return 0
	}
	delete(s.mem, sha)
	s.memBytes -= int64(len(e.data))
	return int64(len(e.data))
}

// releaseHeapIfLarge 内存制品释放后主动归还堆：只删表项时 Go 堆页
// 靠后台 scavenger/janitor 最长约 1 分钟才降 RSS，面板上表现为装完
// 内存还高一截。8MB 以上值得强制一轮 GC（常见安装包量级），
// 小条目不打扰；批量落盘按合计调用。
func releaseHeapIfLarge(n int64) {
	if n >= 8<<20 {
		go debug.FreeOSMemory()
	}
}

// SpillNow 立即把内存条目落 tmp 释放内存（安装成功）：异步执行，
// 不堵设备会话读循环；条目不在内存（已落盘/持久化）时无操作。
func (s *Store) SpillNow(sha string) {
	s.mu.Lock()
	e, ok := s.mem[sha]
	s.mu.Unlock()
	if !ok {
		return
	}
	go func() {
		if freed := s.spillOne(sha, e, time.Time{}); freed > 0 {
			releaseHeapIfLarge(freed)
			log.Printf("[制品] 安装成功，内存制品已转临时文件释放内存 sha=%s", sha)
		}
	}()
}

// SpillAt 设定条目落盘时刻（安装失败保留重试窗口，到期 janitor 落盘，
// 精度约 1 分钟）；时刻已过则立即落盘。条目不在内存时无操作。
func (s *Store) SpillAt(sha string, at time.Time) {
	s.mu.Lock()
	e, ok := s.mem[sha]
	if ok {
		e.spillAt = at
		s.ensureJanitorLocked()
	}
	s.mu.Unlock()
	if ok && !time.Now().Before(at) {
		s.SpillNow(sha)
	}
}

// Retain 同包新推送/重试下发时保留内存 10 分钟：设定明确落盘时刻
// （覆盖此前失败窗口），客户端未点安装、无终态回报也到期转 tmp
// 释放内存；期间下载读取（OpenMem 刷新 lastUse）不延长。终态回报
// 后由 SpillNow/SpillAt 重新定释放时机。
func (s *Store) Retain(sha string) {
	s.mu.Lock()
	if e, ok := s.mem[sha]; ok {
		e.spillAt = time.Now().Add(memIdleTTL)
		e.lastUse = time.Now()
		s.ensureJanitorLocked()
	}
	s.mu.Unlock()
}

func (s *Store) save(r io.Reader, dir string) (sha string, size int64, err error) {
	if err := ensureDir(dir); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			os.Remove(tmpName)
		}
	}()
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		tmp.Close()
		return "", 0, err
	}
	// 落盘后丢页缓存：写过的页计入容器内存，包已在磁盘上不该
	// 再占面板内存。Sync 先刷脏页，FADV_DONTNEED 才丢得掉。
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return "", 0, err
	}
	dropPageCache(tmp)
	if err = tmp.Close(); err != nil {
		return "", 0, err
	}
	sha = hex.EncodeToString(h.Sum(nil))
	if err = os.Rename(tmpName, filepath.Join(dir, sha)); err != nil {
		return "", 0, err
	}
	return sha, size, nil
}

// DropPageCache 丢弃制品磁盘本体的页缓存（分片上传包本就在 tmp、
// 设备下载读过一遍，页缓存计入容器内存；终态后丢掉，失败重试
// 再读走磁盘，不影响可用性）。
func (s *Store) DropPageCache(sha string) {
	for _, path := range []string{s.Path(sha), filepath.Join(s.tmpDir, sha)} {
		if f, err := os.Open(path); err == nil {
			dropPageCache(f)
			f.Close()
		}
	}
}

// Remove 删除制品文件（持久目录与统一临时目录都清）。
func (s *Store) Remove(sha string) {
	s.mu.Lock()
	var freed int64
	if e, ok := s.mem[sha]; ok {
		freed = int64(len(e.data))
		s.memBytes -= freed
		delete(s.mem, sha)
	}
	s.mu.Unlock()
	releaseHeapIfLarge(freed)
	_ = os.Remove(s.Path(sha))
	_ = os.Remove(filepath.Join(s.tmpDir, sha))
}

func (s *Store) Path(sha string) string {
	return filepath.Join(s.dir, sha)
}

func (s *Store) Open(sha string) (*os.File, error) {
	f, err := os.Open(s.Path(sha))
	if err == nil {
		return f, nil
	}
	return os.Open(filepath.Join(s.tmpDir, sha))
}

func (s *Store) Exists(sha string) bool {
	// 内存中转制品同样算存在（只查磁盘会把未落盘的包误判丢失）；
	// 仅判定不刷新闲置计时，查存在不该把落盘回收无限推迟。
	s.mu.Lock()
	_, inMem := s.mem[sha]
	s.mu.Unlock()
	if inMem {
		return true
	}
	if _, err := os.Stat(s.Path(sha)); err == nil {
		return true
	}
	_, err := os.Stat(filepath.Join(s.tmpDir, sha))
	return err == nil
}

// LocalPath 返回制品在磁盘上的路径（持久目录优先，其次统一临时目录）；
// 内存制品或不存在时返回持久路径（调用方读不到即按无包名处理）。
func (s *Store) LocalPath(sha string) string {
	if _, err := os.Stat(s.Path(sha)); err == nil {
		return s.Path(sha)
	}
	return filepath.Join(s.tmpDir, sha)
}
