package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestResourceByIDKeyMatchesLiveCapture(t *testing.T) {
	// Verified against real capture of m.dian115.com big package #528427:
	// /api/portal/resource-detail?key=Bt0ujETOKZtUxCCGQ8k5m0uUbtEDk2uVBw
	got := resourceByIDKey(528427)
	want := "Bt0ujETOKZtUxCCGQ8k5m0uUbtEDk2uVBw"
	if got != want {
		t.Fatalf("resourceByIDKey(528427) = %q, want %q", got, want)
	}
	if p := resourceByIDPagePath(528427); p != "/r/"+want {
		t.Fatalf("resourceByIDPagePath(528427) = %q, want /r/%s", p, want)
	}
	if formatQuotaVal(-1) != "不限" || formatQuotaVal(5) != "5" {
		t.Fatalf("unexpected formatQuotaVal outputs: %q, %q", formatQuotaVal(-1), formatQuotaVal(5))
	}
}

func TestEntitlementsUsageAndRollover(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, loc)

	c := newDian115Client("https://m.dian115.com", "tok", "", "", http.DefaultClient, nil, 0, 5)
	c.nowFn = func() time.Time { return now }

	ent := &portalEntitlements{
		Membership: "none",
		Benefits:   portalEntitlementsQuota{UnlockDaily: 3, BigPackageDaily: 1, APIDaily: 100, APIMinute: 20},
		Usage:      portalEntitlementsUsage{Date: "2026-12-21", Unlocks: 1, BigPackageUnlocks: 0},
		Remaining:  portalEntitlementsQuota{UnlockDaily: 2, BigPackageDaily: 1, APIDaily: 99},
	}
	c.setCachedEntitlements(ent, now)

	// Normal free unlock consumes quota; already=true must NOT consume quota.
	c.recordUnlockUsage(now, false, true)
	got, ok := c.getCachedEntitlements(now)
	if !ok || got.Usage.Unlocks != 1 || got.Remaining.UnlockDaily != 2 {
		t.Fatalf("already=true should not decrement quota, got %+v", got)
	}

	c.recordUnlockUsage(now, false, false)
	got, _ = c.getCachedEntitlements(now)
	if got.Usage.Unlocks != 2 || got.Remaining.UnlockDaily != 1 {
		t.Fatalf("first unlock should decrement normal quota, got %+v", got)
	}

	// Reserve=1 blocks automatic unlock (enforceReserve=true) when remaining==1,
	// while manual unlock (enforceReserve=false) is still allowed.
	allowedAuto, reason, _, _, _ := c.checkDailyUnlockQuota(now, false, 1, true)
	if allowedAuto || !strings.Contains(reason, "每日预留保护") {
		t.Fatalf("expected reserve protection to block auto unlock, allowed=%v reason=%q", allowedAuto, reason)
	}
	allowedManual, _, remManual, _, _ := c.checkDailyUnlockQuota(now, false, 1, false)
	if !allowedManual || remManual != 1 {
		t.Fatalf("expected manual unlock to bypass reserve, allowed=%v rem=%d", allowedManual, remManual)
	}

	// Big package unlock consumes both normal and big_package quota and marks both exhausted.
	c.recordUnlockUsage(now, true, false)
	allowedBP, _, _, _, _ := c.checkDailyUnlockQuota(now, true, 0, false)
	if allowedBP {
		t.Fatalf("expected exhausted big package quota to block unlock")
	}

	// Next day in Asia/Shanghai resets cached exhaustion automatically.
	nextDay := time.Date(2026, 12, 22, 0, 5, 0, 0, loc)
	if _, ok := c.getCachedEntitlements(nextDay); ok {
		t.Fatalf("expected stale previous-day entitlements cache to expire on midnight rollover")
	}
	allowedNextDay, _, _, _, hasQuota := c.checkDailyUnlockQuota(nextDay, true, 1, true)
	if !allowedNextDay || hasQuota {
		t.Fatalf("expected next day to clear exhaustion markers, allowed=%v hasQuota=%v", allowedNextDay, hasQuota)
	}
}

func TestMultiAccountQuotaSelectionReserveAndBigPackage(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 500, 500)

	today := shanghaiDateKey(time.Now())
	mock.customHandler = func(w http.ResponseWriter, r *http.Request, email string) bool {
		if r.URL.Path == "/api/portal/me/entitlements" {
			switch email {
			case "a@example.com":
				// Account A: 1 normal remaining, 0 big-package remaining
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "ok",
					"entitlements": map[string]any{
						"membership": "none",
						"growth":     map[string]any{"level": 1, "name": "萌新"},
						"benefits":   map[string]any{"unlock_daily": 5, "big_package_daily": 1, "api_daily": 50},
						"usage":      map[string]any{"date": today, "unlocks": 4, "big_package_unlocks": 1},
						"remaining":  map[string]any{"unlock_daily": 1, "big_package_daily": 0, "api_daily": 40},
					},
				})
				return true
			case "b@example.com":
				// Account B: 5 normal remaining, 1 big-package remaining
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "ok",
					"entitlements": map[string]any{
						"membership": "member",
						"growth":     map[string]any{"level": 3, "name": "资深"},
						"benefits":   map[string]any{"unlock_daily": 5, "big_package_daily": 1, "api_daily": 100},
						"usage":      map[string]any{"date": today, "unlocks": 0, "big_package_unlocks": 0},
						"remaining":  map[string]any{"unlock_daily": 5, "big_package_daily": 1, "api_daily": 100},
					},
				})
				return true
			}
		}
		return false
	}

	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "pa", "b@example.com|pb", map[string]any{
		"auto_unlock_paid":         true,
		"daily_unlock_reserve":     1,
		"daily_point_budget":       0,
		"min_points_reserve":       0,
		"max_unlock_cost_per_item": 0,
	})
	ctx := context.Background()

	// Automatic unlock with daily_unlock_reserve=1 skips A (remaining=1 <= reserve=1) and picks B.
	if _, err := inst.FetchSourcePayload(ctx, vfsplugin.SourcePayloadRequest{
		ExternalID:      "dian115:7002:1001",
		AllowPaidUnlock: false,
	}); err != nil {
		t.Fatalf("auto free unlock failed: %v", err)
	}
	mock.mu.Lock()
	order1 := append([]string(nil), mock.unlockOrder...)
	mock.mu.Unlock()
	if len(order1) != 1 || order1[0] != "b@example.com" {
		t.Fatalf("expected auto unlock to skip A due to reserve and pick B, got %v", order1)
	}

	// Big package manual unlock skips A (big_package_daily remaining=0) and picks B.
	resp, err := inst.ExecuteAction(ctx, "unlock_share", map[string]any{
		"share_id":       7001,
		"resource_id":    528427,
		"is_big_package": true,
	})
	if err != nil {
		t.Fatalf("big package unlock_share failed: %v", err)
	}
	if resp.Data["account_key"] != "b@example.com" {
		t.Fatalf("expected big package unlock to select b@example.com, got %v", resp.Data["account_key"])
	}

	// Automatic subscription refuses a share remembered as IsBigPackage=true.
	inst.rememberSharesWithKind([]portalShare{{
		ID:         7099,
		ResourceID: 528427,
		Status:     "active",
		ShareKind:  "115",
		UnlockCost: 0,
	}}, 528427, true)
	if _, err := inst.FetchSourcePayload(ctx, vfsplugin.SourcePayloadRequest{
		ExternalID:      "dian115:7099:528427",
		AllowPaidUnlock: false,
	}); err == nil || !strings.Contains(err.Error(), "大包专区") {
		t.Fatalf("expected automatic subscription to reject big package share, got %v", err)
	}
}

func TestUnlockSafeFailoverAndNoFailoverOnServerError(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 500, 500)

	var mu sync.Mutex
	failModeA := "daily_limit"
	attempted := []string{}

	mock.customHandler = func(w http.ResponseWriter, r *http.Request, email string) bool {
		if r.URL.Path != "/api/portal/unlock" {
			return false
		}
		mu.Lock()
		mode := failModeA
		attempted = append(attempted, email)
		mu.Unlock()

		if email == "a@example.com" {
			switch mode {
			case "daily_limit":
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "unlock_daily_limit",
					"msg":  "今日解锁次数已达上限",
				})
				return true
			case "server_500":
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "internal_error",
					"msg":  "上游服务异常",
				})
				return true
			}
		}
		return false
	}

	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "pa", "b@example.com|pb", map[string]any{
		"auto_unlock_paid":         true,
		"daily_point_budget":       0,
		"min_points_reserve":       0,
		"max_unlock_cost_per_item": 0,
	})
	ctx := context.Background()

	// Case 1: unlock_daily_limit on A safely fails over to B and marks A exhausted today.
	res, err := inst.ExecuteAction(ctx, "unlock_share", map[string]any{
		"share_id":    7001,
		"resource_id": 1001,
	})
	if err != nil {
		t.Fatalf("expected safe failover from A to B on unlock_daily_limit, got err: %v", err)
	}
	if res.Data["account_key"] != "b@example.com" {
		t.Fatalf("expected failover winner b@example.com, got %v", res.Data["account_key"])
	}
	mu.Lock()
	gotAttempts1 := append([]string(nil), attempted...)
	attempted = nil
	failModeA = "server_500"
	mu.Unlock()
	if strings.Join(gotAttempts1, ",") != "a@example.com,b@example.com" {
		t.Fatalf("expected attempts [a, b], got %v", gotAttempts1)
	}
	// Verify A is now marked exhausted so checkDailyUnlockQuota blocks A.
	accA, _ := inst.pool.find("a@example.com")
	if allowed, _, _, _, _ := accA.Client.checkDailyUnlockQuota(inst.client.now(), false, 0, false); allowed {
		t.Fatalf("expected account A to be marked exhausted after unlock_daily_limit")
	}

	// Reset A exhaustion and force an ambiguous HTTP 500 error: MUST NOT fail over to B!
	accA.Client.entitlementsMu.Lock()
	accA.Client.dailyUnlockExhaustedDate = ""
	accA.Client.entitlementsMu.Unlock()
	if _, err := inst.ExecuteAction(ctx, "unlock_share", map[string]any{
		"share_id":    7004,
		"resource_id": 1001,
		"account":     "a@example.com",
	}); err == nil {
		t.Fatalf("expected HTTP 500 error to fail without failover")
	}
	mu.Lock()
	gotAttempts2 := append([]string(nil), attempted...)
	mu.Unlock()
	if strings.Join(gotAttempts2, ",") != "a@example.com" {
		t.Fatalf("ambiguous HTTP 500 must NOT fail over to other account, got attempts %v", gotAttempts2)
	}
}

func TestBigPackagesCollectionsAndEntitlementsActions(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 300, 900)

	today := shanghaiDateKey(time.Now())
	var lastBigPkgQuery, lastDetailKey, lastColListQuery string

	mock.customHandler = func(w http.ResponseWriter, r *http.Request, email string) bool {
		switch r.URL.Path {
		case "/api/portal/me/entitlements":
			if email == "a@example.com" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "ok",
					"entitlements": map[string]any{
						"membership": "permanent",
						"growth":     map[string]any{"level": 5, "name": "元老", "elder": true},
						"benefits":   map[string]any{"unlock_daily": -1, "big_package_daily": 2, "api_daily": -1},
						"usage":      map[string]any{"date": today, "unlocks": 3, "big_package_unlocks": 0},
						"remaining":  map[string]any{"unlock_daily": -1, "big_package_daily": 2, "api_daily": -1},
						"resets_at":  "2026-12-22T00:00:00+08:00",
					},
				})
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "ok",
				"entitlements": map[string]any{
					"membership": "none",
					"growth":     map[string]any{"level": 1, "name": "Lv.1"},
					"benefits":   map[string]any{"unlock_daily": 10, "big_package_daily": 1, "api_daily": 100},
					"usage":      map[string]any{"date": today, "unlocks": 2, "big_package_unlocks": 1},
					"remaining":  map[string]any{"unlock_daily": 8, "big_package_daily": 0, "api_daily": 90},
				},
			})
			return true

		case "/api/portal/resources":
			lastBigPkgQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":  "ok",
				"total": 1,
				"page":  1,
				"size":  16,
				"items": []map[string]any{
					{
						"has_chn_sub":     true,
						"has_user_shares": true,
						"is_unlocked":     false,
						"max_size_bytes":  322122547200,
						"max_size_human":  "300.00 GB",
						"min_unlock_cost": 80,
						"share_count":     2,
						"resource": map[string]any{
							"id":           528427,
							"kind":         "big_package",
							"title":        "漫威电影宇宙全集 4K",
							"description":  "全系列典藏合集",
							"unlock_cost":  80,
							"unlock_count": 12,
							"view_count":   120,
						},
					},
				},
			})
			return true

		case "/api/portal/resource-detail":
			lastDetailKey = r.URL.Query().Get("key")
			if lastDetailKey == resourceByIDKey(528427) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "ok",
					"resource": map[string]any{
						"id":                  528427,
						"kind":                "big_package",
						"title":               "漫威电影宇宙全集 4K",
						"default_unlock_cost": 80,
					},
					"shares": []map[string]any{
						{
							"id":                   9101,
							"resource_id":          528427,
							"status":               "active",
							"share_kind":           "115",
							"unlock_cost":          80,
							"is_unlocked":          false,
							"total_size_bytes":     322122547200,
							"total_size_human":     "300.00 GB",
							"has_chinese_subtitle": true,
							"tag_decoded":          map[string]any{"resolution": "2160p", "chn_sub": true},
							"sharer":               map[string]any{"nickname": "官方合集", "is_official": true},
						},
					},
				})
				return true
			}
			return false

		case "/api/portal/collections":
			lastColListQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":  "ok",
				"total": 1,
				"page":  1,
				"size":  30,
				"items": []map[string]any{
					{
						"id":             15,
						"title":          "诺兰经典合集",
						"description":    "高分科幻电影与剧集",
						"item_count":     3,
						"unlock_count":   50,
						"follower_count": 20,
						"owner_nickname": "影单达人",
					},
				},
			})
			return true

		case "/api/portal/collections/15":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "ok",
				"collection": map[string]any{
					"id":             15,
					"title":          "诺兰经典合集",
					"description":    "高分科幻电影与剧集",
					"item_count":     3,
					"owner_nickname": "影单达人",
				},
			})
			return true

		case "/api/portal/collections/15/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "ok",
				"items": []map[string]any{
					{
						"item_id":        1,
						"position":       1,
						"resource_id":    1001,
						"tmdb_id":        27205,
						"media_type":     "movie",
						"resource_title": "盗梦空间",
						"resource_year":  2010,
						"share_id":       7001,
						"share_kind":     "115",
						"unlock_cost":    8,
						"status":         "active",
						"size_human":     "40 GB",
					},
					{
						"item_id":        2,
						"position":       2,
						"resource_id":    1001,
						"tmdb_id":        27205,
						"media_type":     "movie",
						"resource_title": "盗梦空间",
						"resource_year":  2010,
						"share_id":       7002,
						"share_kind":     "115",
						"unlock_cost":    0,
						"status":         "active",
						"size_human":     "15 GB",
					},
					{
						"item_id":        3,
						"position":       3,
						"resource_id":    2002,
						"tmdb_id":        1396,
						"media_type":     "tv",
						"resource_title": "绝命毒师",
						"resource_year":  2008,
						"season":         1,
						"seasons":        []int{1, 2},
						"share_id":       8001,
						"share_kind":     "115",
						"unlock_cost":    10,
						"status":         "active",
						"size_human":     "120 GB",
					},
				},
			})
			return true
		}
		return false
	}

	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "pa", "b@example.com|pb", nil)
	ctx := context.Background()

	// 1. entitlements action aggregates unlimited normal quota + finite big-package quota.
	entResp, err := inst.ExecuteAction(ctx, "entitlements", map[string]any{"force": true})
	if err != nil {
		t.Fatalf("entitlements action failed: %v", err)
	}
	if entResp.Data["has_unlimited_unlock"] != true {
		t.Fatalf("expected has_unlimited_unlock=true, got %v", entResp.Data["has_unlimited_unlock"])
	}
	if entResp.Data["total_big_package_remaining"] != 2 || entResp.Data["total_big_package_limit"] != 3 {
		t.Fatalf("unexpected big package totals: rem=%v limit=%v", entResp.Data["total_big_package_remaining"], entResp.Data["total_big_package_limit"])
	}
	if entResp.Data["total_points"] != 1200 {
		t.Fatalf("expected total_points=1200, got %v", entResp.Data["total_points"])
	}

	// 2. list_big_packages sends expected query filters.
	bpList, err := inst.ExecuteAction(ctx, "list_big_packages", map[string]any{
		"q":              "漫威",
		"cost_range":     "40-99",
		"size_range":     "100-500",
		"published_days": 30,
		"unlock_state":   "locked",
		"sort":           "hot",
	})
	if err != nil {
		t.Fatalf("list_big_packages failed: %v", err)
	}
	for _, wantSub := range []string{"kind=big_package", "min_cost=40", "max_cost=99", "min_size_gb=100", "published_days=30", "unlock_state=locked", "sort=hot"} {
		if !strings.Contains(lastBigPkgQuery, wantSub) {
			t.Fatalf("big package query %q missing %q", lastBigPkgQuery, wantSub)
		}
	}
	if bpList.Data["total"] != 1 {
		t.Fatalf("expected total=1, got %v", bpList.Data["total"])
	}

	// 3. big_package_detail uses resourceByIDKey and marks shares as big package.
	bpDetail, err := inst.ExecuteAction(ctx, "big_package_detail", map[string]any{"resource_id": 528427})
	if err != nil {
		t.Fatalf("big_package_detail failed: %v", err)
	}
	if lastDetailKey != resourceByIDKey(528427) {
		t.Fatalf("expected detail key %q, got %q", resourceByIDKey(528427), lastDetailKey)
	}
	shares, ok := bpDetail.Data["shares"].([]map[string]any)
	if !ok || len(shares) != 1 || shares[0]["sharer_nickname"] != "官方合集" || shares[0]["is_big_package"] != true {
		t.Fatalf("unexpected big package detail shares: %#v", bpDetail.Data["shares"])
	}

	// 4. list_collections & collection_detail deduplicates TMDB media_summary.
	colList, err := inst.ExecuteAction(ctx, "list_collections", map[string]any{
		"q":            "诺兰",
		"items_range":  "1-9",
		"updated_days": 7,
		"sort":         "popular",
	})
	if err != nil {
		t.Fatalf("list_collections failed: %v", err)
	}
	for _, wantSub := range []string{"min_items=1", "max_items=9", "updated_days=7", "sort=popular"} {
		if !strings.Contains(lastColListQuery, wantSub) {
			t.Fatalf("collection query %q missing %q", lastColListQuery, wantSub)
		}
	}
	if colList.Data["total"] != 1 {
		t.Fatalf("expected collection total=1, got %v", colList.Data["total"])
	}

	colDetail, err := inst.ExecuteAction(ctx, "collection_detail", map[string]any{"collection_id": 15})
	if err != nil {
		t.Fatalf("collection_detail failed: %v", err)
	}
	mediaSummary, ok := colDetail.Data["media_summary"].([]map[string]any)
	if !ok || len(mediaSummary) != 2 {
		t.Fatalf("expected 2 deduplicated TMDB media items, got %#v", colDetail.Data["media_summary"])
	}
	if mediaSummary[0]["tmdb_id"] != 27205 || mediaSummary[0]["share_count"] != 2 || mediaSummary[0]["min_unlock_cost"] != 0 {
		t.Fatalf("unexpected deduped movie summary: %#v", mediaSummary[0])
	}
	if mediaSummary[1]["tmdb_id"] != 1396 || mediaSummary[1]["media_type"] != "tv" {
		t.Fatalf("unexpected tv summary: %#v", mediaSummary[1])
	}

	// 5. DiagnoseSource & Manifest expose new actions and quota metrics.
	diag, err := inst.DiagnoseSource(ctx)
	if err != nil || !diag.OK {
		t.Fatalf("DiagnoseSource failed: diag=%+v err=%v", diag, err)
	}
	foundBudgetQuota := false
	for _, ch := range diag.Checks {
		if ch.Name == "budget" && strings.Contains(ch.Message, "号池今日解锁余 不限") && strings.Contains(ch.Message, "大包余 2/3") {
			foundBudgetQuota = true
		}
	}
	if !foundBudgetQuota {
		t.Fatalf("DiagnoseSource budget check missing quota summary: %+v", diag.Checks)
	}
	manifest := (&Dian115Plugin{}).Manifest()
	if manifest.Version != "0.4.0" {
		t.Fatalf("expected manifest version 0.4.0, got %q", manifest.Version)
	}
	wantActions := map[string]bool{
		"entitlements":       false,
		"list_big_packages":  false,
		"big_package_detail": false,
		"list_collections":   false,
		"collection_detail":  false,
		"unlock_share":       false,
	}
	for _, a := range manifest.Actions {
		if _, ok := wantActions[a.ID]; ok {
			wantActions[a.ID] = true
		}
	}
	for name, seen := range wantActions {
		if !seen {
			t.Fatalf("manifest missing action %q", name)
		}
	}
}
