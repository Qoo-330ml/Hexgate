package database

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type UserPreferenceStore struct{}

func NewUserPreferenceStore() *UserPreferenceStore { return &UserPreferenceStore{} }

func (s *UserPreferenceStore) Get(db *gorm.DB, userKey, prefKey string) (*UserPreference, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	var item UserPreference
	err := db.Where("user_key = ? AND pref_key = ?", strings.TrimSpace(userKey), strings.TrimSpace(prefKey)).First(&item).Error
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *UserPreferenceStore) ListByUser(db *gorm.DB, userKey string) ([]UserPreference, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	var items []UserPreference
	err := db.Where("user_key = ?", strings.TrimSpace(userKey)).Order("pref_key ASC").Find(&items).Error
	return items, err
}

func (s *UserPreferenceStore) Upsert(db *gorm.DB, userKey, prefKey, valueJSON string) (*UserPreference, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	now := time.Now()
	item := UserPreference{
		UserKey:   strings.TrimSpace(userKey),
		PrefKey:   strings.TrimSpace(prefKey),
		ValueJSON: valueJSON,
		UpdatedAt: now,
	}
	err := db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "user_key"}, {Name: "pref_key"}},
		DoUpdates: clause.Assignments(map[string]any{
			"value_json": valueJSON,
			"updated_at": now,
		}),
	}).Create(&item).Error
	if err != nil {
		return nil, err
	}
	return s.Get(db, item.UserKey, item.PrefKey)
}

func (s *UserPreferenceStore) Delete(db *gorm.DB, userKey, prefKey string) error {
	if db == nil {
		return errors.New("database not initialized")
	}
	return db.Where("user_key = ? AND pref_key = ?", strings.TrimSpace(userKey), strings.TrimSpace(prefKey)).Delete(&UserPreference{}).Error
}
