package database

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
)

type CustomPTSiteAdapterStore struct{}

func NewCustomPTSiteAdapterStore() *CustomPTSiteAdapterStore { return &CustomPTSiteAdapterStore{} }

func (s *CustomPTSiteAdapterStore) List(db *gorm.DB) ([]CustomPTSiteAdapter, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	var items []CustomPTSiteAdapter
	err := db.Order("updated_at DESC, id ASC").Find(&items).Error
	return items, err
}

func (s *CustomPTSiteAdapterStore) Get(db *gorm.DB, id string) (*CustomPTSiteAdapter, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	var item CustomPTSiteAdapter
	err := db.Where("id = ?", strings.ToLower(strings.TrimSpace(id))).First(&item).Error
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// ImportOrReplace 导入新适配包或替换已有适配包：
// - 导入与替换默认停用（Enabled=false）以保障安全
// - 替换时自动保留上一版本 PackageJSON/Version 以便一键回退，且保留已有本机 SettingsJSON
func (s *CustomPTSiteAdapterStore) ImportOrReplace(db *gorm.DB, id, name, version, description, packageJSON string) (*CustomPTSiteAdapter, bool, error) {
	if db == nil {
		return nil, false, errors.New("database not initialized")
	}
	normID := strings.ToLower(strings.TrimSpace(id))
	now := time.Now()
	var existing CustomPTSiteAdapter
	err := db.Where("id = ?", normID).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		rec := CustomPTSiteAdapter{
			ID:          normID,
			Name:        strings.TrimSpace(name),
			Version:     strings.TrimSpace(version),
			Description: strings.TrimSpace(description),
			Enabled:     false,
			PackageJSON: packageJSON,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if createErr := db.Create(&rec).Error; createErr != nil {
			return nil, false, createErr
		}
		return &rec, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	updates := map[string]any{
		"name":                  strings.TrimSpace(name),
		"version":               strings.TrimSpace(version),
		"description":           strings.TrimSpace(description),
		"enabled":               false,
		"previous_package_json": existing.PackageJSON,
		"previous_version":      existing.Version,
		"package_json":          packageJSON,
		"updated_at":            now,
	}
	if err := db.Model(&existing).Updates(updates).Error; err != nil {
		return nil, true, err
	}
	updated, err := s.Get(db, normID)
	return updated, true, err
}

func (s *CustomPTSiteAdapterStore) SetEnabled(db *gorm.DB, id string, enabled bool) (*CustomPTSiteAdapter, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	normID := strings.ToLower(strings.TrimSpace(id))
	tx := db.Model(&CustomPTSiteAdapter{}).Where("id = ?", normID).Updates(map[string]any{
		"enabled":    enabled,
		"updated_at": time.Now(),
	})
	if tx.Error != nil {
		return nil, tx.Error
	}
	if tx.RowsAffected == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	return s.Get(db, normID)
}

func (s *CustomPTSiteAdapterStore) UpdateSettings(db *gorm.DB, id, settingsJSON string) (*CustomPTSiteAdapter, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	normID := strings.ToLower(strings.TrimSpace(id))
	tx := db.Model(&CustomPTSiteAdapter{}).Where("id = ?", normID).Updates(map[string]any{
		"settings_json": settingsJSON,
		"updated_at":    time.Now(),
	})
	if tx.Error != nil {
		return nil, tx.Error
	}
	if tx.RowsAffected == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	return s.Get(db, normID)
}

// Rollback 回退到上一版本规则，并出于安全默认置为停用状态。
func (s *CustomPTSiteAdapterStore) Rollback(db *gorm.DB, id, prevName, prevVersion, prevDesc string) (*CustomPTSiteAdapter, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	normID := strings.ToLower(strings.TrimSpace(id))
	rec, err := s.Get(db, normID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(rec.PreviousPackageJSON) == "" {
		return nil, errors.New("当前适配包没有可回退的历史版本")
	}
	updates := map[string]any{
		"name":                  strings.TrimSpace(prevName),
		"version":               strings.TrimSpace(prevVersion),
		"description":           strings.TrimSpace(prevDesc),
		"enabled":               false,
		"package_json":          rec.PreviousPackageJSON,
		"previous_package_json": rec.PackageJSON,
		"previous_version":      rec.Version,
		"updated_at":            time.Now(),
	}
	if err := db.Model(&CustomPTSiteAdapter{}).Where("id = ?", normID).Updates(updates).Error; err != nil {
		return nil, err
	}
	return s.Get(db, normID)
}

func (s *CustomPTSiteAdapterStore) Delete(db *gorm.DB, id string) error {
	if db == nil {
		return errors.New("database not initialized")
	}
	tx := db.Where("id = ?", strings.ToLower(strings.TrimSpace(id))).Delete(&CustomPTSiteAdapter{})
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}
