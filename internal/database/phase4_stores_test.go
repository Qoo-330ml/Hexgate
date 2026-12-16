package database

import (
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func openPhase4TestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&EmbyInvite{},
		&MediaSegment{},
		&MediaSeasonIntroMark{},
		&SegmentSourceCircuitState{},
		&SegmentBackfillQueue{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestMediaSegmentStoreMarksPriorityAndQueue(t *testing.T) {
	db := openPhase4TestDB(t)
	st := NewMediaSegmentStore()

	// 1. Segments upsert & stats
	if err := st.UpsertSegment(db, &MediaSegment{
		ItemID:        "ep-101",
		SegmentType:   "intro",
		SeriesKey:     "tmdb:1399",
		SeriesName:    "Game of Thrones",
		TMDBID:        1399,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		StartMs:       5000,
		EndMs:         95000,
		Source:        "introdb",
		Status:        "ok",
	}); err != nil {
		t.Fatalf("upsert segment: %v", err)
	}
	if err := st.UpsertSegment(db, &MediaSegment{
		ItemID:        "ep-102",
		SegmentType:   "intro",
		SeriesKey:     "tmdb:1399",
		SeriesName:    "Game of Thrones",
		TMDBID:        1399,
		SeasonNumber:  1,
		EpisodeNumber: 2,
		StartMs:       90000,
		EndMs:         30000,
		Source:        "todb",
		Status:        "anomaly",
		AnomalyReason: "end_ms <= start_ms",
	}); err != nil {
		t.Fatalf("upsert anomaly segment: %v", err)
	}

	// 2. Manual season intro marks: from_episode=1 (0..90s) and from_episode=5 (0..110s)
	if err := st.UpsertSeasonIntroMark(db, &MediaSeasonIntroMark{
		SeriesKey:    "tmdb:1399",
		SeriesName:   "Game of Thrones",
		TMDBID:       1399,
		SeasonNumber: 1,
		FromEpisode:  1,
		IntroStartMs: 0,
		IntroEndMs:   90000,
	}); err != nil {
		t.Fatalf("upsert mark 1: %v", err)
	}
	if err := st.UpsertSeasonIntroMark(db, &MediaSeasonIntroMark{
		SeriesKey:    "tmdb:1399",
		SeriesName:   "Game of Thrones",
		TMDBID:       1399,
		SeasonNumber: 1,
		FromEpisode:  5,
		IntroStartMs: 2000,
		IntroEndMs:   110000,
	}); err != nil {
		t.Fatalf("upsert mark 5: %v", err)
	}

	m3, err := st.MatchSeasonIntroMark(db, []string{"tmdb:1399"}, 1399, 1, 3)
	if err != nil || m3 == nil || m3.IntroEndMs != 90000 {
		t.Fatalf("ep 3 expected 90000ms mark, got %+v err=%v", m3, err)
	}
	m6, err := st.MatchSeasonIntroMark(db, []string{"tmdb:1399"}, 1399, 1, 6)
	if err != nil || m6 == nil || m6.IntroEndMs != 110000 || m6.FromEpisode != 5 {
		t.Fatalf("ep 6 expected from_episode=5 110000ms mark, got %+v err=%v", m6, err)
	}

	// 3. Backfill queue priority ordering
	now := time.Now()
	if err := st.EnqueueBackfill(db, &SegmentBackfillQueue{
		ItemID: "ep-detail", Reason: "detail_view", Priority: 60, NextRetryAt: now.Add(-time.Second),
	}, false); err != nil {
		t.Fatalf("enqueue detail: %v", err)
	}
	if err := st.EnqueueBackfill(db, &SegmentBackfillQueue{
		ItemID: "ep-play", Reason: "playback", Priority: 100, NextRetryAt: now.Add(-time.Second),
	}, false); err != nil {
		t.Fatalf("enqueue play: %v", err)
	}
	claimed, err := st.ClaimNextBackfill(db, now)
	if err != nil || claimed == nil || claimed.ItemID != "ep-play" {
		t.Fatalf("expected highest priority ep-play, got %+v err=%v", claimed, err)
	}

	stats, err := st.Stats(db)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.OKCount != 1 || stats.AnomalyCount != 1 || stats.ManualMarks != 2 || stats.PendingQueue != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestEmbyInviteStoreTokenHashAndRevoke(t *testing.T) {
	db := openPhase4TestDB(t)
	st := NewEmbyInviteStore()

	inv := &EmbyInvite{
		Code:                    "inv_001",
		TokenHash:               "abc123hash",
		TokenPrefix:             "tok_12",
		ExpiresAt:               time.Now().Add(24 * time.Hour),
		MaxUses:                 1,
		LibraryScope:            "selected",
		AllowedLibraryIDsJSON:   `["lib1","lib2"]`,
		AllowedLibraryNamesJSON: `["电影","剧集"]`,
		AccountValidDays:        30,
		Note:                    "for friend",
		IsActive:                true,
	}
	if err := st.Create(db, inv); err != nil {
		t.Fatalf("create invite: %v", err)
	}
	got, err := st.GetByTokenHash(db, "abc123hash")
	if err != nil || got.Code != "inv_001" || got.LibraryScope != "selected" {
		t.Fatalf("get by token hash failed: %+v err=%v", got, err)
	}
	if err := st.Consume(db, "inv_001"); err != nil {
		t.Fatalf("consume failed: %v", err)
	}
	if err := st.MarkInvitee(db, "inv_001", "u-99", "alice"); err != nil {
		t.Fatalf("mark invitee failed: %v", err)
	}
	if err := st.Consume(db, "inv_001"); err != ErrInviteUnavailable {
		t.Fatalf("second consume expected ErrInviteUnavailable, got %v", err)
	}
	got2, _ := st.Get(db, "inv_001")
	if got2.InviteeEmbyUserID != "u-99" || got2.InviteeEmbyUserName != "alice" {
		t.Fatalf("invitee not persisted: %+v", got2)
	}
}
