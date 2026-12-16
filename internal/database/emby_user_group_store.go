package database

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrInviteUnavailable = errors.New("invite is unavailable")

type EmbyUserGroupStore struct{}

func NewEmbyUserGroupStore() *EmbyUserGroupStore { return &EmbyUserGroupStore{} }

type EmbyUserGroupWithMembers struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Members   []string  `json:"members"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *EmbyUserGroupStore) List(db *gorm.DB) ([]EmbyUserGroupWithMembers, error) {
	var groups []EmbyUserGroup
	if err := db.Order("created_at ASC").Find(&groups).Error; err != nil {
		return nil, err
	}

	var members []EmbyUserGroupMember
	if err := db.Order("created_at ASC").Find(&members).Error; err != nil {
		return nil, err
	}
	membersByGroup := make(map[string][]string)
	for _, member := range members {
		membersByGroup[member.GroupID] = append(membersByGroup[member.GroupID], member.UserID)
	}

	responses := make([]EmbyUserGroupWithMembers, 0, len(groups))
	for _, group := range groups {
		responses = append(responses, EmbyUserGroupWithMembers{
			ID:        group.ID,
			Name:      group.Name,
			Members:   membersByGroup[group.ID],
			CreatedAt: group.CreatedAt,
			UpdatedAt: group.UpdatedAt,
		})
	}
	return responses, nil
}

func (s *EmbyUserGroupStore) Create(db *gorm.DB, id, name string) (*EmbyUserGroup, error) {
	group := &EmbyUserGroup{ID: id, Name: name}
	return group, db.Create(group).Error
}

func (s *EmbyUserGroupStore) Delete(db *gorm.DB, groupID string) error {
	// 两次按条件删除可重复执行（删已删的行是空操作），整段重放安全。
	// 调用点是对外的管理接口（同步请求路径），所以用保守策略：最多重试 1 次。
	return RetryTransactionOnBusyWithPolicy(contextFromDB(db), InteractiveBusyRetryPolicy(), db, func(tx *gorm.DB) error {
		if err := tx.Where("group_id = ?", groupID).Delete(&EmbyUserGroupMember{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", groupID).Delete(&EmbyUserGroup{}).Error
	})
}

func (s *EmbyUserGroupStore) AddMember(db *gorm.DB, groupID, userID string) error {
	return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&EmbyUserGroupMember{
		GroupID: groupID,
		UserID:  userID,
	}).Error
}

func (s *EmbyUserGroupStore) RemoveMember(db *gorm.DB, groupID, userID string) error {
	return db.Where("group_id = ? AND user_id = ?", groupID, userID).Delete(&EmbyUserGroupMember{}).Error
}

func (s *EmbyUserGroupStore) GroupsByUser(db *gorm.DB) (map[string][]string, error) {
	var rows []struct {
		UserID    string
		GroupName string
	}
	if err := db.Table("emby_user_group_members AS m").
		Select("m.user_id, g.name AS group_name").
		Joins("JOIN emby_user_groups AS g ON g.id = m.group_id").
		Order("g.created_at ASC").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	groupsByUser := make(map[string][]string)
	for _, row := range rows {
		groupsByUser[row.UserID] = append(groupsByUser[row.UserID], row.GroupName)
	}
	return groupsByUser, nil
}

type EmbyInviteStore struct{}

func NewEmbyInviteStore() *EmbyInviteStore { return &EmbyInviteStore{} }

func (s *EmbyInviteStore) Create(db *gorm.DB, invite *EmbyInvite) error {
	return db.Create(invite).Error
}

func (s *EmbyInviteStore) Get(db *gorm.DB, code string) (*EmbyInvite, error) {
	var invite EmbyInvite
	if err := db.Where("code = ?", code).First(&invite).Error; err != nil {
		return nil, err
	}
	return &invite, nil
}

func (s *EmbyInviteStore) GetByTokenHash(db *gorm.DB, tokenHash string) (*EmbyInvite, error) {
	var invite EmbyInvite
	if err := db.Where("token_hash = ? AND token_hash <> ''", tokenHash).First(&invite).Error; err != nil {
		return nil, err
	}
	return &invite, nil
}

func (s *EmbyInviteStore) MarkInvitee(db *gorm.DB, code, userID, userName string) error {
	return db.Model(&EmbyInvite{}).Where("code = ?", code).Updates(map[string]any{
		"invitee_emby_user_id":   userID,
		"invitee_emby_user_name": userName,
		"updated_at":             time.Now(),
	}).Error
}

func (s *EmbyInviteStore) Revoke(db *gorm.DB, code string) error {
	return db.Model(&EmbyInvite{}).Where("code = ?", code).Updates(map[string]any{
		"is_active":  false,
		"updated_at": time.Now(),
	}).Error
}

func (s *EmbyInviteStore) List(db *gorm.DB) ([]EmbyInvite, error) {
	var invites []EmbyInvite
	err := db.Order("created_at DESC").Find(&invites).Error
	return invites, err
}

func (s *EmbyInviteStore) Delete(db *gorm.DB, code string) error {
	return db.Where("code = ?", code).Delete(&EmbyInvite{}).Error
}

func (s *EmbyInviteStore) Consume(db *gorm.DB, code string) error {
	now := time.Now()
	tx := db.Model(&EmbyInvite{}).
		Where("code = ? AND is_active = ? AND used_count < max_uses AND expires_at > ?", code, true, now).
		Updates(map[string]any{
			"used_count": gorm.Expr("used_count + 1"),
			"is_active":  gorm.Expr("CASE WHEN used_count + 1 >= max_uses THEN ? ELSE is_active END", false),
			"used_at":    now,
			"updated_at": now,
		})
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected != 1 {
		return ErrInviteUnavailable
	}
	return nil
}

func (s *EmbyInviteStore) Release(db *gorm.DB, code string) error {
	tx := db.Model(&EmbyInvite{}).Where("code = ? AND used_count > 0", code).Updates(map[string]any{
		"used_count": gorm.Expr("used_count - 1"),
		"is_active":  true,
		"updated_at": time.Now(),
	})
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected != 1 {
		return ErrInviteUnavailable
	}
	return nil
}
