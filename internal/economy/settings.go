package economy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

const settingsRowKey = "economy_settings_v2"

func (s *Service) GetSettings(ctx context.Context) Settings {
	def := DefaultSettings()
	if s == nil || s.db == nil {
		return def
	}
	var row database.EconomySetting
	err := s.db.WithContext(ctx).Where("key = ?", settingsRowKey).First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return def
		}
		return def
	}
	if strings.TrimSpace(row.Value) == "" {
		return def
	}
	if err := json.Unmarshal([]byte(row.Value), &def); err != nil {
		return DefaultSettings()
	}
	def.Normalize()
	return def
}

func (s *Service) SaveSettings(ctx context.Context, next Settings) (Settings, error) {
	next.Normalize()
	raw, err := json.Marshal(next)
	if err != nil {
		return next, err
	}
	now := s.now()
	row := database.EconomySetting{
		Key:       settingsRowKey,
		Value:     string(raw),
		UpdatedAt: now,
	}
	if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "key"}},
		DoUpdates: clause.Assignments(map[string]any{
			"value":      row.Value,
			"updated_at": now,
		}),
	}).Create(&row).Error; err != nil {
		return next, err
	}
	return next, nil
}
