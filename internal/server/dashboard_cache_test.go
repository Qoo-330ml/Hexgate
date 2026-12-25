package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

// fakeEmby 模拟 Emby 的两个统计接口，并记录各接口被请求的次数。
type fakeEmby struct {
	mu             sync.Mutex
	countsRequests int
	usersRequests  int
	countsStatus   int
	usersStatus    int
	delay          time.Duration
	movies         int
	series         int
	users          int
}

func (f *fakeEmby) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/Items/Counts", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.countsRequests++
		status, movies, series, delay := f.countsStatus, f.movies, f.series, f.delay
		f.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MovieCount":  movies,
			"SeriesCount": series,
			"ItemCount":   movies + series,
		})
	})
	mux.HandleFunc("/Users", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.usersRequests++
		status, users, delay := f.usersStatus, f.users, f.delay
		f.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		list := make([]map[string]any, 0, users)
		for i := 0; i < users; i++ {
			list = append(list, map[string]any{"Id": fmt.Sprintf("user-%d", i)})
		}
		_ = json.NewEncoder(w).Encode(list)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func (f *fakeEmby) requests() (counts, users int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.countsRequests, f.usersRequests
}

// setStatus 在测试中途切换两个接口的响应状态（0 表示 200）。
func (f *fakeEmby) setStatus(countsStatus, usersStatus int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.countsStatus = countsStatus
	f.usersStatus = usersStatus
}

// withEmbyStatsCache 用给定的 TTL 替换包级缓存，测试结束后还原。
func withEmbyStatsCache(t *testing.T, successTTL, failureTTL time.Duration) *embyStatsCache {
	t.Helper()
	cache := newEmbyStatsCache()
	cache.successTTL = successTTL
	cache.failureTTL = failureTTL
	old := dashboardEmbyStatsCache
	dashboardEmbyStatsCache = cache
	t.Cleanup(func() { dashboardEmbyStatsCache = old })
	return cache
}

func withDashboardConfig(t *testing.T, cfg *gcfg.Config) {
	t.Helper()
	old := configPath
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	if err := gcfg.Save(configPath, cfg); err != nil {
		t.Fatalf("保存测试配置失败: %v", err)
	}
	t.Cleanup(func() { configPath = old })
}

func callGetEmbyStats(t *testing.T) (int, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/dashboard/emby-stats", nil)
	getEmbyStats(c)

	var out map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析 getEmbyStats 响应失败: %v (body=%s)", err, recorder.Body.String())
	}
	return recorder.Code, out
}

func embyStatsInt(t *testing.T, stats map[string]any, key string) int {
	t.Helper()
	value, ok := stats[key].(float64)
	if !ok {
		t.Fatalf("字段 %s 类型异常: %#v", key, stats[key])
	}
	return int(value)
}

func TestGetEmbyStatsCachesRemoteResultsUntilTTL(t *testing.T) {
	withEmbyStatsCache(t, 80*time.Millisecond, time.Minute)
	fake := &fakeEmby{movies: 7, series: 3, users: 2}
	server := fake.start(t)
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-a"}})

	code, stats := callGetEmbyStats(t)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if stats["available"] != true || embyStatsInt(t, stats, "movies") != 7 || embyStatsInt(t, stats, "series") != 3 || embyStatsInt(t, stats, "users") != 2 {
		t.Fatalf("首次统计结果异常: %#v", stats)
	}
	if counts, users := fake.requests(); counts != 1 || users != 1 {
		t.Fatalf("首次请求次数 = %d/%d, want 1/1", counts, users)
	}

	// 第二次调用命中缓存，不应产生新的远端请求。
	_, stats = callGetEmbyStats(t)
	if embyStatsInt(t, stats, "movies") != 7 || stats["available"] != true {
		t.Fatalf("缓存命中结果异常: %#v", stats)
	}
	if counts, users := fake.requests(); counts != 1 || users != 1 {
		t.Fatalf("缓存命中后请求次数 = %d/%d, want 1/1", counts, users)
	}

	// 过期后重新拉取。
	time.Sleep(160 * time.Millisecond)
	_, stats = callGetEmbyStats(t)
	if embyStatsInt(t, stats, "movies") != 7 {
		t.Fatalf("过期后统计结果异常: %#v", stats)
	}
	if counts, users := fake.requests(); counts != 2 || users != 2 {
		t.Fatalf("缓存过期后请求次数 = %d/%d, want 2/2", counts, users)
	}
}

func TestGetEmbyStatsFailureCachedForFailureTTL(t *testing.T) {
	withEmbyStatsCache(t, time.Hour, 60*time.Millisecond)
	fake := &fakeEmby{countsStatus: http.StatusInternalServerError, usersStatus: http.StatusInternalServerError, movies: 7, series: 3, users: 2}
	server := fake.start(t)
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-a"}})

	_, stats := callGetEmbyStats(t)
	if stats["available"] != false || embyStatsInt(t, stats, "movies") != 0 || embyStatsInt(t, stats, "users") != 0 {
		t.Fatalf("失败结果异常: %#v", stats)
	}
	if counts, users := fake.requests(); counts != 1 || users != 1 {
		t.Fatalf("首次请求次数 = %d/%d, want 1/1", counts, users)
	}

	// 失败结果只在失败 TTL 内复用，不会像成功结果那样缓存 45 秒。
	_, stats = callGetEmbyStats(t)
	if stats["available"] != false {
		t.Fatalf("失败缓存命中结果异常: %#v", stats)
	}
	if counts, _ := fake.requests(); counts != 1 {
		t.Fatalf("短 TTL 内不应重新请求, counts = %d", counts)
	}

	time.Sleep(120 * time.Millisecond)
	_, stats = callGetEmbyStats(t)
	if stats["available"] != false {
		t.Fatalf("失败缓存过期后结果异常: %#v", stats)
	}
	if counts, _ := fake.requests(); counts != 2 {
		t.Fatalf("失败缓存过期后应重新请求, counts = %d", counts)
	}
}

func TestGetEmbyStatsFailureNotCachedWhenFailureTTLDisabled(t *testing.T) {
	withEmbyStatsCache(t, time.Hour, 0)
	fake := &fakeEmby{countsStatus: http.StatusBadGateway, usersStatus: http.StatusBadGateway}
	server := fake.start(t)
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-a"}})

	for i := 0; i < 2; i++ {
		_, stats := callGetEmbyStats(t)
		if stats["available"] != false {
			t.Fatalf("第 %d 次失败结果异常: %#v", i+1, stats)
		}
	}
	if counts, users := fake.requests(); counts != 2 || users != 2 {
		t.Fatalf("失败结果不应被缓存, 请求次数 = %d/%d, want 2/2", counts, users)
	}
}

func TestGetEmbyStatsCacheInvalidatedByConfigChange(t *testing.T) {
	withEmbyStatsCache(t, time.Hour, time.Hour)
	fake := &fakeEmby{movies: 1, series: 1, users: 1}
	server := fake.start(t)
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-a"}})

	callGetEmbyStats(t)
	callGetEmbyStats(t)
	if counts, _ := fake.requests(); counts != 1 {
		t.Fatalf("同配置应命中缓存, counts = %d", counts)
	}

	// API Key 变化（key 变化）后缓存自动失效。
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-b"}})
	callGetEmbyStats(t)
	if counts, _ := fake.requests(); counts != 2 {
		t.Fatalf("配置变化后应重新请求, counts = %d", counts)
	}
}

func setupDashboardTestStore(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "dashboard-test.db")
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(
		&database.SystemLog{},
		&database.EmbyShadowEpisode{},
		&database.PlaybackDailyStat{},
		&database.PlaybackStatDedupe{},
	); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	oldStore := store
	store = &database.Store{
		DB:                 db,
		SystemLogs:         database.NewSystemLogStore(),
		PlaybackStats:      database.NewPlaybackStatStore(),
		EmbyShadowEpisodes: database.NewEmbyShadowEpisodeStore(),
	}
	t.Cleanup(func() { store = oldStore })
	return db
}

func callDashboardOverview(t *testing.T, target string) (int, map[string]json.RawMessage) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, target, nil)
	getDashboardOverview(c)

	var out map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析 overview 响应失败: %v (body=%s)", err, recorder.Body.String())
	}
	return recorder.Code, out
}

func TestDashboardOverviewConcurrentRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDashboardTestStore(t)
	fake := &fakeEmby{movies: 4, series: 2, users: 3}
	server := fake.start(t)
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-a"}})
	withEmbyStatsCache(t, time.Minute, time.Minute)

	wantKeys := []string{
		"status", "system_stats", "emby_stats", "emby_monitor",
		"watch_calendar", "scheduled_tasks", "playback_heatmap",
	}

	const workers = 8
	var wg sync.WaitGroup
	failures := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/dashboard/overview", nil)
			getDashboardOverview(c)
			if recorder.Code != http.StatusOK {
				failures <- fmt.Sprintf("status = %d, body = %s", recorder.Code, recorder.Body.String())
				return
			}
			var out map[string]json.RawMessage
			if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
				failures <- fmt.Sprintf("解析响应失败: %v", err)
				return
			}
			if len(out) != len(wantKeys) {
				failures <- fmt.Sprintf("响应字段数 = %d, want %d (%v)", len(out), len(wantKeys), out)
				return
			}
			for _, key := range wantKeys {
				value, ok := out[key]
				if !ok {
					failures <- fmt.Sprintf("缺少字段 %s", key)
					return
				}
				if key == "status" || key == "system_stats" || key == "emby_stats" {
					if strings.TrimSpace(string(value)) == "null" || strings.TrimSpace(string(value)) == "" {
						failures <- fmt.Sprintf("字段 %s 不应为空: %s", key, value)
						return
					}
				}
			}
			var stats struct {
				Available bool `json:"available"`
				Movies    int  `json:"movies"`
				Series    int  `json:"series"`
				Users     int  `json:"users"`
			}
			if err := json.Unmarshal(out["emby_stats"], &stats); err != nil {
				failures <- fmt.Sprintf("解析 emby_stats 失败: %v", err)
				return
			}
			if !stats.Available || stats.Movies != 4 || stats.Series != 2 || stats.Users != 3 {
				failures <- fmt.Sprintf("emby_stats 内容异常: %+v", stats)
			}
		}()
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
}

func TestDashboardOverviewKeepsStatusErrorSemantics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDashboardTestStore(t)
	old := configPath
	configPath = filepath.Join(t.TempDir(), "missing-config.yaml")
	t.Cleanup(func() { configPath = old })

	code, out := callDashboardOverview(t, "/api/dashboard/overview")
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%v)", code, out)
	}
	var payload struct {
		Error string `json:"error"`
	}
	raw, _ := json.Marshal(out)
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解析错误响应失败: %v", err)
	}
	if payload.Error != "加载系统状态失败" {
		t.Fatalf("error = %q, want %q", payload.Error, "加载系统状态失败")
	}

	// scope=system 只依赖 systemStats，配置读取失败时仍返回 200。
	code, out = callDashboardOverview(t, "/api/dashboard/overview?scope=system")
	if code != http.StatusOK {
		t.Fatalf("scope=system status = %d, want 200 (body=%v)", code, out)
	}
	if _, ok := out["system_stats"]; !ok || len(out) != 1 {
		t.Fatalf("scope=system 响应字段异常: %v", out)
	}
}

func TestEmbyStatsCacheDefaults(t *testing.T) {
	// 失败 TTL 不能小于前端的 30 秒轮询间隔，否则每次刷新都会重新阻塞在 Emby 超时上。
	if embyStatsFailureCacheTTL < 30*time.Second {
		t.Fatalf("失败 TTL = %v, 需不小于前端 30 秒轮询间隔", embyStatsFailureCacheTTL)
	}
	if embyStatsCacheTTL <= embyStatsFailureCacheTTL {
		t.Fatalf("成功 TTL = %v 应大于失败 TTL = %v", embyStatsCacheTTL, embyStatsFailureCacheTTL)
	}
	if embyStatsHTTPTimeout <= 0 {
		t.Fatalf("HTTP 超时 = %v, 必须为正", embyStatsHTTPTimeout)
	}
}

func TestFetchEmbyStatsRemoteCompleteness(t *testing.T) {
	cases := []struct {
		name          string
		countsStatus  int
		usersStatus   int
		wantComplete  bool
		wantAvailable bool
		wantMovies    int
		wantSeries    int
		wantUsers     int
	}{
		{name: "两个都成功", wantComplete: true, wantAvailable: true, wantMovies: 6, wantSeries: 2, wantUsers: 4},
		{name: "Users 失败", usersStatus: http.StatusInternalServerError, wantComplete: false, wantAvailable: true, wantMovies: 6, wantSeries: 2, wantUsers: 0},
		{name: "Counts 失败", countsStatus: http.StatusInternalServerError, wantComplete: false, wantAvailable: true, wantMovies: 0, wantSeries: 0, wantUsers: 4},
		{name: "两个都失败", countsStatus: http.StatusBadGateway, usersStatus: http.StatusBadGateway, wantComplete: false, wantAvailable: false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeEmby{countsStatus: tc.countsStatus, usersStatus: tc.usersStatus, movies: 6, series: 2, users: 4}
			server := fake.start(t)

			got := fetchEmbyStatsRemote(server.URL, "key-a")
			if got.complete != tc.wantComplete {
				t.Fatalf("complete = %v, want %v", got.complete, tc.wantComplete)
			}
			if got.available != tc.wantAvailable {
				t.Fatalf("available = %v, want %v", got.available, tc.wantAvailable)
			}
			if got.movies != tc.wantMovies || got.series != tc.wantSeries || got.users != tc.wantUsers {
				t.Fatalf("统计值 = %+v, want movies=%d series=%d users=%d", got, tc.wantMovies, tc.wantSeries, tc.wantUsers)
			}
		})
	}
}

func TestGetEmbyStatsPartialFailureUsesFailureTTL(t *testing.T) {
	// 成功 TTL 设得很长，若部分失败被当成成功缓存，下面等待失败 TTL 后就不会重新请求。
	withEmbyStatsCache(t, time.Hour, 40*time.Millisecond)
	fake := &fakeEmby{usersStatus: http.StatusInternalServerError, movies: 6, series: 2, users: 4}
	server := fake.start(t)
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-a"}})

	_, stats := callGetEmbyStats(t)
	if stats["available"] != true || embyStatsInt(t, stats, "movies") != 6 || embyStatsInt(t, stats, "series") != 2 || embyStatsInt(t, stats, "users") != 0 {
		t.Fatalf("部分失败结果异常: %#v", stats)
	}
	if counts, users := fake.requests(); counts != 1 || users != 1 {
		t.Fatalf("首次请求次数 = %d/%d, want 1/1", counts, users)
	}

	// 部分失败按失败 TTL 缓存，紧接着的调用仍然命中缓存。
	_, stats = callGetEmbyStats(t)
	if embyStatsInt(t, stats, "movies") != 6 || embyStatsInt(t, stats, "users") != 0 {
		t.Fatalf("失败缓存命中结果异常: %#v", stats)
	}
	if counts, _ := fake.requests(); counts != 1 {
		t.Fatalf("失败 TTL 内不应重新请求, counts = %d", counts)
	}

	// 失败 TTL 过后 Emby 恢复，应重新拉取到完整结果。
	fake.setStatus(0, 0)
	time.Sleep(120 * time.Millisecond)
	_, stats = callGetEmbyStats(t)
	if stats["available"] != true || embyStatsInt(t, stats, "users") != 4 {
		t.Fatalf("恢复后结果异常: %#v", stats)
	}
	if counts, users := fake.requests(); counts != 2 || users != 2 {
		t.Fatalf("失败 TTL 过后应重新请求, 请求次数 = %d/%d, want 2/2", counts, users)
	}
}

func TestEmbyStatsRemoteConcurrentMissIsCoalesced(t *testing.T) {
	withEmbyStatsCache(t, time.Minute, time.Minute)
	// 让远端请求慢一些，保证 N 个并发调用确实都在冷缓存阶段进入 singleflight。
	fake := &fakeEmby{movies: 5, series: 2, users: 3, delay: 60 * time.Millisecond}
	server := fake.start(t)

	const workers = 12
	results := make([]embyStatsRemote, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = loadEmbyStatsRemote(server.URL, "key-coalesce")
		}(i)
	}
	wg.Wait()

	if counts, users := fake.requests(); counts != 1 || users != 1 {
		t.Fatalf("并发冷缓存请求应被合并为一组, 请求次数 = %d/%d, want 1/1", counts, users)
	}
	for i, result := range results {
		if !result.complete || !result.available || result.movies != 5 || result.series != 2 || result.users != 3 {
			t.Fatalf("第 %d 个并发结果异常: %+v", i, result)
		}
	}
}

// withOverviewPanelCollector 临时替换总览的子处理函数采集器，测试结束后还原。
func withOverviewPanelCollector(t *testing.T, replace func(parent *gin.Context, handler gin.HandlerFunc, rawQuery string) (gin.H, error)) {
	t.Helper()
	old := overviewPanelCollector
	overviewPanelCollector = replace
	t.Cleanup(func() { overviewPanelCollector = old })
}

func TestRunOverviewPanelRecoversPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withOverviewPanelCollector(t, func(parent *gin.Context, handler gin.HandlerFunc, rawQuery string) (gin.H, error) {
		panic("panel boom")
	})

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/dashboard/overview", nil)

	result := runOverviewPanel(c, getStatus, "")
	if result.err == nil {
		t.Fatal("子处理函数 panic 应被转换为错误")
	}
	if result.payload != nil {
		t.Fatalf("panic 后不应有 payload: %#v", result.payload)
	}
}

func TestDashboardOverviewPanickingOptionalPanelKeepsOtherFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDashboardTestStore(t)
	withDashboardConfig(t, &gcfg.Config{})
	withOverviewPanelCollector(t, func(parent *gin.Context, handler gin.HandlerFunc, rawQuery string) (gin.H, error) {
		if reflect.ValueOf(handler).Pointer() == reflect.ValueOf(getEmbyMonitorStatus).Pointer() {
			panic("injected monitor panic")
		}
		return collectHandlerJSON(parent, handler, rawQuery)
	})

	code, out := callDashboardOverview(t, "/api/dashboard/overview")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, out)
	}
	if _, ok := out["status"]; !ok {
		t.Fatalf("其它字段应仍然存在: %v", out)
	}
}

func TestDashboardOverviewPanickingStatusReturnsError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDashboardTestStore(t)
	withDashboardConfig(t, &gcfg.Config{})
	withOverviewPanelCollector(t, func(parent *gin.Context, handler gin.HandlerFunc, rawQuery string) (gin.H, error) {
		if reflect.ValueOf(handler).Pointer() == reflect.ValueOf(getStatus).Pointer() {
			panic("injected status panic")
		}
		return collectHandlerJSON(parent, handler, rawQuery)
	})

	code, out := callDashboardOverview(t, "/api/dashboard/overview")
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%v)", code, out)
	}
	var payload struct {
		Error string `json:"error"`
	}
	raw, _ := json.Marshal(out)
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解析错误响应失败: %v", err)
	}
	if payload.Error != "加载系统状态失败" {
		t.Fatalf("error = %q, want %q", payload.Error, "加载系统状态失败")
	}
}

func TestDashboardOverviewPanelsScopeOmitsSystemStats(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDashboardTestStore(t)
	fake := &fakeEmby{movies: 4, series: 2, users: 3}
	server := fake.start(t)
	withDashboardConfig(t, &gcfg.Config{Emby: gcfg.EmbyConfig{URL: server.URL, APIKey: "key-a"}})
	withEmbyStatsCache(t, time.Minute, time.Minute)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/dashboard/overview?scope=panels", nil)
	getDashboardOverview(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["system_stats"]; ok {
		t.Fatalf("scope=panels 不应包含 system_stats: %v", out)
	}
	for _, key := range []string{"status", "emby_stats", "emby_monitor", "watch_calendar", "scheduled_tasks", "playback_heatmap"} {
		if _, ok := out[key]; !ok {
			t.Fatalf("缺少字段 %s", key)
		}
	}
}
