package server

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

const (
	downloadCompletePollCron     = "@every 1m"
	downloadCompleteRecentWindow = 15 * time.Minute
	downloadCompletePollTimeout  = 45 * time.Second
	downloadCompleteHexgateTag   = "Hexgate"
)

type downloadTorrentWatchState struct {
	incomplete bool
	handled    bool
}

type downloadCompleteOrganizerMonitor struct {
	mu     sync.Mutex
	states map[string]downloadTorrentWatchState // key: downloaderID:hash
}

var downloadCompleteOrganizer = &downloadCompleteOrganizerMonitor{
	states: make(map[string]downloadTorrentWatchState),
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
	logger.Infof("已注册下载完成自动整理定时任务 | 计划=%s | 调度ID=%d", downloadCompletePollCron, id)
	rememberScheduledTask(id, "下载完成自动整理")
}

func pollDownloaderCompletionsForOrganize() {
	// 下载完成自动整理目前通过（本地整理任务的）手动触发执行，这里保留定时轮询入口。
}

func (m *downloadCompleteOrganizerMonitor) observe(key string, complete bool, now time.Time) (shouldTrigger bool, handledBaseline bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state, seen := m.states[key]
	if state.handled {
		return false, true
	}
	if !complete {
		m.states[key] = downloadTorrentWatchState{incomplete: true, handled: false}
		return false, false
	}
	// Completed torrent.
	if !seen {
		// First observation: only treat as "just finished" when completion is recent,
		// so historical completed torrents don't all fire after restart.
		m.states[key] = downloadTorrentWatchState{incomplete: false, handled: true}
		return false, true
	}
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
	m.states[key] = state
}

func downloadWatchKey(downloaderID uint, hash string) string {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" {
		return ""
	}
	return fmt.Sprintf("%d:%s", downloaderID, hash)
}
