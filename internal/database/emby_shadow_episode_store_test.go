package database

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestEmbyShadowEpisodeStoreUpsertBatchDeduplicatesByEpisode(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&EmbyShadowEpisode{}, &EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	store := NewEmbyShadowEpisodeStore()
	now := time.Now()
	episodes := []EmbyShadowEpisode{
		{ItemID: "item-a", SeriesID: "series-1", SeriesName: "Show", TMDBID: 100, SeasonNumber: 1, EpisodeNumber: 2, Path: "/a.mkv", SeenAt: now},
		{ItemID: "item-b", SeriesID: "series-1", SeriesName: "Show", TMDBID: 100, SeasonNumber: 1, EpisodeNumber: 2, Path: "/b.mkv", SeenAt: now},
	}
	if err := store.UpsertBatch(db, episodes); err != nil {
		t.Fatalf("upsert duplicate episode: %v", err)
	}

	got, err := store.ListEpisodes(db, 100, 1)
	if err != nil {
		t.Fatalf("list episodes: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("episodes = %d, want 1", len(got))
	}
	if got[0].ItemID != "item-b" || got[0].Path != "/b.mkv" {
		t.Fatalf("episode = item %q path %q, want latest duplicate", got[0].ItemID, got[0].Path)
	}
}

func TestEmbyShadowEpisodeStoreUpsertBatchReplacesStaleItemIDMapping(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&EmbyShadowEpisode{}, &EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	store := NewEmbyShadowEpisodeStore()
	if err := store.UpsertBatch(db, []EmbyShadowEpisode{{
		ItemID:        "item-a",
		SeriesID:      "series-1",
		SeriesName:    "Show",
		TMDBID:        100,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Path:          "/old.mkv",
	}}); err != nil {
		t.Fatalf("seed stale episode: %v", err)
	}

	if err := store.UpsertBatch(db, []EmbyShadowEpisode{{
		ItemID:        "item-a",
		SeriesID:      "series-1",
		SeriesName:    "Show",
		TMDBID:        200,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Path:          "/new.mkv",
	}}); err != nil {
		t.Fatalf("replace stale item mapping: %v", err)
	}

	oldEpisodes, err := store.ListEpisodes(db, 100, 1)
	if err != nil {
		t.Fatalf("list old episodes: %v", err)
	}
	if len(oldEpisodes) != 0 {
		t.Fatalf("old episodes = %d, want 0", len(oldEpisodes))
	}

	newEpisodes, err := store.ListEpisodes(db, 200, 1)
	if err != nil {
		t.Fatalf("list new episodes: %v", err)
	}
	if len(newEpisodes) != 1 {
		t.Fatalf("new episodes = %d, want 1", len(newEpisodes))
	}
	if newEpisodes[0].ItemID != "item-a" || newEpisodes[0].Path != "/new.mkv" {
		t.Fatalf("episode = item %q path %q, want item-a /new.mkv", newEpisodes[0].ItemID, newEpisodes[0].Path)
	}
}

func TestEmbyShadowEpisodeStoreUpsertBatchResolvesItemAndEpisodeConflictsTogether(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&EmbyShadowEpisode{}, &EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	store := NewEmbyShadowEpisodeStore()
	if err := store.UpsertBatch(db, []EmbyShadowEpisode{
		{ItemID: "item-a", SeriesID: "series-1", SeriesName: "Show", TMDBID: 100, SeasonNumber: 1, EpisodeNumber: 1, Path: "/old.mkv"},
		{ItemID: "item-b", SeriesID: "series-1", SeriesName: "Show", TMDBID: 200, SeasonNumber: 1, EpisodeNumber: 1, Path: "/duplicate.mkv"},
	}); err != nil {
		t.Fatalf("seed conflicting episodes: %v", err)
	}

	if err := store.UpsertBatch(db, []EmbyShadowEpisode{{
		ItemID:        "item-a",
		SeriesID:      "series-1",
		SeriesName:    "Show",
		TMDBID:        200,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Path:          "/current.mkv",
	}}); err != nil {
		t.Fatalf("resolve item and episode conflicts: %v", err)
	}

	got, err := store.ListEpisodes(db, 200, 1)
	if err != nil {
		t.Fatalf("list resolved episodes: %v", err)
	}
	if len(got) != 1 || got[0].ItemID != "item-a" || got[0].Path != "/current.mkv" {
		t.Fatalf("resolved episodes = %#v, want item-a /current.mkv", got)
	}

	old, err := store.ListEpisodes(db, 100, 1)
	if err != nil {
		t.Fatalf("list stale episodes: %v", err)
	}
	if len(old) != 0 {
		t.Fatalf("stale episodes = %d, want 0", len(old))
	}
}

func TestEmbyShadowEpisodeStoreCountCreatedBetween(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&EmbyShadowEpisode{}, &EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	start := time.Date(2026, 6, 12, 0, 0, 0, 0, time.Local)
	end := start.Add(24 * time.Hour)
	before := start.Add(-time.Second)
	inside := start.Add(2 * time.Hour)
	atEnd := end
	store := NewEmbyShadowEpisodeStore()
	episodes := []EmbyShadowEpisode{
		{ItemID: "before", TMDBID: 101, SeasonNumber: 1, EpisodeNumber: 1, EmbyDateCreated: &before, SeenAt: inside},
		{ItemID: "inside", TMDBID: 101, SeasonNumber: 1, EpisodeNumber: 2, EmbyDateCreated: &inside, SeenAt: inside},
		{ItemID: "end", TMDBID: 101, SeasonNumber: 1, EpisodeNumber: 3, EmbyDateCreated: &atEnd, SeenAt: inside},
		{ItemID: "nil", TMDBID: 101, SeasonNumber: 1, EpisodeNumber: 4, SeenAt: inside},
	}
	if err := store.UpsertBatch(db, episodes); err != nil {
		t.Fatalf("upsert episodes: %v", err)
	}

	got, err := store.CountCreatedBetween(db, start, end)
	if err != nil {
		t.Fatalf("count created between: %v", err)
	}
	if got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
}

func TestEmbyShadowEpisodeStoreUpsertBatchSupportsMultiEpisodeSameItemID(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&EmbyShadowEpisode{}, &EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	store := NewEmbyShadowEpisodeStore()
	now := time.Now()
	// 同一多集文件 item-multi 展开为 S01E01-E03。
	if err := store.UpsertBatch(db, []EmbyShadowEpisode{
		{ItemID: "item-multi", SeriesID: "series-1", SeriesName: "Show", TMDBID: 300, SeasonNumber: 1, EpisodeNumber: 1, Path: "/S01E01-E03.strm", SeenAt: now},
		{ItemID: "item-multi", SeriesID: "series-1", SeriesName: "Show", TMDBID: 300, SeasonNumber: 1, EpisodeNumber: 2, Path: "/S01E01-E03.strm", SeenAt: now},
		{ItemID: "item-multi", SeriesID: "series-1", SeriesName: "Show", TMDBID: 300, SeasonNumber: 1, EpisodeNumber: 3, Path: "/S01E01-E03.strm", SeenAt: now},
	}); err != nil {
		t.Fatalf("upsert multi-episode item: %v", err)
	}

	got, err := store.ListEpisodes(db, 300, 1)
	if err != nil {
		t.Fatalf("list episodes: %v", err)
	}
	if len(got) != 3 || got[0].EpisodeNumber != 1 || got[1].EpisodeNumber != 2 || got[2].EpisodeNumber != 3 {
		t.Fatalf("got episodes = %#v, want E01..E03", got)
	}

	// 若该 item-multi 后续被修正为仅包含 S01E01-E02（且更换 TMDB=301），旧的 3 条应全部替换为新的 2 条。
	if err := store.UpsertBatch(db, []EmbyShadowEpisode{
		{ItemID: "item-multi", SeriesID: "series-1", SeriesName: "Show", TMDBID: 301, SeasonNumber: 1, EpisodeNumber: 1, Path: "/S01E01-E02.strm", SeenAt: now},
		{ItemID: "item-multi", SeriesID: "series-1", SeriesName: "Show", TMDBID: 301, SeasonNumber: 1, EpisodeNumber: 2, Path: "/S01E01-E02.strm", SeenAt: now},
	}); err != nil {
		t.Fatalf("replace multi-episode item: %v", err)
	}
	oldEps, err := store.ListEpisodes(db, 300, 1)
	if err != nil {
		t.Fatalf("list old episodes: %v", err)
	}
	if len(oldEps) != 0 {
		t.Fatalf("old episodes = %d, want 0", len(oldEps))
	}
	newEps, err := store.ListEpisodes(db, 301, 1)
	if err != nil {
		t.Fatalf("list new episodes: %v", err)
	}
	if len(newEps) != 2 || newEps[0].EpisodeNumber != 1 || newEps[1].EpisodeNumber != 2 {
		t.Fatalf("new episodes = %#v, want E01..E02", newEps)
	}
}
