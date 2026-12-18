package subscription

import (
	"context"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func newCloudOfflineAnimeTestService(t *testing.T, tmdbID int, title string, sources []SourceInstanceDescriptor) (*Service, *fakeDeliveryBackend) {
	t.Helper()
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			tmdbID: {
				Kind:             "movie",
				TMDBID:           tmdbID,
				Title:            title,
				OriginalTitle:    title,
				Year:             2025,
				OriginalLanguage: "zh",
				Status:           "Released",
				ReleaseDate:      "2025-01-10",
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
	if len(sources) > 0 {
		svc.SetSourceCatalog(&fakeSourceCatalog{sources: sources})
	}
	delivery := &fakeDeliveryBackend{
		offlineStatus: CloudOfflineStatus{State: "running"},
	}
	svc.SetDeliveryBackend(delivery)
	return svc, delivery
}

func TestPublicAnimeTorrentRoutesToCloudOfflineWithoutDownloader(t *testing.T) {
	svc, delivery := newCloudOfflineAnimeTestService(t, 99101, "测试国漫公开源", nil)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          99101,
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}
	t.Cleanup(func() {
		_ = svc.store.DB.Where("subscription_id = ?", detail.ID).Delete(&database.SubscriptionAttempt{}).Error
	})

	free := 0.0
	noHR := false
	sum, err := svc.IngestSourceItems(context.Background(), "anime-mikan", []vfsplugin.SourceItem{{
		ExternalID:     "mikan-ep-99101",
		SourceKind:     "torrent",
		Provider:       "mikan",
		Category:       "anime",
		Title:          "[LoliHouse] 测试国漫公开源 2025 [WebRip 1080p HEVC-10bit AAC][简繁内封字幕]",
		DownloadURL:    "https://mikanani.me/Download/20251001/11223344556677889900aabbccddeeff99101001.torrent",
		InfoHash:       "11223344556677889900AABBCCDDEEFF99101001",
		TMDBID:         99101,
		DownloadFactor: &free,
		HitAndRun:      &noHR,
	}}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}
	if sum.Dispatched != 1 {
		t.Fatalf("expected public anime torrent with InfoHash to dispatch via cloud_offline, got sum=%+v", sum)
	}
	wantMagnet := "magnet:?xt=urn:btih:11223344556677889900aabbccddeeff99101001"
	if len(delivery.offlineReqs) != 1 || delivery.offlineReqs[0].URL != wantMagnet {
		t.Fatalf("expected synthesized magnet %q submitted to cloud_offline, got %+v", wantMagnet, delivery.offlineReqs)
	}
}

func TestPublicAnimeCustomProviderLabelRoutesToCloudOffline(t *testing.T) {
	svc, delivery := newCloudOfflineAnimeTestService(t, 99103, "测试自定义动漫源", []SourceInstanceDescriptor{
		{ID: "anime-custom", Name: "自定义动漫", PluginType: "anime"},
	})

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          99103,
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}
	t.Cleanup(func() {
		_ = svc.store.DB.Where("subscription_id = ?", detail.ID).Delete(&database.SubscriptionAttempt{}).Error
	})

	free := 0.0
	noHR := false
	sum, err := svc.IngestSourceItems(context.Background(), "anime-custom", []vfsplugin.SourceItem{{
		ExternalID:     "custom-99103",
		SourceKind:     "torrent",
		Provider:       "my-custom-anime-label",
		Category:       "anime",
		Title:          "[CustomSub] 测试自定义动漫源 2025 [WebRip 1080p HEVC AAC]",
		DownloadURL:    "https://example.test/99103.torrent",
		InfoHash:       "22334455667788990011aabbccddeeff99103003",
		TMDBID:         99103,
		DownloadFactor: &free,
		HitAndRun:      &noHR,
	}}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}
	if sum.Dispatched != 1 || len(delivery.offlineReqs) != 1 {
		t.Fatalf("expected anime plugin with custom provider_label to route to cloud_offline, sum=%+v reqs=%+v", sum, delivery.offlineReqs)
	}
}

func TestPrivatePTTorrentExcludedFromCloudOffline(t *testing.T) {
	svc, delivery := newCloudOfflineAnimeTestService(t, 99102, "测试私站PT禁离线", []SourceInstanceDescriptor{
		{ID: "pt-mteam", Name: "M-Team", PluginType: "pt"},
	})

	_, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          99102,
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_offline"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	free := 0.0
	noHR := false
	sum, err := svc.IngestSourceItems(context.Background(), "pt-mteam", []vfsplugin.SourceItem{{
		ExternalID:     "pt-99102",
		SourceKind:     "torrent",
		// Even if provider string matches a public whitelist name, authoritative PluginType == "pt" must block it.
		Provider:       "mikan",
		Category:       "movie",
		Title:          "测试私站PT禁离线 2025 2160p WEB-DL HEVC-Group",
		DownloadURL:    "https://pt.example.com/download.php?id=99102&passkey=SECRET",
		InfoHash:       "fedcba9876543210fedcba987654321099102002",
		TMDBID:         99102,
		DownloadFactor: &free,
		HitAndRun:      &noHR,
	}}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}
	if sum.Dispatched != 0 || len(delivery.offlineReqs) != 0 {
		t.Fatalf("private PT torrent must never be routed to cloud_offline, sum=%+v reqs=%+v", sum, delivery.offlineReqs)
	}
}

func TestLazyUnlockCloudOfflineCandidateRetained(t *testing.T) {
	delivery := &fakeDeliveryBackend{}
	cand := database.ResourceCandidate{
		SourceInstanceID: "dian115-1",
		ExternalID:       "ext-1",
		SourceKind:       "ed2k",
		Provider:         "dian115",
		RequiresUnlock:   true,
		UnlockCost:       10,
	}
	method, rank := resolveDeliveryMethodForCandidate(cand, []string{"cloud_offline"}, "115", delivery, "115-main", false, true, "dian115")
	if method != "cloud_offline" || rank != 1 {
		t.Fatalf("expected paid lazy-unlock ed2k candidate to resolve to cloud_offline with rank 1, got method=%q rank=%d", method, rank)
	}
}
