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
