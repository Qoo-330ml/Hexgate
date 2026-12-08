package database

import "gorm.io/gorm"

type OrganizerRecordStore struct{}

func NewOrganizerRecordStore() *OrganizerRecordStore { return &OrganizerRecordStore{} }

type OrganizerRecordQuery struct {
	Status          string
	ExcludeStatuses []string
	Page            int
	Limit           int
}

func (s *OrganizerRecordStore) Create(db *gorm.DB, r *OrganizerRecord) error {
	return db.Create(r).Error
}

func (s *OrganizerRecordStore) Get(db *gorm.DB, id uint) (*OrganizerRecord, error) {
	var r OrganizerRecord
	if err := db.First(&r, id).Error; err != nil {
		return nil, err
	}
	return &r, nil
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
	return records, total, nil
}

func (s *OrganizerRecordStore) Update(db *gorm.DB, id uint, values map[string]any) error {
	return db.Model(&OrganizerRecord{}).Where("id = ?", id).Updates(values).Error
}
