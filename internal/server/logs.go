package server

import (
	"bufio"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

// defaultLogVisibilityCondition 是默认列表（不传 category）的可见性条件。
// 必须使用字面量而不是 ? 绑定：partial index idx_system_logs_visible_created 的
// WHERE 子句 `category <> 'playback_route'` 只有在查询条件同为字面量时才更稳妥地被
// 查询计划命中（见 logs_test.go 里的 EXPLAIN QUERY PLAN 守护测试）。
//
// 播放噪音（如“播放 (Emby direct)”）统一由 plugins/redir302.go logPlaybackEvent 以
// category=playback_route 写入（v58 迁移已回填历史行），因此只按 category 排除，
// 不再对 message 做 NOT LIKE，避免大表额外全表扫描。
const defaultLogVisibilityCondition = "category <> 'playback_route'"

const (
	// 搜索时间窗口（天）：默认 7 天、上限 30 天。搜索依赖 message LIKE '%x%'，
	// 无法走索引；因此先用 created_at 的范围把候选集限制在窗口内（命中
	// created_at 相关索引），再对窗口内的行做 LIKE。
	defaultLogSearchWindowDays = 7
	maxLogSearchWindowDays     = 30

	defaultLogExportLimit = 2000
	maxLogExportLimit     = 5000

	// logPageOrder 是分页列表的统一排序：created_at DESC 为主序，id DESC 作为
	// tie-break。只有 (created_at, id) 构成全序，深分页的锚点边界才稳定（同一时刻
	// 写入的多条日志不会跨页重复或漏掉）。
	logPageOrder = "created_at DESC, id DESC"

	// logBeforeAnchorCondition 是深分页的 keyset 条件：只保留锚点及其之后（更旧）的行。
	// 开头的 created_at 范围条件必须保留——SQLite 依赖它把 created_at 索引当成
	// range 扫描（详见 logs_test.go 的 EXPLAIN 守护测试）；后半段的 OR 用于精确处理
	// created_at 相同的并列行（按 id 再排序）。
	logBeforeAnchorCondition = "created_at <= ? AND (created_at < ? OR id <= ?)"
)

func normalizeLogCategory(category string) string {
	return strings.ToLower(strings.TrimSpace(category))
}

// logCategoriesForFilter 解析 category 查询参数（支持逗号分隔多选）。
func logCategoriesForFilter(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{}, 4)
	out := make([]string, 0, 4)
	for _, token := range strings.Split(raw, ",") {
		c := normalizeLogCategory(token)
		if c == "" {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

// logListParams 是 GET /api/logs 的过滤条件（不含 limit/page 分页参数）。
// Count、锚点定位、列表三个查询都由它构建，保证过滤条件完全一致——
// 否则总数与列表会来自不同的行集合。
type logListParams struct {
	level      string
	category   string
	search     string
	searchDays int
	afterID    uint
	// now 是整个请求的统一时间基准：搜索窗口下界由它算一次，Count、锚点定位、
	// 列表取数共用同一个 cutoff。不能在各查询里各自 time.Now()——三次调用的
	// 时间差会让恰好落在窗口边界上的行在不同查询里归属不一致（列表少一行、
	// 总数与列表对不上）。零值表示未注入，按 time.Now() 处理。
	now time.Time
}

// filterQuery 只含过滤条件，不含排序与分页，可安全复用于 Count。
func (p logListParams) filterQuery() *gorm.DB {
	tx := store.DB.Model(&database.SystemLog{})
	if p.afterID > 0 {
		// 增量拉取：只返回 id 大于 after_id 的记录。
		tx = tx.Where("id > ?", p.afterID)
	}
	if levels := logLevelsForFilter(p.level); len(levels) > 0 {
		tx = tx.Where("level IN ?", levels)
	}
	if categories := logCategoriesForFilter(p.category); len(categories) == 1 {
		tx = tx.Where("category = ?", categories[0])
	} else if len(categories) > 1 {
		tx = tx.Where("category IN ?", categories)
	} else {
		tx = tx.Where(defaultLogVisibilityCondition)
	}
	if cutoff, ok := p.searchCutoff(); ok {
		// 时间窗口必须排在 LIKE 之前：先让 created_at 索引把范围收窄，
		// 再对窗口内的行做 LIKE（同时覆盖叙事正文与结构化证据 metadata），避免对大表做无界全表扫描。
		pattern := "%" + p.search + "%"
		tx = tx.Where("created_at >= ?", cutoff)
		tx = tx.Where("(message LIKE ? OR metadata LIKE ?)", pattern, pattern)
	}
	return tx
}

// searchCutoff 返回搜索时间窗口的下界（含）；没有搜索词时 ok=false（窗口不生效）。
// 同一请求内所有查询共用这里的返回值，边界行才不会跨查询漂移。
func (p logListParams) searchCutoff() (time.Time, bool) {
	if p.search == "" {
		return time.Time{}, false
	}
	now := p.now
	if now.IsZero() {
		// 未注入时间基准（例如测试直接构造 params）时退回当前时间。
		now = time.Now()
	}
	return logSearchCutoff(p.searchDays, now), true
}

// listQuery 在过滤条件之上加排序：增量拉取按 id DESC，其余按 logPageOrder。
func (p logListParams) listQuery() *gorm.DB {
	if p.afterID > 0 {
		return p.filterQuery().Order("id DESC")
	}
	return p.filterQuery().Order(logPageOrder)
}

func (p logListParams) countByLevel() (map[string]int64, error) {
	counts, _, err := p.countByLevelWithRaw()
	return counts, err
}

func (p logListParams) countByLevelWithRaw() (map[string]int64, map[string]int64, error) {
	// 统计当前分类 + 搜索条件下各级别的真实分布，忽略 level 筛选本身。
	noLevel := p
	noLevel.level = ""
	noLevel.afterID = 0

	type row struct {
		Level string
		Count int64
	}
	var rows []row
	if err := noLevel.filterQuery().
		Select("level, count(*) as count").
		Group("level").
		Find(&rows).Error; err != nil {
		return nil, nil, err
	}

	counts := map[string]int64{
		"info":    0,
		"success": 0,
		"warn":    0,
		"error":   0,
	}
	rawCounts := make(map[string]int64, len(rows))
	for _, r := range rows {
		rawCounts[r.Level] += r.Count
		lvl := strings.ToLower(strings.TrimSpace(r.Level))
		if lvl == "warning" {
			lvl = "warn"
		}
		counts[lvl] += r.Count
	}
	return counts, rawCounts, nil
}

func totalFromRawLevelCounts(rawCounts map[string]int64, levelFilter string) int64 {
	levels := logLevelsForFilter(levelFilter)
	var total int64
	if len(levels) == 0 {
		for _, count := range rawCounts {
			total += count
		}
		return total
	}
	for _, level := range levels {
		total += rawCounts[level]
	}
	return total
}

type apiLogEntry struct {
	ID       uint   `json:"id"`
	Time     string `json:"time"`
	Level    string `json:"level"`
	Category string `json:"category"`
	Message  string `json:"message"`
	Metadata string `json:"metadata,omitempty"`
}

func getLogs(c *gin.Context) {
	if store != nil {
		store.FlushLogs()
	}
	// now 只取一次：Count / 锚点定位 / 列表取数共用同一个搜索窗口下界。
	params := logListParams{
		level:      c.Query("level"),
		category:   c.Query("category"),
		search:     c.Query("search"),
		searchDays: parseLogSearchWindowDays(c.Query("days")),
		afterID:    parseLogAfterID(c.Query("after_id")),
		now:        time.Now(),
	}

	limitStr := c.DefaultQuery("limit", "50")
	limit, _ := strconv.Atoi(limitStr)
	if limit < 1 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	pageStr := c.DefaultQuery("page", "1")
	page, _ := strconv.Atoi(pageStr)
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * limit

	includeTotal := c.DefaultQuery("include_total", "true") != "false"
	var total int64
	var levelCounts map[string]int64
	if includeTotal {
		if params.afterID == 0 {
			// 非增量查询时，单次 GROUP BY level 同时产出 level_counts 与过滤后的精确 total，
			// 避免对同一分类+搜索窗口执行两次全量聚合扫描。
			counts, rawCounts, err := params.countByLevelWithRaw()
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			levelCounts = counts
			total = totalFromRawLevelCounts(rawCounts, params.level)
		} else {
			// 增量拉取（after_id > 0）下 total 仅计增量窗口，level_counts 统计全量窗口，分开查询。
			if err := params.filterQuery().Count(&total).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			if counts, err := params.countByLevel(); err == nil {
				levelCounts = counts
			}
		}
	}

	var entries []database.SystemLog
	var err error
	switch {
	case params.afterID > 0:
		// 增量拉取：按 id DESC 取最新的一批，忽略分页偏移。
		// 多取 1 条：用于判断增量窗口是否被 limit 截断（截断时中间记录可能缺失）。
		err = params.listQuery().Limit(limit + 1).Find(&entries).Error
	case offset == 0:
		err = params.listQuery().Limit(limit).Find(&entries).Error
	default:
		// 深分页：不再对大 Offset 取数，改为“先定位锚点行，再按 (created_at, id) 范围取”。
		entries, err = findLogPageEntries(params, limit, offset)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	truncated := false
	if params.afterID > 0 && len(entries) > limit {
		entries = entries[:limit]
		truncated = true
	}

	result := make([]apiLogEntry, 0, len(entries))
	for _, e := range entries {
		result = append(result, apiLogEntry{
			ID:       e.ID,
			Time:     e.CreatedAt.Format(time.RFC3339),
			Level:    e.Level,
			Category: e.Category,
			Message:  e.Message,
			Metadata: e.Metadata,
		})
	}

	latestID := params.afterID
	for _, e := range entries {
		if e.ID > latestID {
			latestID = e.ID
		}
	}

	totalPages := 1
	if includeTotal {
		totalPages = int(total) / limit
		if int(total)%limit > 0 {
			totalPages++
		}
		if totalPages < 1 {
			totalPages = 1
		}
	}

	resp := gin.H{
		"entries":     result,
		"total":       total,
		"page":        page,
		"total_pages": totalPages,
		"latest_id":   latestID,
		"truncated":   truncated,
	}
	if levelCounts != nil {
		resp["level_counts"] = levelCounts
	}
	c.JSON(http.StatusOK, resp)
}

func exportLogs(c *gin.Context) {
	if store != nil {
		store.FlushLogs()
	}
	params := logListParams{
		level:      c.Query("level"),
		category:   c.Query("category"),
		search:     c.Query("search"),
		searchDays: parseLogSearchWindowDays(c.Query("days")),
		now:        time.Now(),
	}

	limit := defaultLogExportLimit
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > maxLogExportLimit {
		limit = maxLogExportLimit
	}

	var entries []database.SystemLog
	if err := params.listQuery().Limit(limit).Find(&entries).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	format := strings.ToLower(strings.TrimSpace(c.DefaultQuery("format", "text")))
	stamp := params.now.Local().Format("20060102-150405")

	if format == "json" {
		result := make([]apiLogEntry, 0, len(entries))
		for _, e := range entries {
			result = append(result, apiLogEntry{
				ID:       e.ID,
				Time:     e.CreatedAt.Format(time.RFC3339),
				Level:    e.Level,
				Category: e.Category,
				Message:  e.Message,
				Metadata: e.Metadata,
			})
		}
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="hexgate-logs-%s.json"`, stamp))
		c.JSON(http.StatusOK, gin.H{
			"exported_at": params.now.Format(time.RFC3339),
			"count":       len(result),
			"entries":     result,
		})
		return
	}

	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="hexgate-logs-%s.log"`, stamp))
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.Status(http.StatusOK)
	bw := bufio.NewWriterSize(c.Writer, 32*1024)
	for i, e := range entries {
		if i > 0 {
			_, _ = bw.WriteString("\n\n")
		}
		_, _ = bw.WriteString(hexlog.FormatNarrativeEntry(e.CreatedAt, e.Level, e.Category, e.Message, e.Metadata))
	}
	if len(entries) > 0 {
		_ = bw.WriteByte('\n')
	}
	_ = bw.Flush()
}

// logPageAnchor 是一页首行的定位锚点（与排序键 (created_at, id) 对应）。
type logPageAnchor struct {
	ID        uint
	CreatedAt time.Time
}

// findLogPageEntries 取第 offset/limit+1 页的 entries。
//
// 深分页取舍（保留前端页码交互，不新增 URL 参数）：
//  1. 先用一条只投影 (id, created_at) 的轻量查询，按同一过滤条件 + 同一排序
//     定位本页首行作为锚点。该查询只读索引里的窄列，不需要取 message 等宽列。
//  2. 再用 logBeforeAnchorCondition 把主查询限制在锚点之后（更旧）的行，
//     主查询完全不再使用 OFFSET，页内取数固定只扫 limit 行。
//
// 与纯 keyset 游标方案相比：页码语义不变（前端 Pagination、跳页、total_pages 都不动），
// 代价是锚点定位仍是一次索引跳跃（O(offset) 索引步进，不取宽行），
// 也就是说 offset 代价被“降下来”但没有被消除；要彻底消除必须改成游标翻页，
// 那会改变前端交互与 URL 语义，风险更大，因此这里选风险更小的方案。
func findLogPageEntries(params logListParams, limit, offset int) ([]database.SystemLog, error) {
	var anchors []logPageAnchor
	if err := params.listQuery().
		Select("id, created_at").
		Offset(offset).
		Limit(1).
		Find(&anchors).Error; err != nil {
		return nil, err
	}
	if len(anchors) == 0 {
		// 页码越界：与 Offset 语义一致，返回空列表。
		return nil, nil
	}

	anchor := anchors[0]
	var entries []database.SystemLog
	if err := params.listQuery().
		Where(logBeforeAnchorCondition, anchor.CreatedAt, anchor.CreatedAt, anchor.ID).
		Limit(limit).
		Find(&entries).Error; err != nil {
		return nil, err
	}
	return entries, nil
}

// parseLogAfterID 解析增量拉取游标，非法值按“未传”处理。
func parseLogAfterID(raw string) uint {
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return uint(value)
}

// parseLogSearchWindowDays 解析搜索时间窗口（天）：
//   - 未传 / 非法值 → 默认 7 天（保持“搜索默认只看近期”的既有意图）
//   - 0（历史上表示“不限制”）或负数 → 一律收敛到上限 30 天，不放开无界全表 LIKE
//   - 大于 30 → 上限 30
func parseLogSearchWindowDays(raw string) int {
	if raw == "" {
		return defaultLogSearchWindowDays
	}
	days, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return defaultLogSearchWindowDays
	}
	if days <= 0 || days > maxLogSearchWindowDays {
		return maxLogSearchWindowDays
	}
	return days
}

// logSearchCutoff 返回搜索时间窗口的下界（含）。窗口按自然日回溯。
func logSearchCutoff(days int, now time.Time) time.Time {
	if days <= 0 || days > maxLogSearchWindowDays {
		days = maxLogSearchWindowDays
	}
	return now.AddDate(0, 0, -days)
}

func logLevelsForFilter(level string) []string {
	level = strings.TrimSpace(level)
	if level == "" {
		return nil
	}
	seen := make(map[string]struct{}, 4)
	out := make([]string, 0, 4)
	add := func(l string) {
		if l == "" {
			return
		}
		if _, ok := seen[l]; ok {
			return
		}
		seen[l] = struct{}{}
		out = append(out, l)
	}
	for _, token := range strings.Split(level, ",") {
		t := strings.ToLower(strings.TrimSpace(token))
		switch t {
		case "":
			continue
		case "warn", "warning":
			add("warn")
			add("warning")
		default:
			add(t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func getLogCategories(c *gin.Context) {
	var rawCategories []string
	store.DB.Model(&database.SystemLog{}).
		Distinct("category").
		Where("category != ''").
		Where("category != ?", "playback_route").
		Order("category ASC").
		Pluck("category", &rawCategories)

	seen := make(map[string]struct{}, len(rawCategories))
	categories := make([]string, 0, len(rawCategories))
	for _, cat := range rawCategories {
		normalized := normalizeLogCategory(cat)
		if normalized == "" || normalized == "playback_route" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		categories = append(categories, normalized)
	}
	sort.Strings(categories)

	c.JSON(http.StatusOK, gin.H{"categories": categories})
}

func clearLogs(c *gin.Context) {
	if store != nil {
		store.FlushLogs()
	}
	store.DB.Exec("DELETE FROM system_logs")
	hexlog.New("info", "system", "system.logs_cleared").
		Narrative("已清空系统历史日志，记录从此刻重新开始").
		Group("操作", hexlog.F("来源", "管理面板")).
		Emit(store)
	c.JSON(http.StatusOK, gin.H{"message": "日志已清空"})
}

func formatLogTaskLabel(index int, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Sprintf("#%d", index)
	}
	return fmt.Sprintf("#%d (%s)", index, name)
}

func formatLogBoolCN(v bool) string {
	if v {
		return "是"
	}
	return "否"
}

func formatLogAutoCN(v bool) string {
	if v {
		return "自动"
	}
	return "不自动"
}

func formatLogTaskIndexes(indexes []int) string {
	if len(indexes) == 0 {
		return "无"
	}
	parts := make([]string, 0, len(indexes))
	for _, idx := range indexes {
		parts = append(parts, fmt.Sprintf("#%d", idx))
	}
	return strings.Join(parts, ", ")
}

func formatStrmModeLabel(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "overwrite":
		return "覆盖已有"
	case "skip", "":
		return "跳过已有"
	default:
		return mode
	}
}

func formatStrmFormatLabel(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "pickcode":
		return "PickCode 链接"
	case "path", "":
		return "路径链接"
	default:
		return format
	}
}

func formatLogBytes(bytes int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
		tb = 1024 * gb
	)
	switch {
	case bytes >= tb:
		return fmt.Sprintf("%.2f TB", float64(bytes)/float64(tb))
	case bytes >= gb:
		return fmt.Sprintf("%.2f GB", float64(bytes)/float64(gb))
	case bytes >= mb:
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(mb))
	case bytes >= kb:
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(kb))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}
