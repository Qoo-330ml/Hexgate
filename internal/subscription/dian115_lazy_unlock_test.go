package subscription

import (
	"context"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestDian115SubscriptionLazyUnlockAndDedupSearch(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			438631: {
				Kind:             "movie",
				TMDBID:           438631,
				IMDbID:           "tt1160419",
				Title:            "沙丘",
				OriginalTitle:    "Dune",
				Year:             2021,
				OriginalLanguage: "en",
				Status:           "Released",
				ReleaseDate:      "2021-10-22",
			},
		},
	}
	svc, _ := newTestService(t, meta)

	dryRun := true
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{{ID: "115-main", Name: "115主号", Type: "115", Enabled: true}},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:          true,
			DefaultStorageID: "115-main",
		},
	}
	svc.cfgGetter = func() *gcfg.Config {
		c := *cfg
		c.Subscription.DryRun = dryRun
		return &c
	}

	searchCalls := 0
	unlockCalls := 0
	var lastPayloadReq vfsplugin.SourcePayloadRequest
	unlockedURL := "https://115cdn.com/s/sw3lazy9001?password=wxyz"

	src := &fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{
				ID:           "dian115-1",
				Name:         "颠影测试",
				PluginType:   "dian115",
				Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch, vfsplugin.CapSourcePayload, vfsplugin.CapSourceCloudShare},
			},
		},
		search: func(_ context.Context, _ string, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
			searchCalls++
			return &vfsplugin.SourceItemsResponse{
				Items: []vfsplugin.SourceItem{
					{
						ExternalID:     "dian115:9001:1001",
						SourceKind:     "cloud_share",
						Provider:       "115",
						Category:       "movie",
						Title:          "Dune.2021.2160p.WEB-DL.H265.HDR.中字",
						DetailURL:      "https://m.dian115.com/s/test9001",
						TMDBID:         438631,
						SizeBytes:      20 << 30,
						RequiresUnlock: true,
						UnlockCost:     8,
					},
				},
			}, nil
		},
		payload: func(_ context.Context, _ string, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			unlockCalls++
			lastPayloadReq = req
			return &vfsplugin.SourcePayloadResponse{
				Kind:        "link",
				URL:         unlockedURL,
				ReceiveCode: "wxyz",
				CostPoints:  8,
			}, nil
		},
	}
	del := &fakeDeliveryBackend{
		provider: "115",
		shareFilesByURL: map[string][]ShareFileEntry{
			unlockedURL: {
				{ID: "f1", Name: "Dune.2021.2160p.WEB-DL.HDR.CHS.mkv", Path: "/Dune.2021.2160p.WEB-DL.HDR.CHS.mkv", Size: 20 << 30},
			},
		},
	}
	svc.SetSourceCatalog(src)
	svc.SetDeliveryBackend(del)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          438631,
		TargetStorageID: "115-main",
		SelectionMode:   "smart",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription failed: %v", err)
	}

	// 1. Dry-run must NOT call FetchSourcePayload (0 points spent) and queries Dian115 only once by TMDBID.
	repDry, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("dry-run SearchAndDispatchSubscription failed: %v", err)
	}
	if searchCalls != 1 {
		t.Fatalf("expected exactly 1 TMDB search call to dian115, got %d", searchCalls)
	}
	if unlockCalls != 0 || len(del.transferReqs) != 0 {
		t.Fatalf("dry-run must never unlock or transfer, unlockCalls=%d transfers=%d rep=%+v", unlockCalls, len(del.transferReqs), repDry)
	}

	// 2. Real run lazily unlocks (with AllowPaidUnlock=false) and transfers the resolved 115 share.
	dryRun = false
	rep, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription failed: %v", err)
	}
	if searchCalls != 2 {
		t.Fatalf("expected 1 search call per run (total 2), got %d", searchCalls)
	}
	if unlockCalls != 1 {
		t.Fatalf("expected exactly 1 lazy unlock call, got %d", unlockCalls)
	}
	if lastPayloadReq.AllowPaidUnlock {
		t.Fatalf("automatic subscription unlock must pass AllowPaidUnlock=false so plugin budget guardrails apply")
	}
	if rep.DispatchedUnits != 1 || len(del.transferReqs) != 1 {
		t.Fatalf("expected 1 transferred unit after lazy unlock, rep=%+v transfers=%d", rep, len(del.transferReqs))
	}
	if !strings.Contains(del.transferReqs[0].ShareURL, "sw3lazy9001") || del.transferReqs[0].ReceiveCode != "wxyz" {
		t.Fatalf("unexpected transferred share req: %+v", del.transferReqs[0])
	}
}
