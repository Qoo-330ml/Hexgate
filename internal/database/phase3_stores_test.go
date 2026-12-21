package database

import (
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

func TestBindingGenerationStoreAndPickCodeIsolation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "phase3_binding.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer st.Close()

	// 1. 首次建立基线，不应 bump
	gen1, bumped, err := st.BindingGenerations.EnsureAndCheck(st.DB, "115:account:main", "uid:10001", "", "init")
	if err != nil {
		t.Fatalf("EnsureAndCheck init failed: %v", err)
	}
	if bumped || gen1 != 1 {
		t.Fatalf("expected gen=1 bumped=false, got gen=%d bumped=%v", gen1, bumped)
	}

	// 写入代际 1 的 PathPickCode
	if err := st.SetPathPickCode("/Movies/a.mkv", "pc_old_1"); err != nil {
		t.Fatalf("SetPathPickCode failed: %v", err)
	}
	pc, err := st.GetPickCodeByPath("/Movies/a.mkv")
	if err != nil || pc != "pc_old_1" {
		t.Fatalf("expected pc_old_1, got %q err=%v", pc, err)
	}

	// 2. 相同指纹再次检查，不应 bump
	genSame, bumped, err := st.BindingGenerations.EnsureAndCheck(st.DB, "115:account:main", "uid:10001", "", "check")
	if err != nil || bumped || genSame != 1 {
		t.Fatalf("same fingerprint should not bump: gen=%d bumped=%v err=%v", genSame, bumped, err)
	}

	// 3. 更换 115 账号指纹，单调递增至 2
	gen2, bumped, err := st.BindingGenerations.EnsureAndCheck(st.DB, "115:account:main", "uid:20002", "", "rebind")
	if err != nil {
		t.Fatalf("EnsureAndCheck rebind failed: %v", err)
	}
	if !bumped || gen2 != 2 {
		t.Fatalf("expected gen=2 bumped=true, got gen=%d bumped=%v", gen2, bumped)
	}

	// 代际 1 的 PickCode 在高水位 2 下自动失效
	if got, err := st.GetPickCodeByPath("/Movies/a.mkv"); err != gorm.ErrRecordNotFound || got != "" {
		t.Fatalf("stale pickcode should be fenced out, got %q err=%v", got, err)
	}
	cacheMap, err := st.LoadPathPickCodeCache()
	if err != nil {
		t.Fatalf("LoadPathPickCodeCache failed: %v", err)
	}
	if _, exists := cacheMap["/Movies/a.mkv"]; exists {
		t.Fatalf("stale pickcode should not appear in LoadPathPickCodeCache")
	}

	// 写入代际 2 的新 PickCode
	if err := st.SetPathPickCode("/Movies/b.mkv", "pc_new_2"); err != nil {
		t.Fatalf("SetPathPickCode new gen failed: %v", err)
	}
	if got, err := st.GetPickCodeByPath("/Movies/b.mkv"); err != nil || got != "pc_new_2" {
		t.Fatalf("expected pc_new_2, got %q err=%v", got, err)
	}

	// 清理旧代际记录，应删除代际 1 保留代际 2
	deleted, err := st.PathPickCodes.DeleteBeforeGeneration(st.DB, gen2)
	if err != nil {
		t.Fatalf("DeleteBeforeGeneration failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 stale row deleted, got %d", deleted)
	}
}

func TestStrmLifeEventStorePersistenceAndDedupe(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "phase3_life.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer st.Close()

	now := time.Now()
	if err := st.StrmLifeEvents.UpsertState(st.DB, &StrmLifeEventState{
		AccountKey:           "main-115",
		BindingGeneration:    2,
		Cursor:               "900100",
		InitMode:             "latest",
		LastPollAt:           &now,
		EventsProcessedTotal: 5,
	}); err != nil {
		t.Fatalf("UpsertState failed: %v", err)
	}

	got, err := st.StrmLifeEvents.GetState(st.DB, "main-115")
	if err != nil {
		t.Fatalf("GetState failed: %v", err)
	}
	if got.Cursor != "900100" || got.BindingGeneration != 2 || got.EventsProcessedTotal != 5 {
		t.Fatalf("unexpected state: %+v", got)
	}

	// 幂等去重
	if err := st.StrmLifeEvents.MarkProcessedBatch(st.DB, []StrmLifeEventProcessed{
		{AccountKey: "main-115", EventID: "1001", EventKind: "added", RemoteID: "f1", FileName: "ep1.mkv"},
		{AccountKey: "main-115", EventID: "1001", EventKind: "added", RemoteID: "f1", FileName: "ep1.mkv"},
		{AccountKey: "main-115", EventID: "1002", EventKind: "removed", RemoteID: "f2", FileName: "ep2.mkv"},
	}); err != nil {
		t.Fatalf("MarkProcessedBatch failed: %v", err)
	}

	unseen, err := st.StrmLifeEvents.FilterUnprocessedIDs(st.DB, "main-115", []string{"1001", "1002", "1003"})
	if err != nil {
		t.Fatalf("FilterUnprocessedIDs failed: %v", err)
	}
	if unseen["1001"] || unseen["1002"] || !unseen["1003"] {
		t.Fatalf("unexpected unseen set: %+v", unseen)
	}

	// 换绑重置游标并清理旧去重记录
	if err := st.StrmLifeEvents.ResetCursorForGeneration(st.DB, "main-115", 3); err != nil {
		t.Fatalf("ResetCursorForGeneration failed: %v", err)
	}
	afterReset, err := st.StrmLifeEvents.GetState(st.DB, "main-115")
	if err != nil {
		t.Fatalf("GetState after reset failed: %v", err)
	}
	if afterReset.Cursor != "" || afterReset.BindingGeneration != 3 {
		t.Fatalf("expected cleared cursor and gen=3, got %+v", afterReset)
	}
	unseenAfterReset, err := st.StrmLifeEvents.FilterUnprocessedIDs(st.DB, "main-115", []string{"1001"})
	if err != nil || !unseenAfterReset["1001"] {
		t.Fatalf("expected 1001 cleared after reset, got %+v err=%v", unseenAfterReset, err)
	}
}

func TestStrmIncrementalBaselineStorePersistenceAndReset(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "phase3_strm_baseline.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer st.Close()

	dirMap := map[string]string{
		"cid_root": "Movies",
		"cid_sub":  "Movies/SciFi",
	}
	fileMap := map[string]string{
		"f1": "Movies/SciFi/Dune.mkv",
	}
	blob, err := EncodeStrmBaselineSnapshot(dirMap, fileMap)
	if err != nil {
		t.Fatalf("EncodeStrmBaselineSnapshot failed: %v", err)
	}
	if len(blob) == 0 {
		t.Fatalf("expected non-empty gzip snapshot blob")
	}

	syncTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	row := &StrmIncrementalBaseline{
		TaskKey:           "main-115|/Movies|/strm/movies",
		AccountKey:        "main-115",
		RootPath:          "/Movies",
		OutputDir:         "/strm/movies",
		BindingGeneration: 1,
		Cursor:            "1000",
		RootCID:           "cid_root",
		LastFullSyncAt:    syncTime,
		SnapshotGzip:      blob,
	}
	if err := st.StrmLifeEvents.UpsertBaseline(st.DB, row); err != nil {
		t.Fatalf("UpsertBaseline failed: %v", err)
	}

	// 轻量推进游标不得破坏 SnapshotGzip
	if err := st.StrmLifeEvents.UpdateBaselineCursor(st.DB, row.TaskKey, 1, "1050"); err != nil {
		t.Fatalf("UpdateBaselineCursor failed: %v", err)
	}

	rows, err := st.StrmLifeEvents.ListBaselines(st.DB)
	if err != nil {
		t.Fatalf("ListBaselines failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 baseline row, got %d", len(rows))
	}
	if rows[0].Cursor != "1050" || rows[0].RootCID != "cid_root" || rows[0].BindingGeneration != 1 {
		t.Fatalf("unexpected persisted baseline row: %+v", rows[0])
	}

	gotDirs, gotFiles, err := DecodeStrmBaselineSnapshot(rows[0].SnapshotGzip)
	if err != nil {
		t.Fatalf("DecodeStrmBaselineSnapshot failed: %v", err)
	}
	if gotDirs["cid_sub"] != "Movies/SciFi" || gotFiles["f1"] != "Movies/SciFi/Dune.mkv" {
		t.Fatalf("snapshot roundtrip mismatch: dirs=%+v files=%+v", gotDirs, gotFiles)
	}

	// 换绑重置应同时清空该账号的增量基线，避免旧账号基线残留
	if err := st.StrmLifeEvents.ResetCursorForGeneration(st.DB, "main-115", 2); err != nil {
		t.Fatalf("ResetCursorForGeneration failed: %v", err)
	}
	afterReset, err := st.StrmLifeEvents.ListBaselines(st.DB)
	if err != nil {
		t.Fatalf("ListBaselines after reset failed: %v", err)
	}
	if len(afterReset) != 0 {
		t.Fatalf("expected baselines cleared on generation reset, got %d", len(afterReset))
	}
}
