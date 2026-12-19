package database

import (
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openWave5TestDB(tb testing.TB) *gorm.DB {
	tb.Helper()
	dbPath := filepath.Join(tb.TempDir(), "wave5.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		tb.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&HexPoolPublishedFile{},
		&MediaSegment{},
		&MediaSeasonIntroMark{},
		&SegmentSourceCircuitState{},
		&SegmentBackfillQueue{},
	); err != nil {
		tb.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestUpsertPublishedBatchPreservesUserDisabledAndTMDB(t *testing.T) {
	db := openWave5TestDB(t)
	store := NewHexPoolStore()

	// Seed an existing row with UserDisabled=true and TMDB metadata
	existing := &HexPoolPublishedFile{
		DriverName:    "drv-a",
		PickCode:      "pc-1",
		FileName:      "Movie.A.mkv",
		FilePath:      "/Movies/Movie.A.mkv",
		FileSize:      1024,
		SHA1:          "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		Enabled:       false,
		UserDisabled:  true,
		TMDBID:        550,
		MediaType:     "movie",
		TMDBTitle:     "Fight Club",
		PublishOrigin: "manual",
	}
	if err := store.UpsertPublished(db, existing); err != nil {
		t.Fatalf("seed UpsertPublished: %v", err)
	}

	// Batch upsert includes:
	// 1) Duplicate of existing with incoming TMDBID=0 & Enabled=true (must preserve UserDisabled & TMDB)
	// 2) Duplicate entry in the same batch for a new SHA1 (last wins, no UNIQUE conflict)
	batch := []HexPoolPublishedFile{
		{
			DriverName:    "drv-a",
			PickCode:      "pc-1-updated",
			FileName:      "Movie.A.2160p.mkv",
			FilePath:      "/Movies/Movie.A.2160p.mkv",
			FileSize:      2048,
			SHA1:          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Enabled:       true,
			PublishOrigin: "strm",
		},
		{
			DriverName:    "drv-a",
			PickCode:      "pc-2-old",
			FileName:      "Show.S01E01.mkv",
			FilePath:      "/TV/Show.S01E01.mkv",
			FileSize:      512,
			SHA1:          "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
			Enabled:       true,
			TMDBID:        1399,
			MediaType:     "tv",
			TMDBTitle:     "Game of Thrones",
		},
		{
			DriverName:    "drv-a",
			PickCode:      "pc-2-new",
			FileName:      "Show.S01E01.Remux.mkv",
			FilePath:      "/TV/Show.S01E01.Remux.mkv",
			FileSize:      4096,
			SHA1:          "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Enabled:       true,
			TMDBID:        1399,
			MediaType:     "tv",
			TMDBTitle:     "Game of Thrones",
		},
	}

	merged, err := store.UpsertPublishedBatch(db, batch)
	if err != nil {
		t.Fatalf("UpsertPublishedBatch: %v", err)
	}
	if len(merged) != 2 {
		t.Fatalf("expected 2 deduplicated merged rows, got %d", len(merged))
	}

	var row1 HexPoolPublishedFile
	if err := db.Where("driver_name = ? AND sha1 = ?", "drv-a", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA").First(&row1).Error; err != nil {
		t.Fatalf("load row1: %v", err)
	}
	if row1.Enabled || !row1.UserDisabled {
		t.Fatalf("expected UserDisabled=true and Enabled=false preserved, got enabled=%v userDisabled=%v", row1.Enabled, row1.UserDisabled)
	}
	if row1.TMDBID != 550 || row1.TMDBTitle != "Fight Club" {
		t.Fatalf("expected TMDB preserved when incoming TMDBID=0, got id=%d title=%q", row1.TMDBID, row1.TMDBTitle)
	}
	if row1.PickCode != "pc-1-updated" || row1.FileSize != 2048 {
		t.Fatalf("expected updated file metadata, got %+v", row1)
	}
	if merged[0].Enabled || merged[0].TMDBID != 550 {
		t.Fatalf("expected returned merged item to reflect DB merge, got %+v", merged[0])
	}

	var row2 HexPoolPublishedFile
	if err := db.Where("driver_name = ? AND sha1 = ?", "drv-a", "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB").First(&row2).Error; err != nil {
		t.Fatalf("load row2: %v", err)
	}
	if row2.PickCode != "pc-2-new" || row2.FileSize != 4096 {
		t.Fatalf("expected last duplicate in batch to win, got %+v", row2)
	}
}

func TestFindOtherEnabledSHA1SetAndDisablePublishedBatch(t *testing.T) {
	db := openWave5TestDB(t)
	store := NewHexPoolStore()

	rows := []HexPoolPublishedFile{
		{DriverName: "drv-a", PickCode: "1", FileName: "shared.mkv", SHA1: "1111111111111111111111111111111111111111", Enabled: true},
		{DriverName: "drv-b", PickCode: "2", FileName: "shared.mkv", SHA1: "1111111111111111111111111111111111111111", Enabled: true},
		{DriverName: "drv-a", PickCode: "3", FileName: "unique.mkv", SHA1: "2222222222222222222222222222222222222222", Enabled: true},
	}
	if _, err := store.UpsertPublishedBatch(db, rows); err != nil {
		t.Fatalf("seed batch: %v", err)
	}

	all, err := store.ListAllEnabledPublished(db)
	if err != nil || len(all) != 3 {
		t.Fatalf("expected 3 enabled rows, got %d err=%v", len(all), err)
	}
	var idDrvAShared, idDrvAUnique uint
	for _, r := range all {
		if r.DriverName == "drv-a" && r.PickCode == "1" {
			idDrvAShared = r.ID
		}
		if r.DriverName == "drv-a" && r.PickCode == "3" {
			idDrvAUnique = r.ID
		}
	}

	otherSet, err := store.FindOtherEnabledSHA1Set(db,
		[]string{"1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"},
		map[uint]struct{}{idDrvAShared: {}, idDrvAUnique: {}},
	)
	if err != nil {
		t.Fatalf("FindOtherEnabledSHA1Set: %v", err)
	}
	if _, ok := otherSet["1111111111111111111111111111111111111111"]; !ok {
		t.Fatalf("expected shared SHA1 to be present in otherSet")
	}
	if _, ok := otherSet["2222222222222222222222222222222222222222"]; ok {
		t.Fatalf("expected unique SHA1 NOT to be present in otherSet")
	}

	affected, err := store.DisablePublishedBatch(db, []uint{idDrvAShared, idDrvAUnique})
	if err != nil || affected != 2 {
		t.Fatalf("DisablePublishedBatch: affected=%d err=%v", affected, err)
	}
	remaining, err := store.ListAllEnabledPublished(db)
	if err != nil || len(remaining) != 1 || remaining[0].DriverName != "drv-b" {
		t.Fatalf("expected only drv-b enabled after batch disable, got %+v err=%v", remaining, err)
	}
}

func TestMediaSegmentStoreCachingAndInvalidation(t *testing.T) {
	db := openWave5TestDB(t)
	var queryCount atomic.Int64
	_ = db.Callback().Query().After("gorm:query").Register("wave5:count_queries", func(tx *gorm.DB) {
		queryCount.Add(1)
	})

	store := NewMediaSegmentStore()
	now := time.Now()
	if err := store.UpsertSegment(db, &MediaSegment{
		ItemID: "ep-1", SegmentType: "intro", StartMs: 5000, EndMs: 90000, Source: "introdb", Status: "ok", CheckedAt: now,
	}); err != nil {
		t.Fatalf("UpsertSegment: %v", err)
	}
	if err := store.UpsertSeasonIntroMark(db, &MediaSeasonIntroMark{
		SeriesKey: "tmdb:1399", TMDBID: 1399, SeasonNumber: 1, FromEpisode: 3, IntroStartMs: 2000, IntroEndMs: 88000,
	}); err != nil {
		t.Fatalf("UpsertSeasonIntroMark: %v", err)
	}

	// First reads populate caches
	queryCount.Store(0)
	rows, err := store.ListByItemID(db, "ep-1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListByItemID miss: len=%d err=%v", len(rows), err)
	}
	mark, err := store.MatchSeasonIntroMark(db, []string{"tmdb:1399"}, 1399, 1, 5)
	if err != nil || mark == nil || mark.IntroEndMs != 88000 {
		t.Fatalf("MatchSeasonIntroMark miss: mark=%+v err=%v", mark, err)
	}
	firstQueries := queryCount.Load()
	if firstQueries != 2 {
		t.Fatalf("expected 2 initial SQL queries, got %d", firstQueries)
	}

	// Repeat reads hit in-memory caches with 0 SQL queries
	queryCount.Store(0)
	for i := 0; i < 20; i++ {
		r2, err := store.ListByItemID(db, "ep-1")
		if err != nil || len(r2) != 1 {
			t.Fatalf("cached ListByItemID: len=%d err=%v", len(r2), err)
		}
		m2, err := store.MatchSeasonIntroMark(db, []string{"tmdb:1399"}, 1399, 1, 5)
		if err != nil || m2 == nil || m2.IntroEndMs != 88000 {
			t.Fatalf("cached MatchSeasonIntroMark: mark=%+v err=%v", m2, err)
		}
	}
	if got := queryCount.Load(); got != 0 {
		t.Fatalf("expected 0 SQL queries on warm cache, got %d", got)
	}

	// Batch preload loads missing items in 1 SQL query and skips cached ep-1
	queryCount.Store(0)
	batchRes, err := store.ListByItemIDs(db, []string{"ep-1", "ep-2", "ep-3"})
	if err != nil {
		t.Fatalf("ListByItemIDs: %v", err)
	}
	if len(batchRes["ep-1"]) != 1 || len(batchRes["ep-2"]) != 0 {
		t.Fatalf("unexpected batch result: %+v", batchRes)
	}
	if got := queryCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 SQL IN query for ListByItemIDs, got %d", got)
	}

	// Writes immediately invalidate caches
	if err := store.ReplaceItemSegments(db, "ep-1", []MediaSegment{
		{SegmentType: "intro", StartMs: 10000, EndMs: 95000, Source: "todb", Status: "ok", CheckedAt: now},
	}); err != nil {
		t.Fatalf("ReplaceItemSegments: %v", err)
	}
	r3, _ := store.ListByItemID(db, "ep-1")
	if len(r3) != 1 || r3[0].EndMs != 95000 {
		t.Fatalf("expected invalidated cache to reflect updated segment, got %+v", r3)
	}

	if err := store.DeleteSeasonIntroMark(db, mark.ID); err != nil {
		t.Fatalf("DeleteSeasonIntroMark: %v", err)
	}
	m3, _ := store.MatchSeasonIntroMark(db, []string{"tmdb:1399"}, 1399, 1, 5)
	if m3 != nil {
		t.Fatalf("expected deleted season mark to be invalidated immediately, got %+v", m3)
	}
}

func makeBenchPublishedItems(n int) []HexPoolPublishedFile {
	items := make([]HexPoolPublishedFile, n)
	for i := 0; i < n; i++ {
		items[i] = HexPoolPublishedFile{
			DriverName:    "drv-bench",
			PickCode:      fmt.Sprintf("pc-%05d", i),
			FileName:      fmt.Sprintf("Movie.%05d.2160p.mkv", i),
			FilePath:      fmt.Sprintf("/Media/Movies/Movie.%05d.2160p.mkv", i),
			FileSize:      int64(1024*1024 + i),
			SHA1:          fmt.Sprintf("%040X", i+1),
			Enabled:       true,
			TMDBID:        1000 + i,
			MediaType:     "movie",
			TMDBTitle:     fmt.Sprintf("Movie %d", i),
			PublishOrigin: "strm",
		}
	}
	return items
}

func BenchmarkHexPoolUpsertPublished_Batch_200(b *testing.B) {
	db := openWave5TestDB(b)
	store := NewHexPoolStore()
	template := makeBenchPublishedItems(200)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items := make([]HexPoolPublishedFile, len(template))
		copy(items, template)
		if _, err := store.UpsertPublishedBatch(db, items); err != nil {
			b.Fatalf("UpsertPublishedBatch: %v", err)
		}
	}
}

func BenchmarkHexPoolUpsertPublished_Single_200(b *testing.B) {
	db := openWave5TestDB(b)
	store := NewHexPoolStore()
	template := makeBenchPublishedItems(200)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range template {
			item := template[j]
			if err := store.UpsertPublished(db, &item); err != nil {
				b.Fatalf("UpsertPublished: %v", err)
			}
		}
	}
}

func BenchmarkHexPoolPrune_Batch_200(b *testing.B) {
	db := openWave5TestDB(b)
	store := NewHexPoolStore()
	items := makeBenchPublishedItems(200)
	if _, err := store.UpsertPublishedBatch(db, items); err != nil {
		b.Fatalf("seed: %v", err)
	}
	all, _ := store.ListAllEnabledPublished(db)
	ids := make([]uint, len(all))
	excludeMap := make(map[uint]struct{}, len(all))
	sha1s := make([]string, len(all))
	for i, r := range all {
		ids[i] = r.ID
		excludeMap[r.ID] = struct{}{}
		sha1s[i] = r.SHA1
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = db.Model(&HexPoolPublishedFile{}).Where("id IN ?", ids).Update("enabled", true).Error
		b.StartTimer()
		if _, err := store.FindOtherEnabledSHA1Set(db, sha1s, excludeMap); err != nil {
			b.Fatalf("FindOtherEnabledSHA1Set: %v", err)
		}
		if _, err := store.DisablePublishedBatch(db, ids); err != nil {
			b.Fatalf("DisablePublishedBatch: %v", err)
		}
	}
}

func BenchmarkHexPoolPrune_Single_200(b *testing.B) {
	db := openWave5TestDB(b)
	store := NewHexPoolStore()
	items := makeBenchPublishedItems(200)
	if _, err := store.UpsertPublishedBatch(db, items); err != nil {
		b.Fatalf("seed: %v", err)
	}
	all, _ := store.ListAllEnabledPublished(db)
	ids := make([]uint, len(all))
	for i, r := range all {
		ids[i] = r.ID
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = db.Model(&HexPoolPublishedFile{}).Where("id IN ?", ids).Update("enabled", true).Error
		b.StartTimer()
		for _, r := range all {
			_, _ = store.HasOtherEnabledSHA1(db, r.SHA1, []uint{r.ID})
			_, _ = store.SetPublishedEnabled(db, r.ID, false)
		}
	}
}

func BenchmarkMediaSegmentStore_ListByItemID_Cached(b *testing.B) {
	db := openWave5TestDB(b)
	store := NewMediaSegmentStore()
	_ = store.UpsertSegment(db, &MediaSegment{
		ItemID: "ep-bench", SegmentType: "intro", StartMs: 5000, EndMs: 90000, Source: "introdb", Status: "ok", CheckedAt: time.Now(),
	})
	_, _ = store.ListByItemID(db, "ep-bench") // warm
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := store.ListByItemID(db, "ep-bench")
		if err != nil || len(rows) != 1 {
			b.Fatalf("unexpected: %v %d", err, len(rows))
		}
	}
}

func BenchmarkMediaSegmentStore_ListByItemID_Uncached(b *testing.B) {
	db := openWave5TestDB(b)
	store := NewMediaSegmentStore()
	_ = store.UpsertSegment(db, &MediaSegment{
		ItemID: "ep-bench", SegmentType: "intro", StartMs: 5000, EndMs: 90000, Source: "introdb", Status: "ok", CheckedAt: time.Now(),
	})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		store.InvalidateItemCache("ep-bench")
		rows, err := store.ListByItemID(db, "ep-bench")
		if err != nil || len(rows) != 1 {
			b.Fatalf("unexpected: %v %d", err, len(rows))
		}
	}
}
