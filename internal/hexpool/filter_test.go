package hexpool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestResolveStrmShareScopesRespectsHexPoolExclude(t *testing.T) {
	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			MainCookies: []gcfg.CookieEntry{
				{Name: "115主号", Enabled: true, Cookie: "UID=1; CID=2; SEID=3"},
			},
		},
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "影视库", Enabled: true, Path: "/video/movies"},
				{Name: "私人录像", Enabled: true, Path: "/private/home", HexPoolExclude: true},
				{Name: "学习课程", Enabled: false, Path: "/courses/go", HexPoolExclude: true},
			},
		},
	}

	active := ResolveStrmShareScopes(cfg)
	if len(active) != 1 || active[0].Path != "/video/movies" {
		t.Fatalf("expected only 1 active scope /video/movies, got %+v", active)
	}
	excluded := ResolveExcludedStrmShareScopes(cfg)
	if len(excluded) != 2 || !excluded[0].Excluded || !excluded[1].Excluded {
		t.Fatalf("expected 2 excluded scopes, got %+v", excluded)
	}

	key1 := ShareScopesKey(cfg)
	cfg.HexPool.ExcludeDirs = []string{"私密"}
	key2 := ShareScopesKey(cfg)
	if key1 == key2 {
		t.Fatalf("expected ShareScopesKey to change when ExcludeDirs changes")
	}
	cfg.HexPool.MinFileSizeMB = 100
	key3 := ShareScopesKey(cfg)
	if key2 == key3 {
		t.Fatalf("expected ShareScopesKey to change when MinFileSizeMB changes")
	}
}

func TestPublishFilterExcludeDirsSamplesAndRecognizedMedia(t *testing.T) {
	store := openTestHexgateStore(t)

	orgSHA := strings.Repeat("a", 40)
	if err := store.DB.Create(&database.OrganizerRecord{
		Status:     "completed",
		SHA1:       orgSHA,
		TargetPath: "/video/movies/未带年份但已整理.mkv",
		TMDBID:     27205,
		TMDBTitle:  "盗梦空间",
		TMDBYear:   2010,
		MediaType:  "movie",
	}).Error; err != nil {
		t.Fatalf("seed organizer record: %v", err)
	}

	cfg := gcfg.HexPoolConfig{
		ExcludeDirs:         []string{"私密", "/video/学习资料", "BDMV"},
		MinFileSizeMB:       100,
		ExcludeSamples:      true,
		OnlyRecognizedMedia: true,
	}
	filter := newPublishFilter(cfg, store.DB)

	const mb = 1024 * 1024

	cases := []struct {
		name  string
		path  string
		file  string
		size  int64
		sha1  string
		allow bool
	}{
		{
			name:  "standard 4K movie",
			path:  "/video/movies/Dune.Part.Two.2024.2160p.WEB-DL.HEVC.mkv",
			file:  "Dune.Part.Two.2024.2160p.WEB-DL.HEVC.mkv",
			size:  800 * mb,
			allow: true,
		},
		{
			name:  "standard Emby parenthesized year movie",
			path:  "/video/movies/阿凡达 (2009)/阿凡达 (2009).mkv",
			file:  "阿凡达 (2009).mkv",
			size:  1200 * mb,
			allow: true,
		},
		{
			name:  "standard TV episode",
			path:  "/video/tv/三体/Season 01/三体.S01E01.mkv",
			file:  "三体.S01E01.mkv",
			size:  450 * mb,
			allow: true,
		},
		{
			name:  "full length movie with trailer in title (>300MB)",
			path:  "/video/movies/Trailer.Park.Boys.2006.1080p.BluRay.mkv",
			file:  "Trailer.Park.Boys.2006.1080p.BluRay.mkv",
			size:  900 * mb,
			allow: true,
		},
		{
			name:  "organizer matched movie without year",
			path:  "/video/movies/未带年份但已整理.mkv",
			file:  "未带年份但已整理.mkv",
			size:  600 * mb,
			sha1:  orgSHA,
			allow: true,
		},
		{
			name:  "excluded dir name segment",
			path:  "/video/movies/私密/Dune.2024.2160p.mkv",
			file:  "Dune.2024.2160p.mkv",
			size:  800 * mb,
			allow: false,
		},
		{
			name:  "excluded path prefix",
			path:  "/video/学习资料/Go实战/S01E01.mkv",
			file:  "S01E01.mkv",
			size:  500 * mb,
			allow: false,
		},
		{
			name:  "below min file size",
			path:  "/video/movies/Dune.2024.1080p.mkv",
			file:  "Dune.2024.1080p.mkv",
			size:  50 * mb,
			allow: false,
		},
		{
			name:  "sample trailer suffix",
			path:  "/video/movies/Dune.2024.1080p-trailer.mkv",
			file:  "Dune.2024.1080p-trailer.mkv",
			size:  150 * mb,
			allow: false,
		},
		{
			name:  "sample directory",
			path:  "/video/movies/Dune (2024)/Sample/Dune.2024.1080p.mkv",
			file:  "Dune.2024.1080p.mkv",
			size:  150 * mb,
			allow: false,
		},
		{
			name:  "BDMV stream clutter",
			path:  "/video/movies/Dune (2024)/BDMV/STREAM/00001.m2ts",
			file:  "00001.m2ts",
			size:  500 * mb,
			allow: false,
		},
		{
			name:  "personal phone camera video",
			path:  "/video/家庭/IMG_20250601_123456.MOV",
			file:  "IMG_20250601_123456.MOV",
			size:  300 * mb,
			allow: false,
		},
		{
			name:  "screen recording",
			path:  "/video/录屏/屏幕录制 2026-03-10.mp4",
			file:  "屏幕录制 2026-03-10.mp4",
			size:  250 * mb,
			allow: false,
		},
		{
			name:  "course lecture",
			path:  "/video/课程/第03讲 极限与连续.mp4",
			file:  "第03讲 极限与连续.mp4",
			size:  220 * mb,
			allow: false,
		},
		{
			name:  "random clip without media metadata",
			path:  "/video/misc/funny_cat.mp4",
			file:  "funny_cat.mp4",
			size:  180 * mb,
			allow: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := inferVideoMetaFromPath(tc.path, tc.file)
			item := &database.HexPoolPublishedFile{
				SHA1:       tc.sha1,
				FilePath:   tc.path,
				FileName:   tc.file,
				FileSize:   tc.size,
				MediaType:  meta.MediaType,
				TMDBTitle:  meta.Title,
				TMDBYear:   meta.Year,
				Season:     meta.Season,
				Episode:    meta.Episode,
				Quality:    meta.Quality,
				Source:     meta.Source,
				VideoCodec: meta.VideoCodec,
			}
			filter.EnrichItem(item)
			got := filter.AllowFile(tc.path, tc.file, tc.size, meta, item.TMDBID)
			if got != tc.allow {
				t.Fatalf("AllowFile(%q) = %v, want %v (meta=%+v tmdb=%d)", tc.path, got, tc.allow, meta, item.TMDBID)
			}
			if tc.sha1 == orgSHA && item.TMDBID != 27205 {
				t.Fatalf("expected organizer TMDB enrichment 27205, got %+v", item)
			}
		})
	}
}

func TestUserDisabledPersistsAcrossRescanAndFilterTighteningPrunesGateway(t *testing.T) {
	store := openTestHexgateStore(t)
	gw := newFakeHexPoolGateway(t)
	node := seedApprovedNode(gw, "node-filter-1", "Filter-Node")

	const mb int64 = 1024 * 1024
	shaMovie := strings.Repeat("1", 40)
	shaManual := strings.Repeat("2", 40)
	shaPrivate := strings.Repeat("3", 40)
	shaSmall := strings.Repeat("4", 40)
	shaExcludedTask := strings.Repeat("5", 40)

	drv := newFakeRapidDriver("")
	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "影音", Enabled: true, Path: "/video", DriverName: "115主号"},
				{Name: "私人任务", Enabled: true, Path: "/personal", DriverName: "115主号", HexPoolExclude: true},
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

	// 1. Excluded STRM task must be ignored by IngestStrmSync.
	sumEx, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/personal",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/personal/Home.2025.1080p.mkv", Name: "Home.2025.1080p.mkv", PickCode: "pc_ex", Size: 500 * mb, Sha1: shaExcludedTask},
		},
	})
	if err != nil {
		t.Fatalf("IngestStrmSync excluded failed: %v", err)
	}
	if sumEx.Scanned != 0 || store.HexPool.CountEnabledPublished(store.DB) != 0 {
		t.Fatalf("expected excluded STRM task to publish 0 files, got summary=%+v count=%d", sumEx, store.HexPool.CountEnabledPublished(store.DB))
	}

	// 2. Active STRM task ingests 4 videos before strict filters are turned on.
	sumInit, err := mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/video",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/video/电影/Dune.2024.2160p.WEB-DL.mkv", Name: "Dune.2024.2160p.WEB-DL.mkv", PickCode: "pc_1", Size: 800 * mb, Sha1: shaMovie},
			{Path: "/video/电影/ManualHide.2024.1080p.mkv", Name: "ManualHide.2024.1080p.mkv", PickCode: "pc_2", Size: 700 * mb, Sha1: shaManual},
			{Path: "/video/私密/IMG_20250101_0001.mp4", Name: "IMG_20250101_0001.mp4", PickCode: "pc_3", Size: 400 * mb, Sha1: shaPrivate},
			{Path: "/video/电影/Dune.2024.1080p-trailer.mkv", Name: "Dune.2024.1080p-trailer.mkv", PickCode: "pc_4", Size: 40 * mb, Sha1: shaSmall},
		},
	})
	if err != nil {
		t.Fatalf("initial ingest failed: %v", err)
	}
	if sumInit.Scanned != 4 || store.HexPool.CountEnabledPublished(store.DB) != 4 {
		t.Fatalf("expected 4 files published initially, got %+v", sumInit)
	}

	// 3. Manually disable shaManual and verify gateway deletion + persistence across full STRM re-ingest.
	manualRow, err := store.HexPool.FindEnabledBySHA1(store.DB, shaManual)
	if err != nil {
		t.Fatalf("FindEnabledBySHA1 manual: %v", err)
	}
	updated, err := mgr.SetPublishedUserDisabled(context.Background(), manualRow.ID, true)
	if err != nil || updated.Enabled || !updated.UserDisabled {
		t.Fatalf("SetPublishedUserDisabled(true) failed: err=%v row=%+v", err, updated)
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, shaManual); err == nil {
		t.Fatalf("expected shaManual to be disabled")
	}
	if cnt := store.HexPool.CountUserDisabledPublished(store.DB); cnt != 1 {
		t.Fatalf("expected 1 user-disabled file, got %d", cnt)
	}

	// Re-ingest the exact same full snapshot: shaManual MUST stay disabled and MUST NOT be re-uploaded!
	_, err = mgr.IngestStrmSync(context.Background(), StrmSyncInput{
		DriverName: "115主号",
		ScopePath:  "/video",
		FullScope:  true,
		Added: []StrmObservedFile{
			{Path: "/video/电影/Dune.2024.2160p.WEB-DL.mkv", Name: "Dune.2024.2160p.WEB-DL.mkv", PickCode: "pc_1", Size: 800 * mb, Sha1: shaMovie},
			{Path: "/video/电影/ManualHide.2024.1080p.mkv", Name: "ManualHide.2024.1080p.mkv", PickCode: "pc_2", Size: 700 * mb, Sha1: shaManual},
			{Path: "/video/私密/IMG_20250101_0001.mp4", Name: "IMG_20250101_0001.mp4", PickCode: "pc_3", Size: 400 * mb, Sha1: shaPrivate},
			{Path: "/video/电影/Dune.2024.1080p-trailer.mkv", Name: "Dune.2024.1080p-trailer.mkv", PickCode: "pc_4", Size: 40 * mb, Sha1: shaSmall},
		},
	})
	if err != nil {
		t.Fatalf("second ingest failed: %v", err)
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, shaManual); err == nil {
		t.Fatalf("expected user-disabled file to stay disabled across rescan")
	}

	// 4. Tighten filters (ExcludeDirs + MinFileSizeMB + ExcludeSamples + OnlyRecognizedMedia)
	// and run SyncStaleScopes: must immediately prune shaPrivate & shaSmall with 0 driver API calls!
	cfg.HexPool.ExcludeDirs = []string{"私密"}
	cfg.HexPool.MinFileSizeMB = 100
	cfg.HexPool.ExcludeSamples = true
	cfg.HexPool.OnlyRecognizedMedia = true

	sumPrune, err := mgr.SyncStaleScopes(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("SyncStaleScopes failed: %v", err)
	}
	if sumPrune.Pruned != 2 || sumPrune.RemovedFromGateway != 2 {
		t.Fatalf("expected 2 newly-filtered files pruned & removed from gateway, got %+v", sumPrune)
	}
	if cnt := store.HexPool.CountEnabledPublished(store.DB); cnt != 1 {
		t.Fatalf("expected only 1 enabled file (Dune) remaining, got %d", cnt)
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, shaMovie); err != nil {
		t.Fatalf("expected valid movie Dune to remain enabled: %v", err)
	}

	// 5. Restore manually disabled file -> becomes enabled again and re-pushed to gateway.
	restored, err := mgr.SetPublishedUserDisabled(context.Background(), manualRow.ID, false)
	if err != nil || !restored.Enabled || restored.UserDisabled {
		t.Fatalf("SetPublishedUserDisabled(false) failed: err=%v row=%+v", err, restored)
	}
	if cnt := store.HexPool.CountEnabledPublished(store.DB); cnt != 2 {
		t.Fatalf("expected 2 enabled files after restore, got %d", cnt)
	}
}
