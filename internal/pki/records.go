package pki

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 证书记录：前端生成/上传的证书+私钥持久化保存在 certs/records/<指纹hex>/，
// meta.json 记录生成时间/来源/是否使用过。状态由当前证书指纹与 meta 推导：
//   - unused：生成/上传后从未更换生效
//   - in_use：当前正在使用
//   - used：曾经使用、已被更换（前端显示「已使用」）
// 记录可一键更换为该证书（走 Rotate 同一流程：热加载+过渡链下发），也可打包下载证书+私钥。
type recordMeta struct {
	CreatedAt  int64  `json:"createdAt"`
	Source     string `json:"source"` // generated / uploaded / existing
	EverUsed   bool   `json:"everUsed"`
	UsedAt     int64  `json:"usedAt,omitempty"`
	ReplacedAt int64  `json:"replacedAt,omitempty"`
}

type recordEntry struct {
	m    *material
	meta recordMeta
}

// Record 证书记录摘要，供前端列表展示。
type Record struct {
	*Info
	CreatedAt  int64  `json:"createdAt"`
	Source     string `json:"source"`
	Status     string `json:"status"` // unused / in_use / used
	UsedAt     int64  `json:"usedAt,omitempty"`
	ReplacedAt int64  `json:"replacedAt,omitempty"`
}

func recordDirName(fingerprint string) string {
	return strings.ToLower(strings.ReplaceAll(fingerprint, ":", ""))
}

// loadRecordsLocked 启动时加载 records/ 并把当前/历史/待更换证书登记为记录
// （旧版本生成的证书没有记录，靠这一步补齐；写失败只记日志不阻断启动）。
// 调用方：Ensure（尚无并发）或持有写锁。
func (p *PKI) loadRecordsLocked() {
	p.records = map[string]*recordEntry{}
	root := filepath.Join(p.dir, "records")
	if !isSymlink(root) {
		if entries, err := os.ReadDir(root); err == nil {
			names := []string{}
			for _, e := range entries {
				if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			if len(names) > maxScanFiles {
				names = names[len(names)-maxScanFiles:]
			}
			for _, name := range names {
				dir := filepath.Join(root, name)
				m, err := loadMaterial(dir, false)
				if err != nil || recordDirName(m.fingerprint) != name {
					continue
				}
				meta := recordMeta{Source: "existing"}
				if b, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
					_ = json.Unmarshal(b, &meta)
				}
				if meta.CreatedAt == 0 {
					meta.CreatedAt = fileModMilli(m.certPath)
				}
				chmodDir0700(dir)
				chmodKey0600(m.keyPath)
				p.records[m.fingerprint] = &recordEntry{m: m, meta: meta}
			}
		}
	}
	now := time.Now().UnixMilli()
	// 历史证书必然使用过且已被更换；当前使用中；待更换未使用（除非与历史/当前同指纹）。
	for _, m := range p.history {
		p.registerRecordLocked(m, "existing", true, now)
	}
	p.registerRecordLocked(p.cur, "existing", true, now)
	if p.pending != nil {
		p.registerRecordLocked(p.pending, "existing", false, now)
	}
	if e, ok := p.records[p.cur.fingerprint]; ok {
		e.meta.EverUsed = true
		e.meta.ReplacedAt = 0
		if e.meta.UsedAt == 0 {
			e.meta.UsedAt = e.meta.CreatedAt
		}
		p.persistRecordLocked(e)
	}
}

func fileModMilli(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime().UnixMilli()
	}
	return time.Now().UnixMilli()
}

// registerRecordLocked 登记一条记录并持久化证书+私钥+meta；已存在则只补使用标记。
// 写失败记日志返回（记录是增强功能，不阻断生成/更换主流程，但前端列表可能缺该条）。
func (p *PKI) registerRecordLocked(m *material, source string, everUsed bool, now int64) {
	if p.records == nil {
		p.records = map[string]*recordEntry{}
	}
	if e, ok := p.records[m.fingerprint]; ok {
		if everUsed && !e.meta.EverUsed {
			e.meta.EverUsed = true
			p.persistRecordLocked(e)
		}
		return
	}
	created := now
	if source == "existing" && m.certPath != "" {
		created = fileModMilli(m.certPath)
	}
	e := &recordEntry{m: m, meta: recordMeta{CreatedAt: created, Source: source, EverUsed: everUsed}}
	if everUsed {
		e.meta.UsedAt = created
	}
	p.records[m.fingerprint] = e
	p.persistRecordLocked(e)
}

// persistRecordLocked 把记录的证书+私钥+meta 原子写 records/<指纹hex>/（目录0700、私钥0600）。
func (p *PKI) persistRecordLocked(e *recordEntry) {
	root := filepath.Join(p.dir, "records")
	if err := ensureSecureDir(root); err != nil {
		log.Printf("[证书] 保存证书记录失败: %v", err)
		return
	}
	dir := filepath.Join(root, recordDirName(e.m.fingerprint))
	if err := ensureSecureDir(dir); err != nil {
		log.Printf("[证书] 保存证书记录失败: %v", err)
		return
	}
	if err := writeFileAtomic(filepath.Join(dir, "server.crt"), e.m.certPEM, 0o644); err != nil {
		log.Printf("[证书] 保存证书记录失败: %v", err)
		return
	}
	if err := writeFileAtomic(filepath.Join(dir, "server.key"), e.m.keyPEM, 0o600); err != nil {
		log.Printf("[证书] 保存证书记录失败: %v", err)
		return
	}
	b, err := json.Marshal(e.meta)
	if err != nil {
		return
	}
	if err := writeFileAtomic(filepath.Join(dir, "meta.json"), b, 0o600); err != nil {
		log.Printf("[证书] 保存证书记录 meta 失败: %v", err)
	}
}

// Records 证书记录列表（生成时间倒序），状态按当前指纹推导。
func (p *PKI) Records() []Record {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Record, 0, len(p.records))
	for _, e := range p.records {
		status := "unused"
		switch {
		case e.m.fingerprint == p.cur.fingerprint:
			status = "in_use"
		case e.meta.EverUsed:
			status = "used"
		}
		out = append(out, Record{
			Info: e.m.info(), CreatedAt: e.meta.CreatedAt, Source: e.meta.Source,
			Status: status, UsedAt: e.meta.UsedAt, ReplacedAt: e.meta.ReplacedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].Fingerprint < out[j].Fingerprint
	})
	return out
}

// Bundle 返回要打包下载的证书+私钥 PEM。which=current/pending/record，
// record 时 fingerprint 必须为标准指纹格式且记录存在。
func (p *PKI) Bundle(which, fingerprint string) (certPEM, keyPEM []byte, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var m *material
	switch which {
	case "current":
		m = p.cur
	case "pending":
		m = p.pending
	case "record":
		if !ValidFingerprint(fingerprint) {
			return nil, nil, false
		}
		if e, exists := p.records[fingerprint]; exists {
			m = e.m
		}
	default:
		return nil, nil, false
	}
	if m == nil || len(m.certPEM) == 0 || len(m.keyPEM) == 0 {
		return nil, nil, false
	}
	return append([]byte(nil), m.certPEM...), append([]byte(nil), m.keyPEM...), true
}

// RotateToRecord 更换为记录中的证书：校验有效期后设为 pending 走 Rotate 同一流程
// （旧证书入 history 过渡链、热加载、返回过渡链供 WSS 下发）。
func (p *PKI) RotateToRecord(fingerprint string) ([]Step, error) {
	if !ValidFingerprint(fingerprint) {
		return nil, fmt.Errorf("证书指纹不合法")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.records[fingerprint]
	if !ok {
		return nil, fmt.Errorf("证书记录不存在")
	}
	if fingerprint == p.cur.fingerprint {
		return nil, fmt.Errorf("该证书正在使用中，无需更换")
	}
	now := time.Now()
	if now.Before(e.m.cert.NotBefore) {
		return nil, fmt.Errorf("该证书尚未生效（生效时间 %s）", e.m.cert.NotBefore.Format("2006-01-02 15:04"))
	}
	if now.After(e.m.cert.NotAfter) {
		return nil, fmt.Errorf("该证书已过期（到期时间 %s），不能更换使用", e.m.cert.NotAfter.Format("2006-01-02 15:04"))
	}
	if err := p.writePendingLocked(e.m); err != nil {
		return nil, err
	}
	return p.rotateLocked()
}

// markRotatedLocked Rotate 成功后更新记录使用状态：旧的标已使用被更换，新的标使用中。
func (p *PKI) markRotatedLocked(oldFP, newFP string) {
	now := time.Now().UnixMilli()
	if e, ok := p.records[oldFP]; ok {
		e.meta.EverUsed = true
		e.meta.ReplacedAt = now
		p.persistRecordLocked(e)
	}
	if e, ok := p.records[newFP]; ok {
		e.meta.EverUsed = true
		e.meta.UsedAt = now
		e.meta.ReplacedAt = 0
		p.persistRecordLocked(e)
	}
}
