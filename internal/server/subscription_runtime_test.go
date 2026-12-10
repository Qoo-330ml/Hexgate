package server

import (
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestEffectiveFeedPollIntervalMinutes(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{name: "unset falls back to default 5m", in: 0, want: 5},
		{name: "negative falls back to default 5m", in: -3, want: 5},
		{name: "1 minute allowed", in: 1, want: 1},
		{name: "2 minutes allowed", in: 2, want: 2},
		{name: "4 minutes allowed", in: 4, want: 4},
		{name: "15 minutes preserved", in: 15, want: 15},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := gcfg.SubscriptionConfig{FeedPollIntervalMinutes: tc.in}
			if got := cfg.EffectiveFeedPollIntervalMinutes(); got != tc.want {
				t.Fatalf("EffectiveFeedPollIntervalMinutes(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestSubscriptionDue(t *testing.T) {
	now := time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC)

	if !subscriptionDue(now, time.Time{}, time.Minute) {
		t.Fatalf("expected zero last timestamp to be immediately due")
	}
	if !subscriptionDue(now, now.Add(-59*time.Second-500*time.Millisecond), time.Minute) {
		t.Fatalf("expected 59.5s elapsed to satisfy 1m interval within ticker jitter tolerance")
	}
	if subscriptionDue(now, now.Add(-45*time.Second), time.Minute) {
		t.Fatalf("expected 45s elapsed not to satisfy 1m interval")
	}
	if !subscriptionDue(now, now.Add(-5*time.Minute), 5*time.Minute) {
		t.Fatalf("expected exact 5m elapsed to satisfy 5m interval")
	}
}
