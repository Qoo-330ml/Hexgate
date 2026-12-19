package upload

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type watchedUploadTask struct {
	index        int
	absLocalPath string
	includeExts  map[string]struct{}
	excludeExts  map[string]struct{}
	excludeDirs  uploadDirFilter
}

type pendingUploadBatch struct {
	lastEvent time.Time
	paths     map[string]struct{}
	fullScan  bool
}

const (
	recentFileStatTTL          = 2 * time.Second
	recentFileCacheMaxLen      = 2048
	watcherMaxIncrementalPaths = 5000
)

type Watcher struct {
	configPath string
	logger     *zap.SugaredLogger
	uploader   *Uploader

	mu      sync.Mutex
	fw      *fsnotify.Watcher
	running bool
	stopCh  chan struct{}

	watchedTasks    []watchedUploadTask
	tasksLoaded     bool
	recentFilePaths map[string]time.Time

	pending  map[int]*pendingUploadBatch
	debounce time.Duration
	coalesce time.Duration
	canRun   func() bool
}

func NewWatcher(configPath string, logger *zap.SugaredLogger, uploader *Uploader) *Watcher {
	return &Watcher{
		configPath:      configPath,
		logger:          logger,
		uploader:        uploader,
		recentFilePaths: make(map[string]time.Time),
		pending:         make(map[int]*pendingUploadBatch),
		debounce:        5 * time.Second,
		coalesce:        10 * time.Second,
	}
}

func (w *Watcher) SetCanRun(canRun func() bool) {
	w.mu.Lock()
	w.canRun = canRun
	w.mu.Unlock()
}

func (w *Watcher) Start() error {
	w.mu.Lock()

	if w.running {
		w.mu.Unlock()
		return nil
	}

	fw, err := fsnotify.NewWatcher()
	if err != nil {
		w.mu.Unlock()
		return err
	}
	w.fw = fw
	stopCh := make(chan struct{})
	w.stopCh = stopCh
	w.running = true

	go w.eventLoop(fw, stopCh)
	go w.dispatchLoop(stopCh)
	w.mu.Unlock()

	if err := w.addWatchPaths(); err != nil {
		w.logger.Warnf("添加监控路径时部分失败: %v", err)
	}

	w.logger.Infof("文件监控已启动")
	return nil
}

func (w *Watcher) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.running {
		return
	}

	close(w.stopCh)
	if w.fw != nil {
		w.fw.Close()
	}
	w.running = false
	w.logger.Infof("文件监控已停止")
}

func (w *Watcher) IsRunning() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running
}

func (w *Watcher) Reload() {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()

	if err := w.addWatchPaths(); err != nil {
		w.logger.Warnf("重新加载监控路径失败: %v", err)
	}
}

func (w *Watcher) addWatchPaths() error {
	cfg, err := gcfg.Load(w.configPath)
	if err != nil {
		return err
	}

	w.mu.Lock()
	w.refreshWatchedTasksLocked(cfg)
	w.recentFilePaths = make(map[string]time.Time)
	fw := w.fw
	running := w.running
	w.mu.Unlock()
	if !running || fw == nil {
		return nil
	}

	desiredPaths := make(map[string]bool)
	if !w.allowed() {
		w.logger.Infof("文件监控当前不可用或需要会员，暂停目录监听")
	} else {
		for _, task := range cfg.Upload.Tasks {
			if !task.Enabled || !task.Watch || task.LocalPath == "" {
				continue
			}
			localPath := task.LocalPath
			info, err := os.Stat(localPath)
			if err != nil {
				w.logger.Warnf("监控路径不存在，跳过: %s (%v)", localPath, err)
				continue
			}
			if !info.IsDir() {
				w.logger.Warnf("监控路径不是目录，跳过: %s", localPath)
				continue
			}
			absLocal, absErr := filepath.Abs(localPath)
			if absErr != nil {
				absLocal = localPath
			}
			dirFilter := newUploadDirFilter(task.ExcludeDirs)
			filepath.Walk(localPath, func(path string, info os.FileInfo, err error) error {
				if err != nil || info == nil || !info.IsDir() {
					return nil
				}
				if path != localPath {
					absDir, err := filepath.Abs(path)
					if err == nil && dirFilter.matchesAbs(absLocal, absDir, true) {
						return filepath.SkipDir
					}
				}
				desiredPaths[path] = true
				return nil
			})
		}
	}

	existingPaths := make(map[string]bool)
	for _, name := range fw.WatchList() {
		existingPaths[name] = true
	}

	for path := range existingPaths {
		if desiredPaths[path] {
			continue
		}
		if err := fw.Remove(path); err != nil {
			w.logger.Warnf("移除监控路径失败: %s (%v)", path, err)
		} else {
			w.logger.Infof("已移除监控目录: %s", path)
		}
	}

	for path := range desiredPaths {
		if existingPaths[path] {
			continue
		}
		if err := fw.Add(path); err != nil {
			w.logger.Warnf("添加监控路径失败: %s (%v)", path, err)
			continue
		}
		w.logger.Infof("已监控目录: %s", path)
	}

	w.mu.Lock()
	for idx := range w.pending {
		if !w.taskIndexStillWatchable(cfg, idx) {
			delete(w.pending, idx)
		}
	}
	w.mu.Unlock()

	return nil
}

func (w *Watcher) taskIndexStillWatchable(cfg *gcfg.Config, idx int) bool {
	if idx < 0 || idx >= len(cfg.Upload.Tasks) {
		return false
	}
	task := cfg.Upload.Tasks[idx]
	if !task.Enabled || !task.Watch || task.LocalPath == "" {
		return false
	}
	info, err := os.Stat(task.LocalPath)
	return err == nil && info.IsDir()
}

func isIgnoredUploadFile(path string) bool {
	base := filepath.Base(strings.TrimSpace(path))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return false
	}
	if base == uploadManifestFileName || base == uploadManifestFileName+".tmp" || (strings.HasPrefix(base, uploadManifestFileName+".") && strings.HasSuffix(base, ".tmp")) {
		return true
	}
	if base == ".DS_Store" || base == "Thumbs.db" || strings.HasPrefix(base, "._") {
		return true
	}
	lower := strings.ToLower(base)
	for _, suffix := range []string{
		".!qb",
		".part",
		".crdownload",
		".aria2",
		".downloading",
		".bc!",
		".utpart",
		".filepart",
	} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func (w *Watcher) findTaskIndex(localPath string) int {
	indices := w.findTaskIndices(localPath)
	if len(indices) == 0 {
		return -1
	}
	return indices[0]
}

func (w *Watcher) refreshWatchedTasksLocked(cfg *gcfg.Config) {
	if cfg == nil {
		w.watchedTasks = nil
		w.tasksLoaded = false
		return
	}
	tasks := make([]watchedUploadTask, 0, len(cfg.Upload.Tasks))
	for i, task := range cfg.Upload.Tasks {
		if !task.Enabled || !task.Watch || task.LocalPath == "" {
			continue
		}
		absLocal, err := filepath.Abs(task.LocalPath)
		if err != nil {
			continue
		}
		tasks = append(tasks, watchedUploadTask{
			index:        i,
			absLocalPath: absLocal,
			includeExts:  uploadExtSet(task.IncludeExts),
			excludeExts:  uploadExtSet(task.ExcludeExts),
			excludeDirs:  newUploadDirFilter(task.ExcludeDirs),
		})
	}
	w.watchedTasks = tasks
	w.tasksLoaded = true
}

func (w *Watcher) findTaskIndices(localPath string) []int {
	return w.findMatchingTaskIndices(localPath, false, false)
}

func (w *Watcher) findMatchingTaskIndices(localPath string, isDir bool, checkExtFilter bool) []int {
	w.mu.Lock()
	loaded := w.tasksLoaded
	tasks := w.watchedTasks
	w.mu.Unlock()

	if !loaded {
		cfg, err := gcfg.Load(w.configPath)
		if err != nil {
			return nil
		}
		w.mu.Lock()
		if !w.tasksLoaded {
			w.refreshWatchedTasksLocked(cfg)
		}
		tasks = w.watchedTasks
		w.mu.Unlock()
	}

	if len(tasks) == 0 {
		return nil
	}

	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return nil
	}
	var indices []int
	for _, task := range tasks {
		if absPath != task.absLocalPath && !isSubPath(task.absLocalPath, absPath) {
			continue
		}
		if task.excludeDirs.matchesAbs(task.absLocalPath, absPath, isDir) {
			continue
		}
		if checkExtFilter && !isDir && !matchesUploadExtFilter(absPath, task.includeExts, task.excludeExts) {
			continue
		}
		indices = append(indices, task.index)
	}

	return indices
}

func isSubPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return len(rel) > 0 && rel[0:1] != "." && rel[0:1] != "/"
}

func (w *Watcher) RemoveTaskIndex(deletedIdx int) {
	w.mu.Lock()
	defer w.mu.Unlock()

	delete(w.pending, deletedIdx)
	next := make(map[int]*pendingUploadBatch, len(w.pending))
	for idx, batch := range w.pending {
		if idx > deletedIdx {
			next[idx-1] = batch
		} else {
			next[idx] = batch
		}
	}
	w.pending = next

	if w.tasksLoaded {
		nextTasks := make([]watchedUploadTask, 0, len(w.watchedTasks))
		for _, task := range w.watchedTasks {
			if task.index == deletedIdx {
				continue
			}
			if task.index > deletedIdx {
				task.index--
			}
			nextTasks = append(nextTasks, task)
		}
		w.watchedTasks = nextTasks
	}
}

func (w *Watcher) eventLoop(fw *fsnotify.Watcher, stopCh <-chan struct{}) {
	for {
		select {
		case <-stopCh:
			return
		case event, ok := <-fw.Events:
			if !ok {
				return
			}
			w.handleEvent(event)
		case err, ok := <-fw.Errors:
			if !ok {
				return
			}
			w.logger.Warnf("文件监控错误: %v", err)
		}
	}
}

func (w *Watcher) handleEvent(event fsnotify.Event) {
	if event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove) {
		w.mu.Lock()
		if w.fw != nil {
			w.fw.Remove(event.Name)
		}
		delete(w.recentFilePaths, event.Name)
		w.mu.Unlock()
	}

	if isIgnoredUploadFile(event.Name) {
		return
	}

	if event.Has(fsnotify.Create) {
		info, err := os.Stat(event.Name)
		if err != nil {
			return
		}

		if info.IsDir() {
			taskIndices := w.findMatchingTaskIndices(event.Name, true, false)
			if len(taskIndices) == 0 {
				return
			}
			w.watchDirectoryTree(event.Name)
			w.queueTaskIndicesForPath(taskIndices, event.Name)
			w.logger.Infof("检测到新目录: %s", event.Name)
			return
		}

		taskIndices := w.findMatchingTaskIndices(event.Name, false, true)
		if len(taskIndices) == 0 {
			return
		}

		absPath, err := filepath.Abs(event.Name)
		if err != nil {
			absPath = event.Name
		}
		now := time.Now()
		w.mu.Lock()
		w.recordRecentFileLocked(event.Name, now)
		for _, taskIdx := range taskIndices {
			w.recordPendingPathLocked(taskIdx, absPath, now)
		}
		w.mu.Unlock()
		for _, taskIdx := range taskIndices {
			w.logger.Infof("检测到新文件: %s (任务 #%d)", event.Name, taskIdx)
		}
		return
	}

	if event.Has(fsnotify.Write) {
		taskIndices := w.findMatchingTaskIndices(event.Name, false, true)
		if len(taskIndices) == 0 {
			return
		}

		now := time.Now()
		w.mu.Lock()
		knownFile := w.isRecentFileLocked(event.Name, now)
		w.mu.Unlock()

		if !knownFile {
			info, err := os.Stat(event.Name)
			if err != nil || info.IsDir() {
				return
			}
		}

		absPath, err := filepath.Abs(event.Name)
		if err != nil {
			absPath = event.Name
		}
		w.mu.Lock()
		w.recordRecentFileLocked(event.Name, now)
		for _, taskIdx := range taskIndices {
			w.recordPendingPathLocked(taskIdx, absPath, now)
		}
		w.mu.Unlock()
	}
}

func (w *Watcher) recordPendingPathLocked(taskIdx int, absPath string, now time.Time) {
	batch := w.pending[taskIdx]
	if batch == nil {
		batch = &pendingUploadBatch{
			lastEvent: now,
			paths:     make(map[string]struct{}, 4),
		}
		w.pending[taskIdx] = batch
	} else {
		batch.lastEvent = now
	}
	if batch.fullScan {
		return
	}
	if absPath == "" {
		batch.fullScan = true
		batch.paths = nil
		return
	}
	if batch.paths == nil {
		batch.paths = make(map[string]struct{}, 4)
	}
	batch.paths[absPath] = struct{}{}
	if len(batch.paths) > watcherMaxIncrementalPaths {
		batch.fullScan = true
		batch.paths = nil
	}
}

func (w *Watcher) requeuePendingBatchLocked(taskIdx int, batch *pendingUploadBatch, now time.Time) {
	if batch == nil {
		return
	}
	existing := w.pending[taskIdx]
	if existing == nil {
		batch.lastEvent = now
		w.pending[taskIdx] = batch
		return
	}
	existing.lastEvent = now
	if existing.fullScan || batch.fullScan {
		existing.fullScan = true
		existing.paths = nil
		return
	}
	if existing.paths == nil {
		existing.paths = make(map[string]struct{}, len(batch.paths))
	}
	for p := range batch.paths {
		existing.paths[p] = struct{}{}
		if len(existing.paths) > watcherMaxIncrementalPaths {
			existing.fullScan = true
			existing.paths = nil
			return
		}
	}
}

func (w *Watcher) isRecentFileLocked(path string, now time.Time) bool {
	if len(w.recentFilePaths) == 0 {
		return false
	}
	ts, ok := w.recentFilePaths[path]
	return ok && now.Sub(ts) <= recentFileStatTTL
}

func (w *Watcher) recordRecentFileLocked(path string, now time.Time) {
	if w.recentFilePaths == nil {
		w.recentFilePaths = make(map[string]time.Time)
	}
	if len(w.recentFilePaths) >= recentFileCacheMaxLen {
		for k, ts := range w.recentFilePaths {
			if now.Sub(ts) > recentFileStatTTL {
				delete(w.recentFilePaths, k)
			}
		}
		if len(w.recentFilePaths) >= recentFileCacheMaxLen {
			w.recentFilePaths = make(map[string]time.Time)
		}
	}
	w.recentFilePaths[path] = now
}

func (w *Watcher) watchDirectoryTree(root string) {
	w.mu.Lock()
	fw := w.fw
	w.mu.Unlock()
	if fw == nil {
		return
	}

	existing := make(map[string]bool)
	for _, path := range fw.WatchList() {
		existing[path] = true
	}
	if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || !info.IsDir() {
			return nil
		}
		if len(w.findMatchingTaskIndices(path, true, false)) == 0 {
			return filepath.SkipDir
		}
		if existing[path] {
			return nil
		}
		if err := fw.Add(path); err != nil {
			w.logger.Warnf("添加新目录监听失败: %s (%v)", path, err)
			return nil
		}
		existing[path] = true
		return nil
	}); err != nil {
		w.logger.Warnf("扫描新目录监听树失败: %s (%v)", root, err)
	}
}

func (w *Watcher) queueTaskForPath(path string) {
	taskIndices := w.findMatchingTaskIndices(path, true, false)
	w.queueTaskIndicesForPath(taskIndices, path)
}

func (w *Watcher) queueTaskIndicesForPath(taskIndices []int, path string) {
	if len(taskIndices) == 0 {
		return
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	now := time.Now()
	w.mu.Lock()
	for _, taskIdx := range taskIndices {
		w.recordPendingPathLocked(taskIdx, absPath, now)
	}
	w.mu.Unlock()
}

func (w *Watcher) dispatchLoop(stopCh <-chan struct{}) {
	ticker := time.NewTicker(w.debounce)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			w.dispatchPending()
		}
	}
}

func (w *Watcher) dispatchPending() {
	if !w.allowed() {
		w.mu.Lock()
		hadPending := len(w.pending) > 0
		for idx := range w.pending {
			delete(w.pending, idx)
		}
		w.mu.Unlock()
		if hadPending {
			w.logger.Infof("文件监控当前不可用或需要会员，跳过自动触发")
		}
		return
	}

	type readyTask struct {
		idx   int
		batch *pendingUploadBatch
	}
	w.mu.Lock()
	now := time.Now()
	var toRun []readyTask
	for idx, batch := range w.pending {
		if batch == nil {
			delete(w.pending, idx)
			continue
		}
		if now.Sub(batch.lastEvent) >= w.coalesce {
			toRun = append(toRun, readyTask{idx: idx, batch: batch})
			delete(w.pending, idx)
		}
	}
	w.mu.Unlock()

	sort.Slice(toRun, func(i, j int) bool {
		return toRun[i].idx < toRun[j].idx
	})

	for _, item := range toRun {
		idx := item.idx
		batch := item.batch
		if w.uploader.IsRunning(idx) {
			if !batch.fullScan && len(batch.paths) > 0 {
				paths := make([]string, 0, len(batch.paths))
				for p := range batch.paths {
					paths = append(paths, p)
				}
				sort.Strings(paths)
				if err := w.uploader.RunTaskForPaths(idx, paths); err == nil {
					w.logger.Infof("上传任务 #%d 运行中，已动态并入 %d 个增量变更路径", idx, len(paths))
					continue
				}
			}
			w.logger.Infof("上传任务 #%d 正在运行中，延后本次文件监控触发", idx)
			w.mu.Lock()
			w.requeuePendingBatchLocked(idx, batch, time.Now())
			w.mu.Unlock()
			continue
		}

		if batch.fullScan || len(batch.paths) == 0 {
			w.logger.Infof("文件监控自动触发上传任务 #%d（全量扫描）", idx)
			if err := w.uploader.RunTask(idx); err != nil {
				w.logger.Warnf("自动触发上传任务 #%d 失败: %v", idx, err)
			}
			continue
		}

		paths := make([]string, 0, len(batch.paths))
		for p := range batch.paths {
			paths = append(paths, p)
		}
		sort.Strings(paths)

		w.logger.Infof("文件监控增量触发上传任务 #%d（%d 个变更路径）", idx, len(paths))
		if err := w.uploader.RunTaskForPaths(idx, paths); err != nil {
			w.logger.Warnf("增量触发上传任务 #%d 失败: %v", idx, err)
		}
	}
}

func (w *Watcher) allowed() bool {
	w.mu.Lock()
	canRun := w.canRun
	w.mu.Unlock()
	return canRun == nil || canRun()
}
