package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

const (
	defaultBatchDeleteLimitFiles = 50
	defaultBatchDeleteLimitGB    = 200
)

var errBatchDeletionGuardTriggered = errors.New("触发批量删除熔断护栏")

func checkBatchDeletionGuard(fileCount int, totalBytes int64, limitFiles, limitGB int) error {
	if limitFiles <= 0 {
		limitFiles = defaultBatchDeleteLimitFiles
	}
	if limitGB <= 0 {
		limitGB = defaultBatchDeleteLimitGB
	}
	maxBytes := int64(limitGB) << 30
	if fileCount > limitFiles {
		return fmt.Errorf("%w: 待清理文件数 %d 超过单批安全上限 %d，已暂停自动清理", errBatchDeletionGuardTriggered, fileCount, limitFiles)
	}
	if totalBytes > maxBytes {
		return fmt.Errorf("%w: 待清理体积 %.2f GB 超过单批安全上限 %d GB，已暂停自动清理", errBatchDeletionGuardTriggered, float64(totalBytes)/float64(1<<30), limitGB)
	}
	return nil
}

func enqueuePendingRemoteDeletion(ctx context.Context, cfg *gcfg.Config, source, driverName, remoteFileID, remotePath, localPath string, sizeBytes int64, reason string) (*database.PendingDeletion, error) {
	if store == nil {
		return nil, fmt.Errorf("数据库未初始化")
	}
	days := 7
	if cfg != nil {
		days = cfg.Emby.EffectiveDelayedDeleteDays()
	}
	item := &database.PendingDeletion{
		Source:       source,
		DriverName:   driverName,
		RemoteFileID: remoteFileID,
		RemotePath:   remotePath,
		LocalPath:    localPath,
		SizeBytes:    sizeBytes,
		Reason:       reason,
		Status:       database.PendingDeletionStatusPending,
		PurgeAfter:   time.Now().Add(time.Duration(days) * 24 * time.Hour),
	}
	if err := store.CreatePendingDeletion(item); err != nil {
		return nil, err
	}
	return item, nil
}

func listPendingDeletions(c *gin.Context) {
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	status := strings.TrimSpace(c.DefaultQuery("status", database.PendingDeletionStatusPending))
	if status == "all" {
		status = ""
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "200"))
	items, err := store.ListPendingDeletions(status, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var totalBytes int64
	for _, it := range items {
		totalBytes += it.SizeBytes
	}
	c.JSON(http.StatusOK, gin.H{
		"items":       items,
		"total_count": len(items),
		"total_bytes": totalBytes,
	})
}

func restorePendingDeletion(c *gin.Context) {
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	id64, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id64 == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的记录 ID"})
		return
	}
	item, err := store.GetPendingDeletion(uint(id64))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "待删除记录不存在"})
		return
	}
	if item.Status != database.PendingDeletionStatusPending && item.Status != database.PendingDeletionStatusFailed {
		c.JSON(http.StatusBadRequest, gin.H{"error": "当前状态不可恢复"})
		return
	}
	if err := store.UpdatePendingDeletion(item.ID, map[string]any{
		"status":        database.PendingDeletionStatusRestored,
		"error_message": "",
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	store.LogSystem("info", "emby", fmt.Sprintf("已从延迟回收池恢复文件 | 驱动=%s | 路径=%s", firstNonEmpty(item.DriverName, "默认"), item.RemotePath))
	c.JSON(http.StatusOK, gin.H{"message": "已取消待删除计划"})
}

func purgePendingDeletion(c *gin.Context) {
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	id64, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id64 == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的记录 ID"})
		return
	}
	item, err := store.GetPendingDeletion(uint(id64))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "待删除记录不存在"})
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := executePendingDeletion(c.Request.Context(), cfg, item); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "已彻底清理云端文件"})
}

func purgeDuePendingDeletionsHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	force := c.Query("force") == "true" || c.Query("force") == "1"
	purged, err := runDuePendingDeletions(c.Request.Context(), cfg, !force)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errBatchDeletionGuardTriggered) {
			status = http.StatusConflict
		}
		c.JSON(status, gin.H{"error": err.Error(), "purged": purged})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("已清理 %d 个到期文件", purged), "purged": purged})
}

func runDuePendingDeletions(ctx context.Context, cfg *gcfg.Config, enforceGuard bool) (int, error) {
	if store == nil {
		return 0, nil
	}
	items, err := store.ListDuePendingDeletions(time.Now(), 500)
	if err != nil || len(items) == 0 {
		return 0, err
	}
	if enforceGuard && cfg != nil {
		var totalBytes int64
		for _, item := range items {
			totalBytes += item.SizeBytes
		}
		if err := checkBatchDeletionGuard(len(items), totalBytes, cfg.Emby.EffectiveBatchLimitFiles(), cfg.Emby.EffectiveBatchLimitGB()); err != nil {
			store.LogSystem("warn", "emby", fmt.Sprintf("延迟回收批量清理已熔断保护 | 待删文件=%d | 总大小=%s | 原因=%v", len(items), formatLogBytes(totalBytes), err))
			return 0, err
		}
	}
	purged := 0
	for i := range items {
		if ctx.Err() != nil {
			return purged, ctx.Err()
		}
		if err := executePendingDeletion(ctx, cfg, &items[i]); err == nil {
			purged++
		}
	}
	return purged, nil
}

func executePendingDeletion(ctx context.Context, cfg *gcfg.Config, item *database.PendingDeletion) error {
	if item == nil {
		return nil
	}
	// 只按 File ID 删云端，先删云端成功再更新台账状态（借鉴 MovieClaw cloud-storage.md §10）。
	fileID := strings.TrimSpace(item.RemoteFileID)
	if fileID != "" {
		drv, err := buildDeleteDualDriver(cfg, item.DriverName)
		if err != nil {
			_ = store.UpdatePendingDeletion(item.ID, map[string]any{
				"status":        database.PendingDeletionStatusFailed,
				"error_message": err.Error(),
			})
			return err
		}
		if err := drv.Delete(ctx, fileID); err != nil {
			_ = store.UpdatePendingDeletion(item.ID, map[string]any{
				"status":        database.PendingDeletionStatusFailed,
				"error_message": err.Error(),
			})
			return err
		}
	}
	_ = store.UpdatePendingDeletion(item.ID, map[string]any{
		"status":        database.PendingDeletionStatusPurged,
		"error_message": "",
	})
	store.LogSystem("success", "emby", fmt.Sprintf("延迟回收已彻底清理云端文件 | 驱动=%s | 路径=%s | 文件ID=%s", firstNonEmpty(item.DriverName, "默认"), item.RemotePath, firstNonEmpty(fileID, "无")))
	return nil
}
