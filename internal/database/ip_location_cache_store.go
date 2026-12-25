package database

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type IPLocationCacheStore struct{}

func NewIPLocationCacheStore() *IPLocationCacheStore {
	return &IPLocationCacheStore{}
}

func (s *IPLocationCacheStore) GetValid(db *gorm.DB, ip string, now time.Time) (*IPLocationCache, error) {
	var cache IPLocationCache
	if err := db.Where("ip = ? AND expires_at > ?", ip, now).First(&cache).Error; err != nil {
		return nil, err
	}
	return &cache, nil
}

func (s *IPLocationCacheStore) Upsert(db *gorm.DB, cache *IPLocationCache) error {
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "ip"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"provider",
			"location",
			"district",
			"street",
			"isp",
			"latitude",
			"longitude",
			"formatted",
			"uploaded_at",
			"expires_at",
			"updated_at",
		}),
	}).Create(cache).Error
}

func (s *IPLocationCacheStore) MarkUploaded(db *gorm.DB, ip string, uploadedAt time.Time) error {
	return db.Model(&IPLocationCache{}).Where("ip = ?", ip).Update("uploaded_at", uploadedAt).Error
}

func (s *IPLocationCacheStore) CleanExpired(db *gorm.DB, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)
	return deleteOlderThanBatched(db, "ip_location_cache", "ip", "expires_at", cutoff, "", defaultCleanupBatchSize)
}
