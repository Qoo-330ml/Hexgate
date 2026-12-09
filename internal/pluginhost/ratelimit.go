package pluginhost

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

// IntervalLimiter enforces a strict single-slot minimum interval between requests with
// upward-only random jitter (adapted from MovieClaw's tracker leaky-bucket rate limiter).
// Zero burst is allowed: every request is spaced by at least minInterval * (1 + [0, jitterRatio]).
type IntervalLimiter struct {
	mu          sync.Mutex
	minInterval time.Duration
	jitterRatio float64
	nextAllowed time.Time
	randFloat   func() float64 // injectable for deterministic tests
}

// NewIntervalLimiter builds a leaky-bucket interval limiter.
func NewIntervalLimiter(minIntervalSec, jitterRatio float64) *IntervalLimiter {
	l := &IntervalLimiter{
		randFloat: rand.Float64,
	}
	l.Configure(minIntervalSec, jitterRatio)
	return l
}

// Configure updates interval and jitter bounds safely.
func (l *IntervalLimiter) Configure(minIntervalSec, jitterRatio float64) {
	if l == nil {
		return
	}
	if minIntervalSec < 0 {
		minIntervalSec = 0
	}
	if jitterRatio < 0 {
		jitterRatio = 0
	}
	if jitterRatio > 1 {
		jitterRatio = 1
	}
	l.mu.Lock()
	l.minInterval = time.Duration(minIntervalSec * float64(time.Second))
	l.jitterRatio = jitterRatio
	l.mu.Unlock()
}

// Wait reserves the next spaced slot and sleeps until it arrives or ctx is canceled.
func (l *IntervalLimiter) Wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	minInt := l.minInterval
	if minInt <= 0 {
		l.mu.Unlock()
		return nil
	}
	jitter := l.jitterRatio
	rf := l.randFloat
	if rf == nil {
		rf = rand.Float64
	}
	extra := time.Duration(0)
	if jitter > 0 {
		extra = time.Duration(float64(minInt) * jitter * rf())
	}
	step := minInt + extra
	now := time.Now()
	slot := now
	if l.nextAllowed.After(now) {
		slot = l.nextAllowed
	}
	prevNext := l.nextAllowed
	reservedNext := slot.Add(step)
	l.nextAllowed = reservedNext
	waitDur := slot.Sub(now)
	l.mu.Unlock()

	if waitDur <= 0 {
		return nil
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		l.mu.Lock()
		if l.nextAllowed.Equal(reservedNext) {
			l.nextAllowed = prevNext
		}
		l.mu.Unlock()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
