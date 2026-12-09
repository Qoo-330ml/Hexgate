package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

func TestLogLevelsForFilterMergesWarningAliases(t *testing.T) {
	want := []string{"warn", "warning"}
	for _, level := range []string{"warn", "warning"} {
		if got := logLevelsForFilter(level); !reflect.DeepEqual(got, want) {
			t.Fatalf("logLevelsForFilter(%q) = %#v, want %#v", level, got, want)
		}
	}
}

func TestLogLevelsForFilterKeepsExactLevels(t *testing.T) {
	if got := logLevelsForFilter("error"); !reflect.DeepEqual(got, []string{"error"}) {
		t.Fatalf("logLevelsForFilter(error) = %#v", got)
	}
	if got := logLevelsForFilter(""); got != nil {
		t.Fatalf("logLevelsForFilter(empty) = %#v", got)
	}
}

type testLogEntry struct {
	ID       uint   `json:"id"`
	Time     string `json:"time"`
	Level    string `json:"level"`
	Category string `json:"category"`
	Message  string `json:"message"`
	Metadata string `json:"metadata,omitempty"`
}

type testLogsResponse struct {
	Entries     []testLogEntry   `json:"entries"`
	Total       int64            `json:"total"`
	Page        int              `json:"page"`
	TotalPages  int              `json:"total_pages"`
	LatestID    uint             `json:"latest_id"`
	Truncated   bool             `json:"truncated"`
	LevelCounts map[string]int64 `json:"level_counts"`
}

func setupLogsTestDB(t *testing.T) *gorm.DB {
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
	if err := db.AutoMigrate(&database.SystemLog{}); err != nil {
		t.Fatal(err)
	}
	original := store
	t.Cleanup(func() { store = original })
	store = &database.Store{DB: db, SystemLogs: database.NewSystemLogStore()}
	return db
}

func seedLogs(t *testing.T, db *gorm.DB, entries ...database.SystemLog) []database.SystemLog {
	t.Helper()
	return seedLogsWithBase(t, db, time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC), entries...)
}

// seedLogsWithBase 与 seedLogs 相同，但可以指定时间基准。搜索类用例必须把数据
// 放在相对当前时间的位置，否则会被搜索时间窗口（默认 7 天）过滤掉。
func seedLogsWithBase(t *testing.T, db *gorm.DB, base time.Time, entries ...database.SystemLog) []database.SystemLog {
	t.Helper()
	var created []database.SystemLog
	for i, entry := range entries {
		if entry.Level == "" {
			entry.Level = "info"
		}
		if entry.Category == "" {
			entry.Category = "system"
		}
		if entry.CreatedAt.IsZero() {
			entry.CreatedAt = base.Add(time.Duration(i) * time.Second)
		}
		if err := db.Create(&entry).Error; err != nil {
			t.Fatal(err)
		}
		created = append(created, entry)
	}
	return created
}

func performGetLogs(t *testing.T, query string) testLogsResponse {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/logs", getLogs)

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/logs?"+query, nil)
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/logs?%s status = %d, body = %s", query, recorder.Code, recorder.Body.String())
	}
	var resp testLogsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v (body = %s)", err, recorder.Body.String())
	}
	return resp
}

func uintToString(value uint) string {
	return strconv.FormatUint(uint64(value), 10)
}

func TestGetLogsAfterIDReturnsOnlyNewerEntries(t *testing.T) {
	db := setupLogsTestDB(t)
	logs := seedLogs(t, db,
		database.SystemLog{Message: "first"},
		database.SystemLog{Message: "second"},
		database.SystemLog{Message: "third"},
		database.SystemLog{Message: "fourth"},
		database.SystemLog{Message: "fifth"},
	)
	cursor := logs[2].ID

	resp := performGetLogs(t, "after_id="+uintToString(cursor)+"&include_total=false")

	if len(resp.Entries) != 2 {
		t.Fatalf("entries = %d, want 2 (%+v)", len(resp.Entries), resp.Entries)
	}
	if resp.Entries[0].Message != "fifth" || resp.Entries[1].Message != "fourth" {
		t.Fatalf("incremental order = %q, %q; want id DESC fifth, fourth", resp.Entries[0].Message, resp.Entries[1].Message)
	}
	if resp.Entries[0].ID != logs[4].ID || resp.Entries[1].ID != logs[3].ID {
		t.Fatalf("incremental ids = %d, %d; want %d, %d", resp.Entries[0].ID, resp.Entries[1].ID, logs[4].ID, logs[3].ID)
	}
	if resp.LatestID != logs[4].ID {
		t.Fatalf("latest_id = %d, want %d", resp.LatestID, logs[4].ID)
	}
	if resp.Truncated {
		t.Fatal("2 new rows with limit 50 must not be reported as truncated")
	}
	if resp.Total != 0 || resp.TotalPages != 1 {
		t.Fatalf("include_total=false returned total=%d total_pages=%d, want 0/1", resp.Total, resp.TotalPages)
	}
}

func TestGetLogsAfterIDWithNoNewEntriesEchoesCursor(t *testing.T) {
	db := setupLogsTestDB(t)
	logs := seedLogs(t, db,
		database.SystemLog{Message: "first"},
		database.SystemLog{Message: "second"},
	)
	cursor := logs[len(logs)-1].ID

	resp := performGetLogs(t, "after_id="+uintToString(cursor))

	if len(resp.Entries) != 0 {
		t.Fatalf("entries = %d, want 0 (%+v)", len(resp.Entries), resp.Entries)
	}
	if resp.LatestID != cursor {
		t.Fatalf("latest_id = %d, want echoed cursor %d", resp.LatestID, cursor)
	}
	if resp.Truncated {
		t.Fatal("empty incremental window must not be reported as truncated")
	}
}

// 增量窗口被 limit 截断时必须显式上报 truncated=true，客户端据此回退全量拉取，
// 避免把 latest_id 直接推到最大 id 而永久丢掉中间的记录。
func TestGetLogsAfterIDReportsTruncatedWindow(t *testing.T) {
	db := setupLogsTestDB(t)
	base := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	seed := make([]database.SystemLog, 0, 60)
	for i := 0; i < 60; i++ {
		seed = append(seed, database.SystemLog{
			Message:   "bulk",
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	logs := seedLogs(t, db, seed...)
	cursor := logs[4].ID // 其后有 55 条新记录

	resp := performGetLogs(t, "after_id="+uintToString(cursor)+"&limit=10&page=3")

	if len(resp.Entries) != 10 {
		t.Fatalf("entries = %d, want limit 10", len(resp.Entries))
	}
	if !resp.Truncated {
		t.Fatal("55 new rows with limit 10 must be reported as truncated")
	}
	if resp.LatestID != logs[len(logs)-1].ID {
		t.Fatalf("latest_id = %d, want newest id %d", resp.LatestID, logs[len(logs)-1].ID)
	}
	if resp.Entries[0].ID != logs[len(logs)-1].ID || resp.Entries[0].Time != logs[len(logs)-1].CreatedAt.Format(time.RFC3339) {
		t.Fatalf("newest entry = %+v, want id %d time %q", resp.Entries[0], logs[len(logs)-1].ID, logs[len(logs)-1].CreatedAt.Format(time.RFC3339))
	}
	// 增量分支忽略分页偏移：最新一条必须出现在结果里，而不是被 offset 跳过。
	if resp.Page != 3 {
		t.Fatalf("page = %d, want echoed 3", resp.Page)
	}
}

// 恰好 limit 条新记录时不算截断（多查 1 条的边界）。
func TestGetLogsAfterIDNotTruncatedAtExactLimit(t *testing.T) {
	db := setupLogsTestDB(t)
	base := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	seed := make([]database.SystemLog, 0, 20)
	for i := 0; i < 20; i++ {
		seed = append(seed, database.SystemLog{
			Message:   "bulk",
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	logs := seedLogs(t, db, seed...)
	cursor := logs[9].ID // 其后正好 10 条

	resp := performGetLogs(t, "after_id="+uintToString(cursor)+"&limit=10")

	if len(resp.Entries) != 10 {
		t.Fatalf("entries = %d, want 10", len(resp.Entries))
	}
	if resp.Truncated {
		t.Fatal("exactly limit new rows must not be reported as truncated")
	}
	if resp.Entries[0].ID != logs[19].ID || resp.Entries[9].ID != logs[10].ID {
		t.Fatalf("entries ids = %d..%d, want %d..%d", resp.Entries[0].ID, resp.Entries[9].ID, logs[19].ID, logs[10].ID)
	}
}

func TestGetLogsAfterIDAppliesFilters(t *testing.T) {
	db := setupLogsTestDB(t)
	// 搜索分支默认带 7 天窗口，数据必须落在窗口内。
	logs := seedLogsWithBase(t, db, time.Now().Add(-time.Hour),
		database.SystemLog{Level: "info", Message: "old search hit"},
		database.SystemLog{Level: "info", Message: "new unrelated"},
		database.SystemLog{Level: "info", Message: "new search hit"},
		database.SystemLog{Level: "error", Message: "new search error"},
	)
	cursor := logs[0].ID

	resp := performGetLogs(t, "after_id="+uintToString(cursor)+"&search=search")
	if len(resp.Entries) != 2 {
		t.Fatalf("search incremental entries = %d, want 2 (%+v)", len(resp.Entries), resp.Entries)
	}
	if resp.Entries[0].Message != "new search error" || resp.Entries[1].Message != "new search hit" {
		t.Fatalf("search incremental entries = %+v", resp.Entries)
	}

	resp = performGetLogs(t, "after_id="+uintToString(cursor)+"&level=error")
	if len(resp.Entries) != 1 || resp.Entries[0].Message != "new search error" {
		t.Fatalf("level incremental entries = %+v", resp.Entries)
	}
	if resp.LatestID != logs[3].ID {
		t.Fatalf("latest_id = %d, want %d", resp.LatestID, logs[3].ID)
	}
}

func TestGetLogsWithoutAfterIDKeepsLegacyPagedResponse(t *testing.T) {
	db := setupLogsTestDB(t)
	logs := seedLogs(t, db,
		database.SystemLog{Message: "first"},
		database.SystemLog{Message: "second"},
		database.SystemLog{Message: "third"},
	)

	first := performGetLogs(t, "limit=2")
	if len(first.Entries) != 2 {
		t.Fatalf("page 1 entries = %d, want 2", len(first.Entries))
	}
	if first.Entries[0].Message != "third" || first.Entries[1].Message != "second" {
		t.Fatalf("page 1 order = %+v, want created_at DESC", first.Entries)
	}
	if first.Total != 3 || first.Page != 1 || first.TotalPages != 2 {
		t.Fatalf("page 1 meta = total %d page %d pages %d, want 3/1/2", first.Total, first.Page, first.TotalPages)
	}
	if first.LatestID != logs[2].ID {
		t.Fatalf("page 1 latest_id = %d, want %d", first.LatestID, logs[2].ID)
	}
	if first.Entries[0].ID != logs[2].ID || first.Entries[1].ID != logs[1].ID {
		t.Fatalf("page 1 ids = %d, %d; want %d, %d", first.Entries[0].ID, first.Entries[1].ID, logs[2].ID, logs[1].ID)
	}
	if first.Truncated {
		t.Fatal("non-incremental page must not be reported as truncated")
	}

	second := performGetLogs(t, "limit=2&page=2")
	if len(second.Entries) != 1 || second.Entries[0].Message != "first" {
		t.Fatalf("page 2 entries = %+v, want only first", second.Entries)
	}
	if second.Total != 3 || second.Page != 2 || second.TotalPages != 2 {
		t.Fatalf("page 2 meta = total %d page %d pages %d, want 3/2/2", second.Total, second.Page, second.TotalPages)
	}

	noTotal := performGetLogs(t, "limit=2&include_total=false")
	if noTotal.Total != 0 || noTotal.TotalPages != 1 {
		t.Fatalf("include_total=false meta = total %d pages %d, want 0/1", noTotal.Total, noTotal.TotalPages)
	}
}

func TestGetLogsDefaultHidesPlaybackRouteNoiseByCategoryOnly(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Category: "playback_route", Level: "info", Message: "播放 (Emby direct) | 来源=/video/a.mkv | 客户端=127.0.0.1"},
		database.SystemLog{Category: "system", Level: "info", Message: "服务已启动"},
		// 只按 category 过滤、不再用 message NOT LIKE：分类不是 playback_route 的行照常出现。
		// （v58 之前写入的历史 “播放 (Emby direct)” 行由迁移回填到 playback_route，
		// 见 internal/database/migrations 的 v58 测试。）
		database.SystemLog{Category: "other", Level: "info", Message: "播放 (Emby direct) | 来源=/video/legacy.mkv"},
	)

	defaultList := performGetLogs(t, "")
	if len(defaultList.Entries) != 2 {
		t.Fatalf("default entries = %d, want 2 (%+v)", len(defaultList.Entries), defaultList.Entries)
	}
	for _, entry := range defaultList.Entries {
		if entry.Category == "playback_route" {
			t.Fatalf("default list leaked playback_route entry: %+v", entry)
		}
	}

	playback := performGetLogs(t, "category=playback_route")
	if len(playback.Entries) != 1 || playback.Entries[0].Category != "playback_route" {
		t.Fatalf("category=playback_route entries = %+v", playback.Entries)
	}
}

// 守护 item 5：默认可见性条件必须是字面量（不能是 ? 绑定），并且该查询在真实
// GORM/SQLite 路径下必须命中 partial index idx_system_logs_visible_created。
// 若这里失败，说明 partial index 已无法被命中，应删除该索引并保留复合索引。
func TestDefaultLogListQueryUsesPlaybackRoutePartialIndex(t *testing.T) {
	db := setupLogsTestDB(t)

	if strings.Contains(defaultLogVisibilityCondition, "?") {
		t.Fatalf("default visibility condition must not use bind parameters: %q", defaultLogVisibilityCondition)
	}
	if !strings.Contains(defaultLogVisibilityCondition, "'playback_route'") {
		t.Fatalf("default visibility condition must filter playback_route literally: %q", defaultLogVisibilityCondition)
	}

	// 该索引由 v58 迁移创建，不在模型 tag 中。
	if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_system_logs_visible_created ON system_logs(created_at) WHERE category <> 'playback_route'").Error; err != nil {
		t.Fatal(err)
	}
	seedLogs(t, db,
		database.SystemLog{Category: "playback_route", Message: "播放 (Emby direct) | 来源=/video/a.mkv"},
		database.SystemLog{Category: "system", Message: "服务已启动"},
	)

	querySQL := db.Model(&database.SystemLog{}).
		Where(defaultLogVisibilityCondition).
		Order("created_at DESC").
		Offset(0).
		Limit(50).
		Session(&gorm.Session{DryRun: true}).
		Find(&[]database.SystemLog{}).Statement.SQL.String()

	plan := explainQueryPlan(t, db, querySQL)
	if !strings.Contains(plan, "idx_system_logs_visible_created") {
		t.Fatalf("default list query does not use the playback_route partial index:\n%s\nSQL:\n%s", plan, querySQL)
	}
}

func TestGetLogsLevelFilterMergesWarningAliases(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Level: "warn", Message: "warn entry"},
		database.SystemLog{Level: "warning", Message: "warning entry"},
		database.SystemLog{Level: "info", Message: "info entry"},
	)

	resp := performGetLogs(t, "level=warn")
	if len(resp.Entries) != 2 {
		t.Fatalf("level=warn entries = %+v, want 2", resp.Entries)
	}
	for _, entry := range resp.Entries {
		if entry.Level == "info" {
			t.Fatalf("level=warn leaked info entry: %+v", entry)
		}
	}
}

func TestParseLogAfterIDFallsBackForInvalidInput(t *testing.T) {
	cases := map[string]uint{
		"":    0,
		"0":   0,
		"42":  42,
		"-1":  0,
		"abc": 0,
	}
	for input, want := range cases {
		if got := parseLogAfterID(input); got != want {
			t.Fatalf("parseLogAfterID(%q) = %d, want %d", input, got, want)
		}
	}
}

// explainQueryPlan 返回 SQLite 的 EXPLAIN QUERY PLAN 文本（每行一条）。
func explainQueryPlan(t *testing.T, db *gorm.DB, querySQL string, vars ...any) string {
	t.Helper()
	var rows []struct {
		Detail string
	}
	if err := db.Raw("EXPLAIN QUERY PLAN "+querySQL, vars...).Scan(&rows).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v (sql = %s)", err, querySQL)
	}
	var plan strings.Builder
	for _, row := range rows {
		plan.WriteString(row.Detail)
		plan.WriteString("\n")
	}
	return plan.String()
}

// dryRunSQL 用 DryRun 拿到 GORM 实际会执行的 SQL 与绑定参数。
func dryRunSQL(t *testing.T, query *gorm.DB) (string, []any) {
	t.Helper()
	session := query.Session(&gorm.Session{DryRun: true}).Find(&[]database.SystemLog{})
	if session.Error != nil {
		t.Fatalf("dry run failed: %v", session.Error)
	}
	return session.Statement.SQL.String(), session.Statement.Vars
}

func TestParseLogSearchWindowDays(t *testing.T) {
	cases := map[string]int{
		"":    defaultLogSearchWindowDays,
		"1":   1,
		"3":   3,
		"7":   7,
		"30":  maxLogSearchWindowDays,
		"31":  maxLogSearchWindowDays,
		"365": maxLogSearchWindowDays,
		// 0 原本可能被理解为“不限制”，这里一律收敛到上限，避免无界全表 LIKE。
		"0":   maxLogSearchWindowDays,
		"-1":  maxLogSearchWindowDays,
		"abc": defaultLogSearchWindowDays,
		"7.5": defaultLogSearchWindowDays,
	}
	for input, want := range cases {
		if got := parseLogSearchWindowDays(input); got != want {
			t.Fatalf("parseLogSearchWindowDays(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestLogSearchCutoffIsDaysBeforeNow(t *testing.T) {
	now := time.Date(2024, 7, 15, 10, 30, 0, 0, time.UTC)
	if got, want := logSearchCutoff(7, now), now.AddDate(0, 0, -7); !got.Equal(want) {
		t.Fatalf("logSearchCutoff(7) = %s, want %s", got, want)
	}
	// 越界窗口一律按上限处理。
	if got := logSearchCutoff(0, now); !got.Equal(now.AddDate(0, 0, -maxLogSearchWindowDays)) {
		t.Fatalf("logSearchCutoff(0) = %s, want max window", got)
	}
	if got := logSearchCutoff(999, now); !got.Equal(now.AddDate(0, 0, -maxLogSearchWindowDays)) {
		t.Fatalf("logSearchCutoff(999) = %s, want max window", got)
	}
}

func messagesOf(entries []testLogEntry) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Message)
	}
	return out
}

func TestGetLogsSearchDefaultsToSevenDayWindow(t *testing.T) {
	db := setupLogsTestDB(t)
	now := time.Now()
	seedLogsWithBase(t, db, now.Add(-time.Hour),
		database.SystemLog{Message: "needle recent"},
	)
	seedLogsWithBase(t, db, now.Add(-8*24*time.Hour),
		database.SystemLog{Message: "needle eight days"},
	)
	seedLogsWithBase(t, db, now.Add(-20*24*time.Hour),
		database.SystemLog{Message: "needle twenty days"},
	)

	// 不传 days：默认 7 天窗口，只命中窗口内的行。
	defaultWindow := performGetLogs(t, "search=needle")
	if got, want := messagesOf(defaultWindow.Entries), []string{"needle recent"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("default window entries = %v, want %v", got, want)
	}
	if defaultWindow.Total != 1 {
		t.Fatalf("default window total = %d, want 1（总数必须与列表复用同一窗口）", defaultWindow.Total)
	}

	// days=30：窗口放宽，8 天前与 20 天前的行都命中。
	wide := performGetLogs(t, "search=needle&days=30")
	if got, want := messagesOf(wide.Entries), []string{"needle recent", "needle eight days", "needle twenty days"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("days=30 entries = %v, want %v", got, want)
	}
	if wide.Total != 3 {
		t.Fatalf("days=30 total = %d, want 3", wide.Total)
	}

	// days=1：只保留最近 1 天。
	narrow := performGetLogs(t, "search=needle&days=1")
	if got, want := messagesOf(narrow.Entries), []string{"needle recent"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("days=1 entries = %v, want %v", got, want)
	}
}

func TestGetLogsSearchWindowRejectsZeroAndClampsOversize(t *testing.T) {
	db := setupLogsTestDB(t)
	now := time.Now()
	seedLogsWithBase(t, db, now.Add(-20*24*time.Hour),
		database.SystemLog{Message: "needle twenty days"},
	)
	seedLogsWithBase(t, db, now.Add(-45*24*time.Hour),
		database.SystemLog{Message: "needle forty-five days"},
	)

	for _, query := range []string{"search=needle&days=0", "search=needle&days=999", "search=needle&days=-3"} {
		resp := performGetLogs(t, query)
		if got, want := messagesOf(resp.Entries), []string{"needle twenty days"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s entries = %v, want %v（越界窗口应被收敛到 30 天上限）", query, got, want)
		}
	}
}

// 窗口下界是“含”的：恰好落在 now-days 之后的行必须命中，稍早的行必须被排除。
func TestGetLogsSearchWindowBoundaryAtCutoff(t *testing.T) {
	db := setupLogsTestDB(t)
	now := time.Now()
	// 用分钟级余量抵消 handler 内部 time.Now() 与测试时间之间的细微差异。
	inside := now.AddDate(0, 0, -7).Add(time.Minute)
	outside := now.AddDate(0, 0, -7).Add(-time.Minute)
	seedLogsWithBase(t, db, inside,
		database.SystemLog{Message: "needle inside"},
	)
	seedLogsWithBase(t, db, outside,
		database.SystemLog{Message: "needle outside"},
	)

	resp := performGetLogs(t, "search=needle")
	if got, want := messagesOf(resp.Entries), []string{"needle inside"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("boundary entries = %v, want %v", got, want)
	}

	// days=8 时两条都在窗口内，验证窗口边界随参数移动。
	wider := performGetLogs(t, "search=needle&days=8")
	if len(wider.Entries) != 2 {
		t.Fatalf("days=8 entries = %v, want 2", messagesOf(wider.Entries))
	}
}

// 向后兼容：没有搜索词时时间窗口完全不生效（旧的 URL 参数行为不变）。
func TestGetLogsWindowIgnoredWithoutSearch(t *testing.T) {
	db := setupLogsTestDB(t)
	logs := seedLogs(t, db,
		database.SystemLog{Message: "old one"},
		database.SystemLog{Message: "old two"},
	)

	for _, query := range []string{"", "days=1", "days=0"} {
		resp := performGetLogs(t, query)
		if len(resp.Entries) != 2 || resp.Total != 2 {
			t.Fatalf("query %q returned %d entries / total %d, want 2/2（无搜索词不受窗口影响）", query, len(resp.Entries), resp.Total)
		}
	}

	// 增量拉取同样不受窗口影响（前端轮询会带 days，但只有搜索时才生效）。
	incremental := performGetLogs(t, "after_id="+uintToString(logs[0].ID)+"&days=1&include_total=false")
	if len(incremental.Entries) != 1 || incremental.Entries[0].Message != "old two" {
		t.Fatalf("incremental entries = %+v, want only old two", incremental.Entries)
	}
}

// 搜索 + 分页时，总数必须与逐页取回的行数一致（Count 与列表复用同一过滤条件）。
func TestGetLogsSearchTotalMatchesPagedEntries(t *testing.T) {
	db := setupLogsTestDB(t)
	now := time.Now()
	seeds := make([]database.SystemLog, 0, 7)
	for i := 0; i < 5; i++ {
		seeds = append(seeds, database.SystemLog{Message: "needle in window"})
	}
	recent := seedLogsWithBase(t, db, now.Add(-2*time.Hour), seeds...)
	seedLogsWithBase(t, db, now.Add(-10*24*time.Hour),
		database.SystemLog{Message: "needle out of window"},
		database.SystemLog{Message: "needle out of window"},
	)
	if len(recent) != 5 {
		t.Fatalf("seeded %d recent rows, want 5", len(recent))
	}

	first := performGetLogs(t, "search=needle&limit=2&page=1")
	if first.Total != 5 || first.TotalPages != 3 {
		t.Fatalf("search total = %d total_pages = %d, want 5/3", first.Total, first.TotalPages)
	}
	seen := map[uint]bool{}
	for page := 1; page <= first.TotalPages; page++ {
		resp := performGetLogs(t, "search=needle&limit=2&page="+strconv.Itoa(page))
		if resp.Total != 5 {
			t.Fatalf("page %d total = %d, want 5", page, resp.Total)
		}
		for _, entry := range resp.Entries {
			if seen[entry.ID] {
				t.Fatalf("entry %d returned twice across pages", entry.ID)
			}
			seen[entry.ID] = true
		}
	}
	if len(seen) != int(first.Total) {
		t.Fatalf("paged entries = %d, want %d（分页不能漏行）", len(seen), first.Total)
	}
}

// offsetPageIDs 是改造前的“大 Offset”取数方式，用作深分页结果对照。
func offsetPageIDs(t *testing.T, db *gorm.DB, params logListParams, limit, offset int) []uint {
	t.Helper()
	var rows []database.SystemLog
	if err := params.filterQuery().Order(logPageOrder).Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

func idsOfEntries(entries []testLogEntry) []uint {
	ids := make([]uint, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

// 深分页（锚点 + (created_at,id) 范围）必须与改造前的 Offset 取数逐页一致，
// 包括 created_at 完全相同的并列行（tie 分组跨页的场景）。
func TestGetLogsDeepPagingMatchesOffsetReference(t *testing.T) {
	db := setupLogsTestDB(t)
	base := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	seed := make([]database.SystemLog, 0, 30)
	for i := 0; i < 30; i++ {
		// 每 4 条共用一个 created_at，制造大量并列行让分页边界更容易出错。
		seed = append(seed, database.SystemLog{
			Message:   "row " + strconv.Itoa(i),
			CreatedAt: base.Add(time.Duration(i/4) * time.Second),
		})
	}
	seedLogs(t, db, seed...)

	const limit = 4
	params := logListParams{}
	var allIDs []uint
	for page := 1; page <= 8; page++ {
		resp := performGetLogs(t, "limit="+strconv.Itoa(limit)+"&page="+strconv.Itoa(page))
		want := offsetPageIDs(t, db, params, limit, (page-1)*limit)
		if got := idsOfEntries(resp.Entries); !reflect.DeepEqual(got, want) {
			t.Fatalf("page %d ids = %v, want offset reference %v", page, got, want)
		}
		if resp.Page != page {
			t.Fatalf("page %d echoed page = %d", page, resp.Page)
		}
		allIDs = append(allIDs, idsOfEntries(resp.Entries)...)
	}
	// 8 页 * 4 条 = 32 ≥ 30：既不能漏行也不能重复。
	if len(allIDs) != 30 {
		t.Fatalf("paged ids = %d, want 30（不能漏行）", len(allIDs))
	}
	seen := map[uint]bool{}
	for _, id := range allIDs {
		if seen[id] {
			t.Fatalf("id %d returned twice across pages", id)
		}
		seen[id] = true
	}

	// 带过滤条件时同样与 Offset 对照一致。
	filtered := logListParams{level: "info"}
	for page := 2; page <= 4; page++ {
		resp := performGetLogs(t, "level=info&limit="+strconv.Itoa(limit)+"&page="+strconv.Itoa(page))
		want := offsetPageIDs(t, db, filtered, limit, (page-1)*limit)
		if got := idsOfEntries(resp.Entries); !reflect.DeepEqual(got, want) {
			t.Fatalf("filtered page %d ids = %v, want offset reference %v", page, got, want)
		}
	}
}

// 页码越界时与 Offset 语义保持一致：空列表 + 正确的 total。
func TestGetLogsDeepPagingBeyondLastPageReturnsEmpty(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Message: "first"},
		database.SystemLog{Message: "second"},
		database.SystemLog{Message: "third"},
	)

	resp := performGetLogs(t, "limit=2&page=9")
	if len(resp.Entries) != 0 {
		t.Fatalf("beyond-last page entries = %+v, want empty", resp.Entries)
	}
	if resp.Total != 3 || resp.TotalPages != 2 || resp.Page != 9 {
		t.Fatalf("beyond-last page meta = total %d pages %d page %d, want 3/2/9", resp.Total, resp.TotalPages, resp.Page)
	}
}

// 守护主要查询的索引命中：默认列表、category、level、搜索带窗口、深分页取数。
// 任何一个退化成全表扫描（SCAN）都说明产生了新的扫描开销。
func TestLogListQueryPlansHitIndexes(t *testing.T) {
	db := setupLogsTestDB(t)
	for _, stmt := range []string{
		"CREATE INDEX IF NOT EXISTS idx_system_logs_category_created ON system_logs(category, created_at)",
		"CREATE INDEX IF NOT EXISTS idx_system_logs_level_created ON system_logs(level, created_at)",
		"CREATE INDEX IF NOT EXISTS idx_system_logs_visible_created ON system_logs(created_at) WHERE category <> 'playback_route'",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	seedLogs(t, db,
		database.SystemLog{Message: "needle hit"},
		database.SystemLog{Level: "error", Category: "caddy", Message: "needle error"},
	)

	// 与 getLogs 一样显式注入时间基准，让手工构造的 params 走与生产完全相同的取值路径。
	queryNow := time.Now()
	anchor := queryNow.Add(-time.Hour)
	cases := []struct {
		name  string
		query *gorm.DB
		// 期望命中的索引
		index string
	}{
		{
			name:  "default list",
			query: logListParams{now: queryNow}.listQuery().Limit(50),
			index: "idx_system_logs_visible_created",
		},
		{
			name:  "category",
			query: logListParams{category: "caddy", now: queryNow}.listQuery().Limit(50),
			index: "idx_system_logs_category_created",
		},
		{
			name:  "merged category group",
			query: logListParams{category: "115", now: queryNow}.listQuery().Limit(50),
			index: "idx_system_logs_category",
		},
		{
			name:  "level",
			query: logListParams{level: "error", now: queryNow}.listQuery().Limit(50),
			index: "idx_system_logs_level_created",
		},
		{
			name:  "search with window",
			query: logListParams{search: "needle", searchDays: defaultLogSearchWindowDays, now: queryNow}.listQuery().Limit(50),
			index: "idx_system_logs_visible_created",
		},
		{
			name:  "count with window",
			query: logListParams{search: "needle", searchDays: defaultLogSearchWindowDays, now: queryNow}.filterQuery(),
			index: "idx_system_logs_visible_created",
		},
		{
			name: "deep page (anchored)",
			query: logListParams{now: queryNow}.listQuery().
				Where(logBeforeAnchorCondition, anchor, anchor, 100).
				Limit(50),
			index: "idx_system_logs_visible_created",
		},
		{
			name: "deep page (anchored) with category",
			query: logListParams{category: "caddy", now: queryNow}.listQuery().
				Where(logBeforeAnchorCondition, anchor, anchor, 100).
				Limit(50),
			index: "idx_system_logs_category_created",
		},
	}

	for _, tc := range cases {
		querySQL, vars := dryRunSQL(t, tc.query)
		plan := explainQueryPlan(t, db, querySQL, vars...)
		t.Logf("[%s]\nSQL: %s\nPLAN: %s", tc.name, querySQL, plan)
		if !strings.Contains(plan, tc.index) {
			t.Fatalf("[%s] plan does not use %s:\n%s\nSQL: %s", tc.name, tc.index, plan, querySQL)
		}
		// 搜索窗口与深分页都必须是 range SEARCH，不能退化成 SCAN。
		if tc.name == "search with window" || tc.name == "count with window" || strings.HasPrefix(tc.name, "deep page") {
			if !strings.Contains(plan, "SEARCH") {
				t.Fatalf("[%s] plan degraded to a full scan:\n%s\nSQL: %s", tc.name, plan, querySQL)
			}
		}
	}
}

// 搜索窗口下界必须做到“一次请求只算一次”：Count、深分页锚点定位、列表取数
// 三个查询必须看到同一批行。否则恰好压在窗口边界上的行会在某个查询里被吞掉
// （表现为列表少一行 / 总数与列表对不上）。
//
// 这里注入一个固定的历史时间基准：任何一处退化成 time.Now()，该查询的
// 窗口下界都会跳到“现在”，从而一条都查不到，测试会立刻失败。
func TestLogSearchWindowUsesSingleCutoffAcrossQueries(t *testing.T) {
	db := setupLogsTestDB(t)
	now := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	cutoff := logSearchCutoff(defaultLogSearchWindowDays, now)

	// 恰好落在窗口下界（含）、边界外 1ms、以及 5 条窗口内记录。
	onBoundary := seedLogsWithBase(t, db, cutoff,
		database.SystemLog{Message: "needle boundary"},
	)[0]
	tooOld := seedLogsWithBase(t, db, cutoff.Add(-time.Millisecond),
		database.SystemLog{Message: "needle too old"},
	)[0]
	insideSeeds := make([]database.SystemLog, 0, 5)
	for i := 0; i < 5; i++ {
		insideSeeds = append(insideSeeds, database.SystemLog{Message: "needle inside"})
	}
	seedLogsWithBase(t, db, cutoff.Add(time.Hour), insideSeeds...)

	params := logListParams{search: "needle", searchDays: defaultLogSearchWindowDays, now: now}
	if got, ok := params.searchCutoff(); !ok || !got.Equal(cutoff) {
		t.Fatalf("searchCutoff() = %s, %v; want injected cutoff %s", got, ok, cutoff)
	}

	const wantTotal = 6 // 边界 1 条 + 窗口内 5 条

	// 1) Count 查询
	var total int64
	if err := params.filterQuery().Count(&total).Error; err != nil {
		t.Fatal(err)
	}
	if total != wantTotal {
		t.Fatalf("count = %d, want %d（边界行必须在窗口内）", total, wantTotal)
	}

	// 2) 列表第一页（listQuery）
	const limit = 2
	seen := map[uint]bool{}
	var page1 []database.SystemLog
	if err := params.listQuery().Limit(limit).Find(&page1).Error; err != nil {
		t.Fatal(err)
	}
	for _, entry := range page1 {
		seen[entry.ID] = true
	}

	// 3) 深分页锚点定位 + 取数（findLogPageEntries），逐页翻完
	for offset := limit; offset < wantTotal; offset += limit {
		entries, err := findLogPageEntries(params, limit, offset)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if seen[entry.ID] {
				t.Fatalf("id %d 在翻页里重复出现", entry.ID)
			}
			seen[entry.ID] = true
		}
	}

	if len(seen) != wantTotal {
		t.Fatalf("paged rows = %d, want %d（三个查询的窗口边界必须一致，否则会少行）", len(seen), wantTotal)
	}
	if !seen[onBoundary.ID] {
		t.Fatalf("边界行 id=%d 被某个查询的窗口吞掉了", onBoundary.ID)
	}
	if seen[tooOld.ID] {
		t.Fatalf("窗口外的行 id=%d 不该出现在结果里", tooOld.ID)
	}
}

func TestGetLogsCategoryFilterExpandsCanonicalAliasesInSQL(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Category: "115", Level: "warn", Message: "cookie issue"},
		database.SystemLog{Category: "115open", Level: "success", Message: "open oauth ok"},
		database.SystemLog{Category: "server", Level: "info", Message: "server booted"},
		database.SystemLog{Category: "auth", Level: "warn", Message: "login failed"},
		database.SystemLog{Category: "profile", Level: "success", Message: "profile saved"},
		database.SystemLog{Category: "emby-monitor", Level: "info", Message: "session start"},
		database.SystemLog{Category: "playback", Level: "info", Message: "preheat"},
		database.SystemLog{Category: "strm", Level: "info", Message: "strm ok"},
	)

	resp115 := performGetLogs(t, "category=115")
	if resp115.Total != 2 || len(resp115.Entries) != 2 {
		t.Fatalf("category=115 got total=%d len=%d, want 2/2 (%+v)", resp115.Total, len(resp115.Entries), resp115.Entries)
	}

	respSys := performGetLogs(t, "category=system")
	if respSys.Total != 3 || len(respSys.Entries) != 3 {
		t.Fatalf("category=system got total=%d len=%d, want 3/3 (%+v)", respSys.Total, len(respSys.Entries), respSys.Entries)
	}

	respPlay := performGetLogs(t, "category=playback")
	if respPlay.Total != 2 || len(respPlay.Entries) != 2 {
		t.Fatalf("category=playback got total=%d len=%d, want 2/2 (%+v)", respPlay.Total, len(respPlay.Entries), respPlay.Entries)
	}
}

func TestGetLogsMultiLevelAndGlobalLevelCounts(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Level: "info", Category: "strm", Message: "i1"},
		database.SystemLog{Level: "success", Category: "strm", Message: "s1"},
		database.SystemLog{Level: "warn", Category: "strm", Message: "w1"},
		database.SystemLog{Level: "warning", Category: "strm", Message: "w2"},
		database.SystemLog{Level: "error", Category: "strm", Message: "e1", Metadata: `{"code":500}`},
	)

	resp := performGetLogs(t, "level=warn,error")
	if resp.Total != 3 || len(resp.Entries) != 3 {
		t.Fatalf("level=warn,error got total=%d len=%d, want 3/3", resp.Total, len(resp.Entries))
	}
	if resp.Entries[0].Metadata != `{"code":500}` {
		t.Fatalf("expected metadata returned on entry, got %q", resp.Entries[0].Metadata)
	}
	// level_counts must reflect all levels in the current category/search scope, ignoring level filter.
	if resp.LevelCounts["info"] != 1 || resp.LevelCounts["success"] != 1 || resp.LevelCounts["warn"] != 2 || resp.LevelCounts["error"] != 1 {
		t.Fatalf("unexpected level_counts = %+v", resp.LevelCounts)
	}
}

func TestGetLogCategoriesNormalizesAliases(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Category: "server", Message: "a"},
		database.SystemLog{Category: "auth", Message: "b"},
		database.SystemLog{Category: "115open", Message: "c"},
		database.SystemLog{Category: "playback_route", Message: "noise"},
		database.SystemLog{Category: "organizer", Message: "d"},
	)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/logs/categories", getLogCategories)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs/categories", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Categories []string `json:"categories"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	want := []string{"115", "organizer", "system"}
	if !reflect.DeepEqual(payload.Categories, want) {
		t.Fatalf("categories = %v, want %v", payload.Categories, want)
	}
}

func TestExportLogsTextAndJSON(t *testing.T) {
	db := setupLogsTestDB(t)
	seedLogs(t, db,
		database.SystemLog{Level: "info", Category: "strm", Message: "strm ok"},
		database.SystemLog{Level: "error", Category: "115", Message: "cookie expired"},
	)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/logs/export", exportLogs)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs/export?level=error", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("text export status = %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), ".log") {
		t.Fatalf("unexpected Content-Disposition: %q", rec.Header().Get("Content-Disposition"))
	}
	body := rec.Body.String()
	if !strings.Contains(body, "ERROR") || !strings.Contains(body, "cookie expired") || strings.Contains(body, "strm ok") {
		t.Fatalf("unexpected exported text:\n%s", body)
	}

	recJSON := httptest.NewRecorder()
	router.ServeHTTP(recJSON, httptest.NewRequest(http.MethodGet, "/api/logs/export?format=json", nil))
	if recJSON.Code != http.StatusOK {
		t.Fatalf("json export status = %d", recJSON.Code)
	}
	var exported struct {
		Count   int            `json:"count"`
		Entries []testLogEntry `json:"entries"`
	}
	if err := json.Unmarshal(recJSON.Body.Bytes(), &exported); err != nil {
		t.Fatalf("decode exported json failed: %v", err)
	}
	if exported.Count != 2 || len(exported.Entries) != 2 {
		t.Fatalf("exported json count=%d len=%d, want 2", exported.Count, len(exported.Entries))
	}
}

func TestStoreLogSystemNormalizesAndDeduplicates(t *testing.T) {
	db := setupLogsTestDB(t)
	store.LogSystem(" WARNING ", " 115 ", "  same error\r\n  ")
	store.LogSystem("warn", "115", "same error")
	store.LogSystem("", "", "   ") // empty message ignored
	store.LogSystem("info", "115", "different message")

	var rows []database.SystemLog
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 normalized/deduped rows, got %d: %+v", len(rows), rows)
	}
	if rows[0].Level != "warn" || rows[0].Category != "115" || rows[0].Message != "same error" {
		t.Fatalf("unexpected first normalized row: %+v", rows[0])
	}
}
