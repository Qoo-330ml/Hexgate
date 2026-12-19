package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestAnime_DiagnoseSourceSmallLimitDoesNotTruncateSubsequentFetchFeed304(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Test</title>`)
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&b, `<item><title>[Sub] Show - %02d [1080p]</title><link>https://example.com/%d</link><enclosure url="https://example.com/%d.torrent" length="1000" type="application/x-bittorrent"/></item>`, i, i, i)
	}
	b.WriteString(`</channel></rss>`)
	rssBody := b.String()

	var fullResponses atomic.Int32
	var notModifiedResponses atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModifiedResponses.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		fullResponses.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(rssBody))
	}))
	defer srv.Close()

	inst, err := (&animePlugin{}).BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		Name:    "test-anime",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"site":           "mikan",
			"custom_rss_url": srv.URL + "/rss.xml",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	ai := inst.(*animeInstance)

	// 1. DiagnoseSource uses limit=10, countAll=true -> truncated cache.
	raw1, items1, err := ai.fetchAndParseRSS(context.Background(), srv.URL+"/rss.xml", 10, true)
	if err != nil || raw1 != 25 || len(items1) != 10 {
		t.Fatalf("diagnose fetch = (raw=%d, len=%d, err=%v), want (25, 10, nil)", raw1, len(items1), err)
	}

	// 2. Subsequent FetchFeed with limit=50 must NOT send If-None-Match and get truncated 10 items!
	_, items2, err := ai.fetchAndParseRSS(context.Background(), srv.URL+"/rss.xml", 50, false)
	if err != nil || len(items2) != 25 {
		t.Fatalf("FetchFeed after DiagnoseSource = (len=%d, err=%v), want 25 items", len(items2), err)
	}
	if fullResponses.Load() != 2 {
		t.Fatalf("expected 2 full responses (no truncated 304), got %d full / %d 304", fullResponses.Load(), notModifiedResponses.Load())
	}

	// 3. Follow-up FetchFeed with limit=50 SHOULD now hit 304 and return all 25 items!
	_, items3, err := ai.fetchAndParseRSS(context.Background(), srv.URL+"/rss.xml", 50, false)
	if err != nil || len(items3) != 25 {
		t.Fatalf("second FetchFeed = (len=%d, err=%v), want 25 items", len(items3), err)
	}
	if notModifiedResponses.Load() != 1 {
		t.Fatalf("expected 1 304 hit after complete cache, got %d", notModifiedResponses.Load())
	}
}
