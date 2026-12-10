package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/gin-gonic/gin"
)

func getOrganizerStatus(c *gin.Context) {
	if orgService == nil {
		c.JSON(http.StatusOK, gin.H{"running": false, "task_index": -1})
		return
	}
	c.JSON(http.StatusOK, orgService.Status())
}

func runOrganizerTask(c *gin.Context) {
	indexStr := c.Param("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的任务索引"})
		return
	}
	if orgService == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "识别整理服务未初始化"})
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if index < 0 || index >= len(cfg.Organizer.Tasks) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的任务索引"})
		return
	}
	if err := orgService.RunTaskAsync(index); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	task := cfg.Organizer.Tasks[index]
	store.LogSystem("info", "organizer", fmt.Sprintf("手动启动识别整理任务 | 任务=%s | 来源=%s", formatLogTaskLabel(index, task.Name), firstNonEmpty(task.SourcePath, "-")))
	c.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("识别整理任务 #%d 已启动", index)})
}

func getOrganizerRecords(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	status := c.Query("status")
	query := database.OrganizerRecordQuery{Status: status, Page: page, Limit: limit}
	if status == "" {
		query.ExcludeStatuses = []string{"planned", "renamed"}
	}
	records, total, err := store.ListOrganizerRecords(query)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"records": records, "total": total})
}

func searchOrganizerTMDB(c *gin.Context) {
	mediaType := c.DefaultQuery("type", "movie")
	query := c.Query("query")
	year, _ := strconv.Atoi(c.Query("year"))
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	tmdb := organizer.NewTMDBClient(cfg.Organizer.TMDBAPIKey, cfg.Organizer.Language, cfg.Organizer.Region)
	if err := tmdb.SetProxy(cfg.System.Proxy); err != nil {
		store.LogSystem("warn", "organizer", fmt.Sprintf("TMDB 代理配置无效，已忽略 | 代理=%s | 错误=%v", cfg.System.Proxy, err))
	}
	results, err := tmdb.SearchOptions(c.Request.Context(), mediaType, query, year)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"results": results})
}

func reorganizeOrganizerRecord(c *gin.Context) {
	id64, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id64 == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的整理记录 ID"})
		return
	}
	if orgService == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "识别整理服务未初始化"})
		return
	}
	var req organizer.ManualReorganizeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	record, err := orgService.ReorganizeRecord(c.Request.Context(), uint(id64), req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	store.LogSystem("success", "organizer", fmt.Sprintf("手动重新整理完成 | 记录=#%d | 原文件=%s | 新路径=%s", record.ID, record.OriginalName, record.CurrentPath))
	c.JSON(http.StatusOK, gin.H{"message": "重新整理完成", "record": record})
}

func cancelOrganizerTask(c *gin.Context) {
	if orgService == nil || !orgService.Cancel() {
		c.JSON(http.StatusConflict, gin.H{"error": "没有识别整理任务正在运行"})
		return
	}
	store.LogSystem("info", "organizer", "识别整理任务已请求停止")
	c.JSON(http.StatusOK, gin.H{"message": "停止请求已发送"})
}

func runOrganizerAutoStrm(taskIndex int, result organizer.RunResult) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		store.LogSystem("error", "strm", fmt.Sprintf("整理完成后加载 STRM 配置失败 | 整理任务=#%d | 错误=%v", taskIndex, err))
		return
	}
	if taskIndex < 0 || taskIndex >= len(cfg.Organizer.Tasks) {
		store.LogSystem("warn", "strm", fmt.Sprintf("整理完成后跳过 STRM | 原因=无效的整理任务索引 #%d", taskIndex))
		return
	}
	task := cfg.Organizer.Tasks[taskIndex]
	taskLabel := formatLogTaskLabel(taskIndex, task.Name)
	if !task.AutoGenerateStrm {
		return
	}
	if task.DryRun {
		store.LogSystem("info", "strm", fmt.Sprintf("整理完成后跳过自动 STRM | 整理任务=%s | 原因=当前为演练模式", taskLabel))
		return
	}
	if task.StrmTaskIndex < 0 || task.StrmTaskIndex >= len(cfg.Strm.Tasks) {
		store.LogSystem("warn", "strm", fmt.Sprintf("整理完成后跳过自动 STRM | 整理任务=%s | 原因=未绑定有效的 STRM 任务", taskLabel))
		return
	}
	strmTask := cfg.Strm.Tasks[task.StrmTaskIndex]
	strmLabel := formatLogTaskLabel(task.StrmTaskIndex, strmTask.Name)
	entryCount := len(result.StrmEntries)
	if entryCount == 0 {
		entryCount = len(result.StrmPaths)
	}
	if entryCount == 0 {
		store.LogSystem("info", "strm", fmt.Sprintf("整理完成后跳过增量 STRM | 整理任务=%s | 原因=本次没有新整理成功的文件", taskLabel))
		return
	}
	store.LogSystem("info", "strm", fmt.Sprintf("整理完成后自动启动增量 STRM | 整理任务=%s | STRM任务=%s | 本次文件=%d", taskLabel, strmLabel, entryCount))
	var strmErr error
	if len(result.StrmEntries) > 0 {
		strmErr = runStrmTaskForEntriesBlocking(context.Background(), task.StrmTaskIndex, result.StrmEntries)
	} else {
		strmErr = runStrmTaskForPathsBlocking(context.Background(), task.StrmTaskIndex, result.StrmPaths)
	}
	if strmErr != nil {
		store.LogSystem("error", "strm", fmt.Sprintf("整理完成后自动 STRM 生成失败 | 整理任务=%s | STRM任务=%s | 错误=%v", taskLabel, strmLabel, strmErr))
	}
}
