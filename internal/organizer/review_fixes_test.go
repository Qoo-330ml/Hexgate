package organizer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

func TestTMDB_CacheTTLExpiryAndNoTransientErrorCaching(t *testing.T) {
	var tvCalls atomic.Int32
	var seasonCalls atomic.Int32
	var searchCalls atomic.Int32
	var failSearch atomic.Bool
	failSearch.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/101":
			n := tvCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"id":101,"name":"连载剧","first_air_date":"2026-01-01","seasons":[{"season_number":1,"episode_count":5}]}`))
			} else {
				_, _ = w.Write([]byte(`{"id":101,"name":"连载剧","first_air_date":"2026-01-01","seasons":[{"season_number":1,"episode_count":6}]}`))
			}
		case "/3/tv/101/season/1":
			n := seasonCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"episodes":[{"episode_number":1,"name":"E1","air_date":"2026-01-01"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"episodes":[{"episode_number":1,"name":"E1","air_date":"2026-01-01"},{"episode_number":2,"name":"E2","air_date":"2026-01-08"}]}`))
			}
		case "/3/search/tv":
			searchCalls.Add(1)
			if failSearch.Load() {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"id":101,"name":"连载剧","first_air_date":"2026-01-01","popularity":100}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origHosts := tmdbAPIHosts
	tmdbAPIHosts = []string{srv.URL}
	defer func() { tmdbAPIHosts = origHosts }()

	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	cli := NewTMDBClient("test-key", "zh-CN", "CN")
	cli.now = func() time.Time { return now }

	// 1. Transient 429 search error must NOT be cached.
	if _, err := cli.SearchTV(context.Background(), "连载剧", 2026); err == nil {
		t.Fatal("expected 429 search error")
	}
	failSearch.Store(false)
	m, err := cli.SearchTV(context.Background(), "连载剧", 2026)
	if err != nil || m == nil || m.ID != 101 {
		t.Fatalf("expected follow-up search to recover after 429, got match=%+v err=%v", m, err)
	}

	// 2. GetByID + GetSeasonEpisodes hit cache before TTL and refresh after TTL.
	byID1, err := cli.GetByID(context.Background(), "tv", 101)
	if err != nil || len(byID1.Seasons) != 1 || byID1.Seasons[0].EpisodeCount != 5 {
		t.Fatalf("unexpected initial GetByID: %+v err=%v", byID1, err)
	}
	eps1, err := cli.GetSeasonEpisodes(context.Background(), 101, 1)
	if err != nil || len(eps1) != 1 {
		t.Fatalf("unexpected initial GetSeasonEpisodes: %+v err=%v", eps1, err)
	}

	// Fast-forward past TTL (30m) so ongoing show picks up new episodes.
	now = now.Add(31 * time.Minute)
	byID2, err := cli.GetByID(context.Background(), "tv", 101)
	if err != nil || len(byID2.Seasons) != 1 || byID2.Seasons[0].EpisodeCount != 6 {
		t.Fatalf("expected refreshed episode_count=6 after TTL, got %+v err=%v", byID2, err)
	}
	eps2, err := cli.GetSeasonEpisodes(context.Background(), 101, 1)
	if err != nil || len(eps2) != 2 {
		t.Fatalf("expected 2 episodes after TTL, got %+v err=%v", eps2, err)
	}
}

func TestTMDB_DoRequestDoesNotRetrySecondHostOn404Or429(t *testing.T) {
	var host1Hits atomic.Int32
	var host2Hits atomic.Int32
	var statusCode atomic.Int32
	statusCode.Store(http.StatusNotFound)

	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host1Hits.Add(1)
		w.WriteHeader(int(statusCode.Load()))
	}))
	defer srv1.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host2Hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv2.Close()

	origHosts := tmdbAPIHosts
	tmdbAPIHosts = []string{srv1.URL, srv2.URL}
	defer func() { tmdbAPIHosts = origHosts }()

	cli := NewTMDBClient("test-key", "zh-CN", "CN")
	var out map[string]any
	if err := cli.doRequest(context.Background(), "/3/movie/999999?api_key=test", &out); err == nil {
		t.Fatal("expected 404 error")
	}
	if host1Hits.Load() != 1 || host2Hits.Load() != 0 {
		t.Fatalf("404 must not fail over: host1=%d host2=%d", host1Hits.Load(), host2Hits.Load())
	}

	statusCode.Store(http.StatusTooManyRequests)
	if err := cli.doRequest(context.Background(), "/3/movie/999999?api_key=test", &out); err == nil {
		t.Fatal("expected 429 error")
	}
	if host1Hits.Load() != 2 || host2Hits.Load() != 0 {
		t.Fatalf("429 must not fail over: host1=%d host2=%d", host1Hits.Load(), host2Hits.Load())
	}
}

func TestFanart_NegativeCaches404(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	origBase := fanartAPIBaseURL
	fanartAPIBaseURL = srv.URL
	defer func() { fanartAPIBaseURL = origBase }()

	cli := NewTMDBClient("test-key", "zh-CN", "CN")
	for i := 0; i < 3; i++ {
		if _, err := cli.fetchFanartPayload(context.Background(), "tv", 777, "fanart-key"); err == nil {
			t.Fatal("expected 404 error")
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 404 negative cache to coalesce to 1 HTTP hit, got %d", hits.Load())
	}
}

func TestOrganizerPathCache_DeleteAndMoveClearStaleEntries(t *testing.T) {
	c := newOrganizerPathCache(nil)
	c.cacheFile("Shows", &vfs.File{ID: "d1", IsDirFlag: 1, Name: "Shows"})
	c.cacheFile("Shows/Ep1.mkv", &vfs.File{ID: "f1", IsDirFlag: 0, Name: "Ep1.mkv"})
	c.listedDirs["Shows"] = true
	c.dirErrors["Shows"] = errOrganizerDirNotFound
	c.dirErrors["Shows/Sub"] = errOrganizerDirNotFound

	c.deletePath("Shows")
	if c.listedDirs["Shows"] {
		t.Fatal("deletePath must clear listedDirs")
	}
	if c.getFile("Shows/Ep1.mkv") != nil {
		t.Fatal("deletePath must clear descendant files")
	}
	if _, exists := c.dirErrors["Shows/Sub"]; exists {
		t.Fatal("deletePath must clear descendant dirErrors")
	}

	c.dirErrors["Target"] = errOrganizerDirNotFound
	c.moveCachedPath("OldDir", "Target", &vfs.File{ID: "d2", IsDirFlag: 1, Name: "Target"})
	if _, exists := c.dirErrors["Target"]; exists {
		t.Fatal("moveCachedPath must clear target dirErrors")
	}
}
