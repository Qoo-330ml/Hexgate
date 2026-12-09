package server

import (
	"errors"
	"testing"
	"time"
)

func TestPreheatBackoffExponential(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	preheatBackoff.mu.Lock()
	prevEntries := preheatBackoff.entries
	prevNow := preheatBackoff.now
	preheatBackoff.entries = make(map[string]preheatBackoffEntry)
	preheatBackoff.now = func() time.Time { return now }
	preheatBackoff.mu.Unlock()

	defer func() {
		preheatBackoff.mu.Lock()
		preheatBackoff.entries = prevEntries
		preheatBackoff.now = prevNow
		preheatBackoff.mu.Unlock()
	}()

	src := "/tv/Show/S01E02.mkv"
	recordPreheatResult(src, errors.New("timeout"))
	if !shouldSkipPreheatForBackoff(src) {
		t.Fatal("expected backoff right after 1st failure")
	}
	now = now.Add(61 * time.Minute)
	if shouldSkipPreheatForBackoff(src) {
		t.Fatal("expected 1h backoff to expire")
	}

	recordPreheatResult(src, errors.New("timeout again"))
	now = now.Add(2 * time.Hour)
	if !shouldSkipPreheatForBackoff(src) {
		t.Fatal("expected 6h backoff after 2nd failure")
	}

	recordPreheatResult(src, nil)
	if shouldSkipPreheatForBackoff(src) {
		t.Fatal("success should clear preheat backoff")
	}
}
