package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/mediasegments"
)

var (
	segmentBackfillOnce      sync.Once
	segmentBackfillWakeCh    = make(chan struct{}, 1)
	segmentBackfillStopMu    sync.Mutex
	segmentBackfillCancel    context.CancelFunc
	segmentHTTPClientForTest *http.Client
)

func startMediaSegmentBackfillWorker() {
	segmentBackfillOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		segmentBackfillStopMu.Lock()
		segmentBackfillCancel = cancel
		segmentBackfillStopMu.Unlock()
		go runMediaSegmentBackfillLoop(ctx)
	})
}

func notifyMediaSegmentBackfill() {
	select {
	case segmentBackfillWakeCh <- struct{}{}:
	default:
	}
}

const (
	segmentBackfillBatchSize    = 8
	segmentBackfillConcurrency  = 2
	segmentBackfillActiveDelay  = 1500 * time.Millisecond
	segmentBackfillRetryDelay   = 3 * time.Second
	segmentBackfillIdleInterval = 30 * time.Second
)

func nextSegmentBackfillInterval(processed, batchSize int) time.Duration {
	if processed >= batchSize && batchSize > 0 {
		return segmentBackfillActiveDelay
	}
	if processed > 0 {
		return segmentBackfillRetryDelay
	}
	return segmentBackfillIdleInterval
}

func runMediaSegmentBackfillLoop(ctx context.Context) {
	if store != nil && store.DB != nil && store.MediaSegments != nil {
		_ = store.MediaSegments.RecoverStaleProcessingBackfill(store.DB, time.Now().Add(-2*time.Minute))
	}
	timer := time.NewTimer(segmentBackfillRetryDelay)
	defer timer.Stop()
	resetTimer := func(d time.Duration) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-segmentBackfillWakeCh:
			processed := drainMediaSegmentBackfillBatch(ctx, segmentBackfillBatchSize)
			resetTimer(nextSegmentBackfillInterval(processed, segmentBackfillBatchSize))
		case <-timer.C:
			processed := drainMediaSegmentBackfillBatch(ctx, segmentBackfillBatchSize)
			resetTimer(nextSegmentBackfillInterval(processed, segmentBackfillBatchSize))
		}
	}
}

func drainMediaSegmentBackfillBatch(ctx context.Context, maxJobs int) int {
	if store == nil || store.DB == nil || store.MediaSegments == nil || maxJobs <= 0 {
		return 0
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil || cfg == nil || !cfg.Emby.MediaSegments.IsEnabled() {
		return 0
	}
	jobs := make([]*database.SegmentBackfillQueue, 0, maxJobs)
	for i := 0; i < maxJobs; i++ {
		if ctx.Err() != nil {
			break
		}
		job, err := store.MediaSegments.ClaimNextBackfill(store.DB, time.Now())
		if err != nil || job == nil {
			break
		}
		jobs = append(jobs, job)
	}
	if len(jobs) == 0 {
		return 0
	}
	if len(jobs) == 1 {
		processMediaSegmentBackfillJob(ctx, cfg, jobs[0])
		return 1
	}

	workers := len(jobs)
	if workers > segmentBackfillConcurrency {
		workers = segmentBackfillConcurrency
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j *database.SegmentBackfillQueue) {
			defer wg.Done()
			defer func() { <-sem }()
			processMediaSegmentBackfillJob(ctx, cfg, j)
		}(job)
	}
	wg.Wait()
	return len(jobs)
}

func processMediaSegmentBackfillJob(ctx context.Context, cfg *gcfg.Config, job *database.SegmentBackfillQueue) {
	if job == nil || store == nil || store.DB == nil || store.MediaSegments == nil {
		return
	}
	meta := mediasegments.ItemMeta{
		ItemID:        job.ItemID,
		ItemType:      "Episode",
		SeriesID:      job.SeriesID,
		SeriesKey:     job.SeriesKey,
		SeriesName:    job.SeriesName,
		EpisodeName:   job.EpisodeName,
		IMDBID:        job.IMDBID,
		TMDBID:        job.TMDBID,
		SeasonNumber:  job.SeasonNumber,
		EpisodeNumber: job.EpisodeNumber,
	}

	// 若入队时缺少外部标识、剧名、时长，或本次为手动重检（修正历史误存的分集 ProviderIds），向 Emby 重新补全剧集级元数据
	needMetadataRefresh := !meta.CanFetchExternal() || meta.SeriesName == "" || meta.RunTimeMs == 0 || job.Reason == "manual_recheck"
	if needMetadataRefresh && embyConfigured(cfg) {
		embyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		detail, err := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey).ItemDetailMetadata(embyCtx, job.ItemID)
		cancel()
		if err == nil && detail != nil {
			if detail.Type != "" {
				meta.ItemType = detail.Type
			}
			if detail.SeriesID != "" {
				meta.SeriesID = detail.SeriesID
			}
			if detail.SeriesName != "" {
				meta.SeriesName = detail.SeriesName
			}
			if detail.Name != "" {
				meta.EpisodeName = detail.Name
			}
			if detail.IMDBID != "" {
				meta.IMDBID = mediasegments.NormalizeIMDBID(detail.IMDBID)
			}
			if detail.TMDBID > 0 {
				meta.TMDBID = detail.TMDBID
			}
			if detail.TVDBID > 0 {
				meta.TVDBID = detail.TVDBID
			}
			if detail.RunTimeMs > 0 {
				meta.RunTimeMs = detail.RunTimeMs
			}
			if detail.SeasonNumber > 0 {
				meta.SeasonNumber = detail.SeasonNumber
			}
			if detail.EpisodeNumber > 0 {
				meta.EpisodeNumber = detail.EpisodeNumber
			}
			meta.SeriesKey = meta.CanonicalSeriesKey()
		}
	}

	if !meta.CanFetchExternal() {
		_ = store.MediaSegments.CompleteBackfill(store.DB, job.ItemID, "done", "no imdb/tmdb/tvdb episode identifiers", time.Time{})
		return
	}

	var fetcher *mediasegments.Fetcher
	if segmentHTTPClientForTest != nil {
		fetcher = mediasegments.NewFetcher(cfg.Emby.MediaSegments, store, segmentHTTPClientForTest)
	} else {
		fetcher = mediasegments.NewFetcherWithProxy(cfg.Emby.MediaSegments, store, cfg.System.Proxy, 10*time.Second)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	res := fetcher.FetchEpisodeSegments(fetchCtx, meta)
	cancel()

	now := time.Now()
	savedSegments, wroteMissing := mediasegments.PersistFetchResult(store, meta, res, now)
	if savedSegments {
		_ = store.MediaSegments.CompleteBackfill(store.DB, job.ItemID, "done", "", time.Time{})
		PublishServerEvent("emby", map[string]any{"event": "media_segments_updated"})
		return
	}

	if res.TransientError != nil && job.Attempts < 4 {
		backoff := time.Duration(job.Attempts*job.Attempts) * 2 * time.Minute
		if backoff < time.Minute {
			backoff = time.Minute
		}
		_ = store.MediaSegments.CompleteBackfill(store.DB, job.ItemID, "pending", res.TransientError.Error(), now.Add(backoff))
		return
	}

	if wroteMissing {
		_ = store.MediaSegments.CompleteBackfill(store.DB, job.ItemID, "done", "", time.Time{})
		PublishServerEvent("emby", map[string]any{"event": "media_segments_updated"})
		return
	}

	errText := ""
	if res.TransientError != nil {
		errText = res.TransientError.Error()
	} else if len(res.SkippedSources) > 0 {
		errText = "all segment sources circuit-open: " + strings.Join(res.SkippedSources, ",")
	}
	nextStatus := "failed"
	nextRetry := now.Add(15 * time.Minute)
	if len(res.SkippedSources) > 0 && job.Attempts < 6 {
		nextStatus = "pending"
		nextRetry = now.Add(5 * time.Minute)
	}
	_ = store.MediaSegments.CompleteBackfill(store.DB, job.ItemID, nextStatus, errText, nextRetry)
}

// maybeEnqueueMediaSegmentFromEvent 在 Emby Webhook 收到新入库或开始播放剧集事件时按需入队回填。
func maybeEnqueueMediaSegmentFromEvent(cfg *gcfg.Config, eventName string, payload map[string]any) {
	if cfg == nil || !cfg.Emby.MediaSegments.IsEnabled() || store == nil || store.DB == nil || store.MediaSegments == nil {
		return
	}
	reason := ""
	priority := 0
	switch strings.ToLower(strings.TrimSpace(eventName)) {
	case "playback.start":
		reason = "playback"
		priority = 100
	case "library.new", "item.added":
		reason = "new_item"
		priority = 30
	default:
		return
	}
	itemType := firstNestedString(payload, "Item.Type", "NowPlayingItem.Type", "Session.NowPlayingItem.Type")
	if itemType != "" && !strings.EqualFold(itemType, "Episode") {
		return
	}
	itemID := firstNestedString(payload,
		"Item.Id", "Item.ID", "ItemId", "ItemID",
		"NowPlayingItem.Id", "NowPlayingItem.ID",
		"Session.NowPlayingItem.Id", "Session.NowPlayingItem.ID",
	)
	if itemID == "" {
		return
	}
	seriesName := firstNestedString(payload, "Item.SeriesName", "NowPlayingItem.SeriesName")
	episodeName := firstNestedString(payload, "Item.Name", "NowPlayingItem.Name")
	_ = store.MediaSegments.EnqueueBackfill(store.DB, &database.SegmentBackfillQueue{
		ItemID:      itemID,
		SeriesName:  seriesName,
		EpisodeName: episodeName,
		Reason:      reason,
		Priority:    priority,
		Status:      "pending",
		NextRetryAt: time.Now(),
	}, false)
	notifyMediaSegmentBackfill()
}

// --- Admin HTTP Handlers ---

type circuitStateView struct {
	Source              string     `json:"source"`
	Enabled             bool       `json:"enabled"`
	IsOpen              bool       `json:"is_open"`
	Category            string     `json:"category"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	OpenUntil           *time.Time `json:"open_until,omitempty"`
	RemainingSeconds    int64      `json:"remaining_seconds"`
	LastError           string     `json:"last_error"`
	LastStatusCode      int        `json:"last_status_code"`
	LastFailureAt       *time.Time `json:"last_failure_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
}

func getEmbySegmentsStatusHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.MediaSegments == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	cfg, _ := gcfg.Load(configPath)
	segCfg := gcfg.EmbyMediaSegmentsConfig{}
	if cfg != nil {
		segCfg = cfg.Emby.MediaSegments
	}

	stats, err := store.MediaSegments.Stats(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取分段统计失败"})
		return
	}

	rawCircuits, _ := store.MediaSegments.ListCircuitStates(store.DB)
	circuitBySource := make(map[string]database.SegmentSourceCircuitState, len(rawCircuits))
	for _, st := range rawCircuits {
		circuitBySource[st.Source] = st
	}
	now := time.Now()
	buildCircuitView := func(source string, enabled bool) circuitStateView {
		v := circuitStateView{Source: source, Enabled: enabled}
		if st, ok := circuitBySource[source]; ok {
			v.Category = st.Category
			v.ConsecutiveFailures = st.ConsecutiveFailures
			v.OpenUntil = st.OpenUntil
			v.LastError = st.LastError
			v.LastStatusCode = st.LastStatusCode
			v.LastFailureAt = st.LastFailureAt
			v.LastSuccessAt = st.LastSuccessAt
			if st.OpenUntil != nil && st.OpenUntil.After(now) {
				v.IsOpen = true
				v.RemainingSeconds = int64(st.OpenUntil.Sub(now).Seconds())
			}
		}
		return v
	}

	circuits := []circuitStateView{
		buildCircuitView(mediasegments.SourceIntroDB, segCfg.IsIntroDBEnabled()),
		buildCircuitView(mediasegments.SourceTODB, segCfg.IsTODBEnabled()),
	}
	queue, _ := store.MediaSegments.ListBackfillQueue(store.DB, 30)

	c.JSON(http.StatusOK, gin.H{
		"stats":    stats,
		"circuits": circuits,
		"queue":    queue,
		"config": gin.H{
			"enabled":          segCfg.IsEnabled(),
			"introdb_enabled":  segCfg.IsIntroDBEnabled(),
			"introdb_base_url": segCfg.EffectiveIntroDBBaseURL(),
			"todb_enabled":     segCfg.IsTODBEnabled(),
			"todb_base_url":    segCfg.EffectiveTODBBaseURL(),
			"todb_api_key_set": strings.TrimSpace(segCfg.TODBAPIKey) != "",
			"merge_chapters":   segCfg.IsMergeChaptersEnabled(),
		},
	})
}

func updateEmbySegmentsConfigHandler(c *gin.Context) {
	var req struct {
		Enabled        *bool   `json:"enabled"`
		IntroDBEnabled *bool   `json:"introdb_enabled"`
		IntroDBBaseURL *string `json:"introdb_base_url"`
		TODBEnabled    *bool   `json:"todb_enabled"`
		TODBBaseURL    *string `json:"todb_base_url"`
		TODBAPIKey     *string `json:"todb_api_key"`
		MergeChapters  *bool   `json:"merge_chapters"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil || cfg == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取配置失败"})
		return
	}
	if req.Enabled != nil {
		v := *req.Enabled
		cfg.Emby.MediaSegments.Enabled = &v
	}
	if req.IntroDBEnabled != nil {
		v := *req.IntroDBEnabled
		cfg.Emby.MediaSegments.IntroDBEnabled = &v
	}
	if req.IntroDBBaseURL != nil {
		cfg.Emby.MediaSegments.IntroDBBaseURL = strings.TrimSpace(*req.IntroDBBaseURL)
	}
	if req.TODBEnabled != nil {
		cfg.Emby.MediaSegments.TODBEnabled = *req.TODBEnabled
	}
	if req.TODBBaseURL != nil {
		cfg.Emby.MediaSegments.TODBBaseURL = strings.TrimSpace(*req.TODBBaseURL)
	}
	if req.TODBAPIKey != nil {
		cfg.Emby.MediaSegments.TODBAPIKey = strings.TrimSpace(*req.TODBAPIKey)
	}
	if req.MergeChapters != nil {
		v := *req.MergeChapters
		cfg.Emby.MediaSegments.MergeChapters = &v
	}

	if err := gcfg.Save(configPath, cfg); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存片头片尾配置失败: " + err.Error()})
		return
	}
	segCfg := cfg.Emby.MediaSegments
	PublishServerEvent("emby", map[string]any{"event": "media_segments_config_updated"})
	PublishServerEvent("config", map[string]any{"source": "media_segments"})
	c.JSON(http.StatusOK, gin.H{
		"message": "片头片尾配置已更新",
		"config": gin.H{
			"enabled":          segCfg.IsEnabled(),
			"introdb_enabled":  segCfg.IsIntroDBEnabled(),
			"introdb_base_url": segCfg.EffectiveIntroDBBaseURL(),
			"todb_enabled":     segCfg.IsTODBEnabled(),
			"todb_base_url":    segCfg.EffectiveTODBBaseURL(),
			"todb_api_key_set": strings.TrimSpace(segCfg.TODBAPIKey) != "",
			"merge_chapters":   segCfg.IsMergeChaptersEnabled(),
		},
	})
}

func listEmbySegmentsHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.MediaSegments == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	offset, _ := strconv.Atoi(c.Query("offset"))
	rows, total, err := store.MediaSegments.ListSegments(store.DB, database.MediaSegmentQuery{
		Status: c.Query("status"),
		Query:  c.Query("q"),
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载分段列表失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": rows, "total": total})
}

func recheckEmbySegmentsHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.MediaSegments == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	var req struct {
		ItemID        string   `json:"item_id"`
		ItemIDs       []string `json:"item_ids"`
		AnomaliesOnly bool     `json:"anomalies_only"`
		MissingOnly   bool     `json:"missing_only"`
	}
	_ = c.ShouldBindJSON(&req)

	targetIDs := make([]string, 0, len(req.ItemIDs)+1)
	seen := make(map[string]struct{})
	addID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		targetIDs = append(targetIDs, id)
	}
	addID(req.ItemID)
	for _, id := range req.ItemIDs {
		addID(id)
	}

	if req.MissingOnly {
		missingRows, err := store.MediaSegments.ListMissingItemIDs(store.DB, 200)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "查询缺失分段失败"})
			return
		}
		for _, seg := range missingRows {
			addID(seg.ItemID)
		}
	}

	if req.AnomaliesOnly || (!req.MissingOnly && len(targetIDs) == 0) {
		anomalies, err := store.MediaSegments.ListAnomalyItemIDs(store.DB, 200)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "查询异常分段失败"})
			return
		}
		for _, seg := range anomalies {
			addID(seg.ItemID)
		}
	}

	existingByItem, _ := store.MediaSegments.ListByItemIDs(store.DB, targetIDs)
	enqueued := 0
	for _, itemID := range targetIDs {
		existing := existingByItem[itemID]
		job := &database.SegmentBackfillQueue{
			ItemID:      itemID,
			Reason:      "manual_recheck",
			Priority:    90,
			Status:      "pending",
			NextRetryAt: time.Now(),
		}
		if len(existing) > 0 {
			job.SeriesID = existing[0].SeriesID
			job.SeriesKey = existing[0].SeriesKey
			job.SeriesName = existing[0].SeriesName
			job.EpisodeName = existing[0].EpisodeName
			job.IMDBID = existing[0].IMDBID
			job.TMDBID = existing[0].TMDBID
			job.SeasonNumber = existing[0].SeasonNumber
			job.EpisodeNumber = existing[0].EpisodeNumber
		}
		if err := store.MediaSegments.EnqueueBackfill(store.DB, job, true); err == nil {
			enqueued++
		}
	}
	if enqueued > 0 {
		notifyMediaSegmentBackfill()
	}
	c.JSON(http.StatusOK, gin.H{"message": "已加入重检队列", "enqueued": enqueued})
}

func resetEmbySegmentCircuitHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.MediaSegments == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	source := strings.ToLower(strings.TrimSpace(c.Param("source")))
	if source != mediasegments.SourceIntroDB && source != mediasegments.SourceTODB {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的数据源名称"})
		return
	}
	if err := store.MediaSegments.ResetCircuitState(store.DB, source); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "重置熔断状态失败"})
		return
	}
	notifyMediaSegmentBackfill()
	PublishServerEvent("emby", map[string]any{"event": "media_segments_circuit_reset", "source": source})
	c.JSON(http.StatusOK, gin.H{"message": "熔断状态已重置", "source": source})
}

func listEmbySeasonIntroMarksHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.MediaSegments == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	marks, err := store.MediaSegments.ListSeasonIntroMarks(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取手工季标失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": marks})
}

func upsertEmbySeasonIntroMarkHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.MediaSegments == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	var req struct {
		SeriesKey    string `json:"series_key"`
		SeriesName   string `json:"series_name"`
		TMDBID       int    `json:"tmdb_id"`
		SeasonNumber int    `json:"season_number"`
		FromEpisode  int    `json:"from_episode"`
		IntroStartMs int64  `json:"intro_start_ms"`
		IntroEndMs   int64  `json:"intro_end_ms"`
		Note         string `json:"note"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if req.SeasonNumber <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "季号必须大于 0"})
		return
	}
	if req.FromEpisode <= 0 {
		req.FromEpisode = 1
	}
	if req.IntroStartMs < 0 {
		req.IntroStartMs = 0
	}
	if req.IntroEndMs <= req.IntroStartMs {
		c.JSON(http.StatusBadRequest, gin.H{"error": "片头结束时间必须大于开始时间"})
		return
	}
	seriesKey := strings.TrimSpace(req.SeriesKey)
	if seriesKey == "" && req.TMDBID > 0 {
		seriesKey = "tmdb:" + strconv.Itoa(req.TMDBID)
	}
	if seriesKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供剧集标识（SeriesKey 或 TMDB ID）"})
		return
	}

	mark := &database.MediaSeasonIntroMark{
		SeriesKey:    seriesKey,
		SeriesName:   strings.TrimSpace(req.SeriesName),
		TMDBID:       req.TMDBID,
		SeasonNumber: req.SeasonNumber,
		FromEpisode:  req.FromEpisode,
		IntroStartMs: req.IntroStartMs,
		IntroEndMs:   req.IntroEndMs,
		Note:         strings.TrimSpace(req.Note),
	}
	if err := store.MediaSegments.UpsertSeasonIntroMark(store.DB, mark); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存手工季标失败: " + err.Error()})
		return
	}
	hexlog.New("info", "emby", "emby.season_intro_mark_saved").
		Narrative("已保存片头季标覆盖「%s」S%02d E%02d+ (%dms-%dms)",
			firstNonEmptyString(mark.SeriesName, mark.SeriesKey), mark.SeasonNumber, mark.FromEpisode, mark.IntroStartMs, mark.IntroEndMs).
		Emit(store)
	PublishServerEvent("emby", map[string]any{"event": "media_segments_mark_updated"})
	c.JSON(http.StatusOK, gin.H{"data": mark, "message": "手工片头季标已保存"})
}

func deleteEmbySeasonIntroMarkHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.MediaSegments == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	idVal, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || idVal == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的季标 ID"})
		return
	}
	if err := store.MediaSegments.DeleteSeasonIntroMark(store.DB, uint(idVal)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "删除手工季标失败"})
		return
	}
	PublishServerEvent("emby", map[string]any{"event": "media_segments_mark_deleted"})
	c.JSON(http.StatusOK, gin.H{"message": "手工片头季标已删除"})
}
