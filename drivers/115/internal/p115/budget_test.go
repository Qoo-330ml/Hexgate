package p115

import (
	"errors"
	"testing"
	"time"
)

func TestDefaultBudgetIsUnlimitedAndCountsUsage(t *testing.T) {
	quotaKey := "uid:unlimited-default-test"
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	if DefaultDailyBudget != 0 {
		t.Fatalf("DefaultDailyBudget = %d, want 0 (unlimited)", DefaultDailyBudget)
	}

	st := getOrCreateAccountBudget(quotaKey)
	for i := 0; i < 9000; i++ {
		if err := st.acquire(false); err != nil {
			t.Fatalf("background acquire #%d failed under unlimited default: %v", i+1, err)
		}
	}

	snap := GetAccountBudgetSnapshot(quotaKey)
	if snap.DailyBudget != 0 || snap.BackgroundLimit != 0 {
		t.Fatalf("expected unlimited snapshot (0/0), got %+v", snap)
	}
	if snap.Used != 9000 {
		t.Fatalf("snap.Used = %d, want 9000", snap.Used)
	}
	if snap.BackgroundBlocked {
		t.Fatalf("expected BackgroundBlocked=false under unlimited budget, got %+v", snap)
	}
}

func TestBudgetCustomLimitAndResetToUnlimited(t *testing.T) {
	quotaKey := "uid:custom-then-unlimited-test"
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	SetAccountDailyBudget(quotaKey, 10)
	st := getOrCreateAccountBudget(quotaKey)

	// 70% of 10 = 7 background requests allowed.
	for i := 0; i < 7; i++ {
		if err := st.acquire(false); err != nil {
			t.Fatalf("background acquire #%d unexpected error: %v", i+1, err)
		}
	}
	if err := st.acquire(false); !errors.Is(err, ErrDailyBudgetExceeded) {
		t.Fatalf("expected ErrDailyBudgetExceeded at 70%% cutoff, got %v", err)
	}
	// Priority (playback) remains unblocked.
	if err := st.acquire(true); err != nil {
		t.Fatalf("priority acquire should bypass budget cutoff, got %v", err)
	}

	// Resetting budget to 0 or negative restores unlimited mode immediately.
	SetAccountDailyBudget(quotaKey, 0)
	if err := st.acquire(false); err != nil {
		t.Fatalf("background acquire should succeed after resetting to unlimited, got %v", err)
	}
	snap := GetAccountBudgetSnapshot(quotaKey)
	if snap.DailyBudget != 0 || snap.BackgroundLimit != 0 || snap.BackgroundBlocked {
		t.Fatalf("unexpected snapshot after reset to unlimited: %+v", snap)
	}

	// Cooldown protection still blocks background requests in unlimited mode, while priority passes.
	d := RecordAccountRateLimited(quotaKey)
	if d <= 0 {
		t.Fatalf("expected positive cooldown duration, got %v", d)
	}
	if err := st.acquire(false); !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("expected ErrRateLimitCooldown during cooldown in unlimited mode, got %v", err)
	}
	if err := st.acquire(true); err != nil {
		t.Fatalf("priority acquire should bypass cooldown, got %v", err)
	}

	st.mu.Lock()
	st.cooldownUntil = time.Time{}
	st.rateLimitStrikes = 0
	st.mu.Unlock()
}
