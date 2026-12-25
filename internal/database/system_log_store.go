package database

import (
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

type SystemLogStore struct{}

func NewSystemLogStore() *SystemLogStore { return &SystemLogStore{} }

type SystemLogQuery struct {
	Level    string
	Category string
	Search   string
	Limit    int
	Page     int
}

func (s *SystemLogStore) Build(level, category, message string, metadata any) SystemLog {
	var metaStr string
	if metadata != nil {
		if b, err := json.Marshal(metadata); err == nil {
			metaStr = string(b)
		}
	}
	return SystemLog{
		Level:    level,
		Category: category,
		Message:  message,
		Metadata: metaStr,
	}
}

func (s *SystemLogStore) Create(db *gorm.DB, level, category, message string, metadata any) error {
	entry := s.Build(level, category, message, metadata)
	return db.Create(&entry).Error
}

func (s *SystemLogStore) BatchCreate(db *gorm.DB, logs []SystemLog) error {
	if db == nil || len(logs) == 0 {
		return nil
	}
	return db.CreateInBatches(logs, 100).Error
}

func (s *SystemLogStore) List(db *gorm.DB, q SystemLogQuery) ([]SystemLog, int64, error) {
	var logs []SystemLog
	var total int64

	tx := db.Model(&SystemLog{})
	if q.Level != "" {
		tx = tx.Where("level = ?", q.Level)
	}
	if q.Category != "" {
		tx = tx.Where("category = ?", q.Category)
	}
	if q.Search != "" {
		tx = tx.Where("message LIKE ?", "%"+q.Search+"%")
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
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := (page - 1) * limit

	if err := tx.Order("created_at DESC").Offset(offset).Limit(limit).Find(&logs).Error; err != nil {
		return nil, 0, err
	}
	return logs, total, nil
}

func (s *SystemLogStore) Clear(db *gorm.DB) error {
	return db.Exec("DELETE FROM system_logs").Error
}

func (s *SystemLogStore) DeleteOlderThan(db *gorm.DB, days int) (int64, error) {
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	return deleteOlderThanBatched(db, "system_logs", "id", "created_at", cutoff, "", defaultCleanupBatchSize)
}

func (s *SystemLogStore) CountByLevel(db *gorm.DB) (map[string]int64, error) {
	type result struct {
		Level string
		Count int64
	}
	var results []result
	if err := db.Model(&SystemLog{}).Select("level, count(*) as count").Group("level").Find(&results).Error; err != nil {
		return nil, err
	}
	m := make(map[string]int64, len(results))
	for _, r := range results {
		m[r.Level] = r.Count
	}
	return m, nil
}
