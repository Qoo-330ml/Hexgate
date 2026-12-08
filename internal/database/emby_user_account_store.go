package database

import (
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type EmbyUserAccountStore struct{}

func NewEmbyUserAccountStore() *EmbyUserAccountStore { return &EmbyUserAccountStore{} }

func (s *EmbyUserAccountStore) UpsertLogin(db *gorm.DB, embyUserID, embyUserName string) (*EmbyUserAccount, error) {
	now := time.Now()
	account := &EmbyUserAccount{
		EmbyUserID:   embyUserID,
		EmbyUserName: embyUserName,
		DisplayName:  embyUserName,
		AvatarURL:    DefaultAvatarURL(embyUserID),
		Role:         "user",
		Enabled:      true,
		LastLoginAt:  &now,
	}
	if err := db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "emby_user_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"emby_user_name": embyUserName,
			"enabled":        true,
			"last_login_at":  now,
			"updated_at":     now,
		}),
	}).Create(account).Error; err != nil {
		return nil, err
	}
	result, err := s.GetByEmbyUserID(db, embyUserID)
	if err != nil {
		return nil, err
	}
	if IsLegacyAvatarURL(result.AvatarURL) || IsLegacyDefaultAvatarURL(embyUserID, result.AvatarURL) {
		result.AvatarURL = DefaultAvatarURL(embyUserID)
		if err := db.Model(&EmbyUserAccount{}).Where("emby_user_id = ?", embyUserID).Update("avatar_url", result.AvatarURL).Error; err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *EmbyUserAccountStore) SaveProfile(db *gorm.DB, embyUserID, displayName, email, avatarURL, theme, uiTheme string) error {
	if IsLegacyAvatarURL(avatarURL) || IsDefaultAvatarURL(embyUserID, avatarURL) {
		avatarURL = DefaultAvatarURL(embyUserID)
	}
	return db.Model(&EmbyUserAccount{}).Where("emby_user_id = ?", embyUserID).Updates(map[string]any{
		"display_name": displayName,
		"email":        email,
		"avatar_url":   avatarURL,
		"theme":        theme,
		"ui_theme":     uiTheme,
	}).Error
}

func (s *EmbyUserAccountStore) GetByEmbyUserID(db *gorm.DB, embyUserID string) (*EmbyUserAccount, error) {
	var account EmbyUserAccount
	if err := db.Where("emby_user_id = ?", embyUserID).First(&account).Error; err != nil {
		return nil, err
	}
	return &account, nil
}

// DeleteLocal removes Hexgate's account and local control state without making
// any request to the configured Emby server. This is intentionally separate
// from deleting a user in Emby, because the stored ID may belong to a retired
// Emby server after a configuration switch.
func (s *EmbyUserAccountStore) DeleteLocal(db *gorm.DB, embyUserID string) error {
	embyUserID = strings.TrimSpace(embyUserID)
	if embyUserID == "" {
		return fmt.Errorf("Emby 用户 ID 为空")
	}
	// 三张表都是按 user_id 删除，重放是空操作，可以安全地用 busy 重试兜住。
	// 调用点是对外的管理接口（同步请求路径），所以用保守策略：最多重试 1 次。
	return RetryTransactionOnBusyWithPolicy(contextFromDB(db), InteractiveBusyRetryPolicy(), db, func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", embyUserID).Delete(&EmbyUserGroupMember{}).Error; err != nil {
			return err
		}
		if err := tx.Where("emby_user_id = ?", embyUserID).Delete(&EmbyUserBanState{}).Error; err != nil {
			return err
		}
		return tx.Where("emby_user_id = ?", embyUserID).Delete(&EmbyUserAccount{}).Error
	})
}

func (s *EmbyUserAccountStore) ListBound(db *gorm.DB) ([]EmbyUserAccount, error) {
	var accounts []EmbyUserAccount
	err := db.Where("enabled = ? AND cookie <> ''", true).Find(&accounts).Error
	return accounts, err
}

func (s *EmbyUserAccountStore) ListAll(db *gorm.DB) ([]EmbyUserAccount, error) {
	var accounts []EmbyUserAccount
	err := db.Where("enabled = ?", true).Order("last_login_at DESC, updated_at DESC").Find(&accounts).Error
	return accounts, err
}

func (s *EmbyUserAccountStore) SaveCookie(db *gorm.DB, embyUserID, cookie, accountName, accountUserID, accountUserName string) error {
	now := time.Now()
	return db.Model(&EmbyUserAccount{}).Where("emby_user_id = ?", embyUserID).Updates(map[string]any{
		"cookie":            cookie,
		"account_name":      accountName,
		"account_user_id":   accountUserID,
		"account_user_name": accountUserName,
		"bound_at":          now,
		"updated_at":        now,
	}).Error
}

func (s *EmbyUserAccountStore) ClearCookie(db *gorm.DB, embyUserID string) error {
	return db.Model(&EmbyUserAccount{}).Where("emby_user_id = ?", embyUserID).Updates(map[string]any{
		"cookie":            "",
		"account_name":      "",
		"account_user_id":   "",
		"account_user_name": "",
		"bound_at":          nil,
	}).Error
}

func (s *EmbyUserAccountStore) SetExpiry(db *gorm.DB, embyUserID string, expiresAt *time.Time, neverExpires bool) error {
	now := time.Now()
	account := &EmbyUserAccount{
		EmbyUserID:   embyUserID,
		EmbyUserName: embyUserID,
		DisplayName:  embyUserID,
		Role:         "user",
		Enabled:      true,
		ExpiresAt:    expiresAt,
		NeverExpires: neverExpires,
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "emby_user_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"expires_at":    expiresAt,
			"never_expires": neverExpires,
			"updated_at":    now,
		}),
	}).Create(account).Error
}

func (s *EmbyUserAccountStore) SetIPThreshold(db *gorm.DB, embyUserID string, threshold int) error {
	now := time.Now()
	account := &EmbyUserAccount{
		EmbyUserID:   embyUserID,
		EmbyUserName: embyUserID,
		DisplayName:  embyUserID,
		Role:         "user",
		Enabled:      true,
		IPThreshold:  threshold,
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "emby_user_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"ip_threshold": threshold,
			"updated_at":   now,
		}),
	}).Create(account).Error
}

func EmbyUserAccountExpired(account EmbyUserAccount, now time.Time) bool {
	if account.NeverExpires || account.ExpiresAt == nil {
		return false
	}
	local := now.Local()
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	expiry := account.ExpiresAt.Local()
	expiryDate := time.Date(expiry.Year(), expiry.Month(), expiry.Day(), 0, 0, 0, 0, local.Location())
	return expiryDate.Before(today)
}
