package organizer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"gorm.io/gorm"
)

func TestTMDBGetByIDCacheAndHostFallback(t *testing.T) {
	var failHits atomic.Int32
	srvFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failHits.Add(1)
		http.Error(w, "upstream overloaded", http.StatusBadGateway)
	}))
	defer srvFail.Close()

	var okHits atomic.Int32
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/tv/901" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		okHits.Add(1)
		_, _ = w.Write([]byte(`{
			"id": 901,
			"name": "测试并发剧集",
			"original_name": "Concurrent Show",
			"original_language": "zh",
			"first_air_date": "2025-02-01",
			"genres": [{"id": 18}],
			"origin_country": ["CN"],
			"seasons": [{"season_number": 1, "name": "第 1 季", "air_date": "2025-02-01", "episode_count": 12}]
		}`))
	}))
	defer srvOK.Close()

	oldHosts := tmdbAPIHosts
	tmdbAPIHosts = []string{srvFail.URL, srvOK.URL}
	defer func() { tmdbAPIHosts = oldHosts }()

	client := NewTMDBClient("test-key", "zh-CN", "CN")

	// First call should fail over from srvFail to srvOK and populate byIDCache.
	m, err := client.GetByID(context.Background(), "tv", 901)
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if m.Title != "测试并发剧集" || m.Year != 2025 || len(m.Seasons) != 1 {
		t.Fatalf("unexpected match: %+v", m)
	}
	if failHits.Load() != 1 || okHits.Load() != 1 {
		t.Fatalf("expected 1 fail hit and 1 ok hit, got fail=%d ok=%d", failHits.Load(), okHits.Load())
	}

	// Concurrent follow-up calls must hit byIDCache without any extra HTTP traffic.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := client.GetByID(context.Background(), "tv", 901)
			if err != nil {
				t.Errorf("cached GetByID failed: %v", err)
				return
			}
			if got.ID != 901 || got.Title != "测试并发剧集" {
				t.Errorf("unexpected cached match: %+v", got)
			}
		}()
	}
	wg.Wait()

	if okHits.Load() != 1 || failHits.Load() != 1 {
		t.Fatalf("expected cached GetByID to issue 0 extra requests, got fail=%d ok=%d", failHits.Load(), okHits.Load())
	}
}

func TestTMDBSearchOptionsParallelPreservesOrder(t *testing.T) {
	var detailHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/search/movie":
			_, _ = w.Write([]byte(`{"results":[
				{"id":101,"title":"Alpha","release_date":"2021-01-01","vote_average":8.0,"popularity":90},
				{"id":102,"title":"Beta","release_date":"2022-01-01","vote_average":7.5,"popularity":80},
				{"id":103,"title":"Gamma","release_date":"2023-01-01","vote_average":7.0,"popularity":70},
				{"id":104,"title":"Delta","release_date":"2024-01-01","vote_average":6.5,"popularity":60}
			]}`))
		case "/3/movie/101":
			detailHits.Add(1)
			time.Sleep(15 * time.Millisecond)
			_, _ = w.Write([]byte(`{"id":101,"title":"阿尔法","release_date":"2021-01-01","runtime":101}`))
		case "/3/movie/102":
			detailHits.Add(1)
			_, _ = w.Write([]byte(`{"id":102,"title":"贝塔","release_date":"2022-01-01","runtime":102}`))
		case "/3/movie/103":
			detailHits.Add(1)
			time.Sleep(8 * time.Millisecond)
			_, _ = w.Write([]byte(`{"id":103,"title":"伽马","release_date":"2023-01-01","runtime":103}`))
		case "/3/movie/104":
			detailHits.Add(1)
			_, _ = w.Write([]byte(`{"id":104,"title":"德尔塔","release_date":"2024-01-01","runtime":104}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldHosts := tmdbAPIHosts
	tmdbAPIHosts = []string{srv.URL}
	defer func() { tmdbAPIHosts = oldHosts }()

	client := NewTMDBClient("test-key", "zh-CN", "CN")
	opts, err := client.SearchOptions(context.Background(), "movie", "Alpha", 0)
	if err != nil {
		t.Fatalf("SearchOptions failed: %v", err)
	}
	wantIDs := []int{101, 102, 103, 104}
	wantTitles := []string{"阿尔法", "贝塔", "伽马", "德尔塔"}
	if len(opts) != len(wantIDs) {
		t.Fatalf("got %d options, want %d", len(opts), len(wantIDs))
	}
	for i := range wantIDs {
		if opts[i].ID != wantIDs[i] || opts[i].Title != wantTitles[i] {
			t.Fatalf("option[%d] = (%d, %q), want (%d, %q)", i, opts[i].ID, opts[i].Title, wantIDs[i], wantTitles[i])
		}
	}
	if detailHits.Load() != 4 {
		t.Fatalf("detailHits = %d, want 4", detailHits.Load())
	}

	// Follow-up GetByID should reuse byIDCache populated by SearchOptions.
	got, err := client.GetByID(context.Background(), "movie", 103)
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if got.Title != "伽马" || got.Runtime != 103 {
		t.Fatalf("unexpected cached movie: %+v", got)
	}
	if detailHits.Load() != 4 {
		t.Fatalf("expected 0 extra detail HTTP calls after SearchOptions, got %d", detailHits.Load())
	}
}

func TestTMDBFetchSubscriptionDetailsUsesSeasonCache(t *testing.T) {
	var seasonHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/777":
			_, _ = w.Write([]byte(`{
				"id": 777,
				"name": "多季测试剧",
				"original_name": "Multi Season Show",
				"original_language": "zh",
				"first_air_date": "2022-01-01",
				"status": "Returning Series",
				"seasons": [
					{"season_number": 1, "name": "S1", "air_date": "2022-01-01", "episode_count": 2},
					{"season_number": 2, "name": "S2", "air_date": "2023-01-01", "episode_count": 2},
					{"season_number": 3, "name": "S3", "air_date": "2024-01-01", "episode_count": 2},
					{"season_number": 4, "name": "S4", "air_date": "2025-01-01", "episode_count": 2}
				]
			}`))
		case "/3/tv/777/season/1", "/3/tv/777/season/2", "/3/tv/777/season/3", "/3/tv/777/season/4":
			seasonHits.Add(1)
			seasonNum := r.URL.Path[len("/3/tv/777/season/"):]
			_, _ = fmt.Fprintf(w, `{"episodes":[
				{"episode_number":1,"name":"S%sE1","air_date":"2024-01-01"},
				{"episode_number":2,"name":"S%sE2","air_date":"2024-01-08"}
			]}`, seasonNum, seasonNum)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldHosts := tmdbAPIHosts
	tmdbAPIHosts = []string{srv.URL}
	defer func() { tmdbAPIHosts = oldHosts }()

	client := NewTMDBClient("test-key", "zh-CN", "CN")
	details, err := client.FetchSubscriptionDetails(context.Background(), "tv", 777)
	if err != nil {
		t.Fatalf("FetchSubscriptionDetails failed: %v", err)
	}
	if len(details.Seasons) != 4 {
		t.Fatalf("got %d seasons, want 4", len(details.Seasons))
	}
	for i, s := range details.Seasons {
		if s.SeasonNumber != i+1 || len(s.Episodes) != 2 {
			t.Fatalf("season[%d] mismatch: %+v", i, s)
		}
	}
	if seasonHits.Load() != 4 {
		t.Fatalf("seasonHits = %d, want 4", seasonHits.Load())
	}

	// Subsequent GetSeasonEpisodes must hit seasonEpisodesCache with 0 HTTP requests.
	eps, err := client.GetSeasonEpisodes(context.Background(), 777, 3)
	if err != nil || len(eps) != 2 || eps[0].Name != "S3E1" {
		t.Fatalf("cached GetSeasonEpisodes unexpected: eps=%+v err=%v", eps, err)
	}
	if seasonHits.Load() != 4 {
		t.Fatalf("expected 0 extra season HTTP calls, got %d", seasonHits.Load())
	}
}

func TestMetadataFanartDiskCheckCacheAndShowNFODedupe(t *testing.T) {
	var personHits atomic.Int32
	var fanartHits atomic.Int32
	var tvDetailHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/30":
			tvDetailHits.Add(1)
			_, _ = w.Write([]byte(`{
				"id":30,"name":"刮削缓存剧","original_name":"Cache Show","overview":"简介",
				"first_air_date":"2024-05-01","episode_run_time":[45],"vote_average":8.5,
				"genres":[{"name":"剧情"}],
				"credits":{"cast":[
					{"id":11,"name":"Actor One","character":"R1","order":0},
					{"id":12,"name":"Actor Two","character":"R2","order":1},
					{"id":13,"name":"Actor Three","character":"R3","order":2}
				],"crew":[]},
				"images":{"logos":[]},
				"external_ids":{"tvdb_id":3030}
			}`))
		case "/3/person/11/alternative_names":
			personHits.Add(1)
			time.Sleep(10 * time.Millisecond)
			_, _ = w.Write([]byte(`{"results":[{"name":"演员一"}]}`))
		case "/3/person/12/alternative_names":
			personHits.Add(1)
			_, _ = w.Write([]byte(`{"results":[{"name":"演员二"}]}`))
		case "/3/person/13/alternative_names":
			personHits.Add(1)
			_, _ = w.Write([]byte(`{"results":[{"name":"演员三"}]}`))
		case "/3/tv/30/season/1/episode/1", "/3/tv/30/season/1/episode/2", "/3/tv/30/season/1/episode/3":
			ep := r.URL.Path[len("/3/tv/30/season/1/episode/"):]
			_, _ = fmt.Fprintf(w, `{"name":"第%s集","overview":"内容","air_date":"2024-05-0%s","vote_average":8.0,"credits":{"cast":[],"guest_stars":[],"crew":[]}}`, ep, ep)
		case "/fanart/tv/3030":
			fanartHits.Add(1)
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldHosts := tmdbAPIHosts
	oldFanartBase := fanartAPIBaseURL
	tmdbAPIHosts = []string{srv.URL}
	fanartAPIBaseURL = srv.URL + "/fanart"
	defer func() {
		tmdbAPIHosts = oldHosts
		fanartAPIBaseURL = oldFanartBase
	}()

	root := t.TempDir()
	showDir := filepath.Join(root, "刮削缓存剧 (2024)")
	seasonDir := filepath.Join(showDir, "Season 01")
	if err := os.MkdirAll(seasonDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Pre-create banner.jpg so Banner-only Fanart config makes 0 Fanart HTTP calls.
	if err := os.WriteFile(filepath.Join(showDir, "banner.jpg"), []byte("existing-banner"), 0644); err != nil {
		t.Fatal(err)
	}

	client := NewTMDBClient("test-key", "zh-CN", "CN")
	match := &TMDBMatch{ID: 30, Title: "刮削缓存剧", Year: 2024, Type: "tv"}

	// Episode 1 with Banner: true (already on disk) -> 0 fanart API calls.
	ep1 := filepath.Join(seasonDir, "刮削缓存剧 - S01E01.mkv")
	if err := os.WriteFile(ep1, []byte("v"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := scrapeMetadata(context.Background(), client, gcfg.LocalMetadataConfig{
		Enabled: true, NFO: true, FanartAPIKey: "fan-key", Banner: true,
	}, match, ep1, ParsedName{Season: 1, Episode: 1}); err != nil {
		t.Fatalf("ep1 scrape failed: %v", err)
	}
	if fanartHits.Load() != 0 {
		t.Fatalf("expected 0 fanart API calls when banner.jpg exists on disk, got %d", fanartHits.Load())
	}

	// Verify cast order in tvshow.nfo matches original cast order.
	showNFOBytes, err := os.ReadFile(filepath.Join(showDir, "tvshow.nfo"))
	if err != nil {
		t.Fatal(err)
	}
	showNFO := string(showNFOBytes)
	i1 := strings.Index(showNFO, "<name>演员一</name>")
	i2 := strings.Index(showNFO, "<name>演员二</name>")
	i3 := strings.Index(showNFO, "<name>演员三</name>")
	if i1 < 0 || i2 < 0 || i3 < 0 || !(i1 < i2 && i2 < i3) {
		t.Fatalf("cast order not preserved in tvshow.nfo: %s", showNFO)
	}

	// Remove tvshow.nfo to verify writtenShowNFO skips re-writing for ep2 & ep3 in the same client run.
	if err := os.Remove(filepath.Join(showDir, "tvshow.nfo")); err != nil {
		t.Fatal(err)
	}

	// Episodes 2 & 3 with Thumb: true (missing on disk, Fanart returns empty {}) -> only 1 Fanart API call total via fanartCache.
	for ep := 2; ep <= 3; ep++ {
		epPath := filepath.Join(seasonDir, fmt.Sprintf("刮削缓存剧 - S01E%02d.mkv", ep))
		if err := os.WriteFile(epPath, []byte("v"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := scrapeMetadata(context.Background(), client, gcfg.LocalMetadataConfig{
			Enabled: true, NFO: true, FanartAPIKey: "fan-key", Thumb: true,
		}, match, epPath, ParsedName{Season: 1, Episode: ep}); err != nil {
			t.Fatalf("ep%d scrape failed: %v", ep, err)
		}
	}

	if _, err := os.Stat(filepath.Join(showDir, "tvshow.nfo")); !os.IsNotExist(err) {
		t.Fatalf("expected tvshow.nfo not to be rewritten for episodes 2..3 in same run")
	}
	if fanartHits.Load() != 1 {
		t.Fatalf("expected fanartCache to coalesce fanart requests to 1, got %d", fanartHits.Load())
	}
	if tvDetailHits.Load() != 1 {
		t.Fatalf("expected tv details cached to 1 hit, got %d", tvDetailHits.Load())
	}
	if personHits.Load() != 3 {
		t.Fatalf("expected 3 unique person alternative_name hits, got %d", personHits.Load())
	}
}

func TestDownloadHistoryHintRunCacheAndEpisodePlanCache(t *testing.T) {
	store := newLocalTaskTestStore(t)
	if err := store.DB.AutoMigrate(
		&database.MediaPipelineJob{},
		&database.ShareTransferSnapshot{},
		&database.MediaItem{},
		&database.Subscription{},
		&database.ResourceCandidate{},
		&database.SubscriptionAttempt{},
		&database.DownloadEpisodePlan{},
	); err != nil {
		t.Fatal(err)
	}
	store.EpisodePlans = database.NewDownloadEpisodePlanStore()

	job := &database.MediaPipelineJob{
		CorrelationID:  "corr-wave3-1",
		TMDBID:         5566,
		MediaType:      "tv",
		CanonicalTitle: "历史提示测试剧",
	}
	if err := store.DB.Create(job).Error; err != nil {
		t.Fatal(err)
	}
	topJSON, _ := json.Marshal([]string{"History.Show.S01.2025"})
	filesJSON, _ := json.Marshal([]shareTransferOriginalFile{
		{Path: "History.Show.S01.2025/History.Show.S01E01.mkv", Name: "History.Show.S01E01.mkv"},
	})
	if err := store.DB.Create(&database.ShareTransferSnapshot{
		PipelineJobID: job.ID,
		TopLevelJSON:  string(topJSON),
		FilesJSON:     string(filesJSON),
	}).Error; err != nil {
		t.Fatal(err)
	}
	item := &database.MediaItem{Kind: "tv", TMDBID: 7788, Title: "Attempt Only Show"}
	if err := store.DB.Create(item).Error; err != nil {
		t.Fatal(err)
	}
	sub := &database.Subscription{MediaItemID: item.ID, Status: "active"}
	if err := store.DB.Create(sub).Error; err != nil {
		t.Fatal(err)
	}
	cand := &database.ResourceCandidate{
		Fingerprint: "fp-wave3-1",
		SourceKind:  "pt",
		Title:       "Attempt.Only.Show.2025.1080p",
	}
	if err := store.DB.Create(cand).Error; err != nil {
		t.Fatal(err)
	}
	candID := cand.ID
	if err := store.DB.Create(&database.SubscriptionAttempt{
		SubscriptionID: sub.ID,
		CandidateID:    &candID,
		DeliveryMethod: "pt",
		Status:         database.AttemptStatusCompleted,
	}).Error; err != nil {
		t.Fatal(err)
	}
	jobID := job.ID
	if err := store.DB.Create(&database.DownloadEpisodePlan{
		PlanKey:        "plan-wave3-1",
		PipelineJobID:  &jobID,
		TMDBID:         5566,
		MediaType:      "tv",
		FilePath:       "History.Show.S01.2025/History.Show.S01E01.mkv",
		SourceSeason:   1,
		SourceEpisode:  1,
		OrganizeStatus: "planned",
	}).Error; err != nil {
		t.Fatal(err)
	}

	var queryCount atomic.Int32
	if err := store.DB.Callback().Query().Before("gorm:query").Register("wave3_count_queries", func(db *gorm.DB) {
		queryCount.Add(1)
	}); err != nil {
		t.Fatal(err)
	}

	svc := &Service{store: store}
	ctx := withOrganizerRunCache(context.Background())

	// 50 repeated history hint lookups under runCache should preload tables only once.
	for i := 0; i < 50; i++ {
		h1 := svc.lookupDownloadHistoryHintCtx(ctx, "History.Show.S01E01.mkv", "tv")
		if h1 == nil || h1.TMDBID != 5566 {
			t.Fatalf("iter %d snapshot lookup got %+v, want TMDB 5566", i, h1)
		}
		h2 := svc.lookupDownloadHistoryHintCtx(ctx, "Attempt.Only.Show.2025.1080p.mkv", "tv")
		if h2 == nil || h2.TMDBID != 7788 {
			t.Fatalf("iter %d attempt lookup got %+v, want TMDB 7788", i, h2)
		}
	}
	queriesAfterHistory := queryCount.Load()
	if queriesAfterHistory > 10 {
		t.Fatalf("expected O(1) preload queries for 100 history lookups, got %d SQL queries", queriesAfterHistory)
	}

	// 20 repeated episode plan lookups for the same pipelineJobID should issue only 1 SQL query.
	for i := 0; i < 20; i++ {
		idx := svc.loadEpisodePlanIndexCtx(ctx, job.ID)
		if idx == nil || idx.match("History.Show.S01.2025/History.Show.S01E01.mkv", "History.Show.S01E01.mkv") == nil {
			t.Fatalf("iter %d episode plan lookup failed", i)
		}
	}
	planQueries := queryCount.Load() - queriesAfterHistory
	if planQueries != 1 {
		t.Fatalf("expected 1 SQL query for 20 episode plan lookups, got %d", planQueries)
	}
}

func TestPathCacheChildrenIndexAndRenamedPathTracker(t *testing.T) {
	cache := newOrganizerPathCache(nil)
	cache.preloadTree("video/待整理", []vfs.File{
		{ID: "d1", Name: "ShowA", Path: "video/待整理/ShowA", IsDirFlag: 1},
		{ID: "f1", Name: "E01.mkv", Path: "video/待整理/ShowA/E01.mkv"},
		{ID: "f2", Name: "E02.mkv", Path: "video/待整理/ShowA/E02.mkv"},
		{ID: "d2", Name: "ShowB", Path: "video/待整理/ShowB", IsDirFlag: 1},
		{ID: "f3", Name: "E01.mkv", Path: "video/待整理/ShowB/E01.mkv"},
	})

	children, ok := cache.cachedDirectChildren("video/待整理/ShowA")
	if !ok || len(children) != 2 {
		t.Fatalf("initial ShowA children = %d (ok=%v), want 2", len(children), ok)
	}

	// Move ShowA directory -> ShowA_Renamed; children index must follow.
	dirFile := cache.getFile("video/待整理/ShowA")
	dirFile.Name = "ShowA_Renamed"
	cache.moveCachedPath("video/待整理/ShowA", "video/待整理/ShowA_Renamed", dirFile)

	if oldChildren, oldOK := cache.cachedDirectChildren("video/待整理/ShowA"); oldOK || len(oldChildren) != 0 {
		t.Fatalf("old ShowA should be evicted, got len=%d ok=%v", len(oldChildren), oldOK)
	}
	newChildren, newOK := cache.cachedDirectChildren("video/待整理/ShowA_Renamed")
	if !newOK || len(newChildren) != 2 {
		t.Fatalf("renamed ShowA children = %d (ok=%v), want 2", len(newChildren), newOK)
	}
	names := []string{newChildren[0].Name, newChildren[1].Name}
	sort.Strings(names)
	if names[0] != "E01.mkv" || names[1] != "E02.mkv" {
		t.Fatalf("unexpected moved child names: %v", names)
	}

	// Delete one file and verify children index updates.
	cache.deletePath("video/待整理/ShowA_Renamed/E01.mkv")
	afterDel, ok := cache.cachedDirectChildren("video/待整理/ShowA_Renamed")
	if !ok || len(afterDel) != 1 || afterDel[0].Name != "E02.mkv" {
		t.Fatalf("after deletePath children = %+v (ok=%v)", afterDel, ok)
	}

	// Verify renamedPathTracker matches legacy applyRenamedPath across exact, parent dir, and nested dir renames.
	tracker := newRenamedPathTracker()
	legacy := make(map[string]string)
	addRename := func(oldP, newP string, isDir bool) {
		tracker.record(oldP, newP, isDir)
		legacy[oldP] = newP
	}
	addRename("video/raw/ShowA", "video/raw/ShowA (2024)", true)
	addRename("video/raw/ShowA/Season 1", "video/raw/ShowA (2024)/Season 01", true)
	addRename("video/raw/Movie/old.mkv", "video/raw/Movie/new.mkv", false)

	cases := []string{
		"video/raw/Movie/old.mkv",
		"video/raw/ShowA/E01.mkv",
		"video/raw/ShowA/Season 1/E02.mkv",
		"video/raw/ShowA/Season 1/Sub/E02.ass",
		"video/raw/Other/untouched.mkv",
	}
	for _, tc := range cases {
		got := tracker.apply(tc)
		want := applyRenamedPath(tc, legacy)
		if got != want {
			t.Fatalf("path %q: tracker.apply=%q != legacy=%q", tc, got, want)
		}
	}
}

func BenchmarkParseMediaName_Batch(b *testing.B) {
	samples := []string{
		"Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.HEVC.DV.P8.TrueHD.7.1.Atmos-Framestor.mkv",
		"[ANi] 葬送的芙莉莲 / Sousou no Frieren - 28 [1080P][Baha][WEB-DL][AAC AVC][CHT].mp4",
		"种地吧.Become.a.Farmer.S02E12.20240406.上集.2160p.WEB-DL.H265.HDR10.DDP5.1.mkv",
		"名侦探柯南.第１１２３话.2024.1080p.WEB-DL.H264.AAC.mp4",
		"The.Last.of.Us.S01E03.Long.Long.Time.2160p.MAX.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-NTb.mkv",
		"流浪地球2.The.Wandering.Earth.II.2023.2160p.WEB-DL.H265.10bit.HDR.DDP5.1.Atmos.mkv",
		"【中字】奔跑吧.第十二季.20240510.第03期.1080p.mp4",
		"Severance.S02E09.1080p.ATVP.WEB-DL.DDP5.1.Atmos.H.264-FLUX.mkv",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, name := range samples {
			_ = ParseMediaName(name)
		}
	}
}

func BenchmarkTMDBGetByID_Cached(b *testing.B) {
	client := NewTMDBClient("bench-key", "zh-CN", "CN")
	client.storeByIDCache("tv", 1001, &TMDBMatch{
		ID:       1001,
		Title:    "缓存命中剧集",
		Year:     2024,
		Type:     "tv",
		GenreIDs: []int{18, 9648},
		Seasons: []TMDBSeasonSummary{
			{Number: 1, Name: "Season 1", AirDateYear: 2024, EpisodeCount: 24},
		},
	})
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m, err := client.GetByID(ctx, "tv", 1001)
		if err != nil || m == nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCachedDirectChildren_1000(b *testing.B) {
	cache := newOrganizerPathCache(nil)
	entries := make([]vfs.File, 0, 1025)
	for d := 0; d < 25; d++ {
		dirPath := fmt.Sprintf("video/待整理/Show_%02d", d)
		entries = append(entries, vfs.File{
			ID:        fmt.Sprintf("d_%02d", d),
			Name:      fmt.Sprintf("Show_%02d", d),
			Path:      dirPath,
			IsDirFlag: 1,
		})
		for f := 0; f < 40; f++ {
			entries = append(entries, vfs.File{
				ID:   fmt.Sprintf("f_%02d_%02d", d, f),
				Name: fmt.Sprintf("Show_%02d.S01E%02d.mkv", d, f+1),
				Path: fmt.Sprintf("%s/Show_%02d.S01E%02d.mkv", dirPath, d, f+1),
			})
		}
	}
	cache.preloadTree("video/待整理", entries)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		children, ok := cache.cachedDirectChildren("video/待整理/Show_12")
		if !ok || len(children) != 40 {
			b.Fatalf("unexpected children: len=%d ok=%v", len(children), ok)
		}
	}
}

func BenchmarkRenamedPathTracker_Apply_500(b *testing.B) {
	tracker := newRenamedPathTracker()
	for d := 0; d < 5; d++ {
		tracker.record(
			fmt.Sprintf("video/待整理/Dir_%02d", d),
			fmt.Sprintf("video/待整理/Dir_%02d (2024)", d),
			true,
		)
	}
	for i := 0; i < 500; i++ {
		tracker.record(
			fmt.Sprintf("video/待整理/Misc/file_%04d.mkv", i),
			fmt.Sprintf("video/待整理/Misc/renamed_%04d.mkv", i),
			false,
		)
	}
	target := "video/待整理/Dir_03/Season 01/Episode_05.mkv"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := tracker.apply(target)
		if out == target {
			b.Fatal("expected path rewrite")
		}
	}
}

func BenchmarkApplyRenamedPath_Legacy_500(b *testing.B) {
	renamed := make(map[string]string, 505)
	for d := 0; d < 5; d++ {
		renamed[fmt.Sprintf("video/待整理/Dir_%02d", d)] = fmt.Sprintf("video/待整理/Dir_%02d (2024)", d)
	}
	for i := 0; i < 500; i++ {
		renamed[fmt.Sprintf("video/待整理/Misc/file_%04d.mkv", i)] = fmt.Sprintf("video/待整理/Misc/renamed_%04d.mkv", i)
	}
	target := "video/待整理/Dir_03/Season 01/Episode_05.mkv"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := applyRenamedPath(target, renamed)
		if out == target {
			b.Fatal("expected path rewrite")
		}
	}
}

func BenchmarkDownloadHistoryHint_Preloaded(b *testing.B) {
	idx := &downloadHistoryHintIndex{
		snapshotExactLower: make(map[string]rankedHistoryHint, 200),
		snapshotNormTop:    make(map[string]rankedHistoryHint, 100),
		snapshotNormFile:   make(map[string]rankedHistoryHint, 200),
		attemptTitles:      make([]normalizedHistoryTitle, 0, 100),
	}
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("bench.show.%03d.s01e01.mkv", i)
		hint := downloadHistoryHint{TMDBID: 1000 + i, MediaType: "tv"}
		idx.snapshotExactLower[name] = rankedHistoryHint{rank: i, hint: hint}
		idx.snapshotNormFile[normalizeForMatch(name)] = rankedHistoryHint{rank: i, hint: hint}
	}
	for i := 0; i < 100; i++ {
		idx.attemptTitles = append(idx.attemptTitles, normalizedHistoryTitle{
			normTitle: fmt.Sprintf("attempt show %03d 2024", i),
			hint:      downloadHistoryHint{TMDBID: 2000 + i, MediaType: "tv"},
		})
	}
	ctx := withOrganizerRunCache(context.Background())
	organizerRunCacheFromContext(ctx).historyByType["tv"] = idx
	svc := &Service{store: &database.Store{DB: &gorm.DB{}}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h := svc.lookupDownloadHistoryHintCtx(ctx, "Bench.Show.150.S01E01.mkv", "tv")
		if h == nil || h.TMDBID != 1150 {
			b.Fatalf("unexpected hint: %+v", h)
		}
	}
}

func BenchmarkVarietyAirDateAlign_200(b *testing.B) {
	baseDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	tmdbEps := make([]TMDBEpisodeSummary, 0, 200)
	parsedEps := make([]ParsedName, 0, 200)
	for i := 0; i < 200; i++ {
		d := baseDate.AddDate(0, 0, i*2).Format("2006-01-02")
		tmdbEps = append(tmdbEps, TMDBEpisodeSummary{
			Number:  i + 1,
			Name:    fmt.Sprintf("第%d期", i+1),
			AirDate: d,
		})
		parsedEps = append(parsedEps, ParsedName{
			Title:   "测试综艺",
			Season:  1,
			Episode: i + 1,
			AirDate: d,
		})
	}
	match := &TMDBMatch{
		ID:       8888,
		Title:    "测试综艺",
		Type:     "tv",
		GenreIDs: []int{10764},
		Seasons: []TMDBSeasonSummary{
			{
				Number:       1,
				Name:         "Season 1",
				AirDateYear:  2024,
				EpisodeCount: 200,
				Episodes:     tmdbEps,
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := alignEpisodesWithMatch(parsedEps, match)
		if len(res) != 200 || res[199].Episode != 200 {
			b.Fatalf("unexpected align result: len=%d last=%+v", len(res), res[len(res)-1])
		}
	}
}
