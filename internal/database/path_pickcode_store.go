package database

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PathPickCodeStore struct{}

func NewPathPickCodeStore() *PathPickCodeStore { return &PathPickCodeStore{} }

func (s *PathPickCodeStore) Set(db *gorm.DB, path, pickCode string) error {
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{"pick_code", "updated_at"}),
	}).Create(&PathPickCode{Path: path, PickCode: pickCode}).Error
}

func (s *PathPickCodeStore) Get(db *gorm.DB, path string) (string, error) {
	var pp PathPickCode
	if err := db.Select("pick_code").Where("path = ?", path).First(&pp).Error; err != nil {
		return "", err
	}
	return pp.PickCode, nil
}

func (s *PathPickCodeStore) BatchSet(db *gorm.DB, entries []PathPickCode) error {
	if len(entries) == 0 {
		return nil
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{"pick_code", "updated_at"}),
	}).CreateInBatches(entries, 100).Error
}

func (s *PathPickCodeStore) ListAll(db *gorm.DB) ([]PathPickCode, error) {
	var entries []PathPickCode
	if err := db.Find(&entries).Error; err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *PathPickCodeStore) Delete(db *gorm.DB, path string) error {
	return db.Where("path = ?", path).Delete(&PathPickCode{}).Error
}

func (s *PathPickCodeStore) Count(db *gorm.DB) (int64, error) {
	var count int64
	if err := db.Model(&PathPickCode{}).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func (s *PathPickCodeStore) CleanExpired(db *gorm.DB, olderThan time.Duration) (int64, error) {
	result := db.Where("updated_at < ?", time.Now().Add(-olderThan)).Delete(&PathPickCode{})
	return result.RowsAffected, result.Error
}
