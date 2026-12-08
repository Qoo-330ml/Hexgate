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
	store.LogSystem("info", "organizer", fmt.Sprintf("识别整理任务 #%d 已启动", index))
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
		store.LogSystem("warn", "organizer", fmt.Sprintf("TMDB 代理配置无效，已忽略: %v", err))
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
	store.LogSystem("success", "organizer", fmt.Sprintf("整理记录 #%d 已手动重新整理: %s -> %s", record.ID, record.OriginalName, record.CurrentPath))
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
		store.LogSystem("error", "strm", fmt.Sprintf("识别整理后加载 STRM 配置失败: %v", err))
		return
	}
	if taskIndex < 0 || taskIndex >= len(cfg.Organizer.Tasks) {
		store.LogSystem("warn", "strm", fmt.Sprintf("识别整理后跳过 STRM：无效的整理任务索引 #%d", taskIndex))
		return
	}
	task := cfg.Organizer.Tasks[taskIndex]
	if !task.AutoGenerateStrm {
		return
	}
	if task.DryRun {
		store.LogSystem("info", "strm", fmt.Sprintf("识别整理任务 #%d (%s) 为演练模式，跳过自动生成 STRM", taskIndex, task.Name))
		return
	}
	if task.StrmTaskIndex < 0 || task.StrmTaskIndex >= len(cfg.Strm.Tasks) {
		store.LogSystem("warn", "strm", fmt.Sprintf("识别整理任务 #%d (%s) 未配置有效的 STRM 任务", taskIndex, task.Name))
		return
	}
	entryCount := len(result.StrmEntries)
	if entryCount == 0 {
		entryCount = len(result.StrmPaths)
	}
	if entryCount == 0 {
		store.LogSystem("info", "strm", fmt.Sprintf("识别整理任务 #%d (%s) 没有本次成功整理文件，跳过增量 STRM", taskIndex, task.Name))
		return
	}
	store.LogSystem("info", "strm", fmt.Sprintf("识别整理任务 #%d (%s) 完成后启动增量 STRM 任务 #%d，本次文件 %d 个", taskIndex, task.Name, task.StrmTaskIndex, entryCount))
	var strmErr error
	if len(result.StrmEntries) > 0 {
		strmErr = runStrmTaskForEntriesBlocking(context.Background(), task.StrmTaskIndex, result.StrmEntries)
	} else {
		strmErr = runStrmTaskForPathsBlocking(context.Background(), task.StrmTaskIndex, result.StrmPaths)
	}
	if strmErr != nil {
		store.LogSystem("error", "strm", fmt.Sprintf("识别整理后 STRM 生成失败: %v", strmErr))
	}
}
