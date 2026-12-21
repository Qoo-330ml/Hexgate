package subscription

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func newStallTestDownloaderCatalog(dlID string) *fakeDownloaderCatalog {
	f := newFakeDownloaderCatalog()
	f.downloaders = []DownloaderInstanceDescriptor{
		{ID: dlID, Name: "qB Stall Test", PluginType: "qbittorrent"},
	}
	return f
}

func TestEffectiveStalledMinutesConfig(t *testing.T) {
	cases := []struct {
		name         string
		cfg          gcfg.SubscriptionConfig
		wantReplace  int
		wantFallback int
	}{
		{
			name:         "defaults",
			cfg:          gcfg.SubscriptionConfig{},
			wantReplace:  30,
			wantFallback: 120,
		},
		{
			name:         "custom_replace_scales_fallback",
			cfg:          gcfg.SubscriptionConfig{StalledMinutesBeforeReplace: 45},
			wantReplace:  45,
			wantFallback: 180,
		},
		{
			name:         "small_replace_keeps_120m_fallback_floor",
			cfg:          gcfg.SubscriptionConfig{StalledMinutesBeforeReplace: 15},
			wantReplace:  15,
			wantFallback: 120,
		},
		{
			name:         "explicit_fallback_below_replace_clamped",
			cfg:          gcfg.SubscriptionConfig{StalledMinutesBeforeReplace: 30, StalledMinutesBeforeFallback: 20},
			wantReplace:  30,
			wantFallback: 30,
		},
		{
			name:         "explicit_fallback_respected",
			cfg:          gcfg.SubscriptionConfig{StalledMinutesBeforeReplace: 30, StalledMinutesBeforeFallback: 90},
			wantReplace:  30,
			wantFallback: 90,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EffectiveStalledMinutesBeforeReplace(); got != tc.wantReplace {
				t.Fatalf("EffectiveStalledMinutesBeforeReplace() = %d, want %d", got, tc.wantReplace)
			}
			if got := tc.cfg.EffectiveStalledMinutesBeforeFallback(); got != tc.wantFallback {
				t.Fatalf("EffectiveStalledMinutesBeforeFallback() = %d, want %d", got, tc.wantFallback)
			}
		})
	}
}

func TestCloudRateLimitDefersPTFallback(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			940001: {
				Kind:          "movie",
				TMDBID:        940001,
				Title:         "限流守卫测试电影",
				OriginalTitle: "Rate Guard Movie",
				Year:          2025,
				Status:        "Released",
				ReleaseDate:   "2025-02-01",
			},
		},
	}
	svc, store := newTestService(t, meta)
	baseNow := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.SetNowFunc(func() time.Time { return curNow })

	const dlID = "qb-stall-rate-1"
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "115-stall", Name: "115主号", Type: "115", Enabled: true},
				{ID: dlID, Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			DefaultStorageID:     "115-stall",
			DefaultDownloaderID:  dlID,
			DefaultDeliveryOrder: []string{"cloud_share", "pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	unlockedURL := "https://115cdn.com/s/sw3guard9401?password=abcd"
	payloadErr := errors.New("触发风控冷却中（HTTP 429 Too Many Requests）")
	src := &fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{
				ID:           "tmdbsrc-stall-1",
				Name:         "TMDB 索引源",
				PluginType:   "tmdbsrc",
				Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch, vfsplugin.CapSourcePayload, vfsplugin.CapSourceCloudShare, vfsplugin.CapSourceTMDBIndexed},
			},
		},
		search: func(_ context.Context, _ string, _ vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
			return &vfsplugin.SourceItemsResponse{
				Items: []vfsplugin.SourceItem{
					{
						ExternalID:     "tmdbsrc:940001:1",
						SourceKind:     "cloud_share",
						Provider:       "115",
						Category:       "movie",
						Title:          "Rate.Guard.Movie.2025.2160p.WEB-DL.H265.中字",
						DetailURL:      "https://tmdbsrc.example.com/s/940001",
						TMDBID:         940001,
						SizeBytes:      12 << 30,
						RequiresUnlock: true,
						UnlockCost:     2,
					},
				},
			}, nil
		},
		payload: func(_ context.Context, _ string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			if payloadErr != nil {
				return nil, payloadErr
			}
			return &vfsplugin.SourcePayloadResponse{
				Kind:        "link",
				URL:         unlockedURL,
				ReceiveCode: "abcd",
				CostPoints:  2,
			}, nil
		},
	}
	del := &fakeDeliveryBackend{
		provider: "115",
		shareFilesByURL: map[string][]ShareFileEntry{
			unlockedURL: {
				{ID: "f1", Name: "Rate.Guard.Movie.2025.2160p.WEB-DL.H265.CHS.mkv", Path: "/Rate.Guard.Movie.2025.2160p.WEB-DL.H265.CHS.mkv", Size: 12 << 30},
			},
		},
	}
	dl := newStallTestDownloaderCatalog(dlID)
	svc.SetSourceCatalog(src)
	svc.SetDeliveryBackend(del)
	svc.SetDownloaderCatalog(dl)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          940001,
		TargetStorageID: "115-stall",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"cloud_share", "pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// Pre-ingest a valid PT candidate so fallback would happen if not guarded.
	seed := 25
	free := 0.0
	hashPT := "940001" + strings.Repeat("c", 34)
	_, err = svc.IngestSourceItems(context.Background(), "pt-stall-1", []vfsplugin.SourceItem{
		{
			ExternalID:     "pt-940001",
			SourceKind:     "magnet",
			Provider:       "sitePT",
			Title:          "Rate.Guard.Movie.2025.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashPT,
			InfoHash:       hashPT,
			TMDBID:         940001,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	// Round 1: cloud_share hits 429 cooldown -> must NOT fall back to PT.
	rep1, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription round 1: %v", err)
	}
	if rep1.DispatchedUnits != 0 || len(dl.submitCalls) != 0 {
		t.Fatalf("expected PT fallback deferred on cloud 429, got dispatched=%d ptSubmits=%d", rep1.DispatchedUnits, len(dl.submitCalls))
	}

	var wanted database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ?", detail.ID).First(&wanted).Error; err != nil {
		t.Fatalf("load wanted: %v", err)
	}
	if wanted.Status != database.WantedStatusWanted {
		t.Fatalf("expected wanted status to stay wanted, got %s", wanted.Status)
	}
	if wanted.SearchAttempts != 0 {
		t.Fatalf("cloud rate-limited unit must not increment SearchAttempts, got %d", wanted.SearchAttempts)
	}
	if wanted.NextSearchAt == nil {
		t.Fatalf("expected NextSearchAt to be scheduled for short retry")
	}
	waitDur := wanted.NextSearchAt.Sub(curNow)
	if waitDur < 14*time.Minute || waitDur > 16*time.Minute {
		t.Fatalf("expected ~15m retry window on cloud rate limit, got %v", waitDur)
	}

	var deferredAct int64
	store.DB.Model(&database.SubscriptionActivity{}).
		Where("subscription_id = ? AND event_type = ?", detail.ID, "pt_fallback_deferred_by_cloud_limit").
		Count(&deferredAct)
	if deferredAct == 0 {
		t.Fatalf("expected pt_fallback_deferred_by_cloud_limit activity to be recorded")
	}

	// Round 2: cooldown clears -> cloud_share succeeds and PT is still never submitted.
	payloadErr = nil
	curNow = curNow.Add(16 * time.Minute)
	rep2, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription round 2: %v", err)
	}
	if rep2.DispatchedUnits != 1 || len(del.transferReqs) != 1 || len(dl.submitCalls) != 0 {
		t.Fatalf("expected cloud_share delivery after cooldown cleared, rep=%+v transfers=%d ptSubmits=%d", rep2, len(del.transferReqs), len(dl.submitCalls))
	}
}

func TestHexPoolQuotaExhaustedDefersPTFallbackPerEpisode(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			940002: {
				Kind:          "tv",
				TMDBID:        940002,
				Title:         "玉簟秋测试剧",
				OriginalTitle: "Lament Test",
				Year:          2026,
				Status:        "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "Season 1",
						EpisodeCount: 3,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "E1", AirDate: "2026-01-01"},
							{Number: 2, Name: "E2", AirDate: "2026-01-02"},
							{Number: 3, Name: "E3", AirDate: "2026-01-03"},
						},
					},
				},
			},
		},
	}
	svc, store := newTestService(t, meta)
	baseNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return baseNow })

	const dlID = "qb-stall-rate-2"
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "115-stall", Name: "115主号", Type: "115", Enabled: true},
				{ID: dlID, Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			DefaultStorageID:     "115-stall",
			DefaultDownloaderID:  dlID,
			DefaultDeliveryOrder: []string{"hexpool_rapid", "pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	hpDel := &fakeHexPoolDelivery{
		fakeDeliveryBackend: &fakeDeliveryBackend{provider: "115"},
		receiveErr:          fmt.Errorf("%w: RATE_LIMITED: hourly assist quota reached", ErrHexPoolQuotaExhausted),
		items: []vfsplugin.SourceItem{
			{
				SourceKind: "hexpool_rapid",
				Provider:   "115",
				ExternalID: "9400021111111111111111111111111111111111",
				Title:      "Lament.Test.2026.S01E01.2160p.WEB-DL.H265.中字.mkv",
				SHA1:       "9400021111111111111111111111111111111111",
				TMDBID:     940002,
				SizeBytes:  3 << 30,
			},
			{
				SourceKind: "hexpool_rapid",
				Provider:   "115",
				ExternalID: "9400022222222222222222222222222222222222",
				Title:      "Lament.Test.2026.S01E02.2160p.WEB-DL.H265.中字.mkv",
				SHA1:       "9400022222222222222222222222222222222222",
				TMDBID:     940002,
				SizeBytes:  3 << 30,
			},
		},
	}
	dl := newStallTestDownloaderCatalog(dlID)
	svc.SetDeliveryBackend(hpDel)
	svc.SetDownloaderCatalog(dl)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          940002,
		TargetStorageID: "115-stall",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"hexpool_rapid", "pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// Pre-ingest PT candidates for E01, E02, and E03. E03 has NO HexPool coverage, so only E03 should fall back to PT.
	seed := 30
	free := 0.0
	hashE1 := "940002" + strings.Repeat("1", 34)
	hashE2 := "940002" + strings.Repeat("2", 34)
	hashE3 := "940002" + strings.Repeat("3", 34)
	_, err = svc.IngestSourceItems(context.Background(), "pt-stall-2", []vfsplugin.SourceItem{
		{
			ExternalID:     "pt-940002-e1",
			SourceKind:     "magnet",
			Provider:       "sitePT",
			Title:          "Lament.Test.2026.S01E01.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashE1,
			InfoHash:       hashE1,
			TMDBID:         940002,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
		{
			ExternalID:     "pt-940002-e2",
			SourceKind:     "magnet",
			Provider:       "sitePT",
			Title:          "Lament.Test.2026.S01E02.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashE2,
			InfoHash:       hashE2,
			TMDBID:         940002,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
		{
			ExternalID:     "pt-940002-e3",
			SourceKind:     "magnet",
			Provider:       "sitePT",
			Title:          "Lament.Test.2026.S01E03.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashE3,
			InfoHash:       hashE3,
			TMDBID:         940002,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if hpDel.receiveCalls != 1 {
		t.Fatalf("expected 1 HexPool receive attempt before quota short-circuit, got %d", hpDel.receiveCalls)
	}
	if len(dl.submitCalls) != 1 || dl.submitCalls[0].InfoHash != hashE3 {
		t.Fatalf("expected ONLY E03 (uncovered by HexPool) to fall back to PT, got submitCalls=%+v rep=%+v", dl.submitCalls, rep)
	}

	var items []database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ?", detail.ID).Order("episode_number ASC").Find(&items).Error; err != nil {
		t.Fatalf("load wanted items: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 wanted items, got %d", len(items))
	}
	for _, ep := range items[:2] {
		if ep.Status != database.WantedStatusWanted || ep.SearchAttempts != 0 {
			t.Fatalf("E%02d should stay wanted with SearchAttempts=0, got status=%s attempts=%d", ep.EpisodeNumber, ep.Status, ep.SearchAttempts)
		}
	}
	if items[2].Status != database.WantedStatusDownloading {
		t.Fatalf("E03 should be downloading via PT, got %s", items[2].Status)
	}
}

func TestCloudSharePermanentErrorStillFallsBackToPT(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			940003: {
				Kind:          "movie",
				TMDBID:        940003,
				Title:         "失效链接回退测试",
				OriginalTitle: "Expired Share Fallback",
				Year:          2025,
				Status:        "Released",
				ReleaseDate:   "2025-03-01",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	const dlID = "qb-stall-rate-3"
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "115-stall", Name: "115主号", Type: "115", Enabled: true},
				{ID: dlID, Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			DefaultStorageID:     "115-stall",
			DefaultDownloaderID:  dlID,
			DefaultDeliveryOrder: []string{"cloud_share", "pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	src := &fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{
				ID:           "tmdbsrc-stall-3",
				Name:         "TMDB 索引源",
				PluginType:   "tmdbsrc",
				Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch, vfsplugin.CapSourcePayload, vfsplugin.CapSourceCloudShare, vfsplugin.CapSourceTMDBIndexed},
			},
		},
		search: func(_ context.Context, _ string, _ vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
			return &vfsplugin.SourceItemsResponse{
				Items: []vfsplugin.SourceItem{
					{
						ExternalID:     "tmdbsrc:940003:1",
						SourceKind:     "cloud_share",
						Provider:       "115",
						Category:       "movie",
						Title:          "Expired.Share.Fallback.2025.2160p.WEB-DL.H265.中字",
						DetailURL:      "https://tmdbsrc.example.com/s/940003",
						TMDBID:         940003,
						SizeBytes:      10 << 30,
						RequiresUnlock: true,
						UnlockCost:     1,
					},
				},
			}, nil
		},
		payload: func(_ context.Context, _ string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			return nil, fmt.Errorf("unlock failed: %w", ErrShareExpired)
		},
	}
	del := &fakeDeliveryBackend{provider: "115"}
	dl := newStallTestDownloaderCatalog(dlID)
	svc.SetSourceCatalog(src)
	svc.SetDeliveryBackend(del)
	svc.SetDownloaderCatalog(dl)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          940003,
		TargetStorageID: "115-stall",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"cloud_share", "pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	seed := 20
	free := 0.0
	hashPT := "940003" + strings.Repeat("d", 34)
	_, err = svc.IngestSourceItems(context.Background(), "pt-stall-3", []vfsplugin.SourceItem{
		{
			ExternalID:     "pt-940003",
			SourceKind:     "magnet",
			Provider:       "sitePT",
			Title:          "Expired.Share.Fallback.2025.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashPT,
			InfoHash:       hashPT,
			TMDBID:         940003,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if rep.DispatchedUnits != 1 || len(dl.submitCalls) != 1 || dl.submitCalls[0].InfoHash != hashPT {
		t.Fatalf("permanent cloud error (ErrShareExpired) must fall back to PT, rep=%+v submits=%+v", rep, dl.submitCalls)
	}
}

func TestPTStalledFallbackReleasesToCloudAndRespectsHR(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			940004: {
				Kind:          "movie",
				TMDBID:        940004,
				Title:         "死种回退电影",
				OriginalTitle: "Stalled Fallback Movie",
				Year:          2025,
				Status:        "Released",
				ReleaseDate:   "2025-04-01",
			},
			940005: {
				Kind:          "movie",
				TMDBID:        940005,
				Title:         "HR死种保留电影",
				OriginalTitle: "HR Stalled Movie",
				Year:          2025,
				Status:        "Released",
				ReleaseDate:   "2025-04-02",
			},
			940006: {
				Kind:          "movie",
				TMDBID:        940006,
				Title:         "部分进度宽限电影",
				OriginalTitle: "Partial Progress Movie",
				Year:          2025,
				Status:        "Released",
				ReleaseDate:   "2025-04-03",
			},
		},
	}
	svc, store := newTestService(t, meta)
	baseNow := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.SetNowFunc(func() time.Time { return curNow })

	const dlID = "qb-stall-fallback"
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "115-stall", Name: "115主号", Type: "115", Enabled: true},
				{ID: dlID, Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:                      true,
			DefaultStorageID:             "115-stall",
			DefaultDownloaderID:          dlID,
			DefaultDeliveryOrder:         []string{"cloud_share", "pt_upload"},
			StalledMinutesBeforeReplace:  30,
			StalledMinutesBeforeFallback: 120,
			SeedGuard: gcfg.SubscriptionSeedGuard{
				RespectHR: true,
			},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	shareURL := "https://115cdn.com/s/sw3recover9404?password=efgh"
	del := &fakeDeliveryBackend{
		provider: "115",
		shareFilesByURL: map[string][]ShareFileEntry{
			shareURL: {
				{ID: "f-rec-1", Name: "Stalled.Fallback.Movie.2025.2160p.WEB-DL.H265.CHS.mkv", Path: "/Stalled.Fallback.Movie.2025.2160p.WEB-DL.H265.CHS.mkv", Size: 15 << 30},
			},
		},
	}
	dl := newStallTestDownloaderCatalog(dlID)
	svc.SetDeliveryBackend(del)
	svc.SetDownloaderCatalog(dl)

	seed := 10
	free := 0.0

	// --- Case 1: Non-H&R 0-progress dead PT torrent falls back at 120m and recovers via cloud_share ---
	sub1, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          940004,
		TargetStorageID: "115-stall",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"cloud_share", "pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription sub1: %v", err)
	}
	hashDead := "940004" + strings.Repeat("e", 34)
	_, err = svc.IngestSourceItems(context.Background(), "pt-stall-4", []vfsplugin.SourceItem{
		{
			ExternalID:     "pt-dead-940004",
			SourceKind:     "magnet",
			Provider:       "pter",
			Title:          "Stalled.Fallback.Movie.2025.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashDead,
			InfoHash:       hashDead,
			TMDBID:         940004,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems dead: %v", err)
	}
	if len(dl.submitCalls) != 1 {
		t.Fatalf("expected dead PT submitted, got %d", len(dl.submitCalls))
	}

	// T=0: starts stall timer.
	_, _ = svc.PollPTAttempts(context.Background())

	// T=35m: >=30m (replace threshold) but <120m (fallback threshold) -> stays active, no fallback.
	curNow = baseNow.Add(35 * time.Minute)
	rep35, err := svc.PollPTAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollPTAttempts 35m: %v", err)
	}
	if rep35.StalledFallback != 0 || len(dl.deletedHashes) != 0 {
		t.Fatalf("should not fallback before 120m, rep=%+v deleted=%v", rep35, dl.deletedHashes)
	}

	// T=125m: >=120m -> triggers stalled fallback: deletes torrent, blacklists attempt, releases wanted item.
	curNow = baseNow.Add(125 * time.Minute)
	rep125, err := svc.PollPTAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollPTAttempts 125m: %v", err)
	}
	if rep125.StalledFallback != 1 {
		t.Fatalf("expected 1 stalled fallback at 125m, got %+v", rep125)
	}
	if len(dl.deletedHashes) != 1 || dl.deletedHashes[0] != hashDead {
		t.Fatalf("expected non-H&R dead torrent to be deleted, got %v", dl.deletedHashes)
	}

	var att1 database.SubscriptionAttempt
	if err := store.DB.Where("info_hash = ?", hashDead).First(&att1).Error; err != nil {
		t.Fatalf("load att1: %v", err)
	}
	if att1.Status != database.AttemptStatusFailed || !att1.Blacklisted {
		t.Fatalf("expected att1 failed+blacklisted, got status=%s blacklisted=%v", att1.Status, att1.Blacklisted)
	}
	var w1 database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ?", sub1.ID).First(&w1).Error; err != nil {
		t.Fatalf("load w1: %v", err)
	}
	if w1.Status != database.WantedStatusWanted || w1.ActiveAttemptID != nil || w1.ActiveInfoHash != "" {
		t.Fatalf("expected w1 released to wanted cleanly, got status=%s att=%v hash=%q", w1.Status, w1.ActiveAttemptID, w1.ActiveInfoHash)
	}

	// Subsequent search sees a cloud_share and delivers without re-picking blacklisted hashDead.
	_, err = svc.IngestSourceItems(context.Background(), "pansou-stall-4", []vfsplugin.SourceItem{
		{
			ExternalID:  "cs-recover-940004",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "Stalled.Fallback.Movie.2025.2160p.WEB-DL.H265.中字",
			DownloadURL: shareURL,
			ReceiveCode: "efgh",
			TMDBID:      940004,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems recover share: %v", err)
	}
	repRec, err := svc.SearchAndDispatchSubscription(context.Background(), sub1.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription recover: %v", err)
	}
	if repRec.DispatchedUnits != 1 || len(del.transferReqs) != 1 || len(dl.submitCalls) != 1 {
		t.Fatalf("expected cloud_share recovery without re-submitting dead PT, rep=%+v transfers=%d ptSubmits=%d", repRec, len(del.transferReqs), len(dl.submitCalls))
	}

	// --- Case 2: H&R 0-progress dead PT torrent retains task in qB but still releases wanted item ---
	curNow = baseNow.Add(300 * time.Minute)
	sub2, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          940005,
		TargetStorageID: "115-stall",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription sub2: %v", err)
	}
	hashHR := "940005" + strings.Repeat("f", 34)
	hrTrue := true
	_, err = svc.IngestSourceItems(context.Background(), "pt-stall-5", []vfsplugin.SourceItem{
		{
			ExternalID:     "pt-hr-dead-940005",
			SourceKind:     "magnet",
			Provider:       "siteHR",
			Title:          "HR.Stalled.Movie.2025.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashHR,
			InfoHash:       hashHR,
			TMDBID:         940005,
			Seeders:        &seed,
			DownloadFactor: &free,
			HitAndRun:      &hrTrue,
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems HR: %v", err)
	}
	_, _ = svc.PollPTAttempts(context.Background())

	prevDeleted := len(dl.deletedHashes)
	curNow = curNow.Add(125 * time.Minute)
	repHR, err := svc.PollPTAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollPTAttempts HR: %v", err)
	}
	if repHR.StalledFallback != 1 {
		t.Fatalf("expected 1 stalled fallback for HR attempt, got %+v", repHR)
	}
	if len(dl.deletedHashes) != prevDeleted {
		t.Fatalf("H&R torrent must NOT be deleted on stalled fallback, deleted=%v", dl.deletedHashes)
	}
	var attHR database.SubscriptionAttempt
	if err := store.DB.Where("info_hash = ?", hashHR).First(&attHR).Error; err != nil {
		t.Fatalf("load attHR: %v", err)
	}
	if attHR.Status != database.AttemptStatusRetained || !attHR.Blacklisted {
		t.Fatalf("expected H&R attempt retained+blacklisted, got status=%s blacklisted=%v", attHR.Status, attHR.Blacklisted)
	}
	var w2 database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ?", sub2.ID).First(&w2).Error; err != nil {
		t.Fatalf("load w2: %v", err)
	}
	if w2.Status != database.WantedStatusWanted || w2.ActiveAttemptID != nil || w2.ActiveInfoHash != "" {
		t.Fatalf("expected H&R wanted item still released to wanted, got status=%s att=%v hash=%q", w2.Status, w2.ActiveAttemptID, w2.ActiveInfoHash)
	}

	// --- Case 3: Partial download progress uses 3x fallback grace window (360m) ---
	curNow = baseNow.Add(600 * time.Minute)
	_, _, err = svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          940006,
		TargetStorageID: "115-stall",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription sub3: %v", err)
	}
	hashPartial := "940006" + strings.Repeat("9", 34)
	_, err = svc.IngestSourceItems(context.Background(), "pt-stall-6", []vfsplugin.SourceItem{
		{
			ExternalID:     "pt-partial-940006",
			SourceKind:     "magnet",
			Provider:       "siteP",
			Title:          "Partial.Progress.Movie.2025.2160p.WEB-DL.H265.CHS-PT",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashPartial,
			InfoHash:       hashPartial,
			TMDBID:         940006,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems partial: %v", err)
	}
	dl.tasks[hashPartial].DownloadedBytes = 10 << 20
	dl.tasks[hashPartial].Progress = 0.25
	// First poll records LastDownloadedBytes=10MiB.
	_, _ = svc.PollPTAttempts(context.Background())
	// Second poll 1m later observes no growth -> starts StalledSince.
	curNow = curNow.Add(1 * time.Minute)
	_, _ = svc.PollPTAttempts(context.Background())

	// At +150m stalled (< 360m): must NOT fallback yet.
	curNow = curNow.Add(150 * time.Minute)
	repMid, err := svc.PollPTAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollPTAttempts partial 150m: %v", err)
	}
	if repMid.StalledFallback != 0 {
		t.Fatalf("partial progress PT should not fallback at 150m (<360m), got %+v", repMid)
	}

	// At +365m stalled (>= 360m): triggers fallback.
	curNow = curNow.Add(215 * time.Minute)
	repLate, err := svc.PollPTAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollPTAttempts partial 365m: %v", err)
	}
	if repLate.StalledFallback != 1 {
		t.Fatalf("partial progress PT should fallback at 365m (>=360m), got %+v", repLate)
	}
}
