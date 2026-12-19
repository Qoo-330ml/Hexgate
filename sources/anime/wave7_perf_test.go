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

func buildWave7AnimeRSS(items int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:nyaa="https://nyaa.si/xmlns/nyaa"><channel><title>Nyaa Bench</title>`)
	bigDesc := strings.Repeat("<p>HTML description block with posters and mediainfo</p>", 12)
	for i := 0; i < items; i++ {
		fmt.Fprintf(&b, `<item><title>[SubsPlease] Bench Show - %02d (1080p) [ABCDEF%02d].mkv</title><link>https://nyaa.si/download/%d.torrent</link><guid isPermaLink="true">https://nyaa.si/view/%d</guid><pubDate>Thu, 31 Oct 2024 16:00:05 -0000</pubDate><description><![CDATA[%s]]></description><nyaa:seeders>%d</nyaa:seeders><nyaa:leechers>12</nyaa:leechers><nyaa:infoHash>%040x</nyaa:infoHash><nyaa:categoryId>1_2</nyaa:categoryId><nyaa:category>Anime - English-translated</nyaa:category><nyaa:size>1.4 GiB</nyaa:size></item>`, i+1, i%100, 1900000+i, 1900000+i, bigDesc, 100+i, i+1)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

func TestAnimeStreamingEarlyStopAndConditional304(t *testing.T) {
	rssXML := buildWave7AnimeRSS(40)
	var fullBodyServes atomic.Int32
	var notModifiedServes atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const etag = `"nyaa-etag-v1"`
		if r.Header.Get("If-None-Match") == etag {
			notModifiedServes.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		fullBodyServes.Add(1)
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(rssXML))
	}))
	defer srv.Close()

	plug := &animePlugin{}
	raw, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "anime-wave7",
		Name:    "Wave7 Nyaa",
		Type:    "anime",
		BaseURL: srv.URL,
		Extra:   map[string]any{"site": "nyaa"},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := raw.(*animeInstance)
	defer inst.Close()

	// First fetch parses stream up to limit=15 and stores ETag.
	res1, err := inst.FetchFeed(context.Background(), vfsplugin.SourceFeedRequest{Limit: 15})
	if err != nil {
		t.Fatalf("FetchFeed #1: %v", err)
	}
	if len(res1.Items) != 15 {
		t.Fatalf("expected 15 items, got %d", len(res1.Items))
	}
	if fullBodyServes.Load() != 1 || notModifiedServes.Load() != 0 {
		t.Fatalf("unexpected serve counts after #1: full=%d 304=%d", fullBodyServes.Load(), notModifiedServes.Load())
	}

	// Second fetch sends If-None-Match and hits 304 Not Modified without re-parsing XML.
	res2, err := inst.FetchFeed(context.Background(), vfsplugin.SourceFeedRequest{Limit: 10})
	if err != nil {
		t.Fatalf("FetchFeed #2: %v", err)
	}
	if len(res2.Items) != 10 {
		t.Fatalf("expected 10 items from 304 cache, got %d", len(res2.Items))
	}
	if fullBodyServes.Load() != 1 || notModifiedServes.Load() != 1 {
		t.Fatalf("expected 304 hit on #2, got full=%d 304=%d", fullBodyServes.Load(), notModifiedServes.Load())
	}

	// Verify zero-alloc parseHumanSizeBytes edge cases.
	if got := parseHumanSizeBytes("1.5 GiB"); got != 1610612736 {
		t.Fatalf("parseHumanSizeBytes(1.5 GiB) = %d", got)
	}
	if got := parseHumanSizeBytes("700 MB"); got != 700000000 {
		t.Fatalf("parseHumanSizeBytes(700 MB) = %d", got)
	}
	if got := parseHumanSizeBytes("invalid"); got != 0 {
		t.Fatalf("parseHumanSizeBytes(invalid) = %d", got)
	}
}

func BenchmarkAnime_ParseRSSStream_100(b *testing.B) {
	rssXML := buildWave7AnimeRSS(100)
	inst := &animeInstance{
		site:          siteNyaa,
		providerLabel: "nyaa",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, items, err := inst.parseRSSStream(strings.NewReader(rssXML), 40, false)
		if err != nil || len(items) != 40 {
			b.Fatalf("parseRSSStream failed: len=%d err=%v", len(items), err)
		}
	}
}
