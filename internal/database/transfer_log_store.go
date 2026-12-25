package database

import (
	"time"

	"gorm.io/gorm"
)

type TransferLogStore struct{}

func NewTransferLogStore() *TransferLogStore { return &TransferLogStore{} }

type TransferLogQuery struct {
	Path   string
	Status string
	Page   int
	Limit  int
}

func (s *TransferLogStore) Create(db *gorm.DB, log *TransferLog) error {
	return db.Create(log).Error
}

func (s *TransferLogStore) BatchCreate(db *gorm.DB, logs []TransferLog) error {
	if len(logs) == 0 {
		return nil
	}
	return db.CreateInBatches(logs, 100).Error
}

func (s *TransferLogStore) List(db *gorm.DB, q TransferLogQuery) ([]TransferLog, int64, error) {
	var logs []TransferLog
	var total int64

	tx := db.Model(&TransferLog{})
	if q.Path != "" {
		tx = tx.Where("path LIKE ?", "%"+q.Path+"%")
	}
	if q.Status != "" {
		tx = tx.Where("status = ?", q.Status)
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
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	offset := (page - 1) * limit

	if err := tx.Order("created_at DESC").Offset(offset).Limit(limit).Find(&logs).Error; err != nil {
		return nil, 0, err
	}
	return logs, total, nil
}

func (s *TransferLogStore) DeleteOlderThan(db *gorm.DB, days int) (int64, error) {
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	return deleteOlderThanBatched(db, "transfer_logs", "id", "created_at", cutoff, "", defaultCleanupBatchSize)
}
