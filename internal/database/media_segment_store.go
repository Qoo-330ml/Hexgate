package database

import (
	"errors"
	"strings"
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

type MediaSegmentStore struct{}

func NewMediaSegmentStore() *MediaSegmentStore { return &MediaSegmentStore{} }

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
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "item_id"}, {Name: "segment_type"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"series_id", "series_key", "series_name", "episode_name",
			"imdb_id", "tmdb_id", "season_number", "episode_number",
			"start_ms", "end_ms", "source", "confidence",
			"status", "anomaly_reason", "checked_at", "updated_at",
		}),
	}).Create(seg).Error
}

func (s *MediaSegmentStore) ReplaceItemSegments(db *gorm.DB, itemID string, segments []MediaSegment) error {
	if db == nil {
		return nil
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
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
}

func (s *MediaSegmentStore) ListByItemID(db *gorm.DB, itemID string) ([]MediaSegment, error) {
	if db == nil {
		return nil, nil
	}
	var rows []MediaSegment
	err := db.Where("item_id = ?", strings.TrimSpace(itemID)).
		Order("start_ms ASC, id ASC").
		Find(&rows).Error
	return rows, err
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
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "series_key"}, {Name: "season_number"}, {Name: "from_episode"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"series_name", "tmdb_id", "intro_start_ms", "intro_end_ms", "note", "updated_at",
		}),
	}).Create(mark).Error
}

func (s *MediaSegmentStore) ListSeasonIntroMarks(db *gorm.DB) ([]MediaSeasonIntroMark, error) {
	if db == nil {
		return nil, nil
	}
	var rows []MediaSeasonIntroMark
	err := db.Order("updated_at DESC, season_number ASC, from_episode ASC").Find(&rows).Error
	return rows, err
}

func (s *MediaSegmentStore) DeleteSeasonIntroMark(db *gorm.DB, id uint) error {
	if db == nil || id == 0 {
		return nil
	}
	return db.Where("id = ?", id).Delete(&MediaSeasonIntroMark{}).Error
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

	tx := db.Model(&MediaSeasonIntroMark{}).
		Where("season_number = ? AND from_episode <= ?", seasonNumber, episodeNumber)
	switch {
	case len(cleanKeys) > 0 && tmdbID > 0:
		tx = tx.Where("(series_key IN ? OR tmdb_id = ?)", cleanKeys, tmdbID)
	case len(cleanKeys) > 0:
		tx = tx.Where("series_key IN ?", cleanKeys)
	default:
		tx = tx.Where("tmdb_id = ?", tmdbID)
	}

	var mark MediaSeasonIntroMark
	err := tx.Order("from_episode DESC, updated_at DESC").First(&mark).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &mark, nil
}

// --- Circuit Breaker State ---

func (s *MediaSegmentStore) GetCircuitState(db *gorm.DB, source string) (*SegmentSourceCircuitState, error) {
	if db == nil {
		return nil, nil
	}
	var st SegmentSourceCircuitState
	err := db.Where("source = ?", strings.ToLower(strings.TrimSpace(source))).First(&st).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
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
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "source"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"category", "consecutive_failures", "open_until",
			"last_error", "last_status_code", "last_failure_at", "last_success_at", "updated_at",
		}),
	}).Create(st).Error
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
