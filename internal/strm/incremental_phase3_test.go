package strm

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type fakeLifePersistence struct {
	seen    map[string]bool
	cursors map[string]string
	gens    map[string]int64
	deltas  int64
}

func newFakeLifePersistence() *fakeLifePersistence {
	return &fakeLifePersistence{
		seen:    make(map[string]bool),
		cursors: make(map[string]string),
		gens:    make(map[string]int64),
	}
}

func (f *fakeLifePersistence) FilterUnprocessedEvents(accountKey string, eventIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(eventIDs))
	for _, id := range eventIDs {
		if !f.seen[accountKey+":"+id] {
			out[id] = true
		}
	}
	return out, nil
}

func (f *fakeLifePersistence) MarkEventsProcessed(accountKey string, changes []vfs.Change) error {
	for _, ch := range changes {
		if ch.EventID > 0 {
			f.seen[accountKey+":"+strconv.FormatInt(ch.EventID, 10)] = true
		}
	}
	return nil
}

func (f *fakeLifePersistence) SaveCursorState(accountKey string, bindingGeneration int64, cursor string, processedDelta int64) error {
	f.cursors[accountKey] = cursor
	f.gens[accountKey] = bindingGeneration
	f.deltas += processedDelta
	return nil
}

func TestIncrementalTrackerGenerationFencingAndDedupe(t *testing.T) {
	tracker := NewIncrementalTracker(DefaultFullSyncFallbackInterval)
	persist := newFakeLifePersistence()
	tracker.SetPersistence(persist)

	outputDir := t.TempDir()
	baseline := &GenerateStats{
		RootCID: "cid_root",
		DirMap:  map[string]string{"cid_root": "Movies"},
		FileMap: map[string]string{},
	}
	tracker.RecordFullSyncBaselineWithGeneration("main-115", "/Movies", outputDir, "100", 1, baseline)

	if persist.cursors["main-115"] != "100" || persist.gens["main-115"] != 1 {
		t.Fatalf("expected persisted cursor=100 gen=1, got %+v %+v", persist.cursors, persist.gens)
	}

	drv := &fakeIncrementalStrmDriver{
		nextPage: &vfs.ChangePage{
			Cursor: "105",
			Changes: []vfs.Change{
				{EventID: 105, Kind: vfs.ChangeAdded, RemoteID: "f1", ParentID: "cid_root", Name: "movie.mkv", PickCode: "pc105"},
			},
		},
	}
	cfg := GenConfig{
		RedirectHost: "http://127.0.0.1:2083",
		MediaExtMap:  map[string]bool{".mkv": true},
	}
	taskCfg := TaskConfig{Name: "Movies", Path: "/Movies", Mode: "skip", StrmFormat: "pickcode"}

	// 1. 相同代际执行增量同步：首次创建 1 个 STRM
	stats, handled, err := tracker.TryIncrementalSyncWithGeneration(
		context.Background(), drv, "main-115", "/Movies", outputDir, true, 1, taskCfg, cfg, nil,
	)
	if err != nil || !handled || stats == nil || stats.Created != 1 {
		t.Fatalf("expected incremental created=1, got handled=%v stats=%+v err=%v", handled, stats, err)
	}
	if !persist.seen["main-115:105"] || persist.cursors["main-115"] != "105" {
		t.Fatalf("expected event 105 marked processed and cursor advanced to 105")
	}

	// 2. 重放相同 EventID=105：应被幂等去重跳过，不重复生成
	stats2, handled2, err := tracker.TryIncrementalSyncWithGeneration(
		context.Background(), drv, "main-115", "/Movies", outputDir, true, 1, taskCfg, cfg, nil,
	)
	if err != nil || !handled2 || stats2 == nil || stats2.Created != 0 {
		t.Fatalf("expected deduplicated replay created=0, got handled=%v stats=%+v err=%v", handled2, stats2, err)
	}

	// 3. 绑定代际升至 2：必须拒绝旧基线，返回 handled=false 回退全量
	_, handled3, err := tracker.TryIncrementalSyncWithGeneration(
		context.Background(), drv, "main-115", "/Movies", outputDir, true, 2, taskCfg, cfg, nil,
	)
	if err != nil || handled3 {
		t.Fatalf("expected generation mismatch fallback handled=false, got handled=%v err=%v", handled3, err)
	}
	if tracker.HasBaseline("main-115", "/Movies", outputDir, 2) {
		t.Fatalf("stale baseline should have been invalidated on generation mismatch")
	}
}

type fakeBaselinePersistence struct {
	*fakeLifePersistence
	baselines         map[string]PersistedBaseline
	saveBaselineCalls int
	cursorUpdateCalls int
	deleteCalls       int
}

func newFakeBaselinePersistence() *fakeBaselinePersistence {
	return &fakeBaselinePersistence{
		fakeLifePersistence: newFakeLifePersistence(),
		baselines:           make(map[string]PersistedBaseline),
	}
}

func (f *fakeBaselinePersistence) LoadAllBaselines() ([]PersistedBaseline, error) {
	out := make([]PersistedBaseline, 0, len(f.baselines))
	for _, b := range f.baselines {
		cp := b
		cp.DirMap = cloneStringMap(b.DirMap)
		cp.FileMap = cloneStringMap(b.FileMap)
		out = append(out, cp)
	}
	return out, nil
}

func (f *fakeBaselinePersistence) SaveBaseline(b PersistedBaseline) error {
	f.saveBaselineCalls++
	cp := b
	cp.DirMap = cloneStringMap(b.DirMap)
	cp.FileMap = cloneStringMap(b.FileMap)
	f.baselines[b.TaskKey] = cp
	return nil
}

func (f *fakeBaselinePersistence) UpdateBaselineCursor(taskKey string, bindingGeneration int64, cursor string) error {
	f.cursorUpdateCalls++
	b, ok := f.baselines[taskKey]
	if !ok {
		return nil
	}
	b.Cursor = cursor
	if bindingGeneration > 0 {
		b.BindingGeneration = bindingGeneration
	}
	f.baselines[taskKey] = b
	return nil
}

func (f *fakeBaselinePersistence) DeleteBaseline(taskKey string) error {
	f.deleteCalls++
	delete(f.baselines, taskKey)
	return nil
}

func (f *fakeBaselinePersistence) DeleteBaselinesByDriver(driverName string) error {
	for k, b := range f.baselines {
		if b.DriverName == driverName {
			delete(f.baselines, k)
		}
	}
	return nil
}

func TestIncrementalTrackerBaselineHydrationPrefilterAndPrefetchedPage(t *testing.T) {
	persist := newFakeBaselinePersistence()
	tracker1 := NewIncrementalTracker(7 * 24 * time.Hour)
	tracker1.SetPersistence(persist)

	moviesDir := t.TempDir()
	tvDir := t.TempDir()

	// 1. 重启前记录两条全量基线并自动持久化
	tracker1.RecordFullSyncBaselineWithGeneration("main-115", "/Movies", moviesDir, "200", 1, &GenerateStats{
		RootCID: "cid_movies",
		DirMap:  map[string]string{"cid_movies": "Movies"},
		FileMap: map[string]string{"f_old": "Movies/old.mkv"},
	})
	tracker1.RecordFullSyncBaselineWithGeneration("main-115", "/TV", tvDir, "200", 1, &GenerateStats{
		RootCID: "cid_tv",
		DirMap:  map[string]string{"cid_tv": "TV"},
		FileMap: map[string]string{},
	})
	if len(persist.baselines) != 2 {
		t.Fatalf("expected 2 persisted baselines, got %d", len(persist.baselines))
	}

	// 2. 模拟进程重启：新建 Tracker 并绑定持久化，自动预热恢复基线（再次调用 HydrateBaselines 幂等返回 0）
	tracker2 := NewIncrementalTracker(7 * 24 * time.Hour)
	tracker2.SetPersistence(persist)
	if !tracker2.HasBaseline("main-115", "/Movies", moviesDir, 1) || !tracker2.HasBaseline("main-115", "/TV", tvDir, 1) {
		t.Fatalf("hydrated tracker missing expected baselines")
	}
	if extra := tracker2.HydrateBaselines(); extra != 0 {
		t.Fatalf("expected idempotent HydrateBaselines=0 after auto-hydration, got %d", extra)
	}

	// 3. 内存子树预过滤：事件仅命中 Movies，TV 应返回 PrefilterNoMatch 并仅触发轻量游标更新
	saveCallsBefore := persist.saveBaselineCalls
	changes := []vfs.Change{
		{EventID: 210, Kind: vfs.ChangeAdded, RemoteID: "f_new", ParentID: "cid_movies", Name: "new.mkv", PickCode: "pc210"},
	}
	if res := tracker2.EvaluateChangesForTask("main-115", "/Movies", moviesDir, 1, "210", false, changes); res != PrefilterMatched {
		t.Fatalf("expected Movies PrefilterMatched, got %v", res)
	}
	if res := tracker2.EvaluateChangesForTask("main-115", "/TV", tvDir, 1, "210", false, changes); res != PrefilterNoMatch {
		t.Fatalf("expected TV PrefilterNoMatch, got %v", res)
	}
	if persist.cursorUpdateCalls != 1 || persist.saveBaselineCalls != saveCallsBefore {
		t.Fatalf("expected lightweight cursor update=1 and no full snapshot save for TV, got cursor=%d save=%d",
			persist.cursorUpdateCalls, persist.saveBaselineCalls-saveCallsBefore)
	}

	// 4. 透传 prefetchedPage 执行增量同步：0 次额外 ListChanges，直接落盘新 STRM 并更新持久化基线
	drv := &fakeIncrementalStrmDriver{}
	cfg := GenConfig{
		RedirectHost: "http://127.0.0.1:2083",
		MediaExtMap:  map[string]bool{".mkv": true},
	}
	taskCfg := TaskConfig{Name: "Movies", Path: "/Movies", Mode: "skip", StrmFormat: "pickcode"}
	prefetched := &vfs.ChangePage{
		Cursor:  "210",
		Changes: changes,
	}
	stats, handled, err := tracker2.TryIncrementalSyncWithPage(
		context.Background(), drv, "main-115", "/Movies", moviesDir, true, 1, prefetched, taskCfg, cfg, nil,
	)
	if err != nil || !handled || stats == nil || stats.Created != 1 {
		t.Fatalf("expected prefetched incremental created=1, got handled=%v stats=%+v err=%v", handled, stats, err)
	}
	if drv.changesCalls != 0 {
		t.Fatalf("expected 0 extra ListChanges RPC when prefetchedPage is provided, got %d", drv.changesCalls)
	}
	if _, statErr := os.Stat(filepath.Join(moviesDir, "new.strm")); statErr != nil {
		t.Fatalf("expected new.strm generated on disk, err=%v", statErr)
	}
	if persist.saveBaselineCalls != saveCallsBefore+1 {
		t.Fatalf("expected updated snapshot persisted after incremental add, got delta=%d", persist.saveBaselineCalls-saveCallsBefore)
	}
	moviesKey := incrementalTaskKey("main-115", "/Movies", moviesDir)
	if persist.baselines[moviesKey].FileMap["f_new"] != "Movies/new.mkv" || persist.baselines[moviesKey].Cursor != "210" {
		t.Fatalf("persisted baseline not updated with new file/cursor: %+v", persist.baselines[moviesKey])
	}

	// 5. prefetchedPage.Truncated=true 必须安全回退全量同步
	_, handledTrunc, err := tracker2.TryIncrementalSyncWithPage(
		context.Background(), drv, "main-115", "/Movies", moviesDir, true, 1,
		&vfs.ChangePage{Cursor: "300", Truncated: true}, taskCfg, cfg, nil,
	)
	if err != nil || handledTrunc {
		t.Fatalf("expected truncated prefetchedPage to fallback handled=false, got handled=%v err=%v", handledTrunc, err)
	}
}
