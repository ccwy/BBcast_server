package store

import (
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("打开库失败: %v", err)
	}
	return st
}

// 安装记录必须落库：重启（重新 Load）后还在，且能按设备查出来。
func TestPushPersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatalf("打开库失败: %v", err)
	}
	if err := st.CreateDevice(Device{ID: "dev-1", TenantID: "t1", Name: "客厅", PubKeyB64: "pk"}); err != nil {
		t.Fatalf("建设备失败: %v", err)
	}
	rec := PushRecord{ID: "push-1", TenantID: "t1", DeviceID: "dev-1", Name: "a.apk", Size: 123456, Status: PushQueued, Method: PushMethodADB, CreatedAt: time.Now()}
	if err := st.CreatePush(rec); err != nil {
		t.Fatalf("写安装记录失败: %v", err)
	}
	if err := st.UpdatePush("push-1", func(p *PushRecord) { p.Status = PushInstalled; p.Method = PushMethodRoot }); err != nil {
		t.Fatalf("更新安装记录失败: %v", err)
	}

	// 模拟服务重启：重新打开同一个数据目录
	st2, err := Load(dir)
	if err != nil {
		t.Fatalf("重启后打开失败: %v", err)
	}
	list := st2.PushesByDevice("dev-1")
	if len(list) != 1 {
		t.Fatalf("重启后应还有 1 条安装记录，实际 %d 条", len(list))
	}
	if list[0].Status != PushInstalled || list[0].Name != "a.apk" || list[0].Size != 123456 || list[0].Method != PushMethodRoot {
		t.Fatalf("安装记录内容不对: %+v", list[0])
	}
}

// 删设备时同步吊销：设备行保留为墓碑，安装记录与服务器地址修改记录清空，
// 同一把公钥不能再次入网；其它设备的地址修改记录不受影响。
func TestDeleteDeviceRevokesAndRemovesPushes(t *testing.T) {
	st := newTestStore(t)
	if err := st.CreateDevice(Device{ID: "dev-2", TenantID: "t1", Name: "卧室", PubKeyB64: "pk2"}); err != nil {
		t.Fatalf("建设备失败: %v", err)
	}
	if err := st.CreatePush(PushRecord{ID: "push-2", TenantID: "t1", DeviceID: "dev-2", Name: "b.apk", Status: PushInstalled, CreatedAt: time.Now()}); err != nil {
		t.Fatalf("写安装记录失败: %v", err)
	}
	if err := st.AddServerAddrChange(ServerAddrChange{TenantID: "t1", DeviceID: "dev-2", NewAddr: "https://a.example.com:23676", Source: "server", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("写地址修改记录失败: %v", err)
	}
	if err := st.AddServerAddrChange(ServerAddrChange{TenantID: "t1", DeviceID: "dev-other", NewAddr: "https://b.example.com:23676", Source: "server", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("写其它设备地址修改记录失败: %v", err)
	}
	if err := st.DeleteDevice("dev-2"); err != nil {
		t.Fatalf("删设备失败: %v", err)
	}
	if got := st.PushesByDevice("dev-2"); len(got) != 0 {
		t.Fatalf("删设备后安装记录应清空，实际还有 %d 条", len(got))
	}
	changes := st.ServerAddrChanges("t1", 200)
	if len(changes) != 1 || changes[0].DeviceID != "dev-other" {
		t.Fatalf("删设备后只应保留其它设备的地址修改记录，实际 %+v", changes)
	}
	d, ok := st.DeviceByPubKey("t1", "pk2")
	if !ok {
		t.Fatal("删设备后必须保留吊销墓碑，否则同一把公钥可以重新入网")
	}
	if !d.Revoked {
		t.Fatal("删除设备时必须把 revoked 置为 true")
	}
}

// 下载进度只进内存：DOWNLOADING 时可更新（超 size 截断），状态离开后清零，重启不复活。
func TestPushProgressMemoryOnly(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatalf("打开库失败: %v", err)
	}
	if err := st.CreatePush(PushRecord{ID: "push-p", TenantID: "t1", DeviceID: "dev-1", Name: "a.apk", Size: 1000, Status: PushDownloading, CreatedAt: time.Now()}); err != nil {
		t.Fatalf("写安装记录失败: %v", err)
	}
	st.SetPushProgress("push-p", 400, 2048)
	if p, _ := st.PushByID("push-p"); p.Loaded != 400 || p.Speed != 2048 {
		t.Fatalf("进度未更新: %+v", p)
	}
	// 回报停滞超 1.5 秒：读出速度归零（已下载量保留），不冻结旧速度。
	st.pushMu.Lock()
	rec := st.pushes["push-p"]
	rec.ProgressAt = time.Now().Add(-2 * time.Second)
	st.pushes["push-p"] = rec
	st.pushMu.Unlock()
	if p, _ := st.PushByID("push-p"); p.Loaded != 400 || p.Speed != 0 {
		t.Fatalf("停滞后速度应归零: %+v", p)
	}
	if list := st.PushesByTenant("t1"); len(list) != 1 || list[0].Speed != 0 {
		t.Fatalf("列表停滞后速度应归零: %+v", list)
	}
	st.SetPushProgress("push-p", 99999, -1)
	if p, _ := st.PushByID("push-p"); p.Loaded != 1000 || p.Speed != 0 {
		t.Fatalf("进度未截断: %+v", p)
	}
	if err := st.UpdatePush("push-p", func(p *PushRecord) { p.Status = PushInstalling }); err != nil {
		t.Fatalf("更新状态失败: %v", err)
	}
	if p, _ := st.PushByID("push-p"); p.Loaded != 0 || p.Speed != 0 {
		t.Fatalf("离开 DOWNLOADING 应清进度: %+v", p)
	}
	st.SetPushProgress("push-p", 500, 100)
	if p, _ := st.PushByID("push-p"); p.Loaded != 0 {
		t.Fatalf("非 DOWNLOADING 不应接受进度: %+v", p)
	}
	st2, err := Load(dir)
	if err != nil {
		t.Fatalf("重启后打开失败: %v", err)
	}
	if p, _ := st2.PushByID("push-p"); p.Loaded != 0 || p.Speed != 0 || p.Status != PushInstalling {
		t.Fatalf("重启后进度不应复活: %+v", p)
	}
}

// UpdatePush 缺失报错、删除后不复活、并发更新串行不整行覆盖。
func TestUpdatePushMissingAndConcurrent(t *testing.T) {
	st := newTestStore(t)
	if err := st.UpdatePush("nope", func(p *PushRecord) { p.Status = PushInstalled }); err != ErrPushNotFound {
		t.Fatalf("不存在记录应 ErrPushNotFound，实际 %v", err)
	}
	if err := st.CreatePush(PushRecord{ID: "push-c", TenantID: "t1", DeviceID: "dev-1", Name: "c.apk", Status: PushDownloading, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// 并发：取消与回报改 note，串行后两项都保留（旧读-改-写会整行覆盖丢一项）
	done := make(chan struct{}, 2)
	go func() { st.UpdatePush("push-c", func(p *PushRecord) { p.Status = PushCanceled }); done <- struct{}{} }()
	go func() { st.UpdatePush("push-c", func(p *PushRecord) { p.Note = "回报" }); done <- struct{}{} }()
	<-done
	<-done
	got, ok := st.PushByID("push-c")
	if !ok || got.Status != PushCanceled || got.Note != "回报" {
		t.Fatalf("并发更新应串行合并: %+v ok=%v", got, ok)
	}
	if err := st.DeletePush("push-c"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdatePush("push-c", func(p *PushRecord) { p.Status = PushInstalled }); err != ErrPushNotFound {
		t.Fatalf("已删记录更新应 ErrPushNotFound，实际 %v", err)
	}
	if _, ok := st.PushByID("push-c"); ok {
		t.Fatal("已删记录不应被更新复活进缓存")
	}
	if err := st.DeletePush("push-c"); err != ErrPushNotFound {
		t.Fatalf("重复删除应 ErrPushNotFound，实际 %v", err)
	}
}

// ClearFinishedPushes 与进度回报/列表轮询并发不得 concurrent map fatal，
// 且存活的 DOWNLOADING 记录内存进度不被全量重读清零。
func TestClearFinishedPushesConcurrent(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	for i := 0; i < 20; i++ {
		id := "push-fin-" + string(rune('a'+i))
		if err := st.CreatePush(PushRecord{ID: id, TenantID: "t1", DeviceID: "dev-1", Name: "a.apk", Status: PushInstalled, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreatePush(PushRecord{ID: "push-live", TenantID: "t1", DeviceID: "dev-1", Name: "b.apk", Size: 1000, Status: PushDownloading, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	st.SetPushProgress("push-live", 400, 2048)
	done := make(chan struct{}, 3)
	for k := 0; k < 3; k++ {
		go func() {
			for i := 0; i < 200; i++ {
				st.SetPushProgress("push-live", 400, 2048)
				_ = st.PushesByTenant("t1")
				_, _ = st.PushByID("push-live")
			}
			done <- struct{}{}
		}()
	}
	if n := st.ClearFinishedPushes("t1"); n != 20 {
		t.Fatalf("应清除 20 条已结束记录，实际 %d", n)
	}
	<-done
	<-done
	<-done
	if p, ok := st.PushByID("push-live"); !ok || p.Loaded != 400 {
		t.Fatalf("存活记录进度应保留: %+v ok=%v", p, ok)
	}
	if got := st.PushesByTenant("t1"); len(got) != 1 {
		t.Fatalf("清除后应剩 1 条，实际 %d", len(got))
	}
}

// loadPushes 查询失败保留旧缓存不换图；查询成功零行才换空图。
// 旧实现失败返回 nil 当零行，缓存整体清空且不自愈。
func TestLoadPushesFailureKeepsCache(t *testing.T) {
	st := newTestStore(t)
	if err := st.CreatePush(PushRecord{ID: "push-keep", TenantID: "t1", DeviceID: "dev-1", Name: "a.apk", Status: PushDownloading, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// 破坏查询（删列）：SELECT pushCols 失败
	if _, err := st.db.Exec(`ALTER TABLE pushes DROP COLUMN note`); err != nil {
		t.Skipf("当前 SQLite 不支持 DROP COLUMN: %v", err)
	}
	if st.loadPushes() {
		t.Fatal("查询失败 loadPushes 应返回 false")
	}
	if p, ok := st.PushByID("push-keep"); !ok || p.Status != PushDownloading {
		t.Fatalf("查询失败应保留旧缓存: %+v ok=%v", p, ok)
	}
	if got := st.PushesByDevice("dev-1"); len(got) != 1 {
		t.Fatalf("查询失败后列表应仍有旧记录，实际 %d 条", len(got))
	}
}

// 查询成功但零行：换空图（与失败严格区分）。
func TestLoadPushesZeroRowsClearsCache(t *testing.T) {
	st := newTestStore(t)
	if err := st.CreatePush(PushRecord{ID: "push-gone", TenantID: "t1", DeviceID: "dev-1", Name: "a.apk", Status: PushInstalled, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DELETE FROM pushes`); err != nil {
		t.Fatal(err)
	}
	if !st.loadPushes() {
		t.Fatal("零行查询成功 loadPushes 应返回 true")
	}
	if _, ok := st.PushByID("push-gone"); ok {
		t.Fatal("零行成功应换空图，旧记录不应残留")
	}
}

// 单行 scan 失败整批失败保留旧缓存，不跳过坏行部分丢失。
func TestLoadPushesScanFailureKeepsCache(t *testing.T) {
	st := newTestStore(t)
	if err := st.CreatePush(PushRecord{ID: "push-good", TenantID: "t1", DeviceID: "dev-1", Name: "a.apk", Status: PushQueued, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// size 写非数字文本：scan 进 int64 失败
	if _, err := st.db.Exec(`INSERT INTO pushes(id,tenant_id,device_id,artifact_id,name,size,status,note,silent,created_at)
		VALUES('push-bad','t1','dev-1','','b.apk','not-a-number','QUEUED','',0,?)`, timeToMs(time.Now())); err != nil {
		t.Fatal(err)
	}
	if st.loadPushes() {
		t.Fatal("scan 失败 loadPushes 应整批返回 false")
	}
	if _, ok := st.PushByID("push-good"); !ok {
		t.Fatal("scan 失败应保留旧缓存好记录")
	}
}

// ClearFinishedPushes：DB 删除成功但重读失败时，按同谓词从旧缓存
// 兜底剔除已删记录，存活记录保留；不留已删记录复活。
func TestClearFinishedPushesReloadFailurePrunesCache(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	for _, rec := range []PushRecord{
		{ID: "push-fin", TenantID: "t1", DeviceID: "dev-1", Name: "a.apk", Status: PushInstalled, CreatedAt: now},
		{ID: "push-stale", TenantID: "t1", DeviceID: "dev-1", Name: "b.apk", Status: PushQueued, CreatedAt: now.Add(-time.Hour)},
		{ID: "push-live", TenantID: "t1", DeviceID: "dev-1", Name: "c.apk", Status: PushDownloading, CreatedAt: now},
		{ID: "push-other", TenantID: "t2", DeviceID: "dev-2", Name: "d.apk", Status: PushInstalled, CreatedAt: now},
	} {
		if err := st.CreatePush(rec); err != nil {
			t.Fatal(err)
		}
	}
	// 删 note 列：DELETE 谓词不涉及 note 可成功，SELECT pushCols 失败
	if _, err := st.db.Exec(`ALTER TABLE pushes DROP COLUMN note`); err != nil {
		t.Skipf("当前 SQLite 不支持 DROP COLUMN: %v", err)
	}
	if n := st.ClearFinishedPushes("t1"); n != 2 {
		t.Fatalf("应清除 2 条（已结束+超时），实际 %d", n)
	}
	for _, id := range []string{"push-fin", "push-stale"} {
		if _, ok := st.PushByID(id); ok {
			t.Fatalf("重读失败兜底应剔除已删记录 %s", id)
		}
	}
	for _, id := range []string{"push-live", "push-other"} {
		if _, ok := st.PushByID(id); !ok {
			t.Fatalf("存活/他租户记录不应被兜底误删 %s", id)
		}
	}
}
