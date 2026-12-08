package database

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type FileStore struct{}

func NewFileStore() *FileStore { return &FileStore{} }

func (s *FileStore) Create(db *gorm.DB, f *File) error {
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "fid"}},
		DoUpdates: clause.AssignmentColumns([]string{"cid", "name", "path", "size", "pick_code", "sha1", "is_dir", "type", "mod_time", "create_time", "thumb_url", "updated_at"}),
	}).Create(f).Error
}

func (s *FileStore) BatchCreate(db *gorm.DB, files []File) error {
	if len(files) == 0 {
		return nil
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "fid"}},
		DoUpdates: clause.AssignmentColumns([]string{"cid", "name", "path", "size", "pick_code", "sha1", "is_dir", "type", "mod_time", "create_time", "thumb_url", "updated_at"}),
	}).CreateInBatches(files, 100).Error
}

func (s *FileStore) GetByFID(db *gorm.DB, fid string) (*File, error) {
	var f File
	if err := db.Where("fid = ?", fid).First(&f).Error; err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *FileStore) GetByPath(db *gorm.DB, path string) (*File, error) {
	var f File
	if err := db.Where("path = ?", path).First(&f).Error; err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *FileStore) GetPickCodeByPath(db *gorm.DB, path string) (string, error) {
	var f File
	if err := db.Select("pick_code").Where("path = ?", path).First(&f).Error; err != nil {
		return "", err
	}
	return f.PickCode, nil
}

func (s *FileStore) ListByCID(db *gorm.DB, cid string) ([]File, error) {
	var files []File
	if err := db.Where("cid = ?", cid).Find(&files).Error; err != nil {
		return nil, err
	}
	return files, nil
}

func (s *FileStore) SearchByName(db *gorm.DB, name string, limit int) ([]File, error) {
	var files []File
	if limit <= 0 {
		limit = 100
	}
	if err := db.Where("name LIKE ?", "%"+name+"%").Limit(limit).Find(&files).Error; err != nil {
		return nil, err
	}
	return files, nil
}

func (s *FileStore) DeleteByFID(db *gorm.DB, fid string) error {
	return db.Where("fid = ?", fid).Delete(&File{}).Error
}

func (s *FileStore) Count(db *gorm.DB) (int64, error) {
	var count int64
	if err := db.Model(&File{}).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func (s *FileStore) DeleteByPathPrefix(db *gorm.DB, prefix string) error {
	return db.Where("path LIKE ?", prefix+"%").Delete(&File{}).Error
}
