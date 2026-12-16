package subscription

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func newPhase5TestService(t *testing.T, meta MetadataProvider) (*Service, *database.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sub_phase5.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := database.RepairCurrentSchema(db); err != nil {
		t.Fatalf("repair schema: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	store := &database.Store{
		DB:                  db,
		EmbyShadowEpisodes:  database.NewEmbyShadowEpisodeStore(),
		Subscriptions:       database.NewSubscriptionStore(),
		ScheduleObligations: database.NewScheduleObligationStore(),
		EpisodeClaims:       database.NewDownloadEpisodeClaimStore(),
		EpisodePlans:        database.NewDownloadEpisodePlanStore(),
	}
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "test-key"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{{Name: "openlist-main", Type: "openlist", Enabled: true, BaseURL: "http://127.0.0.1:5244"}},
		},
	}
	svc := NewService(store, meta, func() *gcfg.Config { return cfg })
	svc.SetNowFunc(func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) })
	return svc, store
}

func TestPhase5ScheduleRescheduleAndMoviePhases(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			8101: {
				Kind:             "tv",
				TMDBID:           8101,
				Title:            "测试排播剧",
				OriginalLanguage: "zh",
				Studios:          []string{"Tencent Video"},
				Status:           "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "第一集", AirDate: "2026-06-05"},
							{Number: 2, Name: "第二集", AirDate: "2026-06-12"},
						},
					},
				},
			},
			8102: {
				Kind:        "movie",
				TMDBID:      8102,
				Title:       "未上映大片",
				Year:        2026,
				Status:      "Planned",
				ReleaseDate: "2026-08-01",
			},
		},
	}
	svc, store := newPhase5TestService(t, meta)

	// Create TV subscription -> creates schedule obligations
	tvDetail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:   "tv",
		TMDBID: 8101,
	})
	if err != nil {
		t.Fatalf("CreateSubscription TV failed: %v", err)
	}

	// Simulate TMDB air-date reschedule for S01E02: 2026-06-12 -> 2026-06-19
	meta.details[8101].Seasons[0].Episodes[1].AirDate = "2026-06-19"
	if refreshed, err := svc.RefreshDueMetadata(context.Background(), true); err != nil || refreshed != 1 {
		t.Fatalf("RefreshDueMetadata failed: refreshed=%d err=%v", refreshed, err)
	}

	entries, err := svc.ListSchedule("all")
	if err != nil {
		t.Fatalf("ListSchedule failed: %v", err)
	}
	foundResched := false
	for _, e := range entries {
		if e.SubscriptionID == tvDetail.ID && e.SeasonNumber == 1 && e.EpisodeNumber == 2 {
			foundResched = true
			if e.AirDate != "2026-06-19" || e.PreviousAirDate != "2026-06-12" || e.RescheduledCount != 1 {
				t.Fatalf("unexpected rescheduled entry: %+v", e)
			}
			if e.Platform != "Tencent Video" || len(e.RescheduleHistory) != 1 {
				t.Fatalf("missing platform or reschedule history: %+v", e)
			}
		}
	}
	if !foundResched {
		t.Fatalf("expected rescheduled S01E02 entry in schedule")
	}

	// Create Movie subscription -> pending_release phase (>14 days before 2026-08-01)
	movDetail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:   "movie",
		TMDBID: 8102,
	})
	if err != nil {
		t.Fatalf("CreateSubscription Movie failed: %v", err)
	}
	ms, err := store.ScheduleObligations.GetMovieSchedule(store.DB, movDetail.ID)
	if err != nil || ms.Phase != database.MovieSearchPhasePendingRelease {
		t.Fatalf("expected pending_release phase, got err=%v ms=%+v", err, ms)
	}

	// Advance clock into release window (2026-07-25) -> release_window
	svc.SetNowFunc(func() time.Time { return time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC) })
	if _, err := svc.RefreshDueMetadata(context.Background(), true); err != nil {
		t.Fatalf("RefreshDueMetadata in release window failed: %v", err)
	}
	ms2, err := store.ScheduleObligations.GetMovieSchedule(store.DB, movDetail.ID)
	if err != nil || ms2.Phase != database.MovieSearchPhaseReleaseWindow {
		t.Fatalf("expected release_window phase, got err=%v ms=%+v", err, ms2)
	}

	// Reschedule report API
	rescheduled, movies, err := svc.ListScheduleReschedules(20)
	if err != nil || len(rescheduled) != 1 || len(movies) != 1 {
		t.Fatalf("unexpected ListScheduleReschedules: err=%v resched=%d movies=%d", err, len(rescheduled), len(movies))
	}
}

func TestPhase5EpisodeClaimPreventsConcurrentDoubleGrab(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			8201: {
				Kind:   "tv",
				TMDBID: 8201,
				Title:  "并发锁测试剧",
				Status: "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2026-05-01"},
							{Number: 2, AirDate: "2026-05-02"},
						},
					},
				},
			},
		},
	}
	svc, store := newPhase5TestService(t, meta)
	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:   "tv",
		TMDBID: 8201,
	})
	if err != nil {
		t.Fatalf("CreateSubscription failed: %v", err)
	}
	sub, _ := store.Subscriptions.GetSubscriptionByID(store.DB, detail.ID)
	wanted, _ := store.Subscriptions.ListWantedBySubscription(store.DB, detail.ID, true)
	if len(wanted) != 2 {
		t.Fatalf("expected 2 wanted items, got %d", len(wanted))
	}

	// Worker A locks episode 1
	lockedA, claimIDsA, conflictsA, err := svc.acquireEpisodeClaimsForUnits(sub, wanted[:1], "pt_upload", time.Hour)
	if err != nil || len(lockedA) != 1 || len(conflictsA) != 0 {
		t.Fatalf("worker A lock failed: err=%v locked=%d conf=%d", err, len(lockedA), len(conflictsA))
	}

	// Worker B attempts to grab episodes 1 & 2 -> episode 1 blocked, only episode 2 allowed
	lockedB, claimIDsB, conflictsB, err := svc.acquireEpisodeClaimsForUnits(sub, wanted, "cloud_share", time.Hour)
	if err != nil {
		t.Fatalf("worker B lock error: %v", err)
	}
	if len(lockedB) != 1 || lockedB[0].EpisodeNumber != 2 || len(conflictsB) != 1 {
		t.Fatalf("expected worker B to only get E02 and conflict on E01: locked=%+v conf=%+v", lockedB, conflictsB)
	}

	// Simulate failure on worker A -> releaseEpisodeClaimsByIDs frees E01 for retry
	svc.releaseEpisodeClaimsByIDs(claimIDsA)
	lockedRetry, _, conflictsRetry, err := svc.acquireEpisodeClaimsForUnits(sub, wanted[:1], "hexpool_rapid", time.Hour)
	if err != nil || len(lockedRetry) != 1 || len(conflictsRetry) != 0 {
		t.Fatalf("expected released E01 to be reclaimable: err=%v locked=%d conf=%d", err, len(lockedRetry), len(conflictsRetry))
	}
	svc.releaseEpisodeClaimsByIDs(claimIDsB)
}
