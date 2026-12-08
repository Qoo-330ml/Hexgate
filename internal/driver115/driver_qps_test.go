package driver115

import (
	"context"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
)

func resetSharedAPILimitersForTest() {
	sharedAPILimiters.Lock()
	defer sharedAPILimiters.Unlock()
	sharedAPILimiters.items = make(map[string]*priorityLimiter)
}

func TestSetQPSSharesLimiterByAccount(t *testing.T) {
	resetSharedAPILimitersForTest()

	a := &Driver115{client: sdkdriver.New()}
	a.SetAccountName("same")
	a.SetQPS(1)
	b := &Driver115{client: sdkdriver.New()}
	b.SetAccountName("same")
	b.SetQPS(1)

	if _, err := a.getSDKClient(context.Background()); err != nil {
		t.Fatalf("first getSDKClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := b.getSDKClient(ctx); err == nil {
		t.Fatal("second getSDKClient succeeded, want shared limiter to block")
	}
}

func TestSetQPSDoesNotShareLimiterAcrossAccounts(t *testing.T) {
	resetSharedAPILimitersForTest()

	a := &Driver115{client: sdkdriver.New()}
	a.SetAccountName("a")
	a.SetQPS(1)
	b := &Driver115{client: sdkdriver.New()}
	b.SetAccountName("b")
	b.SetQPS(1)

	if _, err := a.getSDKClient(context.Background()); err != nil {
		t.Fatalf("first getSDKClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := b.getSDKClient(ctx); err != nil {
		t.Fatalf("other account getSDKClient: %v", err)
	}
}
