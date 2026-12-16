package database

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openPhase5TestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "phase5.db")
	db, err := openDB(Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("openDB failed: %v", err)
	}
	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("RepairCurrentSchema failed: %v", err)
	}
	st := &Store{
		DB:                  db,
		ScheduleObligations: NewScheduleObligationStore(),
		EpisodeClaims:       NewDownloadEpisodeClaimStore(),
		EpisodePlans:        NewDownloadEpisodePlanStore(),
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return st
}

func TestPhase5ScheduleObligationRescheduleTracking(t *testing.T) {
	st := openPhase5TestStore(t)
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	air1 := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	air2 := time.Date(2026, 6, 17, 12, 0, 0, 0, time.UTC)

	saved, resched, err := st.ScheduleObligations.UpsertObligation(st.DB, &SubscriptionScheduleObligation{
		SubscriptionID: 7,
		MediaItemID:    70,
		SeasonNumber:   1,
		EpisodeNumber:  3,
		EpisodeName:    "第三集",
		AirDate:        "2026-06-10",
		AirAt:          &air1,
		Platform:       "Netflix",
		Confidence:     "tmdb",
		Status:         ScheduleObligationStatusScheduled,
	}, t0, "initial")
	if err != nil {
		t.Fatalf("initial UpsertObligation failed: %v", err)
	}
	if resched || saved.RescheduledCount != 0 {
		t.Fatalf("expected no reschedule on initial insert, got resched=%v count=%d", resched, saved.RescheduledCount)
	}

	// Same date refresh should NOT trigger reschedule
	saved2, resched2, err := st.ScheduleObligations.UpsertObligation(st.DB, &SubscriptionScheduleObligation{
		SubscriptionID: 7,
		MediaItemID:    70,
		SeasonNumber:   1,
		EpisodeNumber:  3,
		AirDate:        "2026-06-10",
		AirAt:          &air1,
		Platform:       "Netflix",
	}, t0.Add(time.Hour), "refresh")
	if err != nil || resched2 || saved2.RescheduledCount != 0 {
		t.Fatalf("expected unchanged air date not to reschedule: err=%v resched=%v count=%d", err, resched2, saved2.RescheduledCount)
	}

	// Date shift triggers reschedule history
	saved3, resched3, err := st.ScheduleObligations.UpsertObligation(st.DB, &SubscriptionScheduleObligation{
		SubscriptionID: 7,
		MediaItemID:    70,
		SeasonNumber:   1,
		EpisodeNumber:  3,
		AirDate:        "2026-06-17",
		AirAt:          &air2,
		Platform:       "Netflix",
	}, t0.Add(24*time.Hour), "tmdb_refresh")
	if err != nil {
		t.Fatalf("reschedule UpsertObligation failed: %v", err)
	}
	if !resched3 || saved3.RescheduledCount != 1 || saved3.PreviousAirDate != "2026-06-10" || saved3.Status != ScheduleObligationStatusRescheduled {
		t.Fatalf("unexpected reschedule state: %+v", saved3)
	}

	var hist []ScheduleRescheduleEvent
	if err := json.Unmarshal([]byte(saved3.RescheduleHistoryJSON), &hist); err != nil || len(hist) != 1 {
		t.Fatalf("expected 1 reschedule history event, got err=%v hist=%+v", err, hist)
	}
	if hist[0].OldAirDate != "2026-06-10" || hist[0].NewAirDate != "2026-06-17" {
		t.Fatalf("unexpected reschedule event payload: %+v", hist[0])
	}

	list, err := st.ScheduleObligations.ListRescheduled(st.DB, 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("expected 1 rescheduled obligation, got err=%v len=%d", err, len(list))
	}

	// Movie search schedule tracking
	ms, mResched, err := st.ScheduleObligations.UpsertMovieSchedule(st.DB, &MovieSearchSchedule{
		SubscriptionID: 9,
		MediaItemID:    90,
		ReleaseDate:    "2026-08-01",
		Phase:          MovieSearchPhasePendingRelease,
		GraceDays:      14,
	}, t0)
	if err != nil || mResched || ms.Phase != MovieSearchPhasePendingRelease {
		t.Fatalf("initial UpsertMovieSchedule failed: err=%v resched=%v ms=%+v", err, mResched, ms)
	}
	ms2, mResched2, err := st.ScheduleObligations.UpsertMovieSchedule(st.DB, &MovieSearchSchedule{
		SubscriptionID: 9,
		MediaItemID:    90,
		ReleaseDate:    "2026-09-15",
		Phase:          MovieSearchPhasePendingRelease,
		GraceDays:      14,
	}, t0.Add(48*time.Hour))
	if err != nil || !mResched2 || ms2.PreviousReleaseDate != "2026-08-01" || ms2.RescheduledCount != 1 {
		t.Fatalf("rescheduled movie schedule mismatch: err=%v resched=%v ms=%+v", err, mResched2, ms2)
	}
}

func TestPhase5EpisodeClaimConcurrencyAndExpiry(t *testing.T) {
	st := openPhase5TestStore(t)
	now := time.Now().UTC()
	exp := now.Add(30 * time.Minute)

	// Concurrent race across 8 goroutines for the same episode
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	conflicts := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			acq, conf, err := st.EpisodeClaims.AcquireBatch(st.DB, []DownloadEpisodeClaim{{
				ScopeKey:       "sub:12:s1",
				Episode:        5,
				SubscriptionID: 12,
				SourceType:     "pt_upload",
				Owner:          "worker",
				ExpiresAt:      &exp,
			}}, now, true)
			if err != nil {
				t.Errorf("AcquireBatch error: %v", err)
				return
			}
			mu.Lock()
			if len(acq) == 1 {
				winners++
			}
			if len(conf) == 1 {
				conflicts++
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if winners != 1 || conflicts != 7 {
		t.Fatalf("expected exactly 1 winner and 7 conflicts, got winners=%d conflicts=%d", winners, conflicts)
	}

	// Expired claim is automatically evicted on next AcquireBatch
	future := now.Add(time.Hour)
	futureExp := future.Add(30 * time.Minute)
	acq, conf, err := st.EpisodeClaims.AcquireBatch(st.DB, []DownloadEpisodeClaim{{
		ScopeKey:       "sub:12:s1",
		Episode:        5,
		SubscriptionID: 12,
		SourceType:     "cloud_share",
		Owner:          "next-worker",
		ExpiresAt:      &futureExp,
	}}, future, true)
	if err != nil || len(acq) != 1 || len(conf) != 0 {
		t.Fatalf("expected expired lock to be evicted and reclaimed: err=%v acq=%d conf=%d", err, len(acq), len(conf))
	}

	// Bind attempt & release on failure
	if err := st.EpisodeClaims.BindAttempt(st.DB, []uint{acq[0].ID}, 99, "hash-abc"); err != nil {
		t.Fatalf("BindAttempt failed: %v", err)
	}
	if err := st.EpisodeClaims.ReleaseByAttempt(st.DB, 99); err != nil {
		t.Fatalf("ReleaseByAttempt failed: %v", err)
	}
	active, err := st.EpisodeClaims.ListActive(st.DB, 12, future, 10)
	if err != nil || len(active) != 0 {
		t.Fatalf("expected 0 active claims after ReleaseByAttempt, got err=%v len=%d", err, len(active))
	}
}

func TestPhase5DownloadEpisodePlanCRUD(t *testing.T) {
	st := openPhase5TestStore(t)
	plans := []DownloadEpisodePlan{
		{
			TMDBID:               12345,
			MediaType:            "tv",
			MediaTitle:           "Demo Show",
			FileIndex:            0,
			FilePath:             "Part2/E01.mkv",
			FileSize:             1024,
			SourceSeason:         1,
			SourceEpisode:        1,
			LibrarySeason:        1,
			LibraryEpisode:       13,
			CanonicalSeason:      1,
			CanonicalEpisode:     13,
			Selected:             true,
			SplitPackageDetected: true,
			SplitPackageReason:   "检测到拆分季 Part 2 偏移映射",
		},
		{
			TMDBID:           12345,
			MediaType:        "tv",
			MediaTitle:       "Demo Show",
			FileIndex:        1,
			FilePath:         "Part2/E02.mkv",
			FileSize:         2048,
			SourceSeason:     1,
			SourceEpisode:    2,
			LibrarySeason:    1,
			LibraryEpisode:   14,
			CanonicalSeason:  1,
			CanonicalEpisode: 14,
			Selected:         true,
		},
	}
	if err := st.EpisodePlans.ReplaceForPlanKey(st.DB, "task:demo", plans); err != nil {
		t.Fatalf("ReplaceForPlanKey failed: %v", err)
	}
	loaded, err := st.EpisodePlans.ListByPlanKey(st.DB, "task:demo")
	if err != nil || len(loaded) != 2 {
		t.Fatalf("expected 2 plan items, got err=%v len=%d", err, len(loaded))
	}

	selFalse := false
	newEp := 15
	updated, err := st.EpisodePlans.BatchUpdateSelection(st.DB, "task:demo", []EpisodePlanSelectionPatch{
		{ID: loaded[0].ID, Selected: &selFalse},
		{ID: loaded[1].ID, LibraryEpisode: &newEp},
	})
	if err != nil || len(updated) != 2 {
		t.Fatalf("BatchUpdateSelection failed: err=%v len=%d", err, len(updated))
	}
	if updated[0].Selected || updated[0].OrganizeStatus != EpisodePlanStatusSkipped {
		t.Fatalf("expected first file skipped, got %+v", updated[0])
	}
	if updated[1].LibraryEpisode != 15 || updated[1].CanonicalEpisode != 14 {
		t.Fatalf("expected second file library episode=15 canonical=14, got %+v", updated[1])
	}

	summaries, err := st.EpisodePlans.ListRecentSummaries(st.DB, 0, 10)
	if err != nil || len(summaries) != 1 || summaries[0].SelectedFiles != 1 || !summaries[0].SplitPackageDetected {
		t.Fatalf("unexpected plan summaries: err=%v summaries=%+v", err, summaries)
	}
}
