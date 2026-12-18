package subscription

import (
	"context"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type fakeSourceCatalog struct {
	sources []SourceInstanceDescriptor
	search  func(ctx context.Context, instanceID string, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error)
	feed    func(ctx context.Context, instanceID string, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error)
	payload func(ctx context.Context, instanceID string, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error)
}

func (f *fakeSourceCatalog) ListActiveSources() []SourceInstanceDescriptor { return f.sources }
func (f *fakeSourceCatalog) SearchSource(ctx context.Context, instanceID string, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	if f.search != nil {
		return f.search(ctx, instanceID, req)
	}
	return &vfsplugin.SourceItemsResponse{}, nil
}
func (f *fakeSourceCatalog) FetchSourceFeed(ctx context.Context, instanceID string, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	if f.feed != nil {
		return f.feed(ctx, instanceID, req)
	}
	return &vfsplugin.SourceItemsResponse{}, nil
}
func (f *fakeSourceCatalog) FetchSourcePayload(ctx context.Context, instanceID string, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	if f.payload != nil {
		return f.payload(ctx, instanceID, req)
	}
	return nil, ErrDeliveryUnsup
}

type fakeDeliveryBackend struct {
	provider             string
	providerByStorage    map[string]string
	shareFilesByURL      map[string][]ShareFileEntry
	shareErrByURL        map[string]error
	listShareCalls       map[string]int
	transferReqs         []ShareTransferRequest
	offlineReqs          []CloudOfflineRequest
	offlineStatus        CloudOfflineStatus
	offlineCompleteReqs  []CloudOfflineCompleteRequest
	offlineCompleteJobID uint
	stageReqs            []StageUploadRequest
	stageErr             error
	onStageUpload        func(req StageUploadRequest)
}

func (f *fakeDeliveryBackend) StorageProvider(storageID string) string {
	if f.providerByStorage != nil {
		if p, ok := f.providerByStorage[storageID]; ok {
			return p
		}
	}
	return f.provider
}
func (f *fakeDeliveryBackend) SupportsShareTransfer(string) bool { return true }
func (f *fakeDeliveryBackend) SupportsOfflineDownload(string) bool {
	return true
}
func (f *fakeDeliveryBackend) ListShareFiles(_ context.Context, _, shareURL, _ string) ([]ShareFileEntry, string, error) {
	if f.listShareCalls == nil {
		f.listShareCalls = make(map[string]int)
	}
	f.listShareCalls[shareURL]++
	if err, ok := f.shareErrByURL[shareURL]; ok {
		return nil, "", err
	}
	return f.shareFilesByURL[shareURL], "Demo Share", nil
}
func (f *fakeDeliveryBackend) TransferShare(_ context.Context, req ShareTransferRequest) (*ShareTransferOutcome, error) {
	f.transferReqs = append(f.transferReqs, req)
	return &ShareTransferOutcome{
		SavePath:        "/待整理",
		ReceivedFileIDs: req.FileIDs,
		PipelineJobID:   101,
	}, nil
}
func (f *fakeDeliveryBackend) SubmitCloudOffline(_ context.Context, req CloudOfflineRequest) (string, error) {
	f.offlineReqs = append(f.offlineReqs, req)
	return "off-task-1", nil
}
func (f *fakeDeliveryBackend) CheckCloudOffline(_ context.Context, _, _, _ string) (CloudOfflineStatus, error) {
	return f.offlineStatus, nil
}
func (f *fakeDeliveryBackend) CompleteCloudOfflinePipeline(_ context.Context, req CloudOfflineCompleteRequest) (uint, error) {
	f.offlineCompleteReqs = append(f.offlineCompleteReqs, req)
	return f.offlineCompleteJobID, nil
}
func (f *fakeDeliveryBackend) UploadStagedDir(_ context.Context, req StageUploadRequest) (*StageUploadOutcome, error) {
	f.stageReqs = append(f.stageReqs, req)
	if f.onStageUpload != nil {
		f.onStageUpload(req)
	}
	if f.stageErr != nil {
		return nil, f.stageErr
	}
	return &StageUploadOutcome{
		UploadedFiles: len(req.Files),
		RemotePath:    "/云整理入库",
		PipelineJobID: 202,
	}, nil
}

func TestPhase2PassiveIngestCloudShareDelivery(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			693134: {
				Kind:             "movie",
				TMDBID:           693134,
				IMDbID:           "tt15239678",
				Title:            "沙丘2",
				OriginalTitle:    "Dune: Part Two",
				Year:             2024,
				OriginalLanguage: "en",
				Status:           "Released",
				ReleaseDate:      "2024-03-01",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{{ID: "115-main", Name: "115主号", Type: "115", Enabled: true}},
		},
		Subscription: gcfg.SubscriptionConfig{Enabled: true, DefaultStorageID: "115-main"},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	delivery := &fakeDeliveryBackend{
		provider: "115",
		shareFilesByURL: map[string][]ShareFileEntry{
			"https://115.com/s/sw3dune2?password=abcd": {
				{ID: "f-movie-1", Name: "Dune.Part.Two.2024.2160p.WEB-DL.HDR10.CHS.mkv", Path: "/Dune.Part.Two.2024.2160p.WEB-DL.HDR10.CHS.mkv", Size: 20 << 30},
			},
		},
	}
	svc.SetDeliveryBackend(delivery)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:              "movie",
		TMDBID:            693134,
		SelectionMode:     "smart",
		TargetStorageID:   "115-main",
		PlaybackStorageID: "openlist-play",
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// Ingest a cloud_share candidate via passive hook -> should immediately match and transfer.
	sum, err := svc.IngestSourceItems(context.Background(), "pansou-1", []vfsplugin.SourceItem{
		{
			ExternalID:  "ps-1",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "沙丘2 Dune.Part.Two.2024.2160p.WEB-DL.HDR10.简繁中字",
			DownloadURL: "https://115.com/s/sw3dune2?password=abcd",
			ReceiveCode: "abcd",
			TMDBID:      693134,
		},
	}, true)
	if err != nil {
		t.Fatalf("ingest failed: %v", err)
	}
	if sum.Upserted != 1 || sum.Dispatched != 1 {
		t.Fatalf("expected upserted=1 dispatched=1, got %+v", sum)
	}
	if len(delivery.transferReqs) != 1 {
		t.Fatalf("expected 1 transfer call, got %d", len(delivery.transferReqs))
	}
	tr := delivery.transferReqs[0]
	if tr.StorageID != "115-main" || tr.PipelineHint.PlaybackStorageID != "openlist-play" {
		t.Fatalf("expected transfer/playback storage separation, got %+v", tr)
	}
	if len(tr.FileIDs) != 1 || tr.FileIDs[0] != "f-movie-1" {
		t.Fatalf("expected selective file_id f-movie-1, got %v", tr.FileIDs)
	}

	updated, err := svc.GetSubscriptionDetail(detail.ID)
	if err != nil {
		t.Fatalf("reload detail: %v", err)
	}
	if updated.WantedItems[0].Status != database.WantedStatusOrganizing {
		t.Fatalf("expected organizing status after pipeline job, got %s", updated.WantedItems[0].Status)
	}
}

func TestPhase2PinnedShareIncrementalWatchRelinkAndEpisodeEvidence(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			95555: {
				Kind:             "tv",
				TMDBID:           95555,
				Title:            "庆余年",
				Year:             2019,
				OriginalLanguage: "zh",
				OriginCountries:  []string{"CN"},
				Status:           "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						EpisodeCount: 3,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2019-11-26"},
							{Number: 2, AirDate: "2019-11-26"},
							{Number: 3, AirDate: "2019-11-27"},
						},
					},
				},
			},
		},
	}
	svc, st := newTestService(t, meta)

	// Pre-populate Emby shadow with S01E01 so only E02 & E03 are missing.
	if err := st.DB.Create(&database.EmbyShadowEpisode{
		TMDBID:        95555,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesName:    "庆余年",
	}).Error; err != nil {
		t.Fatalf("seed emby shadow: %v", err)
	}

	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:          true,
			DefaultStorageID: "115-main",
			ShareAutoRelink:  true,
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	deadURL := "https://115.com/s/sw3dead?password=1111"
	freshURL := "https://115.com/s/sw3fresh?password=2222"

	delivery := &fakeDeliveryBackend{
		provider: "115",
		shareErrByURL: map[string]error{
			deadURL: ErrShareExpired,
		},
		shareFilesByURL: map[string][]ShareFileEntry{
			freshURL: {
				{ID: "f-e1", Name: "庆余年.S01E01.2160p.mkv", Path: "/庆余年/庆余年.S01E01.2160p.mkv", Size: 3 << 30},
				{ID: "f-e2", Name: "庆余年.S01E02.2160p.mkv", Path: "/庆余年/庆余年.S01E02.2160p.mkv", Size: 3 << 30},
				{ID: "f-e3", Name: "庆余年.S01E03.2160p.mkv", Path: "/庆余年/庆余年.S01E03.2160p.mkv", Size: 3 << 30},
				// Episode 4 exceeds TMDB episode_count=3 -> should populate domestic drama episode_evidence!
				{ID: "f-e4", Name: "庆余年.S01E04.2160p.mkv", Path: "/庆余年/庆余年.S01E04.2160p.mkv", Size: 3 << 30},
			},
		},
	}
	catalog := &fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pansou-1", Name: "PanSou", PluginType: "pansou"}},
		search: func(_ context.Context, _ string, _ vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
			return &vfsplugin.SourceItemsResponse{
				Items: []vfsplugin.SourceItem{{
					ExternalID:  "relink-1",
					SourceKind:  "cloud_share",
					Provider:    "115",
					Title:       "庆余年 2019 S01 2160p 全集",
					DownloadURL: freshURL,
					ReceiveCode: "2222",
					TMDBID:      95555,
				}},
			}, nil
		},
	}

	svc.SetSourceCatalog(catalog)
	svc.SetDeliveryBackend(delivery)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          95555,
		Seasons:         []int{1},
		TargetStorageID: "115-main",
		PinnedShares:    []PinnedShare{{URL: deadURL, ReceiveCode: "1111", Provider: "115", Status: "active"}},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	rep, err := svc.RunPinnedShareWatch(context.Background(), detail.ID)
	if err != nil {
		t.Fatalf("watch pinned shares: %v", err)
	}
	if rep.RelinkedShares != 1 {
		t.Fatalf("expected auto-relink count 1, got %+v", rep)
	}
	if rep.TransferredUnits != 2 {
		t.Fatalf("expected only missing E02 & E03 transferred (2 units), got %+v", rep)
	}
	if len(delivery.transferReqs) != 1 || len(delivery.transferReqs[0].FileIDs) != 2 {
		t.Fatalf("expected 1 selective transfer with 2 file_ids (not E01), got %+v", delivery.transferReqs)
	}
	for _, fid := range delivery.transferReqs[0].FileIDs {
		if fid == "f-e1" {
			t.Fatalf("must not re-transfer already owned E01 (f-e1)")
		}
	}

	after, err := svc.GetSubscriptionDetail(detail.ID)
	if err != nil {
		t.Fatalf("reload detail: %v", err)
	}
	if len(after.PendingHints) != 1 || after.PendingHints[0].Suggested != 4 {
		t.Fatalf("expected domestic drama episode hint suggesting 4 episodes, got %+v", after.PendingHints)
	}
}

func TestPhase2CloudOfflineSubmitAndTimeoutFallback(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			42: {
				Kind:             "movie",
				TMDBID:           42,
				Title:            "流浪地球2",
				Year:             2023,
				OriginalLanguage: "zh",
				OriginCountries:  []string{"CN"},
				Status:           "Released",
				ReleaseDate:      "2023-01-22",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:                    true,
			DefaultStorageID:           "115-main",
			CloudOfflineTimeoutMinutes: 30,
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	delivery := &fakeDeliveryBackend{
		provider:      "115",
		offlineStatus: CloudOfflineStatus{State: "running", Percent: 10},
	}
	baseNow := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	svc.SetDeliveryBackend(delivery)
	svc.SetNowFunc(func() time.Time { return baseNow })

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          42,
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	sum, err := svc.IngestSourceItems(context.Background(), "pansou-1", []vfsplugin.SourceItem{{
		ExternalID:  "mag-1",
		SourceKind:  "magnet",
		Provider:    "magnet",
		Title:       "流浪地球2 2023 2160p WEB-DL",
		DownloadURL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		TMDBID:      42,
	}}, true)
	if err != nil || sum.Dispatched != 1 {
		t.Fatalf("expected cloud offline dispatch, sum=%+v err=%v", sum, err)
	}

	// Advance clock past 30 min timeout -> should mark attempt failed+blacklisted and release wanted unit back to wanted.
	svc.SetNowFunc(func() time.Time { return baseNow.Add(40 * time.Minute) })
	_, timedOut, err := svc.PollCloudOfflineAttempts(context.Background())
	if err != nil || timedOut != 1 {
		t.Fatalf("expected 1 timedOut offline attempt, got timedOut=%d err=%v", timedOut, err)
	}

	after, _ := svc.GetSubscriptionDetail(detail.ID)
	if after.WantedItems[0].Status != database.WantedStatusWanted {
		t.Fatalf("expected wanted unit released back to wanted for fallback, got %s", after.WantedItems[0].Status)
	}
}

func TestBuildPipelineHintClearsSeasonNumberForMultiSeasonUnits(t *testing.T) {
	svc := &Service{}
	sub := &database.Subscription{ID: 1}
	media := &database.MediaItem{Kind: "tv", TMDBID: 100, Title: "Demo Show", Year: 2024}

	singleSeason := svc.buildPipelineHint(sub, media, []database.SubscriptionWantedItem{
		{SeasonNumber: 2, EpisodeNumber: 1},
		{SeasonNumber: 2, EpisodeNumber: 2},
	})
	if singleSeason.SeasonNumber == nil || *singleSeason.SeasonNumber != 2 {
		t.Fatalf("single season hint = %v, want 2", singleSeason.SeasonNumber)
	}

	multiSeason := svc.buildPipelineHint(sub, media, []database.SubscriptionWantedItem{
		{SeasonNumber: 1, EpisodeNumber: 12},
		{SeasonNumber: 2, EpisodeNumber: 1},
	})
	if multiSeason.SeasonNumber != nil {
		t.Fatalf("multi season hint must have nil SeasonNumber, got %d", *multiSeason.SeasonNumber)
	}
}

func TestPollCloudOfflineCompletedTriggersLockedPipeline(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			42: {
				Kind:             "movie",
				TMDBID:           42,
				Title:            "流浪地球2",
				Year:             2023,
				OriginalLanguage: "zh",
				OriginCountries:  []string{"CN"},
				Status:           "Released",
				ReleaseDate:      "2023-01-22",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:          true,
			DefaultStorageID: "115-main",
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	delivery := &fakeDeliveryBackend{
		provider:             "115",
		offlineStatus:        CloudOfflineStatus{State: "completed", Percent: 100, Message: "The.Wandering.Earth.II.2023.2160p"},
		offlineCompleteJobID: 555,
	}
	svc.SetDeliveryBackend(delivery)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          42,
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	sum, err := svc.IngestSourceItems(context.Background(), "pansou-1", []vfsplugin.SourceItem{{
		ExternalID:  "mag-complete-1",
		SourceKind:  "magnet",
		Provider:    "magnet",
		Title:       "流浪地球2 2023 2160p WEB-DL",
		DownloadURL: "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		TMDBID:      42,
	}}, true)
	if err != nil || sum.Dispatched != 1 {
		t.Fatalf("expected cloud offline dispatch, sum=%+v err=%v", sum, err)
	}

	completed, timedOut, err := svc.PollCloudOfflineAttempts(context.Background())
	if err != nil || completed != 1 || timedOut != 0 {
		t.Fatalf("PollCloudOfflineAttempts = (%d, %d, %v), want (1, 0, nil)", completed, timedOut, err)
	}
	if len(delivery.offlineCompleteReqs) != 1 {
		t.Fatalf("expected 1 CompleteCloudOfflinePipeline call, got %d", len(delivery.offlineCompleteReqs))
	}
	req := delivery.offlineCompleteReqs[0]
	if req.ItemName != "The.Wandering.Earth.II.2023.2160p" || req.PipelineHint.TMDBID != 42 || req.PipelineHint.MediaType != "movie" {
		t.Fatalf("unexpected CompleteCloudOfflinePipeline req: %+v", req)
	}
	after, _ := svc.GetSubscriptionDetail(detail.ID)
	if after.WantedItems[0].Status != database.WantedStatusOrganizing {
		t.Fatalf("expected wanted status organizing after locked offline pipeline enqueue, got %s", after.WantedItems[0].Status)
	}
	var dbWanted database.SubscriptionWantedItem
	if err := svc.store.DB.First(&dbWanted, after.WantedItems[0].ID).Error; err != nil {
		t.Fatalf("load wanted item: %v", err)
	}
	if dbWanted.PipelineJobID == nil || *dbWanted.PipelineJobID != 555 {
		t.Fatalf("expected wanted PipelineJobID = 555, got %v", dbWanted.PipelineJobID)
	}
}

type hexPoolTestDeliveryBackend struct {
	fakeDeliveryBackend
	hexPoolSearchCalls int
}

var _ HexPoolDeliveryBackend = (*hexPoolTestDeliveryBackend)(nil)

func (h *hexPoolTestDeliveryBackend) SearchHexPool(context.Context, int, string, string) ([]vfsplugin.SourceItem, error) {
	h.hexPoolSearchCalls++
	return nil, nil
}

func (h *hexPoolTestDeliveryBackend) ReceiveHexPool(context.Context, HexPoolRapidRequest) (*ShareTransferOutcome, error) {
	return nil, ErrDeliveryUnsup
}

func TestCloudShareListDeduplicatedAcrossHexPoolPhases(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			96100: {
				Kind:             "tv",
				TMDBID:           96100,
				Title:            "测试剧集",
				Year:             2025,
				OriginalLanguage: "zh",
				Status:           "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2025-01-01"},
							{Number: 2, AirDate: "2025-01-02"},
						},
					},
				},
			},
		},
	}
	svc, st := newTestService(t, meta)
	// E01 is already owned so only E02 is missing.
	if err := st.DB.Create(&database.EmbyShadowEpisode{
		TMDBID:        96100,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeriesName:    "测试剧集",
	}).Error; err != nil {
		t.Fatalf("seed emby shadow: %v", err)
	}

	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:          true,
			DefaultStorageID: "115-main",
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	curNow := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return curNow })

	shareURL := "https://115.com/s/sw3staticonlyep1?password=abcd"
	del := &hexPoolTestDeliveryBackend{
		fakeDeliveryBackend: fakeDeliveryBackend{
			provider: "115",
			shareFilesByURL: map[string][]ShareFileEntry{
				// Only contains E01, so E02 gets cloud_share_no_wanted_match in Phase 3a
				// and triggers Phase 3b (HexPool + full deliveryOrder re-evaluation).
				shareURL: {
					{ID: "f1", Name: "测试剧集.S01E01.2160p.WEB-DL.mkv", Path: "/测试剧集/测试剧集.S01E01.2160p.WEB-DL.mkv", Size: 2 << 30},
				},
			},
		},
	}
	svc.SetDeliveryBackend(del)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          96100,
		Seasons:         []int{1},
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share", "hexpool_rapid", "cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	if _, err := svc.IngestSourceItems(context.Background(), "pansou-1", []vfsplugin.SourceItem{{
		ExternalID:  "ps-115-1",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "测试剧集 S01E01-E02 2160p WEB-DL 中字",
		DownloadURL: shareURL,
		ReceiveCode: "abcd",
		TMDBID:      96100,
	}}, false); err != nil {
		t.Fatalf("ingest candidate: %v", err)
	}

	rep1, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("round 1 search: %v", err)
	}
	if rep1.MatchedItems < 2 {
		t.Fatalf("expected candidate evaluated in both Phase 3a and Phase 3b (MatchedItems>=2), got %+v", rep1)
	}
	if del.hexPoolSearchCalls != 1 {
		t.Fatalf("expected Phase 3b HexPool fallback to run once, got %d", del.hexPoolSearchCalls)
	}
	if got := del.listShareCalls[shareURL]; got != 1 {
		t.Fatalf("expected 115 share_list called exactly once across Phase 3a + Phase 3b, got %d", got)
	}

	// Second search 30 minutes later: static 115 share is still cached for 6h -> 0 extra calls.
	curNow = curNow.Add(30 * time.Minute)
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true); err != nil {
		t.Fatalf("round 2 search: %v", err)
	}
	if got := del.listShareCalls[shareURL]; got != 1 {
		t.Fatalf("expected static 115 share_list cached across searches within 6h, got %d calls", got)
	}
}

func TestPinned115ShareWatchDefersStaticRecheckAndAbortsOnThrottle(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			96201: {
				Kind: "tv", TMDBID: 96201, Title: "剧集A", Year: 2025, Status: "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{{SeasonNumber: 1, EpisodeCount: 2, Episodes: []organizer.TMDBSubscriptionEpisode{{Number: 1, AirDate: "2025-01-01"}, {Number: 2, AirDate: "2025-01-02"}}}},
			},
			96202: {
				Kind: "tv", TMDBID: 96202, Title: "剧集B", Year: 2025, Status: "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{{SeasonNumber: 1, EpisodeCount: 2, Episodes: []organizer.TMDBSubscriptionEpisode{{Number: 1, AirDate: "2025-01-01"}, {Number: 2, AirDate: "2025-01-02"}}}},
			},
			96203: {
				Kind: "tv", TMDBID: 96203, Title: "剧集C", Year: 2025, Status: "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{{SeasonNumber: 1, EpisodeCount: 2, Episodes: []organizer.TMDBSubscriptionEpisode{{Number: 1, AirDate: "2025-01-01"}, {Number: 2, AirDate: "2025-01-02"}}}},
			},
		},
	}
	svc, _ := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:          true,
			DefaultStorageID: "115-main",
			ShareAutoRelink:  true,
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	baseNow := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.SetNowFunc(func() time.Time { return curNow })

	url115A := "https://115.com/s/sw3pinA?password=1111"
	url115B := "https://115.com/s/sw3pinB?password=2222"
	urlQuark := "https://pan.quark.cn/s/pinQ"

	del := &fakeDeliveryBackend{
		providerByStorage: map[string]string{
			"115-main": "115",
			"quark-1":  "quark",
		},
		shareFilesByURL: map[string][]ShareFileEntry{
			url115A:  {{ID: "x1", Name: "无关预告.mkv", Path: "/无关预告.mkv", Size: 1 << 20}},
			url115B:  {{ID: "x2", Name: "无关预告.mkv", Path: "/无关预告.mkv", Size: 1 << 20}},
			urlQuark: {{ID: "x3", Name: "无关预告.mkv", Path: "/无关预告.mkv", Size: 1 << 20}},
		},
	}
	svc.SetDeliveryBackend(del)

	subA, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind: "tv", TMDBID: 96201, Seasons: []int{1}, TargetStorageID: "115-main",
		PinnedShares: []PinnedShare{{URL: url115A, ReceiveCode: "1111", Provider: "115", Status: "active"}},
	})
	if err != nil {
		t.Fatalf("create subA: %v", err)
	}
	subB, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind: "tv", TMDBID: 96202, Seasons: []int{1}, TargetStorageID: "115-main",
		PinnedShares: []PinnedShare{{URL: url115B, ReceiveCode: "2222", Provider: "115", Status: "active"}},
	})
	if err != nil {
		t.Fatalf("create subB: %v", err)
	}
	if _, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind: "tv", TMDBID: 96203, Seasons: []int{1}, TargetStorageID: "quark-1",
		PinnedShares: []PinnedShare{{URL: urlQuark, Provider: "quark", Status: "active"}},
	}); err != nil {
		t.Fatalf("create subC: %v", err)
	}

	// T0: initial background watch checks all 3 shares once.
	if _, err := svc.RunPinnedShareWatch(context.Background(), 0); err != nil {
		t.Fatalf("T0 watch: %v", err)
	}
	if del.listShareCalls[url115A] != 1 || del.listShareCalls[url115B] != 1 || del.listShareCalls[urlQuark] != 1 {
		t.Fatalf("unexpected T0 calls: %+v", del.listShareCalls)
	}

	// T0+10m and T0+6h: static 115 shares are deferred (0 extra calls), mutable quark keeps checking.
	curNow = baseNow.Add(10 * time.Minute)
	if rep, err := svc.RunPinnedShareWatch(context.Background(), 0); err != nil || rep.RelinkedShares != 0 {
		t.Fatalf("T0+10m watch: rep=%+v err=%v", rep, err)
	}
	curNow = baseNow.Add(6 * time.Hour)
	if rep, err := svc.RunPinnedShareWatch(context.Background(), 0); err != nil || rep.RelinkedShares != 0 {
		t.Fatalf("T0+6h watch: rep=%+v err=%v", rep, err)
	}
	if del.listShareCalls[url115A] != 1 || del.listShareCalls[url115B] != 1 {
		t.Fatalf("expected static 115 shares deferred before 12h, got calls=%+v", del.listShareCalls)
	}
	if del.listShareCalls[urlQuark] != 3 {
		t.Fatalf("expected mutable quark share checked every tick (3), got %d", del.listShareCalls[urlQuark])
	}

	// Manual watch for subA at T0+6h forces immediate live recheck on url115A.
	if _, err := svc.RunPinnedShareWatch(context.Background(), subA.ID); err != nil {
		t.Fatalf("manual watch subA: %v", err)
	}
	if del.listShareCalls[url115A] != 2 {
		t.Fatalf("expected manual watch to force recheck url115A (2), got %d", del.listShareCalls[url115A])
	}

	// T0+12h+1m: subB becomes due and is checked; subA was checked at T0+6h so still deferred!
	curNow = baseNow.Add(12*time.Hour + time.Minute)
	if _, err := svc.RunPinnedShareWatch(context.Background(), 0); err != nil {
		t.Fatalf("T0+12h watch: %v", err)
	}
	if del.listShareCalls[url115A] != 2 || del.listShareCalls[url115B] != 2 {
		t.Fatalf("expected subB due at +12h and subA still deferred, calls=%+v", del.listShareCalls)
	}

	// Throttle circuit-breaker: when the first due 115 subscription hits rate limit at +25h,
	// the second 115 subscription on the same storage is aborted immediately (total 115 calls +1, not +2).
	curNow = baseNow.Add(25 * time.Hour)
	beforeThrottleTotal := del.listShareCalls[url115A] + del.listShareCalls[url115B]
	del.shareErrByURL = map[string]error{
		url115A: vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 rate limit"),
		url115B: vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 rate limit"),
	}
	if _, err := svc.RunPinnedShareWatch(context.Background(), 0); err != nil {
		t.Fatalf("throttled watch: %v", err)
	}
	afterThrottleTotal := del.listShareCalls[url115A] + del.listShareCalls[url115B]
	if afterThrottleTotal != beforeThrottleTotal+1 {
		t.Fatalf("expected only 1 115 call before same-storage rate-limit circuit breaker aborted remaining subscriptions, before=%d after=%d calls=%+v", beforeThrottleTotal, afterThrottleTotal, del.listShareCalls)
	}
	_ = subB
}
