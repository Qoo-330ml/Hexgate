package database

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func openSubscriptionPerfDB(tb testing.TB) *Store {
	tb.Helper()
	dbPath := filepath.Join(tb.TempDir(), "sub_perf.db")
	db, err := openDB(Config{DBPath: dbPath})
	if err != nil {
		tb.Fatalf("openDB failed: %v", err)
	}
	if err := RepairCurrentSchema(db); err != nil {
		tb.Fatalf("RepairCurrentSchema failed: %v", err)
	}
	st := &Store{
		DB:                  db,
		Subscriptions:       NewSubscriptionStore(),
		ScheduleObligations: NewScheduleObligationStore(),
	}
	tb.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return st
}

func TestUpsertCandidatesBatchAndCompactSearch(t *testing.T) {
	st := openSubscriptionPerfDB(t)
	now := time.Now().UTC()

	batch := []*ResourceCandidate{
		{
			Fingerprint: "fp-batch-1",
			SourceKind:  "torrent",
			Provider:    "mteam",
			Title:       "Breaking.Bad.S01E01.2160p.WEB-DL.H265",
			Subtitle:    "绝命毒师 第一季",
			TMDBID:      1396,
			IMDbID:      "TT0903747",
			InfoHash:    "ABCDEF123456",
			LastSeenAt:  now,
		},
		// Duplicate fingerprint within same batch should coalesce cleanly.
		{
			Fingerprint: "fp-batch-1",
			SourceKind:  "torrent",
			Provider:    "mteam",
			Title:       "Breaking.Bad.S01E01.2160p.WEB-DL.H265",
			Subtitle:    "绝命毒师 第一季 更新",
			TMDBID:      1396,
			IMDbID:      "TT0903747",
			InfoHash:    "ABCDEF123456",
			LastSeenAt:  now.Add(time.Second),
		},
		{
			Fingerprint: "fp-batch-2",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "三体.Three-Body.S01E01.2160p.WEB-DL",
			Subtitle:    "三体 电视剧",
			LastSeenAt:  now,
		},
	}
	saved, err := st.Subscriptions.UpsertCandidatesBatch(st.DB, batch)
	if err != nil {
		t.Fatalf("UpsertCandidatesBatch failed: %v", err)
	}
	if len(saved) != 2 {
		t.Fatalf("len(saved) = %d, want 2", len(saved))
	}
	if saved[0].IMDbID != "tt0903747" || saved[0].InfoHash != "abcdef123456" {
		t.Fatalf("expected lowercase normalization, got imdb=%q hash=%q", saved[0].IMDbID, saved[0].InfoHash)
	}
	if saved[0].CompactSearchText == "" {
		t.Fatalf("expected CompactSearchText to be populated")
	}

	// Insert a legacy row directly without CompactSearchText to verify fallback query still matches.
	legacy := ResourceCandidate{
		Fingerprint: "fp-legacy-1",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Three.Body.S01E02.1080p",
		Subtitle:    "三体 第2集",
		LastSeenAt:  now,
	}
	if err := st.DB.Create(&legacy).Error; err != nil {
		t.Fatalf("create legacy row failed: %v", err)
	}

	// Search by TMDB/IMDb should hit fp-batch-1.
	byID, err := st.Subscriptions.ListCandidatesForMedia(st.DB, MediaCandidateFilter{
		TMDBID: 1396,
		IMDbID: "TT0903747",
		Now:    now,
	}, 20)
	if err != nil {
		t.Fatalf("ListCandidatesForMedia by ID failed: %v", err)
	}
	if len(byID) == 0 || byID[0].Fingerprint != "fp-batch-1" {
		t.Fatalf("expected fp-batch-1 in ID lookup, got %+v", byID)
	}

	// Search by keyword should match both compact-indexed fp-batch-2 and legacy fp-legacy-1.
	byKW, err := st.Subscriptions.ListCandidatesForMedia(st.DB, MediaCandidateFilter{
		Titles: []string{"Three Body"},
		Now:    now,
	}, 20)
	if err != nil {
		t.Fatalf("ListCandidatesForMedia by keyword failed: %v", err)
	}
	foundBatch2, foundLegacy := false, false
	for _, c := range byKW {
		if c.Fingerprint == "fp-batch-2" {
			foundBatch2 = true
		}
		if c.Fingerprint == "fp-legacy-1" {
			foundLegacy = true
		}
	}
	if !foundBatch2 || !foundLegacy {
		t.Fatalf("keyword search missed candidates: foundBatch2=%v foundLegacy=%v", foundBatch2, foundLegacy)
	}
}

func TestUpsertObligationsBatchDirtyTracking(t *testing.T) {
	st := openSubscriptionPerfDB(t)
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	air1 := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)

	inputs := []SubscriptionScheduleObligation{
		{SubscriptionID: 7, MediaItemID: 100, SeasonNumber: 1, EpisodeNumber: 1, EpisodeName: "Ep1", AirDate: "2026-05-10", AirAt: &air1, Status: ScheduleObligationStatusScheduled},
		{SubscriptionID: 7, MediaItemID: 100, SeasonNumber: 1, EpisodeNumber: 2, EpisodeName: "Ep2", AirDate: "2026-05-11", AirAt: &air1, Status: ScheduleObligationStatusScheduled},
	}

	resched, err := st.ScheduleObligations.UpsertObligationsBatch(st.DB, 7, inputs, t0, "init")
	if err != nil {
		t.Fatalf("initial batch failed: %v", err)
	}
	if len(resched) != 0 {
		t.Fatalf("expected 0 rescheduled on insert, got %d", len(resched))
	}

	beforeRows, err := st.ScheduleObligations.ListBySubscription(st.DB, 7)
	if err != nil || len(beforeRows) != 2 {
		t.Fatalf("ListBySubscription before noop failed: rows=%d err=%v", len(beforeRows), err)
	}
	firstUpdatedAt := beforeRows[0].UpdatedAt

	// Second call with identical data at later timestamp should perform 0 writes.
	time.Sleep(5 * time.Millisecond)
	t1 := t0.Add(time.Hour)
	resched, err = st.ScheduleObligations.UpsertObligationsBatch(st.DB, 7, inputs, t1, "noop")
	if err != nil {
		t.Fatalf("noop batch failed: %v", err)
	}
	if len(resched) != 0 {
		t.Fatalf("expected 0 rescheduled on noop, got %d", len(resched))
	}
	rows, err := st.ScheduleObligations.ListBySubscription(st.DB, 7)
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListBySubscription failed: rows=%d err=%v", len(rows), err)
	}
	if !rows[0].UpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("expected unchanged row UpdatedAt=%v to stay untouched, got %v", firstUpdatedAt, rows[0].UpdatedAt)
	}

	// Third call with changed AirDate should detect reschedule and persist only dirty row.
	t2 := t1.Add(time.Hour)
	inputs[1].AirDate = "2026-05-18"
	resched, err = st.ScheduleObligations.UpsertObligationsBatch(st.DB, 7, inputs, t2, "resched")
	if err != nil {
		t.Fatalf("reschedule batch failed: %v", err)
	}
	if len(resched) != 1 || resched[0].EpisodeNumber != 2 || resched[0].PreviousAirDate != "2026-05-11" {
		t.Fatalf("unexpected rescheduled result: %+v", resched)
	}
}

func TestListBlacklistedAndDeliveredKeys(t *testing.T) {
	st := openSubscriptionPerfDB(t)
	atts := []*SubscriptionAttempt{
		{SubscriptionID: 42, CandidateFingerprint: "fp-bl", DeliveryMethod: "pt_upload", Status: AttemptStatusFailed, Blacklisted: true, InfoHash: "AAAA"},
		{SubscriptionID: 42, CandidateFingerprint: "fp-active", DeliveryMethod: "pt_upload", Status: AttemptStatusActive, InfoHash: "BBBB"},
		{SubscriptionID: 42, CandidateFingerprint: "fp-imp", DeliveryMethod: "cloud_share", Status: AttemptStatusImported},
		{SubscriptionID: 42, CandidateFingerprint: "fp-fail-nonbl", DeliveryMethod: "pt_upload", Status: AttemptStatusFailed, InfoHash: "CCCC"},
	}
	for _, a := range atts {
		if err := st.Subscriptions.CreateAttempt(st.DB, a); err != nil {
			t.Fatalf("CreateAttempt failed: %v", err)
		}
	}

	bl, err := st.Subscriptions.ListBlacklistedFingerprints(st.DB, 42)
	if err != nil {
		t.Fatalf("ListBlacklistedFingerprints failed: %v", err)
	}
	if _, ok := bl["fp-bl"]; !ok || len(bl) != 1 {
		t.Fatalf("unexpected blacklisted set: %+v", bl)
	}

	fps, hashes, err := st.Subscriptions.ListDeliveredKeysForSubscription(st.DB, 42)
	if err != nil {
		t.Fatalf("ListDeliveredKeysForSubscription failed: %v", err)
	}
	if _, ok := fps["fp-active"]; !ok {
		t.Fatalf("missing fp-active in delivered fps: %+v", fps)
	}
	if _, ok := fps["fp-imp"]; !ok {
		t.Fatalf("missing fp-imp in delivered fps: %+v", fps)
	}
	if _, ok := fps["fp-fail-nonbl"]; ok {
		t.Fatalf("failed attempt should not be in delivered fps: %+v", fps)
	}
	if _, ok := hashes["bbbb"]; !ok {
		t.Fatalf("missing lowercase hash bbbb in delivered hashes: %+v", hashes)
	}
}

func BenchmarkUpsertCandidates_SingleLoop_100(b *testing.B) {
	st := openSubscriptionPerfDB(b)
	now := time.Now().UTC()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < 100; j++ {
			_, err := st.Subscriptions.UpsertCandidate(st.DB, &ResourceCandidate{
				Fingerprint: fmt.Sprintf("single-%d-%d", i, j),
				SourceKind:  "torrent",
				Provider:    "mteam",
				Title:       fmt.Sprintf("Show.Name.S01E%02d.2160p.WEB-DL.H265", (j%24)+1),
				Subtitle:    "示例剧集 4K 中字",
				TMDBID:      10000 + (j % 10),
				LastSeenAt:  now,
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkUpsertCandidates_Batch_100(b *testing.B) {
	st := openSubscriptionPerfDB(b)
	now := time.Now().UTC()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batch := make([]*ResourceCandidate, 100)
		for j := 0; j < 100; j++ {
			batch[j] = &ResourceCandidate{
				Fingerprint: fmt.Sprintf("batch-%d-%d", i, j),
				SourceKind:  "torrent",
				Provider:    "mteam",
				Title:       fmt.Sprintf("Show.Name.S01E%02d.2160p.WEB-DL.H265", (j%24)+1),
				Subtitle:    "示例剧集 4K 中字",
				TMDBID:      10000 + (j % 10),
				LastSeenAt:  now,
			}
		}
		if _, err := st.Subscriptions.UpsertCandidatesBatch(st.DB, batch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkUpsertObligations_SingleLoop_50(b *testing.B) {
	st := openSubscriptionPerfDB(b)
	now := time.Now().UTC()
	air := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	items := make([]SubscriptionScheduleObligation, 50)
	for j := 0; j < 50; j++ {
		items[j] = SubscriptionScheduleObligation{
			SubscriptionID: 1,
			MediaItemID:    10,
			SeasonNumber:   1,
			EpisodeNumber:  j + 1,
			EpisodeName:    fmt.Sprintf("Ep %d", j+1),
			AirDate:        "2026-06-01",
			AirAt:          &air,
			Status:         ScheduleObligationStatusScheduled,
		}
		_, _, _ = st.ScheduleObligations.UpsertObligation(st.DB, &items[j], now, "seed")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range items {
			cp := items[j]
			if _, _, err := st.ScheduleObligations.UpsertObligation(st.DB, &cp, now, "refresh"); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkUpsertObligations_BatchUnchanged_50(b *testing.B) {
	st := openSubscriptionPerfDB(b)
	now := time.Now().UTC()
	air := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	items := make([]SubscriptionScheduleObligation, 50)
	for j := 0; j < 50; j++ {
		items[j] = SubscriptionScheduleObligation{
			SubscriptionID: 1,
			MediaItemID:    10,
			SeasonNumber:   1,
			EpisodeNumber:  j + 1,
			EpisodeName:    fmt.Sprintf("Ep %d", j+1),
			AirDate:        "2026-06-01",
			AirAt:          &air,
			Status:         ScheduleObligationStatusScheduled,
		}
	}
	_, _ = st.ScheduleObligations.UpsertObligationsBatch(st.DB, 1, items, now, "seed")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := st.ScheduleObligations.UpsertObligationsBatch(st.DB, 1, items, now, "refresh"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkListCandidatesForMedia_2000(b *testing.B) {
	st := openSubscriptionPerfDB(b)
	now := time.Now().UTC()
	batch := make([]*ResourceCandidate, 2000)
	for j := 0; j < 2000; j++ {
		title := fmt.Sprintf("Other.Show.%d.S01E%02d.1080p.WEB-DL", j, (j%24)+1)
		tmdb := 50000 + j
		if j%100 == 0 {
			title = fmt.Sprintf("Breaking.Bad.S01E%02d.2160p.WEB-DL.H265", (j/100)%12+1)
			tmdb = 1396
		}
		batch[j] = &ResourceCandidate{
			Fingerprint: fmt.Sprintf("pool-%d", j),
			SourceKind:  "torrent",
			Provider:    "mteam",
			Title:       title,
			Subtitle:    "中字",
			TMDBID:      tmdb,
			LastSeenAt:  now.Add(time.Duration(j) * time.Second),
		}
	}
	if _, err := st.Subscriptions.UpsertCandidatesBatch(st.DB, batch); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := st.Subscriptions.ListCandidatesForMedia(st.DB, MediaCandidateFilter{
			TMDBID: 1396,
			IMDbID: "tt0903747",
			Titles: []string{"Breaking Bad", "绝命毒师"},
			Now:    now,
		}, 1000)
		if err != nil {
			b.Fatal(err)
		}
		if len(rows) == 0 {
			b.Fatal("expected matches")
		}
	}
}
