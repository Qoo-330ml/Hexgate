package subscription

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func newIsolatedTestService(t *testing.T, meta MetadataProvider) (*Service, *database.Store) {
	t.Helper()
	_ = database.Close()
	svc, store := newTestService(t, meta)
	t.Cleanup(func() {
		_ = database.Close()
	})
	return svc, store
}

func TestPollOrganizingWanted_S00E03NeverFulfillsS01AndBlacklistsAttempt(t *testing.T) {
	svc, store := newIsolatedTestService(t, nil)
	s00Path := "/每日更新/tv/日番/石纪元 (2019)/Season 0/石纪元 - S00E03 - 2160p - BDRip - AV1 - FLAC - AAC - ASS - NoxiaAI.mkv"
	backend := &fakeUpgradeAuditBackend{
		jobState: PipelineJobState{
			Status:         database.MediaPipelineStatusSucceeded,
			Stage:          database.MediaPipelineStageCompleted,
			UsedOrganizer:  true,
			OrganizedPaths: []string{s00Path},
			OrganizedFiles: []OrganizedFileRecord{
				{Path: s00Path, Season: 0, Episode: 3, MediaType: "tv"},
			},
		},
	}
	svc.delivery = backend

	media := &database.MediaItem{TMDBID: 86031, Kind: "tv", Title: "石纪元", Year: 2019}
	if err := store.DB.Create(media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusActive}
	if err := store.Subscriptions.SaveSubscription(store.DB, sub); err != nil {
		t.Fatalf("save sub: %v", err)
	}
	jobID := uint(217)
	att := &database.SubscriptionAttempt{
		SubscriptionID:       sub.ID,
		CandidateFingerprint: "fp-stone-bad-ed2k",
		DeliveryMethod:       "cloud_offline",
		Status:               database.AttemptStatusImported,
		PipelineJobID:        &jobID,
	}
	if err := store.Subscriptions.SaveAttempt(store.DB, att); err != nil {
		t.Fatalf("save attempt: %v", err)
	}
	attID := att.ID

	wanted := []database.SubscriptionWantedItem{
		{SubscriptionID: sub.ID, MediaItemID: media.ID, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 1, InScope: true, Status: database.WantedStatusOrganizing, PipelineJobID: &jobID, ActiveAttemptID: &attID},
		{SubscriptionID: sub.ID, MediaItemID: media.ID, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 2, InScope: true, Status: database.WantedStatusOrganizing, PipelineJobID: &jobID, ActiveAttemptID: &attID},
		{SubscriptionID: sub.ID, MediaItemID: media.ID, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 3, InScope: true, Status: database.WantedStatusOrganizing, PipelineJobID: &jobID, ActiveAttemptID: &attID},
	}
	if err := store.Subscriptions.SaveWantedItems(store.DB, wanted); err != nil {
		t.Fatalf("save wanted: %v", err)
	}

	rep, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("PollOrganizingWanted: %v", err)
	}
	if rep.Fulfilled != 0 || rep.Reverted != 3 {
		t.Fatalf("expected Fulfilled=0 Reverted=3 when only S00E03 was organized for S01, got %+v", rep)
	}

	var reloaded []database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ?", sub.ID).Order("episode_number ASC").Find(&reloaded).Error; err != nil {
		t.Fatalf("reload wanted: %v", err)
	}
	for _, w := range reloaded {
		if w.Status != database.WantedStatusWanted {
			t.Fatalf("S01E%02d status=%q, want wanted", w.EpisodeNumber, w.Status)
		}
		if w.CurrentFilePath != "" {
			t.Fatalf("S01E%02d must not receive S00E03 path, got %q", w.EpisodeNumber, w.CurrentFilePath)
		}
		if w.PipelineJobID != nil || w.ActiveAttemptID != nil {
			t.Fatalf("S01E%02d pipeline/attempt pointers must be cleared, got job=%v att=%v", w.EpisodeNumber, w.PipelineJobID, w.ActiveAttemptID)
		}
	}

	var reloadedAtt database.SubscriptionAttempt
	if err := store.DB.First(&reloadedAtt, att.ID).Error; err != nil {
		t.Fatalf("reload attempt: %v", err)
	}
	if reloadedAtt.Status != database.AttemptStatusFailed || !reloadedAtt.Blacklisted {
		t.Fatalf("complete-miss attempt must be marked failed+blacklisted, got status=%q blacklisted=%v", reloadedAtt.Status, reloadedAtt.Blacklisted)
	}
}

func TestPollOrganizingWanted_PathFallbackRespectsExplicitSeasonZero(t *testing.T) {
	svc, store := newIsolatedTestService(t, nil)
	s00Path := "/每日更新/tv/日番/石纪元 (2019)/Season 0/石纪元 - S00E03 - 2160p - BDRip - AV1 - FLAC - AAC - ASS - NoxiaAI.mkv"
	backend := &fakeUpgradeAuditBackend{
		jobState: PipelineJobState{
			Status:         database.MediaPipelineStatusSucceeded,
			Stage:          database.MediaPipelineStageCompleted,
			UsedOrganizer:  true,
			OrganizedPaths: []string{s00Path}, // OrganizedFiles intentionally omitted to test path-parsing fallback
		},
	}
	svc.delivery = backend

	media := &database.MediaItem{TMDBID: 86032, Kind: "tv", Title: "石纪元", Year: 2019}
	_ = store.DB.Create(media).Error
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusActive}
	_ = store.Subscriptions.SaveSubscription(store.DB, sub)
	jobID := uint(218)
	_ = store.Subscriptions.SaveWantedItems(store.DB, []database.SubscriptionWantedItem{
		{SubscriptionID: sub.ID, MediaItemID: media.ID, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 3, InScope: true, Status: database.WantedStatusOrganizing, PipelineJobID: &jobID},
	})

	rep, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("PollOrganizingWanted: %v", err)
	}
	if rep.Fulfilled != 0 || rep.Reverted != 1 {
		t.Fatalf("path fallback must not attach S00E03 to S01E03, got %+v", rep)
	}
}

func TestPollOrganizingWanted_PartialOrganizeFulfillsOnlyMatchedUnits(t *testing.T) {
	svc, store := newIsolatedTestService(t, nil)
	p1 := "/每日更新/tv/日番/石纪元 (2019)/Season 1/石纪元 - S01E01.mkv"
	p2 := "/每日更新/tv/日番/石纪元 (2019)/Season 1/石纪元 - S01E02.mkv"
	backend := &fakeUpgradeAuditBackend{
		jobState: PipelineJobState{
			Status:         database.MediaPipelineStatusSucceeded,
			Stage:          database.MediaPipelineStageCompleted,
			UsedOrganizer:  true,
			OrganizedPaths: []string{p1, p2},
			OrganizedFiles: []OrganizedFileRecord{
				{Path: p1, Season: 1, Episode: 1, MediaType: "tv"},
				{Path: p2, Season: 1, Episode: 2, MediaType: "tv"},
			},
		},
	}
	svc.delivery = backend

	media := &database.MediaItem{TMDBID: 86033, Kind: "tv", Title: "石纪元", Year: 2019}
	_ = store.DB.Create(media).Error
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusActive}
	_ = store.Subscriptions.SaveSubscription(store.DB, sub)
	jobID := uint(219)
	att := &database.SubscriptionAttempt{
		SubscriptionID:       sub.ID,
		CandidateFingerprint: "fp-stone-partial",
		DeliveryMethod:       "cloud_share",
		Status:               database.AttemptStatusImported,
		PipelineJobID:        &jobID,
	}
	_ = store.Subscriptions.SaveAttempt(store.DB, att)
	attID := att.ID

	_ = store.Subscriptions.SaveWantedItems(store.DB, []database.SubscriptionWantedItem{
		{SubscriptionID: sub.ID, MediaItemID: media.ID, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 1, InScope: true, Status: database.WantedStatusOrganizing, PipelineJobID: &jobID, ActiveAttemptID: &attID},
		{SubscriptionID: sub.ID, MediaItemID: media.ID, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 2, InScope: true, Status: database.WantedStatusOrganizing, PipelineJobID: &jobID, ActiveAttemptID: &attID},
		{SubscriptionID: sub.ID, MediaItemID: media.ID, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 3, InScope: true, Status: database.WantedStatusOrganizing, PipelineJobID: &jobID, ActiveAttemptID: &attID},
	})

	rep, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("PollOrganizingWanted: %v", err)
	}
	if rep.Fulfilled != 2 || rep.Reverted != 1 {
		t.Fatalf("expected Fulfilled=2 Reverted=1, got %+v", rep)
	}

	var reloaded []database.SubscriptionWantedItem
	_ = store.DB.Where("subscription_id = ?", sub.ID).Order("episode_number ASC").Find(&reloaded).Error
	if reloaded[0].Status != database.WantedStatusFulfilled || reloaded[0].CurrentFilePath != p1 {
		t.Fatalf("S01E01 = (%q, %q), want fulfilled %q", reloaded[0].Status, reloaded[0].CurrentFilePath, p1)
	}
	if reloaded[1].Status != database.WantedStatusFulfilled || reloaded[1].CurrentFilePath != p2 {
		t.Fatalf("S01E02 = (%q, %q), want fulfilled %q", reloaded[1].Status, reloaded[1].CurrentFilePath, p2)
	}
	if reloaded[2].Status != database.WantedStatusWanted || reloaded[2].CurrentFilePath != "" {
		t.Fatalf("S01E03 = (%q, %q), want reverted wanted with empty path", reloaded[2].Status, reloaded[2].CurrentFilePath)
	}

	var reloadedAtt database.SubscriptionAttempt
	_ = store.DB.First(&reloadedAtt, att.ID).Error
	if reloadedAtt.Status != database.AttemptStatusImported || reloadedAtt.Blacklisted {
		t.Fatalf("partially-fulfilled attempt should stay imported/unblacklisted, got status=%q blacklisted=%v", reloadedAtt.Status, reloadedAtt.Blacklisted)
	}
}

func TestCloudOffline_MultiLineED2KSplitsAndFiltersWantedOnly(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			86035: {
				TMDBID:        86035,
				Kind:          "tv",
				Title:         "石纪元",
				OriginalTitle: "Dr. STONE",
				Year:          2019,
				Status:        "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "Season 1",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "E1", AirDate: "2019-07-05"},
							{Number: 2, Name: "E2", AirDate: "2019-07-12"},
						},
					},
					{
						SeasonNumber: 2,
						Name:         "Season 2",
						EpisodeCount: 1,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "S2E1", AirDate: "2021-01-14"},
						},
					},
				},
			},
		},
	}

	svc, store := newIsolatedTestService(t, meta)
	attachTestStorageCfg(svc)
	del := &fakeDeliveryBackend{provider: "115"}
	svc.SetDeliveryBackend(del)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          86035,
		Seasons:         []int{1}, // Subscribed ONLY to Season 1 (NOT S00, NOT S02)
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	ed2kS00 := "ed2k://|file|Dr.STONE.S00E03.Ryusui.2022.2160p.BDRip.AV1-NoxiaAI.mkv|2912345678|8dd8de383f11aaea9d818587c21665ea|/"
	ed2kS01E01 := "ed2k://|file|Dr.STONE.S01E01.2019.2160p.BDRip.AV1-NoxiaAI.mkv|1512345678|11111111111111111111111111111111|/"
	ed2kS01E02 := "ed2k://|file|Dr.STONE.S01E02.2019.2160p.BDRip.AV1-NoxiaAI.mkv|1522345678|22222222222222222222222222222222|/"
	ed2kS02E01 := "ed2k://|file|Dr.STONE.S02E01.2021.2160p.BDRip.AV1-NoxiaAI.mkv|1532345678|33333333333333333333333333333333|/"
	ed2kArchive := "ed2k://|file|%E5%AD%97%E5%B9%95%E5%A4%87%E4%BB%BD.rar|123456|44444444444444444444444444444444|/"

	multiLineED2K := strings.Join([]string{ed2kS00, ed2kS01E01, ed2kS01E02, ed2kS02E01, ed2kArchive}, "\n")

	sum, err := svc.IngestSourceItems(context.Background(), "src-hdhive", []vfsplugin.SourceItem{{
		ExternalID:  "hdhive-stone-pack",
		SourceKind:  "ed2k",
		Provider:    "hdhive",
		Title:       "石纪元 Dr. STONE 2019 2160p BDRip AV1 简繁日字幕-NoxiaAI",
		DownloadURL: multiLineED2K,
		TMDBID:      86035,
	}}, true)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if sum.Dispatched != 2 {
		var acts []database.SubscriptionActivity
		_ = store.DB.Where("subscription_id = ?", detail.ID).Find(&acts).Error
		t.Fatalf("expected Dispatched=2 (only S01E01 & S01E02), got %+v, offlineReqs=%d, acts=%+v", sum, len(del.offlineReqs), acts)
	}
	if len(del.offlineReqs) != 2 {
		t.Fatalf("expected 2 separate single-URL SubmitCloudOffline calls, got %d: %+v", len(del.offlineReqs), del.offlineReqs)
	}
	if del.offlineReqs[0].URL != ed2kS01E01 || del.offlineReqs[1].URL != ed2kS01E02 {
		t.Fatalf("unexpected submitted URLs:\n  [0]=%q\n  [1]=%q", del.offlineReqs[0].URL, del.offlineReqs[1].URL)
	}

	var attempts []database.SubscriptionAttempt
	if err := store.DB.Where("subscription_id = ?", detail.ID).Order("id ASC").Find(&attempts).Error; err != nil {
		t.Fatalf("list attempts: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected 2 independent SubscriptionAttempts, got %d", len(attempts))
	}
	if attempts[0].CandidateFingerprint == attempts[1].CandidateFingerprint || !strings.Contains(attempts[0].CandidateFingerprint, "#line:") {
		t.Fatalf("expected distinct per-line fingerprints, got %q and %q", attempts[0].CandidateFingerprint, attempts[1].CandidateFingerprint)
	}
	for i, att := range attempts {
		var uIDs []uint
		_ = json.Unmarshal([]byte(att.UnitsJSON), &uIDs)
		if len(uIDs) != 1 {
			t.Fatalf("attempt[%d] expected 1 bound unit ID, got %v", i, uIDs)
		}
		if strings.Contains(att.RemotePath, "\n") {
			t.Fatalf("attempt[%d] RemotePath must be single clean URL, got %q", i, att.RemotePath)
		}
	}
}

func TestCloudOffline_MultiLineED2KNoWantedMatchSkipsCleanly(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			86034: {
				TMDBID:        86034,
				Kind:          "tv",
				Title:         "石纪元",
				OriginalTitle: "Dr. STONE",
				Year:          2019,
				Status:        "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "Season 1",
						EpisodeCount: 1,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "E1", AirDate: "2019-07-05"},
						},
					},
				},
			},
		},
	}

	svc, store := newIsolatedTestService(t, meta)
	attachTestStorageCfg(svc)
	del := &fakeDeliveryBackend{provider: "115"}
	svc.SetDeliveryBackend(del)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          86034,
		Seasons:         []int{1},
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	multiLine := strings.Join([]string{
		"ed2k://|file|Dr.STONE.S00E03.Ryusui.2160p.BDRip.AV1-NoxiaAI.mkv|2912345678|8dd8de383f11aaea9d818587c21665ea|/",
		"ed2k://|file|Dr.STONE.S02E01.2160p.BDRip.AV1-NoxiaAI.mkv|1532345678|33333333333333333333333333333333|/",
	}, "\n")

	sum, err := svc.IngestSourceItems(context.Background(), "src-hdhive", []vfsplugin.SourceItem{{
		ExternalID:  "hdhive-stone-wrong-season",
		SourceKind:  "ed2k",
		Provider:    "hdhive",
		Title:       "石纪元 Dr. STONE S01 2160p BDRip AV1 简繁字幕-NoxiaAI",
		DownloadURL: multiLine,
		TMDBID:      86034,
	}}, true)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if sum.Dispatched != 0 || len(del.offlineReqs) != 0 {
		t.Fatalf("must not submit offline when no line matches wanted S01, sum=%+v reqs=%d", sum, len(del.offlineReqs))
	}

	det, _ := svc.GetSubscriptionDetail(detail.ID)
	if len(det.WantedItems) != 1 || det.WantedItems[0].Status != database.WantedStatusWanted {
		t.Fatalf("wanted unit must remain wanted, got %+v", det.WantedItems)
	}
	var actCount int64
	_ = store.DB.Model(&database.SubscriptionActivity{}).
		Where("subscription_id = ? AND event_type = ?", detail.ID, "cloud_offline_no_wanted_match").
		Count(&actCount).Error
	if actCount == 0 {
		t.Fatalf("expected cloud_offline_no_wanted_match activity recorded")
	}
}

func TestMatchShareFilesToWanted_ExplicitSeasonZeroNeverMatchesSeasonOne(t *testing.T) {
	media := &database.MediaItem{Kind: "tv", Title: "石纪元"}
	entries := []ShareFileEntry{
		{ID: "f-s00e03", Name: "石纪元 - S00E03.mkv", Path: "/石纪元/Season 0/石纪元 - S00E03.mkv", Size: 2_000_000_000},
	}
	pending := []database.SubscriptionWantedItem{
		{ID: 101, Kind: "episode", SeasonNumber: 1, EpisodeNumber: 3},
	}
	fileIDs, matched := matchShareFilesToWanted(media, entries, pending)
	if len(fileIDs) != 0 || len(matched) != 0 {
		t.Fatalf("explicit S00E03 in cloud share must not match S01E03, got ids=%v matched=%+v", fileIDs, matched)
	}
}
