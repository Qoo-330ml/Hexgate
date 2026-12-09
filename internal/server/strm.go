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

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/playbackstate"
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

	store.LogSystem("info", "strm", fmt.Sprintf("STRM 生成任务 #%d 已启动", index))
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

	defer finishStrmGeneration()
	return runStrmTaskWithEntries(ctx, taskIndex, entries)
}

func cancelStrm(c *gin.Context) {
	strmMu.Lock()
	cancel := strmCancel
	running := strmRunning
	strmMu.Unlock()
	if !running || cancel == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "没有 STRM 生成任务正在运行"})
		return
	}
	cancel()
	store.LogSystem("info", "strm", "STRM 生成任务已请求停止")
	c.JSON(http.StatusOK, gin.H{"message": "停止请求已发送"})
}

func runStrmGeneration(ctx context.Context, taskIndex int) {
	defer finishStrmGeneration()
	_ = runStrmTaskWithEntries(ctx, taskIndex, nil)
}

func runScheduledStrmGeneration(ctx context.Context, taskIndex int) {
	defer finishStrmGeneration()
	_ = runStrmTaskWithEntries(ctx, taskIndex, nil)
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
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		store.LogSystem("error", "strm", fmt.Sprintf("加载配置失败: %v", err))
		return err
	}

	if missing := cfg.CheckStrmReady(); len(missing) > 0 {
		msg := "系统设置未完成，无法运行 STRM 生成任务：" + strings.Join(missing, "；")
		store.LogSystem("error", "strm", msg)
		return errors.New(msg)
	}

	if taskIndex < 0 || taskIndex >= len(cfg.Strm.Tasks) {
		err := fmt.Errorf("无效的任务索引: %d", taskIndex)
		store.LogSystem("error", "strm", err.Error())
		return err
	}

	task := cfg.Strm.Tasks[taskIndex]
	if !task.Enabled {
		err := fmt.Errorf("任务 #%d 未启用", taskIndex)
		store.LogSystem("error", "strm", err.Error())
		return err
	}

	driverRef := cfg.FindIdleDualDriverByName(task.DriverName, playbackstate.HasActiveAccount)
	if driverRef == nil {
		err := fmt.Errorf("没有配置有效的 Cookie 驱动")
		store.LogSystem("error", "strm", err.Error())
		return err
	}

	logFn := func(format string, args ...interface{}) {
		msg := fmt.Sprintf(format, args...)
		logger.Infof("[strm] " + msg)
	}

	var cookieDrv *driver115.Driver115
	if driverRef.Cookie != nil {
		d := &driver115.Driver115{}
		d.SetAccountName(driverRef.Cookie.Name)
		d.FromJSON([]byte(`{"cookie":"` + driverRef.Cookie.Cookie + `"}`))
		if err := d.LoginCheck(); err != nil {
			store.LogSystem("error", "strm", fmt.Sprintf("Cookie 登录失败: %v", err))
			return err
		}
		cookieDrv = d
		logFn("使用 115 Cookie 驱动: %s", driverRef.Cookie.Name)
	}
	if cookieDrv == nil {
		err := fmt.Errorf("STRM 任务需要 115 Cookie 驱动")
		store.LogSystem("error", "strm", err.Error())
		return err
	}

	dd := dualdriver.NewDualDriver(cookieDrv)
	drv := strm.StrmDriver(dd)

	outputDir := task.OutputDir
	if outputDir == "" {
		outputDir = cfg.Strm.OutputDir
	}
	store.LogSystem("info", "strm", fmt.Sprintf("STRM 生成任务 #%d (%s) 准备 | 驱动=%s | 来源=%s | 输出=%s | 模式=%s | STRM形式=%s", taskIndex, task.Name, driverRef.Cookie.Name, task.Path, outputDir, task.Mode, task.StrmFormat))

	genCfg := strm.GenConfig{
		RedirectHost:   cfg.RedirectHostForPort(task.RedirectPort),
		APIDelayMs:     cfg.Strm.APIDelayMs,
		MediaExtMap:    cfg.Strm.MediaExtMap(),
		MetadataExtMap: cfg.Strm.MetadataExtMap(),
	}

	taskCfg := strm.TaskConfig{
		Name:             task.Name,
		Path:             task.Path,
		Mode:             task.Mode,
		OutputDir:        task.OutputDir,
		StripPrefix:      task.StripPrefix,
		StrmFormat:       task.StrmFormat,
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
	}

	if stats == nil {
		stats = &strm.GenerateStats{}
	}
	if len(entries) == 0 && len(stats.Expected) > 0 && stats.Failed == 0 && stats.MediaTotal > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		outputs := map[string][]string{}
		for _, configuredTask := range cfg.Strm.Tasks {
			if configuredTask.Enabled {
				root, err := filepath.Abs(firstNonEmptyString(configuredTask.OutputDir, cfg.Strm.OutputDir))
				if err == nil {
					outputs[root] = nil
				}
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
				store.LogSystem(level, "strm", fmt.Sprintf("STRM 任务 #%d (%s) 清理已阻止: %v", taskIndex, task.Name, cleanupErr))
				return cleanupErr
			}
			logFn("清理无效 STRM %d 个", deleted)
		}
	}
	notifyEmbyStrmGenerated(cfg, outputDir)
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
