package database

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PathPickCodeStore struct{}

func NewPathPickCodeStore() *PathPickCodeStore { return &PathPickCodeStore{} }

func (s *PathPickCodeStore) Set(db *gorm.DB, path, pickCode string) error {
	return s.SetWithGeneration(db, path, pickCode, 0)
}

func (s *PathPickCodeStore) SetWithGeneration(db *gorm.DB, path, pickCode string, generation int64) error {
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{"pick_code", "binding_generation", "updated_at"}),
	}).Create(&PathPickCode{Path: path, PickCode: pickCode, BindingGeneration: generation}).Error
}

func (s *PathPickCodeStore) Get(db *gorm.DB, path string) (string, error) {
	return s.GetForGeneration(db, path, 0)
}

func (s *PathPickCodeStore) GetForGeneration(db *gorm.DB, path string, minGeneration int64) (string, error) {
	var pp PathPickCode
	if err := db.Select("pick_code", "binding_generation").Where("path = ?", path).First(&pp).Error; err != nil {
		return "", err
	}
	if minGeneration > 0 && pp.BindingGeneration > 0 && pp.BindingGeneration < minGeneration {
		return "", gorm.ErrRecordNotFound
	}
	return pp.PickCode, nil
}

func (s *PathPickCodeStore) BatchSet(db *gorm.DB, entries []PathPickCode) error {
	if len(entries) == 0 {
		return nil
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{"pick_code", "binding_generation", "updated_at"}),
	}).CreateInBatches(entries, 100).Error
}

func (s *PathPickCodeStore) DeleteBeforeGeneration(db *gorm.DB, minGeneration int64) (int64, error) {
	if minGeneration <= 0 {
		return 0, nil
	}
	res := db.Where("binding_generation < ?", minGeneration).Delete(&PathPickCode{})
	return res.RowsAffected, res.Error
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
	cutoff := time.Now().Add(-olderThan)
	return deleteOlderThanBatched(db, "path_pickcode", "id", "updated_at", cutoff, "", defaultCleanupBatchSize)
}
