package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"os"
	"path/filepath"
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
	// 内存条目闲置超过 memIdleTTL 后自动落 tmp 文件释放内存（见 janitor）：
	// 装完/传完的包不再无限期钉住常驻内存，落盘后重试/再下载走 Open 的
	// tmp 回退照常可用，删推送记录时 Remove 一并清掉。
	mu             sync.Mutex
	mem            map[string]*memEntry
	memBytes       int64
	janitorRunning bool
}

type memEntry struct {
	data    []byte
	lastUse time.Time
}

const (
	// memRelayCap 内存中转总量上限：只是内存分界（不是文件大小上限），
	// 超限走 tmp 流式兜底。常驻回收靠 memIdleTTL 闲置落盘释放，
	// 不靠调低上限——上限调低只会让大包更早落盘、拖慢中转。
	memRelayCap = 512 << 20
	// memIdleTTL 内存条目闲置落盘阈值：下载/安装一般几分钟内完成，
	// 10 分钟没再被读就转 tmp，内存还给系统。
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

// SaveTemp 中转文件存内存（服务端只是中转），用完由调用方 Remove 清理。
// 流式读取：先在内存阈值内累积，超过后转临时文件继续流式写并算摘要，
// 总大小不限、内存有界；最终能放进内存限额的才留内存，其余留 tmp。
func (s *Store) SaveTemp(r io.Reader) (sha string, size int64, err error) {
	const memThreshold = 64 << 20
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
		// 精确拷贝再钉进内存表：bytes.Buffer 翻倍扩容，buf.Bytes() 的
		// cap 可达 len 两倍，直接存会把多余容量一并常驻。
		data := make([]byte, buf.Len())
		copy(data, buf.Bytes())
		buf.Reset()
		s.mu.Lock()
		if s.memBytes+int64(len(data)) <= memRelayCap {
			if s.mem == nil {
				s.mem = map[string]*memEntry{}
			}
			if old, ok := s.mem[sha]; ok {
				s.memBytes -= int64(len(old.data))
			}
			s.mem[sha] = &memEntry{data: data, lastUse: time.Now()}
			s.memBytes += int64(len(data))
			s.ensureJanitorLocked()
			s.mu.Unlock()
			return sha, size, nil
		}
		s.mu.Unlock()
		dir := s.tmpDir
		if err := ensureDir(dir); err != nil {
			return "", 0, err
		}
		return s.save(bytes.NewReader(data), dir)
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
		s.spillIdle(time.Now())
		s.mu.Lock()
		if len(s.mem) == 0 {
			s.janitorRunning = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// spillIdle 把闲置超时的内存条目落到 tmp/<sha> 后释放内存：内容不丢，
// 之后下载/重试走 Open 的 tmp 回退；落盘失败保留内存条目下轮再试。
func (s *Store) spillIdle(now time.Time) int {
	type cand struct {
		sha string
		e   *memEntry
	}
	s.mu.Lock()
	var cands []cand
	for sha, e := range s.mem {
		if now.Sub(e.lastUse) > memIdleTTL {
			cands = append(cands, cand{sha, e})
		}
	}
	s.mu.Unlock()
	n := 0
	for _, c := range cands {
		if _, _, err := s.save(bytes.NewReader(c.e.data), s.tmpDir); err != nil {
			log.Printf("[制品] 闲置内存制品落盘失败，保留内存下轮重试 sha=%s: %v", c.sha, err)
			continue
		}
		s.mu.Lock()
		// 落盘期间可能被重新读过/被同 sha 新内容覆盖：只删仍是
		// 同一条目且仍闲置超时的，刚被读的留内存（tmp 已有副本，
		// 下轮闲置再删内存即可，Remove 时两处一并清）。
		if cur, ok := s.mem[c.sha]; ok && cur == c.e && now.Sub(cur.lastUse) > memIdleTTL {
			delete(s.mem, c.sha)
			s.memBytes -= int64(len(c.e.data))
			n++
		}
		s.mu.Unlock()
	}
	if n > 0 {
		log.Printf("[制品] %d 个闲置内存制品已转临时文件，释放内存", n)
	}
	return n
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
	if err = tmp.Close(); err != nil {
		return "", 0, err
	}
	sha = hex.EncodeToString(h.Sum(nil))
	if err = os.Rename(tmpName, filepath.Join(dir, sha)); err != nil {
		return "", 0, err
	}
	return sha, size, nil
}

// Remove 删除制品文件（持久目录与统一临时目录都清）。
func (s *Store) Remove(sha string) {
	s.mu.Lock()
	if e, ok := s.mem[sha]; ok {
		s.memBytes -= int64(len(e.data))
		delete(s.mem, sha)
	}
	s.mu.Unlock()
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
