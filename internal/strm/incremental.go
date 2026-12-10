package strm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

const DefaultFullSyncFallbackInterval = 24 * time.Hour

// ChangePoller is an optional capability for backends that expose incremental event polling (e.g., 115 /behavior/detail).
type ChangePoller interface {
	ListChanges(ctx context.Context, cursor string) (*vfs.ChangePage, error)
}

type incrementalTaskState struct {
	cursor         string
	lastFullSyncAt time.Time
	rootCID        string
	cleanRoot      string
	dirMap         map[string]string // dirID -> cleanRemotePath
	fileMap        map[string]string // fileID -> cleanRemotePath
}

// IncrementalTracker maintains per-task 115 /behavior/detail cursors and subtree snapshots
// so scheduled STRM runs poll 1 request when unchanged and apply incremental deltas on small changes.
type IncrementalTracker struct {
	mu               sync.Mutex
	states           map[string]*incrementalTaskState
	fallbackInterval time.Duration
	nowFunc          func() time.Time
}

func NewIncrementalTracker(fallbackInterval time.Duration) *IncrementalTracker {
	if fallbackInterval <= 0 {
		fallbackInterval = DefaultFullSyncFallbackInterval
	}
	return &IncrementalTracker{
		states:           make(map[string]*incrementalTaskState),
		fallbackInterval: fallbackInterval,
		nowFunc:          time.Now,
	}
}

func (t *IncrementalTracker) now() time.Time {
	if t != nil && t.nowFunc != nil {
		return t.nowFunc()
	}
	return time.Now()
}

func incrementalTaskKey(driverName, rootPath, outputDir string) string {
	return strings.TrimSpace(driverName) + "\x00" + cleanRemotePath(rootPath) + "\x00" + filepath.Clean(strings.TrimSpace(outputDir))
}

// CaptureStartCursor fetches the latest behavior cursor BEFORE a full scan starts,
// ensuring mutations occurring while the full scan runs are replayed on the next incremental tick.
func CaptureStartCursor(ctx context.Context, drv StrmDriver) string {
	poller, ok := drv.(ChangePoller)
	if !ok {
		return ""
	}
	page, err := poller.ListChanges(vfs.WithBackgroundPriority(ctx), "")
	if err != nil || page == nil {
		return ""
	}
	return strings.TrimSpace(page.Cursor)
}

// RecordFullSyncBaseline stores the directory/file snapshot and pre-scan cursor after a successful full scan.
func (t *IncrementalTracker) RecordFullSyncBaseline(driverName, rootPath, outputDir, cursor string, stats *GenerateStats) {
	if t == nil || stats == nil || strings.TrimSpace(cursor) == "" || strings.TrimSpace(stats.RootCID) == "" {
		return
	}
	dirCopy := make(map[string]string, len(stats.DirMap))
	for k, v := range stats.DirMap {
		dirCopy[k] = v
	}
	fileCopy := make(map[string]string, len(stats.FileMap))
	for k, v := range stats.FileMap {
		fileCopy[k] = v
	}
	key := incrementalTaskKey(driverName, rootPath, outputDir)
	t.mu.Lock()
	t.states[key] = &incrementalTaskState{
		cursor:         strings.TrimSpace(cursor),
		lastFullSyncAt: t.now(),
		rootCID:        stats.RootCID,
		cleanRoot:      cleanRemotePath(rootPath),
		dirMap:         dirCopy,
		fileMap:        fileCopy,
	}
	t.mu.Unlock()
}

// InvalidateTask clears cached incremental state for a task (forcing the next scheduled run to do a full scan).
func (t *IncrementalTracker) InvalidateTask(driverName, rootPath, outputDir string) {
	if t == nil {
		return
	}
	key := incrementalTaskKey(driverName, rootPath, outputDir)
	t.mu.Lock()
	delete(t.states, key)
	t.mu.Unlock()
}

// TryIncrementalSync attempts to synchronize a scheduled STRM task via 115 /behavior/detail.
// It returns (stats, true, err) when handled incrementally (including the 0-change 1-request fast path),
// or (nil, false, nil) when the caller should fall back to a full GenerateForPath scan.
func (t *IncrementalTracker) TryIncrementalSync(
	ctx context.Context,
	drv StrmDriver,
	driverName string,
	rootPath string,
	outputDir string,
	allowDeleteOrphans bool,
	task TaskConfig,
	cfg GenConfig,
	log LogFunc,
) (*GenerateStats, bool, error) {
	if t == nil {
		return nil, false, nil
	}
	isCustomStorage := strings.TrimSpace(task.StorageType) != "" && !strings.EqualFold(strings.TrimSpace(task.StorageType), "115")
	if isCustomStorage {
		return nil, false, nil
	}
	poller, ok := drv.(ChangePoller)
	if !ok {
		return nil, false, nil
	}

	key := incrementalTaskKey(driverName, rootPath, outputDir)
	t.mu.Lock()
	state := t.states[key]
	if state == nil || state.cursor == "" || state.rootCID == "" || t.now().Sub(state.lastFullSyncAt) >= t.fallbackInterval {
		t.mu.Unlock()
		return nil, false, nil
	}
	// Snapshot state maps outside lock so polling and I/O never block other tasks.
	cursor := state.cursor
	cleanRoot := state.cleanRoot
	nextDirs := make(map[string]string, len(state.dirMap))
	for k, v := range state.dirMap {
		nextDirs[k] = v
	}
	nextFiles := make(map[string]string, len(state.fileMap))
	for k, v := range state.fileMap {
		nextFiles[k] = v
	}
	t.mu.Unlock()

	startTime := time.Now()
	page, err := poller.ListChanges(vfs.WithBackgroundPriority(ctx), cursor)
	if err != nil || page == nil || page.Truncated {
		if err != nil && log != nil {
			log("增量事件拉取失败，回退全量同步: %v", err)
		} else if page != nil && page.Truncated && log != nil {
			log("增量事件游标已截断，回退全量同步")
		}
		return nil, false, nil
	}

	addedMediaByPath := make(map[string]MediaEntry)
	addedMetaByPath := make(map[string]MediaEntry)
	removedMediaPaths := make(map[string]struct{})

	for _, ch := range page.Changes {
		if ch.IsDir {
			parentPath, parentInScope := nextDirs[ch.ParentID]
			_, selfInScope := nextDirs[ch.RemoteID]
			switch ch.Kind {
			case vfs.ChangeDirCreated:
				if parentInScope && ch.RemoteID != "" && strings.TrimSpace(ch.Name) != "" {
					nextDirs[ch.RemoteID] = joinRemotePath(parentPath, ch.Name)
				}
			case vfs.ChangeMoved, vfs.ChangeRenamed, vfs.ChangeRemoved:
				if selfInScope || parentInScope {
					if log != nil {
						log("检测到目录级变更（%s: %s），改用全量同步以确保 STRM 与孤儿清理一致", humanChangeKind(ch.Kind), ch.Name)
					}
					return nil, false, nil
				}
			}
			continue
		}

		oldPath, hadOld := nextFiles[ch.RemoteID]
		parentPath, parentInScope := nextDirs[ch.ParentID]

		switch ch.Kind {
		case vfs.ChangeRemoved:
			if hadOld {
				delete(nextFiles, ch.RemoteID)
				if IsMediaFile(filepath.Base(oldPath), cfg.MediaExtMap) {
					removedMediaPaths[oldPath] = struct{}{}
					delete(addedMediaByPath, oldPath)
				}
			} else if parentInScope {
				if log != nil {
					log("检测到未索引文件删除 (%s)，回退全量同步", ch.Name)
				}
				return nil, false, nil
			}
		case vfs.ChangeAdded, vfs.ChangeMoved, vfs.ChangeRenamed:
			if hadOld {
				newCandidate := ""
				if parentInScope {
					newCandidate = joinRemotePath(parentPath, ch.Name)
				}
				if newCandidate != oldPath {
					delete(nextFiles, ch.RemoteID)
					if IsMediaFile(filepath.Base(oldPath), cfg.MediaExtMap) {
						removedMediaPaths[oldPath] = struct{}{}
						delete(addedMediaByPath, oldPath)
					}
				}
			}
			if parentInScope && strings.TrimSpace(ch.Name) != "" {
				newPath := joinRemotePath(parentPath, ch.Name)
				if ch.RemoteID != "" {
					nextFiles[ch.RemoteID] = newPath
				}
				if IsMediaFile(ch.Name, cfg.MediaExtMap) {
					addedMediaByPath[newPath] = MediaEntry{
						Path:     newPath,
						PickCode: strings.TrimSpace(ch.PickCode),
					}
					delete(removedMediaPaths, newPath)
				} else if task.DownloadMetadata && IsMediaFile(ch.Name, cfg.MetadataExtMap) {
					addedMetaByPath[newPath] = MediaEntry{
						Path:     newPath,
						PickCode: strings.TrimSpace(ch.PickCode),
					}
				}
			}
		}
	}

	commitState := func() {
		nextCursor := strings.TrimSpace(page.Cursor)
		if nextCursor == "" {
			nextCursor = cursor
		}
		t.mu.Lock()
		if cur, ok := t.states[key]; ok && cur != nil {
			cur.cursor = nextCursor
			cur.dirMap = nextDirs
			cur.fileMap = nextFiles
		}
		t.mu.Unlock()
	}

	// Fast path: 0 relevant changes in this STRM task's subtree (total: 1 API call).
	if len(addedMediaByPath) == 0 && len(addedMetaByPath) == 0 && len(removedMediaPaths) == 0 {
		commitState()
		if log != nil {
			log("增量事件检查完成：无目标目录变更（仅 1 次请求，跳过全量扫描）")
		}
		return &GenerateStats{
			Incremental: true,
			Duration:    time.Since(startTime).Round(time.Millisecond),
		}, true, nil
	}

	stats := &GenerateStats{Incremental: true}

	if len(addedMediaByPath) > 0 {
		entries := make([]MediaEntry, 0, len(addedMediaByPath))
		for _, e := range addedMediaByPath {
			entries = append(entries, e)
		}
		genStats, genErr := GenerateForEntries(ctx, drv, cleanRoot, outputDir, entries, task, cfg, log)
		if genStats != nil {
			stats.MediaTotal = genStats.MediaTotal
			stats.Created = genStats.Created
			stats.Skipped = genStats.Skipped
			stats.Overwritten = genStats.Overwritten
			stats.Failed = genStats.Failed
			stats.Written = genStats.Written
		}
		if genErr != nil {
			return stats, true, genErr
		}
	}

	if task.DownloadMetadata && len(addedMetaByPath) > 0 {
		metaEntries := make([]MediaEntry, 0, len(addedMetaByPath))
		for _, e := range addedMetaByPath {
			metaEntries = append(metaEntries, e)
		}
		stats.MetadataTotal = len(metaEntries)
		dl, sk, ov, fl := DownloadMetadataFiles(ctx, drv, task.StripPrefix, metaEntries, outputDir, cleanRoot, log)
		stats.MetadataDownloaded = dl
		stats.MetadataSkipped = sk
		stats.MetadataOverwritten = ov
		stats.MetadataFailed = fl
	}

	if allowDeleteOrphans && len(removedMediaPaths) > 0 {
		for remPath := range removedMediaPaths {
			relPath := RelativeOutputPath(remPath, cleanRoot, task.StripPrefix)
			if relPath == "" || filepath.Ext(relPath) == "" {
				continue
			}
			_, strmFullPath, err := resolveStrmOutputPath(relPath, outputDir)
			if err != nil {
				continue
			}
			if err := os.Remove(strmFullPath); err == nil {
				stats.RemovedStrm++
				if log != nil {
					log("增量清理已删除源对应的 STRM: %s", relPath)
				}
			}
		}
	}

	commitState()
	stats.Duration = time.Since(startTime).Round(time.Millisecond)
	return stats, true, nil
}

func humanChangeKind(kind vfs.ChangeKind) string {
	switch kind {
	case vfs.ChangeAdded:
		return "新增"
	case vfs.ChangeRemoved:
		return "删除"
	case vfs.ChangeMoved:
		return "移动"
	case vfs.ChangeRenamed:
		return "重命名"
	case vfs.ChangeDirCreated:
		return "新建目录"
	default:
		return string(kind)
	}
}
