package organizer

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"go.uber.org/zap"
)

type fakeInboxTreeDriver struct {
	listCalls      int
	exportCalls    int
	exportDirIDs   []string
	directChildren []vfs.File
	exportByDirID  map[string][]vfs.File
	fallbackPaths  []string
}

func (f *fakeInboxTreeDriver) ListFiles(_ context.Context, _ string) ([]vfs.File, error) {
	f.listCalls++
	return append([]vfs.File(nil), f.directChildren...), nil
}

func (f *fakeInboxTreeDriver) ExportDirTreeEntries(_ context.Context, dirID, _ string, _ time.Duration) ([]vfs.File, error) {
	f.exportCalls++
	f.exportDirIDs = append(f.exportDirIDs, dirID)
	if entries, ok := f.exportByDirID[dirID]; ok {
		return append([]vfs.File(nil), entries...), nil
	}
	return nil, nil
}

func (f *fakeInboxTreeDriver) ExportDirTree(_ context.Context, _ string, _ time.Duration) ([]string, error) {
	return append([]string(nil), f.fallbackPaths...), nil
}

func createPendingSnapshotForTest(t *testing.T, st *database.Store, taskIdx int, savePath string, topLevel []string) uint {
	t.Helper()
	raw, err := json.Marshal(topLevel)
	if err != nil {
		t.Fatalf("marshal topLevel failed: %v", err)
	}
	snap := &database.ShareTransferSnapshot{
		TaskIndex:    taskIdx,
		SavePath:     cleanRemotePath(savePath),
		ShareCode:    "test-share",
		TopLevelJSON: string(raw),
		Status:       "pending",
	}
	if err := st.CreateShareTransferSnapshot(snap); err != nil {
		t.Fatalf("CreateShareTransferSnapshot failed: %v", err)
	}
	return snap.ID
}

func TestScanOrganizerSourceTreeCacheHitAndTargetedFastPaths(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "inbox_cache.db")
	st, err := database.InitStore(database.Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer st.Close()

	svc := NewService("", zap.NewNop().Sugar(), st)
	source := &vfs.File{ID: "cid_inbox", Name: "HexGate收件箱", IsDirFlag: 1}
	task := gcfg.OrganizerTask{Name: "云端整理", SourcePath: "/HexGate收件箱", DriverName: "main-115"}

	drv := &fakeInboxTreeDriver{
		directChildren: []vfs.File{
			{ID: "f_ep1", CID: "cid_inbox", Name: "Show.S01E01.mkv", Size: 1000, PickCode: "pc1"},
			{ID: "f_ep2", CID: "cid_inbox", Name: "Show.S01E02.mkv", Size: 1000, PickCode: "pc2"},
			{ID: "cid_show", CID: "cid_inbox", Name: "ShowPack", IsDirFlag: 1},
		},
		exportByDirID: map[string][]vfs.File{
			"cid_inbox": {
				{ID: "f_ep1", CID: "cid_inbox", Name: "Show.S01E01.mkv", Path: "HexGate收件箱/Show.S01E01.mkv", PickCode: "pc1"},
				{ID: "f_ep2", CID: "cid_inbox", Name: "Show.S01E02.mkv", Path: "HexGate收件箱/Show.S01E02.mkv", PickCode: "pc2"},
				{ID: "cid_show", CID: "cid_inbox", Name: "ShowPack", Path: "HexGate收件箱/ShowPack", IsDirFlag: 1},
				{ID: "f_pack1", CID: "cid_show", Name: "Pack.S01E01.mkv", Path: "HexGate收件箱/ShowPack/Pack.S01E01.mkv", PickCode: "pc3"},
			},
			"cid_show": {
				{ID: "f_pack1", CID: "cid_show", Name: "Pack.S01E01.mkv", Path: "HexGate收件箱/ShowPack/Pack.S01E01.mkv", PickCode: "pc3"},
			},
		},
	}

	// 1. Cold cache + single-file snapshot (HexPool rapid upload) -> targeted_list (1 ListFiles, 0 ExportDirTreeEntries)
	snap1 := createPendingSnapshotForTest(t, st, 0, "/HexGate收件箱", []string{"Show.S01E01.mkv"})
	entries1, paths1, mode1, err := svc.scanOrganizerSourceTree(context.Background(), drv, "main-115", source, 0, task, &MediaHint{SnapshotID: snap1})
	if err != nil {
		t.Fatalf("targeted_list scan failed: %v", err)
	}
	if mode1 != "targeted_list" || len(entries1) != 1 || len(paths1) != 1 || drv.listCalls != 1 || drv.exportCalls != 0 {
		t.Fatalf("expected targeted_list (list=1, export=0), got mode=%s entries=%d list=%d export=%d", mode1, len(entries1), drv.listCalls, drv.exportCalls)
	}

	// 2. Cold cache + single subfolder snapshot (share transfer folder) -> targeted_subtree on cid_show ONLY (not cid_inbox)
	snapDir := createPendingSnapshotForTest(t, st, 0, "/HexGate收件箱", []string{"ShowPack"})
	entriesDir, _, modeDir, err := svc.scanOrganizerSourceTree(context.Background(), drv, "main-115", source, 0, task, &MediaHint{SnapshotID: snapDir})
	if err != nil {
		t.Fatalf("targeted_subtree scan failed: %v", err)
	}
	if modeDir != "targeted_subtree" || len(entriesDir) != 2 || drv.exportCalls != 1 || drv.exportDirIDs[0] != "cid_show" {
		t.Fatalf("expected targeted_subtree on cid_show, got mode=%s entries=%d exportDirIDs=%v", modeDir, len(entriesDir), drv.exportDirIDs)
	}

	// 3. Full unhinted scan populates short-window inbox cache; subsequent queued snapshot hits cache with 0 RPCs
	_, _, modeFull, err := svc.scanOrganizerSourceTree(context.Background(), drv, "main-115", source, 0, task, nil)
	if err != nil || modeFull != "full_export" {
		t.Fatalf("expected full_export, got mode=%s err=%v", modeFull, err)
	}
	listBefore := drv.listCalls
	exportBefore := drv.exportCalls

	snap2 := createPendingSnapshotForTest(t, st, 0, "/HexGate收件箱", []string{"Show.S01E02.mkv"})
	_, _, modeHit, err := svc.scanOrganizerSourceTree(context.Background(), drv, "main-115", source, 0, task, &MediaHint{SnapshotID: snap2})
	if err != nil {
		t.Fatalf("cache_hit scan failed: %v", err)
	}
	if modeHit != "cache_hit" || drv.listCalls != listBefore || drv.exportCalls != exportBefore {
		t.Fatalf("expected cache_hit with 0 RPCs, got mode=%s listDelta=%d exportDelta=%d",
			modeHit, drv.listCalls-listBefore, drv.exportCalls-exportBefore)
	}

	// 4. Evicting moved file removes only that file while keeping sibling entries cached
	cacheKey := inboxScanCacheKey("main-115", "/HexGate收件箱")
	svc.evictInboxScanPaths(cacheKey, "HexGate收件箱/Show.S01E01.mkv")
	if _, ok := svc.lookupInboxScanForTopLevel(cacheKey, source.ID, "/HexGate收件箱", []string{"Show.S01E01.mkv"}); ok {
		t.Fatalf("evicted file should no longer hit inbox cache")
	}
	if _, ok := svc.lookupInboxScanForTopLevel(cacheKey, source.ID, "/HexGate收件箱", []string{"Show.S01E02.mkv"}); !ok {
		t.Fatalf("sibling file should remain cached after evicting Show.S01E01.mkv")
	}
}

func TestIsOrganizerSourceDirNotFoundAndUnhintedHelper(t *testing.T) {
	if !isOrganizerSourceDirNotFoundError(errors.New("directory not found: HexPool收件箱/网盘转存")) {
		t.Fatalf("expected directory not found error recognized")
	}
	if !isOrganizerSourceDirNotFoundError(errors.New("stat /x: no such file or directory")) {
		t.Fatalf("expected no such file or directory error recognized")
	}
	if isOrganizerSourceDirNotFoundError(errors.New("context deadline exceeded")) {
		t.Fatalf("timeout error must not be treated as missing source dir")
	}
	if !isUnhintedOrganizerRun(nil) || !isUnhintedOrganizerRun(&MediaHint{}) {
		t.Fatalf("expected nil/empty hint treated as unhinted")
	}
	if isUnhintedOrganizerRun(&MediaHint{PipelineJobID: 12}) || isUnhintedOrganizerRun(&MediaHint{SnapshotID: 7}) {
		t.Fatalf("expected pipeline/snapshot hint NOT treated as unhinted")
	}
}
