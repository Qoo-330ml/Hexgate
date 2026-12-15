package subscription

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"gorm.io/gorm"
)

type fakeMetaProvider struct {
	details map[int]*organizer.TMDBSubscriptionDetails
	search  []organizer.TMDBDiscoverItem
}

func (f *fakeMetaProvider) DiscoverSearch(_ context.Context, _, _ string, _ int) ([]organizer.TMDBDiscoverItem, error) {
	return f.search, nil
}

func (f *fakeMetaProvider) FetchSubscriptionDetails(_ context.Context, kind string, tmdbID int) (*organizer.TMDBSubscriptionDetails, error) {
	d, ok := f.details[tmdbID]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *d
	cp.Kind = kind
	return &cp, nil
}

func (f *fakeMetaProvider) SearchDouban(_ context.Context, _, _ string) (*organizer.DoubanSubject, error) {
	return nil, errors.New("not configured")
}

func newTestService(t *testing.T, meta MetadataProvider) (*Service, *database.Store) {
	t.Helper()
	db, err := database.Init(database.Config{DBPath: filepath.Join(t.TempDir(), "sub.db")})
	if err != nil {
		t.Fatalf("init memory db: %v", err)
	}
	if err := database.RepairCurrentSchema(db); err != nil {
		t.Fatalf("repair schema: %v", err)
	}
	store := &database.Store{
		DB:                 db,
		EmbyShadowEpisodes: database.NewEmbyShadowEpisodeStore(),
		Subscriptions:      database.NewSubscriptionStore(),
	}
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "test-key"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{{Name: "openlist-main", Type: "openlist", Enabled: true, BaseURL: "http://127.0.0.1:5244"}},
		},
	}
	svc := NewService(store, meta, func() *gcfg.Config { return cfg })
	svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) })
	return svc, store
}

func TestSubscriptionCreateReconcilesEmbyShadowAndEpisodeFloor(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			7001: {
				Kind:             "tv",
				TMDBID:           7001,
				Title:            "国产热剧",
				OriginalLanguage: "zh",
				OriginCountries:  []string{"CN"},
				Status:           "Ended",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						EpisodeCount: 3,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2026-11-01"},
							{Number: 2, AirDate: "2026-11-02"},
							{Number: 3, AirDate: "2026-11-03"},
						},
					},
				},
			},
		},
	}
	svc, store := newTestService(t, meta)

	// Pre-populate Emby shadow library with S01E01..S01E03 (all TMDB known episodes already owned).
	if err := store.EmbyShadowEpisodes.UpsertBatch(store.DB, []database.EmbyShadowEpisode{
		{ItemID: "i1", TMDBID: 7001, SeasonNumber: 1, EpisodeNumber: 1, Path: "/cloud/ep1.strm"},
		{ItemID: "i2", TMDBID: 7001, SeasonNumber: 1, EpisodeNumber: 2, Path: "/cloud/ep2.strm"},
		{ItemID: "i3", TMDBID: 7001, SeasonNumber: 1, EpisodeNumber: 3, Path: "/cloud/ep3.strm"},
	}); err != nil {
		t.Fatalf("seed emby shadow: %v", err)
	}

	follow := false
	detail, reused, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:         "tv",
		TMDBID:       7001,
		Seasons:      []int{1},
		FollowFuture: &follow,
	})
	if err != nil || reused {
		t.Fatalf("CreateSubscription failed: err=%v reused=%v", err, reused)
	}
	if detail.FulfilledUnits != 3 || detail.Status != database.SubscriptionStatusCompleted {
		t.Fatalf("expected 3 emby-fulfilled units and completed status, got fulfilled=%d status=%s", detail.FulfilledUnits, detail.Status)
	}

	// Simulate site evidence showing episode 6 exists (TMDB under-counted domestic drama).
	if err := svc.RecordEpisodeEvidence(detail.ID, 1, 6, "国产热剧.S01E06.2160p.WEB-DL", 0); err != nil {
		t.Fatalf("RecordEpisodeEvidence: %v", err)
	}
	afterEv, err := svc.GetSubscriptionDetail(detail.ID)
	if err != nil {
		t.Fatalf("GetSubscriptionDetail: %v", err)
	}
	if afterEv.Status != database.SubscriptionStatusActive || len(afterEv.PendingHints) != 1 || afterEv.PendingHints[0].Suggested != 6 {
		t.Fatalf("expected active status with pending hint suggested=6, got status=%s hints=%+v", afterEv.Status, afterEv.PendingHints)
	}

	// User confirms floor=6 -> expands S01E04..S01E06 placeholder wanted items.
	expanded, err := svc.ApplyEpisodeFloor(detail.ID, 1, 6, false)
	if err != nil {
		t.Fatalf("ApplyEpisodeFloor: %v", err)
	}
	if expanded.TotalUnits != 6 || expanded.FulfilledUnits != 3 || expanded.MissingUnits != 3 {
		t.Fatalf("expected total=6 fulfilled=3 missing=3, got %+v", expanded.SubscriptionSummary)
	}
}

func TestSmartMemoryOptimisticLockingAndTwinsOnDemand(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			20261: {
				Kind:             "movie",
				TMDBID:           20261,
				Title:            "The Odyssey",
				OriginalTitle:    "The Odyssey",
				Year:             2026,
				OriginalLanguage: "en",
				ReleaseDate:      "2026-07-17",
			},
		},
		search: []organizer.TMDBDiscoverItem{
			{Kind: "movie", TMDBID: 20261, Title: "The Odyssey", Year: 2026},
			{Kind: "movie", TMDBID: 20262, Title: "The Odyssey", Year: 2026},
		},
	}
	svc, _ := newTestService(t, meta)

	mem, err := svc.GetSmartMemory()
	if err != nil {
		t.Fatalf("GetSmartMemory: %v", err)
	}
	stale := *mem
	mem.WatchableLanguages = []string{"zh", "en"}
	updated, err := svc.UpdateSmartMemory(*mem)
	if err != nil || updated.Revision != mem.Revision+1 {
		t.Fatalf("UpdateSmartMemory failed: err=%v updated=%+v", err, updated)
	}
	if _, err := svc.UpdateSmartMemory(stale); !errors.Is(err, database.ErrSmartMemoryConflict) {
		t.Fatalf("expected ErrSmartMemoryConflict on stale revision, got %v", err)
	}

	media, _, err := svc.EnsureMediaByTMDB(context.Background(), "movie", 20261, false)
	if err != nil {
		t.Fatalf("EnsureMediaByTMDB: %v", err)
	}
	if media.IdentityTwinsJSON != nil {
		t.Fatalf("expected IdentityTwinsJSON to remain nil until probed on demand")
	}
	twins, err := svc.EnsureTwins(context.Background(), media)
	if err != nil || len(twins) != 1 || twins[0].TMDBID != 20262 {
		t.Fatalf("expected 1 same-title same-year twin (20262), got twins=%+v err=%v", twins, err)
	}
}

func TestActivityFoldingAndAtomicClaim(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			888: {Kind: "movie", TMDBID: 888, Title: "测试电影", Year: 2025, ReleaseDate: "2025-01-01"},
		},
	}
	svc, store := newTestService(t, meta)
	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{Kind: "movie", TMDBID: 888})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// Record two stalled events with the same dedupe_key -> must fold into 1 row with RepeatCount=2.
	for i := 0; i < 2; i++ {
		if err := store.Subscriptions.RecordActivity(store.DB, &database.SubscriptionActivity{
			SubscriptionID: detail.ID,
			EventType:      "stalled",
			DedupeKey:      "stalled:888:0:0",
			Summary:        "任务停滞 15 分钟",
		}); err != nil {
			t.Fatalf("RecordActivity: %v", err)
		}
	}
	acts, _, err := svc.ListActivities(detail.ID, 20, 0)
	if err != nil {
		t.Fatalf("ListActivities: %v", err)
	}
	folded := 0
	for _, a := range acts {
		if a.DedupeKey == "stalled:888:0:0" {
			folded++
			if a.RepeatCount != 2 {
				t.Fatalf("expected RepeatCount=2, got %d", a.RepeatCount)
			}
		}
	}
	if folded != 1 {
		t.Fatalf("expected 1 folded activity row, got %d", folded)
	}

	// Atomic claim should succeed once and reject second concurrent claim.
	wid := detail.WantedItems[0].ID
	c1, err := store.Subscriptions.ClaimWantedItems(store.DB, []uint{wid}, []string{database.WantedStatusWanted}, database.WantedStatusGrabbed)
	if err != nil || len(c1) != 1 {
		t.Fatalf("first claim failed: c1=%v err=%v", c1, err)
	}
	c2, err := store.Subscriptions.ClaimWantedItems(store.DB, []uint{wid}, []string{database.WantedStatusWanted}, database.WantedStatusGrabbed)
	if err != nil || len(c2) != 0 {
		t.Fatalf("second concurrent claim should claim 0, got %v err=%v", c2, err)
	}

	// Evaluate candidate dry-run works cleanly.
	_, evals, err := svc.IngestAndEvaluateCandidate(matcher.CandidateInput{
		SourceKind: "cloud_share",
		Provider:   "115",
		Title:      "测试电影.2025.2160p.WEB-DL.HEVC-GRP",
		Subtitle:   "官方中字",
	})
	if err != nil || len(evals) != 1 || !evals[0].Identity.Matched || !evals[0].SmartEligible {
		t.Fatalf("expected candidate evaluation match & smart eligible, got evals=%+v err=%v", evals, err)
	}
}

func TestListScheduleNextEpisodeAndMetadataRefresh(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			9001: {
				Kind:   "tv",
				TMDBID: 9001,
				Title:  "连载剧A",
				Status: "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						EpisodeCount: 3,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "序章", AirDate: "2026-12-08"},
							{Number: 2, Name: "交锋", AirDate: "2026-12-09"},
							{Number: 3, Name: "转折", AirDate: "2026-12-16"},
						},
					},
				},
			},
			9002: {
				Kind:   "tv",
				TMDBID: 9002,
				Title:  "连载剧B",
				Status: "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 2,
						Name:         "第 2 季",
						EpisodeCount: 1,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "新篇章", AirDate: "2026-12-11"},
						},
					},
				},
			},
		},
	}
	// newTestService sets today to 2026-12-09.
	svc, store := newTestService(t, meta)

	// Mark S01E02 (today 2026-12-09) as already in Emby so NextEpisode advances to E03 (2026-12-16).
	if err := store.EmbyShadowEpisodes.UpsertBatch(store.DB, []database.EmbyShadowEpisode{
		{ItemID: "e9001-2", TMDBID: 9001, SeasonNumber: 1, EpisodeNumber: 2, Path: "/cloud/a_s01e02.strm"},
	}); err != nil {
		t.Fatalf("seed emby: %v", err)
	}

	follow := false
	d1, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:         "tv",
		TMDBID:       9001,
		Seasons:      []int{1},
		FollowFuture: &follow,
	})
	if err != nil {
		t.Fatalf("CreateSubscription 9001: %v", err)
	}
	if d1.NextEpisode == nil || d1.NextEpisode.EpisodeNumber != 3 || d1.NextEpisode.AirDate != "2026-12-16" || d1.NextEpisode.Name != "转折" {
		t.Fatalf("unexpected NextEpisode on detail: %+v", d1.NextEpisode)
	}
	if len(d1.WantedItems) != 3 || d1.WantedItems[0].EpisodeName != "序章" {
		t.Fatalf("expected WantedItems[0].EpisodeName=序章, got %+v", d1.WantedItems)
	}

	d2, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:         "tv",
		TMDBID:       9002,
		Seasons:      []int{2},
		FollowFuture: &follow,
	})
	if err != nil {
		t.Fatalf("CreateSubscription 9002: %v", err)
	}

	summaries, err := svc.ListSubscriptions("all")
	if err != nil {
		t.Fatalf("ListSubscriptions: %v", err)
	}
	foundD1, foundD2 := false, false
	for _, s := range summaries {
		if s.ID == d1.ID && s.NextEpisode != nil && s.NextEpisode.EpisodeNumber == 3 {
			foundD1 = true
		}
		if s.ID == d2.ID && s.NextEpisode != nil && s.NextEpisode.EpisodeNumber == 1 {
			foundD2 = true
		}
	}
	if !foundD1 || !foundD2 {
		t.Fatalf("expected NextEpisode populated in ListSubscriptions for d1 & d2, got %+v", summaries)
	}

	allSchedule, err := svc.ListSchedule("all")
	if err != nil {
		t.Fatalf("ListSchedule: %v", err)
	}
	var schedule []ScheduleEntry
	for _, e := range allSchedule {
		if e.SubscriptionID == d1.ID || e.SubscriptionID == d2.ID {
			schedule = append(schedule, e)
		}
	}
	if len(schedule) != 4 {
		t.Fatalf("expected 4 schedule entries for d1+d2, got %d", len(schedule))
	}
	expectedOrder := []string{"2026-12-08", "2026-12-09", "2026-12-11", "2026-12-16"}
	for i, wantDate := range expectedOrder {
		if schedule[i].AirDate != wantDate {
			t.Fatalf("schedule[%d].AirDate = %s, want %s", i, schedule[i].AirDate, wantDate)
		}
	}
	if schedule[2].Title != "连载剧B" || schedule[2].EpisodeName != "新篇章" {
		t.Fatalf("unexpected schedule[2]: %+v", schedule[2])
	}

	// Simulate TMDB publishing a new episode air date and force metadata refresh.
	meta.details[9002].Seasons[0].EpisodeCount = 2
	meta.details[9002].Seasons[0].Episodes = append(meta.details[9002].Seasons[0].Episodes, organizer.TMDBSubscriptionEpisode{
		Number:  2,
		Name:    "后续",
		AirDate: "2026-12-18",
	})
	refreshed, _ := svc.RefreshDueMetadata(context.Background(), true)
	if refreshed < 2 {
		t.Fatalf("RefreshDueMetadata: expected at least 2 refreshed, got %d", refreshed)
	}
	allAfter, err := svc.ListSchedule("all")
	if err != nil {
		t.Fatalf("ListSchedule after refresh: %v", err)
	}
	var scheduleAfter []ScheduleEntry
	for _, e := range allAfter {
		if e.SubscriptionID == d1.ID || e.SubscriptionID == d2.ID {
			scheduleAfter = append(scheduleAfter, e)
		}
	}
	if len(scheduleAfter) != 5 || scheduleAfter[4].AirDate != "2026-12-18" || scheduleAfter[4].EpisodeName != "后续" {
		t.Fatalf("expected newly refreshed episode on 2026-12-18, got %+v", scheduleAfter)
	}
}
