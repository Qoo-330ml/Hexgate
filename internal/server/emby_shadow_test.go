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
	"github.com/gin-gonic/gin"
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

	var episodeCalls, seriesListCalls, seriesIDCalls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Series":
			seriesListCalls++
			// 模拟初始全量剧集列表中暂未返回 series-1（例如同步间隙刚新增），触发批量 Ids 补查。
			_, _ = fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Episode":
			episodeCalls++
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-1","SeriesId":"series-1","SeriesName":"她的直拳法则","ParentIndexNumber":1,"IndexNumber":1,"ProviderIds":{"Tvdb":"111"},"Path":"/a","DateCreated":"2026-06-01T00:00:00Z"}],"TotalRecordCount":1}`)
		case r.URL.Path == "/Items" && r.URL.Query().Get("Ids") == "series-1":
			seriesIDCalls++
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
	if episodeCalls != 1 || seriesListCalls != 1 || seriesIDCalls != 1 {
		t.Fatalf("calls = episode:%d seriesList:%d seriesID:%d, want 1 each", episodeCalls, seriesListCalls, seriesIDCalls)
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
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Series":
			if r.URL.Query().Get("MinDateLastSaved") != "" {
				sawMinDate = true
			}
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"series-1","Name":"耀眼","Type":"Series","ProviderIds":{"Tmdb":"287641"}}],"TotalRecordCount":1}`)
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Episode":
			if r.URL.Query().Get("MinDateLastSaved") != "" {
				sawMinDate = true
			}
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-2","SeriesId":"series-1","SeriesName":"耀眼","ParentIndexNumber":1,"IndexNumber":2,"ProviderIds":{"Tmdb":"287641"},"Path":"/a"}],"TotalRecordCount":1}`)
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

	var minDate, seriesMinDate string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Episode":
			minDate = r.URL.Query().Get("MinDateLastSaved")
			_, _ = fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
		case r.URL.Path == "/Items" && r.URL.Query().Get("IncludeItemTypes") == "Series":
			seriesMinDate = r.URL.Query().Get("MinDateLastSaved")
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
		t.Fatalf("Episode MinDateLastSaved = %q, want lookback %q", minDate, want)
	}
	if seriesMinDate != want {
		t.Fatalf("Series MinDateLastSaved = %q, want lookback %q", seriesMinDate, want)
	}
}

func setupShadowTestEnv(t *testing.T, embyURL string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&database.EmbyShadowEpisode{}, &database.EmbyShadowSyncState{}, &database.SystemLog{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	oldStore := store
	oldConfigPath := configPath
	t.Cleanup(func() {
		store = oldStore
		configPath = oldConfigPath
	})
	store = &database.Store{
		DB:                 db,
		EmbyShadowEpisodes: database.NewEmbyShadowEpisodeStore(),
		SystemLogs:         database.NewSystemLogStore(),
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("emby:\n  url: "+embyURL+"\n  api_key: token\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	configPath = cfgPath
	return db
}

func TestSyncEmbyShadowExpandsMultiEpisodeFile(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("IncludeItemTypes") {
		case "Series":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"series-1","Name":"连播剧","ProviderIds":{"Tmdb":"99001"}}],"TotalRecordCount":1}`)
		case "Episode":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-1-3","SeriesId":"series-1","SeriesName":"连播剧","ParentIndexNumber":1,"IndexNumber":1,"IndexNumberEnd":3,"Path":"/show/S01E01-E03.strm"}],"TotalRecordCount":1}`)
		default:
			t.Fatalf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()
	db := setupShadowTestEnv(t, ts.URL)

	result, err := syncEmbyShadow(context.Background(), true)
	if err != nil {
		t.Fatalf("syncEmbyShadow() error = %v", err)
	}
	if result.Total != 3 || result.Saved != 3 {
		t.Fatalf("result = %+v, want Total=3 Saved=3", result)
	}
	got, err := store.EmbyShadowEpisodes.ListEpisodes(db, 99001, 1)
	if err != nil {
		t.Fatalf("list episodes: %v", err)
	}
	if len(got) != 3 || got[0].EpisodeNumber != 1 || got[1].EpisodeNumber != 2 || got[2].EpisodeNumber != 3 {
		t.Fatalf("expanded episodes = %#v, want E01..E03", got)
	}
}

func TestSyncEmbyShadowFailsInsteadOfSkippingOnSeriesLookupError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("IncludeItemTypes") == "Series":
			_, _ = fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
		case r.URL.Query().Get("IncludeItemTypes") == "Episode":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-1","SeriesId":"series-missing","SeriesName":"故障剧","ParentIndexNumber":1,"IndexNumber":1,"Path":"/a"}],"TotalRecordCount":1}`)
		case r.URL.Query().Get("Ids") == "series-missing":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			t.Fatalf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()
	db := setupShadowTestEnv(t, ts.URL)

	// 预先种入 48 小时前的老剧集与老水位，确保失败时既不推进水位也不触发 DeleteStale 误删。
	oldTime := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	if err := store.EmbyShadowEpisodes.SetLastSynced(db, embyShadowSyncStateName, oldTime); err != nil {
		t.Fatalf("seed last synced: %v", err)
	}
	if err := store.EmbyShadowEpisodes.UpsertBatch(db, []database.EmbyShadowEpisode{{
		ItemID:        "old-ep",
		SeriesID:      "series-old",
		SeriesName:    "老剧",
		TMDBID:        12345,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		SeenAt:        oldTime,
	}}); err != nil {
		t.Fatalf("seed old episode: %v", err)
	}

	if _, err := syncEmbyShadow(context.Background(), true); err == nil {
		t.Fatal("syncEmbyShadow() error = nil on Series lookup HTTP 500, want error")
	}

	// 验证老剧集未被 DeleteStale 删除。
	got, err := store.EmbyShadowEpisodes.ListEpisodes(db, 12345, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("old episode after failed full sync = %#v, err=%v; want preserved", got, err)
	}
	// 验证 LastSynced 未被推进。
	lastSynced, err := store.EmbyShadowEpisodes.LastSynced(db, embyShadowSyncStateName)
	if err != nil || lastSynced == nil || !lastSynced.UTC().Equal(oldTime) {
		t.Fatalf("lastSynced = %v, want unchanged %v", lastSynced, oldTime)
	}
}

func TestSyncEmbyShadowIncrementalBackfillsUpdatedSeries(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("IncludeItemTypes") == "Episode" && q.Get("ParentId") == "":
			// Episode 自身的 DateLastSaved 未更新，所以增量 Episode 查询返回空。
			_, _ = fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
		case q.Get("IncludeItemTypes") == "Series":
			// 但该剧的 Series 元数据刚刚补全了 TMDB ID。
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"series-fixed","Name":"后补刮削剧","ProviderIds":{"Tmdb":"778899"}}],"TotalRecordCount":1}`)
		case q.Get("IncludeItemTypes") == "Episode" && q.Get("ParentId") == "series-fixed":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-1","SeriesId":"series-fixed","SeriesName":"后补刮削剧","ParentIndexNumber":1,"IndexNumber":1,"Path":"/1"},{"Id":"ep-2","SeriesId":"series-fixed","SeriesName":"后补刮削剧","ParentIndexNumber":1,"IndexNumber":2,"Path":"/2"}],"TotalRecordCount":2}`)
		default:
			t.Fatalf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()
	db := setupShadowTestEnv(t, ts.URL)

	lastSynced := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	if err := store.EmbyShadowEpisodes.SetLastSynced(db, embyShadowSyncStateName, lastSynced); err != nil {
		t.Fatalf("seed last synced: %v", err)
	}
	if err := store.EmbyShadowEpisodes.UpsertBatch(db, []database.EmbyShadowEpisode{{
		ItemID: "existing", SeriesID: "other", SeriesName: "已有剧", TMDBID: 1111, SeasonNumber: 1, EpisodeNumber: 1, SeenAt: lastSynced,
	}}); err != nil {
		t.Fatalf("seed existing: %v", err)
	}

	result, err := syncEmbyShadow(context.Background(), false)
	if err != nil {
		t.Fatalf("syncEmbyShadow() error = %v", err)
	}
	if result.Full {
		t.Fatal("expected incremental sync, got full")
	}
	if result.Saved != 2 || result.Total != 2 {
		t.Fatalf("result = %+v, want Saved=2 Total=2", result)
	}
	got, err := store.EmbyShadowEpisodes.ListEpisodes(db, 778899, 1)
	if err != nil || len(got) != 2 {
		t.Fatalf("backfilled episodes = %#v, err=%v; want 2 episodes", got, err)
	}
}

func TestSyncEmbyShadowTracksSkippedNoTMDB(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("IncludeItemTypes") {
		case "Series":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"s-ok","Name":"有TMDB","ProviderIds":{"Tmdb":"555"}},{"Id":"s-none","Name":"无TMDB","ProviderIds":{"Tvdb":"999"}}],"TotalRecordCount":2}`)
		case "Episode":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-ok","SeriesId":"s-ok","SeriesName":"有TMDB","ParentIndexNumber":1,"IndexNumber":1,"Path":"/ok"},{"Id":"ep-none","SeriesId":"s-none","SeriesName":"无TMDB","ParentIndexNumber":1,"IndexNumber":1,"IndexNumberEnd":2,"Path":"/none"}],"TotalRecordCount":2}`)
		default:
			t.Fatalf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()
	_ = setupShadowTestEnv(t, ts.URL)

	result, err := syncEmbyShadow(context.Background(), true)
	if err != nil {
		t.Fatalf("syncEmbyShadow() error = %v", err)
	}
	if result.Total != 3 || result.Saved != 1 || result.SkippedNoTMDB != 2 {
		t.Fatalf("result = %+v, want Total=3 Saved=1 SkippedNoTMDB=2", result)
	}
}

func TestTriggerEmbyShadowSyncDecouplesFromRequestContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("IncludeItemTypes") {
		case "Series":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"s-1","Name":"断连保护剧","ProviderIds":{"Tmdb":"4444"}}],"TotalRecordCount":1}`)
		case "Episode":
			_, _ = fmt.Fprint(w, `{"Items":[{"Id":"ep-1","SeriesId":"s-1","SeriesName":"断连保护剧","ParentIndexNumber":1,"IndexNumber":1,"Path":"/1"}],"TotalRecordCount":1}`)
		default:
			t.Fatalf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer ts.Close()
	db := setupShadowTestEnv(t, ts.URL)

	reqCtx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟客户端连接已提前断开

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/emby/shadow/sync", nil).WithContext(reqCtx)

	triggerEmbyShadowSync(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	got, err := store.EmbyShadowEpisodes.ListEpisodes(db, 4444, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("episodes after canceled request ctx = %#v, err=%v; want 1 saved", got, err)
	}
}
