package main

import (
	"context"
	"fmt"
	"sync"
	"testing"

	sdkdriver "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/sdk"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func Test115InstanceInitializesSDKClientAndDetectsRiskBlocked(t *testing.T) {
	plug := NewPlugin115(t.TempDir(), nil)
	defer plug.Close()

	inst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "115-main",
		Name:    "main",
		Type:    "115",
		Enabled: true,
		Token:   "UID=1_A1_1; CID=abc; SEID=def; KID=ghi",
	})
	if err != nil {
		t.Fatalf("BuildInstance error: %v", err)
	}
	u, ok := inst.(instance115Uploader)
	if !ok || u.instance115 == nil || u.driver == nil {
		t.Fatalf("unexpected instance type: %T", inst)
	}
	// Verify InitClients ran (should not fail with "sdk client not initialized").
	// We check risk-block classification and UA-scoped instant cache key too.
	if !is115SecurityBlockFailure(fmt.Errorf("wrapped: %w", sdkdriver.ErrRiskBlocked)) {
		t.Fatalf("expected ErrRiskBlocked to be classified as security block failure")
	}
	k1 := instantRedirectCacheKey("/Movies/a.mkv", 1024, "ABC", "guest1", "Infuse/8")
	k2 := instantRedirectCacheKey("/Movies/a.mkv", 1024, "ABC", "guest1", "mpv/0.38")
	if k1 == k2 {
		t.Fatalf("instantRedirectCacheKey must include User-Agent to prevent cross-player 403 cache pollution")
	}
}

func Test115ConcurrentSyncStreamPoolAndStickyAccessNoRace(t *testing.T) {
	plug := NewPlugin115(t.TempDir(), nil)
	defer plug.Close()

	cfg := vfsplugin.StreamPoolConfig{
		Instances: []vfsplugin.InstanceConfig{
			{ID: "m1", Name: "m1", Type: "115", Enabled: true, Token: "UID=1_A1_1; CID=a; SEID=b; KID=c", Extra: map[string]any{"role": "main", "skip_login_check": true}},
			{ID: "m2", Name: "m2", Type: "115", Enabled: true, Token: "UID=2_A1_2; CID=a; SEID=b; KID=c", Extra: map[string]any{"role": "main", "skip_login_check": true}},
		},
		Extra: map[string]any{"skip_login_check": true},
	}
	if err := plug.SyncStreamPool(context.Background(), cfg); err != nil {
		t.Fatalf("initial SyncStreamPool error: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = plug.pickDriverByIP(fmt.Sprintf("10.0.0.%d", (idx+j)%5))
				_ = plug.shouldUseInstantTransfer()
				plug.cleanExpiredSticky()
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 10; j++ {
			_ = plug.SyncStreamPool(context.Background(), cfg)
		}
	}()
	wg.Wait()
}
