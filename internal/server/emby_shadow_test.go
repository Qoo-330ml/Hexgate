package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSyncEmbyShadowFallsBackToSeriesTMDB(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&database.EmbyShadowEpisode{}, &database.EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	oldStore := store
	oldConfigPath := configPath
	defer func() {
		store = oldStore
		configPath = oldConfigPath
	}()
	store = &database.Store{DB: db, EmbyShadowEpisodes: database.NewEmbyShadowEpisodeStore()}

	var episodeCalls, seriesCalls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Episode":
			episodeCalls++
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-1","SeriesId":"series-1","SeriesName":"她的直拳法则","ParentIndexNumber":1,"IndexNumber":1,"ProviderIds":{"Tvdb":"111"},"Path":"/a","DateCreated":"2026-06-01T00:00:00Z"}],"TotalRecordCount":1}`)
		case r.URL.Path == "/Items" && r.URL.Query().Get("Ids") == "series-1":
			seriesCalls++
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"series-1","Name":"她的直拳法则","Type":"Series","ProviderIds":{"Tvdb":"222","Tmdb":"323686"}}]}`)
		default:
			t.Fatalf("unexpected request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(`emby:
  url: ${URL}
  api_key: token
`, "${URL}", ts.URL)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	configPath = cfgPath

	result, err := syncEmbyShadow(context.Background(), false)
	if err != nil {
		t.Fatalf("syncEmbyShadow() error = %v", err)
	}
	if result.Saved != 1 || result.Total != 1 {
		t.Fatalf("result = %+v, want one saved episode", result)
	}
	if episodeCalls != 1 || seriesCalls != 1 {
		t.Fatalf("calls = episode:%d series:%d, want 1 each", episodeCalls, seriesCalls)
	}
	got, err := store.EmbyShadowEpisodes.ListEpisodes(db, 323686, 1)
	if err != nil {
		t.Fatalf("list episodes: %v", err)
	}
	if len(got) != 1 || got[0].SeriesName != "她的直拳法则" {
		t.Fatalf("saved episodes = %#v, want series episode", got)
	}
}

func TestMovieInEmbyLibraryMatchesTMDBID(t *testing.T) {
	oldConfigPath := configPath
	t.Cleanup(func() { configPath = oldConfigPath })

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("AnyProviderIdEquals"); got != "Tmdb.123" {
			t.Errorf("AnyProviderIdEquals = %q, want Tmdb.123", got)
		}
		if got := r.URL.Query().Get("Limit"); got != "1" {
			t.Errorf("Limit = %q, want 1", got)
		}
		_, _ = fmt.Fprint(w, `{"Items":[{"Id":"movie-1","ProviderIds":{"Tmdb":"123"}}],"TotalRecordCount":1}`)
	}))
	t.Cleanup(ts.Close)

	configPath = filepath.Join(t.TempDir(), "config.yaml")
	config := strings.ReplaceAll("emby:\n  url: ${URL}\n  api_key: token\n", "${URL}", ts.URL)
	if err := os.WriteFile(configPath, []byte(config), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	exists, err := movieInEmbyLibrary(context.Background(), 123)
	if err != nil || !exists {
		t.Fatalf("movieInEmbyLibrary() = %t, %v; want true, nil", exists, err)
	}
}

func TestMovieInEmbyLibraryReturnsEmbyError(t *testing.T) {
	oldConfigPath := configPath
	t.Cleanup(func() { configPath = oldConfigPath })

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(ts.Close)
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("emby:\n  url: "+ts.URL+"\n  api_key: token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := movieInEmbyLibrary(context.Background(), 123); err == nil {
		t.Fatal("movieInEmbyLibrary() error = nil, want Emby error")
	}
}

func TestSyncEmbyShadowFullIgnoresLastSynced(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&database.EmbyShadowEpisode{}, &database.EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	oldStore := store
	oldConfigPath := configPath
	defer func() {
		store = oldStore
		configPath = oldConfigPath
	}()
	store = &database.Store{DB: db, EmbyShadowEpisodes: database.NewEmbyShadowEpisodeStore()}
	if err := store.EmbyShadowEpisodes.SetLastSynced(db, embyShadowSyncStateName, time.Now()); err != nil {
		t.Fatalf("set last synced: %v", err)
	}

	var sawMinDate bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Episode":
			sawMinDate = r.URL.Query().Get("MinDateLastSaved") != ""
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-2","SeriesId":"series-1","SeriesName":"耀眼","ParentIndexNumber":1,"IndexNumber":2,"ProviderIds":{"Tmdb":"287641"},"Path":"/a"}],"TotalRecordCount":1}`)
		case r.URL.Path == "/Items" && r.URL.Query().Get("Ids") == "series-1":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"series-1","Name":"耀眼","Type":"Series","ProviderIds":{"Tmdb":"287641"}}]}`)
		default:
			t.Fatalf("unexpected request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(`emby:
  url: ${URL}
  api_key: token
`, "${URL}", ts.URL)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	configPath = cfgPath

	result, err := syncEmbyShadow(context.Background(), true)
	if err != nil {
		t.Fatalf("syncEmbyShadow() error = %v", err)
	}
	if sawMinDate {
		t.Fatal("full sync sent MinDateLastSaved, want no incremental filter")
	}
	if !result.Full || result.Saved != 1 || result.Total != 1 {
		t.Fatalf("result = %+v, want full sync with one saved episode", result)
	}
}

func TestSyncEmbyShadowIncrementalLooksBack(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&database.EmbyShadowEpisode{}, &database.EmbyShadowSyncState{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	oldStore := store
	oldConfigPath := configPath
	defer func() {
		store = oldStore
		configPath = oldConfigPath
	}()
	store = &database.Store{DB: db, EmbyShadowEpisodes: database.NewEmbyShadowEpisodeStore()}
	lastSynced := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	if err := store.EmbyShadowEpisodes.SetLastSynced(db, embyShadowSyncStateName, lastSynced); err != nil {
		t.Fatalf("set last synced: %v", err)
	}
	if err := store.EmbyShadowEpisodes.UpsertBatch(db, []database.EmbyShadowEpisode{{
		ItemID:        "old",
		SeriesID:      "series-1",
		SeriesName:    "耀眼",
		TMDBID:        287641,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeenAt:        lastSynced,
	}}); err != nil {
		t.Fatalf("seed episode: %v", err)
	}

	var minDate string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Episode":
			minDate = r.URL.Query().Get("MinDateLastSaved")
			_, _ = fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
		default:
			t.Fatalf("unexpected request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(`emby:
  url: ${URL}
  api_key: token
`, "${URL}", ts.URL)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	configPath = cfgPath

	if _, err := syncEmbyShadow(context.Background(), false); err != nil {
		t.Fatalf("syncEmbyShadow() error = %v", err)
	}
	want := lastSynced.Add(-embyShadowIncrementalLookback).Format(time.RFC3339)
	if minDate != want {
		t.Fatalf("MinDateLastSaved = %q, want lookback %q", minDate, want)
	}
}
