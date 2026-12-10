package server

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func getUploadTasks(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	type TaskItem struct {
		Index         int    `json:"index"`
		Name          string `json:"name"`
		Enabled       bool   `json:"enabled"`
		LocalPath     string `json:"local_path"`
		RemotePath    string `json:"remote_path"`
		ConflictMode  string `json:"conflict_mode"`
		DriverName    string `json:"driver_name"`
		CookieName    string `json:"cookie_name"`
		Watch         bool   `json:"watch"`
		RapidUpload   bool   `json:"rapid_upload"`
		GenerateStrm  bool   `json:"generate_strm"`
		StrmTaskIndex int    `json:"strm_task_index"`
		Running       bool   `json:"running"`
	}

	var tasks []TaskItem
	for i, t := range cfg.Upload.Tasks {
		tasks = append(tasks, TaskItem{
			Index:         i,
			Name:          t.Name,
			Enabled:       t.Enabled,
			LocalPath:     t.LocalPath,
			RemotePath:    t.RemotePath,
			ConflictMode:  t.ConflictMode,
			DriverName:    t.DriverName,
			CookieName:    t.CookieName,
			Watch:         t.Watch,
			RapidUpload:   t.RapidUpload,
			GenerateStrm:  t.GenerateStrm,
			StrmTaskIndex: t.StrmTaskIndex,
			Running:       uploader.IsRunning(i),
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
		store.LogSystem("info", "upload", fmt.Sprintf("手动启动上传任务 | 任务=%s | 本地=%s | 远程=%s", taskLabel, task.LocalPath, task.RemotePath))
	} else {
		store.LogSystem("info", "upload", fmt.Sprintf("手动启动上传任务 | 任务=%s", taskLabel))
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
	store.LogSystem("info", "upload", fmt.Sprintf("已请求停止上传任务 | 任务=%s", taskLabel))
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

	store.LogSystem("info", "upload", fmt.Sprintf("已重新触发上传记录 | 记录=#%d | 任务=%s | 文件=%s", record.ID, firstNonEmpty(record.TaskName, "-"), firstNonEmpty(record.FileName, record.FilePath)))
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
	store.LogSystem("info", "upload", fmt.Sprintf("已清空上传记录 | 范围=%s | 数量=%d 条", label, deleted))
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

	store.LogSystem("info", "upload", fmt.Sprintf("已删除上传任务 | 任务=%s", formatLogTaskLabel(index, taskName)))
	c.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("任务 #%d 已删除", index)})
}
