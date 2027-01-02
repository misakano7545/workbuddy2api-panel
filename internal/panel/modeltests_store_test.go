package panel

import (
	"path/filepath"
	"testing"
	"time"
)

// TestModelTestStorePersistsAndPrunes 钉住单模型测试结果的持久化：写盘后新实例能读回，
// 超过保留期的记录被清理，nil store 不崩（返回空集）。
func TestModelTestStorePersistsAndPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-tests.json")
	st := NewModelTestStore(path)
	st.Record("cn:m1", ModelTestRecord{OK: true, ElapsedMS: 600, UID: "u1", Account: "号1", Auto: true})
	st.Record("cn:old", ModelTestRecord{OK: false, At: time.Now().Add(-40 * 24 * time.Hour)})
	if _, ok := st.Snapshot()["cn:old"]; ok {
		t.Fatal("超过 30 天的记录应被清理")
	}

	// 新实例（模拟重启）从同一文件读回。
	snap := NewModelTestStore(path).Snapshot()
	got, ok := snap["cn:m1"]
	if !ok {
		t.Fatalf("重启后应读回 cn:m1，snap=%v", snap)
	}
	if !got.OK || !got.Auto || got.UID != "u1" || got.Account != "号1" || got.ElapsedMS != 600 || got.At.IsZero() {
		t.Fatalf("读回的记录不对：%+v", got)
	}
	if len(snap) != 1 {
		t.Fatalf("过期记录不应落盘，snap=%v", snap)
	}

	// nil store：面板未接线时也不崩。
	var nilStore *ModelTestStore
	if n := len(nilStore.Snapshot()); n != 0 {
		t.Fatalf("nil store Snapshot 应返回空集，得到 %d 条", n)
	}
}
