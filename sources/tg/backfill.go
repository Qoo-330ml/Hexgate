package main

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const (
	defaultBackfillPages = 20
	maxBackfillPages     = 200
	defaultBackfillDelay = 450 * time.Millisecond
)

type backfillProgress struct {
	Running            bool     `json:"running"`
	Done               bool     `json:"done"`
	Canceled           bool     `json:"canceled"`
	StartedAt          int64    `json:"started_at,omitempty"`
	FinishedAt         int64    `json:"finished_at,omitempty"`
	MaxPagesPerChannel int      `json:"max_pages_per_channel"`
	TotalChannels      int      `json:"total_channels"`
	CompletedChannels  int      `json:"completed_channels"`
	CurrentChannel     string   `json:"current_channel,omitempty"`
	PagesFetched       int      `json:"pages_fetched"`
	MessagesScanned    int      `json:"messages_scanned"`
	ItemsParsed        int      `json:"items_parsed"`
	ItemsIndexed       int      `json:"items_indexed"`
	Warnings           []string `json:"warnings,omitempty"`
	LastError          string   `json:"last_error,omitempty"`
}

type backfillRunner struct {
	mu       sync.Mutex
	cancel   context.CancelFunc
	doneCh   chan struct{}
	progress backfillProgress
}

func (r *backfillRunner) Snapshot() backfillProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := r.progress
	if len(r.progress.Warnings) > 0 {
		snap.Warnings = append([]string(nil), r.progress.Warnings...)
	}
	return snap
}

func (r *backfillRunner) Stop() bool {
	r.mu.Lock()
	cancel := r.cancel
	running := r.progress.Running
	if running {
		r.progress.Canceled = true
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return running
}

func (r *backfillRunner) StopAndWait(timeout time.Duration) {
	r.mu.Lock()
	cancel := r.cancel
	done := r.doneCh
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(timeout):
		}
	}
}

func (i *tgInstance) startHistoryBackfill(maxPages int, reset bool) (backfillProgress, bool, error) {
	if i.history == nil {
		return backfillProgress{}, false, fmt.Errorf("当前实例未启用本地历史索引库")
	}
	if len(i.targets) == 0 {
		return backfillProgress{}, false, fmt.Errorf("当前实例未配置任何频道")
	}
	pages := clampBackfillPages(maxPages, i.historyBackfillPages)

	i.backfill.mu.Lock()
	if i.backfill.progress.Running {
		snap := i.backfill.progress
		if len(snap.Warnings) > 0 {
			snap.Warnings = append([]string(nil), snap.Warnings...)
		}
		i.backfill.mu.Unlock()
		return snap, false, nil
	}

	runCtx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	i.backfill.cancel = cancel
	i.backfill.doneCh = doneCh
	i.backfill.progress = backfillProgress{
		Running:            true,
		StartedAt:          time.Now().Unix(),
		MaxPagesPerChannel: pages,
		TotalChannels:      len(i.targets),
	}
	initialSnap := i.backfill.progress
	i.backfill.mu.Unlock()

	go func() {
		defer close(doneCh)
		defer cancel()
		i.runHistoryBackfill(runCtx, pages, reset)
	}()
	return initialSnap, true, nil
}

func (i *tgInstance) runHistoryBackfill(ctx context.Context, maxPages int, reset bool) {
	defer func() {
		i.backfill.mu.Lock()
		i.backfill.progress.Running = false
		i.backfill.progress.Done = true
		i.backfill.progress.CurrentChannel = ""
		i.backfill.progress.FinishedAt = time.Now().Unix()
		if ctx.Err() != nil {
			i.backfill.progress.Canceled = true
		}
		i.backfill.cancel = nil
		i.backfill.mu.Unlock()
	}()

	if reset {
		_ = i.history.ResetCursors(ctx, i.channelKeys())
	}

	delay := i.backfillDelay
	if delay < 0 {
		delay = 0
	}

	// Keep backfill concurrency gentle (max 2) to stay well below Telegram rate limits.
	workers := min(2, max(1, i.concurrency))
	if workers > len(i.targets) {
		workers = len(i.targets)
	}

	jobs := make(chan channelTarget, len(i.targets))
	for _, t := range i.targets {
		jobs <- t
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for target := range jobs {
				if ctx.Err() != nil {
					return
				}
				i.backfillSingleChannel(ctx, target, maxPages, reset, delay)
				i.backfill.mu.Lock()
				i.backfill.progress.CompletedChannels++
				i.backfill.mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

func (i *tgInstance) backfillSingleChannel(ctx context.Context, target channelTarget, maxPages int, reset bool, delay time.Duration) {
	i.backfill.mu.Lock()
	i.backfill.progress.CurrentChannel = target.Display
	i.backfill.mu.Unlock()

	beforeID := 0
	exhausted := false
	if !reset {
		if cur, ok, err := i.history.GetCursor(ctx, target.CanonKey); err == nil && ok {
			// Always catch up newer messages above NewestMsgID first so "继续回溯"
			// picks up newly published resources even when older history is already exhausted.
			if cur.NewestMsgID > 0 {
				catchStats, catchErr := i.catchUpSingleChannel(ctx, target, min(maxPages, defaultCatchUpPages), delay)
				i.backfill.mu.Lock()
				i.backfill.progress.PagesFetched += catchStats.PagesFetched
				i.backfill.progress.MessagesScanned += catchStats.ScannedMsgs
				i.backfill.progress.ItemsParsed += catchStats.ItemsParsed
				i.backfill.progress.ItemsIndexed += catchStats.ItemsInserted
				if catchErr != nil {
					warn := fmt.Sprintf("频道 %s 增量追新失败: %v", target.Display, catchErr)
					if len(i.backfill.progress.Warnings) < 30 {
						i.backfill.progress.Warnings = append(i.backfill.progress.Warnings, warn)
					}
					i.backfill.progress.LastError = warn
				}
				i.backfill.mu.Unlock()
			}
			exhausted = cur.Exhausted
			beforeID = cur.OldestMsgID
		}
	}
	if exhausted {
		return
	}

	for page := 0; page < maxPages; page++ {
		if ctx.Err() != nil {
			return
		}
		res, err := i.fetchChannelHistoryPage(ctx, target, beforeID)
		if err != nil {
			warn := fmt.Sprintf("频道 %s 第 %d 页回溯失败: %v", target.Display, page+1, err)
			_ = i.history.UpdateCursor(ctx, channelCursorUpdate{
				ChannelKey:      target.CanonKey,
				ChannelLabel:    target.Display,
				MarkBackfillRun: true,
				LastError:       err.Error(),
			})
			i.backfill.mu.Lock()
			if len(i.backfill.progress.Warnings) < 30 {
				i.backfill.progress.Warnings = append(i.backfill.progress.Warnings, warn)
			}
			i.backfill.progress.LastError = warn
			i.backfill.mu.Unlock()
			return
		}

		inserted := 0
		if len(res.items) > 0 {
			n, upErr := i.history.UpsertItems(ctx, target.CanonKey, target.Display, res.items)
			if upErr != nil {
				i.backfill.mu.Lock()
				i.backfill.progress.LastError = upErr.Error()
				i.backfill.mu.Unlock()
			}
			inserted = n
		}

		nextBefore := res.nextBeforeID
		exhausted := res.messageBlocks == 0 || nextBefore <= 0 || (beforeID > 0 && nextBefore >= beforeID)

		_ = i.history.UpdateCursor(ctx, channelCursorUpdate{
			ChannelKey:      target.CanonKey,
			ChannelLabel:    target.Display,
			OldestMsgID:     res.minMsgID,
			NewestMsgID:     res.maxMsgID,
			ScannedDelta:    res.messageBlocks,
			Exhausted:       exhausted,
			MarkBackfillRun: true,
			LastError:       "",
		})

		i.backfill.mu.Lock()
		i.backfill.progress.PagesFetched++
		i.backfill.progress.MessagesScanned += res.messageBlocks
		i.backfill.progress.ItemsParsed += len(res.items)
		i.backfill.progress.ItemsIndexed += inserted
		i.backfill.mu.Unlock()

		if exhausted {
			return
		}
		beforeID = nextBefore

		if delay > 0 && page+1 < maxPages {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func clampBackfillPages(raw, fallback int) int {
	v := raw
	if v <= 0 {
		v = fallback
	}
	if v <= 0 {
		v = defaultBackfillPages
	}
	if v > maxBackfillPages {
		v = maxBackfillPages
	}
	return v
}
