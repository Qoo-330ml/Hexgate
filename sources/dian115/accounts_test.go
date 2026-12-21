package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func setupMultiAccountMock(mock *mockPortalServer, pointsA, pointsB int) {
	mock.validUsers["a@example.com"] = "pa"
	mock.validUsers["b@example.com"] = "pb"
	mock.tokensByEmail = map[string]string{
		"a@example.com": "tok-a",
		"b@example.com": "tok-b",
	}
	mock.pointsByEmail = map[string]int{
		"a@example.com": pointsA,
		"b@example.com": pointsB,
	}
	mock.signedInByEmail = map[string]bool{}
}

func buildMultiAccountTestInstance(t *testing.T, srvURL, primaryEmail, primaryPassword, accounts string, extra map[string]any) *dian115Instance {
	t.Helper()
	p := &Dian115Plugin{}
	p.SetStateDir(t.TempDir())
	merged := make(map[string]any, len(extra)+1)
	for k, v := range extra {
		merged[k] = v
	}
	merged["accounts"] = accounts
	raw, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:       "dian115-multi",
		Name:     "颠影多账号",
		Type:     "dian115",
		BaseURL:  srvURL,
		Username: primaryEmail,
		Password: primaryPassword,
		Extra:    merged,
	})
	if err != nil {
		t.Fatalf("BuildInstance multi failed: %v", err)
	}
	inst := raw.(*dian115Instance)
	for _, acc := range inst.accountList() {
		acc.Client.minInterval = 0
	}
	t.Cleanup(func() { _ = inst.Close() })
	return inst
}

func TestParseExtraAccountLines(t *testing.T) {
	raw := "# 注释行\n a@example.com | pw1 \nb@example.com|pw2|portal_token=tokB\nc@example.com|pw3｜Cookie: portal_token=tokC\n\nd@example.com||cookie-only\n"
	specs, err := parseExtraAccountLines(raw)
	if err != nil {
		t.Fatalf("parseExtraAccountLines failed: %v", err)
	}
	if len(specs) != 4 {
		t.Fatalf("expected 4 specs, got %d: %+v", len(specs), specs)
	}
	if specs[0].Email != "a@example.com" || specs[0].Password != "pw1" || specs[0].Token != "" {
		t.Fatalf("unexpected spec[0]: %+v", specs[0])
	}
	if specs[1].Email != "b@example.com" || specs[1].Password != "pw2" || specs[1].Token != "portal_token=tokB" {
		t.Fatalf("unexpected spec[1]: %+v", specs[1])
	}
	if specs[2].Email != "c@example.com" || specs[2].Password != "pw3" || !strings.Contains(specs[2].Token, "portal_token=tokC") {
		t.Fatalf("unexpected spec[2]: %+v", specs[2])
	}
	if specs[3].Email != "d@example.com" || specs[3].Password != "" || specs[3].Token != "cookie-only" {
		t.Fatalf("unexpected spec[3]: %+v", specs[3])
	}

	for _, bad := range []string{"only-one-field", "a@example.com|", "|cookie-only"} {
		if _, err := parseExtraAccountLines(bad); err == nil {
			t.Fatalf("expected parse error for %q", bad)
		}
	}
}

func TestDian115MultiAccountBuildDedupeAndValidation(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 500, 600)

	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "pa", "b@example.com|pb\na@example.com|pa\n# 注释\n", nil)
	if inst.pool.count() != 2 {
		t.Fatalf("expected 2 deduped accounts, got %d", inst.pool.count())
	}
	accounts := inst.pool.all()
	if !accounts[0].IsPrimary || accounts[0].Key != "a@example.com" || accounts[0].Label != "a@example.com" {
		t.Fatalf("unexpected primary account: %+v", accounts[0])
	}
	if accounts[1].IsPrimary || accounts[1].Key != "b@example.com" || accounts[1].Email != "b@example.com" {
		t.Fatalf("unexpected secondary account: %+v", accounts[1])
	}
	if inst.client != accounts[0].Client {
		t.Fatalf("inst.client must remain the primary account client")
	}

	p := &Dian115Plugin{}
	p.SetStateDir(t.TempDir())
	_, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:       "dian115-bad-accounts",
		Name:     "坏账号格式",
		Type:     "dian115",
		BaseURL:  srv.URL,
		Username: "a@example.com",
		Password: "pa",
		Extra:    map[string]any{"accounts": "bad-line-without-separator"},
	})
	if err == nil || !strings.Contains(err.Error(), "多账号列表格式错误") {
		t.Fatalf("expected multi-account parse error, got %v", err)
	}
}

func TestDian115MultiAccountUnlockLoadBalancing(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 500, 500)

	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "pa", "b@example.com|pb", map[string]any{
		"auto_unlock_paid":         true,
		"daily_point_budget":       0,
		"min_points_reserve":       0,
		"max_unlock_cost_per_item": 0,
	})
	ctx := context.Background()
	for _, shareID := range []string{"7001", "7002", "7003", "7004"} {
		if _, err := inst.FetchSourcePayload(ctx, vfsplugin.SourcePayloadRequest{
			ExternalID:      "dian115:" + shareID + ":1001",
			AllowPaidUnlock: true,
		}); err != nil {
			t.Fatalf("unlock %s failed: %v", shareID, err)
		}
	}
	mock.mu.Lock()
	order := append([]string(nil), mock.unlockOrder...)
	mock.mu.Unlock()
	want := []string{"a@example.com", "b@example.com", "a@example.com", "b@example.com"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("expected alternating load balancing %v, got %v", want, order)
	}
	now := inst.client.now()
	if got := inst.store.AccountTodayUnlocks("a@example.com", now); got != 2 {
		t.Fatalf("expected account a today unlocks=2, got %d", got)
	}
	if got := inst.store.AccountTodayUnlocks("b@example.com", now); got != 2 {
		t.Fatalf("expected account b today unlocks=2, got %d", got)
	}
}

func TestDian115MultiAccountUnlockRespectsReserveAndCooldown(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 10, 999)

	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "pa", "b@example.com|pb", map[string]any{
		"auto_unlock_paid":         true,
		"daily_point_budget":       0,
		"min_points_reserve":       50,
		"max_unlock_cost_per_item": 0,
	})
	ctx := context.Background()
	// Refresh lastKnownPoints on both accounts.
	for _, acc := range inst.accountList() {
		if _, err := acc.Client.GetMe(ctx); err != nil {
			t.Fatalf("GetMe %s failed: %v", acc.Key, err)
		}
	}
	inst.rememberShares([]portalShare{{
		ID:         flexInt64(8101),
		ResourceID: flexInt64(1001),
		Status:     flexString("active"),
		ShareKind:  flexString("115"),
		UnlockCost: flexInt(8),
	}}, 1001)

	if _, err := inst.FetchSourcePayload(ctx, vfsplugin.SourcePayloadRequest{
		ExternalID:      "dian115:8101:1001",
		AllowPaidUnlock: false,
	}); err != nil {
		t.Fatalf("expected unlock via high-balance account b, got %v", err)
	}
	mock.mu.Lock()
	order := append([]string(nil), mock.unlockOrder...)
	mock.mu.Unlock()
	if len(order) != 1 || order[0] != "b@example.com" {
		t.Fatalf("expected low-reserve account a to be skipped and b chosen, got %v", order)
	}

	// Now both accounts are below reserve -> unlock must be blocked with a clear reason.
	mock.mu.Lock()
	mock.pointsByEmail["a@example.com"] = 5
	mock.pointsByEmail["b@example.com"] = 5
	mock.mu.Unlock()
	for _, acc := range inst.accountList() {
		if _, err := acc.Client.GetMe(ctx); err != nil {
			t.Fatalf("GetMe refresh %s failed: %v", acc.Key, err)
		}
	}
	inst.rememberShares([]portalShare{{
		ID:         flexInt64(8102),
		ResourceID: flexInt64(1001),
		Status:     flexString("active"),
		ShareKind:  flexString("115"),
		UnlockCost: flexInt(8),
	}}, 1001)
	_, err := inst.FetchSourcePayload(ctx, vfsplugin.SourcePayloadRequest{
		ExternalID:      "dian115:8102:1001",
		AllowPaidUnlock: false,
	})
	if err == nil || (!strings.Contains(err.Error(), "保底保留积分") && !strings.Contains(err.Error(), "没有可用")) {
		t.Fatalf("expected reserve-blocked error, got %v", err)
	}

	// Cooldown on one account should make selection pick the other healthy account.
	mock.mu.Lock()
	mock.pointsByEmail["a@example.com"] = 999
	mock.pointsByEmail["b@example.com"] = 999
	mock.mu.Unlock()
	for _, acc := range inst.accountList() {
		if _, err := acc.Client.GetMe(ctx); err != nil {
			t.Fatalf("GetMe refresh %s failed: %v", acc.Key, err)
		}
	}
	var accountA *dian115Account
	for _, acc := range inst.accountList() {
		if acc.Key == "a@example.com" {
			accountA = acc
		}
	}
	if accountA == nil {
		t.Fatalf("account a not found")
	}
	accountA.Client.triggerRiskCooldown("测试风控冷却")
	inst.rememberShares([]portalShare{{
		ID:         flexInt64(8103),
		ResourceID: flexInt64(1001),
		Status:     flexString("active"),
		ShareKind:  flexString("115"),
		UnlockCost: flexInt(8),
	}}, 1001)
	if _, err := inst.FetchSourcePayload(ctx, vfsplugin.SourcePayloadRequest{
		ExternalID:      "dian115:8103:1001",
		AllowPaidUnlock: false,
	}); err != nil {
		t.Fatalf("expected unlock via non-cooldown account b, got %v", err)
	}
	mock.mu.Lock()
	order = append([]string(nil), mock.unlockOrder...)
	mock.mu.Unlock()
	if len(order) != 2 || order[1] != "b@example.com" {
		t.Fatalf("expected unlock 8103 to use account b while a is cooling down, got %v", order)
	}
}

func TestDian115MultiAccountCheckinAccountInfoAndRelogin(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 100, 200)

	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "pa", "b@example.com|pb", map[string]any{
		"signin_mode": "normal",
	})
	ctx := context.Background()

	act1, err := inst.ExecuteAction(ctx, "checkin", map[string]any{"skip_if_done_today": true})
	if err != nil || !act1.OK {
		t.Fatalf("multi checkin failed: %+v err=%v", act1, err)
	}
	if act1.Data["signed_count"] != 2 || act1.Data["failed_count"] != 0 {
		t.Fatalf("expected 2 signed accounts, got %+v", act1.Data)
	}
	if act1.Data["points_delta"] != 20 || act1.Data["points_balance"] != 320 {
		t.Fatalf("expected total delta=20 balance=320, got %+v", act1.Data)
	}
	if act1.Data["already_signed"] != false || act1.Data["skipped_local"] != false {
		t.Fatalf("expected fresh multi checkin flags, got %+v", act1.Data)
	}
	acctList, ok := act1.Data["accounts"].([]map[string]any)
	if !ok || len(acctList) != 2 {
		t.Fatalf("expected 2 account entries, got %+v", act1.Data["accounts"])
	}
	mock.mu.Lock()
	signinA := mock.signinCountsByEmail["a@example.com"]
	signinB := mock.signinCountsByEmail["b@example.com"]
	mock.mu.Unlock()
	if signinA != 1 || signinB != 1 {
		t.Fatalf("expected 1 remote signin per account, got a=%d b=%d", signinA, signinB)
	}

	// Second run with skip_if_done_today hits per-account local state for both accounts.
	act2, err := inst.ExecuteAction(ctx, "checkin", map[string]any{"skip_if_done_today": true})
	if err != nil || !act2.OK {
		t.Fatalf("multi checkin skip failed: %+v err=%v", act2, err)
	}
	if act2.Data["already_signed"] != true || act2.Data["skipped_local"] != true {
		t.Fatalf("expected all accounts skipped locally, got %+v", act2.Data)
	}
	mock.mu.Lock()
	if mock.signinCountsByEmail["a@example.com"] != 1 || mock.signinCountsByEmail["b@example.com"] != 1 {
		mock.mu.Unlock()
		t.Fatalf("expected no new remote signin calls on skipped run, got %+v", mock.signinCountsByEmail)
	}
	mock.mu.Unlock()

	// Targeting a single account via params.account returns single-account style data.
	act3, err := inst.ExecuteAction(ctx, "checkin", map[string]any{"account": "b@example.com"})
	if err != nil || !act3.OK || act3.Data["already_signed"] != true {
		t.Fatalf("expected single-account targeted checkin already_signed, got %+v err=%v", act3, err)
	}

	info, err := inst.ExecuteAction(ctx, "account_info", nil)
	if err != nil || !info.OK {
		t.Fatalf("multi account_info failed: %+v err=%v", info, err)
	}
	if info.Data["account_count"] != 2 || info.Data["points"] != 320 {
		t.Fatalf("expected account_count=2 and total points=320, got %+v", info.Data)
	}
	infoAccounts, ok := info.Data["accounts"].([]map[string]any)
	if !ok || len(infoAccounts) != 2 {
		t.Fatalf("expected 2 account info entries, got %+v", info.Data["accounts"])
	}

	mock.mu.Lock()
	loginsBefore := mock.loginCalls
	mock.mu.Unlock()
	reloginResp, err := inst.ExecuteAction(ctx, "relogin", nil)
	if err != nil || !reloginResp.OK {
		t.Fatalf("multi relogin failed: %+v err=%v", reloginResp, err)
	}
	mock.mu.Lock()
	loginsAfter := mock.loginCalls
	mock.mu.Unlock()
	if loginsAfter-loginsBefore != 2 {
		t.Fatalf("expected 2 relogin attempts, got %d", loginsAfter-loginsBefore)
	}
	reloginAccounts, ok := reloginResp.Data["accounts"].([]map[string]any)
	if !ok || len(reloginAccounts) != 2 || reloginResp.Data["points"] != 320 {
		t.Fatalf("unexpected relogin response data: %+v", reloginResp.Data)
	}
}

func TestDian115MultiAccountDiagnoseAndSearchFallback(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()
	setupMultiAccountMock(mock, 111, 222)

	// Primary account has a wrong password; secondary account is healthy.
	inst := buildMultiAccountTestInstance(t, srv.URL, "a@example.com", "wrong-pa", "b@example.com|pb", nil)
	ctx := context.Background()

	diag, err := inst.DiagnoseSource(ctx)
	if err != nil || !diag.OK {
		t.Fatalf("DiagnoseSource with one healthy account should be OK: %+v err=%v", diag, err)
	}
	if !strings.Contains(diag.Message, "1/2 个账号可用") || !strings.Contains(diag.Message, "222") {
		t.Fatalf("unexpected multi diagnose message: %q", diag.Message)
	}
	foundAccount1Fail, foundAccount2OK := false, false
	for _, chk := range diag.Checks {
		if chk.Name == "account_1" && !chk.OK {
			foundAccount1Fail = true
		}
		if chk.Name == "account_2" && chk.OK {
			foundAccount2OK = true
		}
	}
	if !foundAccount1Fail || !foundAccount2OK {
		t.Fatalf("expected account_1 failed and account_2 ok checks, got %+v", diag.Checks)
	}
	if err := inst.LoginCheck(ctx); err != nil {
		t.Fatalf("LoginCheck should succeed when secondary account is healthy, got %v", err)
	}

	// Read-only search must fall back to the healthy account when primary auth fails.
	res, err := inst.SearchSources(ctx, vfsplugin.SourceSearchRequest{TMDBID: 27205, Kind: "movie"})
	if err != nil {
		t.Fatalf("SearchSources fallback failed: %v", err)
	}
	if len(res.Items) == 0 {
		t.Fatalf("expected items from fallback account, got empty")
	}
}

func TestStateStorePerAccountTokensCheckinAndUnlockStats(t *testing.T) {
	dir := t.TempDir()
	store := newStateStore(dir, "multi-store")
	store.SaveAuthTokenFor("a@example.com", "tok-a")
	store.SaveAuthTokenFor("b@example.com", "tok-b")
	if got := store.GetSavedAuthTokenFor("a@example.com"); got != "tok-a" {
		t.Fatalf("token a = %q", got)
	}
	if got := store.GetSavedAuthTokenFor("b@example.com"); got != "tok-b" {
		t.Fatalf("token b = %q", got)
	}
	store.ClearAuthTokenFor("a@example.com")
	if got := store.GetSavedAuthTokenFor("a@example.com"); got != "" {
		t.Fatalf("expected cleared token a, got %q", got)
	}
	if got := store.GetSavedAuthTokenFor("b@example.com"); got != "tok-b" {
		t.Fatalf("clearing a must keep b token, got %q", got)
	}

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	store.SaveUnlocked(UnlockedShareRecord{ShareID: 1, Account: "a@example.com", URL: "https://x/1", CostPoints: 5}, now)
	store.SaveUnlocked(UnlockedShareRecord{ShareID: 2, Account: "b@example.com", URL: "https://x/2", CostPoints: 7}, now)
	store.SaveUnlocked(UnlockedShareRecord{ShareID: 3, Account: "a@example.com", URL: "https://x/3", CostPoints: 0}, now)
	if got := store.AccountTodayUnlocks("a@example.com", now); got != 2 {
		t.Fatalf("expected a unlocks=2, got %d", got)
	}
	if got := store.AccountTodayUnlocks("b@example.com", now); got != 1 {
		t.Fatalf("expected b unlocks=1, got %d", got)
	}
	if got := store.TodaySpent(now); got != 12 {
		t.Fatalf("expected today spent=12, got %d", got)
	}
	store.SaveCheckinResultFor("a@example.com", "2026-12-21", "a ok")
	store.SaveCheckinResultFor("b@example.com", "2026-12-21", "b ok")
	if date, res := store.GetCheckinStateFor("a@example.com"); date != "2026-12-21" || res != "a ok" {
		t.Fatalf("unexpected a checkin state: %q %q", date, res)
	}
	if date, res := store.GetCheckinStateFor("b@example.com"); date != "2026-12-21" || res != "b ok" {
		t.Fatalf("unexpected b checkin state: %q %q", date, res)
	}

	// Reload from disk and verify per-account state persists.
	reloaded := newStateStore(dir, "multi-store")
	if got := reloaded.GetSavedAuthTokenFor("b@example.com"); got != "tok-b" {
		t.Fatalf("reloaded token b = %q", got)
	}
	if got := reloaded.AccountTodayUnlocks("a@example.com", now); got != 2 {
		t.Fatalf("reloaded a unlocks = %d", got)
	}
	if date, res := reloaded.GetCheckinStateFor("b@example.com"); date != "2026-12-21" || res != "b ok" {
		t.Fatalf("reloaded b checkin state: %q %q", date, res)
	}
}
