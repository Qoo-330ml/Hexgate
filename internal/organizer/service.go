package organizer

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"go.uber.org/zap"
)

type Service struct {
	configPath string
	logger     *zap.SugaredLogger
	store      *database.Store
	doubanOnce sync.Once
	douban     *DoubanClient
	mu         sync.Mutex
	running    bool
	taskIndex  int
	cancel     context.CancelFunc
	afterRun   func(index int, result RunResult)
}

func (s *Service) getDoubanClient() *DoubanClient {
	s.doubanOnce.Do(func() {
		s.douban = NewDoubanClient()
	})
	return s.douban
}

type RunStatus struct {
	Running   bool `json:"running"`
	TaskIndex int  `json:"task_index"`
}

type RunResult struct {
	StrmPaths     []string
	StrmEntries   []strm.MediaEntry
	PipelineJobID uint
	MediaType     string
	TMDBID        int
}

type MediaHint struct {
	Context       MediaContext
	TMDBID        int
	MediaType     string
	SeasonNumber  *int
	SnapshotID    uint
	PipelineJobID uint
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
	if task.SourcePath == "" {
		return RunResult{}, fmt.Errorf("任务 %s 缺少来源目录", task.Name)
	}
	if task.MovieDestPath == "" && task.TVDestPath == "" {
		return RunResult{}, fmt.Errorf("任务 %s 至少需要配置一个目标目录", task.Name)
	}

	if task.TaskType == "local" {
		return RunResult{}, s.RunLocalTaskAndHint(ctx, index, hint)
	}

	drv, err := s.buildDualDriverForTask(cfg, index)
	if err != nil {
		return RunResult{}, err
	}

	tmdb := NewTMDBClient(cfg.Organizer.TMDBAPIKey, cfg.Organizer.Language, cfg.Organizer.Region)
	if err := tmdb.SetProxy(cfg.System.Proxy); err != nil {
		s.log("warn", "TMDB 代理配置无效，已忽略: %v", err)
	}
	mediaExts := cfg.Strm.MediaExtMap()
	source, err := drv.GetFileByPath(ctx, task.SourcePath)
	if err != nil {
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

	s.log("info", "开始任务 #%d (%s): %s", index, task.Name, task.SourcePath)
	var treePaths []string
	if entries, entryErr := drv.ExportDirTreeEntries(ctx, source.ID, task.SourcePath, 5*time.Minute); entryErr == nil {
		pathCache.preloadTree(task.SourcePath, entries)
		treePaths = make([]string, 0, len(entries))
		for _, entry := range entries {
			if p := strings.TrimSpace(entry.Path); p != "" {
				treePaths = append(treePaths, p)
			}
		}
		s.log("info", "扁平目录树扫描完成并已预热缓存: %d 个条目", len(entries))
	} else {
		if ctx.Err() != nil {
			return RunResult{}, fmt.Errorf("导出来源目录树失败: %w", entryErr)
		}
		s.log("warn", "扁平目录树扫描失败，回退 export_dir: %v", entryErr)
		treePaths, err = drv.ExportDirTree(ctx, source.ID, 5*time.Minute)
		if err != nil {
			return RunResult{}, fmt.Errorf("导出来源目录树失败: %w", err)
		}
		s.log("info", "目录树临时缓存已生成: %d 个条目", len(treePaths))
	}
	root := buildTreeFromPaths(task.SourcePath, treePaths, mediaExts)
	shareCtx, err := s.applyShareTransferOriginalNameFilter(ctx, drv, pathCache, index, task, mediaExts, root, hint)
	if err != nil {
		return RunResult{}, fmt.Errorf("筛选分享转存快照失败: %w", err)
	}
	if shareCtx != nil && shareCtx.deleted > 0 {
		s.log("info", "分享转存原始名命中: 已删除并跳过 %d 个已整理文件", shareCtx.deleted)
	}

	plan, stats := s.planFromTree(ctx, tmdb, index, task, mediaExts, root, task.MovieDestPath, task.TVDestPath, cfg.Movie, cfg.TV, hint)
	plannedRenames, plannedMoves := plan.ActionCounts()
	s.log("info", "本地整理计划已生成: 共处理 %d 个，计划动作 %d 个（重命名 %d，移动 %d），未处理 %d 个（跳过 %d，失败 %d）", stats.processed, len(plan.Actions), plannedRenames, plannedMoves, stats.unprocessed(), stats.skipped, stats.failed)
	if plan.ValidationError != nil {
		return RunResult{}, plan.ValidationError
	}
	if task.DryRun {
		elapsed := time.Since(startTime).Round(time.Millisecond)
		s.log("success", "识别整理任务 #%d (%s) dry-run 完成 | 来源=%s | 电影目标=%s | 剧集目标=%s | 共处理=%d | 计划动作=%d | 计划重命名=%d | 计划移动=%d | 未处理=%d | 跳过=%d | 失败=%d | 耗时=%s", index, task.Name, task.SourcePath, task.MovieDestPath, task.TVDestPath, stats.processed, len(plan.Actions), plannedRenames, plannedMoves, stats.unprocessed(), stats.skipped, stats.failed, elapsed)
		return RunResult{}, nil
	}
	strmEntries, err := s.executePlan(ctx, drv, plan, &stats, pathCache)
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
	}
	mediaContext := hint.effectiveContext()
	for i := range strmEntries {
		strmEntries[i].MediaType = mediaContext.MediaType
		strmEntries[i].TMDBID = mediaContext.TMDBID
		if hint != nil {
			strmEntries[i].PipelineJobID = hint.PipelineJobID
		}
	}
	elapsed := time.Since(startTime).Round(time.Millisecond)
	s.log("success", "识别整理任务 #%d (%s) 完成 | 来源=%s | 电影目标=%s | 剧集目标=%s | 共处理=%d | 重命名=%d | 移动=%d | 未处理=%d | 跳过=%d | 失败=%d | 耗时=%s", index, task.Name, task.SourcePath, task.MovieDestPath, task.TVDestPath, stats.processed, stats.renamed, stats.moved, stats.unprocessed(), stats.skipped, stats.failed, elapsed)
	result := RunResult{StrmPaths: strmPathsFromEntries(strmEntries), StrmEntries: strmEntries, MediaType: mediaContext.MediaType, TMDBID: mediaContext.TMDBID}
	if hint != nil {
		result.PipelineJobID = hint.PipelineJobID
	}
	return result, nil
}
