package subscription

import (
	"context"
	"fmt"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type fakeHexPoolDelivery struct {
	*fakeDeliveryBackend
	items        []vfsplugin.SourceItem
	receiveErr   error
	searchCalls  int
	receiveCalls int
}

func (f *fakeHexPoolDelivery) SearchHexPool(_ context.Context, tmdbID int, _, _ string) ([]vfsplugin.SourceItem, error) {
	f.searchCalls++
	out := make([]vfsplugin.SourceItem, 0, len(f.items))
	for _, it := range f.items {
		if it.TMDBID == 0 || it.TMDBID == tmdbID {
			out = append(out, it)
		}
	}
	return out, nil
}

func (f *fakeHexPoolDelivery) ReceiveHexPool(_ context.Context, req HexPoolRapidRequest) (*ShareTransferOutcome, error) {
	f.receiveCalls++
	if f.receiveErr != nil {
		return nil, f.receiveErr
	}
	return &ShareTransferOutcome{
		SavePath:   "/HexPool收件箱",
		RemotePath: "/HexPool收件箱/" + req.FileName,
	}, nil
}

func TestHexPoolDefaultPublicFirstAndLazyFallback(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			991573: {
				Kind:          "movie",
				TMDBID:        991573,
				Title:         "星际穿越",
				OriginalTitle: "Interstellar",
				Year:          2014,
				ReleaseDate:   "2014-11-05",
			},
			991574: {
				Kind:          "movie",
				TMDBID:        991574,
				Title:         "盗梦空间",
				OriginalTitle: "Inception",
				Year:          2010,
				ReleaseDate:   "2010-07-16",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)

	hpDel := &fakeHexPoolDelivery{
		fakeDeliveryBackend: &fakeDeliveryBackend{
			provider: "115",
		},
		items: []vfsplugin.SourceItem{{
			SourceKind: "hexpool_rapid",
			Provider:   "115",
			ExternalID: "1234567890ABCDEF1234567890ABCDEF12345678",
			Title:      "Interstellar.2014.2160p.WEB-DL.H265.中字.mkv",
			Subtitle:   "星际穿越 简繁中字",
			SHA1:       "1234567890ABCDEF1234567890ABCDEF12345678",
			TMDBID:     991573,
			SizeBytes:  10 * 1024 * 1024 * 1024,
		}},
	}
	svc.SetDeliveryBackend(hpDel)

	// Case 1: Public cloud_share exists -> default order picks cloud_share and does NOT even query HexPool.
	sub1, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          991573,
		TargetStorageID: "s115",
		SelectionMode:   "smart",
	})
	if err != nil {
		t.Fatalf("create sub1: %v", err)
	}
	_, _ = svc.IngestSourceItems(context.Background(), "pansou", []vfsplugin.SourceItem{{
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Interstellar.2014.2160p.WEB-DL.H265.中字",
		Subtitle:    "星际穿越 简繁中字",
		DownloadURL: "https://115cdn.com/s/sw_interstellar",
		TMDBID:      991573,
		SizeBytes:   10 * 1024 * 1024 * 1024,
	}}, false)

	rep1, err := svc.SearchAndDispatchSubscription(context.Background(), sub1.ID, true)
	if err != nil {
		t.Fatalf("search dispatch sub1: %v", err)
	}
	if rep1.DispatchedUnits != 1 || len(rep1.DeliveryMethods) == 0 || rep1.DeliveryMethods[0] != "cloud_share" {
		t.Fatalf("expected public cloud_share dispatch first, got rep1=%+v", rep1)
	}
	if hpDel.searchCalls != 0 || hpDel.receiveCalls != 0 {
		t.Fatalf("expected HexPool NOT queried when public cloud_share succeeded, got searchCalls=%d receiveCalls=%d", hpDel.searchCalls, hpDel.receiveCalls)
	}

	// Case 2: No public cloud_share (only magnet offline + HexPool) -> lazily queries HexPool and prefers hexpool_rapid over cloud_offline.
	hpDel.items = []vfsplugin.SourceItem{{
		SourceKind: "hexpool_rapid",
		Provider:   "115",
		ExternalID: "ABCDEF1234567890ABCDEF1234567890ABCDEF12",
		Title:      "Inception.2010.2160p.WEB-DL.H265.中字.mkv",
		Subtitle:   "盗梦空间 简繁中字",
		SHA1:       "ABCDEF1234567890ABCDEF1234567890ABCDEF12",
		TMDBID:     991574,
		SizeBytes:  8 * 1024 * 1024 * 1024,
	}}
	sub2, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          991574,
		TargetStorageID: "s115",
		SelectionMode:   "smart",
	})
	if err != nil {
		t.Fatalf("create sub2: %v", err)
	}
	_, _ = svc.IngestSourceItems(context.Background(), "tg", []vfsplugin.SourceItem{{
		SourceKind:  "magnet",
		Provider:    "magnet",
		Title:       "Inception.2010.2160p.WEB-DL.H265.中字",
		Subtitle:    "盗梦空间 简繁中字",
		DownloadURL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		InfoHash:    "0123456789abcdef0123456789abcdef01234567",
		TMDBID:      991574,
		SizeBytes:   8 * 1024 * 1024 * 1024,
	}}, false)

	rep2, err := svc.SearchAndDispatchSubscription(context.Background(), sub2.ID, true)
	if err != nil {
		t.Fatalf("search dispatch sub2: %v", err)
	}
	if hpDel.searchCalls != 1 || hpDel.receiveCalls != 1 || rep2.DispatchedUnits != 1 {
		t.Fatalf("expected lazy HexPool search & rapid dispatch, got search=%d recv=%d rep2=%+v", hpDel.searchCalls, hpDel.receiveCalls, rep2)
	}
	if len(rep2.DeliveryMethods) == 0 || rep2.DeliveryMethods[0] != "hexpool_rapid" {
		t.Fatalf("expected hexpool_rapid ahead of cloud_offline, got %+v", rep2.DeliveryMethods)
	}
}

func TestHexPoolCustomFirstOrderAndFallbackToShare(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			991575: {
				Kind:          "movie",
				TMDBID:        991575,
				Title:         "沙丘",
				OriginalTitle: "Dune",
				Year:          2021,
				ReleaseDate:   "2021-10-22",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)

	hpDel := &fakeHexPoolDelivery{
		fakeDeliveryBackend: &fakeDeliveryBackend{
			provider: "115",
		},
		receiveErr: fmt.Errorf("no online holders"),
		items: []vfsplugin.SourceItem{{
			SourceKind: "hexpool_rapid",
			Provider:   "115",
			ExternalID: "FEDCBA9876543210FEDCBA9876543210FEDCBA98",
			Title:      "Dune.2021.2160p.WEB-DL.H265.中字.mkv",
			Subtitle:   "沙丘 简繁中字",
			SHA1:       "FEDCBA9876543210FEDCBA9876543210FEDCBA98",
			TMDBID:     991575,
			SizeBytes:  12 * 1024 * 1024 * 1024,
		}},
	}
	svc.SetDeliveryBackend(hpDel)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          991575,
		TargetStorageID: "s115",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"hexpool_rapid", "cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}
	_, _ = svc.IngestSourceItems(context.Background(), "pansou", []vfsplugin.SourceItem{{
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Dune.2021.2160p.WEB-DL.H265.中字",
		Subtitle:    "沙丘 简繁中字",
		DownloadURL: "https://115cdn.com/s/sw_dune",
		TMDBID:      991575,
		SizeBytes:   12 * 1024 * 1024 * 1024,
	}}, false)

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, true)
	if err != nil {
		t.Fatalf("search dispatch: %v", err)
	}
	if hpDel.receiveCalls != 1 || rep.DispatchedUnits != 1 || len(hpDel.transferReqs) != 1 {
		t.Fatalf("expected custom-first hexpool attempt then fallback to cloud_share, got recv=%d rep=%+v shares=%d", hpDel.receiveCalls, rep, len(hpDel.transferReqs))
	}
	items, _ := svc.store.Subscriptions.ListWantedBySubscription(svc.store.DB, sub.ID, true)
	if len(items) != 1 || (items[0].Status != database.WantedStatusFulfilled && items[0].Status != database.WantedStatusOrganizing) {
		t.Fatalf("expected fulfilled/organizing wanted item after fallback, got %+v", items)
	}
}

func TestGrabWantedItemNowQueriesHexPoolLazily(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			991576: {
				Kind:          "tv",
				TMDBID:        991576,
				Title:         "三体",
				OriginalTitle: "Three-Body",
				Year:          2023,
				Seasons: []organizer.TMDBSubscriptionSeason{{
					SeasonNumber: 1,
					EpisodeCount: 2,
				}},
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)

	hpDel := &fakeHexPoolDelivery{
		fakeDeliveryBackend: &fakeDeliveryBackend{
			provider: "115",
		},
		items: []vfsplugin.SourceItem{{
			SourceKind: "hexpool_rapid",
			Provider:   "115",
			ExternalID: "1111222233334444555566667777888899990000",
			Title:      "Three-Body.S01E01.2160p.WEB-DL.H265.中字.mkv",
			Subtitle:   "三体 第1集 中字",
			SHA1:       "1111222233334444555566667777888899990000",
			TMDBID:     991576,
			SizeBytes:  3 * 1024 * 1024 * 1024,
		}},
	}
	svc.SetDeliveryBackend(hpDel)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          991576,
		TargetStorageID: "s115",
		SelectionMode:   "smart",
		Seasons:         []int{1},
	})
	if err != nil {
		t.Fatalf("create tv sub: %v", err)
	}
	wanted, _ := svc.store.Subscriptions.ListWantedBySubscription(svc.store.DB, sub.ID, true)
	if len(wanted) < 2 {
		t.Fatalf("expected 2 wanted episodes, got %d", len(wanted))
	}

	// Episode 1 has no public share -> GrabWantedItemNow should query HexPool live and dispatch it.
	rep1, err := svc.GrabWantedItemNow(context.Background(), sub.ID, wanted[0].ID, 0)
	if err != nil {
		t.Fatalf("grab ep1: %v", err)
	}
	if hpDel.searchCalls != 1 || hpDel.receiveCalls != 1 || rep1.DispatchedUnits != 1 {
		t.Fatalf("expected GrabWantedItemNow to lazily query and dispatch via HexPool, got search=%d recv=%d rep=%+v", hpDel.searchCalls, hpDel.receiveCalls, rep1)
	}

	// Episode 2 has a public cloud_share -> GrabWantedItemNow should use public share and skip HexPool query.
	_, _ = svc.IngestSourceItems(context.Background(), "pansou", []vfsplugin.SourceItem{{
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Three-Body.S01E02.2160p.WEB-DL.H265.中字",
		Subtitle:    "三体 第2集 中字",
		DownloadURL: "https://115cdn.com/s/sw_threebody_e02",
		TMDBID:      991576,
		SizeBytes:   3 * 1024 * 1024 * 1024,
	}}, false)
	rep2, err := svc.GrabWantedItemNow(context.Background(), sub.ID, wanted[1].ID, 0)
	if err != nil {
		t.Fatalf("grab ep2: %v", err)
	}
	if rep2.DispatchedUnits != 1 || len(rep2.DeliveryMethods) == 0 || rep2.DeliveryMethods[0] != "cloud_share" {
		t.Fatalf("expected ep2 to dispatch via public cloud_share, got rep2=%+v", rep2)
	}
	if hpDel.searchCalls != 1 {
		t.Fatalf("expected HexPool NOT queried for ep2 when public share succeeded, got searchCalls=%d", hpDel.searchCalls)
	}
}

func TestHexPoolQuotaExhaustedShortCircuitsRoundAndAllowsFallback(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			991577: {
				Kind:            "tv",
				TMDBID:          991577,
				Title:           "玉簟秋测试剧",
				Year:            2026,
				ReleaseDate:     "2026-12-01",
				OriginCountries: []string{"CN"},
				Seasons: []organizer.TMDBSubscriptionSeason{{
					SeasonNumber: 1,
					EpisodeCount: 3,
				}},
			},
		},
	}
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)

	hpDel := &fakeHexPoolDelivery{
		fakeDeliveryBackend: &fakeDeliveryBackend{provider: "115"},
		receiveErr: &HexPoolQuotaExhaustedError{
			Message: "对方协助节点本小时分享额度已用完，稍后配额恢复会自动重试",
		},
		items: []vfsplugin.SourceItem{
			{
				SourceKind: "hexpool_rapid",
				Provider:   "115",
				ExternalID: "1111111111111111111111111111111111111111",
				Title:      "玉簟秋测试剧 S01E01 2160p WEB-DL H265 中字.mkv",
				Subtitle:   "玉簟秋测试剧 第1集 中字",
				SHA1:       "1111111111111111111111111111111111111111",
				TMDBID:     991577,
				SizeBytes:  3 * 1024 * 1024 * 1024,
			},
			{
				SourceKind: "hexpool_rapid",
				Provider:   "115",
				ExternalID: "2222222222222222222222222222222222222222",
				Title:      "玉簟秋测试剧 S01E02 2160p WEB-DL H265 中字.mkv",
				Subtitle:   "玉簟秋测试剧 第2集 中字",
				SHA1:       "2222222222222222222222222222222222222222",
				TMDBID:     991577,
				SizeBytes:  3 * 1024 * 1024 * 1024,
			},
			{
				SourceKind: "hexpool_rapid",
				Provider:   "115",
				ExternalID: "3333333333333333333333333333333333333333",
				Title:      "玉簟秋测试剧 S01E03 2160p WEB-DL H265 中字.mkv",
				Subtitle:   "玉簟秋测试剧 第3集 中字",
				SHA1:       "3333333333333333333333333333333333333333",
				TMDBID:     991577,
				SizeBytes:  3 * 1024 * 1024 * 1024,
			},
		},
	}
	svc.SetDeliveryBackend(hpDel)

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          991577,
		TargetStorageID: "s115",
		SelectionMode:   "smart",
		Seasons:         []int{1},
		DeliveryOrder:   []string{"hexpool_rapid", "cloud_share"},
	})
	if err != nil {
		t.Fatalf("create tv sub: %v", err)
	}

	// Provide a cloud_share fallback for E03 to verify non-HexPool channels still run after HexPool short-circuit.
	_, _ = svc.IngestSourceItems(context.Background(), "pansou", []vfsplugin.SourceItem{{
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "玉簟秋测试剧 S01E03 2160p WEB-DL H265 中字",
		Subtitle:    "玉簟秋测试剧 第3集 中字",
		DownloadURL: "https://115cdn.com/s/sw_yudianqiu_e03",
		TMDBID:      991577,
		SizeBytes:   3 * 1024 * 1024 * 1024,
	}}, false)

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, true)
	if err != nil {
		t.Fatalf("search dispatch: %v", err)
	}
	if hpDel.receiveCalls != 1 {
		t.Fatalf("expected exactly 1 ReceiveHexPool call before short-circuiting the round, got %d", hpDel.receiveCalls)
	}
	if rep.DispatchedUnits != 1 || len(rep.DeliveryMethods) != 1 || rep.DeliveryMethods[0] != "cloud_share" {
		t.Fatalf("expected cloud_share fallback for E03 to still succeed, got rep=%+v", rep)
	}

	var pausedActs []database.SubscriptionActivity
	if err := svc.store.DB.Where("subscription_id = ? AND event_type = ?", sub.ID, "hexpool_quota_paused").Find(&pausedActs).Error; err != nil {
		t.Fatalf("query activities: %v", err)
	}
	if len(pausedActs) != 1 {
		t.Fatalf("expected 1 hexpool_quota_paused summary activity, got %d", len(pausedActs))
	}
}
