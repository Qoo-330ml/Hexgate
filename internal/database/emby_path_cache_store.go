package database

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type EmbyPathCacheStore struct{}

func NewEmbyPathCacheStore() *EmbyPathCacheStore { return &EmbyPathCacheStore{} }

func (s *EmbyPathCacheStore) Set(db *gorm.DB, itemID, path115 string) error {
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "item_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"path_115", "updated_at"}),
	}).Create(&EmbyPathCache{ItemID: itemID, Path115: path115}).Error
}

func (s *EmbyPathCacheStore) Get(db *gorm.DB, itemID string) (string, error) {
	var e EmbyPathCache
	result := db.Select("path_115").Where("item_id = ?", itemID).Limit(1).Find(&e)
	if result.Error != nil {
		return "", result.Error
	}
	if result.RowsAffected == 0 {
		return "", gorm.ErrRecordNotFound
	}
	return e.Path115, nil
}

func (s *EmbyPathCacheStore) Delete(db *gorm.DB, itemID string) error {
	return db.Where("item_id = ?", itemID).Delete(&EmbyPathCache{}).Error
}

func (s *EmbyPathCacheStore) CleanExpired(db *gorm.DB, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)
	return deleteOlderThanBatched(db, "emby_path_cache", "id", "updated_at", cutoff, "", defaultCleanupBatchSize)
}

func (s *EmbyPathCacheStore) Count(db *gorm.DB) (int64, error) {
	var count int64
	if err := db.Model(&EmbyPathCache{}).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}
