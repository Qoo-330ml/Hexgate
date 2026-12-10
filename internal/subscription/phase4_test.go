package subscription

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type fakeUpgradeDelivery struct {
	*fakeDeliveryBackend
	transferJobID   uint
	jobStates       map[uint]PipelineJobState
	queuedDeletions []UpgradeDeletionRequest
	nextDeletionID  uint
}

func (f *fakeUpgradeDelivery) TransferShare(ctx context.Context, req ShareTransferRequest) (*ShareTransferOutcome, error) {
	out, err := f.fakeDeliveryBackend.TransferShare(ctx, req)
	if err == nil && out != nil && f.transferJobID > 0 {
		out.PipelineJobID = f.transferJobID
	}
	return out, err
}

func (f *fakeUpgradeDelivery) CheckMediaPipelineJob(_ context.Context, jobID uint) (PipelineJobState, error) {
	if st, ok := f.jobStates[jobID]; ok {
		return st, nil
	}
	return PipelineJobState{Status: database.MediaPipelineStatusRunning}, nil
}

func (f *fakeUpgradeDelivery) EnqueueUpgradeDeletion(_ context.Context, req UpgradeDeletionRequest) (uint, error) {
	f.nextDeletionID++
	f.queuedDeletions = append(f.queuedDeletions, req)
	return f.nextDeletionID, nil
}

func attachTestStorageCfg(svc *Service) {
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{{ID: "115-main", Name: "115主号", Type: "115", Enabled: true}},
		},
		Subscription: gcfg.SubscriptionConfig{Enabled: true, DefaultStorageID: "115-main"},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }
}

func TestPhase4AntiRawAwaitingSubtitles(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			777: {
				Kind:             "movie",
				TMDBID:           777,
				Title:            "千与千寻",
				OriginalTitle:    "Spirited Away",
				Year:             2001,
				OriginalLanguage: "ja",
				Status:           "Released",
				ReleaseDate:      "2001-07-20",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	del := &fakeDeliveryBackend{provider: "115"}
	svc.SetDeliveryBackend(del)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          777,
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// 1. Raw foreign 2160p release (no Chinese subtitle/audio) -> MUST enter awaiting_subtitles, zero dispatch.
	sum, err := svc.IngestSourceItems(context.Background(), "src-1", []vfsplugin.SourceItem{{
		ExternalID:  "raw-1",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Spirited.Away.2001.2160p.WEB-DL.HEVC-RAWGRP",
		DownloadURL: "https://115cdn.com/s/raw1",
		TMDBID:      777,
	}}, true)
	if err != nil {
		t.Fatalf("ingest raw: %v", err)
	}
	if sum.Dispatched != 0 {
		t.Fatalf("expected 0 dispatched for foreign raw release, got %d", sum.Dispatched)
	}

	detAfterRaw, err := svc.GetSubscriptionDetail(detail.ID)
	if err != nil {
		t.Fatalf("detail: %v", err)
	}
	w := detAfterRaw.WantedItems[0]
	if w.Status != database.WantedStatusAwaitingSubtitles {
		t.Fatalf("wanted status = %q, want %q", w.Status, database.WantedStatusAwaitingSubtitles)
	}
	if w.SelectionState == nil || w.SelectionState.Phase != database.WantedStatusAwaitingSubtitles {
		t.Fatalf("expected awaiting_subtitles selection state, got %+v", w.SelectionState)
	}

	// 2. Chinese subtitled 2160p release arrives -> dispatches immediately.
	sum2, err := svc.IngestSourceItems(context.Background(), "src-1", []vfsplugin.SourceItem{{
		ExternalID:  "sub-1",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Spirited.Away.2001.2160p.WEB-DL.HEVC.CHS-SUBGRP",
		Subtitle:    "官方中字",
		DownloadURL: "https://115cdn.com/s/sub1",
		TMDBID:      777,
	}}, true)
	if err != nil {
		t.Fatalf("ingest sub: %v", err)
	}
	if sum2.Dispatched != 1 {
		t.Fatalf("expected 1 dispatched for subtitled target release, got %d", sum2.Dispatched)
	}
}

func TestPhase4SmartWaitingPredictReleaseAndSeriesLock(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			888: {
				Kind:             "tv",
				TMDBID:           888,
				Title:            "庆余年",
				OriginalTitle:    "Joy of Life",
				Year:             2024,
				OriginalLanguage: "zh",
				Status:           "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{{
					SeasonNumber: 1,
					Name:         "第 1 季",
					EpisodeCount: 6,
					Episodes: []organizer.TMDBSubscriptionEpisode{
						{Number: 1, AirDate: "2026-11-01"},
						{Number: 2, AirDate: "2026-11-08"},
						{Number: 3, AirDate: "2026-11-15"},
						{Number: 4, AirDate: "2026-11-22"},
						{Number: 5, AirDate: "2026-11-29"},
						{Number: 6, AirDate: "2026-12-06"},
					},
				}},
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.SetNowFunc(func() time.Time { return curNow })

	del := &fakeDeliveryBackend{provider: "115"}
	svc.SetDeliveryBackend(del)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          888,
		SelectionMode:   "smart",
		Seasons:         []int{1},
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// Mark E01-E05 already fulfilled with 20m average import lead time.
	for _, w := range detail.WantedItems {
		if w.EpisodeNumber <= 5 {
			gAt := baseNow.Add(-24 * time.Hour)
			fAt := gAt.Add(20 * time.Minute)
			_ = svc.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", w.ID).Updates(map[string]any{
				"status":       database.WantedStatusFulfilled,
				"grabbed_at":   &gAt,
				"fulfilled_at": &fAt,
			}).Error
		}
	}

	// Seed historical single-episode release facts for E01-E05:
	// 1080p arrives at T, 2160p WEB-DL from GroupA arrives consistently at T + 2h.
	for ep := 1; ep <= 5; ep++ {
		epBase := baseNow.Add(-time.Duration(6-ep) * 7 * 24 * time.Hour)
		_, _ = svc.IngestSourceItems(context.Background(), "hist", []vfsplugin.SourceItem{
			{
				ExternalID:  fmt.Sprintf("h1080-%d", ep),
				SourceKind:  "cloud_share",
				Provider:    "115",
				Title:       fmt.Sprintf("Joy.of.Life.2024.S01E%02d.1080p.WEB-DL.H264-FastGrp", ep),
				DownloadURL: fmt.Sprintf("https://115cdn.com/s/h1080-%d", ep),
				TMDBID:      888,
				PublishedAt: epBase.Unix(),
			},
			{
				ExternalID:  fmt.Sprintf("h2160-%d", ep),
				SourceKind:  "cloud_share",
				Provider:    "115",
				Title:       fmt.Sprintf("Joy.of.Life.2024.S01E%02d.2160p.WEB-DL.HEVC-GroupA", ep),
				DownloadURL: fmt.Sprintf("https://115cdn.com/s/h2160-%d", ep),
				TMDBID:      888,
				PublishedAt: epBase.Add(2 * time.Hour).Unix(),
			},
		}, false)
	}

	// Now E06 1080p arrives (below 2160p target). Default budget is 24h,
	// but PredictRelease knows GroupA 2160p arrives in 2h ± 30m (radius min 1800s -> 2.5h).
	sum, err := svc.IngestSourceItems(context.Background(), "live", []vfsplugin.SourceItem{{
		ExternalID:  "e06-1080",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Joy.of.Life.2024.S01E06.1080p.WEB-DL.H264-FastGrp",
		DownloadURL: "https://115cdn.com/s/e06-1080",
		TMDBID:      888,
		PublishedAt: curNow.Unix(),
	}}, true)
	if err != nil {
		t.Fatalf("ingest e06 1080p: %v", err)
	}
	if sum.Dispatched != 0 {
		t.Fatalf("expected E06 to enter smart waiting instead of immediate 1080p grab, got dispatched=%d", sum.Dispatched)
	}

	detWaiting, err := svc.GetSubscriptionDetail(detail.ID)
	if err != nil {
		t.Fatalf("detail: %v", err)
	}
	e06 := detWaiting.WantedItems[5]
	if e06.Status != database.WantedStatusWaiting {
		t.Fatalf("E06 status = %q, want waiting", e06.Status)
	}
	if e06.SelectionState == nil || e06.SelectionState.Prediction == nil || e06.SelectionState.WaitUntil == nil {
		t.Fatalf("expected PredictRelease selection state on E06, got %+v", e06.SelectionState)
	}
	// Predicted wait_until MUST be shortened well below the 24h default budget (~2.5h).
	waitDur := e06.SelectionState.WaitUntil.Sub(curNow)
	if waitDur > 4*time.Hour || waitDur < 2*time.Hour {
		t.Fatalf("expected predicted wait duration around 2.5h, got %v", waitDur)
	}
	if detWaiting.NextExpectedImportAt == nil {
		t.Fatalf("expected SubscriptionSummary.NextExpectedImportAt to be populated")
	}

	// Advance clock past predicted window (3h later, still way before 24h default budget) -> fallback picks 1080p immediately!
	curNow = baseNow.Add(3 * time.Hour)
	rep, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("dispatch after predicted window: %v", err)
	}
	if rep.DispatchedUnits != 1 {
		t.Fatalf("expected E06 to dispatch 1080p fallback once predicted window elapsed, got %d", rep.DispatchedUnits)
	}
	detDone, _ := svc.GetSubscriptionDetail(detail.ID)
	if detDone.WantedItems[5].LockedSeriesKey == "" {
		t.Fatalf("expected LockedSeriesKey to be recorded after dispatch")
	}
}

func TestPhase4SafeUpgradePendingDeletionAndRollback(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			999: {
				Kind:             "movie",
				TMDBID:           999,
				Title:            "星际穿越",
				OriginalTitle:    "Interstellar",
				Year:             2014,
				OriginalLanguage: "zh",
				Status:           "Released",
				ReleaseDate:      "2014-11-07",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	baseDel := &fakeDeliveryBackend{provider: "115"}
	upDel := &fakeUpgradeDelivery{
		fakeDeliveryBackend: baseDel,
		transferJobID:       501,
		jobStates:           map[uint]PipelineJobState{},
	}
	svc.SetDeliveryBackend(upDel)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          999,
		SelectionMode:   "smart",
		UpgradeEnabled:  true,
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// Simulate existing fulfilled 1080p WEB-DL cloud file.
	oldSnap := matcher.QualitySnapshot{
		Version:           matcher.SnapshotVersion,
		Resolution:        "1080p",
		SourceTier:        "web-dl",
		HDR:               []string{"SDR"},
		SubtitleLanguages: []string{"zh"},
	}
	oldSnapJSON, _ := oldSnap.MarshalFullJSON()
	_ = svc.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", detail.WantedItems[0].ID).Updates(map[string]any{
		"status":               database.WantedStatusFulfilled,
		"current_storage_id":   "115-main",
		"current_file_path":    "/云盘电影/Interstellar (2014)/Interstellar.1080p.WEB-DL.mkv",
		"current_quality_json": oldSnapJSON,
	}).Error
	_ = svc.store.DB.Model(&database.Subscription{}).Where("id = ?", detail.ID).Update("status", database.SubscriptionStatusCompleted).Error

	// 1. High-spec 2160p REMUX arrives on a completed+upgrade_enabled subscription -> starts upgrade without touching old file!
	sum, err := svc.IngestSourceItems(context.Background(), "src-up", []vfsplugin.SourceItem{{
		ExternalID:  "up-4k",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Interstellar.2014.2160p.REMUX.DV.HEVC.CHS-UPGRP",
		DownloadURL: "https://115cdn.com/s/up4k",
		TMDBID:      999,
	}}, true)
	if err != nil {
		t.Fatalf("ingest 4k upgrade: %v", err)
	}
	if sum.Dispatched != 1 {
		t.Fatalf("expected 1 upgrade unit dispatched, got %d", sum.Dispatched)
	}
	if len(upDel.queuedDeletions) != 0 {
		t.Fatalf("old cloud file MUST NOT be deleted before pipeline verification!")
	}

	detMid, _ := svc.GetSubscriptionDetail(detail.ID)
	if detMid.WantedItems[0].Status != database.WantedStatusOrganizing {
		t.Fatalf("expected organizing status while MediaPipelineJob runs, got %q", detMid.WantedItems[0].Status)
	}
	if detMid.UpgradingUnits != 1 {
		t.Fatalf("expected UpgradingUnits=1, got %d", detMid.UpgradingUnits)
	}

	// 2. Pipeline #501 succeeds -> old cloud file is queued into PendingDeletion (delayed recycle bin).
	upDel.jobStates[501] = PipelineJobState{
		Status:         database.MediaPipelineStatusSucceeded,
		Stage:          database.MediaPipelineStageCompleted,
		OrganizedPaths: []string{"/云盘电影/Interstellar (2014)/Interstellar.2160p.REMUX.mkv"},
	}
	pollRep, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("poll organizing: %v", err)
	}
	if pollRep.Fulfilled != 1 || pollRep.UpgradesRecycled != 1 {
		t.Fatalf("unexpected poll report: %+v", pollRep)
	}
	if len(upDel.queuedDeletions) != 1 || upDel.queuedDeletions[0].RemotePath != "/云盘电影/Interstellar (2014)/Interstellar.1080p.WEB-DL.mkv" {
		t.Fatalf("unexpected queued deletions: %+v", upDel.queuedDeletions)
	}

	detDone, _ := svc.GetSubscriptionDetail(detail.ID)
	wDone := detDone.WantedItems[0]
	if wDone.Status != database.WantedStatusFulfilled || wDone.CurrentFilePath != "/云盘电影/Interstellar (2014)/Interstellar.2160p.REMUX.mkv" {
		t.Fatalf("unexpected upgraded unit: %+v", wDone)
	}
	if wDone.SelectionState == nil || wDone.SelectionState.PendingDeletionID != 1 {
		t.Fatalf("expected PendingDeletionID=1 recorded, got %+v", wDone.SelectionState)
	}

	// 3. Test failure rollback path: simulate another upgrade where pipeline fails -> reverts to previous baseline cleanly.
	var prevQual matcher.QualitySnapshot
	_ = json.Unmarshal([]byte(oldSnapJSON), &prevQual)
	failJob := uint(502)
	failSel := encodeSelectionState(&WantedSelectionState{
		Phase:                "upgrading",
		UpgradePending:       true,
		UpgradeFromStorageID: "115-main",
		UpgradeFromFilePath:  "/云盘电影/Interstellar (2014)/Interstellar.2160p.REMUX.mkv",
		UpgradeFromQuality:   &prevQual,
	})
	_ = svc.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", wDone.ID).Updates(map[string]any{
		"status":               database.WantedStatusOrganizing,
		"pipeline_job_id":      &failJob,
		"selection_state_json": failSel,
	}).Error
	upDel.jobStates[502] = PipelineJobState{
		Status:       database.MediaPipelineStatusFailed,
		ErrorMessage: "STRM 生成失败",
	}
	pollFail, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("poll failed upgrade: %v", err)
	}
	if pollFail.Reverted != 1 || len(upDel.queuedDeletions) != 1 {
		t.Fatalf("expected clean rollback with zero extra deletions, rep=%+v dels=%d", pollFail, len(upDel.queuedDeletions))
	}
	detRev, _ := svc.GetSubscriptionDetail(detail.ID)
	if detRev.WantedItems[0].Status != database.WantedStatusFulfilled {
		t.Fatalf("expected unit restored to fulfilled after failed upgrade, got %q", detRev.WantedItems[0].Status)
	}

	// 4. Test ReselectWantedItem resets unit cleanly.
	detResel, err := svc.ReselectWantedItem(detail.ID, wDone.ID)
	if err != nil {
		t.Fatalf("reselect: %v", err)
	}
	if detResel.WantedItems[0].Status != database.WantedStatusWanted || detResel.WantedItems[0].LockedSeriesKey != "" {
		t.Fatalf("expected reset wanted state after reselect, got %+v", detResel.WantedItems[0])
	}
}

func TestPhase4RuleUpgradeHDRImplicationNoChurn(t *testing.T) {
	spec := matcher.RuleSetSpec{
		Resolutions: []string{"2160p", "1080p"},
		SourceTiers: []string{"remux", "web-dl"},
		HDRAllowed:  []string{"HDR10", "DV", "SDR"},
	}
	cur := matcher.QualitySnapshot{Version: 1, Resolution: "2160p", SourceTier: "web-dl", HDR: []string{"DV"}}
	sameImplied := matcher.QualitySnapshot{Version: 1, Resolution: "2160p", SourceTier: "web-dl", HDR: []string{"HDR10"}}
	if matcher.IsRuleUpgrade(sameImplied, cur, spec, []string{"resolution", "source", "hdr"}) {
		t.Fatalf("HDR10 should not churn DV when DV implies HDR10 and HDR10 is preferred equally via base layer")
	}
	remuxUp := matcher.QualitySnapshot{Version: 1, Resolution: "2160p", SourceTier: "remux", HDR: []string{"HDR10"}}
	if !matcher.IsRuleUpgrade(remuxUp, cur, spec, []string{"resolution", "source"}) {
		t.Fatalf("expected 2160p remux to strictly upgrade 2160p web-dl")
	}
}

func TestSmartWaitingDefaultsBackfillBypassAndPolicyEditRefresh(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			6601: {
				Kind:             "tv",
				TMDBID:           6601,
				Title:            "测试热播剧",
				OriginalTitle:    "Hot Drama",
				Year:             2026,
				OriginalLanguage: "zh",
				Status:           "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2026-11-01"}, // >7d old -> backfill bypass
							{Number: 2, AirDate: "2026-12-09"}, // fresh today -> 4h default wait
						},
					},
					{
						SeasonNumber: 2,
						Name:         "第 2 季",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2026-12-20"},
							{Number: 2, AirDate: "2026-12-27"},
						},
					},
				},
			},
			6602: {
				Kind:             "movie",
				TMDBID:           6602,
				Title:            "老电影",
				OriginalTitle:    "Old Classic",
				Year:             2020,
				OriginalLanguage: "zh",
				Status:           "Released",
				ReleaseDate:      "2020-05-01", // >30d old -> backfill bypass
			},
			6603: {
				Kind:             "movie",
				TMDBID:           6603,
				Title:            "新电影",
				OriginalTitle:    "Fresh Movie",
				Year:             2026,
				OriginalLanguage: "zh",
				Status:           "Released",
				ReleaseDate:      "2026-12-05", // within 30d -> 12h default wait
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	del := &fakeDeliveryBackend{provider: "115"}
	svc.SetDeliveryBackend(del)

	// 1. Verify defaults are 4h (episode) and 12h (movie), and UpdateSmartMemory allows 0.
	mem, err := svc.GetSmartMemory()
	if err != nil {
		t.Fatalf("GetSmartMemory: %v", err)
	}
	if mem.Defaults.EpisodeWaitHours != 4 || mem.Defaults.MovieWaitHours != 12 {
		t.Fatalf("unexpected default wait hours: ep=%d movie=%d, want 4/12", mem.Defaults.EpisodeWaitHours, mem.Defaults.MovieWaitHours)
	}

	// 2. Create TV subscription (season 1 only) and verify AvailableSeasons includes both seasons.
	followFalse := false
	tvSub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          6601,
		SelectionMode:   "smart",
		Seasons:         []int{1},
		FollowFuture:    &followFalse,
		UpgradeEnabled:  true,
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create tv sub: %v", err)
	}
	if len(tvSub.AvailableSeasons) != 2 {
		t.Fatalf("expected 2 available_seasons on detail, got %d", len(tvSub.AvailableSeasons))
	}

	// 3. Ingest 1080p for E01 (aired >7d ago) and E02 (aired today):
	// E01 must bypass smart wait & dispatch immediately; E02 must enter waiting with 4h deadline.
	sum, err := svc.IngestSourceItems(context.Background(), "src-tv", []vfsplugin.SourceItem{
		{
			ExternalID:  "hot-e01",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "Hot.Drama.2026.S01E01.1080p.WEB-DL.H264-GRP",
			DownloadURL: "https://115cdn.com/s/hot-e01",
			TMDBID:      6601,
		},
		{
			ExternalID:  "hot-e02",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "Hot.Drama.2026.S01E02.1080p.WEB-DL.H264-GRP",
			DownloadURL: "https://115cdn.com/s/hot-e02",
			TMDBID:      6601,
		},
	}, true)
	if err != nil {
		t.Fatalf("ingest tv: %v", err)
	}
	if sum.Dispatched != 1 {
		t.Fatalf("expected E01 backfill dispatched immediately and E02 waiting, got dispatched=%d", sum.Dispatched)
	}
	detTV, _ := svc.GetSubscriptionDetail(tvSub.ID)
	e02 := detTV.WantedItems[1]
	if e02.Status != database.WantedStatusWaiting || e02.SelectionState == nil || e02.SelectionState.WaitUntil == nil {
		t.Fatalf("expected E02 waiting with wait_until, got %+v", e02)
	}
	if dur := e02.SelectionState.WaitUntil.Sub(now); dur != 4*time.Hour {
		t.Fatalf("expected E02 wait duration 4h, got %v", dur)
	}

	// 4. Edit subscription: shorten episode_wait_hours from 4 -> 2 (should update wait_until immediately)
	// and expand seasons to [1, 2].
	newPol := *detTV.SmartPolicy
	newPol.EpisodeWaitHours = 2
	updatedTV, err := svc.UpdateSubscription(tvSub.ID, UpdateSubscriptionRequest{
		SmartPolicy: &newPol,
		Seasons:     []int{1, 2},
		HasSeasons:  true,
	})
	if err != nil {
		t.Fatalf("UpdateSubscription shorten wait: %v", err)
	}
	if len(updatedTV.Seasons) != 2 {
		t.Fatalf("expected 2 selected seasons after update, got %v", updatedTV.Seasons)
	}
	e02Short := updatedTV.WantedItems[1]
	if e02Short.Status != database.WantedStatusWaiting || e02Short.SelectionState == nil || e02Short.SelectionState.WaitUntil == nil {
		t.Fatalf("expected E02 still waiting with tightened deadline, got %+v", e02Short)
	}
	if dur := e02Short.SelectionState.WaitUntil.Sub(now); dur != 2*time.Hour {
		t.Fatalf("expected E02 wait duration tightened to 2h, got %v", dur)
	}

	// 5. Edit subscription: set episode_wait_hours = 0 -> waiting unit immediately resets to wanted.
	zeroPol := *updatedTV.SmartPolicy
	zeroPol.EpisodeWaitHours = 0
	unlockedTV, err := svc.UpdateSubscription(tvSub.ID, UpdateSubscriptionRequest{
		SmartPolicy: &zeroPol,
	})
	if err != nil {
		t.Fatalf("UpdateSubscription zero wait: %v", err)
	}
	if unlockedTV.SmartPolicy == nil || unlockedTV.SmartPolicy.EpisodeWaitHours != 0 {
		t.Fatalf("expected EpisodeWaitHours=0 persisted, got %+v", unlockedTV.SmartPolicy)
	}
	if unlockedTV.WantedItems[1].Status != database.WantedStatusWanted {
		t.Fatalf("expected E02 reset to wanted when wait_hours=0, got %q", unlockedTV.WantedItems[1].Status)
	}

	// 6. Verify old movie (>30d) dispatches immediately while fresh movie (<30d) waits 12h.
	oldMovie, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          6602,
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create old movie sub: %v", err)
	}
	freshMovie, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          6603,
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create fresh movie sub: %v", err)
	}
	sumMov, err := svc.IngestSourceItems(context.Background(), "src-mov", []vfsplugin.SourceItem{
		{
			ExternalID:  "old-mov-1080",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "Old.Classic.2020.1080p.WEB-DL.H264-GRP",
			DownloadURL: "https://115cdn.com/s/old-mov",
			TMDBID:      6602,
		},
		{
			ExternalID:  "fresh-mov-1080",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "Fresh.Movie.2026.1080p.WEB-DL.H264-GRP",
			DownloadURL: "https://115cdn.com/s/fresh-mov",
			TMDBID:      6603,
		},
	}, true)
	if err != nil {
		t.Fatalf("ingest movies: %v", err)
	}
	if sumMov.Dispatched != 1 {
		t.Fatalf("expected only old movie dispatched immediately, got %d", sumMov.Dispatched)
	}
	detOld, _ := svc.GetSubscriptionDetail(oldMovie.ID)
	if detOld.WantedItems[0].Status == database.WantedStatusWaiting {
		t.Fatalf("old movie should not wait, got status=%q", detOld.WantedItems[0].Status)
	}
	detFresh, _ := svc.GetSubscriptionDetail(freshMovie.ID)
	if detFresh.WantedItems[0].Status != database.WantedStatusWaiting || detFresh.WantedItems[0].SelectionState == nil || detFresh.WantedItems[0].SelectionState.WaitUntil == nil {
		t.Fatalf("fresh movie should enter waiting, got %+v", detFresh.WantedItems[0])
	}
	if dur := detFresh.WantedItems[0].SelectionState.WaitUntil.Sub(now); dur != 12*time.Hour {
		t.Fatalf("expected fresh movie wait duration 12h, got %v", dur)
	}

	// 7. UpdateSmartMemory accepts 0 wait hours without resetting to legacy 24/48.
	mem.Defaults.EpisodeWaitHours = 0
	mem.Defaults.MovieWaitHours = 0
	savedMem, err := svc.UpdateSmartMemory(*mem)
	if err != nil {
		t.Fatalf("UpdateSmartMemory zero: %v", err)
	}
	if savedMem.Defaults.EpisodeWaitHours != 0 || savedMem.Defaults.MovieWaitHours != 0 {
		t.Fatalf("expected 0 wait hours persisted in smart memory, got ep=%d movie=%d", savedMem.Defaults.EpisodeWaitHours, savedMem.Defaults.MovieWaitHours)
	}
}
