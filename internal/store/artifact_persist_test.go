package store

import (
	"testing"
	"time"
)

// 离线排队制品元数据入库，重启（重新 Load）后仍可取回供补发；
// 在线内存制品不入库，重启即失效。
func TestPersistedArtifactSurvivesReload(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	offline := Artifact{ID: "a-off", TenantID: "t1", SHA256: "sha-off", Size: 3, Name: "off.apk", CreatedAt: time.Now(), Persisted: true}
	online := Artifact{ID: "a-on", TenantID: "t1", SHA256: "sha-on", Size: 2, Name: "on.apk", CreatedAt: time.Now()}
	if err := st.CreateArtifact(offline); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateArtifact(online); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	got, ok := st2.ArtifactByID("a-off")
	if !ok || !got.Persisted || got.SHA256 != "sha-off" || got.Name != "off.apk" {
		t.Fatalf("离线制品重启后应可取回: %+v ok=%v", got, ok)
	}
	if _, ok := st2.ArtifactByID("a-on"); ok {
		t.Fatal("在线内存制品重启后不应存在")
	}
	if _, ok := st2.DeleteArtifact("a-off"); !ok {
		t.Fatal("删除离线制品应成功")
	}
	st2.Close()
	st3, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	if _, ok := st3.ArtifactByID("a-off"); ok {
		t.Fatal("删除后重启不应复活")
	}
}
