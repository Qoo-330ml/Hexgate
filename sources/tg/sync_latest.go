package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	defaultSyncIntervalSec  = 180
	minSyncIntervalSec      = 30
	maxSyncIntervalSec      = 3600
	defaultSyncInitialDelay = 12 * time.Second
	defaultCatchUpPages     = 5
	maxCatchUpPages         = 20
	gapCatchUpCooldown      = 20 * time.Second
)

type syncLatestStatus struct {
	Enabled         bool     `json:"enabled"`
	IntervalSec     int      `json:"interval_sec"`
	Running         bool     `json:"running"`
	LastReason      string   `json:"last_reason,omitempty"`
	LastSyncAt      int64    `json:"last_sync_at,omitempty"`
	LastDurationMs  int64    `json:"last_duration_ms,omitempty"`
	LastNewItems    int      `json:"last_new_items"`
	LastScannedMsgs int      `json:"last_scanned_msgs"`
	TotalRuns       int      `json:"total_runs"`
	TotalNewItems   int      `json:"total_new_items"`
	LastError       string   `json:"last_error,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
}

type syncLatestRunner struct {
	mu     sync.Mutex
	status syncLatestStatus

	runMu sync.Mutex

	bgMu     sync.Mutex
	bgCancel context.CancelFunc
	bgDone   chan struct{}

	gapMu       sync.Mutex
	gapCooldown map[int64]time.Time
}

func (r *syncLatestRunner) Configure(enabled bool, intervalSec int) {
	r.mu.Lock()
	r.status.Enabled = enabled
	r.status.IntervalSec = intervalSec
	r.mu.Unlock()
}

func (r *syncLatestRunner) Snapshot() syncLatestStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := r.status
	if len(r.status.Warnings) > 0 {
		snap.Warnings = append([]string(nil), r.status.Warnings...)
	}
	return snap
}

func (r *syncLatestRunner) StartBackground(inst *tgInstance) {
	if inst == nil || inst.history == nil || len(inst.targets) == 0 || inst.syncInterval <= 0 {
		r.Configure(false, 0)
		return
	}
	interval := inst.syncInterval
	r.Configure(true, int(interval.Seconds()))

	r.bgMu.Lock()
	if r.bgCancel != nil {
		r.bgMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	r.bgCancel = cancel
	r.bgDone = doneCh
	r.bgMu.Unlock()

	initialDelay := inst.syncInitialDelay
	if initialDelay < 0 {
		initialDelay = 0
	}

	go func() {
		defer close(doneCh)
		if initialDelay > 0 {
			timer := time.NewTimer(initialDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if ctx.Err() == nil && !inst.backfill.Snapshot().Running {
			_, _ = inst.runSyncLatest(ctx, "startup", defaultCatchUpPages)
		}

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				if inst.backfill.Snapshot().Running {
					continue
				}
				_, _ = inst.runSyncLatest(ctx, "periodic", defaultCatchUpPages)
			}
		}
	}()
}

func (r *syncLatestRunner) StopAndWait(timeout time.Duration) {
	r.bgMu.Lock()
	cancel := r.bgCancel
	done := r.bgDone
	r.bgCancel = nil
	r.bgDone = nil
	r.bgMu.Unlock()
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

func (r *syncLatestRunner) allowGapCatchUp(channelID int64) bool {
	if channelID <= 0 {
		return false
	}
	now := time.Now()
	r.gapMu.Lock()
	defer r.gapMu.Unlock()
	if r.gapCooldown == nil {
		r.gapCooldown = make(map[int64]time.Time)
	}
	if last, ok := r.gapCooldown[channelID]; ok && now.Sub(last) < gapCatchUpCooldown {
		return false
	}
	r.gapCooldown[channelID] = now
	return true
}

type channelCatchUpStats struct {
	PagesFetched  int
	ScannedMsgs   int
	ItemsParsed   int
	ItemsInserted int
	NewItems      []vfsplugin.SourceItem
}

func clampSyncIntervalSec(raw int, hasExplicit bool) int {
	if !hasExplicit {
		return defaultSyncIntervalSec
	}
	if raw <= 0 {
		return 0
	}
	if raw < minSyncIntervalSec {
		return minSyncIntervalSec
	}
	if raw > maxSyncIntervalSec {
		return maxSyncIntervalSec
	}
	return raw
}

func clampCatchUpPages(raw, fallback int) int {
	v := raw
	if v <= 0 {
		v = fallback
	}
	if v <= 0 {
		v = defaultCatchUpPages
	}
	if v > maxCatchUpPages {
		v = maxCatchUpPages
	}
	return v
}

func (i *tgInstance) runSyncLatest(ctx context.Context, reason string, maxPages int) (syncLatestStatus, error) {
	if i.history == nil {
		return i.syncLatest.Snapshot(), fmt.Errorf("当前实例未启用本地历史索引库")
	}
	if len(i.targets) == 0 {
		return i.syncLatest.Snapshot(), fmt.Errorf("当前实例未配置任何频道")
	}
	pages := clampCatchUpPages(maxPages, defaultCatchUpPages)

	i.syncLatest.runMu.Lock()
	defer i.syncLatest.runMu.Unlock()

	start := time.Now()
	i.syncLatest.mu.Lock()
	i.syncLatest.status.Running = true
	i.syncLatest.status.LastReason = reason
	i.syncLatest.mu.Unlock()

	delay := i.backfillDelay
	if delay < 0 {
		delay = 0
	}
	workers := min(2, max(1, i.concurrency))
	if workers > len(i.targets) {
		workers = len(i.targets)
	}

	type chResult struct {
		target channelTarget
		stats  channelCatchUpStats
		err    error
	}

	jobs := make(chan channelTarget, len(i.targets))
	for _, t := range i.targets {
		jobs <- t
	}
	close(jobs)

	results := make(chan chResult, len(i.targets))
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for target := range jobs {
				if ctx.Err() != nil {
					return
				}
				st, err := i.catchUpSingleChannel(ctx, target, pages, delay)
				results <- chResult{target: target, stats: st, err: err}
			}
		}()
	}
	wg.Wait()
	close(results)

	totalNew := 0
	totalScanned := 0
	var warnings []string
	var lastErr string
	for res := range results {
		totalNew += res.stats.ItemsInserted
		totalScanned += res.stats.ScannedMsgs
		if res.err != nil {
			warn := fmt.Sprintf("频道 %s 增量追新失败: %v", res.target.Display, res.err)
			if len(warnings) < 20 {
				warnings = append(warnings, warn)
			}
			lastErr = warn
		}
	}

	now := time.Now()
	i.syncLatest.mu.Lock()
	i.syncLatest.status.Running = false
	i.syncLatest.status.LastReason = reason
	i.syncLatest.status.LastSyncAt = now.Unix()
	i.syncLatest.status.LastDurationMs = now.Sub(start).Milliseconds()
	i.syncLatest.status.LastNewItems = totalNew
	i.syncLatest.status.LastScannedMsgs = totalScanned
	i.syncLatest.status.TotalRuns++
	i.syncLatest.status.TotalNewItems += totalNew
	i.syncLatest.status.LastError = lastErr
	i.syncLatest.status.Warnings = warnings
	snap := i.syncLatest.status
	if len(warnings) > 0 {
		snap.Warnings = append([]string(nil), warnings...)
	}
	i.syncLatest.mu.Unlock()

	if len(warnings) == len(i.targets) && lastErr != "" {
		return snap, fmt.Errorf("%s", lastErr)
	}
	return snap, nil
}

// catchUpSingleChannel fetches messages newer than the channel's stored NewestMsgID
// (or the latest single page if the channel has never been indexed yet) and persists
// them into the local SQLite history index.
func (i *tgInstance) catchUpSingleChannel(ctx context.Context, target channelTarget, maxPages int, delay time.Duration) (channelCatchUpStats, error) {
	var stats channelCatchUpStats
	if i.history == nil {
		return stats, nil
	}

	cur, hasCursor, _ := i.history.GetCursor(ctx, target.CanonKey)
	stopAtMsgID := 0
	if hasCursor && cur.NewestMsgID > 0 {
		stopAtMsgID = cur.NewestMsgID
	}

	effectivePages := clampCatchUpPages(maxPages, defaultCatchUpPages)
	if stopAtMsgID == 0 {
		// Brand-new channel without a cursor yet: grab the newest page to seed NewestMsgID
		// without turning catch-up into a deep history backfill.
		effectivePages = 1
	}

	beforeID := 0
	hasOldest := hasCursor && cur.OldestMsgID > 0

	for page := 0; page < effectivePages; page++ {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		res, err := i.fetchChannelHistoryPage(ctx, target, beforeID)
		if err != nil {
			_ = i.history.UpdateCursor(ctx, channelCursorUpdate{
				ChannelKey:   target.CanonKey,
				ChannelLabel: target.Display,
				LastError:    err.Error(),
			})
			return stats, err
		}
		stats.PagesFetched++

		// Filter to items strictly newer than stopAtMsgID when catching up.
		var candidateItems []vfsplugin.SourceItem
		allOlderOrKnown := stopAtMsgID > 0 && res.maxMsgID > 0 && res.maxMsgID <= stopAtMsgID
		if !allOlderOrKnown {
			if stopAtMsgID <= 0 {
				candidateItems = res.items
			} else {
				for _, it := range res.items {
					msgID := extractMsgIDFromDetailURL(it.DetailURL)
					if msgID == 0 || msgID > stopAtMsgID {
						candidateItems = append(candidateItems, it)
					}
				}
			}
		}

		scannedDelta := 0
		if !allOlderOrKnown {
			if stopAtMsgID <= 0 || res.minMsgID == 0 || res.minMsgID > stopAtMsgID {
				scannedDelta = res.messageBlocks
			} else if len(candidateItems) > 0 {
				scannedDelta = len(candidateItems)
			} else if res.maxMsgID > stopAtMsgID {
				scannedDelta = 1
			}
		}

		inserted := 0
		if len(candidateItems) > 0 {
			n, upErr := i.history.UpsertItems(ctx, target.CanonKey, target.Display, candidateItems)
			if upErr != nil {
				return stats, upErr
			}
			inserted = n
			if inserted > 0 {
				stats.NewItems = append(stats.NewItems, candidateItems...)
				if i.realtime != nil {
					i.realtime.BufferItems(candidateItems)
				}
			}
		}

		oldestUpdate := 0
		exhaustedUpdate := false
		if !hasOldest {
			oldestUpdate = res.minMsgID
			exhaustedUpdate = res.messageBlocks == 0 || res.nextBeforeID <= 0 || (beforeID > 0 && res.nextBeforeID >= beforeID)
		}

		if res.maxMsgID > 0 || !hasOldest {
			_ = i.history.UpdateCursor(ctx, channelCursorUpdate{
				ChannelKey:   target.CanonKey,
				ChannelLabel: target.Display,
				OldestMsgID:  oldestUpdate,
				NewestMsgID:  res.maxMsgID,
				ScannedDelta: scannedDelta,
				Exhausted:    exhaustedUpdate,
				LastError:    "",
				ClearError:   true,
			})
			if oldestUpdate > 0 {
				hasOldest = true
			}
		}

		stats.ScannedMsgs += scannedDelta
		stats.ItemsParsed += len(candidateItems)
		stats.ItemsInserted += inserted

		if allOlderOrKnown {
			break
		}
		if res.messageBlocks == 0 || res.nextBeforeID <= 0 || (beforeID > 0 && res.nextBeforeID >= beforeID) {
			break
		}
		if stopAtMsgID > 0 && ((res.minMsgID > 0 && res.minMsgID <= stopAtMsgID) || res.nextBeforeID <= stopAtMsgID) {
			break
		}
		beforeID = res.nextBeforeID

		if delay > 0 && page+1 < effectivePages {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return stats, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return stats, nil
}

func (i *tgInstance) catchUpChannelByID(ctx context.Context, channelID int64) {
	if i == nil || i.history == nil || channelID <= 0 {
		return
	}
	if !i.syncLatest.allowGapCatchUp(channelID) {
		return
	}
	target, found := i.findTargetByChannelID(channelID)
	if !found {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	delay := i.backfillDelay
	if delay < 0 {
		delay = 0
	}
	st, err := i.catchUpSingleChannel(callCtx, target, defaultCatchUpPages, delay)
	if err == nil && st.ItemsInserted > 0 {
		i.syncLatest.mu.Lock()
		i.syncLatest.status.LastReason = "gap_recovery"
		i.syncLatest.status.LastSyncAt = time.Now().Unix()
		i.syncLatest.status.LastNewItems = st.ItemsInserted
		i.syncLatest.status.LastScannedMsgs = st.ScannedMsgs
		i.syncLatest.status.TotalRuns++
		i.syncLatest.status.TotalNewItems += st.ItemsInserted
		i.syncLatest.mu.Unlock()
	}
}

func (i *tgInstance) findTargetByChannelID(channelID int64) (channelTarget, bool) {
	if channelID <= 0 {
		return channelTarget{}, false
	}
	for _, t := range i.targets {
		if t.ChannelID == channelID {
			return t, true
		}
	}
	if i.mtproto != nil {
		if rp, ok := i.mtproto.lookupPeerByID(channelID); ok && rp.username != "" {
			wantKey := "public:" + strings.ToLower(rp.username)
			for _, t := range i.targets {
				if t.CanonKey == wantKey || strings.EqualFold(t.Username, rp.username) {
					return t, true
				}
			}
		}
	}
	return channelTarget{}, false
}
