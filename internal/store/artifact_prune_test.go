package store

import (
	"testing"
	"time"
)

// 删设备/删推送记录后制品清理：无引用删、共享保留、历史孤儿落库制品启动清。
func TestPruneUnreferencedArtifacts(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mk := func(id, sha string, persisted bool) {
		if err := st.CreateArtifact(Artifact{ID: id, TenantID: "t1", SHA256: sha, Size: 1,
			Name: id + ".apk", CreatedAt: time.Now(), Persisted: persisted}); err != nil {
			t.Fatal(err)
		}
	}
	mk("art-sole", "sha-sole", true)
	mk("art-shared", "sha-shared", true)
	mk("art-orphan", "sha-orphan", true)
	mk("art-relay", "sha-relay", false) // 文件中转：不落库、不入 pushes
	for _, p := range []PushRecord{
		{ID: "p-sole", TenantID: "t1", DeviceID: "d-del", ArtifactID: "art-sole", Status: PushUploaded, CreatedAt: time.Now()},
		{ID: "p-shared-del", TenantID: "t1", DeviceID: "d-del", ArtifactID: "art-shared", Status: PushUploaded, CreatedAt: time.Now()},
		{ID: "p-shared-keep", TenantID: "t1", DeviceID: "d-keep", ArtifactID: "art-shared", Status: PushUploaded, CreatedAt: time.Now()},
	} {
		if err := st.CreatePush(p); err != nil {
			t.Fatal(err)
		}
	}

	// 删 d-del 的推送记录后清理其制品：sole 删、shared 仍被 d-keep 引用保留
	if err := st.DeletePushesByDevice("d-del"); err != nil {
		t.Fatal(err)
	}
	pruned := st.PruneUnreferencedArtifacts([]string{"art-sole", "art-shared", "art-sole", ""})
	if len(pruned) != 1 || pruned[0].ID != "art-sole" {
		t.Fatalf("应只清 art-sole，实际 %+v", pruned)
	}
	if _, ok := st.ArtifactByID("art-shared"); !ok {
		t.Fatal("共享制品被误删")
	}

	// 启动清历史孤儿：只清落库且无引用的 orphan；shared 有引用、relay 不落库均保留
	pruned = st.PruneOrphanPersistedArtifacts()
	if len(pruned) != 1 || pruned[0].ID != "art-orphan" {
		t.Fatalf("应只清 art-orphan，实际 %+v", pruned)
	}
	if _, ok := st.ArtifactByID("art-relay"); !ok {
		t.Fatal("文件中转制品被误清")
	}

	// 落库元数据真删：重开后 sole/orphan 不复活，shared 还在
	st.Close()
	st2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	for _, id := range []string{"art-sole", "art-orphan"} {
		if _, ok := st2.ArtifactByID(id); ok {
			t.Fatalf("%s 重开后复活", id)
		}
	}
	if _, ok := st2.ArtifactByID("art-shared"); !ok {
		t.Fatal("art-shared 重开后丢失")
	}
}
