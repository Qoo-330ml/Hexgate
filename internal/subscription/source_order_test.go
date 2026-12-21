package subscription

import (
	"context"
	"reflect"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestGlobalSourceOrderDrivesAvailableSourcesAndDefaultSubscriptionPriority(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			990101: {
				Kind:          "movie",
				TMDBID:        990101,
				Title:         "星际穿越",
				OriginalTitle: "Interstellar",
				Year:          2014,
				ReleaseDate:   "2014-11-07",
			},
		},
	}
	svc, _ := newTestService(t, meta)
	svc.cfgGetter = func() *gcfg.Config {
		return &gcfg.Config{
			HexPool: gcfg.HexPoolConfig{
				Enabled:   true,
				PoolURL:   "https://pool.example.com",
				NodeToken: "tok-1",
			},
			Subscription: gcfg.SubscriptionConfig{
				SourceOrder: []string{"pt-mteam", "hexpool", "tmdb-1"},
			},
		}
	}
	svc.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{ID: "tg-1", Name: "TG 频道", PluginType: "tg", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
			{ID: "tmdb-1", Name: "TMDB 索引源", PluginType: "tmdbsrc", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
			{ID: "pt-mteam", Name: "M-Team", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
		},
	})

	// 1. AvailableSubscriptionSources & PrepareSubscription follow global SourceOrder (unlisted appended at end).
	avail := svc.AvailableSubscriptionSources()
	var gotIDs []string
	for _, s := range avail {
		gotIDs = append(gotIDs, s.ID)
	}
	wantIDs := []string{"pt-mteam", "hexpool", "tmdb-1", "tg-1"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("AvailableSubscriptionSources order = %v, want %v", gotIDs, wantIDs)
	}

	prep, err := svc.PrepareSubscription(context.Background(), "movie", 990101)
	if err != nil {
		t.Fatalf("PrepareSubscription failed: %v", err)
	}
	if !reflect.DeepEqual(prep.GlobalSourceOrder, []string{"pt-mteam", "hexpool", "tmdb-1"}) {
		t.Fatalf("prep.GlobalSourceOrder = %v", prep.GlobalSourceOrder)
	}

	// 2. Default subscription (empty SourceIDsJSON) inherits global SourceOrder for both source selection and priority map.
	defaultSub := &database.Subscription{ID: 1}
	selected := svc.selectSourcesForSubscription(defaultSub)
	var selectedIDs []string
	for _, s := range selected {
		selectedIDs = append(selectedIDs, s.ID)
	}
	if !reflect.DeepEqual(selectedIDs, []string{"pt-mteam", "tmdb-1", "tg-1"}) {
		t.Fatalf("selectSourcesForSubscription(default) = %v, want [pt-mteam tmdb-1 tg-1]", selectedIDs)
	}

	rankMap, hexpoolRank, ok := svc.subscriptionSourcePriorityMap(defaultSub)
	if !ok {
		t.Fatal("expected subscriptionSourcePriorityMap active when global SourceOrder is set")
	}
	if hexpoolRank != 1 {
		t.Fatalf("hexpoolRank = %d, want 1", hexpoolRank)
	}
	if !(rankMap["pt-mteam"] < hexpoolRank && hexpoolRank < rankMap["tmdb-1"] && rankMap["tmdb-1"] < rankMap["tg-1"]) {
		t.Fatalf("unexpected global rankMap ordering: %+v (hexpool=%d)", rankMap, hexpoolRank)
	}
	// Global mode includes wildcard fallback so unlisted/legacy candidates are never dropped.
	if _, hasWildcard := rankMap["*"]; !hasWildcard {
		t.Fatalf("expected wildcard fallback in global rankMap, got %+v", rankMap)
	}

	// 3. Explicit per-subscription SourceIDs overrides global order and remains a strict whitelist.
	customSub := &database.Subscription{ID: 2, SourceIDsJSON: `["tmdb-1","tg-1"]`}
	customRank, customHexRank, customOK := svc.subscriptionSourcePriorityMap(customSub)
	if !customOK {
		t.Fatal("expected custom rankMap active")
	}
	if _, hasWildcard := customRank["*"]; hasWildcard {
		t.Fatalf("explicit per-subscription whitelist must not set wildcard fallback: %+v", customRank)
	}
	if customHexRank != -1 {
		t.Fatalf("expected hexpool excluded from explicit customSub, got rank %d", customHexRank)
	}
	if !(customRank["tmdb-1"] < customRank["tg-1"]) {
		t.Fatalf("expected tmdb-1 ranked before tg-1 in customSub, got %+v", customRank)
	}
}
