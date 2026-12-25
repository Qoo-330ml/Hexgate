package strm

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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

// LifeEventPersistence persists 115 life-event cursors and idempotent event_id deduplication across restarts.
type LifeEventPersistence interface {
	FilterUnprocessedEvents(accountKey string, eventIDs []string) (map[string]bool, error)
	MarkEventsProcessed(accountKey string, changes []vfs.Change) error
	SaveCursorState(accountKey string, bindingGeneration int64, cursor string, processedDelta int64) error
}

// PersistedBaseline represents a durable per-task incremental baseline snapshot stored in SQLite.
type PersistedBaseline struct {
	TaskKey           string
	DriverName        string
	RootPath          string
	OutputDir         string
	BindingGeneration int64
	Cursor            string
	RootCID           string
	LastFullSyncAt    time.Time
	DirMap            map[string]string
	FileMap           map[string]string
}

// BaselineSnapshotPersistence is an optional extension of LifeEventPersistence that persists
// per-task dirMap/fileMap/rootCID baselines across server restarts so tasks do not fall back to full scans.
type BaselineSnapshotPersistence interface {
	LoadAllBaselines() ([]PersistedBaseline, error)
	SaveBaseline(b PersistedBaseline) error
	UpdateBaselineCursor(taskKey string, bindingGeneration int64, cursor string) error
	DeleteBaseline(taskKey string) error
	DeleteBaselinesByDriver(driverName string) error
}

// SubtreePrefilterResult describes whether an already-fetched batch of account life events
// affects a specific STRM task's subtree.
type SubtreePrefilterResult int

const (
	PrefilterNoBaseline SubtreePrefilterResult = iota
	PrefilterNoMatch
	PrefilterMatched
)

type incrementalTaskState struct {
	driverName        string
	rootPath          string
	outputDir         string
	bindingGeneration int64
	cursor            string
	lastFullSyncAt    time.Time
	rootCID           string
	cleanRoot         string
	dirMap            map[string]string // dirID -> cleanRemotePath
	fileMap           map[string]string // fileID -> cleanRemotePath
}

// IncrementalTracker maintains per-task 115 /behavior/detail cursors and subtree snapshots
// so scheduled STRM runs poll 1 request when unchanged and apply incremental deltas on small changes.
type IncrementalTracker struct {
	mu                  sync.Mutex
	states              map[string]*incrementalTaskState
	fallbackInterval    time.Duration
	nowFunc             func() time.Time
	persistence         LifeEventPersistence
	baselinePersistence BaselineSnapshotPersistence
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

// SetPersistence attaches a durable cursor & event_id deduplication store.
// If p also implements BaselineSnapshotPersistence, persisted task baselines are automatically hydrated.
func (t *IncrementalTracker) SetPersistence(p LifeEventPersistence) {
	if t == nil {
		return
	}
	var bp BaselineSnapshotPersistence
	if p != nil {
		bp, _ = p.(BaselineSnapshotPersistence)
	}
	t.mu.Lock()
	t.persistence = p
	t.baselinePersistence = bp
	t.mu.Unlock()
	if bp != nil {
		_ = t.HydrateBaselines()
	}
}

// SetBaselinePersistence explicitly attaches a baseline snapshot persistence backend and hydrates stored baselines.
func (t *IncrementalTracker) SetBaselinePersistence(bp BaselineSnapshotPersistence) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.baselinePersistence = bp
	t.mu.Unlock()
	if bp != nil {
		_ = t.HydrateBaselines()
	}
}

// HydrateBaselines restores persisted incremental baselines into memory after startup.
func (t *IncrementalTracker) HydrateBaselines() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	bp := t.baselinePersistence
	t.mu.Unlock()
	if bp == nil {
		return 0
	}
	items, err := bp.LoadAllBaselines()
	if err != nil || len(items) == 0 {
		return 0
	}
	loaded := 0
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, item := range items {
		key := strings.TrimSpace(item.TaskKey)
		if key == "" {
			key = incrementalTaskKey(item.DriverName, item.RootPath, item.OutputDir)
		}
		if strings.TrimSpace(item.Cursor) == "" || strings.TrimSpace(item.RootCID) == "" {
			continue
		}
		if _, exists := t.states[key]; exists {
			continue
		}
		dirCopy := make(map[string]string, len(item.DirMap))
		for k, v := range item.DirMap {
			dirCopy[k] = v
		}
		fileCopy := make(map[string]string, len(item.FileMap))
		for k, v := range item.FileMap {
			fileCopy[k] = v
		}
		t.states[key] = &incrementalTaskState{
			driverName:        strings.TrimSpace(item.DriverName),
			rootPath:          strings.TrimSpace(item.RootPath),
			outputDir:         filepath.Clean(strings.TrimSpace(item.OutputDir)),
			bindingGeneration: item.BindingGeneration,
			cursor:            strings.TrimSpace(item.Cursor),
			lastFullSyncAt:    item.LastFullSyncAt,
			rootCID:           strings.TrimSpace(item.RootCID),
			cleanRoot:         cleanRemotePath(item.RootPath),
			dirMap:            dirCopy,
			fileMap:           fileCopy,
		}
		loaded++
	}
	return loaded
}

func cloneStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func touchesSubtreeLocked(state *incrementalTaskState, changes []vfs.Change) bool {
	if state == nil || state.rootCID == "" || len(changes) == 0 {
		return false
	}
	for _, ch := range changes {
		if ch.IsDir {
			if _, ok := state.dirMap[ch.ParentID]; ok {
				return true
			}
			if _, ok := state.dirMap[ch.RemoteID]; ok {
				return true
			}
			continue
		}
		if _, ok := state.fileMap[ch.RemoteID]; ok {
			return true
		}
		if _, ok := state.dirMap[ch.ParentID]; ok {
			return true
		}
	}
	return false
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
	t.RecordFullSyncBaselineWithGeneration(driverName, rootPath, outputDir, cursor, 0, stats)
}

// RecordFullSyncBaselineWithGeneration stores the directory/file snapshot, pre-scan cursor, and binding generation.
func (t *IncrementalTracker) RecordFullSyncBaselineWithGeneration(driverName, rootPath, outputDir, cursor string, bindingGeneration int64, stats *GenerateStats) {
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
	cleanCursor := strings.TrimSpace(cursor)
	cleanDriver := strings.TrimSpace(driverName)
	cleanOut := filepath.Clean(strings.TrimSpace(outputDir))
	cleanRoot := cleanRemotePath(rootPath)
	syncAt := t.now()
	t.mu.Lock()
	t.states[key] = &incrementalTaskState{
		driverName:        cleanDriver,
		rootPath:          cleanRoot,
		outputDir:         cleanOut,
		bindingGeneration: bindingGeneration,
		cursor:            cleanCursor,
		lastFullSyncAt:    syncAt,
		rootCID:           stats.RootCID,
		cleanRoot:         cleanRoot,
		dirMap:            dirCopy,
		fileMap:           fileCopy,
	}
	persistence := t.persistence
	bp := t.baselinePersistence
	t.mu.Unlock()
	if persistence != nil && cleanDriver != "" {
		_ = persistence.SaveCursorState(cleanDriver, bindingGeneration, cleanCursor, 0)
	}
	if bp != nil && cleanDriver != "" {
		_ = bp.SaveBaseline(PersistedBaseline{
			TaskKey:           key,
			DriverName:        cleanDriver,
			RootPath:          cleanRoot,
			OutputDir:         cleanOut,
			BindingGeneration: bindingGeneration,
			Cursor:            cleanCursor,
			RootCID:           stats.RootCID,
			LastFullSyncAt:    syncAt,
			// dirCopy / fileCopy 发布后视为不可变快照（所有后续变更均采用写时复制），无需二次全量克隆。
			DirMap:  dirCopy,
			FileMap: fileCopy,
		})
	}
}

// InvalidateTask clears cached incremental state for a task (forcing the next scheduled run to do a full scan).
func (t *IncrementalTracker) InvalidateTask(driverName, rootPath, outputDir string) {
	if t == nil {
		return
	}
	key := incrementalTaskKey(driverName, rootPath, outputDir)
	t.mu.Lock()
	delete(t.states, key)
	bp := t.baselinePersistence
	t.mu.Unlock()
	if bp != nil {
		_ = bp.DeleteBaseline(key)
	}
}

// InvalidateDriver clears cached incremental states associated with the given driver name (e.g. after 115 rebind).
func (t *IncrementalTracker) InvalidateDriver(driverName string) int {
	if t == nil {
		return 0
	}
	target := strings.TrimSpace(driverName)
	t.mu.Lock()
	removed := 0
	for k, st := range t.states {
		if target == "" || (st != nil && strings.EqualFold(st.driverName, target)) {
			delete(t.states, k)
			removed++
		}
	}
	bp := t.baselinePersistence
	t.mu.Unlock()
	if bp != nil {
		_ = bp.DeleteBaselinesByDriver(target)
	}
	return removed
}

// EvaluateChangesForTask checks in memory whether a pre-fetched batch of account life events
// touches a specific STRM task's subtree. When the task has a valid baseline and none of the
// events touch its subtree, its cursor is advanced in-place without queuing a STRM run.
func (t *IncrementalTracker) EvaluateChangesForTask(
	driverName string,
	rootPath string,
	outputDir string,
	bindingGeneration int64,
	nextCursor string,
	truncated bool,
	changes []vfs.Change,
) SubtreePrefilterResult {
	if t == nil {
		return PrefilterNoBaseline
	}
	key := incrementalTaskKey(driverName, rootPath, outputDir)
	cleanCursor := strings.TrimSpace(nextCursor)

	t.mu.Lock()
	state := t.states[key]
	bp := t.baselinePersistence
	if state == nil || state.cursor == "" || state.rootCID == "" || t.now().Sub(state.lastFullSyncAt) >= t.fallbackInterval {
		t.mu.Unlock()
		return PrefilterNoBaseline
	}
	if bindingGeneration > 0 && state.bindingGeneration > 0 && state.bindingGeneration != bindingGeneration {
		delete(t.states, key)
		t.mu.Unlock()
		if bp != nil {
			_ = bp.DeleteBaseline(key)
		}
		return PrefilterNoBaseline
	}
	if truncated {
		t.mu.Unlock()
		return PrefilterNoBaseline
	}
	if touchesSubtreeLocked(state, changes) {
		t.mu.Unlock()
		return PrefilterMatched
	}
	effectiveGen := bindingGeneration
	if effectiveGen <= 0 {
		effectiveGen = state.bindingGeneration
	}
	if cleanCursor != "" {
		nextVal := pickMonotonicCursor(state.cursor, cleanCursor)
		state.cursor = nextVal
		cleanCursor = nextVal
		if effectiveGen > 0 {
			state.bindingGeneration = effectiveGen
		}
	}
	t.mu.Unlock()

	if bp != nil && cleanCursor != "" {
		_ = bp.UpdateBaselineCursor(key, effectiveGen, cleanCursor)
	}
	return PrefilterNoMatch
}

// HasBaseline reports whether a valid baseline exists for the task under the given generation.
func (t *IncrementalTracker) HasBaseline(driverName, rootPath, outputDir string, bindingGeneration int64) bool {
	if t == nil {
		return false
	}
	key := incrementalTaskKey(driverName, rootPath, outputDir)
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.states[key]
	if st == nil || st.cursor == "" || st.rootCID == "" {
		return false
	}
	if bindingGeneration > 0 && st.bindingGeneration > 0 && st.bindingGeneration != bindingGeneration {
		return false
	}
	return t.now().Sub(st.lastFullSyncAt) < t.fallbackInterval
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
	return t.TryIncrementalSyncWithGeneration(ctx, drv, driverName, rootPath, outputDir, allowDeleteOrphans, 0, task, cfg, log)
}

// TryIncrementalSyncWithGeneration enforces binding_generation fencing and persists cursor/event_id deduplication.
func (t *IncrementalTracker) TryIncrementalSyncWithGeneration(
	ctx context.Context,
	drv StrmDriver,
	driverName string,
	rootPath string,
	outputDir string,
	allowDeleteOrphans bool,
	bindingGeneration int64,
	task TaskConfig,
	cfg GenConfig,
	log LogFunc,
) (*GenerateStats, bool, error) {
	return t.TryIncrementalSyncWithPage(ctx, drv, driverName, rootPath, outputDir, allowDeleteOrphans, bindingGeneration, nil, task, cfg, log)
}

// TryIncrementalSyncWithPage performs incremental STRM synchronization using an optional pre-fetched
// change page (avoiding a duplicate ListChanges RPC when invoked from the account life-event poller).
func (t *IncrementalTracker) TryIncrementalSyncWithPage(
	ctx context.Context,
	drv StrmDriver,
	driverName string,
	rootPath string,
	outputDir string,
	allowDeleteOrphans bool,
	bindingGeneration int64,
	prefetchedPage *vfs.ChangePage,
	task TaskConfig,
	cfg GenConfig,
	log LogFunc,
) (*GenerateStats, bool, error) {
	if t == nil {
		return nil, false, nil
	}
	if log == nil {
		log = func(string, ...interface{}) {}
	}
	isCustomStorage := strings.TrimSpace(task.StorageType) != "" && !strings.EqualFold(strings.TrimSpace(task.StorageType), "115")
	if isCustomStorage {
		return nil, false, nil
	}
	poller, ok := drv.(ChangePoller)
	if !ok && prefetchedPage == nil {
		return nil, false, nil
	}

	key := incrementalTaskKey(driverName, rootPath, outputDir)
	t.mu.Lock()
	state := t.states[key]
	bp := t.baselinePersistence
	if state == nil || state.cursor == "" || state.rootCID == "" || t.now().Sub(state.lastFullSyncAt) >= t.fallbackInterval {
		t.mu.Unlock()
		return nil, false, nil
	}
	if bindingGeneration > 0 && state.bindingGeneration > 0 && state.bindingGeneration != bindingGeneration {
		delete(t.states, key)
		t.mu.Unlock()
		if bp != nil {
			_ = bp.DeleteBaseline(key)
		}
		if log != nil {
			log("检测到 115 绑定代际号变化（旧=%d, 新=%d），已作废旧增量基线并回退全量同步", state.bindingGeneration, bindingGeneration)
		}
		return nil, false, nil
	}
	// 仅读取轻量标量字段后立即释放锁，避免在零变更或无关事件轮询时克隆上万条 dirMap/fileMap。
	cursor := state.cursor
	cleanRoot := state.cleanRoot
	effectiveGen := bindingGeneration
	if effectiveGen <= 0 {
		effectiveGen = state.bindingGeneration
	}
	persistence := t.persistence
	t.mu.Unlock()

	startTime := time.Now()
	var (
		page *vfs.ChangePage
		err  error
	)
	reusedPrefetched := false
	if prefetchedPage != nil {
		if prefetchedPage.Truncated {
			if log != nil {
				log("增量事件游标已截断，回退全量同步")
			}
			return nil, false, nil
		}
		page = prefetchedPage
		reusedPrefetched = true
	} else {
		page, err = poller.ListChanges(vfs.WithBackgroundPriority(ctx), cursor)
		if err != nil {
			if vfs.ShouldAbortFallback(err) {
				if log != nil {
					log("增量事件拉取受限/中止，跳过全量回退以免放大请求: %v", err)
				}
				return nil, true, err
			}
			if log != nil {
				log("增量事件拉取失败，回退全量同步: %v", err)
			}
			return nil, false, nil
		}
		if page == nil || page.Truncated {
			if page != nil && page.Truncated && log != nil {
				log("增量事件游标已截断，回退全量同步")
			}
			return nil, false, nil
		}
	}

	// Idempotent event_id deduplication when persistence is attached.
	// Only events actually matched within this task's subtree are marked processed
	// so sibling STRM tasks on the same account never lose their own subtree events.
	activeChanges := page.Changes
	if persistence != nil && strings.TrimSpace(driverName) != "" && len(page.Changes) > 0 {
		eventIDs := make([]string, 0, len(page.Changes))
		for _, ch := range page.Changes {
			if ch.EventID > 0 {
				eventIDs = append(eventIDs, strconv.FormatInt(ch.EventID, 10))
			}
		}
		if len(eventIDs) > 0 {
			if unseen, uErr := persistence.FilterUnprocessedEvents(strings.TrimSpace(driverName), eventIDs); uErr == nil {
				filtered := make([]vfs.Change, 0, len(page.Changes))
				for _, ch := range page.Changes {
					if ch.EventID <= 0 || unseen[strconv.FormatInt(ch.EventID, 10)] {
						filtered = append(filtered, ch)
					}
				}
				activeChanges = filtered
			}
		}
	}

	advanceCursorOnly := func() (*GenerateStats, bool, error) {
		nextCursor := strings.TrimSpace(page.Cursor)
		if nextCursor == "" {
			nextCursor = cursor
		}
		t.mu.Lock()
		if cur, ok := t.states[key]; ok && cur != nil {
			nextCursor = pickMonotonicCursor(cur.cursor, nextCursor)
			cur.cursor = nextCursor
			if effectiveGen > 0 {
				cur.bindingGeneration = effectiveGen
			}
		}
		t.mu.Unlock()
		if persistence != nil && strings.TrimSpace(driverName) != "" {
			_ = persistence.SaveCursorState(strings.TrimSpace(driverName), effectiveGen, nextCursor, 0)
		}
		if bp != nil && nextCursor != "" {
			_ = bp.UpdateBaselineCursor(key, effectiveGen, nextCursor)
		}
		if log != nil {
			if reusedPrefetched {
				log("增量事件检查完成：无目标目录变更（复用已拉取事件，0 额外请求）")
			} else {
				log("增量事件检查完成：无目标目录变更（仅 1 次请求，跳过全量扫描）")
			}
		}
		return &GenerateStats{
			Incremental: true,
			Duration:    time.Since(startTime).Round(time.Millisecond),
		}, true, nil
	}

	// Fast path 1: 本次轮询完全无待处理事件，零 map 克隆直接推进游标。
	if len(activeChanges) == 0 {
		return advanceCursorOnly()
	}

	// Fast path 2: 先在锁内 O(len(activeChanges)) 检查是否有任意事件落在本任务子树中；
	// 仅在真正命中本任务子树时才克隆 dirMap/fileMap，避免同账号多任务间互相触发全量 map 拷贝。
	t.mu.Lock()
	curState := t.states[key]
	if curState == nil || curState.rootCID == "" {
		t.mu.Unlock()
		return nil, false, nil
	}
	if !touchesSubtreeLocked(curState, activeChanges) {
		t.mu.Unlock()
		return advanceCursorOnly()
	}
	nextDirs := make(map[string]string, len(curState.dirMap))
	for k, v := range curState.dirMap {
		nextDirs[k] = v
	}
	nextFiles := make(map[string]string, len(curState.fileMap))
	for k, v := range curState.fileMap {
		nextFiles[k] = v
	}
	t.mu.Unlock()

	addedMediaByPath := make(map[string]MediaEntry)
	addedMetaByPath := make(map[string]MediaEntry)
	observedAddedByPath := make(map[string]ObservedFile)
	removedMediaPaths := make(map[string]struct{})
	removedSHA1s := make(map[string]struct{})
	consumedChanges := make([]vfs.Change, 0, len(activeChanges))

	for _, ch := range activeChanges {
		if ch.IsDir {
			parentPath, parentInScope := nextDirs[ch.ParentID]
			_, selfInScope := nextDirs[ch.RemoteID]
			switch ch.Kind {
			case vfs.ChangeDirCreated:
				if parentInScope && ch.RemoteID != "" && strings.TrimSpace(ch.Name) != "" {
					nextDirs[ch.RemoteID] = joinRemotePath(parentPath, ch.Name)
					consumedChanges = append(consumedChanges, ch)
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
		if hadOld || parentInScope {
			consumedChanges = append(consumedChanges, ch)
		}

		switch ch.Kind {
		case vfs.ChangeRemoved:
			if hadOld {
				delete(nextFiles, ch.RemoteID)
				if IsMediaFile(filepath.Base(oldPath), cfg.MediaExtMap) {
					removedMediaPaths[oldPath] = struct{}{}
					delete(addedMediaByPath, oldPath)
					delete(observedAddedByPath, oldPath)
					if sha := strings.TrimSpace(ch.Sha1); sha != "" {
						removedSHA1s[sha] = struct{}{}
					}
				}
			} else if parentInScope {
				if strings.TrimSpace(ch.Name) != "" && !IsMediaFile(ch.Name, cfg.MediaExtMap) {
					// 仅索引视频时，未索引的非媒体文件（如 .nfo/.jpg/.srt/.tmp）删除无需回退全量同步。
					break
				}
				if log != nil {
					log("检测到未索引媒体文件删除 (%s)，回退全量同步", ch.Name)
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
						delete(observedAddedByPath, oldPath)
						if !parentInScope {
							if sha := strings.TrimSpace(ch.Sha1); sha != "" {
								removedSHA1s[sha] = struct{}{}
							}
						}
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
					observedAddedByPath[newPath] = ObservedFile{
						RemoteID: strings.TrimSpace(ch.RemoteID),
						Path:     newPath,
						Name:     strings.TrimSpace(ch.Name),
						PickCode: strings.TrimSpace(ch.PickCode),
						Sha1:     strings.TrimSpace(ch.Sha1),
					}
					delete(removedMediaPaths, newPath)
					if sha := strings.TrimSpace(ch.Sha1); sha != "" {
						delete(removedSHA1s, sha)
					}
				} else if task.DownloadMetadata && IsMediaFile(ch.Name, cfg.MetadataExtMap) {
					addedMetaByPath[newPath] = MediaEntry{
						Path:     newPath,
						PickCode: strings.TrimSpace(ch.PickCode),
					}
				} else if ch.Kind == vfs.ChangeRenamed {
					if sha := strings.TrimSpace(ch.Sha1); sha != "" {
						removedSHA1s[sha] = struct{}{}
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
		var snapToSave *PersistedBaseline
		t.mu.Lock()
		if cur, ok := t.states[key]; ok && cur != nil {
			nextCursor = pickMonotonicCursor(cur.cursor, nextCursor)
			cur.cursor = nextCursor
			cur.dirMap = nextDirs
			cur.fileMap = nextFiles
			if effectiveGen > 0 {
				cur.bindingGeneration = effectiveGen
			}
			if bp != nil && cur.driverName != "" {
				snapToSave = &PersistedBaseline{
					TaskKey:           key,
					DriverName:        cur.driverName,
					RootPath:          cur.rootPath,
					OutputDir:         cur.outputDir,
					BindingGeneration: cur.bindingGeneration,
					Cursor:            cur.cursor,
					RootCID:           cur.rootCID,
					LastFullSyncAt:    cur.lastFullSyncAt,
					// nextDirs / nextFiles 发布后即作为不可变快照持有，直接交由 SaveBaseline 序列化，消除锁内二次全量克隆。
					DirMap:  nextDirs,
					FileMap: nextFiles,
				}
			}
		}
		t.mu.Unlock()
		if persistence != nil && strings.TrimSpace(driverName) != "" {
			if len(consumedChanges) > 0 {
				_ = persistence.MarkEventsProcessed(strings.TrimSpace(driverName), consumedChanges)
			}
			_ = persistence.SaveCursorState(strings.TrimSpace(driverName), effectiveGen, nextCursor, int64(len(consumedChanges)))
		}
		if snapToSave != nil {
			_ = bp.SaveBaseline(*snapToSave)
		}
	}

	// Fast path: 0 relevant changes in this STRM task's subtree.
	if len(addedMediaByPath) == 0 && len(addedMetaByPath) == 0 && len(removedMediaPaths) == 0 {
		commitState()
		if log != nil {
			if reusedPrefetched {
				log("增量事件检查完成：无目标目录变更（复用已拉取事件，0 额外请求）")
			} else {
				log("增量事件检查完成：无目标目录变更（仅 1 次请求，跳过全量扫描）")
			}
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
			for _, obs := range genStats.ObservedAdded {
				normP := cleanRemotePath(obs.Path)
				if cur, exists := observedAddedByPath[normP]; exists {
					if cur.RemoteID == "" {
						cur.RemoteID = obs.RemoteID
					}
					if cur.PickCode == "" {
						cur.PickCode = obs.PickCode
					}
					if cur.Size <= 0 {
						cur.Size = obs.Size
					}
					if cur.Sha1 == "" {
						cur.Sha1 = obs.Sha1
					}
					observedAddedByPath[normP] = cur
				}
			}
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

	// Targeted incremental removal deletes only exact paths removed in the cloud subtree,
	// so it is safe even when multiple STRM tasks share a common outputDir.
	if len(removedMediaPaths) > 0 {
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

	if len(observedAddedByPath) > 0 {
		stats.ObservedAdded = make([]ObservedFile, 0, len(observedAddedByPath))
		for _, obs := range observedAddedByPath {
			stats.ObservedAdded = append(stats.ObservedAdded, obs)
		}
	}
	if len(removedMediaPaths) > 0 {
		stats.ObservedRemoved = make([]string, 0, len(removedMediaPaths))
		for remPath := range removedMediaPaths {
			stats.ObservedRemoved = append(stats.ObservedRemoved, remPath)
		}
	}
	if len(removedSHA1s) > 0 {
		stats.ObservedRemovedSHA = make([]string, 0, len(removedSHA1s))
		for sha := range removedSHA1s {
			stats.ObservedRemovedSHA = append(stats.ObservedRemovedSHA, sha)
		}
	}

	commitState()
	stats.Duration = time.Since(startTime).Round(time.Millisecond)
	return stats, true, nil
}

// RecordAddedEntries keeps the in-memory incremental baseline aware of newly organized
// entries written via GenerateForEntries so subsequent life-event deletions/moves resolve cleanly.
func (t *IncrementalTracker) RecordAddedEntries(driverName, rootPath, outputDir string, drv StrmDriver, entries []MediaEntry) {
	if t == nil || len(entries) == 0 {
		return
	}
	cleanRoot := cleanRemotePath(rootPath)
	key := incrementalTaskKey(driverName, rootPath, outputDir)
	t.mu.Lock()
	state := t.states[key]
	t.mu.Unlock()
	if state == nil {
		return
	}
	// Best-effort resolve remote file/dir IDs so incremental removal events can locate them.
	if drv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resolvedDirs := make(map[string]string)
	resolvedFiles := make(map[string]string)
	checkedParents := make(map[string]bool)
	for _, entry := range entries {
		p := cleanRemotePath(entry.Path)
		if mapped, ok := remapEntryPathToRoot(p, cleanRoot); ok {
			p = mapped
		} else {
			continue
		}
		parent := cleanRemotePath(filepath.Dir(p))
		if f, err := drv.GetFileByPath(ctx, p); err == nil && f != nil && f.ID != "" && !f.IsDir() {
			resolvedFiles[f.ID] = p
			if f.CID != "" && parent != "" && parent != "." {
				resolvedDirs[f.CID] = parent
				checkedParents[parent] = true
			}
		}
		if parent != "" && parent != "." && !checkedParents[parent] {
			checkedParents[parent] = true
			if d, err := drv.GetFileByPath(ctx, parent); err == nil && d != nil && d.ID != "" && d.IsDir() {
				resolvedDirs[d.ID] = parent
			}
		}
	}
	if len(resolvedDirs) == 0 && len(resolvedFiles) == 0 {
		return
	}
	var snapToSave *PersistedBaseline
	t.mu.Lock()
	bp := t.baselinePersistence
	if cur := t.states[key]; cur != nil {
		nextDirs := make(map[string]string, len(cur.dirMap)+len(resolvedDirs))
		for id, p := range cur.dirMap {
			nextDirs[id] = p
		}
		for id, p := range resolvedDirs {
			nextDirs[id] = p
		}
		nextFiles := make(map[string]string, len(cur.fileMap)+len(resolvedFiles))
		for id, p := range cur.fileMap {
			nextFiles[id] = p
		}
		for id, p := range resolvedFiles {
			nextFiles[id] = p
		}
		cur.dirMap = nextDirs
		cur.fileMap = nextFiles
		if bp != nil && cur.driverName != "" {
			snapToSave = &PersistedBaseline{
				TaskKey:           key,
				DriverName:        cur.driverName,
				RootPath:          cur.rootPath,
				OutputDir:         cur.outputDir,
				BindingGeneration: cur.bindingGeneration,
				Cursor:            cur.cursor,
				RootCID:           cur.rootCID,
				LastFullSyncAt:    cur.lastFullSyncAt,
				DirMap:            nextDirs,
				FileMap:           nextFiles,
			}
		}
	}
	t.mu.Unlock()
	if snapToSave != nil {
		_ = bp.SaveBaseline(*snapToSave)
	}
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

// pickMonotonicCursor keeps numeric cursors (e.g. 115 timestamps/event IDs) monotonic so
// interleaved prefilter cursor advances and queued prefetched syncs never regress cursor state.
func pickMonotonicCursor(current, incoming string) string {
	cur := strings.TrimSpace(current)
	inc := strings.TrimSpace(incoming)
	if inc == "" {
		return cur
	}
	if cur == "" {
		return inc
	}
	curNum, curErr := strconv.ParseInt(cur, 10, 64)
	incNum, incErr := strconv.ParseInt(inc, 10, 64)
	if curErr == nil && incErr == nil {
		if curNum > incNum {
			return cur
		}
		return inc
	}
	return inc
}
