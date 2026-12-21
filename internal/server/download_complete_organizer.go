package server

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	downloadCompletePollCron     = "@every 1m"
	downloadCompleteRecentWindow = 15 * time.Minute
	downloadCompletePollTimeout  = 45 * time.Second
	downloadCompleteHexgateTag   = "Hexgate"
	downloadCompleteStateTTL     = 48 * time.Hour
)

type downloadTorrentWatchState struct {
	incomplete bool
	handled    bool
	lastSeen   time.Time
}

type downloadHintEntry struct {
	hint       subscription.MediaPipelineHint
	recordedAt time.Time
}

type downloadCompleteOrganizerMonitor struct {
	mu         sync.Mutex
	states     map[string]downloadTorrentWatchState // key: downloaderID:hash
	hintsByKey map[string]downloadHintEntry
}

var downloadCompleteOrganizer = &downloadCompleteOrganizerMonitor{
	states:     make(map[string]downloadTorrentWatchState),
	hintsByKey: make(map[string]downloadHintEntry),
}

type manualCloudOfflineEntry struct {
	StorageID    string
	TaskID       string
	RawURL       string
	SavePath     string
	PipelineHint subscription.MediaPipelineHint
	CreatedAt    time.Time
}

type manualCloudOfflineMonitor struct {
	mu      sync.Mutex
	entries map[string]manualCloudOfflineEntry
}

var manualOfflineTracker = &manualCloudOfflineMonitor{
	entries: make(map[string]manualCloudOfflineEntry),
}

func (m *manualCloudOfflineMonitor) Track(entry manualCloudOfflineEntry) {
	if m == nil {
		return
	}
	key := strings.TrimSpace(entry.StorageID) + "::" + strings.TrimSpace(firstNonEmpty(entry.TaskID, entry.RawURL))
	if key == "::" {
		return
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now()
	}
	m.mu.Lock()
	m.entries[key] = entry
	m.mu.Unlock()
}

func (m *manualCloudOfflineMonitor) snapshot() map[string]manualCloudOfflineEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]manualCloudOfflineEntry, len(m.entries))
	for k, v := range m.entries {
		out[k] = v
	}
	return out
}

func (m *manualCloudOfflineMonitor) remove(key string) {
	m.mu.Lock()
	delete(m.entries, key)
	m.mu.Unlock()
}

func (m *downloadCompleteOrganizerMonitor) RegisterHint(downloaderID, infoHash string, hint subscription.MediaPipelineHint) {
	if m == nil {
		return
	}
	hash := strings.ToLower(strings.TrimSpace(infoHash))
	dlID := strings.ToLower(strings.TrimSpace(downloaderID))
	if hash == "" || dlID == "" {
		return
	}
	key := dlID + ":" + hash
	now := time.Now()
	m.mu.Lock()
	if m.hintsByKey == nil {
		m.hintsByKey = make(map[string]downloadHintEntry)
	}
	m.hintsByKey[key] = downloadHintEntry{hint: hint, recordedAt: now}
	// Mark as incomplete so completion triggers immediately even if observed first time as completed.
	if st, ok := m.states[key]; !ok || !st.handled {
		m.states[key] = downloadTorrentWatchState{incomplete: true, handled: false, lastSeen: now}
	}
	m.mu.Unlock()
}

func (m *downloadCompleteOrganizerMonitor) popHint(key string) (subscription.MediaPipelineHint, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.hintsByKey[key]
	if ok {
		delete(m.hintsByKey, key)
	}
	return entry.hint, ok
}

// prune removes disappeared torrent watch states for a successfully polled downloader
// and expires stale hints/states beyond downloadCompleteStateTTL to prevent unbounded growth.
func (m *downloadCompleteOrganizerMonitor) prune(dlPrefix string, liveKeys map[string]struct{}, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := strings.ToLower(strings.TrimSpace(dlPrefix)) + ":"
	cutoff := now.Add(-downloadCompleteStateTTL)
	for k, st := range m.states {
		if strings.HasPrefix(k, prefix) {
			if _, alive := liveKeys[k]; !alive {
				// Keep very recently registered hint states briefly until the torrent appears in ListTasks.
				if h, hasHint := m.hintsByKey[k]; hasHint && now.Sub(h.recordedAt) < 10*time.Minute {
					continue
				}
				delete(m.states, k)
				continue
			}
		}
		if !st.lastSeen.IsZero() && st.lastSeen.Before(cutoff) {
			delete(m.states, k)
		}
	}
	for k, entry := range m.hintsByKey {
		// Never discard TMDB hints for torrents that are still actively downloading (>48h slow torrents).
		if _, alive := liveKeys[k]; alive {
			continue
		}
		if st, tracked := m.states[k]; tracked && !st.lastSeen.IsZero() && !st.lastSeen.Before(cutoff) {
			continue
		}
		if !entry.recordedAt.IsZero() && entry.recordedAt.Before(cutoff) {
			delete(m.hintsByKey, k)
		}
	}
}

func registerDownloadCompleteOrganizerScheduler() {
	if cronScheduler == nil {
		return
	}
	id, err := cronScheduler.AddFunc(downloadCompletePollCron, func() {
		pollDownloaderCompletionsForOrganize()
	})
	if err != nil {
		hexlog.New("error", "organizer", "organizer.cron_register_failed").
			Narrative("注册下载完成自动整理定时任务失败（计划：%s）", downloadCompletePollCron).
			Group("调度", hexlog.Mono("Cron", downloadCompletePollCron)).
			Error(err).
			Emit(store)
		return
	}
	logger.Infof("已注册下载完成自动整理定时任务，计划 %s（调度 #%d）", downloadCompletePollCron, id)
	rememberScheduledTask(id, "下载完成自动整理")
}

func pollDownloaderCompletionsForOrganize() {
	cfg, err := gcfg.Load(configPath)
	if err != nil || cfg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), downloadCompletePollTimeout)
	defer cancel()

	// 1. Poll manual cloud_offline submissions (from Source Search / Link Submit) and wire completed
	//    tasks into locked MediaPipelineJob -> Organizer -> STRM.
	pollManualCloudOfflineTasks(ctx, cfg)

	// 2. Poll active downloaders for newly completed Hexgate-tagged or hint-tracked torrents and
	//    trigger matching local organizer tasks with their preserved MediaHint.
	if orgService == nil {
		return
	}
	dlCat := &serverDownloaderCatalog{cfg: cfg}
	activeDownloaders := dlCat.ListActiveDownloaders()
	if len(activeDownloaders) == 0 {
		return
	}
	now := time.Now()
	type dlPollResult struct {
		dlID  string
		tasks []vfsplugin.DownloaderTask
		ok    bool
	}
	pollResults := make([]dlPollResult, len(activeDownloaders))
	const maxDLPollConcurrency = 6
	workers := len(activeDownloaders)
	if workers > maxDLPollConcurrency {
		workers = maxDLPollConcurrency
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, dl := range activeDownloaders {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, dlID string) {
			defer wg.Done()
			defer func() { <-sem }()
			listResp, lErr := dlCat.ListTasks(ctx, dlID, vfsplugin.DownloaderListRequest{
				Tags: []string{downloadCompleteHexgateTag},
			})
			if lErr != nil || listResp == nil {
				return
			}
			pollResults[idx] = dlPollResult{
				dlID:  dlID,
				tasks: listResp.Tasks,
				ok:    true,
			}
		}(i, dl.ID)
	}
	wg.Wait()

	for _, res := range pollResults {
		if !res.ok {
			continue
		}
		dlIDLower := strings.ToLower(strings.TrimSpace(res.dlID))
		liveKeys := make(map[string]struct{}, len(res.tasks))
		for _, t := range res.tasks {
			hash := strings.ToLower(strings.TrimSpace(t.InfoHash))
			if hash == "" {
				continue
			}
			key := dlIDLower + ":" + hash
			liveKeys[key] = struct{}{}
			isComplete := strings.EqualFold(t.State, "completed") || strings.EqualFold(t.State, "seeding") || t.Progress >= 0.999
			shouldTrigger, _ := downloadCompleteOrganizer.observe(key, isComplete, now)
			if !shouldTrigger {
				continue
			}
			taskIdx := matchLocalOrganizerTaskForSavePath(cfg, t.SavePath, t.ContentPath)
			if taskIdx < 0 {
				continue
			}
			var orgHint *organizer.MediaHint
			if h, ok := downloadCompleteOrganizer.popHint(key); ok && h.TMDBID > 0 && (h.MediaType == "movie" || h.MediaType == "tv") {
				orgHint = &organizer.MediaHint{
					TMDBID:       h.TMDBID,
					MediaType:    h.MediaType,
					SeasonNumber: h.SeasonNumber,
					Context: organizer.MediaContext{
						Version:        1,
						Mode:           organizer.MediaIdentityLocked,
						Origin:         organizer.MediaOriginManual,
						MediaType:      h.MediaType,
						TMDBID:         h.TMDBID,
						CanonicalTitle: h.CanonicalTitle,
						OriginalTitle:  h.OriginalTitle,
						Year:           h.Year,
						SeasonNumber:   h.SeasonNumber,
					},
				}
			}
			downloadCompleteOrganizer.markHandled(key)
			go func(idx int, hint *organizer.MediaHint, torrentName string) {
				result, rErr := runQueuedOrganizerTask(context.Background(), idx, hint)
				if rErr != nil {
					hexlog.New("error", "organizer", "organizer.download_complete_failed").
						Narrative("下载完成自动整理「%s」失败", firstNonEmpty(torrentName, fmt.Sprintf("任务 #%d", idx))).
						Error(rErr).
						Emit(store)
					return
				}
				if idx >= 0 && idx < len(cfg.Organizer.Tasks) {
					task := cfg.Organizer.Tasks[idx]
					if task.AutoGenerateStrm && !task.DryRun && (len(result.StrmEntries) > 0 || len(result.StrmPaths) > 0) {
						runOrganizerAutoStrm(idx, result)
					} else if task.TaskType == "local" && len(result.StrmPaths) > 0 {
						dirs := filterEmbyNotifyLocalDirs(cfg, result.StrmPaths)
						if len(dirs) > 0 {
							notifyEmbyStrmGeneratedBatch(cfg, dirs)
						}
					}
				}
			}(taskIdx, orgHint, t.Name)
		}
		downloadCompleteOrganizer.prune(dlIDLower, liveKeys, now)
	}
}

func pollManualCloudOfflineTasks(ctx context.Context, cfg *gcfg.Config) {
	entries := manualOfflineTracker.snapshot()
	if len(entries) == 0 {
		return
	}
	backend := &serverDeliveryBackend{cfg: cfg}
	timeout := 6 * time.Hour
	for key, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if time.Since(entry.CreatedAt) > timeout {
			manualOfflineTracker.remove(key)
			continue
		}
		st, err := backend.CheckCloudOffline(ctx, entry.StorageID, entry.TaskID, entry.RawURL)
		if err != nil {
			continue
		}
		switch st.State {
		case "completed":
			manualOfflineTracker.remove(key)
			if strings.TrimSpace(st.Message) != "" {
				if jobID, pErr := backend.CompleteCloudOfflinePipeline(ctx, subscription.CloudOfflineCompleteRequest{
					StorageID:    entry.StorageID,
					TaskID:       entry.TaskID,
					SavePath:     entry.SavePath,
					ItemName:     strings.TrimSpace(st.Message),
					PipelineHint: entry.PipelineHint,
				}); pErr != nil {
					hexlog.New("error", "organizer", "pipeline.manual_offline_failed").
						Narrative("手动云端离线「%s」完成后启动整理流水线失败", st.Message).
						Error(pErr).
						Emit(store)
				} else if jobID > 0 {
					hexlog.New("info", "organizer", "pipeline.manual_offline_started").
						Narrative("手动云端离线「%s」已完成，已进入锁定整理流水线 #%d", st.Message, jobID).
						Emit(store)
				}
			}
		case "failed":
			manualOfflineTracker.remove(key)
			hexlog.New("error", "organizer", "pipeline.manual_offline_failed").
				Narrative("手动云端离线任务失败：%s", firstNonEmpty(st.Message, entry.RawURL)).
				Emit(store)
		}
	}
}

func matchLocalOrganizerTaskForSavePath(cfg *gcfg.Config, savePath, contentPath string) int {
	if cfg == nil {
		return -1
	}
	candidates := []string{strings.TrimSpace(contentPath), strings.TrimSpace(savePath)}
	for i, task := range cfg.Organizer.Tasks {
		if !task.Enabled || task.TaskType != "local" || strings.TrimSpace(task.SourcePath) == "" {
			continue
		}
		src := filepath.Clean(task.SourcePath)
		for _, cand := range candidates {
			if cand == "" {
				continue
			}
			cleanCand := filepath.Clean(cand)
			if cleanCand == src || isFilesystemPathWithin(cleanCand, src) {
				return i
			}
		}
	}
	return -1
}

func (m *downloadCompleteOrganizerMonitor) observe(key string, complete bool, now time.Time) (shouldTrigger bool, handledBaseline bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state, seen := m.states[key]
	if state.handled {
		state.lastSeen = now
		m.states[key] = state
		return false, true
	}
	if !complete {
		m.states[key] = downloadTorrentWatchState{incomplete: true, handled: false, lastSeen: now}
		return false, false
	}
	// Completed torrent.
	if !seen {
		// First observation: only treat as "just finished" when completion is recent,
		// so historical completed torrents don't all fire after restart.
		m.states[key] = downloadTorrentWatchState{incomplete: false, handled: true, lastSeen: now}
		return false, true
	}
	state.lastSeen = now
	m.states[key] = state
	if state.incomplete {
		return true, false
	}
	// Seen before as complete but not handled (e.g. organizer was busy).
	return true, false
}

func (m *downloadCompleteOrganizerMonitor) markHandled(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.states[key]
	state.incomplete = false
	state.handled = true
	state.lastSeen = time.Now()
	m.states[key] = state
}

func downloadWatchKey(downloaderID uint, hash string) string {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" {
		return ""
	}
	return fmt.Sprintf("%d:%s", downloaderID, hash)
}

// filterEmbyNotifyLocalDirs 从本地整理输出文件路径中提取需要通知 Emby 刷新的目录，
// 并跳过落在已启用上传任务监控/暂存目录内的路径（这些文件将由上传任务入云并生成 STRM 后再通知 Emby）。
func filterEmbyNotifyLocalDirs(cfg *gcfg.Config, filePaths []string) []string {
	if len(filePaths) == 0 {
		return nil
	}
	stagingRoots := make([]string, 0)
	if cfg != nil {
		for _, ut := range cfg.Upload.Tasks {
			if !ut.Enabled {
				continue
			}
			root := filepath.Clean(strings.TrimSpace(ut.LocalPath))
			if root == "" || root == "." {
				continue
			}
			stagingRoots = append(stagingRoots, root)
		}
	}
	seen := make(map[string]struct{}, len(filePaths))
	dirs := make([]string, 0, len(filePaths))
	for _, p := range filePaths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		dir := filepath.Clean(filepath.Dir(trimmed))
		if dir == "" || dir == "." {
			continue
		}
		inStaging := false
		for _, root := range stagingRoots {
			if dir == root || isFilesystemPathWithin(dir, root) {
				inStaging = true
				break
			}
		}
		if inStaging {
			continue
		}
		if _, dup := seen[dir]; dup {
			continue
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	return dirs
}
