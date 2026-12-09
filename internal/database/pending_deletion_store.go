package database

import (
	"time"

	"gorm.io/gorm"
)

type PendingDeletionStore struct{}

func NewPendingDeletionStore() *PendingDeletionStore { return &PendingDeletionStore{} }

func (s *PendingDeletionStore) Create(db *gorm.DB, item *PendingDeletion) error {
	return db.Create(item).Error
}

func (s *PendingDeletionStore) Get(db *gorm.DB, id uint) (*PendingDeletion, error) {
	var item PendingDeletion
	if err := db.First(&item, id).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *PendingDeletionStore) List(db *gorm.DB, status string, limit int) ([]PendingDeletion, error) {
	if limit <= 0 {
		limit = 200
	}
	tx := db.Model(&PendingDeletion{})
	if status != "" {
		tx = tx.Where("status = ?", status)
	}
	var items []PendingDeletion
	err := tx.Order("created_at DESC, id DESC").Limit(limit).Find(&items).Error
	return items, err
}

func (s *PendingDeletionStore) ListDue(db *gorm.DB, now time.Time, limit int) ([]PendingDeletion, error) {
	if limit <= 0 {
		limit = 500
	}
	var items []PendingDeletion
	err := db.Where("status = ? AND purge_after <= ?", PendingDeletionStatusPending, now).
		Order("purge_after ASC, id ASC").
		Limit(limit).
		Find(&items).Error
	return items, err
}

func (s *PendingDeletionStore) Update(db *gorm.DB, id uint, values map[string]any) error {
	return db.Model(&PendingDeletion{}).Where("id = ?", id).Updates(values).Error
}
