package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestList115ManagedFilesServesSQLiteCacheWithoutDriver(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tmpDir := t.TempDir()
	cfgFile := filepath.Join(tmpDir, "config.yaml")
	cfg := &gcfg.Config{}
	// 使用故意无效的 Cookie：如果代码路径误创建远端驱动或触发 LoginCheck/ListFiles，必然失败报错。
	cfg.Cookies.MainCookies = []gcfg.CookieEntry{
		{
			Name:    "demo-115",
			Enabled: true,
			Cookie:  "UID=invalid_0_0; CID=invalid; SEID=invalid",
		},
	}
	if err := gcfg.Save(cfgFile, cfg); err != nil {
		t.Fatal(err)
	}

	origConfigPath := configPath
	configPath = cfgFile
	t.Cleanup(func() {
		configPath = origConfigPath
		gcfg.InvalidateCache(cfgFile)
	})

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&database.RemoteFileDirCache{}, &database.RemoteFileCache{}); err != nil {
		t.Fatal(err)
	}

	origStore := store
	store = &database.Store{
		DB:          db,
		RemoteFiles: database.NewRemoteFileCacheStore(),
	}
	t.Cleanup(func() { store = origStore })

	ident, err := resolveManagedCloudIdentityWithConfig(cfg, "demo-115")
	if err != nil {
		t.Fatalf("resolveManagedCloudIdentityWithConfig failed: %v", err)
	}
	if err := store.RemoteFiles.ReplaceChildren(db, database.RemoteFileDirCache{
		DriverName: ident.CacheKey,
		Path:       "Movies",
		FolderID:   "cid-movies",
	}, []database.RemoteFileCache{
		{
			DriverName: ident.CacheKey,
			ParentPath: "Movies",
			Path:       "Movies/Dune.mkv",
			FileID:     "f-1",
			ParentID:   "cid-movies",
			Name:       "Dune.mkv",
			IsDir:      false,
			Size:       1024 * 1024,
			PickCode:   "pc1",
		},
	}); err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.GET("/api/files/115/list", list115ManagedFiles)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/files/115/list?driver_name=demo-115&path=Movies", nil)
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Cached      bool          `json:"cached"`
		StorageType string        `json:"storage_type"`
		Files       []managedFile `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if !payload.Cached {
		t.Fatal("expected cached=true on warm SQLite directory cache")
	}
	if len(payload.Files) != 1 || payload.Files[0].Name != "Dune.mkv" {
		t.Fatalf("unexpected cached files: %+v", payload.Files)
	}
}

func TestGetLogsSingleAggregateQueryAndExactTotals(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Level: "info", Category: "system", Message: "m1"},
		database.SystemLog{Level: "info", Category: "system", Message: "m2"},
		database.SystemLog{Level: "success", Category: "system", Message: "m3"},
		database.SystemLog{Level: "warn", Category: "system", Message: "m4"},
		database.SystemLog{Level: "warning", Category: "system", Message: "m5"},
		database.SystemLog{Level: "error", Category: "system", Message: "m6"},
		database.SystemLog{Level: "info", Category: "playback_route", Message: "hidden"},
	)

	var queryCount atomic.Int64
	if err := db.Callback().Query().Before("gorm:query").Register("wave4_count_log_queries", func(tx *gorm.DB) {
		queryCount.Add(1)
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		query     string
		wantTotal int64
	}{
		{name: "all visible", query: "limit=50&page=1", wantTotal: 6},
		{name: "warn merges warning", query: "level=warn&limit=50&page=1", wantTotal: 2},
		{name: "error exact", query: "level=error&limit=50&page=1", wantTotal: 1},
		{name: "multi level", query: "level=info,error&limit=50&page=1", wantTotal: 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queryCount.Store(0)
			resp := performGetLogs(t, tc.query)
			if resp.Total != tc.wantTotal {
				t.Fatalf("total = %d, want %d", resp.Total, tc.wantTotal)
			}
			// 仅执行 2 条 SQL（1 次 GROUP BY level 聚合 + 1 次分页取数），不再额外执行 COUNT(*)。
			if got := queryCount.Load(); got != 2 {
				t.Fatalf("SQL query count = %d, want 2 (single aggregate + page fetch)", got)
			}
			if resp.LevelCounts["info"] != 2 || resp.LevelCounts["success"] != 1 || resp.LevelCounts["warn"] != 2 || resp.LevelCounts["error"] != 1 {
				t.Fatalf("unexpected level_counts = %+v", resp.LevelCounts)
			}
		})
	}
}

func TestExportLogsStreamsTextFormat(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Level: "info", Category: "system", Message: "first entry"},
		database.SystemLog{Level: "error", Category: "system", Message: "second entry"},
	)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/logs/export", exportLogs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/logs/export?format=text&limit=10", nil)
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain*", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "first entry") || !strings.Contains(body, "second entry") || !strings.HasSuffix(body, "\n") {
		t.Fatalf("unexpected streamed export body: %q", body)
	}
}

func setupHeatmapTestDB(t testing.TB, rowCount int) (*gorm.DB, *atomic.Int64) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&database.SystemLog{}, &database.PlaybackDailyStat{}, &database.PlaybackStatDedupe{}, &database.EmbyPlaybackSession{}); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	base := time.Date(now.Year(), now.Month(), now.Day(), 10, 15, 0, 0, now.Location())
	dailyCounts := make(map[string]int)
	for i := 0; i < rowCount; i++ {
		dayOffset := i % 30
		dateStr := base.AddDate(0, 0, -dayOffset).Format("2006-01-02")
		dailyCounts[dateStr]++
	}
	rows := make([]database.PlaybackDailyStat, 0, len(dailyCounts))
	for dateStr, count := range dailyCounts {
		rows = append(rows, database.PlaybackDailyStat{
			Date:      dateStr,
			Count:     count,
			UpdatedAt: now,
		})
	}
	if len(rows) > 0 {
		if err := db.CreateInBatches(&rows, 200).Error; err != nil {
			t.Fatal(err)
		}
	}

	var queries atomic.Int64
	if err := db.Callback().Query().Before("gorm:query").Register("wave4_count_heatmap_queries", func(tx *gorm.DB) {
		queries.Add(1)
	}); err != nil {
		t.Fatal(err)
	}

	origStore := store
	store = &database.Store{
		DB:            db,
		SystemLogs:    database.NewSystemLogStore(),
		PlaybackStats: database.NewPlaybackStatStore(),
	}
	invalidateEmbyHeatmapCache()
	t.Cleanup(func() {
		store = origStore
		invalidateEmbyHeatmapCache()
	})
	return db, &queries
}

func TestEmbyPlaybackHeatmapCachesAcrossPolls(t *testing.T) {
	_, queries := setupHeatmapTestDB(t, 12)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/emby/monitor/heatmap", getEmbyPlaybackHeatmap)

	var lastPayload embyHeatmapPayload
	for i := 0; i < 10; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/emby/monitor/heatmap", nil)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("poll #%d status = %d, body = %s", i, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &lastPayload); err != nil {
			t.Fatalf("decode heatmap failed: %v", err)
		}
	}

	if got := queries.Load(); got != 1 {
		t.Fatalf("SQL queries across 10 heatmap polls = %d, want 1", got)
	}
	if len(lastPayload.Points) != 12*7 {
		t.Fatalf("points = %d, want %d", len(lastPayload.Points), 12*7)
	}
	if len(lastPayload.Weeks) != 12 {
		t.Fatalf("weeks = %d, want 12", len(lastPayload.Weeks))
	}
	if lastPayload.Total != 12 || lastPayload.MaxCount < 1 {
		t.Fatalf("unexpected totals: total=%d max=%d", lastPayload.Total, lastPayload.MaxCount)
	}

	// refresh=1 应强制穿透缓存重新查询
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/emby/monitor/heatmap?refresh=1", nil)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d", rec.Code)
	}
	if got := queries.Load(); got != 2 {
		t.Fatalf("SQL queries after refresh=1 = %d, want 2", got)
	}
}

func BenchmarkEmbyPlaybackHeatmap_Cached(b *testing.B) {
	setupHeatmapTestDB(b, 500)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/emby/monitor/heatmap", getEmbyPlaybackHeatmap)

	// Warm cache
	warmRec := httptest.NewRecorder()
	router.ServeHTTP(warmRec, httptest.NewRequest(http.MethodGet, "/api/emby/monitor/heatmap", nil))
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warm status = %d", warmRec.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/emby/monitor/heatmap", nil))
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d", rec.Code)
		}
	}
}

func BenchmarkEmbyPlaybackHeatmap_Compute(b *testing.B) {
	db, _ := setupHeatmapTestDB(b, 500)
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		payload, err := computeEmbyPlaybackHeatmapJSON(db, now)
		if err != nil || len(payload) == 0 {
			b.Fatalf("compute failed: err=%v len=%d", err, len(payload))
		}
	}
}
