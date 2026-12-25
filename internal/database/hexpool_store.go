package database

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// HexPoolPublishedFile is the local explicit allowlist of cloud files authorized for
// HexPool collaborative status=7 Range SHA1 assistance.
type HexPoolPublishedFile struct {
	ID            uint      `gorm:"primaryKey" json:"id"`
	DriverName    string    `gorm:"uniqueIndex:idx_hexpool_pub_driver_sha1;index:idx_hexpool_pub_driver;size:128" json:"driver_name"`
	SHA1          string    `gorm:"uniqueIndex:idx_hexpool_pub_driver_sha1;index:idx_hexpool_pub_sha1;size:40" json:"sha1"`
	FileSize      int64     `json:"file_size"`
	FileName      string    `gorm:"size:512" json:"file_name"`
	FilePath      string    `gorm:"size:1024" json:"file_path"`
	PickCode      string    `gorm:"size:128" json:"pick_code"`
	MediaType     string    `gorm:"size:16" json:"media_type"`
	TMDBID        int       `gorm:"index:idx_hexpool_pub_tmdb" json:"tmdb_id"`
	TMDBTitle     string    `gorm:"size:512" json:"tmdb_title"`
	TMDBYear      int       `json:"tmdb_year"`
	Season        int       `json:"season"`
	Episode       int       `json:"episode"`
	Quality       string    `gorm:"size:64" json:"quality"`
	Source        string    `gorm:"size:64" json:"source"`
	VideoCodec    string    `gorm:"size:64" json:"video_codec"`
	PublishOrigin string    `gorm:"index:idx_hexpool_pub_origin;size:24" json:"publish_origin"` // "strm" (legacy: "dirs" | "organizer" | "manual" | "")
	PublishedAt   time.Time `json:"published_at"`
	Enabled       bool      `gorm:"index:idx_hexpool_pub_enabled" json:"enabled"`
	UserDisabled  bool      `gorm:"index:idx_hexpool_pub_user_disabled" json:"user_disabled"`
	CreatedAt     time.Time `gorm:"autoCreateTime" json:"created_at"`
	UpdatedAt     time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (HexPoolPublishedFile) TableName() string { return "hexpool_published_files" }

// HexPoolTransferLog records every assist challenge and receive rapid-transfer audit entry.
type HexPoolTransferLog struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	Direction    string    `gorm:"index:idx_hexpool_log_dir;size:16" json:"direction"` // "assist" | "receive"
	SHA1         string    `gorm:"index:idx_hexpool_log_sha1;size:40" json:"sha1"`
	FileName     string    `gorm:"size:512" json:"file_name"`
	PeerNodeID   string    `gorm:"size:128" json:"peer_node_id"`
	Status       string    `gorm:"index:idx_hexpool_log_status;size:32" json:"status"` // "success" | "failed" | "skipped"
	FallbackUsed string    `gorm:"size:16" json:"fallback_used"`                       // "rapid" | ""
	LatencyMs    int64     `json:"latency_ms"`
	ErrorMessage string    `gorm:"size:1024" json:"error_message"`
	CreatedAt    time.Time `gorm:"autoCreateTime;index:idx_hexpool_log_created" json:"created_at"`
}

func (HexPoolTransferLog) TableName() string { return "hexpool_transfer_logs" }

type HexPoolStore struct{}

func NewHexPoolStore() *HexPoolStore { return &HexPoolStore{} }

func (s *HexPoolStore) UpsertPublished(db *gorm.DB, item *HexPoolPublishedFile) error {
	if db == nil || item == nil {
		return nil
	}
	item.SHA1 = strings.ToUpper(strings.TrimSpace(item.SHA1))
	item.DriverName = strings.TrimSpace(item.DriverName)
	item.PublishOrigin = strings.ToLower(strings.TrimSpace(item.PublishOrigin))
	var existing HexPoolPublishedFile
	err := db.Where("driver_name = ? AND sha1 = ?", item.DriverName, item.SHA1).First(&existing).Error
	if err == nil {
		item.ID = existing.ID
		item.CreatedAt = existing.CreatedAt
		if existing.UserDisabled {
			item.UserDisabled = true
			item.Enabled = false
		}
		if item.TMDBID == 0 {
			item.TMDBID = existing.TMDBID
			if existing.TMDBTitle != "" {
				item.TMDBTitle = existing.TMDBTitle
			}
			if existing.TMDBYear != 0 {
				item.TMDBYear = existing.TMDBYear
			}
			if existing.MediaType != "" {
				item.MediaType = existing.MediaType
			}
		}
		if item.PublishOrigin == "" && existing.PublishOrigin != "" {
			item.PublishOrigin = existing.PublishOrigin
		}
		return db.Save(item).Error
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return db.Create(item).Error
}

const (
	hexPoolSQLInChunkSize     = 400
	hexPoolUpsertRowBatchSize = 45 // 45 rows * 21 cols = 945 bind vars (< SQLite 999 legacy limit)
)

// UpsertPublishedBatch upserts a slice of published files in bulk while preserving the exact
// conflict semantics of UpsertPublished (user_disabled override, existing TMDB metadata when
// incoming tmdb_id==0, and existing publish_origin when incoming is empty).
// Returns the deduplicated, merged items actually persisted (caller can inspect item.Enabled).
func (s *HexPoolStore) UpsertPublishedBatch(db *gorm.DB, items []HexPoolPublishedFile) ([]HexPoolPublishedFile, error) {
	if db == nil || len(items) == 0 {
		return nil, nil
	}

	type pubKey struct {
		driver string
		sha1   string
	}
	// Deduplicate within the batch using last-wins semantics (matching sequential UpsertPublished).
	dedupIndex := make(map[pubKey]int, len(items))
	merged := make([]HexPoolPublishedFile, 0, len(items))
	for _, item := range items {
		item.SHA1 = strings.ToUpper(strings.TrimSpace(item.SHA1))
		item.DriverName = strings.TrimSpace(item.DriverName)
		item.PublishOrigin = strings.ToLower(strings.TrimSpace(item.PublishOrigin))
		k := pubKey{driver: item.DriverName, sha1: item.SHA1}
		if idx, exists := dedupIndex[k]; exists {
			prev := merged[idx]
			if item.TMDBID == 0 && prev.TMDBID != 0 {
				item.TMDBID = prev.TMDBID
				if prev.TMDBTitle != "" {
					item.TMDBTitle = prev.TMDBTitle
				}
				if prev.TMDBYear != 0 {
					item.TMDBYear = prev.TMDBYear
				}
				if prev.MediaType != "" {
					item.MediaType = prev.MediaType
				}
			}
			if item.PublishOrigin == "" && prev.PublishOrigin != "" {
				item.PublishOrigin = prev.PublishOrigin
			}
			merged[idx] = item
		} else {
			dedupIndex[k] = len(merged)
			merged = append(merged, item)
		}
	}

	// Group indices by driver_name so we can bulk-fetch existing conflict rows via (driver_name, sha1 IN ...).
	byDriver := make(map[string][]int, 2)
	for i := range merged {
		byDriver[merged[i].DriverName] = append(byDriver[merged[i].DriverName], i)
	}

	type existingMeta struct {
		ID            uint
		DriverName    string
		SHA1          string
		UserDisabled  bool
		TMDBID        int
		TMDBTitle     string
		TMDBYear      int
		MediaType     string
		PublishOrigin string
		CreatedAt     time.Time
	}

	now := time.Now()
	err := db.Transaction(func(tx *gorm.DB) error {
		for driverName, idxs := range byDriver {
			for start := 0; start < len(idxs); start += hexPoolSQLInChunkSize {
				end := start + hexPoolSQLInChunkSize
				if end > len(idxs) {
					end = len(idxs)
				}
				chunkIdxs := idxs[start:end]
				sha1s := make([]string, len(chunkIdxs))
				for i, idx := range chunkIdxs {
					sha1s[i] = merged[idx].SHA1
				}
				var existingRows []existingMeta
				if err := tx.Model(&HexPoolPublishedFile{}).
					Select("id, driver_name, sha1, user_disabled, tmdb_id, tmdb_title, tmdb_year, media_type, publish_origin, created_at").
					Where("driver_name = ? AND sha1 IN ?", driverName, sha1s).
					Find(&existingRows).Error; err != nil {
					return err
				}
				if len(existingRows) == 0 {
					continue
				}
				existingBySHA1 := make(map[string]existingMeta, len(existingRows))
				for _, r := range existingRows {
					existingBySHA1[r.SHA1] = r
				}
				for _, idx := range chunkIdxs {
					ex, ok := existingBySHA1[merged[idx].SHA1]
					if !ok {
						continue
					}
					item := &merged[idx]
					item.ID = ex.ID
					item.CreatedAt = ex.CreatedAt
					if ex.UserDisabled {
						item.UserDisabled = true
						item.Enabled = false
					}
					if item.TMDBID == 0 {
						item.TMDBID = ex.TMDBID
						if ex.TMDBTitle != "" {
							item.TMDBTitle = ex.TMDBTitle
						}
						if ex.TMDBYear != 0 {
							item.TMDBYear = ex.TMDBYear
						}
						if ex.MediaType != "" {
							item.MediaType = ex.MediaType
						}
					}
					if item.PublishOrigin == "" && ex.PublishOrigin != "" {
						item.PublishOrigin = ex.PublishOrigin
					}
				}
			}
		}

		for i := range merged {
			if merged[i].CreatedAt.IsZero() {
				merged[i].CreatedAt = now
			}
			merged[i].UpdatedAt = now
		}

		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "driver_name"}, {Name: "sha1"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"file_size", "file_name", "file_path", "pick_code",
				"media_type", "tmdb_id", "tmdb_title", "tmdb_year",
				"season", "episode", "quality", "source", "video_codec",
				"publish_origin", "published_at", "enabled", "user_disabled", "updated_at",
			}),
		}).CreateInBatches(&merged, hexPoolUpsertRowBatchSize).Error
	})
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// FindOtherEnabledSHA1Set returns the subset of sha1s that still have at least one
// enabled row whose ID is not in excludeIDs.
func (s *HexPoolStore) FindOtherEnabledSHA1Set(db *gorm.DB, sha1s []string, excludeIDs map[uint]struct{}) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if db == nil || len(sha1s) == 0 {
		return out, nil
	}
	type row struct {
		ID   uint
		SHA1 string
	}
	for start := 0; start < len(sha1s); start += hexPoolSQLInChunkSize {
		end := start + hexPoolSQLInChunkSize
		if end > len(sha1s) {
			end = len(sha1s)
		}
		var rows []row
		if err := db.Model(&HexPoolPublishedFile{}).
			Select("id, sha1").
			Where("enabled = ? AND sha1 IN ?", true, sha1s[start:end]).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			if _, excluded := excludeIDs[r.ID]; excluded {
				continue
			}
			out[strings.ToUpper(strings.TrimSpace(r.SHA1))] = struct{}{}
		}
	}
	return out, nil
}

// DisablePublishedBatch marks all rows with the given IDs as enabled=false in chunked SQL updates.
func (s *HexPoolStore) DisablePublishedBatch(db *gorm.DB, ids []uint) (int64, error) {
	if db == nil || len(ids) == 0 {
		return 0, nil
	}
	var total int64
	now := time.Now()
	err := db.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(ids); start += hexPoolSQLInChunkSize {
			end := start + hexPoolSQLInChunkSize
			if end > len(ids) {
				end = len(ids)
			}
			res := tx.Model(&HexPoolPublishedFile{}).
				Where("id IN ?", ids[start:end]).
				Updates(map[string]any{
					"enabled":    false,
					"updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			total += res.RowsAffected
		}
		return nil
	})
	return total, err
}

func (s *HexPoolStore) FindEnabledBySHA1(db *gorm.DB, sha1 string) (*HexPoolPublishedFile, error) {
	var out HexPoolPublishedFile
	err := db.Where("sha1 = ? AND enabled = ?", strings.ToUpper(strings.TrimSpace(sha1)), true).
		Order("updated_at DESC").First(&out).Error
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *HexPoolStore) ListPublished(db *gorm.DB, q string, enabledOnly bool, page, pageSize int) ([]HexPoolPublishedFile, int64, error) {
	status := "all"
	if enabledOnly {
		status = "enabled"
	}
	return s.ListPublishedByStatus(db, q, status, page, pageSize)
}

func (s *HexPoolStore) ListPublishedByStatus(db *gorm.DB, q string, status string, page, pageSize int) ([]HexPoolPublishedFile, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 50
	}
	tx := db.Model(&HexPoolPublishedFile{})
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "enabled":
		tx = tx.Where("enabled = ?", true)
	case "disabled":
		tx = tx.Where("user_disabled = ?", true)
	case "all":
		tx = tx.Where("enabled = ? OR user_disabled = ?", true, true)
	default:
		tx = tx.Where("enabled = ?", true)
	}
	if s := strings.TrimSpace(q); s != "" {
		like := "%" + s + "%"
		tx = tx.Where("file_name LIKE ? OR file_path LIKE ? OR tmdb_title LIKE ? OR sha1 LIKE ?", like, like, like, like)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []HexPoolPublishedFile
	err := tx.Order("updated_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error
	return items, total, err
}

func (s *HexPoolStore) ListAllEnabledPublished(db *gorm.DB) ([]HexPoolPublishedFile, error) {
	var items []HexPoolPublishedFile
	err := db.Where("enabled = ?", true).Order("id ASC").Find(&items).Error
	return items, err
}

func (s *HexPoolStore) ListEnabledPublishedByOrigins(db *gorm.DB, driverName string, origins []string) ([]HexPoolPublishedFile, error) {
	tx := db.Where("enabled = ?", true)
	if dn := strings.TrimSpace(driverName); dn != "" {
		tx = tx.Where("driver_name = ? OR driver_name = ''", dn)
	}
	if len(origins) > 0 {
		tx = tx.Where("publish_origin IN ?", origins)
	}
	var items []HexPoolPublishedFile
	err := tx.Order("id ASC").Find(&items).Error
	return items, err
}

// ListEnabledPublishedByPathsOrSHA1s fetches only enabled published rows for the given driver
// whose file_path or sha1 matches the requested incremental deletion candidates, avoiding
// full-table scans during single-file or small-batch STRM deletions.
func (s *HexPoolStore) ListEnabledPublishedByPathsOrSHA1s(db *gorm.DB, driverName string, paths []string, sha1s []string) ([]HexPoolPublishedFile, error) {
	if db == nil || (len(paths) == 0 && len(sha1s) == 0) {
		return nil, nil
	}
	dn := strings.TrimSpace(driverName)
	seenID := make(map[uint]struct{})
	out := make([]HexPoolPublishedFile, 0, len(paths)+len(sha1s))

	appendUnique := func(rows []HexPoolPublishedFile) {
		for _, r := range rows {
			if _, ok := seenID[r.ID]; ok {
				continue
			}
			seenID[r.ID] = struct{}{}
			out = append(out, r)
		}
	}

	if len(paths) > 0 {
		pathSet := make(map[string]struct{}, len(paths)*2)
		pathCandidates := make([]string, 0, len(paths)*2)
		addPath := func(p string) {
			if p == "" {
				return
			}
			if _, ok := pathSet[p]; ok {
				return
			}
			pathSet[p] = struct{}{}
			pathCandidates = append(pathCandidates, p)
		}
		for _, p := range paths {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" {
				continue
			}
			addPath(trimmed)
			if strings.HasPrefix(trimmed, "/") {
				addPath(strings.TrimPrefix(trimmed, "/"))
			} else {
				addPath("/" + trimmed)
			}
		}
		for start := 0; start < len(pathCandidates); start += hexPoolSQLInChunkSize {
			end := start + hexPoolSQLInChunkSize
			if end > len(pathCandidates) {
				end = len(pathCandidates)
			}
			tx := db.Where("enabled = ?", true)
			if dn != "" {
				tx = tx.Where("driver_name = ? OR driver_name = ''", dn)
			}
			var chunk []HexPoolPublishedFile
			if err := tx.Where("file_path IN ?", pathCandidates[start:end]).Find(&chunk).Error; err != nil {
				return nil, err
			}
			appendUnique(chunk)
		}
	}

	if len(sha1s) > 0 {
		shaSet := make(map[string]struct{}, len(sha1s))
		shaCandidates := make([]string, 0, len(sha1s))
		for _, sh := range sha1s {
			norm := strings.ToUpper(strings.TrimSpace(sh))
			if norm == "" {
				continue
			}
			if _, ok := shaSet[norm]; ok {
				continue
			}
			shaSet[norm] = struct{}{}
			shaCandidates = append(shaCandidates, norm)
		}
		for start := 0; start < len(shaCandidates); start += hexPoolSQLInChunkSize {
			end := start + hexPoolSQLInChunkSize
			if end > len(shaCandidates) {
				end = len(shaCandidates)
			}
			tx := db.Where("enabled = ?", true)
			if dn != "" {
				tx = tx.Where("driver_name = ? OR driver_name = ''", dn)
			}
			var chunk []HexPoolPublishedFile
			if err := tx.Where("sha1 IN ?", shaCandidates[start:end]).Find(&chunk).Error; err != nil {
				return nil, err
			}
			appendUnique(chunk)
		}
	}

	return out, nil
}

func (s *HexPoolStore) ListEnabledPublishedExcludingDrivers(db *gorm.DB, keepDrivers []string) ([]HexPoolPublishedFile, error) {
	tx := db.Where("enabled = ?", true)
	if len(keepDrivers) > 0 {
		tx = tx.Where("driver_name NOT IN ?", keepDrivers)
	}
	var items []HexPoolPublishedFile
	err := tx.Order("id ASC").Find(&items).Error
	return items, err
}

func (s *HexPoolStore) HasEnabledSHA1(db *gorm.DB, sha1 string) (bool, error) {
	return s.HasOtherEnabledSHA1(db, sha1, nil)
}

func (s *HexPoolStore) HasOtherEnabledSHA1(db *gorm.DB, sha1 string, excludeIDs []uint) (bool, error) {
	var count int64
	tx := db.Model(&HexPoolPublishedFile{}).Where("sha1 = ? AND enabled = ?", strings.ToUpper(strings.TrimSpace(sha1)), true)
	if len(excludeIDs) > 0 {
		tx = tx.Where("id NOT IN ?", excludeIDs)
	}
	err := tx.Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *HexPoolStore) GetPublishedByID(db *gorm.DB, id uint) (*HexPoolPublishedFile, error) {
	var item HexPoolPublishedFile
	if err := db.First(&item, id).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *HexPoolStore) CountEnabledPublished(db *gorm.DB) int64 {
	var count int64
	db.Model(&HexPoolPublishedFile{}).Where("enabled = ?", true).Count(&count)
	return count
}

func (s *HexPoolStore) CountUserDisabledPublished(db *gorm.DB) int64 {
	var count int64
	db.Model(&HexPoolPublishedFile{}).Where("user_disabled = ?", true).Count(&count)
	return count
}

func (s *HexPoolStore) SetPublishedEnabled(db *gorm.DB, id uint, enabled bool) (*HexPoolPublishedFile, error) {
	var item HexPoolPublishedFile
	if err := db.First(&item, id).Error; err != nil {
		return nil, err
	}
	item.Enabled = enabled
	if err := db.Save(&item).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *HexPoolStore) SetPublishedUserDisabled(db *gorm.DB, id uint, disabled bool) (*HexPoolPublishedFile, error) {
	var item HexPoolPublishedFile
	if err := db.First(&item, id).Error; err != nil {
		return nil, err
	}
	item.UserDisabled = disabled
	item.Enabled = !disabled
	if err := db.Save(&item).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *HexPoolStore) DeletePublished(db *gorm.DB, id uint) (*HexPoolPublishedFile, error) {
	var item HexPoolPublishedFile
	if err := db.First(&item, id).Error; err != nil {
		return nil, err
	}
	if err := db.Delete(&item).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *HexPoolStore) RecordLog(db *gorm.DB, entry *HexPoolTransferLog) error {
	if db == nil || entry == nil {
		return nil
	}
	entry.SHA1 = strings.ToUpper(strings.TrimSpace(entry.SHA1))
	return db.Create(entry).Error
}

func (s *HexPoolStore) ListLogs(db *gorm.DB, direction string, limit int) ([]HexPoolTransferLog, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	tx := db.Model(&HexPoolTransferLog{})
	if d := strings.TrimSpace(direction); d != "" {
		tx = tx.Where("direction = ?", d)
	}
	var items []HexPoolTransferLog
	err := tx.Order("created_at DESC").Limit(limit).Find(&items).Error
	return items, err
}

func (s *HexPoolStore) CountAssistsSince(db *gorm.DB, since time.Time) int64 {
	var count int64
	db.Model(&HexPoolTransferLog{}).Where("direction = ? AND created_at >= ?", "assist", since).Count(&count)
	return count
}
