package economy

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type fakeEmby struct {
	mu       sync.Mutex
	disabled map[string]bool
	failNext bool
}

func newFakeEmby() *fakeEmby {
	return &fakeEmby{disabled: make(map[string]bool)}
}

func (f *fakeEmby) SetUserDisabled(_ context.Context, userID string, disabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return errors.New("emby unreachable")
	}
	f.disabled[userID] = disabled
	return nil
}

func (f *fakeEmby) isDisabled(userID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.disabled[userID]
}

func newTestEconomyEnv(t *testing.T) (*Service, *gorm.DB, *fakeEmby, *time.Time) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "economy_test.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := database.RepairCurrentSchema(db); err != nil {
		t.Fatalf("repair schema: %v", err)
	}

	fake := newFakeEmby()
	clock := time.Date(2026, 6, 10, 10, 0, 0, 0, time.Local)
	svc := NewService(ServiceDeps{
		DB:           db,
		EmbyClientFn: func() EmbyClient { return fake },
		NowFn:        func() time.Time { return clock },
		RandIntnFn:   func(n int) int { return 0 }, // deterministic minimum random value
	})
	return svc, db, fake, &clock
}

func TestLedgerAtomicityIdempotencyAndConcurrency(t *testing.T) {
	svc, _, _, _ := newTestEconomyEnv(t)
	ctx := context.Background()

	// Credit 100 with idempotency key; second call must be a no-op.
	tx1, applied1, err := svc.AdjustGranules(ctx, AdjustRequest{
		EmbyUserID:     "u1",
		EmbyUserName:   "alice",
		Delta:          100,
		Type:           TxTypeAirdrop,
		IdempotencyKey: "seed:u1",
		Note:           "initial",
	})
	if err != nil || !applied1 || tx1.BalanceAfter != 100 {
		t.Fatalf("initial credit failed: tx=%+v applied=%v err=%v", tx1, applied1, err)
	}
	tx2, applied2, err := svc.AdjustGranules(ctx, AdjustRequest{
		EmbyUserID:     "u1",
		EmbyUserName:   "alice",
		Delta:          100,
		Type:           TxTypeAirdrop,
		IdempotencyKey: "seed:u1",
		Note:           "duplicate",
	})
	if err != nil || applied2 || tx2.ID != tx1.ID {
		t.Fatalf("expected idempotent hit, got tx=%+v applied=%v err=%v", tx2, applied2, err)
	}

	// Concurrent debits of 40 each (10 goroutines): strictly 2 should succeed, leaving 20.
	var okCount int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, ok, err := svc.AdjustGranules(ctx, AdjustRequest{
				EmbyUserID:   "u1",
				EmbyUserName: "alice",
				Delta:        -40,
				Type:         TxTypeShopRedeem,
				Note:         "race",
			})
			if err == nil && ok {
				atomic.AddInt32(&okCount, 1)
			}
		}(i)
	}
	wg.Wait()

	if okCount != 2 {
		t.Fatalf("expected strictly 2 concurrent debits to succeed, got %d", okCount)
	}
	bal, _ := svc.GetUserBalance(ctx, "u1")
	if bal != 20 {
		t.Fatalf("expected remaining balance 20, got %d", bal)
	}

	// Clamp-to-zero clawback of -50 must leave 0 without error.
	wtx, applied, err := svc.AdjustGranules(ctx, AdjustRequest{
		EmbyUserID:       "u1",
		EmbyUserName:     "alice",
		Delta:            -50,
		Type:             TxTypeCashbackClawback,
		IdempotencyKey:   "claw:1",
		AllowClampToZero: true,
	})
	if err != nil || !applied || wtx.AmountGranules != -20 || wtx.BalanceAfter != 0 {
		t.Fatalf("clamp clawback unexpected: tx=%+v applied=%v err=%v", wtx, applied, err)
	}
}

func TestCheckinStreakVIPAndMilestones(t *testing.T) {
	svc, db, _, clock := newTestEconomyEnv(t)
	ctx := context.Background()

	// Create active VIP user (expires in 30 days).
	exp := clock.AddDate(0, 0, 30)
	_ = db.Create(&database.EmbyUserAccount{
		EmbyUserID:   "vip1",
		EmbyUserName: "bob",
		Enabled:      true,
		ExpiresAt:    &exp,
	}).Error

	// Day 1..7 consecutive check-ins. Default base_min=5, VIP 1.2x => 6/day, day 7 milestone +20 => 26.
	for day := 1; day <= 7; day++ {
		res, err := svc.Checkin(ctx, "vip1", "bob")
		if err != nil {
			t.Fatalf("day %d checkin failed: %v", day, err)
		}
		if res.Streak != day || !res.IsVIP {
			t.Fatalf("day %d unexpected streak/vip: %+v", day, res)
		}
		if day < 7 && res.TotalReward != 6 {
			t.Fatalf("day %d expected 6 (base 5 * 1.2), got %d", day, res.TotalReward)
		}
		if day == 7 && res.TotalReward != 26 {
			t.Fatalf("day 7 expected 26 (6 + 20 milestone), got %d", res.TotalReward)
		}
		// Duplicate same-day check-in must fail.
		if _, err := svc.Checkin(ctx, "vip1", "bob"); !errors.Is(err, ErrAlreadyCheckedIn) {
			t.Fatalf("day %d expected ErrAlreadyCheckedIn, got %v", day, err)
		}
		*clock = clock.AddDate(0, 0, 1)
	}

	// Skip 1 day -> streak resets to 1.
	*clock = clock.AddDate(0, 0, 1)
	res, err := svc.Checkin(ctx, "vip1", "bob")
	if err != nil || res.Streak != 1 {
		t.Fatalf("expected streak reset to 1 after gap, got %+v err=%v", res, err)
	}

	cal, err := svc.GetCheckinCalendar(ctx, "vip1", 7)
	if err != nil || !cal.CheckedInToday || cal.Streak != 1 || len(cal.Days) != 7 {
		t.Fatalf("unexpected calendar: %+v err=%v", cal, err)
	}
}

func TestShopRedeemAndTempPerkExpiryRollback(t *testing.T) {
	svc, db, _, clock := newTestEconomyEnv(t)
	ctx := context.Background()

	inserted, err := svc.SeedDefaultShopItems(ctx)
	if err != nil || inserted < 6 {
		t.Fatalf("seed shop items failed: inserted=%d err=%v", inserted, err)
	}

	// Create a group & group_trial shop item.
	_ = db.Create(&database.EmbyUserGroup{ID: "grp_vip", Name: "VIP线路"}).Error
	trialItem, err := svc.SaveShopItem(ctx, &database.PointsShopItem{
		Name:         "VIP 线路体验 3 天",
		ItemType:     ItemTypeGroupTrial,
		CostGranules: 50,
		DurationDays: 3,
		GroupID:      "grp_vip",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("create group trial item: %v", err)
	}

	// Seed user with 1000 points and 5 grace_deducted_days.
	past := clock.AddDate(0, 0, -5)
	_ = db.Create(&database.EmbyUserAccount{
		EmbyUserID:        "u2",
		EmbyUserName:      "carol",
		Enabled:           true,
		Granules:          1000,
		IPThreshold:       2,
		ExpiresAt:         &past,
		GraceDeductedDays: 5,
	}).Error

	// 1. Redeem 7d renew -> extends from now & clears grace_deducted_days.
	r1, err := svc.RedeemItem(ctx, "u2", "carol", "psi_renew_7d")
	if err != nil || r1.Status != RedeemStatusDone {
		t.Fatalf("redeem renew_7d failed: %+v err=%v", r1, err)
	}
	var acct database.EmbyUserAccount
	_ = db.Where("emby_user_id = ?", "u2").First(&acct).Error
	if acct.GraceDeductedDays != 0 || acct.ExpiresAt == nil || acct.ExpiresAt.Before(clock.AddDate(0, 0, 6)) {
		t.Fatalf("renew did not extend expiry or clear grace: %+v", acct)
	}

	// 2. Redeem temp IP boost (+1 for 7 days) & group trial (3 days).
	r2, err := svc.RedeemItem(ctx, "u2", "carol", "psi_ip_boost_7d")
	if err != nil || r2.Status != RedeemStatusActive {
		t.Fatalf("redeem ip_boost_temp failed: %+v err=%v", r2, err)
	}
	r3, err := svc.RedeemItem(ctx, "u2", "carol", trialItem.ID)
	if err != nil || r3.Status != RedeemStatusActive {
		t.Fatalf("redeem group_trial failed: %+v err=%v", r3, err)
	}
	_ = db.Where("emby_user_id = ?", "u2").First(&acct).Error
	if acct.IPThreshold != 3 {
		t.Fatalf("expected IPThreshold 3 after temp boost, got %d", acct.IPThreshold)
	}
	var memberCnt int64
	_ = db.Model(&database.EmbyUserGroupMember{}).Where("group_id = ? AND user_id = ?", "grp_vip", "u2").Count(&memberCnt).Error
	if memberCnt != 1 {
		t.Fatalf("expected user in grp_vip, count=%d", memberCnt)
	}

	// 3. Advance clock 4 days -> group_trial reverts, ip_boost_temp still active.
	*clock = clock.AddDate(0, 0, 4)
	sum := svc.RunGraceAndExpiryPass(ctx, *clock)
	if sum.TempPerksReverted != 1 {
		t.Fatalf("expected 1 temp perk reverted after 4 days, got %+v", sum)
	}
	_ = db.Model(&database.EmbyUserGroupMember{}).Where("group_id = ? AND user_id = ?", "grp_vip", "u2").Count(&memberCnt).Error
	if memberCnt != 0 {
		t.Fatalf("expected grp_vip membership reverted, count=%d", memberCnt)
	}

	// 4. Advance clock 4 more days -> ip_boost_temp reverts back to 2.
	*clock = clock.AddDate(0, 0, 4)
	sum = svc.RunGraceAndExpiryPass(ctx, *clock)
	if sum.TempPerksReverted != 1 {
		t.Fatalf("expected ip_boost_temp reverted, got %+v", sum)
	}
	_ = db.Where("emby_user_id = ?", "u2").First(&acct).Error
	if acct.IPThreshold != 2 {
		t.Fatalf("expected IPThreshold reverted to 2, got %d", acct.IPThreshold)
	}

	// 5. Redeem invite code -> creates EmbyInvite with InviterEmbyUserID = u2.
	r4, err := svc.RedeemItem(ctx, "u2", "carol", "psi_invite_code")
	if err != nil {
		t.Fatalf("redeem invite_code failed: %v", err)
	}
	var invCnt int64
	_ = db.Model(&database.EmbyInvite{}).Where("inviter_emby_user_id = ?", "u2").Count(&invCnt).Error
	if invCnt != 1 || r4.ItemType != ItemTypeInviteCode {
		t.Fatalf("expected EmbyInvite created with inviter=u2, count=%d", invCnt)
	}
}

func TestDailyGraceDeductionAutoBanAndStrictSelfUnban(t *testing.T) {
	svc, db, fake, clock := newTestEconomyEnv(t)
	ctx := context.Background()

	// Configure max_grace_days = 2, daily_grace_cost = 15, unban_cost = 50, unban_buffer_days = 3.
	cfg := DefaultSettings()
	cfg.MaxGraceDays = 2
	cfg.GraceWarnDay = 2
	cfg.DailyGraceCost = 15
	cfg.UnbanCost = 50
	cfg.UnbanBufferDays = 3
	if _, err := svc.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	past := clock.AddDate(0, 0, -2)
	_ = db.Create(&database.EmbyUserAccount{
		EmbyUserID:   "grace_u",
		EmbyUserName: "dave",
		Enabled:      true,
		ExpiresAt:    &past,
		Granules:     100, // enough for 2 grace days (30) + unban (50)
	}).Error

	// Day 1: deduct 15, grace_deducted_days = 1. Second run on SAME day must be idempotent!
	s1 := svc.RunGraceAndExpiryPass(ctx, *clock)
	s1Dup := svc.RunGraceAndExpiryPass(ctx, *clock)
	if s1.GraceDeducted != 1 || s1Dup.GraceDeducted != 0 {
		t.Fatalf("day 1 grace unexpected: s1=%+v dup=%+v", s1, s1Dup)
	}

	// Day 2: deduct 15, grace_deducted_days = 2 (hits GraceWarnDay).
	*clock = clock.AddDate(0, 0, 1)
	s2 := svc.RunGraceAndExpiryPass(ctx, *clock)
	if s2.GraceDeducted != 1 || s2.GraceWarned != 1 || s2.AutoBanned != 0 {
		t.Fatalf("day 2 grace unexpected: %+v", s2)
	}

	// Day 3: grace_deducted_days == MaxGraceDays (2) -> auto-ban!
	*clock = clock.AddDate(0, 0, 1)
	s3 := svc.RunGraceAndExpiryPass(ctx, *clock)
	if s3.AutoBanned != 1 || !fake.isDisabled("grace_u") {
		t.Fatalf("day 3 expected auto-ban, got %+v disabled=%v", s3, fake.isDisabled("grace_u"))
	}

	// SelfUnban succeeds for expired_grace_exhausted: deducts 50 (70 -> 20), re-enables Emby, resets grace, adds 3 days.
	unbanRes, err := svc.SelfUnban(ctx, "grace_u", "dave")
	if err != nil {
		t.Fatalf("SelfUnban failed: %v", err)
	}
	if unbanRes.BalanceAfter != 20 || unbanRes.BufferDays != 3 || fake.isDisabled("grace_u") {
		t.Fatalf("SelfUnban result unexpected: %+v disabled=%v", unbanRes, fake.isDisabled("grace_u"))
	}
	var acct database.EmbyUserAccount
	_ = db.Where("emby_user_id = ?", "grace_u").First(&acct).Error
	if acct.GraceDeductedDays != 0 || database.EmbyUserAccountExpired(acct, *clock) {
		t.Fatalf("account after unban should have grace=0 and non-expired buffer: %+v", acct)
	}

	// CRITICAL SECURITY CHECK: concurrent_ip / admin_manual bans MUST NEVER be unbannable with points!
	_ = db.Create(&database.EmbyUserAccount{EmbyUserID: "abuser", EmbyUserName: "eve", Enabled: true, Granules: 9999}).Error
	_ = db.Create(&database.EmbyUserBanState{
		EmbyUserID:   "abuser",
		EmbyUserName: "eve",
		Reason:       "concurrent_ip",
		Active:       true,
		Message:      "多 IP 并发封禁",
	}).Error
	if _, err := svc.SelfUnban(ctx, "abuser", "eve"); !errors.Is(err, ErrUnbanNotEligible) {
		t.Fatalf("concurrent_ip ban MUST reject SelfUnban with ErrUnbanNotEligible, got %v", err)
	}
}

func TestAirdropCouponsAndUserRedPacket(t *testing.T) {
	svc, db, _, _ := newTestEconomyEnv(t)
	ctx := context.Background()

	_ = db.Create(&database.EmbyUserAccount{EmbyUserID: "u1", EmbyUserName: "u1", Enabled: true}).Error
	_ = db.Create(&database.EmbyUserAccount{EmbyUserID: "u2", EmbyUserName: "u2", Enabled: true}).Error

	// Admin airdrop to all_active: 200 each.
	air, err := svc.Airdrop(ctx, AirdropRequest{Scope: "all_active", Amount: 200, Note: "开服福利"})
	if err != nil || air.CreditedCount != 2 || air.TotalGranules != 400 {
		t.Fatalf("airdrop unexpected: %+v err=%v", air, err)
	}

	// Admin activity password red packet: 2 claims * 50 fixed.
	cpn, err := svc.CreateAdminCoupon(ctx, CreateCouponRequest{
		Code:             "VIP2026",
		Title:            "周年口令",
		SplitMode:        "fixed",
		PerClaimGranules: 50,
		MaxClaims:        2,
	})
	if err != nil || cpn.TotalGranules != 100 {
		t.Fatalf("create admin coupon failed: %+v err=%v", cpn, err)
	}

	c1, err := svc.ClaimCoupon(ctx, "vip2026", "u1", "u1")
	if err != nil || c1.AmountGranules != 50 || c1.BalanceAfter != 250 {
		t.Fatalf("claim 1 failed: %+v err=%v", c1, err)
	}
	if _, err := svc.ClaimCoupon(ctx, "VIP2026", "u1", "u1"); !errors.Is(err, ErrCouponAlreadyClaim) {
		t.Fatalf("duplicate claim should fail with ErrCouponAlreadyClaim, got %v", err)
	}

	// User u1 creates a 100-pt red packet (5% fee = 5 pts -> total deducted 105, balance 250 -> 145).
	urp, balAfter, err := svc.CreateUserRedPacket(ctx, "u1", "u1", CreateUserRedPacketRequest{
		Title:         "请客红包",
		SplitMode:     "random",
		TotalGranules: 100,
		MaxClaims:     2,
	})
	if err != nil || urp.FeeGranules != 5 || balAfter != 145 {
		t.Fatalf("user red packet unexpected: cpn=%+v bal=%d err=%v", urp, balAfter, err)
	}

	// u2 claims first share, u1 claims second share -> sum must equal 100.
	clA, err := svc.ClaimCoupon(ctx, urp.Code, "u2", "u2")
	if err != nil {
		t.Fatalf("claim user rp A: %v", err)
	}
	clB, err := svc.ClaimCoupon(ctx, urp.Code, "u1", "u1")
	if err != nil {
		t.Fatalf("claim user rp B: %v", err)
	}
	if clA.AmountGranules+clB.AmountGranules != 100 {
		t.Fatalf("random red packet total mismatch: %d + %d != 100", clA.AmountGranules, clB.AmountGranules)
	}
}

func TestPaymentHooksDiscountCashbackInviteRebateAndRefundClawback(t *testing.T) {
	svc, db, fake, _ := newTestEconomyEnv(t)
	ctx := context.Background()

	// Inviter u_inv invited invitee u_buy (who has 200 pts and is grace-banned).
	_ = db.Create(&database.EmbyUserAccount{EmbyUserID: "u_inv", EmbyUserName: "inviter", Enabled: true, Granules: 0}).Error
	_ = db.Create(&database.EmbyUserAccount{
		EmbyUserID:        "u_buy",
		EmbyUserName:      "buyer",
		Enabled:           true,
		Granules:          200,
		InviterEmbyUserID: "u_inv",
		GraceDeductedDays: 30,
	}).Error
	_ = db.Create(&database.EmbyUserBanState{
		EmbyUserID:   "u_buy",
		EmbyUserName: "buyer",
		Reason:       BanReasonExpiredGrace,
		Active:       true,
	}).Error
	fake.disabled["u_buy"] = true

	// Quote discount on ¥20.00 (2000 cents): default max 25% = 500 cents = 50 pts (10 pts/yuan).
	quote, err := svc.QuotePointsDiscount(ctx, "u_buy", 2000, 999)
	if err != nil {
		t.Fatalf("QuotePointsDiscount: %v", err)
	}
	if quote.AppliedPoints != 50 || quote.DiscountCents != 500 || quote.FinalAmountCents != 1500 {
		t.Fatalf("unexpected quote: %+v", quote)
	}
	// Cashback 5% on actual cash ¥15.00 (1500 cents) * 10 pts/yuan = 7 pts (1500*10*5/10000 = 7).
	if quote.EstimatedCashback != 7 {
		t.Fatalf("expected estimated cashback 7 on actual 1500 cents, got %d", quote.EstimatedCashback)
	}

	// Hold 50 pts -> balance 200 -> 150.
	if err := svc.HoldOrderPoints(ctx, "ord_1", "u_buy", "buyer", 50); err != nil {
		t.Fatalf("HoldOrderPoints: %v", err)
	}
	bal, _ := svc.GetUserBalance(ctx, "u_buy")
	if bal != 150 {
		t.Fatalf("expected 150 after hold, got %d", bal)
	}

	// Fulfill order #1 (actual cash 1500 cents):
	//  - Auto-unbans u_buy and clears grace_deducted_days
	//  - Cashback: 7 pts (150 -> 157)
	//  - Inviter first-pay rebate 10%: 1500 * 10 * 10 / 10000 = 15 pts (0 -> 15)
	f1, err := svc.OnOrderFulfilled(ctx, OrderFulfilledEvent{
		OrderID:      "ord_1",
		EmbyUserID:   "u_buy",
		EmbyUserName: "buyer",
		AmountCents:  1500,
	})
	if err != nil {
		t.Fatalf("OnOrderFulfilled #1: %v", err)
	}
	if !f1.AutoUnbanned || fake.isDisabled("u_buy") || f1.CashbackGranules != 7 || f1.InviteRebateGranules != 15 {
		t.Fatalf("fulfill #1 unexpected: %+v disabled=%v", f1, fake.isDisabled("u_buy"))
	}

	// Fulfill order #2 for same invitee -> inviter MUST NOT receive a second first-pay rebate!
	f2, err := svc.OnOrderFulfilled(ctx, OrderFulfilledEvent{
		OrderID:      "ord_2",
		EmbyUserID:   "u_buy",
		EmbyUserName: "buyer",
		AmountCents:  2000,
	})
	if err != nil || f2.InviteRebateGranules != 0 || f2.CashbackGranules != 10 {
		t.Fatalf("fulfill #2 should give cashback 10 and 0 invite rebate, got %+v err=%v", f2, err)
	}

	// Full refund of order #1:
	//  - Returns 50 held pts to buyer, claws back 7 cashback pts
	//  - Claws back 15 inviter rebate pts from u_inv (15 -> 0)
	if err := svc.OnOrderRefunded(ctx, OrderRefundedEvent{
		RefundID:          "ref_1",
		OrderID:           "ord_1",
		EmbyUserID:        "u_buy",
		EmbyUserName:      "buyer",
		OrderAmountCents:  1500,
		RefundAmountCents: 1500,
		FullRefund:        true,
		PointsUsed:        50,
		PointsHeld:        true,
		CashbackGranules:  7,
	}); err != nil {
		t.Fatalf("OnOrderRefunded: %v", err)
	}
	invBal, _ := svc.GetUserBalance(ctx, "u_inv")
	if invBal != 0 {
		t.Fatalf("expected inviter balance clawed back to 0, got %d", invBal)
	}
	buyBal, _ := svc.GetUserBalance(ctx, "u_buy")
	// 150 (after hold) + 7 (ord_1 cb) + 10 (ord_2 cb) + 50 (refund pts) - 7 (ord_1 cb clawback) = 210
	if buyBal != 210 {
		t.Fatalf("expected buyer balance 210 after refund, got %d", buyBal)
	}
}

func TestGetInflationStatsEmptyDBSerializesNonNullArrays(t *testing.T) {
	svc, _, _, _ := newTestEconomyEnv(t)
	st, err := svc.GetInflationStats(context.Background())
	if err != nil {
		t.Fatalf("GetInflationStats: %v", err)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"by_type":[]`) {
		t.Fatalf("expected non-null empty by_type array, got %s", string(raw))
	}
}
