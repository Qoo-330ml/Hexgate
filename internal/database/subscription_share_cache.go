package database

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ShareListCacheStatusOK      = "ok"
	ShareListCacheStatusExpired = "expired"
	ShareListCacheStatusBanned  = "banned"
)

// EncodeShareCacheJSON marshals v as gzip-compressed JSON for compact SQLite persistence.
func EncodeShareCacheJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeShareCacheJSON decompresses gzip JSON produced by EncodeShareCacheJSON into out.
func DecodeShareCacheJSON(gzData []byte, out any) error {
	if len(gzData) == 0 {
		return nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		return err
	}
	defer zr.Close()
	raw, err := io.ReadAll(zr)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func normalizeShareCodeKey(code string) string {
	return strings.ToLower(strings.TrimSpace(code))
}

func normalizeUnitKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		norm := strings.ToLower(strings.TrimSpace(k))
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	sort.Strings(out)
	return out
}

// DecodeShareSkipUnits parses CheckedUnitsJSON into normalized unit keys.
func DecodeShareSkipUnits(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return nil
	}
	return normalizeUnitKeys(keys)
}

// GetShareListCache loads an unexpired share_list cache row by normalized share_code.
// Returns (nil, nil) when absent or expired.
func (s *SubscriptionStore) GetShareListCache(db *gorm.DB, shareCode string, now time.Time) (*SubscriptionShareListCache, error) {
	if db == nil {
		return nil, nil
	}
	code := normalizeShareCodeKey(shareCode)
	if code == "" {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	var row SubscriptionShareListCache
	err := db.Where("share_code = ?", code).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !now.Before(row.ExpiresAt) {
		return nil, nil
	}
	return &row, nil
}

// UpsertShareListCache inserts or refreshes a share_list cache row keyed by share_code.
func (s *SubscriptionStore) UpsertShareListCache(db *gorm.DB, row *SubscriptionShareListCache) error {
	if db == nil || row == nil {
		return nil
	}
	code := normalizeShareCodeKey(row.ShareCode)
	if code == "" {
		return nil
	}
	rec := *row
	rec.ShareCode = code
	if strings.TrimSpace(rec.Provider) == "" {
		rec.Provider = "115"
	}
	if strings.TrimSpace(rec.Status) == "" {
		rec.Status = ShareListCacheStatusOK
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = time.Now()
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "share_code"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"provider",
			"status",
			"share_title",
			"entries_gzip",
			"expires_at",
			"updated_at",
		}),
	}).Create(&rec).Error
}

// PruneExpiredShareListCache removes expired rows from subscription_share_list_cache.
func (s *SubscriptionStore) PruneExpiredShareListCache(db *gorm.DB, now time.Time) (int64, error) {
	if db == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	res := db.Where("expires_at <= ?", now).Delete(&SubscriptionShareListCache{})
	return res.RowsAffected, res.Error
}

// GetShareSkip loads an unexpired no-match skip record for (subscriptionID, shareCode).
// Returns (nil, nil) when absent or expired.
func (s *SubscriptionStore) GetShareSkip(db *gorm.DB, subscriptionID uint, shareCode string, now time.Time) (*SubscriptionShareSkip, error) {
	if db == nil || subscriptionID == 0 {
		return nil, nil
	}
	code := normalizeShareCodeKey(shareCode)
	if code == "" {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	var row SubscriptionShareSkip
	err := db.Where("subscription_id = ? AND share_code = ?", subscriptionID, code).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !now.Before(row.ExpiresAt) {
		return nil, nil
	}
	return &row, nil
}

// MergeShareSkipUnits records that shareCode matched none of unitKeys for subscriptionID.
// Existing unexpired unit keys are merged (deduplicated union) and HitCount is incremented;
// expired rows are replaced cleanly with the new unitKeys.
func (s *SubscriptionStore) MergeShareSkipUnits(db *gorm.DB, subscriptionID uint, shareCode string, unitKeys []string, expiresAt, now time.Time) error {
	if db == nil || subscriptionID == 0 {
		return nil
	}
	code := normalizeShareCodeKey(shareCode)
	normNew := normalizeUnitKeys(unitKeys)
	if code == "" || len(normNew) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var existing SubscriptionShareSkip
		err := tx.Where("subscription_id = ? AND share_code = ?", subscriptionID, code).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			encoded, mErr := json.Marshal(normNew)
			if mErr != nil {
				return mErr
			}
			rec := SubscriptionShareSkip{
				SubscriptionID:   subscriptionID,
				ShareCode:        code,
				CheckedUnitsJSON: string(encoded),
				HitCount:         1,
				ExpiresAt:        expiresAt,
				UpdatedAt:        now,
			}
			return tx.Create(&rec).Error
		}
		if err != nil {
			return err
		}

		merged := normNew
		hitCount := 1
		if now.Before(existing.ExpiresAt) {
			merged = normalizeUnitKeys(append(DecodeShareSkipUnits(existing.CheckedUnitsJSON), normNew...))
			hitCount = existing.HitCount + 1
			if existing.ExpiresAt.After(expiresAt) {
				expiresAt = existing.ExpiresAt
			}
		}
		encoded, mErr := json.Marshal(merged)
		if mErr != nil {
			return mErr
		}
		return tx.Model(&SubscriptionShareSkip{}).
			Where("id = ?", existing.ID).
			Updates(map[string]any{
				"checked_units_json": string(encoded),
				"hit_count":          hitCount,
				"expires_at":         expiresAt,
				"updated_at":         now,
			}).Error
	})
}

// PruneExpiredShareSkips removes expired rows from subscription_share_skips.
func (s *SubscriptionStore) PruneExpiredShareSkips(db *gorm.DB, now time.Time) (int64, error) {
	if db == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	res := db.Where("expires_at <= ?", now).Delete(&SubscriptionShareSkip{})
	return res.RowsAffected, res.Error
}
