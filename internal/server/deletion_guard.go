package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type pendingCloudDeleter interface {
	Delete(ctx context.Context, fileIDs ...string) error
}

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
	hexlog.New("info", "emby", "emby.recycle_restored").
		Narrative("已从延迟回收池恢复文件「%s」（驱动：%s）", hexlog.PathLeaf(item.RemotePath), firstNonEmpty(item.DriverName, "默认")).
		Group("回收", hexlog.F("存储驱动", firstNonEmpty(item.DriverName, "默认")), hexlog.Mono("路径", item.RemotePath)).
		Emit(store)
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
	return runDuePendingDeletionsFiltered(ctx, cfg, enforceGuard, "")
}

func runDuePendingDeletionsFiltered(ctx context.Context, cfg *gcfg.Config, enforceGuard bool, onlySource string) (int, error) {
	if store == nil {
		return 0, nil
	}
	items, err := store.ListDuePendingDeletions(time.Now(), 500)
	if err != nil || len(items) == 0 {
		return 0, err
	}
	if onlySource = strings.TrimSpace(onlySource); onlySource != "" {
		filtered := make([]database.PendingDeletion, 0, len(items))
		for _, item := range items {
			if strings.EqualFold(strings.TrimSpace(item.Source), onlySource) {
				filtered = append(filtered, item)
			}
		}
		items = filtered
		if len(items) == 0 {
			return 0, nil
		}
	}
	if enforceGuard && cfg != nil {
		var totalBytes int64
		for _, item := range items {
			totalBytes += item.SizeBytes
		}
		if err := checkBatchDeletionGuard(len(items), totalBytes, cfg.Emby.EffectiveBatchLimitFiles(), cfg.Emby.EffectiveBatchLimitGB()); err != nil {
			hexlog.New("warn", "emby", "emby.recycle_circuit_breaker").
				Narrative("延迟回收批量清理已触发熔断保护（待删 %d 个文件，共 %s），已暂停自动删除", len(items), formatLogBytes(totalBytes)).
				Metric("待删文件", fmt.Sprintf("%d 个", len(items)), "warn").
				Metric("总大小", formatLogBytes(totalBytes)).
				Error(err).
				Emit(store)
			return 0, err
		}
	}
	// Group items with cloud RemoteFileID by driver so cloud deletes execute in batches
	// instead of 1 RPC per file, falling back to per-item execution if a batch fails.
	purged := 0
	var allRemovedStrmPaths []string

	type driverBatch struct {
		driverName string
		items      []*database.PendingDeletion
	}
	batchesByDriver := make(map[string]*driverBatch)
	var batchOrder []string
	var localOnly []*database.PendingDeletion

	for i := range items {
		item := &items[i]
		if strings.TrimSpace(item.RemoteFileID) == "" {
			localOnly = append(localOnly, item)
			continue
		}
		drvKey := strings.TrimSpace(item.DriverName)
		b, ok := batchesByDriver[drvKey]
		if !ok {
			b = &driverBatch{driverName: drvKey}
			batchesByDriver[drvKey] = b
			batchOrder = append(batchOrder, drvKey)
		}
		b.items = append(b.items, item)
	}

	for _, item := range localOnly {
		if ctx.Err() != nil {
			if len(allRemovedStrmPaths) > 0 {
				notifyEmbyPathsRemovedBatch(allRemovedStrmPaths)
			}
			return purged, ctx.Err()
		}
		removedPaths, err := executePendingDeletionDeferredNotify(ctx, cfg, item)
		if err == nil {
			purged++
			allRemovedStrmPaths = append(allRemovedStrmPaths, removedPaths...)
		}
	}

	const cloudDeleteChunkSize = 50
	for _, drvKey := range batchOrder {
		if ctx.Err() != nil {
			if len(allRemovedStrmPaths) > 0 {
				notifyEmbyPathsRemovedBatch(allRemovedStrmPaths)
			}
			return purged, ctx.Err()
		}
		b := batchesByDriver[drvKey]
		if len(b.items) == 1 {
			removedPaths, err := executePendingDeletionDeferredNotify(ctx, cfg, b.items[0])
			if err == nil {
				purged++
				allRemovedStrmPaths = append(allRemovedStrmPaths, removedPaths...)
			}
			continue
		}
		drv, drvErr := buildDeleteDualDriver(cfg, b.driverName)
		if drvErr != nil {
			for _, item := range b.items {
				_ = store.UpdatePendingDeletion(item.ID, map[string]any{
					"status":        database.PendingDeletionStatusFailed,
					"error_message": drvErr.Error(),
				})
			}
			continue
		}
		abortedDriver := false
		for start := 0; start < len(b.items) && !abortedDriver; start += cloudDeleteChunkSize {
			if ctx.Err() != nil {
				if len(allRemovedStrmPaths) > 0 {
					notifyEmbyPathsRemovedBatch(allRemovedStrmPaths)
				}
				return purged, ctx.Err()
			}
			end := start + cloudDeleteChunkSize
			if end > len(b.items) {
				end = len(b.items)
			}
			chunk := b.items[start:end]
			fileIDs := make([]string, 0, len(chunk))
			for _, item := range chunk {
				fileIDs = append(fileIDs, strings.TrimSpace(item.RemoteFileID))
			}
			if batchErr := drv.Delete(ctx, fileIDs...); batchErr != nil {
				if ctx.Err() != nil || vfs.ShouldAbortFallback(batchErr) {
					// Upstream auth / rate-limit / 115 risk control error: abort fallback immediately
					// instead of amplifying 1 failed batch call into 50 per-item calls.
					for _, rem := range b.items[start:] {
						_ = store.UpdatePendingDeletion(rem.ID, map[string]any{
							"status":        database.PendingDeletionStatusFailed,
							"error_message": batchErr.Error(),
						})
					}
					abortedDriver = true
					break
				}
				// Partial/item-level failure (e.g. one invalid file ID): fall back per item reusing drv.
				for i, item := range chunk {
					if ctx.Err() != nil {
						if len(allRemovedStrmPaths) > 0 {
							notifyEmbyPathsRemovedBatch(allRemovedStrmPaths)
						}
						return purged, ctx.Err()
					}
					removedPaths, err := executePendingDeletionWithDriver(ctx, cfg, drv, item)
					if err == nil {
						purged++
						allRemovedStrmPaths = append(allRemovedStrmPaths, removedPaths...)
						continue
					}
					if vfs.ShouldAbortFallback(err) {
						for _, rem := range chunk[i+1:] {
							_ = store.UpdatePendingDeletion(rem.ID, map[string]any{
								"status":        database.PendingDeletionStatusFailed,
								"error_message": err.Error(),
							})
						}
						for _, rem := range b.items[end:] {
							_ = store.UpdatePendingDeletion(rem.ID, map[string]any{
								"status":        database.PendingDeletionStatusFailed,
								"error_message": err.Error(),
							})
						}
						abortedDriver = true
						break
					}
				}
				continue
			}
			for _, item := range chunk {
				_ = store.UpdatePendingDeletion(item.ID, map[string]any{
					"status":        database.PendingDeletionStatusPurged,
					"error_message": "",
				})
				removedPaths := cleanupStrmAndCacheForRemotePath(cfg, item.DriverName, item.RemotePath, item.LocalPath)
				allRemovedStrmPaths = append(allRemovedStrmPaths, removedPaths...)
				hexlog.New("success", "emby", "emby.recycle_purged").
					Narrative("延迟回收已彻底清理云端文件「%s」（驱动：%s，联动清理 STRM %d 个）", hexlog.PathLeaf(item.RemotePath), firstNonEmpty(item.DriverName, "默认"), len(removedPaths)).
					Group("凭据", hexlog.F("存储驱动", firstNonEmpty(item.DriverName, "默认")), hexlog.Mono("路径", item.RemotePath), hexlog.Mono("FileID", firstNonEmpty(strings.TrimSpace(item.RemoteFileID), "无"))).
					Emit(store)
				purged++
			}
		}
	}
	if len(allRemovedStrmPaths) > 0 {
		notifyEmbyPathsRemovedBatch(allRemovedStrmPaths)
	}
	return purged, nil
}

func executePendingDeletion(ctx context.Context, cfg *gcfg.Config, item *database.PendingDeletion) error {
	removedPaths, err := executePendingDeletionDeferredNotify(ctx, cfg, item)
	if len(removedPaths) > 0 {
		notifyEmbyPathsRemovedBatch(removedPaths)
	}
	return err
}

func executePendingDeletionDeferredNotify(ctx context.Context, cfg *gcfg.Config, item *database.PendingDeletion) ([]string, error) {
	return executePendingDeletionWithDriver(ctx, cfg, nil, item)
}

func executePendingDeletionWithDriver(ctx context.Context, cfg *gcfg.Config, drv pendingCloudDeleter, item *database.PendingDeletion) ([]string, error) {
	if item == nil {
		return nil, nil
	}
	// 只按 File ID 删云端，先删云端成功再更新台账状态（借鉴 MovieClaw cloud-storage.md §10）。
	fileID := strings.TrimSpace(item.RemoteFileID)
	if fileID != "" {
		if drv == nil {
			var err error
			drv, err = buildDeleteDualDriver(cfg, item.DriverName)
			if err != nil {
				_ = store.UpdatePendingDeletion(item.ID, map[string]any{
					"status":        database.PendingDeletionStatusFailed,
					"error_message": err.Error(),
				})
				return nil, err
			}
		}
		if err := drv.Delete(ctx, fileID); err != nil {
			_ = store.UpdatePendingDeletion(item.ID, map[string]any{
				"status":        database.PendingDeletionStatusFailed,
				"error_message": err.Error(),
			})
			return nil, err
		}
	}
	_ = store.UpdatePendingDeletion(item.ID, map[string]any{
		"status":        database.PendingDeletionStatusPurged,
		"error_message": "",
	})
	// Clean up associated local .strm files and PathPickCode cache; caller batches Emby notifications.
	removedPaths := cleanupStrmAndCacheForRemotePath(cfg, item.DriverName, item.RemotePath, item.LocalPath)
	hexlog.New("success", "emby", "emby.recycle_purged").
		Narrative("延迟回收已彻底清理云端文件「%s」（驱动：%s，联动清理 STRM %d 个）", hexlog.PathLeaf(item.RemotePath), firstNonEmpty(item.DriverName, "默认"), len(removedPaths)).
		Group("凭据", hexlog.F("存储驱动", firstNonEmpty(item.DriverName, "默认")), hexlog.Mono("路径", item.RemotePath), hexlog.Mono("FileID", firstNonEmpty(fileID, "无"))).
		Emit(store)
	return removedPaths, nil
}

// resolveLocalStrmPathsForRemotePath maps a cloud/local media path to any matching generated .strm files.
func resolveLocalStrmPathsForRemotePath(cfg *gcfg.Config, driverName, remotePath string) []string {
	if cfg == nil {
		return nil
	}
	cleanRemote := strings.Trim(strings.TrimSpace(strings.ReplaceAll(remotePath, "\\", "/")), "/")
	if cleanRemote == "" {
		return nil
	}
	ext := filepath.Ext(cleanRemote)
	stemRemote := strings.TrimSuffix(cleanRemote, ext) + ".strm"

	seen := make(map[string]bool)
	var out []string
	addPath := func(p string) {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || p == "." || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}

	for _, task := range cfg.Strm.Tasks {
		if strings.TrimSpace(driverName) != "" && strings.TrimSpace(task.DriverName) != "" &&
			!strings.EqualFold(strings.TrimSpace(task.DriverName), strings.TrimSpace(driverName)) {
			continue
		}
		outDir := strings.TrimSpace(task.OutputDir)
		if outDir == "" {
			outDir = strings.TrimSpace(cfg.Strm.OutputDir)
		}
		if outDir == "" {
			continue
		}
		taskRoot := strings.Trim(strings.TrimSpace(strings.ReplaceAll(task.Path, "\\", "/")), "/")
		if taskRoot != "" {
			if strings.HasPrefix(strings.ToLower(cleanRemote), strings.ToLower(taskRoot)+"/") {
				rel := strings.TrimPrefix(stemRemote[len(taskRoot):], "/")
				addPath(filepath.Join(outDir, filepath.FromSlash(rel)))
				addPath(filepath.Join(outDir, filepath.FromSlash(stemRemote)))
			}
		} else {
			addPath(filepath.Join(outDir, filepath.FromSlash(stemRemote)))
		}
	}
	return out
}

func cleanupStrmAndEmbyForRemotePath(cfg *gcfg.Config, driverName, remotePath, explicitLocalPaths string) int {
	removedPaths := cleanupStrmAndCacheForRemotePath(cfg, driverName, remotePath, explicitLocalPaths)
	if len(removedPaths) > 0 {
		notifyEmbyPathsRemovedBatch(removedPaths)
	}
	return len(removedPaths)
}

func cleanupStrmAndCacheForRemotePath(cfg *gcfg.Config, driverName, remotePath, explicitLocalPaths string) []string {
	candidates := make([]string, 0, 4)
	seen := make(map[string]bool)
	appendCandidate := func(p string) {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || p == "." || seen[p] {
			return
		}
		seen[p] = true
		candidates = append(candidates, p)
	}
	for _, part := range strings.Split(explicitLocalPaths, "|") {
		appendCandidate(part)
	}
	for _, p := range resolveLocalStrmPathsForRemotePath(cfg, driverName, remotePath) {
		appendCandidate(p)
	}
	var removedPaths []string
	for _, strmPath := range candidates {
		if !strings.EqualFold(filepath.Ext(strmPath), ".strm") {
			continue
		}
		if info, err := os.Stat(strmPath); err == nil && !info.IsDir() {
			if rmErr := os.Remove(strmPath); rmErr == nil {
				removedPaths = append(removedPaths, strmPath)
			}
		}
	}
	if store != nil && store.PathPickCodes != nil && strings.TrimSpace(remotePath) != "" {
		cleanRemote := "/" + strings.Trim(strings.TrimSpace(strings.ReplaceAll(remotePath, "\\", "/")), "/")
		_ = store.DB.Where("path IN ?", []string{cleanRemote, strings.TrimPrefix(cleanRemote, "/")}).Delete(&database.PathPickCode{}).Error
	}
	return removedPaths
}
