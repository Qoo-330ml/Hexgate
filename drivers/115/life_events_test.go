package main

import (
	"testing"
)

func TestStateStoreBindingGenerationIsolation(t *testing.T) {
	dir := t.TempDir()
	st := newStateStore(dir)

	// 初始同步代际 1：建立基线不清空
	st.SetPickCode("/Movies/A.mkv", "pc_a")
	st.Flush()
	bumped, clearedPC, clearedGuests := st.SyncBindingGeneration(1)
	if bumped || clearedPC != 0 || clearedGuests != 0 {
		t.Fatalf("initial sync should not purge: bumped=%v pc=%d guests=%d", bumped, clearedPC, clearedGuests)
	}
	if pc, ok := st.GetPickCode("/Movies/A.mkv"); !ok || pc != "pc_a" {
		t.Fatalf("expected pc_a retained on initial sync, got %q ok=%v", pc, ok)
	}

	// 同代际再次同步：无操作
	bumped, _, _ = st.SyncBindingGeneration(1)
	if bumped {
		t.Fatalf("same generation should not bump")
	}

	// 推进至代际 2：应自动清空旧 PickCode 与 guestFiles，并持久化新代际
	bumped, clearedPC, _ = st.SyncBindingGeneration(2)
	if !bumped || clearedPC != 1 {
		t.Fatalf("expected bump with 1 cleared pickcode, got bumped=%v cleared=%d", bumped, clearedPC)
	}
	if _, ok := st.GetPickCode("/Movies/A.mkv"); ok {
		t.Fatalf("stale pickcode should have been cleared on generation bump")
	}

	// 重新从磁盘加载应保留代际 2 且不含旧缓存
	reloaded := newStateStore(dir)
	if reloaded.BindingGeneration() != 2 {
		t.Fatalf("expected reloaded bindingGeneration=2, got %d", reloaded.BindingGeneration())
	}
	if _, ok := reloaded.GetPickCode("/Movies/A.mkv"); ok {
		t.Fatalf("reloaded store should not contain purged pickcode")
	}
}

func TestPlugin115ApplyBindingGenerationClearsRuntimeCaches(t *testing.T) {
	p := &Plugin115{
		state: newStateStore(t.TempDir()),
	}
	p.state.SyncBindingGeneration(1)
	p.state.SetPickCode("/TV/S01E01.mkv", "pc_1")
	p.downloadCache.Store("k1", "v1")
	p.coPlayDirCache.Store("d1", "cid1")

	res := p.applyBindingGeneration(2)
	if res["bumped"] != true {
		t.Fatalf("expected bumped=true, got %+v", res)
	}
	if _, ok := p.downloadCache.Load("k1"); ok {
		t.Fatalf("downloadCache should be cleared on generation bump")
	}
	if _, ok := p.coPlayDirCache.Load("d1"); ok {
		t.Fatalf("coPlayDirCache should be cleared on generation bump")
	}
}
