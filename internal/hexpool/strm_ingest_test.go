package hexpool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func seedApprovedNode(gw *fakeHexPoolGateway, id, name string) *fakeGatewayNode {
	n := &fakeGatewayNode{
		ID:     id,
		Name:   name,
		Status: hexpoolproto.NodeStatusApproved,
		Token:  "tok_" + id,
	}
	gw.mu.Lock()
	gw.nodesByID[n.ID] = n
	gw.nodesByTk[n.Token] = n
	gw.mu.Unlock()
	return n
}

func TestIngestStrmFullSnapshotZeroDriverCallsAndScopedPrune(t *testing.T) {
	store := openTestHexgateStore(t)
	gw := newFakeHexPoolGateway(t)
	node := seedApprovedNode(gw, "node-strm-1", "STRM-Node")

	shaMovie1 := strings.Repeat("1", 40)
	shaMovie2 := strings.Repeat("2", 40)
	shaMovie3 := strings.Repeat("3", 40)
	shaTV1 := strings.Repeat("4", 40)

	drv := &incrementalFakeDriver{
		fakeRapidDriver: newFakeRapidDriver(""),
	}
	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "电影", Enabled: true, Path: "/video/movie", DriverName: "115主号"},
				{Name: "剧集", Enabled: true, Path: "/video/tv", DriverName: "115主号"},
			},
		},
		HexPool: gcfg.HexPoolConfig{
			Enabled:   true,
			PoolURL:   gw.URL(),
			NodeID:    node.ID,
			NodeToken: node.Token,
		},
	}
	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "115主号", nil
		},
	})

	// 1. Ingest full STRM snapshot for /video/movie and /video/tv with 0 calls to 115 driver.
	sum1, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/video/movie",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/video/movie/A.2024.1080p.mkv", Name: "A.2024.1080p.mkv", PickCode: "pc_a", Size: 1024, Sha1: shaMovie1},
			{Path: "/video/movie/B.2024.1080p.mkv", Name: "B.2024.1080p.mkv", PickCode: "pc_b", Size: 2048, Sha1: shaMovie2},
			{Path: "/video/movie/A.nfo", Name: "A.nfo", PickCode: "pc_nfo", Size: 50, Sha1: strings.Repeat("9", 40)},
		},
	})
	if err != nil {
		t.Fatalf("IngestStrmSync movie failed: %v", err)
	}
	if sum1.Scanned != 2 || sum1.Upserted != 2 || sum1.Pruned != 0 {
		t.Fatalf("unexpected movie ingest summary: %+v", sum1)
	}

	sumTV, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/video/tv",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/video/tv/Show/S01E01.mkv", Name: "S01E01.mkv", PickCode: "pc_tv1", Size: 4096, Sha1: shaTV1},
		},
	})
	if err != nil {
		t.Fatalf("IngestStrmSync tv failed: %v", err)
	}
	if sumTV.Scanned != 1 || sumTV.Upserted != 1 {
		t.Fatalf("unexpected tv ingest summary: %+v", sumTV)
	}

	// 2. Second full STRM snapshot for /video/movie removes B and adds C.
	// Must prune B ONLY inside /video/movie and MUST NOT touch /video/tv!
	sum2, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/video/movie",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/video/movie/A.2024.1080p.mkv", Name: "A.2024.1080p.mkv", PickCode: "pc_a", Size: 1024, Sha1: shaMovie1},
			{Path: "/video/movie/C.2025.2160p.mkv", Name: "C.2025.2160p.mkv", PickCode: "pc_c", Size: 8192, Sha1: shaMovie3},
		},
	})
	if err != nil {
		t.Fatalf("second IngestStrmSync movie failed: %v", err)
	}
	if sum2.Pruned != 1 || sum2.RemovedFromGateway != 1 {
		t.Fatalf("expected movie B pruned & removed from gateway, got %+v", sum2)
	}
	if cnt := store.HexPool.CountEnabledPublished(store.DB); cnt != 3 {
		t.Fatalf("expected 3 enabled published files (A, C, TV1), got %d", cnt)
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, shaTV1); err != nil {
		t.Fatalf("expected /video/tv file to remain untouched when pruning /video/movie: %v", err)
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, shaMovie2); err == nil {
		t.Fatalf("expected removed /video/movie/B to be disabled")
	}
	if drv.typedScanCalls != 0 || drv.changesCalls != 0 || drv.getInfoCalls != 0 {
		t.Fatalf("expected 0 115 driver API calls during full STRM reuse, got scan=%d changes=%d info=%d",
			drv.typedScanCalls, drv.changesCalls, drv.getInfoCalls)
	}
}

func TestIngestStrmIncrementalDeltaAndZeroChangeFastPath(t *testing.T) {
	store := openTestHexgateStore(t)
	gw := newFakeHexPoolGateway(t)
	node := seedApprovedNode(gw, "node-strm-2", "STRM-Delta")

	shaOld := strings.Repeat("A", 40)
	shaNew := strings.Repeat("B", 40)

	drv := &incrementalFakeDriver{
		fakeRapidDriver: newFakeRapidDriver(""),
		infoByID: map[string]*vfs.File{
			"f_new": {
				ID:       "f_new",
				Name:     "New.Film.2026.mkv",
				Size:     9999,
				PickCode: "pc_new",
				Sha1:     shaNew,
			},
		},
	}
	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "电影", Enabled: true, Path: "/video/movie", DriverName: "115主号"},
			},
		},
		HexPool: gcfg.HexPoolConfig{
			Enabled:   true,
			PoolURL:   gw.URL(),
			NodeID:    node.ID,
			NodeToken: node.Token,
		},
	}
	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "115主号", nil
		},
	})

	// Bootstrap via full STRM snapshot.
	if _, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/video/movie",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/video/movie/Old.Film.2024.mkv", Name: "Old.Film.2024.mkv", PickCode: "pc_old", Size: 1234, Sha1: shaOld},
		},
	}); err != nil {
		t.Fatalf("bootstrap ingest failed: %v", err)
	}

	// 0-change STRM incremental -> 0 115 API calls, 0 gateway calls.
	sum0, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName:  "115主号",
		ScopePath:   "/video/movie",
		Driver:      drv,
		Incremental: true,
	})
	if err != nil {
		t.Fatalf("0-change incremental ingest failed: %v", err)
	}
	if !sum0.Incremental || sum0.Scanned != 0 || sum0.Pruned != 0 {
		t.Fatalf("expected 0-change incremental summary, got %+v", sum0)
	}
	if drv.typedScanCalls != 0 || drv.changesCalls != 0 || drv.getInfoCalls != 0 {
		t.Fatalf("expected 0 driver calls on 0-change STRM incremental, got scan=%d changes=%d info=%d",
			drv.typedScanCalls, drv.changesCalls, drv.getInfoCalls)
	}

	// Delta: 1 added (Size missing, requires single GetFileInfo) + 1 removed path.
	sumDelta, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName:  "115主号",
		ScopePath:   "/video/movie",
		Driver:      drv,
		Incremental: true,
		Added: []StrmObservedFile{
			{RemoteID: "f_new", Path: "/video/movie/New.Film.2026.mkv", Name: "New.Film.2026.mkv", PickCode: "pc_new", Sha1: shaNew},
		},
		RemovedPaths: []string{"/video/movie/Old.Film.2024.mkv"},
	})
	if err != nil {
		t.Fatalf("delta incremental ingest failed: %v", err)
	}
	if !sumDelta.Incremental || sumDelta.Scanned != 1 || sumDelta.Upserted != 1 || sumDelta.Pruned != 1 || sumDelta.RemovedFromGateway != 1 {
		t.Fatalf("unexpected delta summary: %+v", sumDelta)
	}
	if drv.getInfoCalls != 1 || drv.typedScanCalls != 0 || drv.changesCalls != 0 {
		t.Fatalf("expected exactly 1 GetFileInfo call and 0 scans/changes, got info=%d scan=%d changes=%d",
			drv.getInfoCalls, drv.typedScanCalls, drv.changesCalls)
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, shaNew); err != nil {
		t.Fatalf("expected shaNew published: %v", err)
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, shaOld); err == nil {
		t.Fatalf("expected shaOld disabled")
	}
}

func TestSyncStaleScopesSkipsStrmRefreshedAndScansPausedOnly(t *testing.T) {
	store := openTestHexgateStore(t)
	gw := newFakeHexPoolGateway(t)
	node := seedApprovedNode(gw, "node-strm-3", "STRM-Fallback")

	shaFresh := strings.Repeat("5", 40)
	shaPaused := strings.Repeat("6", 40)

	drv := &incrementalFakeDriver{
		fakeRapidDriver: newFakeRapidDriver(""),
		flatFiles: []vfs.File{
			{
				ID:       "f_paused",
				CID:      "cid_paused",
				Name:     "Paused.Movie.2024.mkv",
				Path:     "/video/paused/Paused.Movie.2024.mkv",
				Size:     4096,
				PickCode: "pc_paused",
				Sha1:     shaPaused,
			},
		},
	}
	drv.dirs["/video/movie"] = &vfs.File{ID: "cid_movie", Name: "movie", IsDirFlag: 1}
	drv.dirs["/video/paused"] = &vfs.File{ID: "cid_paused", Name: "paused", IsDirFlag: 1}

	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "电影", Enabled: true, Path: "/video/movie", DriverName: "115主号"},
				{Name: "已暂停目录", Enabled: false, Path: "/video/paused", DriverName: "115主号"},
			},
		},
		HexPool: gcfg.HexPoolConfig{
			Enabled:   true,
			PoolURL:   gw.URL(),
			NodeID:    node.ID,
			NodeToken: node.Token,
		},
	}
	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "115主号", nil
		},
	})

	// 1. /video/movie was just refreshed by STRM task.
	if _, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/video/movie",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/video/movie/Fresh.2026.mkv", Name: "Fresh.2026.mkv", PickCode: "pc_fresh", Size: 2048, Sha1: shaFresh},
		},
	}); err != nil {
		t.Fatalf("IngestStrmSync fresh failed: %v", err)
	}

	// 2. Fallback SyncStaleScopes scans ONLY /video/paused (1 scan call, skipping /video/movie).
	sum1, err := mgr.SyncStaleScopes(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("SyncStaleScopes #1 failed: %v", err)
	}
	if drv.typedScanCalls != 1 {
		t.Fatalf("expected exactly 1 scan (only /video/paused), got %d", drv.typedScanCalls)
	}
	if sum1.Scanned != 1 || store.HexPool.CountEnabledPublished(store.DB) != 2 {
		t.Fatalf("expected 1 scanned + 2 total enabled, got sum=%+v total=%d", sum1, store.HexPool.CountEnabledPublished(store.DB))
	}

	// 3. Running SyncStaleScopes again while both scopes are fresh -> 0 115 scans!
	sum2, err := mgr.SyncStaleScopes(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("SyncStaleScopes #2 failed: %v", err)
	}
	if drv.typedScanCalls != 1 || sum2.Scanned != 0 {
		t.Fatalf("expected 0 additional scans when all scopes are fresh, got scanCalls=%d sum=%+v", drv.typedScanCalls, sum2)
	}
}

func TestStartTriggersInitialSyncOnce(t *testing.T) {
	store := openTestHexgateStore(t)
	gw := newFakeHexPoolGateway(t)
	node := seedApprovedNode(gw, "node-startup-1", "Startup Node")

	shaBoot := strings.Repeat("7", 40)
	drv := &incrementalFakeDriver{
		fakeRapidDriver: newFakeRapidDriver(""),
		flatFiles: []vfs.File{
			{
				ID:       "f_boot",
				CID:      "cid_movie",
				Name:     "Boot.2026.2160p.mkv",
				Path:     "/video/movie/Boot.2026.2160p.mkv",
				Size:     4096,
				PickCode: "pc_boot",
				Sha1:     shaBoot,
			},
		},
	}
	drv.dirs["/video/movie"] = &vfs.File{ID: "cid_movie", Name: "movie", IsDirFlag: 1}

	cfg := &gcfg.Config{
		HexPool: gcfg.HexPoolConfig{
			Enabled:             true,
			PoolURL:             gw.URL(),
			NodeID:              node.ID,
			NodeToken:           node.Token,
			AutoSyncIntervalMin: 360,
		},
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "电影", Enabled: true, Path: "/video/movie", DriverName: "115主号"},
			},
		},
	}

	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "115主号", nil
		},
	})
	mgr.startupSyncDelay = 15 * time.Millisecond

	mgr.Start()
	defer mgr.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if store.HexPool.CountEnabledPublished(store.DB) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := store.HexPool.CountEnabledPublished(store.DB); got != 1 {
		t.Fatalf("expected startup sync to publish 1 file, got %d (typedScanCalls=%d)", got, drv.getTypedScanCalls())
	}
	if got := drv.getTypedScanCalls(); got != 1 {
		t.Fatalf("expected exactly 1 startup scan, got %d", got)
	}

	// Plain Reload() without scope change must NOT trigger another sync.
	mgr.Reload()
	time.Sleep(50 * time.Millisecond)
	if got := drv.getTypedScanCalls(); got != 1 {
		t.Fatalf("expected Reload without scope change not to rescan, got %d", got)
	}
}

func TestStartSyncDebouncesRecentRestartUsingDBTimestamps(t *testing.T) {
	store := openTestHexgateStore(t)
	gw := newFakeHexPoolGateway(t)
	node := seedApprovedNode(gw, "node-restart-1", "Restart Node")

	shaBoot := strings.Repeat("8", 40)
	drv := &incrementalFakeDriver{
		fakeRapidDriver: newFakeRapidDriver(""),
		flatFiles: []vfs.File{
			{
				ID:       "f_restart",
				CID:      "cid_movie",
				Name:     "Restart.2026.2160p.mkv",
				Path:     "/video/movie/Restart.2026.2160p.mkv",
				Size:     4096,
				PickCode: "pc_restart",
				Sha1:     shaBoot,
			},
		},
	}
	drv.dirs["/video/movie"] = &vfs.File{ID: "cid_movie", Name: "movie", IsDirFlag: 1}

	cfg := &gcfg.Config{
		HexPool: gcfg.HexPoolConfig{
			Enabled:   true,
			PoolURL:   gw.URL(),
			NodeID:    node.ID,
			NodeToken: node.Token,
		},
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "电影", Enabled: true, Path: "/video/movie", DriverName: "115主号"},
			},
		},
	}

	// 1. First boot on empty DB -> must scan once.
	mgr1 := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "115主号", nil
		},
	})
	mgr1.startupSyncDelay = 15 * time.Millisecond
	mgr1.Start()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if drv.getTypedScanCalls() == 1 && store.HexPool.CountEnabledPublished(store.DB) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mgr1.Stop()
	if got := drv.getTypedScanCalls(); got != 1 {
		t.Fatalf("expected 1 scan on first boot, got %d", got)
	}

	// 2. Immediate restart (new Manager with empty in-memory scopeSyncedAt) within 6h -> must skip scan!
	mgr2 := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "115主号", nil
		},
	})
	mgr2.startupSyncDelay = 15 * time.Millisecond
	mgr2.Start()
	time.Sleep(80 * time.Millisecond)
	mgr2.Stop()
	if got := drv.getTypedScanCalls(); got != 1 {
		t.Fatalf("expected recent restart to debounce startup scan, got %d scans", got)
	}

	// 3. Restart after >6h (DB timestamps older than 6h) -> must scan again!
	oldTS := time.Now().UTC().Add(-8 * time.Hour)
	if err := store.DB.Table("hexpool_published_files").
		Where("sha1 = ?", shaBoot).
		Updates(map[string]any{"published_at": oldTS, "updated_at": oldTS}).Error; err != nil {
		t.Fatalf("backdate published row: %v", err)
	}
	mgr3 := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "115主号", nil
		},
	})
	mgr3.startupSyncDelay = 15 * time.Millisecond
	mgr3.Start()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if drv.getTypedScanCalls() == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mgr3.Stop()
	if got := drv.getTypedScanCalls(); got != 2 {
		t.Fatalf("expected restart after >6h to trigger startup scan, got %d scans", got)
	}
}

func TestIngestStrmSyncCanonicalizesPhysical115DriverName(t *testing.T) {
	store := openTestHexgateStore(t)
	gw := newFakeHexPoolGateway(t)
	node := seedApprovedNode(gw, "node-canon-1", "Canon Node")

	shaMovie := strings.Repeat("c", 40)
	drv := &incrementalFakeDriver{
		fakeRapidDriver: newFakeRapidDriver(""),
		flatFiles: []vfs.File{
			{
				ID:       "f_canon",
				CID:      "cid_daily",
				Name:     "Canon.2026.2160p.mkv",
				Path:     "/video/每日更新/Canon.2026.2160p.mkv",
				Size:     8192,
				PickCode: "pc_canon",
				Sha1:     shaMovie,
			},
		},
	}
	drv.dirs["/video/每日更新"] = &vfs.File{ID: "cid_daily", Name: "每日更新", IsDirFlag: 1}

	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			MainCookies: []gcfg.CookieEntry{
				{Name: "Qoo 微信小程序", Enabled: true, Cookie: "UID=1_A1_1;CID=c1;SEID=s1"},
				{Name: "Qoo TV", Enabled: true, Cookie: "UID=1_T1_1;CID=c2;SEID=s2"},
			},
		},
		HexPool: gcfg.HexPoolConfig{
			Enabled:   true,
			PoolURL:   gw.URL(),
			NodeID:    node.ID,
			NodeToken: node.Token,
		},
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "每日更新", Enabled: true, Path: "/video/每日更新", DriverName: "Qoo 微信小程序"},
			},
		},
	}

	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(driverName string) (RapidDriver, string, error) {
			return drv, "Qoo", nil
		},
	})

	// 1. STRM 侧传入物理 Cookie 名 "Qoo 微信小程序"，入库应归一化为逻辑账号名 "Qoo"。
	summary, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "Qoo 微信小程序",
		ScopePath:  "/video/每日更新",
		FullScope:  true,
		Added: []StrmObservedFile{{
			RemoteID: "f_canon",
			Path:     "/video/每日更新/Canon.2026.2160p.mkv",
			Name:     "Canon.2026.2160p.mkv",
			PickCode: "pc_canon",
			Size:     8192,
			Sha1:     shaMovie,
		}},
	})
	if err != nil {
		t.Fatalf("IngestStrmSync: %v", err)
	}
	if summary.Scanned != 1 {
		t.Fatalf("expected Scanned=1, got %+v", summary)
	}

	var rows []database.HexPoolPublishedFile
	if err := store.DB.Find(&rows).Error; err != nil {
		t.Fatalf("query hexpool_published_files: %v", err)
	}
	if len(rows) != 1 || rows[0].DriverName != "Qoo" || !rows[0].Enabled {
		t.Fatalf("expected 1 enabled row under canonical driver 'Qoo', got %+v", rows)
	}

	// 2. 后续 SyncStaleScopes 兜底对账不得把刚入库的 "Qoo" 行误下架。
	staleSummary, err := mgr.SyncStaleScopes(context.Background(), 6*time.Hour)
	if err != nil {
		t.Fatalf("SyncStaleScopes: %v", err)
	}
	if staleSummary.Pruned != 0 {
		t.Fatalf("expected Pruned=0 after canonicalized ingest, got %+v", staleSummary)
	}
	if got := store.HexPool.CountEnabledPublished(store.DB); got != 1 {
		t.Fatalf("expected 1 enabled row preserved, got %d", got)
	}
}

func TestFormatPublishSyncSummaryOmitsZeroCounts(t *testing.T) {
	if got := formatPublishSyncSummary(&PublishSyncSummary{}); got != "无变更" {
		t.Fatalf("all-zero summary = %q, want %q", got, "无变更")
	}
	got := formatPublishSyncSummary(&PublishSyncSummary{
		Scanned:            1,
		Upserted:           1,
		Pruned:             0,
		RemovedFromGateway: 0,
	})
	want := "扫描 1 条、上报网关 1 条"
	if got != want {
		t.Fatalf("mixed summary = %q, want %q", got, want)
	}
}
