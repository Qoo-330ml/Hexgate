package subscription

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestExtract115ShareCode(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"https://115.com/s/sw3abc123?password=1234", "sw3abc123"},
		{"https://115cdn.com/s/SW3ABC123?password=abcd#top", "sw3abc123"},
		{"http://anxia.com/s/sw9xyz", "sw9xyz"},
		{"https://115cdn.com/s/sw_threebody_e02", "sw_threebody_e02"},
		{"https://115cdn.com/s/sw_yudianqiu_e03", "sw_yudianqiu_e03"},
		{"https://pan.quark.cn/s/abc123", ""},
		{"https://www.alipan.com/s/xyz999", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := Extract115ShareCode(tc.url); got != tc.want {
			t.Errorf("Extract115ShareCode(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

func TestPersistent115ShareListCacheSurvivesRestartAndCrossDomain(t *testing.T) {
	meta := &fakeMetaProvider{}
	svc1, store := newTestService(t, meta)

	curNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	svc1.SetNowFunc(func() time.Time { return curNow })

	urlPrimary := "https://115.com/s/sw3persist01?password=abcd"
	urlCDN := "https://115cdn.com/s/SW3PERSIST01?password=abcd"
	urlAnxia := "https://anxia.com/s/sw3persist01?password=abcd"

	del := &fakeDeliveryBackend{
		provider: "115",
		shareFilesByURL: map[string][]ShareFileEntry{
			urlPrimary: {{ID: "f1", Name: "Demo.S01E01.mkv", Path: "/Demo.S01E01.mkv", Size: 2048}},
		},
	}
	svc1.SetDeliveryBackend(del)

	// 1. Cold fetch on Service #1 populates both memory and SQLite cache.
	entries1, title1, err := svc1.listShareFilesCached(context.Background(), "115-main", "115", urlPrimary, "abcd", false)
	if err != nil || len(entries1) != 1 || title1 != "Demo Share" {
		t.Fatalf("cold fetch failed: entries=%+v title=%q err=%v", entries1, title1, err)
	}
	if totalListCalls(del.listShareCalls) != 1 {
		t.Fatalf("expected 1 live call, got %+v", del.listShareCalls)
	}

	// 2. Simulate process restart: brand-new Service #2 sharing the same SQLite store (empty memory cache).
	svc2 := NewService(store, meta, svc1.cfgGetter)
	svc2.SetDeliveryBackend(del)
	svc2.SetNowFunc(func() time.Time { return curNow })

	// Advance 24h (> old 6h memory TTL, < 7d persistent TTL) and query mirror domains.
	curNow = curNow.Add(24 * time.Hour)
	entries2, title2, err := svc2.listShareFilesCached(context.Background(), "115-alt", "115", urlCDN, "abcd", false)
	if err != nil || len(entries2) != 1 || entries2[0].ID != "f1" || title2 != "Demo Share" {
		t.Fatalf("cross-domain persistent hit failed: entries=%+v title=%q err=%v", entries2, title2, err)
	}
	entries3, _, err := svc2.listShareFilesCached(context.Background(), "115-main", "115", urlAnxia, "abcd", false)
	if err != nil || len(entries3) != 1 || entries3[0].ID != "f1" {
		t.Fatalf("anxia persistent hit failed: entries=%+v err=%v", entries3, err)
	}
	if totalListCalls(del.listShareCalls) != 1 {
		t.Fatalf("expected 0 extra live calls after restart across 115 mirror domains, got %+v", del.listShareCalls)
	}

	// 3. After 7d+1m, persistent snapshot expires and triggers a live refresh.
	curNow = curNow.Add(6*24*time.Hour + time.Minute)
	del.shareFilesByURL[urlCDN] = []ShareFileEntry{{ID: "f1", Name: "Demo.S01E01.mkv", Path: "/Demo.S01E01.mkv", Size: 2048}}
	if _, _, err := svc2.listShareFilesCached(context.Background(), "115-main", "115", urlCDN, "abcd", false); err != nil {
		t.Fatalf("post-7d fetch failed: %v", err)
	}
	if totalListCalls(del.listShareCalls) != 2 {
		t.Fatalf("expected live refresh after 7d expiry (total 2), got %+v", del.listShareCalls)
	}
}

func TestPersistent115ShareNegativeCacheBlocksMirrorCandidates(t *testing.T) {
	meta := &fakeMetaProvider{}
	svc1, store := newTestService(t, meta)

	curNow := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	svc1.SetNowFunc(func() time.Time { return curNow })

	urlDead1 := "https://115.com/s/sw3dead01?password=1111"
	urlDead2 := "https://anxia.com/s/SW3DEAD01?password=1111"
	urlThrottle := "https://115.com/s/sw3ratelimit?password=2222"

	del := &fakeDeliveryBackend{
		provider: "115",
		shareErrByURL: map[string]error{
			urlDead1:    ErrShareExpired,
			urlDead2:    ErrShareExpired,
			urlThrottle: vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 rate limit"),
		},
	}
	svc1.SetDeliveryBackend(del)

	// 1. First hit returns ErrShareExpired and persists negative cache (24h).
	_, _, err := svc1.listShareFilesCached(context.Background(), "115-main", "115", urlDead1, "1111", false)
	if !errors.Is(err, ErrShareExpired) {
		t.Fatalf("expected ErrShareExpired, got %v", err)
	}

	// 2. Brand-new Service #2 (restart) querying mirror domain 12h later gets cached ErrShareExpired with 0 RPCs.
	curNow = curNow.Add(12 * time.Hour)
	svc2 := NewService(store, meta, svc1.cfgGetter)
	svc2.SetDeliveryBackend(del)
	svc2.SetNowFunc(func() time.Time { return curNow })

	_, _, err2 := svc2.listShareFilesCached(context.Background(), "115-main", "115", urlDead2, "1111", false)
	if !errors.Is(err2, ErrShareExpired) {
		t.Fatalf("expected cached ErrShareExpired on mirror domain after restart, got %v", err2)
	}
	if del.listShareCalls[urlDead1] != 1 || del.listShareCalls[urlDead2] != 0 {
		t.Fatalf("expected dead share called once total, got %+v", del.listShareCalls)
	}

	// 3. Transient rate-limit error is NOT persisted.
	_, _, _ = svc2.listShareFilesCached(context.Background(), "115-main", "115", urlThrottle, "2222", false)
	svc3 := NewService(store, meta, svc1.cfgGetter)
	svc3.SetDeliveryBackend(del)
	svc3.SetNowFunc(func() time.Time { return curNow })
	_, _, _ = svc3.listShareFilesCached(context.Background(), "115-main", "115", urlThrottle, "2222", false)
	if del.listShareCalls[urlThrottle] != 2 {
		t.Fatalf("transient rate-limit error must not be persisted, got %d calls", del.listShareCalls[urlThrottle])
	}
}

func TestStatic115NoMatchSkipPersistsAndRecoversForNewWantedEpisode(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			97301: {
				Kind:   "tv",
				TMDBID: 97301,
				Title:  "静态老包测试剧",
				Year:   2026,
				Status: "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{{
					SeasonNumber: 1,
					EpisodeCount: 2,
					Episodes: []organizer.TMDBSubscriptionEpisode{
						{Number: 1, AirDate: "2026-01-01"},
						{Number: 2, AirDate: "2026-01-08"},
					},
				}},
			},
		},
	}
	svc1, store := newTestService(t, meta)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:          true,
			DefaultStorageID: "115-main",
		},
	}
	svc1.cfgGetter = func() *gcfg.Config { return cfg }

	curNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc1.SetNowFunc(func() time.Time { return curNow })

	shareURL := "https://115.com/s/sw3oldpack01?password=1234"
	del := &fakeDeliveryBackend{
		provider: "115",
		shareFilesByURL: map[string][]ShareFileEntry{
			// Old pack only contains E01, missing E02.
			shareURL: {{ID: "f-ep1", Name: "静态老包测试剧.S01E01.2160p.mkv", Path: "/静态老包测试剧.S01E01.2160p.mkv", Size: 4096}},
		},
	}
	svc1.SetDeliveryBackend(del)
	svc1.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pansou-1", Name: "PanSou", PluginType: "pansou"}},
	})

	detail, _, err := svc1.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          97301,
		Seasons:         []int{1},
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// Mark E01 fulfilled so only E02 is pending wanted.
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ? AND season_number = 1 AND episode_number = 1", detail.ID).
		Update("status", database.WantedStatusFulfilled).Error; err != nil {
		t.Fatalf("mark e01 fulfilled: %v", err)
	}

	if _, err := svc1.IngestSourceItems(context.Background(), "pansou-1", []vfsplugin.SourceItem{{
		ExternalID:  "ps-old-pack-1",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "静态老包测试剧 S01E01-E02 2160p WEB-DL 中字",
		DownloadURL: shareURL,
		ReceiveCode: "1234",
		TMDBID:      97301,
	}}, false); err != nil {
		t.Fatalf("ingest candidate: %v", err)
	}

	// Round 1: inspects share once, sees only E01 while wanting E02 -> records 1 activity & persists skip ["s1e2"].
	if _, err := svc1.SearchAndDispatchSubscription(context.Background(), detail.ID, true); err != nil {
		t.Fatalf("round 1 search: %v", err)
	}
	if del.listShareCalls[shareURL] != 1 {
		t.Fatalf("expected 1 share_list call in round 1, got %d", del.listShareCalls[shareURL])
	}
	if len(del.transferReqs) != 0 {
		t.Fatalf("expected 0 transfers in round 1, got %d", len(del.transferReqs))
	}
	var actCount1 int64
	store.DB.Model(&database.SubscriptionActivity{}).
		Where("subscription_id = ? AND event_type = ?", detail.ID, "cloud_share_no_wanted_match").
		Count(&actCount1)
	if actCount1 != 1 {
		t.Fatalf("expected 1 no_wanted_match activity after round 1, got %d", actCount1)
	}

	// Round 2: simulate restart (new Service #2, +1 day) still wanting only E02 ->
	// skipped before share_list (0 RPCs) and no duplicate no_wanted_match activity!
	curNow = curNow.Add(24 * time.Hour)
	svc2 := NewService(store, meta, func() *gcfg.Config { return cfg })
	svc2.SetDeliveryBackend(del)
	svc2.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pansou-1", Name: "PanSou", PluginType: "pansou"}},
	})
	svc2.SetNowFunc(func() time.Time { return curNow })

	if _, err := svc2.SearchAndDispatchSubscription(context.Background(), detail.ID, true); err != nil {
		t.Fatalf("round 2 search: %v", err)
	}
	if del.listShareCalls[shareURL] != 1 {
		t.Fatalf("expected 0 extra share_list calls in round 2 after restart, got %d", del.listShareCalls[shareURL])
	}
	var actCount2 int64
	store.DB.Model(&database.SubscriptionActivity{}).
		Where("subscription_id = ? AND event_type = ?", detail.ID, "cloud_share_no_wanted_match").
		Count(&actCount2)
	if actCount2 != 1 {
		t.Fatalf("expected no duplicate no_wanted_match activity in round 2, got %d", actCount2)
	}

	// Round 3: E01 becomes wanted (not in checked_units ["s1e2"]) ->
	// bypasses skip, hits persisted SQLite share_list snapshot (STILL 0 extra RPCs!), and transfers E01!
	if err := store.DB.Model(&database.SubscriptionWantedItem{}).
		Where("subscription_id = ? AND season_number = 1 AND episode_number = 1", detail.ID).
		Update("status", database.WantedStatusWanted).Error; err != nil {
		t.Fatalf("reset e01 wanted: %v", err)
	}
	curNow = curNow.Add(time.Hour)
	if _, err := svc2.SearchAndDispatchSubscription(context.Background(), detail.ID, true); err != nil {
		t.Fatalf("round 3 search: %v", err)
	}
	if del.listShareCalls[shareURL] != 1 {
		t.Fatalf("expected round 3 to reuse persistent share_list snapshot with 0 extra RPCs, got %d", del.listShareCalls[shareURL])
	}
	if len(del.transferReqs) != 1 || len(del.transferReqs[0].FileIDs) != 1 || del.transferReqs[0].FileIDs[0] != "f-ep1" {
		t.Fatalf("expected E01 transferred from cached share pack, got %+v", del.transferReqs)
	}
}

func totalListCalls(m map[string]int) int {
	total := 0
	for _, n := range m {
		total += n
	}
	return total
}
