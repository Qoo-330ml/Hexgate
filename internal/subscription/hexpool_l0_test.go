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
	receiveCalls int
}

func (f *fakeHexPoolDelivery) SearchHexPool(_ context.Context, tmdbID int, _, _ string) ([]vfsplugin.SourceItem, error) {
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

func TestHexPoolL0PriorityAndFallback(t *testing.T) {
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

	sub, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "movie",
		TMDBID:          991573,
		TargetStorageID: "s115",
		SelectionMode:   "smart",
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), sub.ID, true)
	if err != nil {
		t.Fatalf("search dispatch: %v", err)
	}
	if hpDel.receiveCalls != 1 || rep.DispatchedUnits != 1 {
		t.Fatalf("expected L0 hexpool_rapid dispatch (calls=1, dispatched=1), got calls=%d rep=%+v", hpDel.receiveCalls, rep)
	}
	if len(rep.DeliveryMethods) == 0 || rep.DeliveryMethods[0] != "hexpool_rapid" {
		t.Fatalf("expected delivery method hexpool_rapid, got %+v", rep.DeliveryMethods)
	}

	// Verify fallback when L0 fails: create second movie where HexPool fails -> L2 cloud_share succeeds.
	meta.details[991574] = &organizer.TMDBSubscriptionDetails{
		Kind:          "movie",
		TMDBID:        991574,
		Title:         "盗梦空间",
		OriginalTitle: "Inception",
		Year:          2010,
		ReleaseDate:   "2010-07-16",
	}
	hpDel.receiveErr = fmt.Errorf("no online holders")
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
	_, _ = svc.IngestSourceItems(context.Background(), "pansou", []vfsplugin.SourceItem{{
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Inception.2010.2160p.WEB-DL.H265.中字",
		Subtitle:    "盗梦空间 简繁中字",
		DownloadURL: "https://115cdn.com/s/sw_inception",
		TMDBID:      991574,
		SizeBytes:   8 * 1024 * 1024 * 1024,
	}}, false)

	rep2, err := svc.SearchAndDispatchSubscription(context.Background(), sub2.ID, true)
	if err != nil {
		t.Fatalf("search dispatch sub2: %v", err)
	}
	if rep2.DispatchedUnits != 1 || len(hpDel.transferReqs) != 1 {
		t.Fatalf("expected fallback from failed L0 hexpool_rapid to L2 cloud_share, got rep2=%+v shares=%d", rep2, len(hpDel.transferReqs))
	}
	// Verify wanted item is fulfilled
	items, _ := svc.store.Subscriptions.ListWantedBySubscription(svc.store.DB, sub2.ID, true)
	if len(items) != 1 || (items[0].Status != database.WantedStatusFulfilled && items[0].Status != database.WantedStatusOrganizing) {
		t.Fatalf("expected fulfilled/organizing wanted item after fallback, got %+v", items)
	}
}
