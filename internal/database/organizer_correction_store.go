package database

import (
	"errors"
	"strings"

	"gorm.io/gorm"
)

type OrganizerCorrectionStore struct{}

func NewOrganizerCorrectionStore() *OrganizerCorrectionStore { return &OrganizerCorrectionStore{} }

func (s *OrganizerCorrectionStore) Upsert(db *gorm.DB, c *OrganizerCorrection) error {
	if c == nil || strings.TrimSpace(c.NormalizedTitle) == "" || c.CorrectedTMDBID <= 0 {
		return nil
	}
	var existing OrganizerCorrection
	err := db.Where("normalized_title = ? AND media_year = ? AND media_type = ? AND bad_tmdb_id = ?",
		c.NormalizedTitle, c.MediaYear, c.MediaType, c.BadTMDBID).First(&existing).Error
	if err == nil {
		return db.Model(&existing).Updates(map[string]any{
			"corrected_tmdb_id": c.CorrectedTMDBID,
			"corrected_title":   c.CorrectedTitle,
		}).Error
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return db.Create(c).Error
}

func (s *OrganizerCorrectionStore) Find(db *gorm.DB, normalizedTitle string, mediaYear int, mediaType string) ([]OrganizerCorrection, error) {
	var rows []OrganizerCorrection
	tx := db.Where("normalized_title = ? AND media_type = ?", normalizedTitle, mediaType)
	if mediaYear > 0 {
		tx = tx.Where("media_year = ? OR media_year = 0", mediaYear)
	}
	err := tx.Order("media_year DESC, updated_at DESC, id DESC").Find(&rows).Error
	return rows, err
}
