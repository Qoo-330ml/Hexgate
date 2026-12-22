package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115"
	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestVipStatusPlayabilityAndRuntimeExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name string
		st   p115.VipStatus
		want bool
	}{
		{"unknown allowed optimistically", p115.VipStatus{Known: false}, true},
		{"lifetime vip playable", p115.VipStatus{Known: true, Forever: true, LevelName: "永久VIP"}, true},
		{"active vip playable", p115.VipStatus{Known: true, LevelName: "超级VIP", ExpireAt: now.Add(time.Hour).Unix()}, true},
		{"expired vip blocked", p115.VipStatus{Known: true, LevelName: "VIP", ExpireAt: now.Add(-time.Second).Unix()}, false},
		{"free user blocked", p115.VipStatus{Known: true, LevelName: "普通用户", ExpireAt: 0}, false},
		{"empty level blocked", p115.VipStatus{Known: true, LevelName: "", ExpireAt: now.Add(time.Hour).Unix()}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.st.IsPlayableAt(now); got != tc.want {
				t.Fatalf("IsPlayableAt(%+v) = %v, want %v", tc.st, got, tc.want)
			}
		})
	}

	// Verify O(1) runtime expiry circuit breaker on poolGuestEntry.
	drv := &p115.Driver115{}
	expAt := now.Add(10 * time.Minute)
	drv.SetVipStatus(p115.VipStatus{Known: true, LevelName: "年费VIP", ExpireAt: expAt.Unix()})
	guest := &poolGuestEntry{name: "vip-expiring", driver: drv}

	if !guest.isPlayableAt(now) {
		t.Fatal("expected guest to be playable before VIP expiry")
	}
	if guest.isPlayableAt(expAt.Add(time.Second)) {
		t.Fatal("expected guest to be circuit-broken immediately after VIP expiry")
	}
}

func TestTransferRoutingV2TierOrderAndDeduplication(t *testing.T) {
	plug := NewPlugin115(t.TempDir(), nil)
	defer plug.Close()

	cfg := vfsplugin.StreamPoolConfig{
		Instances: []vfsplugin.InstanceConfig{
			{
				ID:      "g-p1-free",
				Name:    "personal-free",
				Type:    "115",
				Enabled: true,
				Token:   "UID=1001_A1_1;CID=c1;SEID=s1;KID=k1",
				Extra:   map[string]any{"role": "personal", "skip_login_check": true},
			},
			{
				ID:      "g-p1-vip",
				Name:    "personal-vip",
				Type:    "115",
				Enabled: true,
				Token:   "UID=1002_A1_1;CID=c2;SEID=s2;KID=k2",
				Extra:   map[string]any{"role": "personal", "skip_login_check": true},
			},
			{
				ID:      "g-p2-grp",
				Name:    "group-bound-vip",
				Type:    "115",
				Enabled: true,
				Token:   "UID=1003_A1_1;CID=c3;SEID=s3;KID=k3",
				Extra:   map[string]any{"role": "personal", "skip_login_check": true},
			},
			{
				ID:      "g-p3a-pubgrp",
				Name:    "group-public-vip",
				Type:    "115",
				Enabled: true,
				Token:   "UID=1004_A1_1;CID=c4;SEID=s4;KID=k4",
				Extra:   map[string]any{"role": "personal", "skip_login_check": true},
			},
			{
				ID:      "g-p3b-all",
				Name:    "public-all-vip",
				Type:    "115",
				Enabled: true,
				Token:   "UID=1005_A1_1;CID=c5;SEID=s5;KID=k5",
				Extra:   map[string]any{"role": "guest", "skip_login_check": true},
			},
		},
		UserKeyGroups: map[string][]string{
			"uk-alice": {"g-p1-free", "g-p1-vip"},
		},
		UserKeyGroupGuests: map[string][]string{
			// Also include g-p1-vip to verify cross-tier deduplication keeps it in P1 only.
			"uk-alice": {"g-p1-vip", "g-p2-grp"},
		},
		UserKeyPublicGuests: map[string][]string{
			"uk-alice": {"g-p3a-pubgrp"},
		},
	}

	if err := plug.SyncStreamPool(context.Background(), cfg); err != nil {
		t.Fatalf("SyncStreamPool failed: %v", err)
	}

	now := time.Now()
	// Mark g-p1-free as known free user at runtime; all others active VIP.
	plug.poolMu.Lock()
	for _, g := range plug.personalGuests["uk-alice"] {
		if g.instanceID == "g-p1-free" {
			g.driver.SetVipStatus(p115.VipStatus{Known: true, LevelName: "普通用户"})
		} else {
			g.driver.SetVipStatus(p115.VipStatus{Known: true, LevelName: "超级VIP", ExpireAt: now.Add(24 * time.Hour).Unix()})
		}
	}
	for _, g := range plug.groupBoundGuests["uk-alice"] {
		g.driver.SetVipStatus(p115.VipStatus{Known: true, LevelName: "VIP", ExpireAt: now.Add(24 * time.Hour).Unix()})
	}
	for _, g := range plug.groupPublicGuests["uk-alice"] {
		g.driver.SetVipStatus(p115.VipStatus{Known: true, LevelName: "VIP", ExpireAt: now.Add(24 * time.Hour).Unix()})
	}
	for _, g := range plug.guestEntries {
		g.driver.SetVipStatus(p115.VipStatus{Known: true, Forever: true, LevelName: "永久VIP"})
	}
	plug.poolMu.Unlock()

	ordered := plug.resolveTransferCandidateGuests("uk-alice", now)
	wantOrder := []string{"g-p1-vip", "g-p2-grp", "g-p3a-pubgrp", "g-p3b-all"}
	if len(ordered) != len(wantOrder) {
		t.Fatalf("got %d candidates, want %d", len(ordered), len(wantOrder))
	}
	for i, wantID := range wantOrder {
		if ordered[i].instanceID != wantID {
			t.Fatalf("candidate[%d] = %s, want %s", i, ordered[i].instanceID, wantID)
		}
	}

	// Stranger user with no bindings should only get P3b public-all VIP guest.
	stranger := plug.resolveTransferCandidateGuests("uk-stranger", now)
	if len(stranger) != 1 || stranger[0].instanceID != "g-p3b-all" {
		t.Fatalf("expected only g-p3b-all for stranger, got %+v", stranger)
	}
}

func TestResolvePoolStreamV2DirectMainAndStrictNoMain(t *testing.T) {
	plug := NewPlugin115(t.TempDir(), nil)
	defer plug.Close()

	mainCalls := 0
	mainEntry := &poolDriverEntry{
		instanceID: "legacy-main-0-main",
		name:       "main",
		configName: "main",
		uid:        "9000",
		cookie:     "UID=9000_A1_1;CID=m1;SEID=ms1",
		downloadInfoWithUAFunc: func(_ context.Context, pickCode, _ string) (*models.DownloadInfo, error) {
			mainCalls++
			return &models.DownloadInfo{
				URL:      "https://cdn.115.com/main-" + pickCode + ".mkv?t=4102444800",
				FileName: "movie.mkv",
			}, nil
		},
	}

	freeGuestDrv := &p115.Driver115{}
	freeGuestDrv.SetVipStatus(p115.VipStatus{Known: true, LevelName: "普通用户"})
	freeGuest := &poolGuestEntry{
		instanceID: "legacy-guest-0-free",
		name:       "free-guest",
		uid:        "2001",
		driver:     freeGuestDrv,
	}

	plug.poolMu.Lock()
	plug.driverEntries = []*poolDriverEntry{mainEntry}
	plug.guestEntries = []*poolGuestEntry{freeGuest}
	plug.transferMode = "on"
	plug.transferFallbackPolicy = "strict_no_main"
	plug.directMainUserKeys = map[string]struct{}{
		"uk-direct": {},
	}
	plug.userKeyFallbackPolicy = map[string]string{
		"uk-allow-fallback": "fallback_main",
	}
	plug.poolMu.Unlock()

	// 1. P0 direct-main user skips transfer and resolves straight via main even when global policy is strict_no_main.
	res, err := plug.ResolvePoolStream(context.Background(), vfsplugin.StreamRequest{
		PickCode: "pc001",
		UserKey:  "uk-direct",
		ClientIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("P0 direct-main user failed: %v", err)
	}
	if res.DriverType == "instant_transfer" || res.URL != "https://cdn.115.com/main-pc001.mkv?t=4102444800" {
		t.Fatalf("expected direct main URL, got %+v", res)
	}
	if mainCalls != 1 {
		t.Fatalf("expected mainCalls=1, got %d", mainCalls)
	}

	// 2. Normal user with only free guest + global strict_no_main must be blocked without touching main.
	_, err = plug.ResolvePoolStream(context.Background(), vfsplugin.StreamRequest{
		PickCode: "pc002",
		UserKey:  "uk-normal",
		ClientIP: "127.0.0.1",
	})
	if err == nil {
		t.Fatal("expected strict_no_main error for uk-normal when only free guest exists")
	}
	var pe *vfsplugin.PluginError
	if !errors.As(err, &pe) || pe.Code != vfsplugin.ErrCodeRateLimited {
		t.Fatalf("expected PluginError(ErrCodeRateLimited), got %T %v", err, err)
	}
	if pe.Details["reason"] != "strict_no_main" {
		t.Fatalf("expected reason=strict_no_main, got %+v", pe.Details)
	}
	if mainCalls != 1 {
		t.Fatalf("strict_no_main must not fall back to main, got mainCalls=%d", mainCalls)
	}

	// 3. Per-user fallback_main override allows falling back to main even under global strict_no_main.
	res, err = plug.ResolvePoolStream(context.Background(), vfsplugin.StreamRequest{
		PickCode: "pc003",
		UserKey:  "uk-allow-fallback",
		ClientIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("per-user fallback_main override failed: %v", err)
	}
	if res.URL != "https://cdn.115.com/main-pc003.mkv?t=4102444800" || mainCalls != 2 {
		t.Fatalf("expected fallback to main (calls=2), got res=%+v calls=%d", res, mainCalls)
	}

	// 4. TransferMode=off bypasses transfer and strict_no_main completely.
	plug.poolMu.Lock()
	plug.transferMode = "off"
	plug.poolMu.Unlock()
	res, err = plug.ResolvePoolStream(context.Background(), vfsplugin.StreamRequest{
		PickCode: "pc004",
		UserKey:  "uk-normal",
		ClientIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("transfer_mode=off should bypass transfer and use main, got err: %v", err)
	}
	if res.URL != "https://cdn.115.com/main-pc004.mkv?t=4102444800" || mainCalls != 3 {
		t.Fatalf("expected direct main on transfer_mode=off (calls=3), got res=%+v calls=%d", res, mainCalls)
	}
}
