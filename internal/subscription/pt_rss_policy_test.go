package subscription

import (
	"context"
	"encoding/base64"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type spyPTSourceCatalog struct {
	mu            sync.Mutex
	sources       []SourceInstanceDescriptor
	searchCalls   []vfsplugin.SourceSearchRequest
	feedCalls     []string
	detailCalls   []vfsplugin.SourceDetailRequest
	searchHandler func(req vfsplugin.SourceSearchRequest) *vfsplugin.SourceItemsResponse
	feedHandler   func(instanceID string, req vfsplugin.SourceFeedRequest) *vfsplugin.SourceItemsResponse
	detailHandler func(req vfsplugin.SourceDetailRequest) *vfsplugin.SourceItem
	payloadRaw    []byte
	payloadHash   string
}

func (s *spyPTSourceCatalog) ListActiveSources() []SourceInstanceDescriptor { return s.sources }
func (s *spyPTSourceCatalog) SearchSource(_ context.Context, _ string, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	s.mu.Lock()
	s.searchCalls = append(s.searchCalls, req)
	h := s.searchHandler
	s.mu.Unlock()
	if h != nil {
		return h(req), nil
	}
	return &vfsplugin.SourceItemsResponse{}, nil
}
func (s *spyPTSourceCatalog) FetchSourceFeed(_ context.Context, instanceID string, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	s.mu.Lock()
	s.feedCalls = append(s.feedCalls, instanceID)
	h := s.feedHandler
	s.mu.Unlock()
	if h != nil {
		return h(instanceID, req), nil
	}
	return &vfsplugin.SourceItemsResponse{}, nil
}
func (s *spyPTSourceCatalog) FetchSourcePayload(_ context.Context, _ string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	return &vfsplugin.SourcePayloadResponse{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(s.payloadRaw),
		InfoHash:   s.payloadHash,
	}, nil
}
func (s *spyPTSourceCatalog) GetSourceDetail(_ context.Context, _ string, req vfsplugin.SourceDetailRequest) (*vfsplugin.SourceItem, error) {
	s.mu.Lock()
	s.detailCalls = append(s.detailCalls, req)
	h := s.detailHandler
	s.mu.Unlock()
	if h != nil {
		return h(req), nil
	}
	return nil, nil
}

func TestPTIMDbSearchDedupAndZeroResultFallback(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890001: {
				TMDBID:        890001,
				Kind:          "movie",
				Title:         "深海迷航测试片",
				OriginalTitle: "Deep Sea Odyssey Test",
				ReleaseDate:   "2024-03-01",
				Year:          2024,
				IMDbID:        "tt8900001",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:             true,
			PTSearchMode:        "initial_then_rss",
			DefaultDownloaderID: "qb-main",
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	// Case 1: IMDb search returns 1 result -> must NOT repeat IMDb query for OriginalTitle.
	spy := &spyPTSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pt-hdsky", Name: "HDSky", PluginType: "pt"}},
		searchHandler: func(req vfsplugin.SourceSearchRequest) *vfsplugin.SourceItemsResponse {
			if req.IMDbID == "tt8900001" {
				return &vfsplugin.SourceItemsResponse{
					Items: []vfsplugin.SourceItem{
						{
							ExternalID:  "8901001",
							SourceKind:  "torrent",
							Provider:    "hdsky",
							Title:       "Deep.Sea.Odyssey.Test.2024.2160p.WEB-DL.H.265-GP",
							DownloadURL: "https://hdsky.me/download.php?id=8901001",
							IMDbID:      "tt8900001",
						},
					},
				}
			}
			return &vfsplugin.SourceItemsResponse{}
		},
	}
	svc.SetSourceCatalog(spy)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        890001,
		SelectionMode: "smart",
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, true); err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if len(spy.searchCalls) != 1 {
		t.Fatalf("expected exactly 1 deduplicated IMDb query, got %d: %+v", len(spy.searchCalls), spy.searchCalls)
	}
	if spy.searchCalls[0].IMDbID != "tt8900001" {
		t.Fatalf("expected IMDbID tt8900001, got %+v", spy.searchCalls[0])
	}

	// Case 2: IMDb query returns 0 items -> falls back to title-only query (IMDbID cleared) and stops once found.
	spy.searchCalls = nil
	spy.searchHandler = func(req vfsplugin.SourceSearchRequest) *vfsplugin.SourceItemsResponse {
		if req.IMDbID != "" {
			return &vfsplugin.SourceItemsResponse{} // 0 items on IMDb query
		}
		if req.Query == "深海迷航测试片" {
			return &vfsplugin.SourceItemsResponse{
				Items: []vfsplugin.SourceItem{
					{
						ExternalID:  "8901002",
						SourceKind:  "torrent",
						Provider:    "hdsky",
						Title:       "Deep.Sea.Odyssey.Test.2024.1080p.WEB-DL-GP",
						DownloadURL: "https://hdsky.me/download.php?id=8901002",
					},
				},
			}
		}
		return &vfsplugin.SourceItemsResponse{}
	}
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, true); err != nil {
		t.Fatalf("SearchAndDispatchSubscription fallback: %v", err)
	}
	if len(spy.searchCalls) != 2 {
		t.Fatalf("expected 1 IMDb query + 1 fallback title query = 2 calls, got %d: %+v", len(spy.searchCalls), spy.searchCalls)
	}
	if spy.searchCalls[0].IMDbID != "tt8900001" || spy.searchCalls[1].IMDbID != "" || spy.searchCalls[1].Query != "深海迷航测试片" {
		t.Fatalf("unexpected fallback call sequence: %+v", spy.searchCalls)
	}
}

func TestPTInitialSearchThenRSSAnd24hFallback(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890002: {
				TMDBID:      890002,
				Kind:        "movie",
				Title:       "星际穿越测试片",
				ReleaseDate: "2014-11-07",
				Year:        2014,
				IMDbID:      "tt8900002",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			PTSearchMode:         "initial_then_rss",
			PTFallback24hEnabled: false,
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }
	curNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return curNow })

	spy := &spyPTSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pt-hdsky", Name: "HDSky", PluginType: "pt"}},
	}
	svc.SetSourceCatalog(spy)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        890002,
		SelectionMode: "smart",
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// 1st automatic tick: SearchAttempts == 0 -> runs initial search once.
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, false); err != nil {
		t.Fatalf("tick #1: %v", err)
	}
	if len(spy.searchCalls) == 0 {
		t.Fatalf("expected initial active PT search on first subscription tick")
	}

	// 2nd automatic tick (even 25h later) with PTFallback24hEnabled=false -> zero PT site searches.
	spy.searchCalls = nil
	curNow = curNow.Add(25 * time.Hour)
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, false); err != nil {
		t.Fatalf("tick #2: %v", err)
	}
	if len(spy.searchCalls) != 0 {
		t.Fatalf("expected 0 automatic PT searches after initial search when 24h fallback disabled, got %d", len(spy.searchCalls))
	}

	// Manual force=true search MUST still query PT site.
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, true); err != nil {
		t.Fatalf("manual force search: %v", err)
	}
	if len(spy.searchCalls) == 0 {
		t.Fatalf("expected manual force=true search to query PT site")
	}

	// Enable 24h fallback: 2h later should NOT search, 24h later MUST trigger 1 fallback search.
	cfg.Subscription.PTFallback24hEnabled = true
	spy.searchCalls = nil

	curNow = curNow.Add(2 * time.Hour)
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, false); err != nil {
		t.Fatalf("tick #3 (2h): %v", err)
	}
	if len(spy.searchCalls) != 0 {
		t.Fatalf("expected 0 PT searches after only 2h with 24h fallback enabled, got %d", len(spy.searchCalls))
	}

	curNow = curNow.Add(22 * time.Hour) // total 24h elapsed since manual search set next_search_at = +24h
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, false); err != nil {
		t.Fatalf("tick #4 (24h): %v", err)
	}
	if len(spy.searchCalls) == 0 {
		t.Fatalf("expected 24h fallback to trigger PT search once 24h elapsed")
	}
}

func TestPTRSSDetailHydrationAndUpsertPreservation(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890003: {
				TMDBID:        890003,
				Kind:          "movie",
				Title:         "冰封前线测试片",
				OriginalTitle: "Frozen Frontier Test",
				ReleaseDate:   "2024-03-01",
				Year:          2024,
				IMDbID:        "tt8900003",
			},
		},
	}
	svc, store := newTestService(t, meta)
	verifyOn := true
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: "qb-rss-test", Name: "qB RSS", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			PTSearchMode:         "initial_then_rss",
			PTVerifyRSSMetadata:  &verifyOn,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  "qb-rss-test",
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: "qb-rss-test", Name: "qB RSS", PluginType: "qbittorrent"}}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})

	infoSingle := "d6:lengthi21474836480e4:name35:Dune.Part.Two.2024.2160p.WEB-DL.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoSingle + "e")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawTorrent)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}

	free := 0.0
	hrTrue := true
	hrFalse := false
	seed25 := 25

	spy := &spyPTSourceCatalog{
		sources:     []SourceInstanceDescriptor{{ID: "pt-hdsky", Name: "HDSky", PluginType: "pt"}},
		payloadRaw:  rawTorrent,
		payloadHash: tMeta.InfoHash,
		detailHandler: func(req vfsplugin.SourceDetailRequest) *vfsplugin.SourceItem {
			if req.ExternalID == "hr-bad" {
				return &vfsplugin.SourceItem{
					ExternalID:     "hr-bad",
					DownloadFactor: &free,
					HitAndRun:      &hrTrue,
					Seeders:        &seed25,
				}
			}
			return &vfsplugin.SourceItem{
				ExternalID:     "free-good",
				DownloadFactor: &free,
				HitAndRun:      &hrFalse,
				Seeders:        &seed25,
			}
		},
	}
	svc.SetSourceCatalog(spy)

	// Create a rule set requiring FreeOnly + ExcludeHR + MinSeeders=5.
	rs, err := svc.SaveRuleSet(RuleSetView{
		Name: "仅免费无H&R",
		Spec: matcher.RuleSetSpec{
			Resolutions:   []string{"2160p"},
			SourceTiers:   []string{"web-dl"},
			FreeOnly:      true,
			ExcludeHR:     true,
			MinSeeders:    5,
			DeliveryOrder: []string{"pt_upload"},
		},
	})
	if err != nil {
		t.Fatalf("SaveRuleSet: %v", err)
	}

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        890003,
		SelectionMode: "rule",
		RuleSetID:     &rs.ID,
		DeliveryOrder: []string{"pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// Passive RSS ingest of 2 items without DownloadFactor / HitAndRun / Seeders:
	// 1) hr-bad -> hydrated as Free + H&R=true -> rejected by ExcludeHR
	// 2) free-good -> hydrated as Free + H&R=false + Seeders=25 -> accepted & dispatched
	ing, err := svc.IngestSourceItems(context.Background(), "pt-hdsky", []vfsplugin.SourceItem{
		{
			ExternalID:  "hr-bad",
			SourceKind:  "torrent",
			Provider:    "hdsky",
			Title:       "Frozen.Frontier.Test.2024.2160p.WEB-DL.DDP5.1.H.265-HRGRP",
			Subtitle:    "冰封前线测试片 中字",
			DetailURL:   "https://hdsky.me/details.php?id=hr-bad",
			DownloadURL: "https://hdsky.me/download.php?id=hr-bad",
			IMDbID:      "tt8900003",
		},
		{
			ExternalID:  "free-good",
			SourceKind:  "torrent",
			Provider:    "hdsky",
			Title:       "Frozen.Frontier.Test.2024.2160p.WEB-DL.DDP5.1.H.265-GOOD",
			Subtitle:    "冰封前线测试片 中字",
			DetailURL:   "https://hdsky.me/details.php?id=free-good",
			DownloadURL: "https://hdsky.me/download.php?id=free-good",
			IMDbID:      "tt8900003",
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}
	if len(spy.detailCalls) != 2 {
		t.Fatalf("expected 2 detail hydration calls for matched RSS candidates, got %d", len(spy.detailCalls))
	}
	if ing.Dispatched != 1 || len(dl.submitCalls) != 1 {
		t.Fatalf("expected 1 dispatched free non-HR candidate, got dispatched=%d submits=%d (sub=%d)", ing.Dispatched, len(dl.submitCalls), sub.ID)
	}

	// Re-ingest the same free-good RSS item with nil DownloadFactor/HitAndRun/Seeders
	// and verify UpsertCandidate preserves previously hydrated metadata in DB.
	_, err = svc.IngestSourceItems(context.Background(), "pt-hdsky", []vfsplugin.SourceItem{
		{
			ExternalID:  "free-good",
			SourceKind:  "torrent",
			Provider:    "hdsky",
			Title:       "Frozen.Frontier.Test.2024.2160p.WEB-DL.DDP5.1.H.265-GOOD",
			Subtitle:    "冰封前线测试片 中字",
			DetailURL:   "https://hdsky.me/details.php?id=free-good",
			DownloadURL: "https://hdsky.me/download.php?id=free-good",
			IMDbID:      "tt8900003",
		},
	}, false)
	if err != nil {
		t.Fatalf("re-ingest RSS item: %v", err)
	}
	var saved database.ResourceCandidate
	if err := store.DB.Where("external_id = ?", "free-good").First(&saved).Error; err != nil {
		t.Fatalf("load saved candidate: %v", err)
	}
	if saved.DownloadFactor == nil || *saved.DownloadFactor != 0.0 || saved.HitAndRun == nil || *saved.HitAndRun || saved.Seeders == nil || *saved.Seeders != 25 {
		t.Fatalf("expected UpsertCandidate to preserve hydrated Free/HR/Seeders, got factor=%v hr=%v seeders=%v",
			saved.DownloadFactor, saved.HitAndRun, saved.Seeders)
	}
}

func TestAnimePublicBTSourceNotBlockedByPTRSSOnlyMode(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890004: {
				TMDBID:        890004,
				Kind:          "tv",
				Title:         "葬送的芙莉莲",
				OriginalTitle: "Sousou no Frieren",
				ReleaseDate:   "2024-01-01",
				Year:          2024,
				IMDbID:        "tt8900004",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{SeasonNumber: 1, EpisodeCount: 1, AirDate: "2024-01-01"},
				},
			},
		},
	}
	svc, _ := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:             true,
			PTSearchMode:        "rss_only",
			DefaultDownloaderID: "qb-main",
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	spy := &spyPTSourceCatalog{
		sources: []SourceInstanceDescriptor{{
			ID:           "anime-mikan",
			Name:         "蜜柑计划",
			PluginType:   "anime",
			Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch, vfsplugin.CapSourceFeed, vfsplugin.CapSourceTorrent, vfsplugin.CapSourcePayload},
		}},
	}
	svc.SetSourceCatalog(spy)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "tv",
		TMDBID:        890004,
		SelectionMode: "smart",
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	if _, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, false); err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if len(spy.searchCalls) == 0 {
		t.Fatalf("expected anime public BT source to be queried even when pt_search_mode=rss_only")
	}
	if spy.searchCalls[0].Query == "" {
		t.Fatalf("expected title keyword query for anime source, got %+v", spy.searchCalls[0])
	}
}

func TestPassiveRSSRespectsSubscriptionSourceBindings(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890005: {
				TMDBID:        890005,
				Kind:          "movie",
				Title:         "指定源测试电影",
				OriginalTitle: "Bound Source Test Movie",
				ReleaseDate:   "2024-05-01",
				Year:          2024,
				IMDbID:        "tt8900005",
			},
		},
	}
	svc, store := newTestService(t, meta)
	verifyOff := false
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: "qb-rss-test", Name: "qB RSS", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			PTSearchMode:         "rss_only",
			PTVerifyRSSMetadata:  &verifyOff,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  "qb-rss-test",
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: "qb-rss-test", Name: "qB RSS", PluginType: "qbittorrent"}}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})

	infoSingle := "d6:lengthi21474836480e4:name35:Dune.Part.Two.2024.2160p.WEB-DL.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoSingle + "e")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawTorrent)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	spy := &spyPTSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{ID: "pt-allowed", Name: "AllowedPT", PluginType: "pt"},
			{ID: "pt-blocked", Name: "BlockedPT", PluginType: "pt"},
		},
		payloadRaw:  rawTorrent,
		payloadHash: tMeta.InfoHash,
	}
	svc.SetSourceCatalog(spy)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        890005,
		SelectionMode: "smart",
		SourceIDs:     []string{"pt-allowed"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	free := 0.0
	hrFalse := false
	seed20 := 20

	// 1. Passive RSS from unbound pt-blocked must NOT dispatch.
	sumBlocked, err := svc.IngestSourceItems(context.Background(), "pt-blocked", []vfsplugin.SourceItem{
		{
			ExternalID:     "blocked-1",
			SourceKind:     "torrent",
			Provider:       "blockedpt",
			Title:          "Bound.Source.Test.Movie.2024.1080p.WEB-DL.H.265-BLK",
			Subtitle:       "指定源测试电影 中字",
			DownloadURL:    "https://blocked.example/download.php?id=1",
			IMDbID:         "tt8900005",
			SizeBytes:      8 * 1024 * 1024 * 1024,
			DownloadFactor: &free,
			HitAndRun:      &hrFalse,
			Seeders:        &seed20,
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems(pt-blocked): %v", err)
	}
	if sumBlocked.Dispatched != 0 {
		t.Fatalf("expected 0 dispatches from unbound pt-blocked, got %d", sumBlocked.Dispatched)
	}

	// 2. Passive RSS from bound pt-allowed MUST dispatch.
	sumAllowed, err := svc.IngestSourceItems(context.Background(), "pt-allowed", []vfsplugin.SourceItem{
		{
			ExternalID:     "allowed-1",
			SourceKind:     "torrent",
			Provider:       "allowedpt",
			Title:          "Bound.Source.Test.Movie.2024.1080p.WEB-DL.H.265-ALW",
			Subtitle:       "指定源测试电影 中字",
			DownloadURL:    "https://allowed.example/download.php?id=2",
			IMDbID:         "tt8900005",
			SizeBytes:      8 * 1024 * 1024 * 1024,
			DownloadFactor: &free,
			HitAndRun:      &hrFalse,
			Seeders:        &seed20,
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems(pt-allowed): %v", err)
	}
	if sumAllowed.Dispatched != 1 {
		t.Fatalf("expected 1 dispatch from bound pt-allowed, got %d", sumAllowed.Dispatched)
	}

	// 3. Upgrade evaluation in passive RSS must also reject unbound pt-blocked.
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ?", sub.ID).
		Updates(map[string]any{
			"status":               database.WantedStatusFulfilled,
			"current_quality_json": `{"version":1,"resolution":"1080p","source_tier":"webdl","title":"Bound.Source.Test.Movie.2024.1080p.WEB-DL.H.265-ALW"}`,
		}).Error; err != nil {
		t.Fatalf("mark fulfilled: %v", err)
	}
	if err := store.DB.Model(&database.Subscription{}).
		Where("id = ?", sub.ID).
		Updates(map[string]any{
			"status":          database.SubscriptionStatusCompleted,
			"upgrade_enabled": true,
		}).Error; err != nil {
		t.Fatalf("enable upgrade: %v", err)
	}
	sumUpBlocked, err := svc.IngestSourceItems(context.Background(), "pt-blocked", []vfsplugin.SourceItem{
		{
			ExternalID:     "blocked-up-2160p",
			SourceKind:     "torrent",
			Provider:       "blockedpt",
			Title:          "Bound.Source.Test.Movie.2024.2160p.BluRay.REMUX.HEVC-BLK",
			Subtitle:       "指定源测试电影 中字",
			DownloadURL:    "https://blocked.example/download.php?id=3",
			IMDbID:         "tt8900005",
			SizeBytes:      45 * 1024 * 1024 * 1024,
			DownloadFactor: &free,
			HitAndRun:      &hrFalse,
			Seeders:        &seed20,
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems upgrade(pt-blocked): %v", err)
	}
	if sumUpBlocked.Dispatched != 0 {
		t.Fatalf("expected 0 upgrade dispatches from unbound pt-blocked, got %d", sumUpBlocked.Dispatched)
	}
}

func TestCandidatePoolLookupBeyondRecent250Limit(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890006: {
				TMDBID:        890006,
				Kind:          "movie",
				Title:         "突破候选上限测试片",
				OriginalTitle: "Beyond Pool Limit Test",
				ReleaseDate:   "2024-06-01",
				Year:          2024,
				IMDbID:        "tt8900006",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	verifyOff := false
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: "qb-rss-test", Name: "qB RSS", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			PTSearchMode:         "rss_only",
			PTVerifyRSSMetadata:  &verifyOff,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  "qb-rss-test",
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: "qb-rss-test", Name: "qB RSS", PluginType: "qbittorrent"}}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})

	infoSingle := "d6:lengthi21474836480e4:name35:Dune.Part.Two.2024.2160p.WEB-DL.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoSingle + "e")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawTorrent)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	svc.SetSourceCatalog(&spyPTSourceCatalog{
		sources:     []SourceInstanceDescriptor{{ID: "pt-hdsky", Name: "HDSky", PluginType: "pt"}},
		payloadRaw:  rawTorrent,
		payloadHash: tMeta.InfoHash,
	})

	baseNow := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.SetNowFunc(func() time.Time { return curNow })

	// Insert the target candidate BEFORE 320 newer unrelated RSS entries (no TMDB/IMDb ID on candidate, dot-separated title).
	free := 0.0
	hrFalse := false
	seed15 := 15
	if _, err := svc.IngestSourceItems(context.Background(), "pt-hdsky", []vfsplugin.SourceItem{
		{
			ExternalID:     "old-target-1",
			SourceKind:     "torrent",
			Provider:       "hdsky",
			Title:          "Beyond.Pool.Limit.Test.2024.1080p.WEB-DL.H.265-OLD",
			Subtitle:       "突破候选上限测试片 中字",
			DownloadURL:    "https://hdsky.me/download.php?id=99001",
			SizeBytes:      9 * 1024 * 1024 * 1024,
			DownloadFactor: &free,
			HitAndRun:      &hrFalse,
			Seeders:        &seed15,
		},
	}, false); err != nil {
		t.Fatalf("IngestSourceItems(target): %v", err)
	}

	noise := make([]vfsplugin.SourceItem, 0, 320)
	curNow = baseNow.Add(1 * time.Hour)
	for i := 0; i < 320; i++ {
		noise = append(noise, vfsplugin.SourceItem{
			ExternalID:  fmt.Sprintf("noise-%d", i),
			SourceKind:  "torrent",
			Provider:    "hdsky",
			Title:       fmt.Sprintf("Unrelated.Daily.Release.%03d.2026.1080p.WEB-DL-NOISE", i),
			DownloadURL: fmt.Sprintf("https://hdsky.me/download.php?id=%d", 100000+i),
		})
	}
	if _, err := svc.IngestSourceItems(context.Background(), "pt-hdsky", noise, false); err != nil {
		t.Fatalf("IngestSourceItems(noise): %v", err)
	}

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        890006,
		SelectionMode: "smart",
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	rep, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, false)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if rep.DispatchedUnits != 1 {
		t.Fatalf("expected candidate buried beyond top-250 to be matched and dispatched, got %+v", rep)
	}
}

func clearSubscriptionsForFeedTest(t *testing.T, store *database.Store) {
	t.Helper()
	clear := func() {
		_ = store.DB.Where("1 = 1").Delete(&database.SubscriptionWantedItem{}).Error
		_ = store.DB.Where("1 = 1").Delete(&database.Subscription{}).Error
	}
	clear()
	t.Cleanup(clear)
}

func TestDemandDrivenFeedPollingSkipsUnreferencedSources(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890101: {TMDBID: 890101, Kind: "movie", Title: "站点需求测试A", ReleaseDate: "2026-12-01", Year: 2026},
			890102: {TMDBID: 890102, Kind: "movie", Title: "站点需求测试B", ReleaseDate: "2026-12-01", Year: 2026},
			890103: {TMDBID: 890103, Kind: "movie", Title: "站点需求测试D", ReleaseDate: "2026-12-01", Year: 2026},
		},
	}
	svc, store := newTestService(t, meta)
	clearSubscriptionsForFeedTest(t, store)
	svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 11, 21, 0, 0, 0, time.UTC) })

	spy := &spyPTSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{ID: "pt-a", Name: "Site A", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed, vfsplugin.CapSourceSearch}},
			{ID: "pt-b", Name: "Site B", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed, vfsplugin.CapSourceSearch}},
			{ID: "pt-c", Name: "Site C", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed, vfsplugin.CapSourceSearch}},
			{ID: "pt-d", Name: "Site D", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed, vfsplugin.CapSourceSearch}},
		},
	}
	svc.SetSourceCatalog(spy)

	// 1. No subscriptions yet -> all 4 sources sleep.
	sum, err := svc.PollAllSourceFeeds(context.Background())
	if err != nil {
		t.Fatalf("PollAllSourceFeeds(empty): %v", err)
	}
	if len(spy.feedCalls) != 0 || sum.SkippedSources != 4 || sum.PolledSources != 0 {
		t.Fatalf("expected 0 polled / 4 skipped when no subscriptions exist, got calls=%v sum=%+v", spy.feedCalls, sum)
	}

	// Manual ForceAll should still poll all 4 sources.
	sumForce, err := svc.PollAllSourceFeedsWithOptions(context.Background(), FeedPollOptions{ForceAll: true})
	if err != nil {
		t.Fatalf("PollAllSourceFeedsWithOptions(ForceAll): %v", err)
	}
	if len(spy.feedCalls) != 4 || sumForce.PolledSources != 4 || sumForce.SkippedSources != 0 {
		t.Fatalf("expected ForceAll to poll all 4 sources, got calls=%v sum=%+v", spy.feedCalls, sumForce)
	}
	spy.feedCalls = nil

	// 2. Sub1 binds A+B, Sub2 binds B+C -> only A, B, C should poll; D must sleep as unreferenced.
	if _, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:      "movie",
		TMDBID:    890101,
		SourceIDs: []string{"pt-a", "pt-b"},
	}); err != nil {
		t.Fatalf("create sub1: %v", err)
	}
	if _, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:      "movie",
		TMDBID:    890102,
		SourceIDs: []string{"pt-b", "pt-c"},
	}); err != nil {
		t.Fatalf("create sub2: %v", err)
	}

	sum, err = svc.PollAllSourceFeeds(context.Background())
	if err != nil {
		t.Fatalf("PollAllSourceFeeds(ABC): %v", err)
	}
	if sum.PolledSources != 3 || sum.SkippedSources != 1 || len(spy.feedCalls) != 3 {
		t.Fatalf("expected 3 polled (A,B,C) and 1 skipped (D), got calls=%v sum=%+v", spy.feedCalls, sum)
	}
	for _, called := range spy.feedCalls {
		if called == "pt-d" {
			t.Fatalf("pt-d must not be polled when unreferenced, calls=%v", spy.feedCalls)
		}
	}

	// Verify demand reason for pt-d.
	demands := svc.EvaluateSourceFeedDemand()
	demandMap := map[string]SourceFeedDemand{}
	for _, d := range demands {
		demandMap[d.SourceID] = d
	}
	if demandMap["pt-d"].ShouldPoll || demandMap["pt-d"].Reason != "unreferenced" {
		t.Fatalf("expected pt-d unreferenced sleep, got %+v", demandMap["pt-d"])
	}

	// 3. Sub3 binds D, then paused -> D must remain sleeping until resumed.
	sub3, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:      "movie",
		TMDBID:    890103,
		SourceIDs: []string{"pt-d"},
	})
	if err != nil {
		t.Fatalf("create sub3: %v", err)
	}
	if _, err := svc.SetSubscriptionPaused(sub3.ID, true); err != nil {
		t.Fatalf("pause sub3: %v", err)
	}
	spy.feedCalls = nil
	if _, err := svc.PollAllSourceFeeds(context.Background()); err != nil {
		t.Fatalf("PollAllSourceFeeds(paused D): %v", err)
	}
	if len(spy.feedCalls) != 3 {
		t.Fatalf("expected paused sub3 not to wake pt-d, calls=%v", spy.feedCalls)
	}

	// 4. Resume Sub3 -> D wakes up immediately.
	if _, err := svc.SetSubscriptionPaused(sub3.ID, false); err != nil {
		t.Fatalf("resume sub3: %v", err)
	}
	spy.feedCalls = nil
	if _, err := svc.PollAllSourceFeeds(context.Background()); err != nil {
		t.Fatalf("PollAllSourceFeeds(resumed D): %v", err)
	}
	if len(spy.feedCalls) != 4 {
		t.Fatalf("expected resumed sub3 to wake pt-d (4 polled), calls=%v", spy.feedCalls)
	}
}

func TestIdleSleepForCaughtUpWeeklyShowAndAutoWake(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890201: {
				TMDBID: 890201,
				Kind:   "tv",
				Title:  "周更剧休眠测试",
				Status: "Returning Series",
				Year:   2026,
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						AirDate:      "2026-12-11",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2026-12-11"},
							{Number: 2, AirDate: "2026-12-18"},
						},
					},
				},
			},
		},
	}
	svc, store := newTestService(t, meta)
	clearSubscriptionsForFeedTest(t, store)
	curNow := time.Date(2026, 12, 11, 21, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return curNow })

	spy := &spyPTSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{ID: "pt-a", Name: "Site A", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed}},
		},
	}
	svc.SetSourceCatalog(spy)

	followFuture := true
	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:         "tv",
		TMDBID:       890201,
		Seasons:      []int{1},
		FollowFuture: &followFuture,
		SourceIDs:    []string{"pt-a"},
	})
	if err != nil {
		t.Fatalf("create weekly sub: %v", err)
	}

	// Step 1: E01 is wanted today -> must poll.
	if d := svc.EvaluateSourceFeedDemand(); len(d) != 1 || !d[0].ShouldPoll {
		t.Fatalf("expected active poll while E01 is wanted, got %+v", d)
	}

	// Step 2: E01 is grabbed/downloading -> MUST stay awake (in case torrent stalls/fails).
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ? AND season_number = 1 AND episode_number = 1", sub.ID).
		Update("status", database.WantedStatusDownloading).Error; err != nil {
		t.Fatalf("mark E01 downloading: %v", err)
	}
	if d := svc.EvaluateSourceFeedDemand(); len(d) != 1 || !d[0].ShouldPoll {
		t.Fatalf("expected active poll while E01 is still downloading, got %+v", d)
	}

	// Step 3: E01 finishes & becomes fulfilled -> E02 is 2026-12-18 (> 2026-12-12) -> must SLEEP until 2026-12-17.
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ? AND season_number = 1 AND episode_number = 1", sub.ID).
		Update("status", database.WantedStatusFulfilled).Error; err != nil {
		t.Fatalf("mark E01 fulfilled: %v", err)
	}
	d := svc.EvaluateSourceFeedDemand()
	if len(d) != 1 || d[0].ShouldPoll || d[0].Reason != "all_subscriptions_sleeping" || d[0].NextWakeDate != "2026-12-17" {
		t.Fatalf("expected sleep with next_wake_date=2026-12-17, got %+v", d)
	}
	spy.feedCalls = nil
	if sum, err := svc.PollAllSourceFeeds(context.Background()); err != nil || len(spy.feedCalls) != 0 || sum.SkippedSources != 1 {
		t.Fatalf("expected PollAllSourceFeeds to skip sleeping pt-a, calls=%v sum=%+v err=%v", spy.feedCalls, sum, err)
	}

	// Step 4: On 2026-12-16, still sleeping.
	curNow = time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)
	if d := svc.EvaluateSourceFeedDemand(); len(d) != 1 || d[0].ShouldPoll {
		t.Fatalf("expected still sleeping on 2026-12-16, got %+v", d)
	}

	// Step 5: On 2026-12-17 (1-day pre-air lookahead before 2026-12-18), automatically wakes up!
	curNow = time.Date(2026, 12, 17, 0, 5, 0, 0, time.UTC)
	if d := svc.EvaluateSourceFeedDemand(); len(d) != 1 || !d[0].ShouldPoll {
		t.Fatalf("expected automatic wake on 2026-12-17, got %+v", d)
	}
	spy.feedCalls = nil
	if sum, err := svc.PollAllSourceFeeds(context.Background()); err != nil || len(spy.feedCalls) != 1 || sum.PolledSources != 1 {
		t.Fatalf("expected PollAllSourceFeeds to wake and poll pt-a on 2026-12-17, calls=%v sum=%+v err=%v", spy.feedCalls, sum, err)
	}
}

func TestDailyShowStaysAwakeAndUpgradeCutoffControlsSleep(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890301: {
				TMDBID: 890301,
				Kind:   "tv",
				Title:  "日更剧安全缓冲测试",
				Status: "Returning Series",
				Year:   2026,
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						AirDate:      "2026-12-11",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, AirDate: "2026-12-11"},
							{Number: 2, AirDate: "2026-12-12"},
						},
					},
				},
			},
			890302: {
				TMDBID:      890302,
				Kind:        "movie",
				Title:       "洗版截止休眠测试片",
				ReleaseDate: "2026-01-01",
				Year:        2026,
			},
		},
	}
	svc, store := newTestService(t, meta)
	clearSubscriptionsForFeedTest(t, store)
	svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 11, 21, 30, 0, 0, time.UTC) })

	spy := &spyPTSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{ID: "pt-daily", Name: "Daily Site", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed}},
			{ID: "pt-up", Name: "Upgrade Site", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed}},
		},
	}
	svc.SetSourceCatalog(spy)

	// Daily show: E01 fulfilled today (2026-12-11), E02 airs tomorrow (2026-12-12).
	// Must stay awake due to 1-day pre-air safety lookahead.
	dailySub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:      "tv",
		TMDBID:    890301,
		Seasons:   []int{1},
		SourceIDs: []string{"pt-daily"},
	})
	if err != nil {
		t.Fatalf("create daily sub: %v", err)
	}
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ? AND season_number = 1 AND episode_number = 1", dailySub.ID).
		Update("status", database.WantedStatusFulfilled).Error; err != nil {
		t.Fatalf("mark daily E01 fulfilled: %v", err)
	}

	// Completed movie with upgrade_enabled=true and Smart target 2160p + web-dl.
	upSub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:           "movie",
		TMDBID:         890302,
		SelectionMode:  "smart",
		UpgradeEnabled: true,
		SourceIDs:      []string{"pt-up"},
		SmartPolicy: &matcher.SmartPolicy{
			TargetResolution: "2160p",
			TargetSource:     "web-dl",
			AllowUpgrade:     true,
		},
	})
	if err != nil {
		t.Fatalf("create upgrade sub: %v", err)
	}
	// Mark movie fulfilled at 1080p web-dl (below target 2160p) -> must stay awake for upgrades.
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ?", upSub.ID).
		Updates(map[string]any{
			"status":               database.WantedStatusFulfilled,
			"current_quality_json": `{"v":1,"resolution":"1080p","source_tier":"web-dl"}`,
		}).Error; err != nil {
		t.Fatalf("mark upgrade movie fulfilled 1080p: %v", err)
	}
	if err := store.DB.Model(&database.Subscription{}).
		Where("id = ?", upSub.ID).
		Update("status", database.SubscriptionStatusCompleted).Error; err != nil {
		t.Fatalf("mark upgrade sub completed: %v", err)
	}

	demandByID := func() map[string]SourceFeedDemand {
		m := map[string]SourceFeedDemand{}
		for _, d := range svc.EvaluateSourceFeedDemand() {
			m[d.SourceID] = d
		}
		return m
	}

	m := demandByID()
	if !m["pt-daily"].ShouldPoll {
		t.Fatalf("expected pt-daily to stay awake for tomorrow's episode (1-day buffer), got %+v", m["pt-daily"])
	}
	if !m["pt-up"].ShouldPoll {
		t.Fatalf("expected pt-up to stay awake while upgrade target 2160p not met, got %+v", m["pt-up"])
	}

	// Once upgraded to 2160p web-dl (target met) -> pt-up sleeps!
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ?", upSub.ID).
		Update("current_quality_json", `{"v":1,"resolution":"2160p","source_tier":"web-dl"}`).Error; err != nil {
		t.Fatalf("mark upgrade movie fulfilled 2160p: %v", err)
	}
	m = demandByID()
	if m["pt-up"].ShouldPoll || m["pt-up"].Reason != "all_subscriptions_sleeping" {
		t.Fatalf("expected pt-up to sleep once target quality is met, got %+v", m["pt-up"])
	}
}

func TestCrossSourceParallelSearchAndFeedPoll(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			890401: {
				TMDBID:        890401,
				Kind:          "movie",
				Title:         "并行多源测试片",
				OriginalTitle: "Parallel Multi Source Test",
				ReleaseDate:   "2026-10-01",
				Year:          2026,
				IMDbID:        "tt8900401",
			},
		},
	}
	svc, store := newTestService(t, meta)
	clearSubscriptionsForFeedTest(t, store)
	verifyOff := false
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: "qb-par", Name: "qB Parallel", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			PTSearchMode:         "always_active",
			PTVerifyRSSMetadata:  &verifyOff,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  "qb-par",
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }
	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: "qb-par", Name: "qB Parallel", PluginType: "qbittorrent"}}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})
	svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC) })

	infoSingle := "d6:lengthi21474836480e4:name40:Parallel.Multi.Source.Test.2026.2160.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoSingle + "e")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawTorrent)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}

	// Register 7 PT sources (> defaultSourceQueryConcurrency=5) to test bounded parallelism.
	sources := make([]SourceInstanceDescriptor, 0, 7)
	for i := 1; i <= 7; i++ {
		sources = append(sources, SourceInstanceDescriptor{
			ID:           fmt.Sprintf("pt-p%d", i),
			Name:         fmt.Sprintf("PT %d", i),
			PluginType:   "pt",
			Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceFeed, vfsplugin.CapSourceSearch},
		})
	}

	var curSearchInFlight, maxSearchInFlight int32
	var curFeedInFlight, maxFeedInFlight int32
	trackPeak := func(cur, peak *int32) func() {
		n := atomic.AddInt32(cur, 1)
		for {
			prev := atomic.LoadInt32(peak)
			if n <= prev || atomic.CompareAndSwapInt32(peak, prev, n) {
				break
			}
		}
		return func() { atomic.AddInt32(cur, -1) }
	}

	free := 0.0
	hrFalse := false
	seed25 := 25
	spy := &spyPTSourceCatalog{
		sources:     sources,
		payloadRaw:  rawTorrent,
		payloadHash: tMeta.InfoHash,
		searchHandler: func(_ vfsplugin.SourceSearchRequest) *vfsplugin.SourceItemsResponse {
			done := trackPeak(&curSearchInFlight, &maxSearchInFlight)
			defer done()
			time.Sleep(50 * time.Millisecond)
			return &vfsplugin.SourceItemsResponse{}
		},
		feedHandler: func(instanceID string, _ vfsplugin.SourceFeedRequest) *vfsplugin.SourceItemsResponse {
			done := trackPeak(&curFeedInFlight, &maxFeedInFlight)
			defer done()
			time.Sleep(50 * time.Millisecond)
			// Site 1 returns 1080p, Site 2 returns 2160p in the same tick -> unified batch should pick 2160p!
			if instanceID == "pt-p1" {
				return &vfsplugin.SourceItemsResponse{
					Items: []vfsplugin.SourceItem{{
						ExternalID:     "par-1080",
						SourceKind:     "torrent",
						Provider:       "p1",
						Title:          "Parallel.Multi.Source.Test.2026.1080p.WEB-DL.H.265-P1",
						Subtitle:       "并行多源测试片 中字",
						DownloadURL:    "https://p1.example/download.php?id=1",
						IMDbID:         "tt8900401",
						SizeBytes:      8 * 1024 * 1024 * 1024,
						DownloadFactor: &free,
						HitAndRun:      &hrFalse,
						Seeders:        &seed25,
					}},
				}
			}
			if instanceID == "pt-p2" {
				return &vfsplugin.SourceItemsResponse{
					Items: []vfsplugin.SourceItem{{
						ExternalID:     "par-2160",
						SourceKind:     "torrent",
						Provider:       "p2",
						Title:          "Parallel.Multi.Source.Test.2026.2160p.WEB-DL.H.265-P2",
						Subtitle:       "并行多源测试片 中字",
						DownloadURL:    "https://p2.example/download.php?id=2",
						IMDbID:         "tt8900401",
						SizeBytes:      20 * 1024 * 1024 * 1024,
						DownloadFactor: &free,
						HitAndRun:      &hrFalse,
						Seeders:        &seed25,
					}},
				}
			}
			return &vfsplugin.SourceItemsResponse{}
		},
	}
	svc.SetSourceCatalog(spy)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        890401,
		SelectionMode: "smart",
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// 1. Active search across 7 sources must run concurrently, capped at defaultSourceQueryConcurrency (5).
	rep, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if rep.QueriedSources != 7 {
		t.Fatalf("expected 7 queried sources, got %d", rep.QueriedSources)
	}
	if peak := atomic.LoadInt32(&maxSearchInFlight); peak < 2 || peak > int32(defaultSourceQueryConcurrency) {
		t.Fatalf("expected search peak concurrency in [2, %d], got %d", defaultSourceQueryConcurrency, peak)
	}

	// 2. Single-episode GrabWantedItemNow also runs concurrently across all 7 sources.
	wantedList, err := store.Subscriptions.ListWantedBySubscription(store.DB, sub.ID, true)
	if err != nil || len(wantedList) != 1 {
		t.Fatalf("list wanted: %v len=%d", err, len(wantedList))
	}
	atomic.StoreInt32(&maxSearchInFlight, 0)
	if _, err := svc.GrabWantedItemNow(context.Background(), sub.ID, wantedList[0].ID, 0); err != nil {
		t.Fatalf("GrabWantedItemNow: %v", err)
	}
	if peak := atomic.LoadInt32(&maxSearchInFlight); peak < 2 || peak > int32(defaultSourceQueryConcurrency) {
		t.Fatalf("expected grab peak concurrency in [2, %d], got %d", defaultSourceQueryConcurrency, peak)
	}

	// 3. Passive RSS PollAllSourceFeeds runs concurrently across all 7 sources and picks the 2160p
	// release from pt-p2 over the 1080p release from pt-p1 in the same unified cycle.
	sum, err := svc.PollAllSourceFeeds(context.Background())
	if err != nil {
		t.Fatalf("PollAllSourceFeeds: %v", err)
	}
	if sum.PolledSources != 7 || sum.Dispatched != 1 {
		t.Fatalf("expected 7 polled sources and 1 dispatch, got %+v", sum)
	}
	if peak := atomic.LoadInt32(&maxFeedInFlight); peak < 2 || peak > int32(defaultSourceQueryConcurrency) {
		t.Fatalf("expected feed peak concurrency in [2, %d], got %d", defaultSourceQueryConcurrency, peak)
	}
	attempts, err := store.Subscriptions.ListAttemptsBySubscription(store.DB, sub.ID, 10)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("expected 1 attempt, got len=%d err=%v", len(attempts), err)
	}
	if attempts[0].QualityJSON == "" || attempts[0].QualityJSON == "{}" {
		t.Fatalf("expected quality json on dispatched attempt, got %+v", attempts[0])
	}
	if !containsSubstr(attempts[0].QualityJSON, "2160p") {
		t.Fatalf("expected unified cross-site RSS match to select 2160p over 1080p, got quality=%s", attempts[0].QualityJSON)
	}
}

func containsSubstr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
