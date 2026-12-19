package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestAnnouncementInflightDedup(t *testing.T) {
	var confirmCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		confirmCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>OK</body></html>`))
	}))
	defer srv.Close()

	parsedBase, err := neturl.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv.URL: %v", err)
	}
	inst := &ptInstance{
		siteCfg:       SiteConfig{ID: "nexusphp"},
		parsedBaseURL: parsedBase,
		baseURL:       srv.URL,
		cookie:        "c_secure_uid=1",
		client:        srv.Client(),
	}
	pageReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/torrents.php", nil)
	pageResp := &http.Response{
		StatusCode: http.StatusOK,
		Request:    pageReq,
	}
	htmlBody := `<html><body><form action="/confirm_news.php" method="post"><input type="hidden" name="id" value="42"><button type="submit">确认已读</button></form></body></html>`

	const callers = 6
	var wg sync.WaitGroup
	confirmedCount := atomic.Int32{}
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _ := inst.tryConfirmMandatoryAnnouncement(context.Background(), pageResp, htmlBody)
			if ok {
				confirmedCount.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := confirmCalls.Load(); got != 1 {
		t.Fatalf("expected concurrent announcement confirmations to deduplicate into 1 HTTP call, got %d", got)
	}
	if got := confirmedCount.Load(); got != callers {
		t.Fatalf("expected all %d callers to receive confirmed=true, got %d", callers, got)
	}
}

func TestPTFetchRSSConditional304(t *testing.T) {
	rssXML := buildWave7PTRSS(10)
	var bodyWrites atomic.Int32
	var notModifiedCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"rss-v1"` {
			notModifiedCount.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		bodyWrites.Add(1)
		w.Header().Set("ETag", `"rss-v1"`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(rssXML))
	}))
	defer srv.Close()

	p := &ptPlugin{}
	rssURL := srv.URL + "/torrentrss.php?passkey=abc123"
	raw, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-etag",
		Name:    "BenchPT",
		Type:    "pt",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"site_id": "nexusphp",
			"driver":  "nexusphp",
			"rss_url": rssURL,
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := raw.(*ptInstance)
	defer inst.Close()

	first, err := inst.fetchRSSFeed(context.Background(), rssURL, vfsplugin.SourceFeedRequest{Limit: 20}, true)
	if err != nil || len(first.Items) != 10 {
		t.Fatalf("first fetchRSSFeed: len=%d err=%v", len(first.Items), err)
	}
	second, err := inst.fetchRSSFeed(context.Background(), rssURL, vfsplugin.SourceFeedRequest{Limit: 20}, true)
	if err != nil || len(second.Items) != 0 {
		t.Fatalf("second fetchRSSFeed (304): len=%d err=%v", len(second.Items), err)
	}
	if bodyWrites.Load() != 1 || notModifiedCount.Load() != 1 {
		t.Fatalf("expected 1 full fetch + 1 304 hit, got full=%d 304=%d", bodyWrites.Load(), notModifiedCount.Load())
	}
}

func buildWave7PTRSS(items int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><rss version="2.0"><channel><title>Bench PT</title>`)
	for i := 0; i < items; i++ {
		fmt.Fprintf(&b, `<item><title>Bench.Movie.%03d.2025.2160p.UHD.BluRay.REMUX [免费]</title><link>https://pt.example.com/details.php?id=%d</link><guid>https://pt.example.com/details.php?id=%d</guid><pubDate>Thu, 31 Oct 2024 16:00:05 +0800</pubDate><enclosure url="https://pt.example.com/download.php?id=%d&amp;passkey=abc123" length="42949672960" type="application/x-bittorrent" /></item>`, i+1, 1000+i, 1000+i, 1000+i)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

func BenchmarkPT_FetchRSS_100(b *testing.B) {
	rssXML := buildWave7PTRSS(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(rssXML))
	}))
	defer srv.Close()

	p := &ptPlugin{}
	rssURL := srv.URL + "/torrentrss.php?passkey=abc123"
	raw, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-bench",
		Name:    "BenchPT",
		Type:    "pt",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"site_id": "nexusphp",
			"driver":  "nexusphp",
			"rss_url": rssURL,
		},
	})
	if err != nil {
		b.Fatalf("BuildInstance: %v", err)
	}
	inst := raw.(*ptInstance)
	defer inst.Close()

	req := vfsplugin.SourceFeedRequest{Limit: 50}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := inst.fetchRSSFeed(context.Background(), rssURL, req, false)
		if err != nil || len(res.Items) != 50 {
			b.Fatalf("fetchRSSFeed failed: len=%d err=%v", len(res.Items), err)
		}
	}
}

func BenchmarkPT_FetchRSS_Conditional304(b *testing.B) {
	rssXML := buildWave7PTRSS(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"rss-bench"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"rss-bench"`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(rssXML))
	}))
	defer srv.Close()

	p := &ptPlugin{}
	rssURL := srv.URL + "/torrentrss.php?passkey=abc123"
	raw, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-bench-304",
		Name:    "BenchPT",
		Type:    "pt",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"site_id": "nexusphp",
			"driver":  "nexusphp",
			"rss_url": rssURL,
		},
	})
	if err != nil {
		b.Fatalf("BuildInstance: %v", err)
	}
	inst := raw.(*ptInstance)
	defer inst.Close()

	req := vfsplugin.SourceFeedRequest{Limit: 50}
	if _, err := inst.fetchRSSFeed(context.Background(), rssURL, req, true); err != nil {
		b.Fatalf("warmup fetchRSSFeed: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := inst.fetchRSSFeed(context.Background(), rssURL, req, true)
		if err != nil || len(res.Items) != 0 {
			b.Fatalf("304 fetchRSSFeed failed: len=%d err=%v", len(res.Items), err)
		}
	}
}
