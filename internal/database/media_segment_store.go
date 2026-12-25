package database

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type MediaSegmentQuery struct {
	Status string
	Query  string
	Limit  int
	Offset int
}

type MediaSegmentStats struct {
	TotalSegments int64 `json:"total_segments"`
	OKCount       int64 `json:"ok_count"`
	MissingCount  int64 `json:"missing_count"`
	AnomalyCount  int64 `json:"anomaly_count"`
	ManualMarks   int64 `json:"manual_marks"`
	PendingQueue  int64 `json:"pending_queue"`
}

const (
	mediaSegmentItemCacheMax              = 4096
	mediaSegmentItemHitTTL                = 30 * time.Second
	mediaSegmentItemMissTTL               = 3 * time.Second
	mediaSegmentSeasonMarksTTL            = 15 * time.Second
	mediaSegmentCircuitStateTTL           = 3 * time.Second
	mediaSegmentCrossProcessCheckInterval = 1 * time.Second
	mediaSegmentBatchQueryChunk           = 400
)

type cachedMediaItemSegments struct {
	db        *gorm.DB
	rows      []MediaSegment
	expiresAt time.Time
}

type cachedMediaCircuitState struct {
	db        *gorm.DB
	state     *SegmentSourceCircuitState
	expiresAt time.Time
}

type MediaSegmentStore struct {
	itemMu    sync.RWMutex
	itemCache map[string]cachedMediaItemSegments

	marksMu        sync.RWMutex
	marksDB        *gorm.DB
	marksLoaded    bool
	marksExpiresAt time.Time
	marks          []MediaSeasonIntroMark

	circuitMu    sync.RWMutex
	circuitCache map[string]cachedMediaCircuitState

	lastVersionCheckNano atomic.Int64
	versionMu            sync.Mutex
	versionDB            *gorm.DB
	versionValue         int64
	versionCheckedAt     time.Time
}

// syncExternalWrites 周期性检查 SQLite PRAGMA data_version，感知另一进程（如 server 与 caddy/redir302）
// 写入的手工片头标记或熔断状态，并在检测到跨进程写变更时立即清空本进程内存缓存。
func (s *MediaSegmentStore) syncExternalWrites(db *gorm.DB, now time.Time) {
	if s == nil || db == nil {
		return
	}
	nowNano := now.UnixNano()
	if last := s.lastVersionCheckNano.Load(); last > 0 && nowNano-last < int64(mediaSegmentCrossProcessCheckInterval) {
		return
	}
	s.versionMu.Lock()
	defer s.versionMu.Unlock()
	if s.versionDB == db && !s.versionCheckedAt.IsZero() && now.Sub(s.versionCheckedAt) < mediaSegmentCrossProcessCheckInterval {
		return
	}
	var dv int64
	if err := db.Raw("PRAGMA data_version").Scan(&dv).Error; err != nil {
		return
	}
	changed := s.versionDB == db && s.versionValue != 0 && dv != 0 && dv != s.versionValue
	s.versionDB = db
	s.versionValue = dv
	s.versionCheckedAt = now
	s.lastVersionCheckNano.Store(nowNano)
	if changed {
		s.itemMu.Lock()
		clear(s.itemCache)
		s.itemMu.Unlock()
		s.marksMu.Lock()
		s.marksLoaded = false
		s.marks = nil
		s.marksDB = nil
		s.marksMu.Unlock()
		s.circuitMu.Lock()
		clear(s.circuitCache)
		s.circuitMu.Unlock()
	}
}

func NewMediaSegmentStore() *MediaSegmentStore {
	return &MediaSegmentStore{
		itemCache:    make(map[string]cachedMediaItemSegments, 256),
		circuitCache: make(map[string]cachedMediaCircuitState, 4),
	}
}

func (s *MediaSegmentStore) InvalidateItemCache(itemID string) {
	if s == nil {
		return
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return
	}
	s.itemMu.Lock()
	if s.itemCache != nil {
		delete(s.itemCache, itemID)
	}
	s.itemMu.Unlock()
}

func (s *MediaSegmentStore) InvalidateSeasonMarksCache() {
	if s == nil {
		return
	}
	s.marksMu.Lock()
	s.marksLoaded = false
	s.marks = nil
	s.marksDB = nil
	s.marksMu.Unlock()
}

func (s *MediaSegmentStore) putItemCacheLocked(db *gorm.DB, itemID string, rows []MediaSegment, now time.Time) {
	if s.itemCache == nil {
		s.itemCache = make(map[string]cachedMediaItemSegments, 256)
	}
	if _, exists := s.itemCache[itemID]; !exists && len(s.itemCache) >= mediaSegmentItemCacheMax {
		for k, entry := range s.itemCache {
			if !now.Before(entry.expiresAt) {
				delete(s.itemCache, k)
			}
		}
		if len(s.itemCache) >= mediaSegmentItemCacheMax {
			evictTarget := mediaSegmentItemCacheMax / 10
			if evictTarget < 1 {
				evictTarget = 1
			}
			for k := range s.itemCache {
				delete(s.itemCache, k)
				evictTarget--
				if evictTarget <= 0 {
					break
				}
			}
		}
	}
	ttl := mediaSegmentItemMissTTL
	var cp []MediaSegment
	if len(rows) > 0 {
		ttl = mediaSegmentItemHitTTL
		cp = make([]MediaSegment, len(rows))
		copy(cp, rows)
	}
	s.itemCache[itemID] = cachedMediaItemSegments{
		db:        db,
		rows:      cp,
		expiresAt: now.Add(ttl),
	}
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func cloneCircuitState(st *SegmentSourceCircuitState) *SegmentSourceCircuitState {
	if st == nil {
		return nil
	}
	cp := *st
	cp.OpenUntil = cloneTimePtr(st.OpenUntil)
	cp.LastFailureAt = cloneTimePtr(st.LastFailureAt)
	cp.LastSuccessAt = cloneTimePtr(st.LastSuccessAt)
	return &cp
}

func (s *MediaSegmentStore) UpsertSegment(db *gorm.DB, seg *MediaSegment) error {
	if db == nil || seg == nil {
		return nil
	}
	seg.ItemID = strings.TrimSpace(seg.ItemID)
	seg.SegmentType = strings.ToLower(strings.TrimSpace(seg.SegmentType))
	if seg.ItemID == "" || seg.SegmentType == "" {
		return errors.New("item_id and segment_type are required")
	}
	if seg.CheckedAt.IsZero() {
		seg.CheckedAt = time.Now()
	}
	err := db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "item_id"}, {Name: "segment_type"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"series_id", "series_key", "series_name", "episode_name",
			"imdb_id", "tmdb_id", "season_number", "episode_number",
			"start_ms", "end_ms", "source", "confidence",
			"status", "anomaly_reason", "checked_at", "updated_at",
		}),
	}).Create(seg).Error
	if err == nil {
		s.InvalidateItemCache(seg.ItemID)
	}
	return err
}

func (s *MediaSegmentStore) ReplaceItemSegments(db *gorm.DB, itemID string, segments []MediaSegment) error {
	if db == nil {
		return nil
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("item_id = ?", itemID).Delete(&MediaSegment{}).Error; err != nil {
			return err
		}
		for i := range segments {
			seg := segments[i]
			seg.ID = 0
			seg.ItemID = itemID
			seg.SegmentType = strings.ToLower(strings.TrimSpace(seg.SegmentType))
			if seg.CheckedAt.IsZero() {
				seg.CheckedAt = time.Now()
			}
			if err := tx.Create(&seg).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.InvalidateItemCache(itemID)
	}
	return err
}

func (s *MediaSegmentStore) ListByItemID(db *gorm.DB, itemID string) ([]MediaSegment, error) {
	if db == nil {
		return nil, nil
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, nil
	}
	now := time.Now()
	s.syncExternalWrites(db, now)
	s.itemMu.RLock()
	if entry, ok := s.itemCache[itemID]; ok && entry.db == db && now.Before(entry.expiresAt) {
		var out []MediaSegment
		if len(entry.rows) > 0 {
			out = make([]MediaSegment, len(entry.rows))
			copy(out, entry.rows)
		}
		s.itemMu.RUnlock()
		return out, nil
	}
	s.itemMu.RUnlock()

	var rows []MediaSegment
	err := db.Where("item_id = ?", itemID).
		Order("start_ms ASC, id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}

	s.itemMu.Lock()
	s.putItemCacheLocked(db, itemID, rows, now)
	s.itemMu.Unlock()
	return rows, nil
}

// ListByItemIDs 批量读取多个条目的缓存分段，优先命中内存缓存，仅对未命中条目发起分块 IN 查询并回填缓存。
func (s *MediaSegmentStore) ListByItemIDs(db *gorm.DB, itemIDs []string) (map[string][]MediaSegment, error) {
	result := make(map[string][]MediaSegment, len(itemIDs))
	if db == nil || len(itemIDs) == 0 {
		return result, nil
	}

	now := time.Now()
	s.syncExternalWrites(db, now)
	missing := make([]string, 0, len(itemIDs))
	seen := make(map[string]struct{}, len(itemIDs))

	s.itemMu.RLock()
	for _, rawID := range itemIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if entry, ok := s.itemCache[id]; ok && entry.db == db && now.Before(entry.expiresAt) {
			if len(entry.rows) > 0 {
				cp := make([]MediaSegment, len(entry.rows))
				copy(cp, entry.rows)
				result[id] = cp
			}
			continue
		}
		missing = append(missing, id)
	}
	s.itemMu.RUnlock()

	if len(missing) == 0 {
		return result, nil
	}

	fetched := make(map[string][]MediaSegment, len(missing))
	for start := 0; start < len(missing); start += mediaSegmentBatchQueryChunk {
		end := start + mediaSegmentBatchQueryChunk
		if end > len(missing) {
			end = len(missing)
		}
		var rows []MediaSegment
		if err := db.Where("item_id IN ?", missing[start:end]).
			Order("item_id ASC, start_ms ASC, id ASC").
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			fetched[row.ItemID] = append(fetched[row.ItemID], row)
		}
	}

	fillNow := time.Now()
	s.itemMu.Lock()
	for _, id := range missing {
		rows := fetched[id]
		s.putItemCacheLocked(db, id, rows, fillNow)
		if len(rows) > 0 {
			result[id] = rows
		}
	}
	s.itemMu.Unlock()
	return result, nil
}

func (s *MediaSegmentStore) ListSegments(db *gorm.DB, q MediaSegmentQuery) ([]MediaSegment, int64, error) {
	if db == nil {
		return nil, 0, nil
	}
	tx := db.Model(&MediaSegment{})
	if status := strings.ToLower(strings.TrimSpace(q.Status)); status != "" && status != "all" {
		tx = tx.Where("status = ?", status)
	}
	if needle := strings.TrimSpace(q.Query); needle != "" {
		like := "%" + needle + "%"
		tx = tx.Where("series_name LIKE ? OR episode_name LIKE ? OR item_id LIKE ? OR series_key LIKE ? OR imdb_id LIKE ?", like, like, like, like, like)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	var rows []MediaSegment
	err := tx.Order("updated_at DESC, id DESC").Limit(limit).Offset(offset).Find(&rows).Error
	return rows, total, err
}

func (s *MediaSegmentStore) ListAnomalyItemIDs(db *gorm.DB, limit int) ([]MediaSegment, error) {
	if db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var rows []MediaSegment
	err := db.Where("status = ?", "anomaly").Order("updated_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

func (s *MediaSegmentStore) ListMissingItemIDs(db *gorm.DB, limit int) ([]MediaSegment, error) {
	if db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var rows []MediaSegment
	err := db.Where("status = ?", "missing").Order("updated_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

func (s *MediaSegmentStore) RecoverStaleProcessingBackfill(db *gorm.DB, olderThan time.Time) error {
	if db == nil {
		return nil
	}
	return db.Model(&SegmentBackfillQueue{}).
		Where("status = ? AND updated_at < ?", "processing", olderThan).
		Updates(map[string]any{
			"status":        "pending",
			"next_retry_at": time.Now(),
			"updated_at":    time.Now(),
		}).Error
}

func (s *MediaSegmentStore) Stats(db *gorm.DB) (MediaSegmentStats, error) {
	var st MediaSegmentStats
	if db == nil {
		return st, nil
	}
	var agg struct {
		Total   int64
		OK      int64
		Missing int64
		Anomaly int64
	}
	_ = db.Model(&MediaSegment{}).
		Select(
			"COUNT(*) AS total, " +
				"COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0) AS ok, " +
				"COALESCE(SUM(CASE WHEN status = 'missing' THEN 1 ELSE 0 END), 0) AS missing, " +
				"COALESCE(SUM(CASE WHEN status = 'anomaly' THEN 1 ELSE 0 END), 0) AS anomaly",
		).
		Scan(&agg).Error
	st.TotalSegments = agg.Total
	st.OKCount = agg.OK
	st.MissingCount = agg.Missing
	st.AnomalyCount = agg.Anomaly
	_ = db.Model(&MediaSeasonIntroMark{}).Count(&st.ManualMarks).Error
	_ = db.Model(&SegmentBackfillQueue{}).Where("status IN ?", []string{"pending", "processing"}).Count(&st.PendingQueue).Error
	return st, nil
}

// --- Manual Season Intro Marks ---

func (s *MediaSegmentStore) UpsertSeasonIntroMark(db *gorm.DB, mark *MediaSeasonIntroMark) error {
	if db == nil || mark == nil {
		return nil
	}
	mark.SeriesKey = strings.TrimSpace(mark.SeriesKey)
	if mark.SeriesKey == "" && mark.TMDBID > 0 {
		mark.SeriesKey = "tmdb:" + intToStr(mark.TMDBID)
	}
	if mark.SeriesKey == "" {
		return errors.New("series_key or tmdb_id is required")
	}
	if mark.FromEpisode <= 0 {
		mark.FromEpisode = 1
	}
	if mark.IntroStartMs < 0 {
		mark.IntroStartMs = 0
	}
	if mark.IntroEndMs <= mark.IntroStartMs {
		return errors.New("intro_end_ms must be greater than intro_start_ms")
	}
	err := db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "series_key"}, {Name: "season_number"}, {Name: "from_episode"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"series_name", "tmdb_id", "intro_start_ms", "intro_end_ms", "note", "updated_at",
		}),
	}).Create(mark).Error
	if err == nil {
		s.InvalidateSeasonMarksCache()
	}
	return err
}

func (s *MediaSegmentStore) ListSeasonIntroMarks(db *gorm.DB) ([]MediaSeasonIntroMark, error) {
	if db == nil {
		return nil, nil
	}
	var rows []MediaSeasonIntroMark
	err := db.Order("updated_at DESC, season_number ASC, from_episode ASC").Find(&rows).Error
	return rows, err
}

func (s *MediaSegmentStore) getCachedSeasonIntroMarks(db *gorm.DB) ([]MediaSeasonIntroMark, error) {
	now := time.Now()
	s.syncExternalWrites(db, now)
	s.marksMu.RLock()
	if s.marksLoaded && s.marksDB == db && now.Before(s.marksExpiresAt) {
		rows := s.marks
		s.marksMu.RUnlock()
		return rows, nil
	}
	s.marksMu.RUnlock()

	rows, err := s.ListSeasonIntroMarks(db)
	if err != nil {
		return nil, err
	}
	s.marksMu.Lock()
	s.marksDB = db
	s.marks = rows
	s.marksLoaded = true
	s.marksExpiresAt = time.Now().Add(mediaSegmentSeasonMarksTTL)
	s.marksMu.Unlock()
	return rows, nil
}

func (s *MediaSegmentStore) DeleteSeasonIntroMark(db *gorm.DB, id uint) error {
	if db == nil || id == 0 {
		return nil
	}
	err := db.Where("id = ?", id).Delete(&MediaSeasonIntroMark{}).Error
	if err == nil {
		s.InvalidateSeasonMarksCache()
	}
	return err
}

// MatchSeasonIntroMark 返回给定剧集、季、集数命中的手工片头季标：
// 规则为匹配同 series_key 或 tmdb_id 且 season_number 一致且 from_episode <= episodeNumber 中，from_episode 最大的一条。
func (s *MediaSegmentStore) MatchSeasonIntroMark(db *gorm.DB, seriesKeys []string, tmdbID, seasonNumber, episodeNumber int) (*MediaSeasonIntroMark, error) {
	if db == nil || seasonNumber <= 0 || episodeNumber <= 0 {
		return nil, nil
	}
	cleanKeys := make([]string, 0, len(seriesKeys))
	for _, k := range seriesKeys {
		k = strings.TrimSpace(k)
		if k != "" {
			cleanKeys = append(cleanKeys, k)
		}
	}
	if len(cleanKeys) == 0 && tmdbID <= 0 {
		return nil, nil
	}

	marks, err := s.getCachedSeasonIntroMarks(db)
	if err != nil || len(marks) == 0 {
		return nil, err
	}

	var best *MediaSeasonIntroMark
	for i := range marks {
		m := &marks[i]
		if m.SeasonNumber != seasonNumber || m.FromEpisode > episodeNumber {
			continue
		}
		matched := tmdbID > 0 && m.TMDBID == tmdbID
		if !matched && len(cleanKeys) > 0 {
			for _, k := range cleanKeys {
				if m.SeriesKey == k {
					matched = true
					break
				}
			}
		}
		if !matched {
			continue
		}
		if best == nil ||
			m.FromEpisode > best.FromEpisode ||
			(m.FromEpisode == best.FromEpisode && m.UpdatedAt.After(best.UpdatedAt)) {
			best = m
		}
	}
	if best == nil {
		return nil, nil
	}
	cp := *best
	return &cp, nil
}

// --- Circuit Breaker State ---

func (s *MediaSegmentStore) GetCircuitState(db *gorm.DB, source string) (*SegmentSourceCircuitState, error) {
	if db == nil {
		return nil, nil
	}
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		return nil, nil
	}
	now := time.Now()
	s.syncExternalWrites(db, now)
	s.circuitMu.RLock()
	if entry, ok := s.circuitCache[source]; ok && entry.db == db && now.Before(entry.expiresAt) {
		cp := cloneCircuitState(entry.state)
		s.circuitMu.RUnlock()
		return cp, nil
	}
	s.circuitMu.RUnlock()

	var st SegmentSourceCircuitState
	err := db.Where("source = ?", source).First(&st).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		s.circuitMu.Lock()
		if s.circuitCache == nil {
			s.circuitCache = make(map[string]cachedMediaCircuitState, 4)
		}
		s.circuitCache[source] = cachedMediaCircuitState{
			db:        db,
			state:     nil,
			expiresAt: time.Now().Add(mediaSegmentCircuitStateTTL),
		}
		s.circuitMu.Unlock()
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.circuitMu.Lock()
	if s.circuitCache == nil {
		s.circuitCache = make(map[string]cachedMediaCircuitState, 4)
	}
	s.circuitCache[source] = cachedMediaCircuitState{
		db:        db,
		state:     cloneCircuitState(&st),
		expiresAt: time.Now().Add(mediaSegmentCircuitStateTTL),
	}
	s.circuitMu.Unlock()
	return &st, nil
}

func (s *MediaSegmentStore) ListCircuitStates(db *gorm.DB) ([]SegmentSourceCircuitState, error) {
	if db == nil {
		return nil, nil
	}
	var rows []SegmentSourceCircuitState
	err := db.Order("source ASC").Find(&rows).Error
	return rows, err
}

func (s *MediaSegmentStore) UpsertCircuitState(db *gorm.DB, st *SegmentSourceCircuitState) error {
	if db == nil || st == nil {
		return nil
	}
	st.Source = strings.ToLower(strings.TrimSpace(st.Source))
	if st.Source == "" {
		return errors.New("source is required")
	}
	err := db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "source"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"category", "consecutive_failures", "open_until",
			"last_error", "last_status_code", "last_failure_at", "last_success_at", "updated_at",
		}),
	}).Create(st).Error
	if err == nil {
		s.circuitMu.Lock()
		if s.circuitCache == nil {
			s.circuitCache = make(map[string]cachedMediaCircuitState, 4)
		}
		s.circuitCache[st.Source] = cachedMediaCircuitState{
			db:        db,
			state:     cloneCircuitState(st),
			expiresAt: time.Now().Add(mediaSegmentCircuitStateTTL),
		}
		s.circuitMu.Unlock()
	}
	return err
}

// UpdateCircuitStateAtomic 在 SQLite 事务中绕过本地缓存直接读取最新熔断记录并原子更新，
// 防止多进程（server 与 caddy/redir302）并发失败时用过期的本地缓存覆写或抹除已打开的熔断窗口。
func (s *MediaSegmentStore) UpdateCircuitStateAtomic(
	db *gorm.DB,
	source string,
	mutate func(prev *SegmentSourceCircuitState) *SegmentSourceCircuitState,
) (*SegmentSourceCircuitState, error) {
	if db == nil || mutate == nil {
		return nil, nil
	}
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		return nil, errors.New("source is required")
	}
	var next *SegmentSourceCircuitState
	err := RetryTransactionOnBusy(contextFromDB(db), db, func(tx *gorm.DB) error {
		var prev SegmentSourceCircuitState
		var prevPtr *SegmentSourceCircuitState
		qErr := tx.Where("source = ?", source).First(&prev).Error
		if qErr == nil {
			prevPtr = &prev
		} else if !errors.Is(qErr, gorm.ErrRecordNotFound) {
			return qErr
		}
		updated := mutate(prevPtr)
		if updated == nil {
			next = prevPtr
			return nil
		}
		updated.Source = source
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "source"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"category", "consecutive_failures", "open_until",
				"last_error", "last_status_code", "last_failure_at", "last_success_at", "updated_at",
			}),
		}).Create(updated).Error; err != nil {
			return err
		}
		next = cloneCircuitState(updated)
		return nil
	})
	if err == nil && next != nil {
		s.circuitMu.Lock()
		if s.circuitCache == nil {
			s.circuitCache = make(map[string]cachedMediaCircuitState, 4)
		}
		s.circuitCache[source] = cachedMediaCircuitState{
			db:        db,
			state:     cloneCircuitState(next),
			expiresAt: time.Now().Add(mediaSegmentCircuitStateTTL),
		}
		s.circuitMu.Unlock()
	}
	return next, err
}

func (s *MediaSegmentStore) ResetCircuitState(db *gorm.DB, source string) error {
	if db == nil {
		return nil
	}
	now := time.Now()
	st := &SegmentSourceCircuitState{
		Source:              strings.ToLower(strings.TrimSpace(source)),
		Category:            "",
		ConsecutiveFailures: 0,
		OpenUntil:           nil,
		LastError:           "",
		LastStatusCode:      0,
		UpdatedAt:           now,
	}
	return s.UpsertCircuitState(db, st)
}

// --- Backfill Queue ---

func (s *MediaSegmentStore) EnqueueBackfill(db *gorm.DB, job *SegmentBackfillQueue, forceReset bool) error {
	if db == nil || job == nil {
		return nil
	}
	job.ItemID = strings.TrimSpace(job.ItemID)
	if job.ItemID == "" {
		return errors.New("item_id is required")
	}
	if job.Status == "" {
		job.Status = "pending"
	}
	if job.NextRetryAt.IsZero() {
		job.NextRetryAt = time.Now()
	}

	var existing SegmentBackfillQueue
	err := db.Where("item_id = ?", job.ItemID).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(job).Error
	}
	if err != nil {
		return err
	}

	updates := map[string]any{
		"updated_at": time.Now(),
	}
	if job.SeriesID != "" {
		updates["series_id"] = job.SeriesID
	}
	if job.SeriesKey != "" {
		updates["series_key"] = job.SeriesKey
	}
	if job.SeriesName != "" {
		updates["series_name"] = job.SeriesName
	}
	if job.EpisodeName != "" {
		updates["episode_name"] = job.EpisodeName
	}
	if job.IMDBID != "" {
		updates["imdb_id"] = job.IMDBID
	}
	if job.TMDBID > 0 {
		updates["tmdb_id"] = job.TMDBID
	}
	if job.SeasonNumber > 0 {
		updates["season_number"] = job.SeasonNumber
	}
	if job.EpisodeNumber > 0 {
		updates["episode_number"] = job.EpisodeNumber
	}
	if job.Priority > existing.Priority {
		updates["priority"] = job.Priority
		if job.Reason != "" {
			updates["reason"] = job.Reason
		}
	}
	if forceReset {
		updates["status"] = "pending"
		updates["attempts"] = 0
		updates["last_error"] = ""
		updates["next_retry_at"] = time.Now()
		if job.Reason != "" {
			updates["reason"] = job.Reason
		}
		if job.Priority > 0 {
			updates["priority"] = job.Priority
		}
	} else if existing.Status == "failed" && existing.NextRetryAt.Before(time.Now()) {
		updates["status"] = "pending"
		updates["next_retry_at"] = time.Now()
	}
	return db.Model(&SegmentBackfillQueue{}).Where("item_id = ?", job.ItemID).Updates(updates).Error
}

func (s *MediaSegmentStore) ClaimNextBackfill(db *gorm.DB, now time.Time) (*SegmentBackfillQueue, error) {
	if db == nil {
		return nil, nil
	}
	var job SegmentBackfillQueue
	err := db.Where("status = ? AND next_retry_at <= ?", "pending", now).
		Order("priority DESC, updated_at ASC").
		First(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	tx := db.Model(&SegmentBackfillQueue{}).
		Where("item_id = ? AND status = ?", job.ItemID, "pending").
		Updates(map[string]any{
			"status":     "processing",
			"attempts":   gorm.Expr("attempts + 1"),
			"updated_at": now,
		})
	if tx.Error != nil {
		return nil, tx.Error
	}
	if tx.RowsAffected != 1 {
		return nil, nil
	}
	job.Status = "processing"
	job.Attempts++
	return &job, nil
}

func (s *MediaSegmentStore) CompleteBackfill(db *gorm.DB, itemID, status, lastErr string, nextRetryAt time.Time) error {
	if db == nil {
		return nil
	}
	updates := map[string]any{
		"status":     status,
		"last_error": lastErr,
		"updated_at": time.Now(),
	}
	if !nextRetryAt.IsZero() {
		updates["next_retry_at"] = nextRetryAt
	}
	return db.Model(&SegmentBackfillQueue{}).Where("item_id = ?", strings.TrimSpace(itemID)).Updates(updates).Error
}

func (s *MediaSegmentStore) ListBackfillQueue(db *gorm.DB, limit int) ([]SegmentBackfillQueue, error) {
	if db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows []SegmentBackfillQueue
	err := db.Order("CASE status WHEN 'processing' THEN 0 WHEN 'pending' THEN 1 WHEN 'failed' THEN 2 ELSE 3 END, priority DESC, updated_at DESC").
		Limit(limit).Find(&rows).Error
	return rows, err
}

func intToStr(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
