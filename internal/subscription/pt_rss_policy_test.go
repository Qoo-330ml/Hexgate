package subscription

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type spyPTSourceCatalog struct {
	sources       []SourceInstanceDescriptor
	searchCalls   []vfsplugin.SourceSearchRequest
	detailCalls   []vfsplugin.SourceDetailRequest
	searchHandler func(req vfsplugin.SourceSearchRequest) *vfsplugin.SourceItemsResponse
	detailHandler func(req vfsplugin.SourceDetailRequest) *vfsplugin.SourceItem
	payloadRaw    []byte
	payloadHash   string
}

func (s *spyPTSourceCatalog) ListActiveSources() []SourceInstanceDescriptor { return s.sources }
func (s *spyPTSourceCatalog) SearchSource(_ context.Context, _ string, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	s.searchCalls = append(s.searchCalls, req)
	if s.searchHandler != nil {
		return s.searchHandler(req), nil
	}
	return &vfsplugin.SourceItemsResponse{}, nil
}
func (s *spyPTSourceCatalog) FetchSourceFeed(_ context.Context, _ string, _ vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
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
	s.detailCalls = append(s.detailCalls, req)
	if s.detailHandler != nil {
		return s.detailHandler(req), nil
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
