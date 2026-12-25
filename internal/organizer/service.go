package organizer

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"go.uber.org/zap"
)

type Service struct {
	configPath   string
	logger       *zap.SugaredLogger
	store        *database.Store
	doubanOnce   sync.Once
	douban       *DoubanClient
	tmdbMu       sync.Mutex
	tmdbSig      string
	tmdbClient   *TMDBClient
	mu           sync.Mutex
	running      bool
	taskIndex    int
	cancel       context.CancelFunc
	afterRun     func(index int, result RunResult)
	inboxCacheMu sync.Mutex
	inboxScans   map[string]*inboxScanSnapshot
	inboxScanTTL time.Duration
}

func (s *Service) getDoubanClient() *DoubanClient {
	s.doubanOnce.Do(func() {
		s.douban = NewDoubanClient()
	})
	return s.douban
}

// getTMDBClient 复用长生命周期 TMDBClient 以保留其内部 TTL 缓存，仅在配置签名变化时重建并回收旧连接池。
func (s *Service) getTMDBClient(ctx context.Context, cfg *gcfg.Config) *TMDBClient {
	apiKey := strings.TrimSpace(cfg.Organizer.TMDBAPIKey)
	lang := strings.TrimSpace(cfg.Organizer.Language)
	region := strings.TrimSpace(cfg.Organizer.Region)
	proxy := strings.TrimSpace(cfg.System.Proxy)
	sig := apiKey + "\x00" + lang + "\x00" + region + "\x00" + proxy

	s.tmdbMu.Lock()
	if s.tmdbClient != nil && s.tmdbSig == sig {
		client := s.tmdbClient
		s.tmdbMu.Unlock()
		return client
	}
	s.tmdbMu.Unlock()

	client := NewTMDBClient(apiKey, lang, region)
	if err := client.SetProxy(proxy); err != nil {
		s.emitEvent(ctx, hexlog.New("warn", "organizer", "organizer.proxy_invalid").
			Narrative("TMDB 代理配置无效，已跳过代理直接连接").
			Group("代理", hexlog.Mono("配置值", cfg.System.Proxy)).
			Error(err))
	}

	s.tmdbMu.Lock()
	if s.tmdbClient != nil && s.tmdbSig == sig {
		existing := s.tmdbClient
		s.tmdbMu.Unlock()
		client.CloseIdleConnections()
		return existing
	}
	old := s.tmdbClient
	s.tmdbClient = client
	s.tmdbSig = sig
	s.tmdbMu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
	return client
}

type RunStatus struct {
	Running   bool `json:"running"`
	TaskIndex int  `json:"task_index"`
}

type RunResult struct {
	StrmPaths      []string
	StrmEntries    []strm.MediaEntry
	PipelineJobID  uint
	MediaType      string
	TMDBID         int
	ProcessedCount int
	SkippedCount   int
	FailedCount    int
}

type MediaHint struct {
	Context            MediaContext
	TMDBID             int
	MediaType          string
	SeasonNumber       *int
	SnapshotID         uint
	PipelineJobID      uint
	OverwriteExisting  bool
	SourcePathOverride string
}

func (hint *MediaHint) effectiveContext() MediaContext {
	if hint == nil {
		return MediaContext{Mode: MediaIdentityInfer}
	}
	context := hint.Context
	if context.Mode == "" && hint.TMDBID > 0 && normalizedMediaType(hint.MediaType) != "" {
		context = MediaContext{
			Version:      1,
			Mode:         MediaIdentityLocked,
			MediaType:    normalizedMediaType(hint.MediaType),
			TMDBID:       hint.TMDBID,
			SeasonNumber: hint.SeasonNumber,
		}
	}
	return context
}

func (hint *MediaHint) pipelineJobID() uint {
	if hint == nil {
		return 0
	}
	return hint.PipelineJobID
}

func NewService(configPath string, logger *zap.SugaredLogger, store *database.Store) *Service {
	return &Service{configPath: configPath, logger: logger, store: store, taskIndex: -1}
}

func (s *Service) SetAfterRunHook(hook func(index int, result RunResult)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterRun = hook
}

func (s *Service) Status() RunStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return RunStatus{Running: s.running, TaskIndex: s.taskIndex}
}

func (s *Service) RunTaskWithResultAndHint(ctx context.Context, index int, hint *MediaHint) (RunResult, error) {
	ctx = withOrganizerRunCache(ctx)
	startTime := time.Now()
	var err error
	hint, err = s.hydrateMediaHint(hint)
	if err != nil {
		return RunResult{}, err
	}
	cfg, err := gcfg.Load(s.configPath)
	if err != nil {
		return RunResult{}, err
	}
	if index < 0 || index >= len(cfg.Organizer.Tasks) {
		return RunResult{}, fmt.Errorf("无效的任务索引: %d", index)
	}
	task := cfg.Organizer.Tasks[index]
	if !task.Enabled {
		return RunResult{}, fmt.Errorf("任务未启用: %s", task.Name)
	}
	if task.TaskType != "local" && hint != nil && strings.TrimSpace(hint.SourcePathOverride) != "" {
		task.SourcePath = strings.TrimSpace(hint.SourcePathOverride)
	}
	if task.SourcePath == "" {
		return RunResult{}, fmt.Errorf("任务 %s 缺少来源目录", task.Name)
	}
	if task.MovieDestPath == "" && task.TVDestPath == "" {
		return RunResult{}, fmt.Errorf("任务 %s 至少需要配置一个目标目录", task.Name)
	}

	if task.TaskType == "local" {
		return s.runLocalTaskWithResultAndHint(ctx, index, hint)
	}

	resolvedDrv, err := s.resolveDualDriverForTaskWithOverride(cfg, index, "")
	if err != nil {
		return RunResult{}, err
	}
	drv := resolvedDrv.Driver
	mediaContext := hint.effectiveContext()
	ctx = withRunLogContext(ctx, runLogContext{
		TaskIndex:     index,
		TaskName:      task.Name,
		DriverName:    resolvedDrv.Name,
		StorageType:   resolvedDrv.StorageType,
		PipelineJobID: hint.pipelineJobID(),
		TMDBID:        mediaContext.TMDBID,
		MediaType:     mediaContext.MediaType,
	})

	tmdb := s.getTMDBClient(ctx, cfg)
	mediaExts := cfg.Strm.MediaExtMap()
	source, err := drv.GetDirByPath(ctx, task.SourcePath)
	if err != nil {
		if isOrganizerSourceDirNotFoundError(err) && isUnhintedOrganizerRun(hint) {
			if s.logger != nil {
				s.logger.Infof("[organizer] 来源目录不存在，跳过本次巡检「%s」（来源：%s）", firstNonEmptyOrg(task.Name, fmt.Sprintf("#%d", index)), task.SourcePath)
			}
			return RunResult{}, nil
		}
		return RunResult{}, fmt.Errorf("解析来源目录失败: %w", err)
	}
	if !source.IsDir() {
		return RunResult{}, fmt.Errorf("来源路径不是目录: %s", task.SourcePath)
	}
	pathCache := newOrganizerPathCache(drv)
	pathCache.cacheFile(task.SourcePath, source)
	if !task.DryRun {
		if task.MovieDestPath != "" {
			if _, err := pathCache.ensureDir(ctx, task.MovieDestPath); err != nil {
				return RunResult{}, fmt.Errorf("准备电影目标目录失败: %w", err)
			}
		}
		if task.TVDestPath != "" {
			if _, err := pathCache.ensureDir(ctx, task.TVDestPath); err != nil {
				return RunResult{}, fmt.Errorf("准备剧集目标目录失败: %w", err)
			}
		}
	}

	modeText := "云端整理"
	if task.DryRun {
		modeText = "演练预演"
	}
	taskDisplayName := firstNonEmptyOrg(task.Name, fmt.Sprintf("#%d", index))
	if s.logger != nil {
		s.logger.Infof("[organizer] 开始%s「%s」（来源：%s）", modeText, taskDisplayName, task.SourcePath)
	}
	scanStart := time.Now()
	entries, treePaths, scanMode, scanErr := s.scanOrganizerSourceTree(ctx, drv, resolvedDrv.Name, source, index, task, hint)
	if scanErr != nil {
		return RunResult{}, fmt.Errorf("导出来源目录树失败: %w", scanErr)
	}
	if len(entries) > 0 {
		pathCache.preloadTree(task.SourcePath, entries)
	}
	if s.logger != nil {
		s.logger.Debugf("[organizer] 目录扫描完成「%s」[%s]：发现 %d 个条目（耗时 %s）", taskDisplayName, scanMode, len(treePaths), hexlog.FormatDuration(time.Since(scanStart)))
	}
	inboxCacheKey := inboxScanCacheKey(resolvedDrv.Name, task.SourcePath)
	root := buildTreeFromPaths(task.SourcePath, treePaths, mediaExts)
	shareCtx, err := s.applyShareTransferOriginalNameFilter(ctx, drv, pathCache, index, task, mediaExts, root, hint)
	if err != nil {
		return RunResult{}, fmt.Errorf("筛选分享转存快照失败: %w", err)
	}
	if shareCtx != nil && shareCtx.deleted > 0 {
		s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.share_dedupe").
			Narrative("转存去重：已自动清理 %d 个重复文件", shareCtx.deleted).
			Metric("已清理重复", fmt.Sprintf("%d 个", shareCtx.deleted)).
			Group("去重详情", hexlog.Mono("来源目录", task.SourcePath)))
	}

	plan, stats := s.planFromTree(ctx, tmdb, index, task, mediaExts, root, task.MovieDestPath, task.TVDestPath, cfg.Movie, cfg.TV, hint)
	plannedRenames, plannedMoves := plan.ActionCounts()
	if s.logger != nil {
		planSummary := hexlog.SummarizeCounts(
			hexlog.CountPart{Label: "重命名", Count: plannedRenames, Unit: "项"},
			hexlog.CountPart{Label: "归档移动", Count: plannedMoves, Unit: "项"},
			hexlog.CountPart{Label: "跳过", Count: stats.skipped, Unit: "项"},
			hexlog.CountPart{Label: "失败", Count: stats.failed, Unit: "项"},
		)
		if planSummary == "" {
			planSummary = "无待执行动作"
		}
		s.logger.Infof("[organizer] 整理计划「%s」：识别 %d 项，%s", taskDisplayName, stats.processed, planSummary)
	}
	if plan.ValidationError != nil {
		return RunResult{}, plan.ValidationError
	}
	if task.DryRun {
		if shareCtx != nil && s.store != nil {
			for _, snapID := range shareCtx.snapshotIDs {
				_ = s.store.FailShareTransferSnapshot(snapID)
			}
		}
		elapsed := time.Since(startTime).Round(time.Millisecond)
		planSummary := hexlog.SummarizeCounts(
			hexlog.CountPart{Label: "计划重命名", Count: plannedRenames, Unit: "项"},
			hexlog.CountPart{Label: "计划移动", Count: plannedMoves, Unit: "项"},
			hexlog.CountPart{Label: "跳过", Count: stats.skipped, Unit: "项"},
			hexlog.CountPart{Label: "失败", Count: stats.failed, Unit: "项"},
		)
		dryNarrative := fmt.Sprintf("整理预演「%s」完成，无可变更项目", taskDisplayName)
		if planSummary != "" {
			dryNarrative = fmt.Sprintf("整理预演「%s」完成：%s", taskDisplayName, planSummary)
		}
		s.emitEvent(ctx, hexlog.New("success", "organizer", "organizer.complete").
			Narrative("%s", dryNarrative).
			Duration(elapsed).
			FlowLabeled("整理范围", task.SourcePath, firstNonEmptyOrg(task.TVDestPath, task.MovieDestPath)).
			Metric("识别", fmt.Sprintf("%d 项", stats.processed)).
			Metric("计划动作", fmt.Sprintf("%d 项", len(plan.Actions))).
			Group("统计",
				hexlog.F("计划重命名", fmt.Sprintf("%d", plannedRenames)),
				hexlog.F("计划移动", fmt.Sprintf("%d", plannedMoves)),
				hexlog.F("未处理", fmt.Sprintf("%d", stats.unprocessed())),
				hexlog.F("跳过", fmt.Sprintf("%d", stats.skipped)),
				hexlog.F("失败", fmt.Sprintf("%d", stats.failed)),
			).
			Group("目录",
				hexlog.Mono("来源", task.SourcePath),
				hexlog.Mono("电影目标", task.MovieDestPath),
				hexlog.Mono("剧集目标", task.TVDestPath),
			).
			Data("task_name", taskDisplayName).
			Data("dry_run", true).
			Data("source", task.SourcePath).
			Data("movie_dest", task.MovieDestPath).
			Data("tv_dest", task.TVDestPath).
			Data("processed", stats.processed).
			Data("planned_actions", len(plan.Actions)).
			Data("renamed", plannedRenames).
			Data("moved", plannedMoves).
			Data("unprocessed", stats.unprocessed()).
			Data("skipped", stats.skipped).
			Data("failed", stats.failed).
			Data("duration", hexlog.FormatDuration(elapsed)))
		return RunResult{}, nil
	}
	strmEntries, err := s.executePlan(ctx, drv, plan, &stats, pathCache)
	if len(plan.Actions) > 0 || (shareCtx != nil && shareCtx.deleted > 0) {
		mutated := make([]string, 0, len(plan.Actions))
		for _, action := range plan.Actions {
			if p := strings.TrimSpace(action.Path); p != "" {
				mutated = append(mutated, p)
			}
		}
		if shareCtx != nil && shareCtx.deleted > 0 {
			for _, f := range shareCtx.files {
				if p := strings.TrimSpace(f.Path); p != "" {
					mutated = append(mutated, p)
				}
			}
		}
		s.evictInboxScanPaths(inboxCacheKey, mutated...)
	}
	if err != nil {
		return RunResult{}, err
	}
	if stats.failed == 0 {
		s.recordShareTransferOriginalNames(shareCtx)
		if shareCtx != nil {
			for _, snapID := range shareCtx.snapshotIDs {
				if snapID == 0 {
					continue
				}
				if err := s.store.CompleteShareTransferSnapshot(snapID, "", shareCtx.deleted, shareCtx.pending); err != nil {
					return RunResult{}, fmt.Errorf("完成分享转存快照失败: %w", err)
				}
			}
		}
	} else if shareCtx != nil && s.store != nil {
		// Release unfinished snapshots on failure so failed batches do not permanently block
		// future scans of the same top-level folder name.
		for _, snapID := range shareCtx.snapshotIDs {
			_ = s.store.FailShareTransferSnapshot(snapID)
		}
	}
	for i := range strmEntries {
		strmEntries[i].MediaType = mediaContext.MediaType
		strmEntries[i].TMDBID = mediaContext.TMDBID
		if hint != nil {
			strmEntries[i].PipelineJobID = hint.PipelineJobID
		}
	}
	elapsed := time.Since(startTime).Round(time.Millisecond)
	completeLevel := "success"
	if stats.failed > 0 {
		completeLevel = "error"
	}
	changeSummary := hexlog.SummarizeCounts(
		hexlog.CountPart{Label: "重命名", Count: stats.renamed, Unit: "个"},
		hexlog.CountPart{Label: "归档", Count: stats.moved, Unit: "个"},
		hexlog.CountPart{Label: "失败", Count: stats.failed, Unit: "个"},
	)
	var completeNarrative string
	switch {
	case stats.failed > 0 && changeSummary != "":
		completeNarrative = fmt.Sprintf("整理「%s」存在失败：%s", taskDisplayName, changeSummary)
	case changeSummary != "":
		completeNarrative = fmt.Sprintf("整理完成「%s」：%s", taskDisplayName, changeSummary)
	case stats.skipped > 0:
		completeNarrative = fmt.Sprintf("整理「%s」巡检完成，跳过 %d 个已整理文件", taskDisplayName, stats.skipped)
	default:
		completeNarrative = fmt.Sprintf("整理「%s」巡检完成，目录暂无待整理文件", taskDisplayName)
	}
	completeEv := hexlog.New(completeLevel, "organizer", "organizer.complete").
		Narrative("%s", completeNarrative).
		Duration(elapsed).
		FlowLabeled("整理范围", task.SourcePath, firstNonEmptyOrg(task.TVDestPath, task.MovieDestPath)).
		Metric("处理", fmt.Sprintf("%d 项", stats.processed), "good")
	if stats.moved > 0 {
		completeEv.Metric("移动", fmt.Sprintf("%d", stats.moved))
	}
	if stats.renamed > 0 {
		completeEv.Metric("重命名", fmt.Sprintf("%d", stats.renamed))
	}
	if stats.failed > 0 {
		completeEv.Metric("失败", fmt.Sprintf("%d", stats.failed), "bad")
	}
	s.emitEvent(ctx, completeEv.
		Group("统计",
			hexlog.F("重命名", fmt.Sprintf("%d", stats.renamed)),
			hexlog.F("移动", fmt.Sprintf("%d", stats.moved)),
			hexlog.F("未处理", fmt.Sprintf("%d", stats.unprocessed())),
			hexlog.F("跳过", fmt.Sprintf("%d", stats.skipped)),
			hexlog.F("失败", fmt.Sprintf("%d", stats.failed)),
		).
		Group("目录",
			hexlog.Mono("来源", task.SourcePath),
			hexlog.Mono("电影目标", task.MovieDestPath),
			hexlog.Mono("剧集目标", task.TVDestPath),
		).
		Data("task_name", taskDisplayName).
		Data("dry_run", false).
		Data("source", task.SourcePath).
		Data("movie_dest", task.MovieDestPath).
		Data("tv_dest", task.TVDestPath).
		Data("processed", stats.processed).
		Data("renamed", stats.renamed).
		Data("moved", stats.moved).
		Data("unprocessed", stats.unprocessed()).
		Data("skipped", stats.skipped).
		Data("failed", stats.failed).
		Data("duration", hexlog.FormatDuration(elapsed)))
	result := RunResult{
		StrmPaths:      strmPathsFromEntries(strmEntries),
		StrmEntries:    strmEntries,
		MediaType:      mediaContext.MediaType,
		TMDBID:         mediaContext.TMDBID,
		ProcessedCount: stats.processed,
		SkippedCount:   stats.skipped,
		FailedCount:    stats.failed,
	}
	if hint != nil {
		result.PipelineJobID = hint.PipelineJobID
	}
	if stats.failed > 0 && len(strmEntries) == 0 && (mediaContext.IsLocked() || (hint != nil && hint.PipelineJobID > 0)) {
		return result, fmt.Errorf("整理执行失败（失败 %d 项，无成功入库文件）", stats.failed)
	}
	return result, nil
}

func firstNonEmptyOrg(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
