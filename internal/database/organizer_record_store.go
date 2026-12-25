package database

import (
	"errors"
	"sync"

	"gorm.io/gorm"
)

type OrganizerRecordStore struct {
	// metaTablePresent 按底层 *sql.DB 缓存 organizer_record_metas 表是否已存在，
	// 避免每次 Get/List/UpsertMeta 都额外查询 sqlite_master。仅缓存正结果（存在），
	// 防止先读后建表的测试场景误命中负缓存。
	metaTablePresent sync.Map
}

func NewOrganizerRecordStore() *OrganizerRecordStore { return &OrganizerRecordStore{} }

func (s *OrganizerRecordStore) hasMetaTable(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	sqlDB, err := db.DB()
	if err == nil && sqlDB != nil {
		if _, ok := s.metaTablePresent.Load(sqlDB); ok {
			return true
		}
	}
	exists := db.Migrator().HasTable(&OrganizerRecordMeta{})
	if exists && sqlDB != nil {
		s.metaTablePresent.Store(sqlDB, true)
	}
	return exists
}

type OrganizerRecordQuery struct {
	Status          string
	ExcludeStatuses []string
	Page            int
	Limit           int
}

func (s *OrganizerRecordStore) Create(db *gorm.DB, r *OrganizerRecord) error {
	if err := db.Create(r).Error; err != nil {
		return err
	}
	if r.ID > 0 && (r.IdentityConfidence != "" || r.ReviewReason != "") {
		return s.UpsertMeta(db, r.ID, r.IdentityConfidence, r.ReviewReason)
	}
	return nil
}

func (s *OrganizerRecordStore) UpsertMeta(db *gorm.DB, recordID uint, confidence, reviewReason string) error {
	if recordID == 0 || !s.hasMetaTable(db) {
		return nil
	}
	var existing OrganizerRecordMeta
	err := db.Where("record_id = ?", recordID).First(&existing).Error
	if err == nil {
		return db.Model(&existing).Updates(map[string]any{
			"identity_confidence": confidence,
			"review_reason":       reviewReason,
		}).Error
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return db.Create(&OrganizerRecordMeta{
		RecordID:           recordID,
		IdentityConfidence: confidence,
		ReviewReason:       reviewReason,
	}).Error
}

func (s *OrganizerRecordStore) Get(db *gorm.DB, id uint) (*OrganizerRecord, error) {
	var r OrganizerRecord
	if err := db.First(&r, id).Error; err != nil {
		return nil, err
	}
	if s.hasMetaTable(db) {
		var meta OrganizerRecordMeta
		if err := db.Where("record_id = ?", r.ID).First(&meta).Error; err == nil {
			r.IdentityConfidence = meta.IdentityConfidence
			r.ReviewReason = meta.ReviewReason
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	return &r, nil
}

func (s *OrganizerRecordStore) hydrateMeta(db *gorm.DB, records []OrganizerRecord) {
	if len(records) == 0 || !s.hasMetaTable(db) {
		return
	}
	ids := make([]uint, 0, len(records))
	for _, r := range records {
		if r.ID > 0 {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	var metas []OrganizerRecordMeta
	if err := db.Where("record_id IN ?", ids).Find(&metas).Error; err != nil || len(metas) == 0 {
		return
	}
	byID := make(map[uint]OrganizerRecordMeta, len(metas))
	for _, m := range metas {
		byID[m.RecordID] = m
	}
	for i := range records {
		if m, ok := byID[records[i].ID]; ok {
			records[i].IdentityConfidence = m.IdentityConfidence
			records[i].ReviewReason = m.ReviewReason
		}
	}
}

func (s *OrganizerRecordStore) LatestSuccessByOriginalPaths(db *gorm.DB, taskIndex int, originalPaths []string) (*OrganizerRecord, error) {
	var r OrganizerRecord
	err := db.Where("task_index = ? AND status = ? AND original_path IN ? AND message <> ?", taskIndex, "success", originalPaths, "dry-run").
		Order("created_at DESC, id DESC").
		First(&r).Error
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *OrganizerRecordStore) ListSuccessfulByTask(db *gorm.DB, taskIndex int) ([]OrganizerRecord, error) {
	var records []OrganizerRecord
	err := db.Where("task_index = ? AND status = ? AND message <> ?", taskIndex, "success", "dry-run").
		Order("created_at DESC, id DESC").
		Find(&records).Error
	return records, err
}

// ListSuccessfulPathsByTask narrows the skip-index query to only original_path and target_path,
// avoiding deserializing 20+ unused columns per historical record during local organizer runs.
func (s *OrganizerRecordStore) ListSuccessfulPathsByTask(db *gorm.DB, taskIndex int) ([]OrganizerRecord, error) {
	var records []OrganizerRecord
	err := db.Select("original_path, target_path").
		Where("task_index = ? AND status = ? AND message <> ?", taskIndex, "success", "dry-run").
		Order("created_at DESC, id DESC").
		Find(&records).Error
	return records, err
}

func (s *OrganizerRecordStore) ListSuccessfulByPipeline(db *gorm.DB, pipelineJobID uint) ([]OrganizerRecord, error) {
	var records []OrganizerRecord
	err := db.Where("pipeline_job_id = ? AND status = ? AND message <> ?", pipelineJobID, "success", "dry-run").
		Order("created_at ASC, id ASC").
		Find(&records).Error
	return records, err
}

func (s *OrganizerRecordStore) List(db *gorm.DB, q OrganizerRecordQuery) ([]OrganizerRecord, int64, error) {
	var records []OrganizerRecord
	var total int64
	tx := db.Model(&OrganizerRecord{})
	if q.Status != "" {
		tx = tx.Where("status = ?", q.Status)
	} else if len(q.ExcludeStatuses) > 0 {
		tx = tx.Where("status NOT IN ?", q.ExcludeStatuses)
	}
	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page := q.Page
	if page < 1 {
		page = 1
	}
	limit := q.Limit
	if limit < 1 {
		limit = 50
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := (page - 1) * limit
	if err := tx.Order("created_at DESC").Offset(offset).Limit(limit).Find(&records).Error; err != nil {
		return nil, 0, err
	}
	s.hydrateMeta(db, records)
	return records, total, nil
}

func (s *OrganizerRecordStore) Update(db *gorm.DB, id uint, values map[string]any) error {
	return db.Model(&OrganizerRecord{}).Where("id = ?", id).Updates(values).Error
}
