package database

import (
	"time"

	"gorm.io/gorm"
)

type StrmTaskRecordStore struct{}

func NewStrmTaskRecordStore() *StrmTaskRecordStore { return &StrmTaskRecordStore{} }

func (s *StrmTaskRecordStore) Create(db *gorm.DB, r *StrmTaskRecord) error {
	return db.Create(r).Error
}

func (s *StrmTaskRecordStore) UpdateStatus(db *gorm.DB, id uint, status string, processed int, errMsg string) error {
	updates := map[string]any{
		"status":          status,
		"processed_files": processed,
	}
	if errMsg != "" {
		updates["error_message"] = errMsg
	}
	if status == "completed" || status == "failed" {
		now := time.Now()
		updates["completed_at"] = &now
	}
	return db.Model(&StrmTaskRecord{}).Where("id = ?", id).Updates(updates).Error
}

func (s *StrmTaskRecordStore) GetLatestByTaskName(db *gorm.DB, taskName string) (*StrmTaskRecord, error) {
	var r StrmTaskRecord
	if err := db.Where("task_name = ?", taskName).Order("created_at DESC").First(&r).Error; err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *StrmTaskRecordStore) ListByTaskName(db *gorm.DB, taskName string, limit int) ([]StrmTaskRecord, error) {
	var records []StrmTaskRecord
	if limit <= 0 {
		limit = 20
	}
	if err := db.Where("task_name = ?", taskName).Order("created_at DESC").Limit(limit).Find(&records).Error; err != nil {
		return nil, err
	}
	return records, nil
}

func (s *StrmTaskRecordStore) ListAll(db *gorm.DB, limit int) ([]StrmTaskRecord, error) {
	var records []StrmTaskRecord
	if limit <= 0 {
		limit = 50
	}
	if err := db.Order("created_at DESC").Limit(limit).Find(&records).Error; err != nil {
		return nil, err
	}
	return records, nil
}

func (s *StrmTaskRecordStore) DeleteOlderThan(db *gorm.DB, days int) (int64, error) {
	interval := days * 24
	result := db.Exec("DELETE FROM strm_task_records WHERE created_at < datetime('now', ? || ' hours')", -interval)
	return result.RowsAffected, result.Error
}
