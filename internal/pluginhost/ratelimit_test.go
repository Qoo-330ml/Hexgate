package pluginhost

import (
	"context"
	"testing"
	"time"
)

func TestIntervalLimiterUpwardJitterAndCancellation(t *testing.T) {
	lim := NewIntervalLimiter(0.03, 0.5)
	lim.randFloat = func() float64 { return 0.5 } // step = 30ms * 1.25 = 37.5ms

	start := time.Now()
	if err := lim.Wait(context.Background()); err != nil {
		t.Fatalf("first wait failed: %v", err)
	}
	if err := lim.Wait(context.Background()); err != nil {
		t.Fatalf("second wait failed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 30*time.Millisecond {
		t.Fatalf("expected spaced wait >= 30ms, got %v", elapsed)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := lim.Wait(ctx); err == nil {
		t.Fatalf("expected context deadline exceeded when waiting for spaced slot")
	}
}
