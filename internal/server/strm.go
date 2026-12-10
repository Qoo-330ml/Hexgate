package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
)

func getStrmStatus(c *gin.Context) {
	strmMu.Lock()
	running := strmRunning
	idx := strmTaskIdx
	strmMu.Unlock()
	c.JSON(http.StatusOK, gin.H{"running": running, "task_index": idx})
}

func checkStrm(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}
	missing := cfg.CheckStrmReady()
	c.JSON(http.StatusOK, gin.H{"ready": len(missing) == 0, "missing": missing})
}

func generateStrm(c *gin.Context) {
	indexStr := c.Param("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的任务索引"})
		return
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}

	if missing := cfg.CheckStrmReady(); len(missing) > 0 {
		msg := "系统设置未完成，无法运行 STRM 生成任务：" + strings.Join(missing, "；")
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	strmMu.Lock()
	if strmRunning {
		strmMu.Unlock()
		c.JSON(http.StatusConflict, gin.H{"error": "已有 STRM 生成任务正在运行"})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	strmRunning = true
	strmTaskIdx = index
	strmCancel = cancel
	strmMu.Unlock()

	go runStrmGeneration(ctx, index)

	taskName := ""
	if index >= 0 && index < len(cfg.Strm.Tasks) {
		taskName = cfg.Strm.Tasks[index].Name
	}
	store.LogSystem("info", "strm", fmt.Sprintf("手动启动 STRM 生成任务 | 任务=%s", formatLogTaskLabel(index, taskName)))
	c.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("STRM 生成任务 #%d 已启动", index)})
}

func runStrmTaskBlocking(ctx context.Context, taskIndex int) error {
	strmMu.Lock()
	if strmRunning {
		strmMu.Unlock()
		return fmt.Errorf("已有 STRM 生成任务正在运行")
	}
	ctx, cancel := context.WithCancel(ctx)
	strmRunning = true
	strmTaskIdx = taskIndex
	strmCancel = cancel
	strmMu.Unlock()

	defer cancel()
	defer finishStrmGeneration()
	return runStrmTask(ctx, taskIndex)
}

func runStrmTaskForPathsBlocking(ctx context.Context, taskIndex int, paths []string) error {
	return runStrmTaskForEntriesBlocking(ctx, taskIndex, strmEntriesFromPaths(paths))
}

func strmEntriesFromPaths(paths []string) []strm.MediaEntry {
	entries := make([]strm.MediaEntry, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		entries = append(entries, strm.MediaEntry{Path: path})
	}
	return entries
}

func runStrmTaskForEntriesBlocking(ctx context.Context, taskIndex int, entries []strm.MediaEntry) error {
	strmMu.Lock()
	if strmRunning {
		strmMu.Unlock()
		return fmt.Errorf("已有 STRM 生成任务正在运行")
	}
	ctx, cancel := context.WithCancel(ctx)
	strmRunning = true
	strmTaskIdx = taskIndex
	strmCancel = cancel
	strmMu.Unlock()

	defer cancel()
	defer finishStrmGeneration()
	return runStrmTaskWithEntries(ctx, taskIndex, entries)
}

func cancelStrm(c *gin.Context) {
	strmMu.Lock()
	cancel := strmCancel
	running := strmRunning
	activeIdx := strmTaskIdx
	strmMu.Unlock()
	if !running || cancel == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "没有 STRM 生成任务正在运行"})
		return
	}
	cancel()
	store.LogSystem("info", "strm", fmt.Sprintf("已请求停止 STRM 生成任务 | 任务=#%d", activeIdx))
	c.JSON(http.StatusOK, gin.H{"message": "停止请求已发送"})
}

var strmIncrementalTracker = strm.NewIncrementalTracker(strm.DefaultFullSyncFallbackInterval)

func runStrmGeneration(ctx context.Context, taskIndex int) {
	defer finishStrmGeneration()
	_ = runStrmTaskWithOptions(ctx, taskIndex, nil, false)
}

func runScheduledStrmGeneration(ctx context.Context, taskIndex int) {
	defer finishStrmGeneration()
	_ = runStrmTaskWithOptions(ctx, taskIndex, nil, true)
}

func finishStrmGeneration() {
	strmMu.Lock()
	strmRunning = false
	strmCancel = nil
	strmMu.Unlock()
}

func runStrmTask(ctx context.Context, taskIndex int) error {
	return runStrmTaskWithEntries(ctx, taskIndex, nil)
}

func runStrmTaskForPaths(ctx context.Context, taskIndex int, paths []string) error {
	entries := make([]strm.MediaEntry, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		entries = append(entries, strm.MediaEntry{Path: path})
	}
	return runStrmTaskWithEntries(ctx, taskIndex, entries)
}

func runStrmTaskWithEntries(ctx context.Context, taskIndex int, entries []strm.MediaEntry) error {
	return runStrmTaskWithOptions(ctx, taskIndex, entries, false)
}

func runStrmTaskWithOptions(ctx context.Context, taskIndex int, entries []strm.MediaEntry, allowIncremental bool) error {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		store.LogSystem("error", "strm", fmt.Sprintf("启动 STRM 任务失败 | 任务=#%d | 阶段=加载配置 | 错误=%v", taskIndex, err))
		return err
	}

	if missing := cfg.CheckStrmReady(); len(missing) > 0 {
		msg := "系统设置未完成，无法运行 STRM 生成任务：" + strings.Join(missing, "；")
		store.LogSystem("error", "strm", fmt.Sprintf("无法启动 STRM 任务 | 任务=#%d | 原因=%s", taskIndex, strings.Join(missing, "；")))
		return errors.New(msg)
	}

	if taskIndex < 0 || taskIndex >= len(cfg.Strm.Tasks) {
		err := fmt.Errorf("无效的任务索引: %d", taskIndex)
		store.LogSystem("error", "strm", fmt.Sprintf("无法启动 STRM 任务 | 任务=#%d | 原因=任务索引超出范围", taskIndex))
		return err
	}

	task := cfg.Strm.Tasks[taskIndex]
	taskLabel := formatLogTaskLabel(taskIndex, task.Name)
	if !task.Enabled {
		err := fmt.Errorf("任务 #%d 未启用", taskIndex)
		store.LogSystem("error", "strm", fmt.Sprintf("无法启动 STRM 任务 | 任务=%s | 原因=任务未启用", taskLabel))
		return err
	}

	resolved, drvErr := resolveServerDualDriver(cfg, task.DriverName)
	if drvErr != nil {
		store.LogSystem("error", "strm", fmt.Sprintf("启动 STRM 任务失败 | 任务=%s | 阶段=初始化存储驱动 | 驱动=%s | 错误=%v", taskLabel, firstNonEmpty(task.DriverName, "默认"), drvErr))
		return drvErr
	}
	logFn := func(format string, args ...interface{}) {
		msg := fmt.Sprintf(format, args...)
		logger.Infof("[strm] " + msg)
	}
	logFn("使用存储驱动 [%s]: %s", resolved.StorageType, resolved.Name)

	dd := resolved.Driver
	drv := strm.StrmDriver(dd)

	outputDir := task.OutputDir
	if outputDir == "" {
		outputDir = cfg.Strm.OutputDir
	}
	store.LogSystem("info", "strm", fmt.Sprintf("STRM 生成任务准备就绪 | 任务=%s | 驱动=%s (%s) | 来源=%s | 输出=%s | 模式=%s | STRM形式=%s", taskLabel, resolved.Name, resolved.StorageType, task.Path, outputDir, formatStrmModeLabel(task.Mode), formatStrmFormatLabel(task.StrmFormat)))

	genCfg := strm.GenConfig{
		RedirectHost:   cfg.RedirectHostForPort(task.RedirectPort),
		APIDelayMs:     cfg.Strm.APIDelayMs,
		MediaExtMap:    cfg.Strm.MediaExtMap(),
		MetadataExtMap: cfg.Strm.MetadataExtMap(),
	}

	storageNameForTask := ""
	if resolved.StorageType != "" && resolved.StorageType != "115" {
		storageNameForTask = resolved.Name
	}

	taskCfg := strm.TaskConfig{
		Name:             task.Name,
		Path:             task.Path,
		Mode:             task.Mode,
		OutputDir:        task.OutputDir,
		StripPrefix:      task.StripPrefix,
		StrmFormat:       task.StrmFormat,
		StorageName:      storageNameForTask,
		StorageType:      resolved.StorageType,
		DownloadMetadata: task.DownloadMetadata,
	}

	var stats *strm.GenerateStats
	if len(entries) > 0 {
		var genErr error
		stats, genErr = strm.GenerateForEntries(ctx, drv, task.Path, outputDir, entries, taskCfg, genCfg, logFn)
		if genErr != nil {
			if ctx.Err() != nil {
				store.LogSystem("warn", "strm", fmt.Sprintf("STRM 增量生成任务 #%d (%s) 已取消", taskIndex, task.Name))
			}
			if stats != nil {
				store.LogSystem("error", "strm", formatStrmCompletionMessage(taskIndex, task, outputDir, stats, genErr), strmCompletionMetadata{Written: stats.Written, MediaType: task.MediaType})
			} else {
				store.LogSystem("error", "strm", fmt.Sprintf("STRM 增量生成任务 #%d (%s) 失败 | 来源=%s | 输出=%s | 错误=%v", taskIndex, task.Name, task.Path, outputDir, genErr))
			}
			return genErr
		}
	} else if task.Path != "" {
		outputRoot, _ := filepath.Abs(outputDir)
		allowOrphanDelete := strmOutputTaskCount(cfg, outputRoot) <= 1

		handledIncremental := false
		if allowIncremental {
			incStats, handled, incErr := strmIncrementalTracker.TryIncrementalSync(
				ctx,
				drv,
				resolved.Name,
				task.Path,
				outputDir,
				allowOrphanDelete,
				taskCfg,
				genCfg,
				logFn,
			)
			if handled {
				handledIncremental = true
				stats = incStats
				if incErr != nil {
					if ctx.Err() != nil {
						store.LogSystem("warn", "strm", fmt.Sprintf("STRM 增量事件任务 #%d (%s) 已取消", taskIndex, task.Name))
					}
					if stats != nil {
						store.LogSystem("error", "strm", formatStrmCompletionMessage(taskIndex, task, outputDir, stats, incErr), strmCompletionMetadata{Written: stats.Written, MediaType: task.MediaType})
					} else {
						store.LogSystem("error", "strm", fmt.Sprintf("STRM 增量事件任务 #%d (%s) 失败 | 来源=%s | 输出=%s | 错误=%v", taskIndex, task.Name, task.Path, outputDir, incErr))
					}
					return incErr
				}
			}
		}

		if !handledIncremental {
			startCursor := strm.CaptureStartCursor(ctx, drv)
			var genErr error
			stats, genErr = strm.GenerateForPath(ctx, drv, task.Path, outputDir, taskCfg, genCfg, logFn)
			if genErr != nil {
				if ctx.Err() != nil {
					store.LogSystem("warn", "strm", fmt.Sprintf("STRM 生成任务 #%d (%s) 已取消", taskIndex, task.Name))
				}
				if stats != nil {
					store.LogSystem("error", "strm", formatStrmCompletionMessage(taskIndex, task, outputDir, stats, genErr), strmCompletionMetadata{Written: stats.Written, MediaType: task.MediaType})
				} else {
					store.LogSystem("error", "strm", fmt.Sprintf("STRM 生成任务 #%d (%s) 失败 | 来源=%s | 输出=%s | 错误=%v", taskIndex, task.Name, task.Path, outputDir, genErr))
				}
				return genErr
			}
			if stats != nil && stats.Failed == 0 && startCursor != "" {
				strmIncrementalTracker.RecordFullSyncBaseline(resolved.Name, task.Path, outputDir, startCursor, stats)
			}
		}
	}

	if stats == nil {
		stats = &strm.GenerateStats{}
	}
	if len(entries) == 0 && !stats.Incremental && len(stats.Expected) > 0 && stats.Failed == 0 && stats.MediaTotal > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		outputs := map[string][]string{}
		for _, configuredTask := range cfg.Strm.Tasks {
			root, err := filepath.Abs(firstNonEmptyString(configuredTask.OutputDir, cfg.Strm.OutputDir))
			if err == nil {
				outputs[root] = nil
			}
		}
		outputRoot, _ := filepath.Abs(outputDir)
		if strmOutputTaskCount(cfg, outputRoot) > 1 {
			logFn("输出目录被多个 STRM 任务共用，跳过自动孤儿清理；可使用三方工具中的孤儿 STRM 清理插件")
		} else {
			deleted, cleanupErr := cleanupGeneratedStrm(outputRoot, stats.Expected, nestedCleanupRoots(outputRoot, outputs)...)
			if cleanupErr != nil {
				level := "error"
				if errors.Is(cleanupErr, errUnsafeStrmCleanup) {
					level = "warn"
				}
				store.LogSystem(level, "strm", fmt.Sprintf("STRM 孤儿文件清理已阻止 | 任务=%s | 输出=%s | 原因=%v", taskLabel, outputRoot, cleanupErr))
				return cleanupErr
			}
			logFn("清理无效 STRM %d 个", deleted)
		}
	}
	shouldNotifyEmby := !stats.Incremental || stats.Created > 0 || stats.Overwritten > 0 || stats.RemovedStrm > 0 || stats.MetadataDownloaded > 0
	if shouldNotifyEmby {
		notifyEmbyStrmGenerated(cfg, outputDir)
	}
	store.LogSystem("success", "strm", formatStrmCompletionMessage(taskIndex, task, outputDir, stats, nil), strmCompletionMetadata{Written: stats.Written, MediaType: task.MediaType})
	return nil
}

type strmCompletionMetadata struct {
	Written   []strm.WrittenStrm `json:"written,omitempty"`
	MediaType string             `json:"media_type,omitempty"`
}

func formatStrmCompletionMessage(taskIndex int, task gcfg.StrmTask, outputDir string, stats *strm.GenerateStats, err error) string {
	status := "完成"
	if err != nil {
		status = "完成但有失败"
	}
	msg := fmt.Sprintf(
		"STRM 生成任务 #%d (%s) %s | 来源=%s | 输出=%s | 媒体=%d | 新增=%d | 覆盖=%d | 跳过=%d | 失败=%d | 耗时=%s",
		taskIndex,
		task.Name,
		status,
		task.Path,
		outputDir,
		stats.MediaTotal,
		stats.Created,
		stats.Overwritten,
		stats.Skipped,
		stats.Failed,
		stats.Duration,
	)
	if task.DownloadMetadata {
		msg += fmt.Sprintf(
			" | 元数据=%d | 下载=%d | 元数据覆盖=%d | 元数据跳过=%d | 元数据失败=%d",
			stats.MetadataTotal,
			stats.MetadataDownloaded,
			stats.MetadataOverwritten,
			stats.MetadataSkipped,
			stats.MetadataFailed,
		)
	}
	if err != nil {
		msg += fmt.Sprintf(" | 错误=%v", err)
	}
	return msg
}
