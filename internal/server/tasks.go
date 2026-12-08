package server

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
)

const (
	taskTypeUpload    = "upload"
	taskTypeStrm      = "strm"
	taskTypeOrganizer = "organizer"
	taskTypeScheduler = "scheduler"
)

func requireTaskAccess(c *gin.Context, taskType string) bool {
	switch taskType {
	case taskTypeUpload, taskTypeStrm, taskTypeOrganizer, taskTypeScheduler:
		return true
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不存在"})
		return false
	}
}

func listTasks(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeUpload:
		getUploadTasks(c)
	case taskTypeScheduler:
		getScheduledTasks(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不支持列表"})
	}
}

func getTaskStatus(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeStrm:
		getStrmStatus(c)
	case taskTypeOrganizer:
		getOrganizerStatus(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不支持状态"})
	}
}

func checkTaskReady(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeStrm:
		checkStrm(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不支持检查"})
	}
}

func getTaskProgress(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeUpload:
		getUploadProgress(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不支持进度"})
	}
}

func runTask(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeUpload:
		runUploadTask(c)
	case taskTypeStrm:
		generateStrm(c)
	case taskTypeOrganizer:
		runOrganizerTask(c)
	case taskTypeScheduler:
		runSchedulerTaskByIndex(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不存在"})
	}
}

func cancelIndexedTask(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeUpload:
		cancelUploadTask(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不支持按索引停止"})
	}
}

func cancelTask(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeStrm:
		cancelStrm(c)
	case taskTypeOrganizer:
		cancelOrganizerTask(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不支持停止"})
	}
}

func deleteTask(c *gin.Context) {
	taskType := c.Param("type")
	if !requireTaskAccess(c, taskType) {
		return
	}
	switch taskType {
	case taskTypeUpload:
		deleteUploadTask(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "任务类型不支持删除"})
	}
}

func runSchedulerTaskByIndex(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("index"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的任务 ID"})
		return
	}
	if !runScheduledTaskNow(cron.EntryID(id)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "计划任务不存在"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
