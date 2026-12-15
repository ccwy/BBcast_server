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
//
// 记录可一键更换为该证书（走 Rotate 同一流程：热加载+过渡链下发），也可打包下载证书+私钥。
// maxCertRecords 证书记录上限：每条记录都持久化一份私钥，无上限生成/上传可把磁盘与内存撑爆。
const maxCertRecords = 128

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
	p.deletedRecords = map[string]bool{}
	root := filepath.Join(p.dir, "records")
	// 已删除记录的指纹墓碑：当前/历史/待更换证书启动时会自动登记，
	// 没有墓碑的话删掉的历史记录重启后会重新出现在列表里。
	// 墓碑只存指纹不存证书/私钥；history 过渡链本身保留，不影响离线换证。
	if b, err := os.ReadFile(filepath.Join(root, "deleted.json")); err == nil {
		var fps []string
		if json.Unmarshal(b, &fps) == nil {
			for _, fp := range fps {
				if ValidFingerprint(fp) {
					p.deletedRecords[fp] = true
				}
			}
		}
	}
	if !isSymlink(root) {
		if entries, err := os.ReadDir(root); err == nil {
			names := []string{}
			for _, e := range entries {
				if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			if len(names) > maxCertRecords {
				names = names[len(names)-maxCertRecords:]
			}
			for _, name := range names {
				dir := filepath.Join(root, name)
				m, err := loadMaterial(dir, false)
				if err != nil || recordDirName(m.fingerprint) != name || p.deletedRecords[m.fingerprint] {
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
	if p.deletedRecords[m.fingerprint] {
		if source == "existing" {
			// 启动自动登记不复活用户已删除的记录；但当前证书必须有记录（不可删）。
			if m.fingerprint != p.cur.fingerprint {
				return
			}
		}
		// 重新生成/上传同一证书视为用户主动恢复，清掉墓碑。
		delete(p.deletedRecords, m.fingerprint)
		if err := p.persistDeletedRecordsLocked(); err != nil {
			log.Printf("[证书] 清除已删除记录标记失败: %v", err)
		}
	}
	if e, ok := p.records[m.fingerprint]; ok {
		if everUsed && !e.meta.EverUsed {
			e.meta.EverUsed = true
			p.persistRecordLocked(e)
		}
		return
	}
	if len(p.records) >= maxCertRecords && m.fingerprint != p.cur.fingerprint {
		// 上限兜底（生成/上传已在入口拒绝）：启动自动登记的历史记录超限时跳过登记，
		// history 过渡链本身不受影响；不静默删除用户已有记录。
		log.Printf("[证书] 证书记录已达上限 %d 条，跳过登记指纹=%s", maxCertRecords, m.fingerprint)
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

// persistDeletedRecordsLocked 原子写已删除记录指纹墓碑（records/deleted.json，0600）。
func (p *PKI) persistDeletedRecordsLocked() error {
	root := filepath.Join(p.dir, "records")
	if err := ensureSecureDir(root); err != nil {
		return err
	}
	fps := make([]string, 0, len(p.deletedRecords))
	for fp := range p.deletedRecords {
		fps = append(fps, fp)
	}
	sort.Strings(fps)
	b, err := json.Marshal(fps)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(root, "deleted.json"), b, 0o600)
}

// DeleteRecord 删除一条证书记录（records/<指纹hex>/ 证书+私钥+meta）。
// 使用中不可删；待更换证书与该记录相同时一并清掉 pending，避免删后仍能点更换生效；
// 历史证书只删记录不删 history 过渡链，离线已入网设备仍可凭链换证，
// 指纹墓碑保证重启后不被自动登记复活。
func (p *PKI) DeleteRecord(fingerprint string) error {
	if !ValidFingerprint(fingerprint) {
		return fmt.Errorf("证书指纹不合法")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if fingerprint == p.cur.fingerprint {
		return fmt.Errorf("使用中的证书不能删除")
	}
	if _, ok := p.records[fingerprint]; !ok {
		return fmt.Errorf("证书记录不存在")
	}
	if p.pending != nil && p.pending.fingerprint == fingerprint {
		if err := os.RemoveAll(filepath.Join(p.dir, "pending")); err != nil {
			return fmt.Errorf("删除待更换证书失败: %w", err)
		}
		p.pending = nil
	}
	if p.deletedRecords == nil {
		p.deletedRecords = map[string]bool{}
	}
	// 墓碑防无界增长：超过 1024 条时只保留仍可能被自动登记复活的
	// （当前/待更换/history 中）指纹，其余墓碑对应的记录已删且不会再出现。
	if len(p.deletedRecords) >= 1024 {
		keep := map[string]bool{p.cur.fingerprint: true, fingerprint: true}
		if p.pending != nil {
			keep[p.pending.fingerprint] = true
		}
		for _, m := range p.history {
			keep[m.fingerprint] = true
		}
		for fp := range p.deletedRecords {
			if !keep[fp] {
				delete(p.deletedRecords, fp)
			}
		}
	}
	p.deletedRecords[fingerprint] = true
	if err := p.persistDeletedRecordsLocked(); err != nil {
		delete(p.deletedRecords, fingerprint)
		return fmt.Errorf("保存已删除记录标记失败: %w", err)
	}
	dir := filepath.Join(p.dir, "records", recordDirName(fingerprint))
	if err := os.RemoveAll(dir); err != nil {
		// 墓碑已落盘，重启也不会复活；内存同步移除，目录残留靠墓碑屏蔽。
		delete(p.records, fingerprint)
		return fmt.Errorf("删除证书记录文件失败: %w", err)
	}
	delete(p.records, fingerprint)
	log.Printf("[证书] 已删除证书记录 指纹=%s", fingerprint)
	return nil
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
