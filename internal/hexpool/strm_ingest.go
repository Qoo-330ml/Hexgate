package hexpool

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
	"gorm.io/gorm"
)

// StrmObservedFile carries cloud file metadata already fetched by a 115 STRM task run
// so HexPool can reuse it directly without re-scanning 115.
type StrmObservedFile struct {
	RemoteID string
	Path     string
	Name     string
	PickCode string
	Size     int64
	Sha1     string
}

// StrmSyncInput delivers the results of a completed 115 STRM task run to HexPool.
type StrmSyncInput struct {
	DriverName   string
	ScopePath    string
	Driver       RapidDriver // optional: used only for incremental GetFileInfo lookup when Size is missing
	FullScope    bool        // true when Added represents a full snapshot of ScopePath (pickcode full scan)
	Incremental  bool        // true when produced by STRM incremental sync or entry-level generation
	Added        []StrmObservedFile
	RemovedPaths []string
	RemovedSHA1s []string
}

func scopeSyncKey(driverName, scopePath string) string {
	return strings.ToLower(strings.TrimSpace(driverName)) + "\x00" + normalizeDirPath(scopePath)
}

func isPathInScope(filePath, scopePath string) bool {
	fp := normalizeDirPath(filePath)
	sp := normalizeDirPath(scopePath)
	if fp == "" || sp == "" {
		return false
	}
	if sp == "/" {
		return true
	}
	return fp == sp || strings.HasPrefix(fp, sp+"/")
}

func (m *Manager) markScopeSynced(driverName, scopePath string, at time.Time) {
	key := scopeSyncKey(driverName, scopePath)
	if key == "\x00" {
		return
	}
	if m.scopeSyncedAt == nil {
		m.scopeSyncedAt = make(map[string]time.Time)
	}
	m.scopeSyncedAt[key] = at
}

// scopeLastSyncedAt returns the most recent sync time covering (driverName, scopePath),
// including any ancestor scope on the same driver. Caller must hold m.syncMu.
func (m *Manager) scopeLastSyncedAt(driverName, scopePath string) time.Time {
	if len(m.scopeSyncedAt) == 0 {
		return time.Time{}
	}
	dn := strings.ToLower(strings.TrimSpace(driverName))
	sp := normalizeDirPath(scopePath)
	if sp == "" {
		return time.Time{}
	}
	var latest time.Time
	prefix := dn + "\x00"
	for k, ts := range m.scopeSyncedAt {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		syncedPath := strings.TrimPrefix(k, prefix)
		if isPathInScope(sp, syncedPath) && ts.After(latest) {
			latest = ts
		}
	}
	return latest
}

func (m *Manager) isScopeFresh(driverName, scopePath string, now time.Time, maxAge time.Duration) bool {
	last := m.scopeLastSyncedAt(driverName, scopePath)
	if last.IsZero() {
		return false
	}
	return now.Sub(last) < maxAge
}

func (m *Manager) pushPublishedItemsToGateway(
	ctx context.Context,
	cfg gcfg.HexPoolConfig,
	items []database.HexPoolPublishedFile,
	summary *PublishSyncSummary,
) error {
	if len(items) == 0 || !cfg.Enabled || strings.TrimSpace(cfg.PoolURL) == "" || strings.TrimSpace(cfg.NodeToken) == "" {
		return nil
	}
	gw := m.GatewayClient()
	for i := 0; i < len(items); i += hexpoolproto.MaxBatchSize {
		end := i + hexpoolproto.MaxBatchSize
		if end > len(items) {
			end = len(items)
		}
		batch := make([]hexpoolproto.ResourceMetadata, 0, end-i)
		for _, p := range items[i:end] {
			batch = append(batch, hexpoolproto.ResourceMetadata{
				SHA1:       p.SHA1,
				FileSize:   p.FileSize,
				FileName:   p.FileName,
				MediaType:  p.MediaType,
				TMDBID:     p.TMDBID,
				TMDBTitle:  p.TMDBTitle,
				TMDBYear:   p.TMDBYear,
				Season:     p.Season,
				Episode:    p.Episode,
				Quality:    p.Quality,
				Source:     p.Source,
				VideoCodec: p.VideoCodec,
			})
		}
		err := m.upsertChunkAdaptive(ctx, gw, batch, func(upserted, skipped int) {
			summary.Upserted += upserted
			summary.Skipped += skipped
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func prepareObservedVideo(
	driverName string,
	fullPath string,
	fileName string,
	fileSize int64,
	pickCode string,
	rawSHA1 string,
	publishOrigin string,
	now time.Time,
	filter *PublishFilter,
	summary *PublishSyncSummary,
) (database.HexPoolPublishedFile, bool) {
	cleanPath := normalizeDirPath(fullPath)
	name := strings.TrimSpace(fileName)
	if name == "" && cleanPath != "" {
		name = path.Base(cleanPath)
	}
	if !isShareableVideoFile(name) {
		summary.Skipped++
		return database.HexPoolPublishedFile{}, false
	}
	if fileSize <= 0 || strings.TrimSpace(pickCode) == "" {
		summary.Skipped++
		return database.HexPoolPublishedFile{}, false
	}
	shaNorm, err := hexpoolproto.ValidateSHA1(rawSHA1)
	if err != nil {
		summary.Skipped++
		return database.HexPoolPublishedFile{}, false
	}
	meta := inferVideoMetaFromPath(cleanPath, name)
	item := database.HexPoolPublishedFile{
		DriverName:    strings.TrimSpace(driverName),
		SHA1:          shaNorm,
		FileSize:      fileSize,
		FileName:      name,
		FilePath:      cleanPath,
		PickCode:      strings.TrimSpace(pickCode),
		MediaType:     meta.MediaType,
		TMDBTitle:     meta.Title,
		TMDBYear:      meta.Year,
		Season:        meta.Season,
		Episode:       meta.Episode,
		Quality:       meta.Quality,
		Source:        meta.Source,
		VideoCodec:    meta.VideoCodec,
		PublishOrigin: publishOrigin,
		PublishedAt:   now,
		Enabled:       true,
	}
	if filter != nil {
		filter.EnrichItem(&item)
		if !filter.AllowFile(cleanPath, name, fileSize, meta, item.TMDBID) {
			summary.Skipped++
			return database.HexPoolPublishedFile{}, false
		}
	}
	return item, true
}

func (m *Manager) upsertObservedVideoWithDB(
	db *gorm.DB,
	driverName string,
	fullPath string,
	fileName string,
	fileSize int64,
	pickCode string,
	rawSHA1 string,
	now time.Time,
	filter *PublishFilter,
	summary *PublishSyncSummary,
) (*database.HexPoolPublishedFile, bool) {
	item, ok := prepareObservedVideo(driverName, fullPath, fileName, fileSize, pickCode, rawSHA1, "strm", now, filter, summary)
	if !ok {
		return nil, false
	}
	if uerr := m.store.HexPool.UpsertPublished(db, &item); uerr != nil {
		summary.Skipped++
		return nil, false
	}
	if !item.Enabled {
		summary.Skipped++
		return nil, false
	}
	summary.Scanned++
	return &item, true
}

func (m *Manager) upsertObservedVideo(
	driverName string,
	fullPath string,
	fileName string,
	fileSize int64,
	pickCode string,
	rawSHA1 string,
	now time.Time,
	filter *PublishFilter,
	summary *PublishSyncSummary,
) (*database.HexPoolPublishedFile, bool) {
	return m.upsertObservedVideoWithDB(m.store.DB, driverName, fullPath, fileName, fileSize, pickCode, rawSHA1, now, filter, summary)
}

func isScopeAllowedByActiveStrmTasks(fullCfg *gcfg.Config, driverName, scopePath string) bool {
	if fullCfg == nil || len(fullCfg.Strm.Tasks) == 0 {
		return true
	}
	scopes := ResolveStrmShareScopes(fullCfg)
	if len(scopes) == 0 {
		return false
	}
	dn := strings.ToLower(strings.TrimSpace(driverName))
	for _, sc := range scopes {
		if !isPathInScope(scopePath, sc.Path) {
			continue
		}
		if dn == "" || strings.TrimSpace(sc.DriverName) == "" || strings.TrimSpace(sc.requestDriver) == "" {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(sc.DriverName), dn) ||
			strings.EqualFold(strings.TrimSpace(sc.requestDriver), dn) ||
			strings.EqualFold(gcfg.Strip115CookieAppSuffix(sc.DriverName), gcfg.Strip115CookieAppSuffix(dn)) {
			return true
		}
	}
	return false
}

// TriggerStrmSync delivers a completed 115 STRM task's observed files/deltas to HexPool
// asynchronously so HexPool reuses the STRM scan instead of re-scanning 115.
func (m *Manager) TriggerStrmSync(input StrmSyncInput) {
	cfg := m.currentConfig()
	if !cfg.Enabled || strings.TrimSpace(cfg.PoolURL) == "" || strings.TrimSpace(cfg.NodeToken) == "" {
		return
	}
	parentCtx := m.lifecycleContext()
	go func() {
		ctx, cancel := context.WithTimeout(parentCtx, 25*time.Minute)
		defer cancel()
		summary, err := m.IngestStrmSync(ctx, input)
		if m.logger != nil {
			scopeLabel := normalizeDirPath(input.ScopePath)
			if err != nil {
				m.logger.Warnf("[HexPool] 同步目录「%s」失败：%v", scopeLabel, err)
			} else if summary != nil && (summary.Scanned > 0 || summary.Pruned > 0 || summary.Upserted > 0 || summary.RemovedFromGateway > 0) {
				modeTag := "全量"
				if summary.Incremental {
					modeTag = "增量"
				}
				m.logger.Infof("[HexPool] %s同步完成（%s）：%s", modeTag, scopeLabel, formatPublishSyncSummary(summary))
			}
		}
	}()
}

func formatPublishSyncSummary(summary *PublishSyncSummary) string {
	if summary == nil {
		return "无变更"
	}
	parts := make([]string, 0, 4)
	if summary.Scanned > 0 {
		parts = append(parts, fmt.Sprintf("扫描 %d 条", summary.Scanned))
	}
	if summary.Pruned > 0 {
		parts = append(parts, fmt.Sprintf("清理失效 %d 条", summary.Pruned))
	}
	if summary.Upserted > 0 {
		parts = append(parts, fmt.Sprintf("上报网关 %d 条", summary.Upserted))
	}
	if summary.RemovedFromGateway > 0 {
		parts = append(parts, fmt.Sprintf("网关移除 %d 条", summary.RemovedFromGateway))
	}
	if len(parts) == 0 {
		return "无变更"
	}
	return strings.Join(parts, "、")
}

func canonicalize115DriverName(cfg *gcfg.Config, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if cfg != nil {
		if acc := cfg.FindLogicalAll115Account(trimmed); acc != nil && strings.TrimSpace(acc.Name) != "" {
			return strings.TrimSpace(acc.Name)
		}
	}
	if stripped := strings.TrimSpace(gcfg.Strip115CookieAppSuffix(trimmed)); stripped != "" {
		return stripped
	}
	return trimmed
}

// IngestStrmSync consumes file metadata already fetched by a 115 STRM run,
// updating local allowlist + gateway index with zero redundant full directory scans.
func (m *Manager) IngestStrmSync(ctx context.Context, input StrmSyncInput) (summary *PublishSyncSummary, retErr error) {
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil {
		return nil, fmt.Errorf("store unavailable")
	}
	fullCfg := m.currentFullConfig()
	cfg := gcfg.HexPoolConfig{}
	if fullCfg != nil {
		cfg = fullCfg.HexPool
	}
	if !cfg.Enabled || strings.TrimSpace(cfg.PoolURL) == "" || strings.TrimSpace(cfg.NodeToken) == "" {
		return nil, nil
	}

	scopePath := normalizeDirPath(input.ScopePath)
	driverName := canonicalize115DriverName(fullCfg, input.DriverName)
	if scopePath == "" {
		return nil, nil
	}
	if !isScopeAllowedByActiveStrmTasks(fullCfg, driverName, scopePath) {
		return &PublishSyncSummary{Incremental: !input.FullScope}, nil
	}
	filter := newPublishFilter(cfg, m.store.DB)
	if filter.ShouldExcludeDir(scopePath) {
		return &PublishSyncSummary{Incremental: !input.FullScope}, nil
	}

	// Non-pickcode full STRM run (e.g., ExportDirTree path-only mode) lacks SHA1/Size;
	// fall back to stale-scope sync so this path still gets indexed.
	if !input.FullScope && !input.Incremental {
		return m.SyncStaleScopes(ctx, 0)
	}

	m.syncMu.Lock()
	m.syncInProgress.Store(true)
	recordStatus := true
	defer func() {
		m.syncInProgress.Store(false)
		if recordStatus {
			m.recordSyncStatus(summary, retErr)
		}
		m.syncMu.Unlock()
	}()

	now := time.Now().UTC()
	summary = &PublishSyncSummary{Incremental: !input.FullScope}

	// Case 1: Full STRM snapshot (pickcode mode) — zero extra 115 API calls!
	if input.FullScope {
		seenSHA1s := make(map[string]struct{}, len(input.Added))
		upsertedItems := make([]database.HexPoolPublishedFile, 0, len(input.Added))
		batchBuf := make([]database.HexPoolPublishedFile, 0, upsertTxBatchSize)
		for start := 0; start < len(input.Added); start += upsertTxBatchSize {
			if err := ctx.Err(); err != nil {
				return summary, err
			}
			end := start + upsertTxBatchSize
			if end > len(input.Added) {
				end = len(input.Added)
			}
			batchBuf = batchBuf[:0]
			for _, obs := range input.Added[start:end] {
				fullPath := normalizeDirPath(obs.Path)
				if fullPath == "" || !isPathInScope(fullPath, scopePath) {
					continue
				}
				if item, ok := prepareObservedVideo(driverName, fullPath, obs.Name, obs.Size, obs.PickCode, obs.Sha1, "strm", now, filter, summary); ok {
					batchBuf = append(batchBuf, item)
				}
			}
			if len(batchBuf) == 0 {
				continue
			}
			persisted, err := m.store.HexPool.UpsertPublishedBatch(m.store.DB, batchBuf)
			if err != nil {
				return summary, err
			}
			for _, item := range persisted {
				if !item.Enabled {
					summary.Skipped++
					continue
				}
				summary.Scanned++
				if _, dup := seenSHA1s[item.SHA1]; !dup {
					seenSHA1s[item.SHA1] = struct{}{}
					upsertedItems = append(upsertedItems, item)
				}
			}
		}

		// Prune stale allowlist entries strictly within (driverName, scopePath).
		existing, err := m.store.HexPool.ListEnabledPublishedByOrigins(m.store.DB, driverName, nil)
		if err != nil {
			return summary, err
		}
		scopedRows := make([]database.HexPoolPublishedFile, 0)
		for _, row := range existing {
			if isPathInScope(row.FilePath, scopePath) {
				scopedRows = append(scopedRows, row)
			}
		}
		if err := m.prunePublishedRows(ctx, cfg, scopedRows, seenSHA1s, summary); err != nil {
			return summary, err
		}
		if err := m.pushPublishedItemsToGateway(ctx, cfg, upsertedItems, summary); err != nil {
			return summary, err
		}

		m.markScopeSynced(driverName, scopePath, now)
		summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
		return summary, nil
	}

	// Case 2: Incremental STRM sync / entry-level generation.
	wasSyncedBefore := !m.scopeLastSyncedAt(driverName, scopePath).IsZero()

	// Fast path: 0 changes observed by STRM incremental check.
	if len(input.Added) == 0 && len(input.RemovedPaths) == 0 && len(input.RemovedSHA1s) == 0 {
		if wasSyncedBefore {
			m.markScopeSynced(driverName, scopePath, now)
			recordStatus = false
			summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
			return summary, nil
		}
		// Scope was never synced into HexPool yet (e.g., HexPool enabled after STRM built its baseline):
		// bootstrap just this scope once so subsequent 0-change ticks cost 0 requests.
		if err := m.scanAndReconcileSingleScopeLocked(ctx, cfg, input.Driver, driverName, scopePath, now, filter, summary); err != nil {
			return summary, err
		}
		summary.Incremental = false
		summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
		return summary, nil
	}

	// Process additions first so moved/renamed files update FilePath and keep their SHA1 alive.
	addedSHA1s := make(map[string]struct{}, len(input.Added))
	changedItems := make([]database.HexPoolPublishedFile, 0, len(input.Added))
	var needLookup []StrmObservedFile

	for _, obs := range input.Added {
		fullPath := normalizeDirPath(obs.Path)
		if fullPath == "" || !isPathInScope(fullPath, scopePath) {
			continue
		}
		name := strings.TrimSpace(obs.Name)
		if name == "" {
			name = path.Base(fullPath)
		}
		if !isShareableVideoFile(name) {
			continue
		}
		if obs.Size > 0 && strings.TrimSpace(obs.PickCode) != "" {
			if _, serr := hexpoolproto.ValidateSHA1(obs.Sha1); serr == nil {
				if item, ok := m.upsertObservedVideo(driverName, fullPath, name, obs.Size, obs.PickCode, obs.Sha1, now, filter, summary); ok {
					addedSHA1s[item.SHA1] = struct{}{}
					changedItems = append(changedItems, *item)
				}
				continue
			}
		}
		obs.Path = fullPath
		obs.Name = name
		needLookup = append(needLookup, obs)
	}

	if len(needLookup) > 0 {
		if len(needLookup) > maxIncrementalFileInfoLookups {
			// Too many individual GetFileInfo calls; a single flat scan of this scope is cheaper.
			if err := m.scanAndReconcileSingleScopeLocked(ctx, cfg, input.Driver, driverName, scopePath, now, filter, summary); err != nil {
				return summary, err
			}
			summary.Incremental = false
			summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
			return summary, nil
		}

		drv := input.Driver
		resolvedName := driverName
		if drv == nil && m.driverProvider != nil {
			if d, rn, err := m.driverProvider(driverName); err == nil && d != nil {
				drv = d
				if strings.TrimSpace(rn) != "" {
					resolvedName = strings.TrimSpace(rn)
				}
			}
		}
		if drv == nil {
			return summary, fmt.Errorf("未找到 115 驱动 (%s)，无法补全增量文件元数据", driverName)
		}

		bgCtx := vfs.WithBackgroundPriority(ctx)
		fetcher, hasFetcher := drv.(FileInfoFetcher)
		for _, obs := range needLookup {
			var info *vfs.File
			var ferr error
			if hasFetcher && strings.TrimSpace(obs.RemoteID) != "" {
				info, ferr = fetcher.GetFileInfo(bgCtx, obs.RemoteID)
			} else {
				info, ferr = drv.GetFileByPathFresh(bgCtx, obs.Path)
			}
			if ferr != nil {
				if vfs.ShouldAbortFallback(ferr) {
					return summary, ferr
				}
				summary.Skipped++
				continue
			}
			if info == nil || info.IsDir() || info.Size <= 0 {
				summary.Skipped++
				continue
			}
			pickCode := strings.TrimSpace(firstNonEmpty(info.PickCode, obs.PickCode))
			rawSHA1 := firstNonEmpty(info.Sha1, obs.Sha1)
			fileName := firstNonEmpty(info.Name, obs.Name)
			fullPath := normalizeDirPath(path.Join(path.Dir(obs.Path), fileName))
			if item, ok := m.upsertObservedVideo(resolvedName, fullPath, fileName, info.Size, pickCode, rawSHA1, now, filter, summary); ok {
				addedSHA1s[item.SHA1] = struct{}{}
				changedItems = append(changedItems, *item)
			}
		}
	}

	// Process removals (by path and/or SHA1), excluding any SHA1 that was just upserted/moved within scope.
	if len(input.RemovedPaths) > 0 || len(input.RemovedSHA1s) > 0 {
		removedPathSet := make(map[string]struct{}, len(input.RemovedPaths))
		removedPathList := make([]string, 0, len(input.RemovedPaths))
		for _, p := range input.RemovedPaths {
			if np := normalizeDirPath(p); np != "" {
				if _, exists := removedPathSet[np]; !exists {
					removedPathSet[np] = struct{}{}
					removedPathList = append(removedPathList, np)
				}
			}
		}
		removedSHA1Set := make(map[string]struct{}, len(input.RemovedSHA1s))
		removedSHA1List := make([]string, 0, len(input.RemovedSHA1s))
		for _, s := range input.RemovedSHA1s {
			if norm, serr := hexpoolproto.ValidateSHA1(s); serr == nil {
				if _, exists := removedSHA1Set[norm]; !exists {
					removedSHA1Set[norm] = struct{}{}
					removedSHA1List = append(removedSHA1List, norm)
				}
			}
		}

		existing, err := m.store.HexPool.ListEnabledPublishedByPathsOrSHA1s(m.store.DB, driverName, removedPathList, removedSHA1List)
		if err != nil {
			return summary, err
		}
		toPrune := make([]database.HexPoolPublishedFile, 0)
		for _, row := range existing {
			shaNorm := strings.ToUpper(strings.TrimSpace(row.SHA1))
			if _, kept := addedSHA1s[shaNorm]; kept {
				continue
			}
			_, matchPath := removedPathSet[normalizeDirPath(row.FilePath)]
			_, matchSHA := removedSHA1Set[shaNorm]
			if matchPath || matchSHA {
				toPrune = append(toPrune, row)
			}
		}
		if err := m.prunePublishedRows(ctx, cfg, toPrune, addedSHA1s, summary); err != nil {
			return summary, err
		}
	}

	if err := m.pushPublishedItemsToGateway(ctx, cfg, changedItems, summary); err != nil {
		return summary, err
	}
	if wasSyncedBefore {
		m.markScopeSynced(driverName, scopePath, now)
	}
	summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
	return summary, nil
}

// scanAndReconcileSingleScopeLocked scans one 115 scope path, prunes stale rows strictly inside it,
// and pushes discovered items to the gateway. Caller must hold m.syncMu.
func (m *Manager) scanAndReconcileSingleScopeLocked(
	ctx context.Context,
	cfg gcfg.HexPoolConfig,
	drv RapidDriver,
	driverName string,
	scopePath string,
	now time.Time,
	filter *PublishFilter,
	summary *PublishSyncSummary,
) error {
	resolvedName := strings.TrimSpace(driverName)
	if drv == nil {
		if m.driverProvider == nil {
			return fmt.Errorf("未配置 115 驱动提供器，无法扫描共享目录")
		}
		d, rn, err := m.driverProvider(resolvedName)
		if err != nil {
			return err
		}
		if d == nil {
			return fmt.Errorf("获取 115 驱动失败 (%s): 返回空驱动实例", resolvedName)
		}
		drv = d
		if strings.TrimSpace(rn) != "" {
			resolvedName = strings.TrimSpace(rn)
		}
	}

	seenSHA1s := make(map[string]struct{})
	var scannedItems []database.HexPoolPublishedFile
	truncated, err := m.scan115PathRecursive(ctx, drv, resolvedName, scopePath, "strm", now, filter, summary, seenSHA1s, nil, &scannedItems)
	if err != nil {
		return err
	}
	if truncated {
		summary.Truncated = true
	} else {
		existing, lerr := m.store.HexPool.ListEnabledPublishedByOrigins(m.store.DB, resolvedName, nil)
		if lerr != nil {
			return lerr
		}
		scopedRows := make([]database.HexPoolPublishedFile, 0)
		for _, row := range existing {
			if isPathInScope(row.FilePath, scopePath) {
				scopedRows = append(scopedRows, row)
			}
		}
		if perr := m.prunePublishedRows(ctx, cfg, scopedRows, seenSHA1s, summary); perr != nil {
			return perr
		}
	}
	if err := m.pushPublishedItemsToGateway(ctx, cfg, scannedItems, summary); err != nil {
		return err
	}
	m.markScopeSynced(resolvedName, scopePath, now)
	return nil
}

const (
	defaultHexPoolStaleScopeInterval = 72 * time.Hour
	defaultStartupSyncMinAge         = 6 * time.Hour
)

// SyncStaleScopes is the low-frequency fallback reconciler.
// It prunes files outside current STRM scopes / removed drivers, and ONLY scans 115 scopes
// that have not been refreshed by a STRM task within staleAfter (default 72h).
// After restarts, when in-memory freshness timestamps are empty, it seeds per-scope freshness
// from the latest local PublishedAt/UpdatedAt in SQLite to avoid redundant full scans.
func (m *Manager) SyncStaleScopes(ctx context.Context, staleAfter time.Duration) (summary *PublishSyncSummary, retErr error) {
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil {
		return nil, fmt.Errorf("store unavailable")
	}
	if staleAfter <= 0 {
		if m.fullReconcileInterval > 0 {
			staleAfter = m.fullReconcileInterval
		} else {
			staleAfter = defaultHexPoolStaleScopeInterval
		}
	}

	m.syncMu.Lock()
	m.syncInProgress.Store(true)
	didWork := false
	defer func() {
		m.syncInProgress.Store(false)
		if didWork || retErr != nil {
			m.recordSyncStatus(summary, retErr)
		}
		m.syncMu.Unlock()
	}()

	fullCfg := m.currentFullConfig()
	cfg := gcfg.HexPoolConfig{}
	if fullCfg != nil {
		cfg = fullCfg.HexPool
	}
	summary = &PublishSyncSummary{Incremental: true}
	syncStart := time.Now()
	now := syncStart.UTC()
	filter := newPublishFilter(cfg, m.store.DB)

	scopes := ResolveStrmShareScopes(fullCfg)
	if len(scopes) == 0 {
		m.resetDirSyncState()
		m.scopeSyncedAt = nil
		if err := m.reconcileStalePublished(ctx, cfg, "", nil, map[string]struct{}{}, summary); err != nil {
			return summary, err
		}
		if summary.Pruned > 0 {
			didWork = true
		}
		summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
		return summary, nil
	}

	if m.driverProvider == nil {
		return summary, fmt.Errorf("未配置 115 驱动提供器，无法扫描 STRM 共享目录")
	}

	type driverGroup struct {
		resolvedName string
		drv          RapidDriver
		paths        []string
	}
	type cachedDriver struct {
		drv          RapidDriver
		resolvedName string
	}
	reqCache := make(map[string]cachedDriver)
	groupsByName := make(map[string]*driverGroup)

	for _, sc := range scopes {
		reqKey := sc.requestDriver
		cached, ok := reqCache[reqKey]
		if !ok {
			drv, resolvedName, err := m.driverProvider(reqKey)
			if err != nil {
				return summary, fmt.Errorf("获取 115 驱动失败 (%s): %w", firstNonEmpty(sc.DriverName, "默认主 115 账号"), err)
			}
			if drv == nil {
				return summary, fmt.Errorf("获取 115 驱动失败 (%s): 返回空驱动实例", firstNonEmpty(sc.DriverName, "默认主 115 账号"))
			}
			resolvedName = canonicalize115DriverName(fullCfg, resolvedName)
			if resolvedName == "" {
				resolvedName = canonicalize115DriverName(fullCfg, sc.DriverName)
			}
			cached = cachedDriver{drv: drv, resolvedName: resolvedName}
			reqCache[reqKey] = cached
		}
		grp, exists := groupsByName[cached.resolvedName]
		if !exists {
			grp = &driverGroup{
				resolvedName: cached.resolvedName,
				drv:          cached.drv,
			}
			groupsByName[cached.resolvedName] = grp
		}
		grp.paths = append(grp.paths, sc.Path)
	}

	driverNames := make([]string, 0, len(groupsByName))
	for dn := range groupsByName {
		driverNames = append(driverNames, dn)
	}
	sort.Strings(driverNames)

	anyScanned := false
	scannedPushSeen := make(map[string]struct{})
	var scannedPushItems []database.HexPoolPublishedFile
	for _, resolvedName := range driverNames {
		grp := groupsByName[resolvedName]
		validDirs := collapseNestedPaths(grp.paths)
		if len(validDirs) == 0 {
			continue
		}

		// Always prune enabled rows on this driver that fell outside all configured STRM scopes.
		existing, err := m.store.HexPool.ListEnabledPublishedByOrigins(m.store.DB, resolvedName, nil)
		if err != nil {
			return summary, err
		}
		outOfScope := make([]database.HexPoolPublishedFile, 0)
		keptExisting := make([]database.HexPoolPublishedFile, 0, len(existing))
		dbLatestByDir := make(map[string]time.Time, len(validDirs))
		for _, row := range existing {
			inAny := false
			rowTS := row.PublishedAt
			if row.UpdatedAt.After(rowTS) {
				rowTS = row.UpdatedAt
			}
			for _, dirPath := range validDirs {
				if isPathInScope(row.FilePath, dirPath) {
					inAny = true
					if !rowTS.IsZero() && rowTS.After(dbLatestByDir[dirPath]) {
						dbLatestByDir[dirPath] = rowTS
					}
				}
			}
			if !inAny || !filter.AllowPublishedRow(row) {
				outOfScope = append(outOfScope, row)
			} else {
				keptExisting = append(keptExisting, row)
			}
		}
		if len(outOfScope) > 0 {
			if err := m.prunePublishedRows(ctx, cfg, outOfScope, nil, summary); err != nil {
				return summary, err
			}
			didWork = true
		}

		staleDirs := make([]string, 0, len(validDirs))
		for _, dirPath := range validDirs {
			if m.scopeLastSyncedAt(resolvedName, dirPath).IsZero() {
				if dbTS := dbLatestByDir[dirPath]; !dbTS.IsZero() {
					m.markScopeSynced(resolvedName, dirPath, dbTS)
				}
			}
			if !m.isScopeFresh(resolvedName, dirPath, now, staleAfter) {
				staleDirs = append(staleDirs, dirPath)
			}
		}
		if len(staleDirs) == 0 {
			continue
		}

		didWork = true
		anyScanned = true
		summary.Incremental = false

		// 先扫描该驱动下全部过期目录并汇总 driverSeenSHA1s，再对未截断目录执行 prune，
		// 避免同一网盘内文件跨目录移动（从过期目录 B 移到过期目录 A）时被旧快照误删或本地禁享/网关脱同步。
		driverSeenSHA1s := make(map[string]struct{})
		nonTruncatedDirs := make([]string, 0, len(staleDirs))
		for _, dirPath := range staleDirs {
			var dirItems []database.HexPoolPublishedFile
			dirSummary := &PublishSyncSummary{}
			trunc, serr := m.scan115PathRecursive(ctx, grp.drv, resolvedName, dirPath, "strm", now, filter, dirSummary, driverSeenSHA1s, nil, &dirItems)
			summary.Scanned += dirSummary.Scanned
			summary.Skipped += dirSummary.Skipped
			if serr != nil {
				return summary, serr
			}
			for _, item := range dirItems {
				if _, dup := scannedPushSeen[item.SHA1]; !dup {
					scannedPushSeen[item.SHA1] = struct{}{}
					scannedPushItems = append(scannedPushItems, item)
				}
			}
			if trunc {
				summary.Truncated = true
				m.markScopeSynced(resolvedName, dirPath, now)
			} else {
				nonTruncatedDirs = append(nonTruncatedDirs, dirPath)
			}
		}

		for _, dirPath := range nonTruncatedDirs {
			// 复用本次已加载的 keptExisting 过滤本目录存量行，并用 driverSeenSHA1s 豁免跨目录移入同盘其他目录的文件。
			scopedRows := make([]database.HexPoolPublishedFile, 0)
			for _, row := range keptExisting {
				if isPathInScope(row.FilePath, dirPath) {
					scopedRows = append(scopedRows, row)
				}
			}
			if len(scopedRows) > 0 {
				gwCtx, gwCancel := m.deriveGatewayPhaseContext(ctx, syncStart)
				err := m.prunePublishedRows(gwCtx, cfg, scopedRows, driverSeenSHA1s, summary)
				gwCancel()
				if err != nil {
					return summary, err
				}
			}
			m.markScopeSynced(resolvedName, dirPath, now)
		}
	}

	gwCtx, gwCancel := m.deriveGatewayPhaseContext(ctx, syncStart)
	defer gwCancel()
	if err := m.reconcileRemovedDrivers(gwCtx, cfg, driverNames, summary); err != nil {
		return summary, err
	}
	if summary.Pruned > 0 {
		didWork = true
	}

	if anyScanned && len(scannedPushItems) > 0 {
		if err := m.pushPublishedItemsToGateway(gwCtx, cfg, scannedPushItems, summary); err != nil {
			return summary, err
		}
	}
	summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
	return summary, nil
}
