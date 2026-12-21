package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

// dbLifeEventPersistence adapts database.Store to strm.LifeEventPersistence.
type dbLifeEventPersistence struct{}

func (dbLifeEventPersistence) FilterUnprocessedEvents(accountKey string, eventIDs []string) (map[string]bool, error) {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		out := make(map[string]bool, len(eventIDs))
		for _, id := range eventIDs {
			out[id] = true
		}
		return out, nil
	}
	return store.StrmLifeEvents.FilterUnprocessedIDs(store.DB, accountKey, eventIDs)
}

func (dbLifeEventPersistence) MarkEventsProcessed(accountKey string, changes []vfs.Change) error {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil || len(changes) == 0 {
		return nil
	}
	records := make([]database.StrmLifeEventProcessed, 0, len(changes))
	for _, ch := range changes {
		if ch.EventID <= 0 {
			continue
		}
		records = append(records, database.StrmLifeEventProcessed{
			AccountKey: accountKey,
			EventID:    strconv.FormatInt(ch.EventID, 10),
			EventKind:  string(ch.Kind),
			RemoteID:   ch.RemoteID,
			FileName:   ch.Name,
		})
	}
	return store.StrmLifeEvents.MarkProcessedBatch(store.DB, records)
}

func (dbLifeEventPersistence) SaveCursorState(accountKey string, bindingGeneration int64, cursor string, processedDelta int64) error {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		return nil
	}
	accountKey = strings.TrimSpace(accountKey)
	if accountKey == "" {
		return nil
	}
	now := time.Now()
	st, err := store.StrmLifeEvents.GetState(store.DB, accountKey)
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		st = &database.StrmLifeEventState{
			AccountKey: accountKey,
			InitMode:   "latest",
		}
	}
	if bindingGeneration > 0 {
		st.BindingGeneration = bindingGeneration
	} else if st.BindingGeneration < 1 {
		st.BindingGeneration = currentBindingGenerationForAccount(accountKey)
	}
	if strings.TrimSpace(cursor) != "" {
		st.Cursor = strings.TrimSpace(cursor)
	}
	st.LastPollAt = &now
	if processedDelta > 0 {
		st.LastEventAt = &now
		st.EventsProcessedTotal += processedDelta
	}
	st.LastError = ""
	st.ConsecutiveFailures = 0
	return store.StrmLifeEvents.UpsertState(store.DB, st)
}

func (dbLifeEventPersistence) LoadAllBaselines() ([]strm.PersistedBaseline, error) {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		return nil, nil
	}
	rows, err := store.StrmLifeEvents.ListBaselines(store.DB)
	if err != nil {
		return nil, err
	}
	out := make([]strm.PersistedBaseline, 0, len(rows))
	for _, row := range rows {
		dirMap, fileMap, decErr := database.DecodeStrmBaselineSnapshot(row.SnapshotGzip)
		if decErr != nil {
			continue
		}
		out = append(out, strm.PersistedBaseline{
			TaskKey:           row.TaskKey,
			DriverName:        row.AccountKey,
			RootPath:          row.RootPath,
			OutputDir:         row.OutputDir,
			BindingGeneration: row.BindingGeneration,
			Cursor:            row.Cursor,
			RootCID:           row.RootCID,
			LastFullSyncAt:    row.LastFullSyncAt,
			DirMap:            dirMap,
			FileMap:           fileMap,
		})
	}
	return out, nil
}

func (dbLifeEventPersistence) SaveBaseline(b strm.PersistedBaseline) error {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		return nil
	}
	blob, err := database.EncodeStrmBaselineSnapshot(b.DirMap, b.FileMap)
	if err != nil {
		return err
	}
	return store.StrmLifeEvents.UpsertBaseline(store.DB, &database.StrmIncrementalBaseline{
		TaskKey:           b.TaskKey,
		AccountKey:        b.DriverName,
		RootPath:          b.RootPath,
		OutputDir:         b.OutputDir,
		BindingGeneration: b.BindingGeneration,
		Cursor:            b.Cursor,
		RootCID:           b.RootCID,
		LastFullSyncAt:    b.LastFullSyncAt,
		SnapshotGzip:      blob,
	})
}

func (dbLifeEventPersistence) UpdateBaselineCursor(taskKey string, bindingGeneration int64, cursor string) error {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		return nil
	}
	return store.StrmLifeEvents.UpdateBaselineCursor(store.DB, taskKey, bindingGeneration, cursor)
}

func (dbLifeEventPersistence) DeleteBaseline(taskKey string) error {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		return nil
	}
	return store.StrmLifeEvents.DeleteBaseline(store.DB, taskKey)
}

func (dbLifeEventPersistence) DeleteBaselinesByDriver(driverName string) error {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		return nil
	}
	return store.StrmLifeEvents.DeleteBaselinesByAccount(store.DB, driverName)
}

type lifeEventPollResult struct {
	AccountKey        string `json:"account_key"`
	BindingGeneration int64  `json:"binding_generation"`
	Initialized       bool   `json:"initialized,omitempty"`
	Cursor            string `json:"cursor"`
	NewEvents         int    `json:"new_events"`
	TriggeredTasks    []int  `json:"triggered_tasks,omitempty"`
	Error             string `json:"error,omitempty"`
}

type strmLifeEventPoller struct {
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	wakeup  chan struct{}
}

var lifeEventPoller = &strmLifeEventPoller{}

func initStrmLifeEventSupport() {
	strmIncrementalTracker.SetPersistence(dbLifeEventPersistence{})
	lifeEventPoller.Reload()
}

func reloadStrmLifeEventPoller() {
	lifeEventPoller.Reload()
}

func (p *strmLifeEventPoller) Reload() {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		return
	}
	p.mu.Lock()
	if !cfg.Strm.LifeEvents.Enabled {
		if p.cancel != nil {
			p.cancel()
			p.cancel = nil
		}
		p.running = false
		p.mu.Unlock()
		return
	}
	if p.running {
		if p.wakeup != nil {
			select {
			case p.wakeup <- struct{}{}:
			default:
			}
		}
		p.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	wakeup := make(chan struct{}, 1)
	p.cancel = cancel
	p.wakeup = wakeup
	p.running = true
	p.mu.Unlock()

	go p.loop(ctx, wakeup)
}

func (p *strmLifeEventPoller) IsRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

func (p *strmLifeEventPoller) loop(ctx context.Context, wakeup <-chan struct{}) {
	for {
		cfg, err := gcfg.Load(configPath)
		if err != nil || !cfg.Strm.LifeEvents.Enabled {
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
			return
		}
		pollInterval := time.Duration(cfg.Strm.LifeEvents.EffectivePollIntervalSeconds()) * time.Second
		backoffInterval := time.Duration(cfg.Strm.LifeEvents.EffectiveErrorBackoffSeconds()) * time.Second

		results := poll115LifeEventsOnce(ctx, cfg)
		hasError := false
		for _, r := range results {
			if r.Error != "" {
				hasError = true
				break
			}
		}
		wait := pollInterval
		if hasError && backoffInterval > wait {
			wait = backoffInterval
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wakeup:
			timer.Stop()
		case <-timer.C:
		}
	}
}

var resolveLifeEventDriver = resolveServerDualDriverLazy

type lifeEventAccountGroup struct {
	accountKey string
	driverName string
	resolved   *resolvedServerDriver
	taskIdxs   []int
}

func collectLifeEvent115AccountGroups(cfg *gcfg.Config) []lifeEventAccountGroup {
	if cfg == nil {
		return nil
	}
	groupsByKey := make(map[string]*lifeEventAccountGroup)
	resolvedByDriver := make(map[string]*resolvedServerDriver)
	failedDrivers := make(map[string]bool)
	order := make([]string, 0)
	for i, task := range cfg.Strm.Tasks {
		if !task.Enabled || strings.TrimSpace(task.Path) == "" {
			continue
		}
		driverKey := strings.TrimSpace(task.DriverName)
		resolved, cached := resolvedByDriver[driverKey]
		if !cached {
			if failedDrivers[driverKey] {
				continue
			}
			var err error
			resolved, err = resolveLifeEventDriver(cfg, task.DriverName)
			if err != nil || resolved == nil {
				failedDrivers[driverKey] = true
				continue
			}
			resolvedByDriver[driverKey] = resolved
		}
		if !strings.EqualFold(resolved.StorageType, "115") {
			continue
		}
		key := strings.TrimSpace(resolved.Name)
		if key == "" {
			continue
		}
		g, exists := groupsByKey[key]
		if !exists {
			g = &lifeEventAccountGroup{
				accountKey: key,
				driverName: task.DriverName,
				resolved:   resolved,
			}
			groupsByKey[key] = g
			order = append(order, key)
		}
		g.taskIdxs = append(g.taskIdxs, i)
	}
	out := make([]lifeEventAccountGroup, 0, len(order))
	for _, k := range order {
		out = append(out, *groupsByKey[k])
	}
	return out
}

// poll115LifeEventsOnce executes one poll cycle across all active 115 STRM account groups.
func poll115LifeEventsOnce(ctx context.Context, cfg *gcfg.Config) []lifeEventPollResult {
	if cfg == nil || store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		return nil
	}
	groups := collectLifeEvent115AccountGroups(cfg)
	results := make([]lifeEventPollResult, 0, len(groups))

	for _, group := range groups {
		if ctx.Err() != nil {
			break
		}
		res := pollSingle115AccountLifeEvents(ctx, cfg, group)
		results = append(results, res)
	}
	return results
}

func pollSingle115AccountLifeEvents(ctx context.Context, cfg *gcfg.Config, group lifeEventAccountGroup) lifeEventPollResult {
	gen := currentBindingGenerationForAccount(group.accountKey)
	res := lifeEventPollResult{
		AccountKey:        group.accountKey,
		BindingGeneration: gen,
	}

	resolved := group.resolved
	var err error
	if resolved == nil || resolved.Driver == nil {
		resolved, err = resolveLifeEventDriver(cfg, group.driverName)
	}
	if err != nil || resolved == nil || resolved.Driver == nil {
		if err == nil {
			err = fmt.Errorf("无法解析 115 驱动 %s", group.accountKey)
		}
		recordLifeEventPollFailure(group.accountKey, gen, err)
		res.Error = err.Error()
		return res
	}
	poller, ok := strm.StrmDriver(resolved.Driver).(strm.ChangePoller)
	if !ok {
		return res
	}

	now := time.Now()
	st, stErr := store.StrmLifeEvents.GetState(store.DB, group.accountKey)
	needInit := errors.Is(stErr, gorm.ErrRecordNotFound) || st == nil || strings.TrimSpace(st.Cursor) == "" || st.BindingGeneration < gen
	if needInit {
		page, pErr := poller.ListChanges(vfs.WithBackgroundPriority(ctx), "")
		if pErr != nil || page == nil {
			if pErr == nil {
				pErr = errors.New("返回空游标页")
			}
			recordLifeEventPollFailure(group.accountKey, gen, pErr)
			res.Error = pErr.Error()
			return res
		}
		nextCursor := strings.TrimSpace(page.Cursor)
		if nextCursor == "" {
			nextCursor = "0"
		}
		_ = store.StrmLifeEvents.UpsertState(store.DB, &database.StrmLifeEventState{
			AccountKey:        group.accountKey,
			BindingGeneration: gen,
			Cursor:            nextCursor,
			InitMode:          cfg.Strm.LifeEvents.EffectiveInitMode(),
			LastPollAt:        &now,
		})
		res.Initialized = true
		res.Cursor = nextCursor
		return res
	}

	page, pErr := poller.ListChanges(vfs.WithBackgroundPriority(ctx), st.Cursor)
	if pErr != nil || page == nil {
		if pErr == nil {
			pErr = errors.New("生活事件拉取返回空响应")
		}
		recordLifeEventPollFailure(group.accountKey, gen, pErr)
		res.Error = pErr.Error()
		return res
	}

	nextCursor := strings.TrimSpace(page.Cursor)
	if nextCursor == "" {
		nextCursor = st.Cursor
	}
	res.Cursor = nextCursor

	// 幂等去重过滤已消费事件
	eventIDs := make([]string, 0, len(page.Changes))
	for _, ch := range page.Changes {
		if ch.EventID > 0 {
			eventIDs = append(eventIDs, strconv.FormatInt(ch.EventID, 10))
		}
	}
	unseen, _ := store.StrmLifeEvents.FilterUnprocessedIDs(store.DB, group.accountKey, eventIDs)
	freshChanges := make([]vfs.Change, 0, len(page.Changes))
	for _, ch := range page.Changes {
		if ch.EventID <= 0 || unseen[strconv.FormatInt(ch.EventID, 10)] {
			freshChanges = append(freshChanges, ch)
		}
	}

	if len(freshChanges) == 0 && !page.Truncated {
		st.BindingGeneration = gen
		st.Cursor = nextCursor
		st.LastPollAt = &now
		st.LastError = ""
		st.ConsecutiveFailures = 0
		_ = store.StrmLifeEvents.UpsertState(store.DB, st)
		return res
	}

	res.NewEvents = len(freshChanges)

	// 按各 STRM 任务的目录树基线在内存中预过滤：
	// 1. 已有基线且变更未落在本任务子树 → 原地推进游标，不入队、不发二次 ListChanges；
	// 2. 已有基线且变更命中本任务子树 → 透传已拉取的 prefetchedPage，下游 0 额外 ListChanges 直接增量落盘；
	// 3. 尚未建立基线或游标截断 → 入队执行同步以建立并持久化基线。
	prefetchedPage := &vfs.ChangePage{
		Cursor:    nextCursor,
		Truncated: page.Truncated,
		Changes:   append([]vfs.Change(nil), freshChanges...),
	}
	matchedTasks := make([]int, 0, len(group.taskIdxs))
	noBaselineTasks := make([]int, 0)
	for _, idx := range group.taskIdxs {
		if idx < 0 || idx >= len(cfg.Strm.Tasks) {
			continue
		}
		task := cfg.Strm.Tasks[idx]
		outputDir := firstNonEmpty(task.OutputDir, cfg.Strm.OutputDir)
		switch strmIncrementalTracker.EvaluateChangesForTask(group.accountKey, task.Path, outputDir, gen, nextCursor, page.Truncated, freshChanges) {
		case strm.PrefilterNoMatch:
			continue
		case strm.PrefilterMatched:
			matchedTasks = append(matchedTasks, idx)
		default:
			noBaselineTasks = append(noBaselineTasks, idx)
		}
	}

	triggered := make([]int, 0, len(matchedTasks)+len(noBaselineTasks))
	if len(matchedTasks) > 0 {
		lifeEventDispatcher.EnqueueWithPage(matchedTasks, prefetchedPage)
		triggered = append(triggered, matchedTasks...)
	}
	if len(noBaselineTasks) > 0 {
		lifeEventDispatcher.EnqueueWithPage(noBaselineTasks, nil)
		triggered = append(triggered, noBaselineTasks...)
	}
	if len(triggered) == 0 && len(freshChanges) > 0 {
		// 全部任务均有有效基线且均不涉及这批事件，直接记录去重防止后续重复评估。
		_ = (dbLifeEventPersistence{}).MarkEventsProcessed(group.accountKey, freshChanges)
	}

	st.BindingGeneration = gen
	st.Cursor = nextCursor
	st.LastPollAt = &now
	st.LastEventAt = &now
	st.LastError = ""
	st.ConsecutiveFailures = 0
	st.EventsProcessedTotal += int64(len(freshChanges))
	_ = store.StrmLifeEvents.UpsertState(store.DB, st)
	res.TriggeredTasks = triggered

	PublishServerEvent("strm", map[string]any{
		"source":          "life_events",
		"account_key":     group.accountKey,
		"new_events":      len(freshChanges),
		"triggered_tasks": triggered,
	})
	return res
}

type lifeEventStrmDispatcher struct {
	mu               sync.Mutex
	running          bool
	pending          map[int]struct{}
	pendingPages     map[int]*vfs.ChangePage
	pendingForcePoll map[int]bool
	order            []int
	runTask          func(ctx context.Context, taskIndex int) error
	runTaskWithPage  func(ctx context.Context, taskIndex int, page *vfs.ChangePage) error
}

func newLifeEventStrmDispatcher(runTask func(ctx context.Context, taskIndex int) error) *lifeEventStrmDispatcher {
	return &lifeEventStrmDispatcher{
		pending:          make(map[int]struct{}),
		pendingPages:     make(map[int]*vfs.ChangePage),
		pendingForcePoll: make(map[int]bool),
		runTask:          runTask,
	}
}

func newLifeEventStrmDispatcherWithPage(runTask func(ctx context.Context, taskIndex int, page *vfs.ChangePage) error) *lifeEventStrmDispatcher {
	return &lifeEventStrmDispatcher{
		pending:          make(map[int]struct{}),
		pendingPages:     make(map[int]*vfs.ChangePage),
		pendingForcePoll: make(map[int]bool),
		runTaskWithPage:  runTask,
	}
}

func mergePrefetchedChangePages(existing, incoming *vfs.ChangePage) *vfs.ChangePage {
	if incoming == nil {
		return nil
	}
	if existing == nil {
		return &vfs.ChangePage{
			Cursor:    incoming.Cursor,
			Truncated: incoming.Truncated,
			Changes:   append([]vfs.Change(nil), incoming.Changes...),
		}
	}
	merged := &vfs.ChangePage{
		Cursor:    incoming.Cursor,
		Truncated: existing.Truncated || incoming.Truncated,
		Changes:   make([]vfs.Change, 0, len(existing.Changes)+len(incoming.Changes)),
	}
	if strings.TrimSpace(merged.Cursor) == "" {
		merged.Cursor = existing.Cursor
	}
	seenIDs := make(map[int64]struct{}, len(existing.Changes))
	for _, ch := range existing.Changes {
		if ch.EventID > 0 {
			seenIDs[ch.EventID] = struct{}{}
		}
		merged.Changes = append(merged.Changes, ch)
	}
	for _, ch := range incoming.Changes {
		if ch.EventID > 0 {
			if _, dup := seenIDs[ch.EventID]; dup {
				continue
			}
			seenIDs[ch.EventID] = struct{}{}
		}
		merged.Changes = append(merged.Changes, ch)
	}
	return merged
}

func (d *lifeEventStrmDispatcher) Enqueue(taskIdxs []int) {
	d.EnqueueWithPage(taskIdxs, nil)
}

func (d *lifeEventStrmDispatcher) EnqueueWithPage(taskIdxs []int, page *vfs.ChangePage) {
	if d == nil || len(taskIdxs) == 0 {
		return
	}
	d.mu.Lock()
	if d.pending == nil {
		d.pending = make(map[int]struct{})
	}
	if d.pendingPages == nil {
		d.pendingPages = make(map[int]*vfs.ChangePage)
	}
	if d.pendingForcePoll == nil {
		d.pendingForcePoll = make(map[int]bool)
	}
	added := false
	for _, idx := range taskIdxs {
		if _, exists := d.pending[idx]; exists {
			if page == nil || page.Truncated {
				d.pendingForcePoll[idx] = true
				delete(d.pendingPages, idx)
			} else if !d.pendingForcePoll[idx] {
				d.pendingPages[idx] = mergePrefetchedChangePages(d.pendingPages[idx], page)
			}
			continue
		}
		d.pending[idx] = struct{}{}
		if page == nil || page.Truncated {
			d.pendingForcePoll[idx] = true
		} else {
			d.pendingPages[idx] = mergePrefetchedChangePages(nil, page)
		}
		d.order = append(d.order, idx)
		added = true
	}
	if !added || d.running {
		d.mu.Unlock()
		return
	}
	d.running = true
	d.mu.Unlock()

	go d.drain()
}

func (d *lifeEventStrmDispatcher) drain() {
	for {
		d.mu.Lock()
		if len(d.order) == 0 {
			d.running = false
			d.mu.Unlock()
			return
		}
		taskIdx := d.order[0]
		d.order = d.order[1:]
		delete(d.pending, taskIdx)
		var page *vfs.ChangePage
		if !d.pendingForcePoll[taskIdx] {
			page = d.pendingPages[taskIdx]
		}
		delete(d.pendingPages, taskIdx)
		delete(d.pendingForcePoll, taskIdx)
		runWithPage := d.runTaskWithPage
		runFn := d.runTask
		d.mu.Unlock()

		if runWithPage != nil {
			_ = runWithPage(context.Background(), taskIdx, page)
		} else if runFn != nil {
			_ = runFn(context.Background(), taskIdx)
		}
	}
}

var lifeEventDispatcher = newLifeEventStrmDispatcherWithPage(runQueuedIncrementalStrmTaskWithPage)

func recordLifeEventPollFailure(accountKey string, gen int64, err error) {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil || err == nil {
		return
	}
	now := time.Now()
	st, getErr := store.StrmLifeEvents.GetState(store.DB, accountKey)
	if getErr != nil || st == nil {
		st = &database.StrmLifeEventState{
			AccountKey:        accountKey,
			BindingGeneration: gen,
			InitMode:          "latest",
		}
	}
	st.BindingGeneration = gen
	st.LastPollAt = &now
	st.LastError = err.Error()
	st.ConsecutiveFailures++
	_ = store.StrmLifeEvents.UpsertState(store.DB, st)
}

func getStrmLifeEventsStatusHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}
	var states []database.StrmLifeEventState
	if store != nil && store.DB != nil && store.StrmLifeEvents != nil {
		states, _ = store.StrmLifeEvents.ListStates(store.DB)
	}
	c.JSON(http.StatusOK, gin.H{
		"enabled":                       cfg.Strm.LifeEvents.Enabled,
		"running":                       lifeEventPoller.IsRunning(),
		"poll_interval_seconds":         cfg.Strm.LifeEvents.EffectivePollIntervalSeconds(),
		"error_backoff_seconds":         cfg.Strm.LifeEvents.EffectiveErrorBackoffSeconds(),
		"init_mode":                     cfg.Strm.LifeEvents.EffectiveInitMode(),
		"binding_generation_high_water": currentBindingGenerationHighWater(),
		"accounts":                      states,
	})
}

func pollStrmLifeEventsNowHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	results := poll115LifeEventsOnce(ctx, cfg)
	c.JSON(http.StatusOK, gin.H{
		"message": "已完成 115 变动检查",
		"results": results,
	})
}

func resetStrmLifeEventsCursorHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.StrmLifeEvents == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	var req struct {
		AccountKey string `json:"account_key"`
	}
	_ = c.ShouldBindJSON(&req)
	accountKey := strings.TrimSpace(req.AccountKey)

	if accountKey != "" {
		gen := currentBindingGenerationForAccount(accountKey)
		if err := store.StrmLifeEvents.ResetCursorForGeneration(store.DB, accountKey, gen); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "重置监听起点失败: " + err.Error()})
			return
		}
		strmIncrementalTracker.InvalidateDriver(accountKey)
		hexlog.New("info", "strm", "strm.life_event_cursor_reset").
			Narrative("已重置 115 账号「%s」的变动监听起点为最新位置", accountKey).
			Group("变动监听", hexlog.F("账号", accountKey), hexlog.Mono("防串号版本", fmt.Sprintf("#%d", gen))).
			Emit(store)
		c.JSON(http.StatusOK, gin.H{"message": "已重置监听起点，下次检查将从当前最新动态开始"})
		return
	}

	states, _ := store.StrmLifeEvents.ListStates(store.DB)
	for _, st := range states {
		gen := currentBindingGenerationForAccount(st.AccountKey)
		_ = store.StrmLifeEvents.ResetCursorForGeneration(store.DB, st.AccountKey, gen)
		strmIncrementalTracker.InvalidateDriver(st.AccountKey)
	}
	hexlog.New("info", "strm", "strm.life_event_cursor_reset").
		Narrative("已重置全部 115 账号的变动监听起点为最新位置").
		Emit(store)
	c.JSON(http.StatusOK, gin.H{"message": "已重置全部账号的监听起点"})
}
