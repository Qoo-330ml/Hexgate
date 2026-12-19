package server

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

func getUploadTasks(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	type TaskItem struct {
		Index                int      `json:"index"`
		Name                 string   `json:"name"`
		Enabled              bool     `json:"enabled"`
		LocalPath            string   `json:"local_path"`
		RemotePath           string   `json:"remote_path"`
		ConflictMode         string   `json:"conflict_mode"`
		DriverName           string   `json:"driver_name"`
		CookieName           string   `json:"cookie_name"`
		Watch                bool     `json:"watch"`
		RapidUpload          bool     `json:"rapid_upload"`
		GenerateStrm         bool     `json:"generate_strm"`
		StrmTaskIndex        int      `json:"strm_task_index"`
		IncludeExts          []string `json:"include_exts,omitempty"`
		ExcludeExts          []string `json:"exclude_exts,omitempty"`
		ExcludeDirs          []string `json:"exclude_dirs,omitempty"`
		DeleteAfterUpload    bool     `json:"delete_after_upload,omitempty"`
		RapidCooldownMode    string   `json:"rapid_cooldown_mode,omitempty"`
		RapidCooldownMinutes []int    `json:"rapid_cooldown_minutes,omitempty"`
		Running              bool     `json:"running"`
	}

	var tasks []TaskItem
	for i, t := range cfg.Upload.Tasks {
		tasks = append(tasks, TaskItem{
			Index:                i,
			Name:                 t.Name,
			Enabled:              t.Enabled,
			LocalPath:            t.LocalPath,
			RemotePath:           t.RemotePath,
			ConflictMode:         t.ConflictMode,
			DriverName:           t.DriverName,
			CookieName:           t.CookieName,
			Watch:                t.Watch,
			RapidUpload:          t.RapidUpload,
			GenerateStrm:         t.GenerateStrm,
			StrmTaskIndex:        t.StrmTaskIndex,
			IncludeExts:          t.IncludeExts,
			ExcludeExts:          t.ExcludeExts,
			ExcludeDirs:          t.ExcludeDirs,
			DeleteAfterUpload:    t.DeleteAfterUpload,
			RapidCooldownMode:    gcfg.NormalizeRapidCooldownMode(t.RapidCooldownMode, t.RapidCooldownMinutes),
			RapidCooldownMinutes: gcfg.NormalizeRapidCooldownMinutes(t.RapidCooldownMinutes),
			Running:              uploader.IsRunning(i),
		})
	}

	c.JSON(http.StatusOK, gin.H{"tasks": tasks})
}

func getUploadProgress(c *gin.Context) {
	progress := uploader.GetAllProgress()
	c.JSON(http.StatusOK, progress)
}

func runUploadTask(c *gin.Context) {
	indexStr := c.Param("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的任务索引"})
		return
	}

	if err := uploader.RunTask(index); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	taskLabel := fmt.Sprintf("#%d", index)
	if cfg, cfgErr := gcfg.Load(configPath); cfgErr == nil && index >= 0 && index < len(cfg.Upload.Tasks) {
		task := cfg.Upload.Tasks[index]
		taskLabel = formatLogTaskLabel(index, task.Name)
		hexlog.New("info", "upload", "upload.manual_trigger").
			Narrative("已手动启动上传任务 %s，准备将 %s 同步至 %s", taskLabel, task.LocalPath, task.RemotePath).
			FlowLabeled("上传路径", task.LocalPath, task.RemotePath).
			Group("任务", hexlog.F("任务", taskLabel), hexlog.F("触发方式", "管理面板")).
			Emit(store)
	} else {
		hexlog.New("info", "upload", "upload.manual_trigger").
			Narrative("已手动启动上传任务 %s", taskLabel).
			Group("任务", hexlog.F("任务", taskLabel), hexlog.F("触发方式", "管理面板")).
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{"message": "任务已启动"})
}

func cancelUploadTask(c *gin.Context) {
	indexStr := c.Param("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的任务索引"})
		return
	}
	if !uploader.CancelTask(index) {
		c.JSON(http.StatusConflict, gin.H{"error": "任务未在运行"})
		return
	}
	taskLabel := fmt.Sprintf("#%d", index)
	if cfg, cfgErr := gcfg.Load(configPath); cfgErr == nil && index >= 0 && index < len(cfg.Upload.Tasks) {
		taskLabel = formatLogTaskLabel(index, cfg.Upload.Tasks[index].Name)
	}
	hexlog.New("info", "upload", "upload.cancel_requested").
		Narrative("已发送停止信号，正在中止上传任务 %s", taskLabel).
		Group("任务", hexlog.F("任务", taskLabel), hexlog.F("来源", "管理面板")).
		Emit(store)
	c.JSON(http.StatusOK, gin.H{"message": "停止请求已发送"})
}

func getUploadRecords(c *gin.Context) {
	taskName := c.Query("task_name")
	status := c.Query("status")
	pageStr := c.DefaultQuery("page", "1")
	limitStr := c.DefaultQuery("limit", "50")

	page, _ := strconv.Atoi(pageStr)
	limit, _ := strconv.Atoi(limitStr)

	excludeStatus := ""
	if status == "" {
		excludeStatus = "skipped"
	}
	records, total, err := store.UploadRecords.List(store.DB, database.UploadRecordQuery{
		TaskName:      taskName,
		Status:        status,
		ExcludeStatus: excludeStatus,
		Page:          page,
		Limit:         limit,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"records": records,
		"total":   total,
		"page":    page,
		"limit":   limit,
	})
}

func retryUploadRecord(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的记录 ID"})
		return
	}

	record, err := store.UploadRecords.Get(store.DB, uint(id))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "上传记录不存在"})
		return
	}
	canRetrySkipped := record.Status == "skipped" && record.Message == "远程目录不存在"
	if record.Status != "failed" && !canRetrySkipped {
		c.JSON(http.StatusBadRequest, gin.H{"error": "只有失败记录或远程目录不存在的跳过记录可以重试"})
		return
	}

	if err := uploader.RetryRecord(*record); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	hexlog.New("info", "upload", "upload.record_retry").
		Narrative("已重新触发上传记录 #%d：「%s」", record.ID, firstNonEmpty(record.FileName, record.FilePath)).
		FlowLabeled("上传路径", record.FilePath, record.RemotePath).
		Group("记录", hexlog.Mono("记录 ID", fmt.Sprintf("#%d", record.ID)), hexlog.F("所属任务", firstNonEmpty(record.TaskName, "-")), hexlog.F("体积", hexlog.FormatBytes(record.FileSize))).
		Emit(store)
	c.JSON(http.StatusOK, gin.H{"message": "重试任务已启动"})
}

func clearUploadRecords(c *gin.Context) {
	scope := c.DefaultQuery("scope", "all")
	status := ""
	label := "全部"
	switch scope {
	case "all", "":
	case "uploaded":
		status = "uploaded"
		label = "成功"
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的清空范围"})
		return
	}

	deleted, err := store.UploadRecords.DeleteByStatus(store.DB, status)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	hexlog.New("info", "upload", "upload.records_cleared").
		Narrative("已清空%s上传历史记录，共清理 %d 条", label, deleted).
		Metric("清理条数", fmt.Sprintf("%d 条", deleted)).
		Group("操作", hexlog.F("范围", label)).
		Emit(store)
	c.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("已清空%s上传结果", label), "deleted": deleted})
}

func deleteUploadTask(c *gin.Context) {
	indexStr := c.Param("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的任务索引"})
		return
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if index < 0 || index >= len(cfg.Upload.Tasks) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "任务索引超出范围"})
		return
	}

	if uploader.IsRunning(index) {
		c.JSON(http.StatusConflict, gin.H{"error": "任务正在运行中，无法删除"})
		return
	}
	if uploader.HasRunningAtOrAfter(index) {
		c.JSON(http.StatusConflict, gin.H{"error": "后续上传任务正在运行中，为避免索引错位请等待运行完成后再删除"})
		return
	}

	taskName := cfg.Upload.Tasks[index].Name
	if err := gcfg.Update(configPath, func(current *gcfg.Config) error {
		if index < 0 || index >= len(current.Upload.Tasks) {
			return fmt.Errorf("任务索引超出范围")
		}
		taskName = current.Upload.Tasks[index].Name
		current.Upload.Tasks = append(current.Upload.Tasks[:index], current.Upload.Tasks[index+1:]...)
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	uploader.RemoveTaskState(index)
	if watcher != nil {
		watcher.RemoveTaskIndex(index)
		watcher.Reload()
	}

	reloadCronScheduler()

	hexlog.New("info", "upload", "upload.task_deleted").
		Narrative("已删除上传任务 %s 并刷新调度配置", formatLogTaskLabel(index, taskName)).
		Group("任务", hexlog.F("任务", formatLogTaskLabel(index, taskName))).
		Emit(store)
	c.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("任务 #%d 已删除", index)})
}
