package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

// ListShopItems lists points shop items ordered by sort_order, cost_granules.
func (s *Service) ListShopItems(ctx context.Context, includeDisabled bool) ([]database.PointsShopItem, error) {
	q := s.db.WithContext(ctx).Where("deleted_at IS NULL")
	if !includeDisabled {
		q = q.Where("enabled = ?", true)
	}
	items := make([]database.PointsShopItem, 0)
	if err := q.Order("sort_order ASC, cost_granules ASC, id ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	if items == nil {
		items = make([]database.PointsShopItem, 0)
	}
	return items, nil
}

func (s *Service) GetShopItem(ctx context.Context, id string) (*database.PointsShopItem, error) {
	var item database.PointsShopItem
	err := s.db.WithContext(ctx).Where("id = ? AND deleted_at IS NULL", strings.TrimSpace(id)).First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrShopItemNotFound
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *Service) SaveShopItem(ctx context.Context, item *database.PointsShopItem) (*database.PointsShopItem, error) {
	if item == nil {
		return nil, ErrInvalidParam
	}
	item.Name = strings.TrimSpace(item.Name)
	item.ItemType = strings.TrimSpace(item.ItemType)
	if item.Name == "" || item.CostGranules < 0 {
		return nil, fmt.Errorf("%w: 商品名称不能为空且积分消耗不能为负", ErrInvalidParam)
	}
	switch item.ItemType {
	case ItemTypeRenewDays, ItemTypeIPBoostTemp, ItemTypeIPBoostPerm, ItemTypeGroupTrial, ItemTypeUnbanPack, ItemTypeInviteCode:
	default:
		return nil, fmt.Errorf("%w: 不支持的积分商品类型 %s", ErrInvalidParam, item.ItemType)
	}
	if strings.TrimSpace(item.FeaturesJSON) == "" {
		item.FeaturesJSON = "[]"
	}
	now := s.now()
	if strings.TrimSpace(item.ID) == "" {
		item.ID = generateID("psi")
		item.CreatedAt = now
		item.UpdatedAt = now
		if err := s.db.WithContext(ctx).Create(item).Error; err != nil {
			return nil, err
		}
		return item, nil
	}

	var existing database.PointsShopItem
	if err := s.db.WithContext(ctx).Where("id = ? AND deleted_at IS NULL", item.ID).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrShopItemNotFound
		}
		return nil, err
	}
	updates := map[string]any{
		"name":           item.Name,
		"description":    item.Description,
		"item_type":      item.ItemType,
		"cost_granules":  item.CostGranules,
		"duration_days":  item.DurationDays,
		"ip_delta":       item.IPDelta,
		"group_id":       strings.TrimSpace(item.GroupID),
		"valid_days":     item.ValidDays,
		"stock":          item.Stock,
		"per_user_limit": item.PerUserLimit,
		"badge":          strings.TrimSpace(item.Badge),
		"features_json":  item.FeaturesJSON,
		"enabled":        item.Enabled,
		"sort_order":     item.SortOrder,
		"updated_at":     now,
	}
	if err := s.db.WithContext(ctx).Model(&database.PointsShopItem{}).Where("id = ?", item.ID).Updates(updates).Error; err != nil {
		return nil, err
	}
	return s.GetShopItem(ctx, item.ID)
}

func (s *Service) DeleteShopItem(ctx context.Context, id string) error {
	now := s.now()
	res := s.db.WithContext(ctx).Model(&database.PointsShopItem{}).
		Where("id = ? AND deleted_at IS NULL", strings.TrimSpace(id)).
		Updates(map[string]any{"deleted_at": now, "enabled": false, "updated_at": now})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrShopItemNotFound
	}
	return nil
}

// SeedDefaultShopItems inserts default starter items if the shop is currently empty.
func (s *Service) SeedDefaultShopItems(ctx context.Context) (int, error) {
	var count int64
	if err := s.db.WithContext(ctx).Model(&database.PointsShopItem{}).Where("deleted_at IS NULL").Count(&count).Error; err != nil {
		return 0, err
	}
	if count > 0 {
		return 0, nil
	}
	now := s.now()
	defaults := []database.PointsShopItem{
		{
			ID:           "psi_renew_7d",
			Name:         "7 天会员续费卡",
			Description:  "立即为当前 Emby 账号延长 7 天有效期，并清零宽限扣分天数。",
			ItemType:     ItemTypeRenewDays,
			CostGranules: 80,
			DurationDays: 7,
			Badge:        "入门热门",
			FeaturesJSON: marshalJSON([]string{"立即到账，有效期顺延 7 天", "清零到期宽限扣分计数"}),
			Enabled:      true,
			SortOrder:    10,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
		{
			ID:           "psi_renew_30d",
			Name:         "30 天会员续费卡",
			Description:  "使用积分直接续费一个月，适合长期活跃用户。",
			ItemType:     ItemTypeRenewDays,
			CostGranules: 260,
			DurationDays: 30,
			Badge:        "超值推荐",
			FeaturesJSON: marshalJSON([]string{"有效期顺延 30 天", "折合每日不到 9 积分"}),
			Enabled:      true,
			SortOrder:    20,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
		{
			ID:           "psi_ip_boost_7d",
			Name:         "双设备并发体验（7 天）",
			Description:  "临时提升 +1 同时在线 IP 上限，7 天后系统自动回退。",
			ItemType:     ItemTypeIPBoostTemp,
			CostGranules: 100,
			DurationDays: 7,
			IPDelta:      1,
			Badge:        "限时扩容",
			FeaturesJSON: marshalJSON([]string{"并发 IP 上限 +1", "到期自动恢复原上限"}),
			Enabled:      true,
			SortOrder:    30,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
		{
			ID:           "psi_ip_boost_perm",
			Name:         "永久并发上限 +1",
			Description:  "永久为账号增加 1 个同时在线 IP 并发名额。",
			ItemType:     ItemTypeIPBoostPerm,
			CostGranules: 600,
			IPDelta:      1,
			PerUserLimit: 3,
			Badge:        "永久特权",
			FeaturesJSON: marshalJSON([]string{"并发 IP 上限永久 +1", "单账号最多兑换 3 次"}),
			Enabled:      true,
			SortOrder:    40,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
		{
			ID:           "psi_unban_pack",
			Name:         "到期封禁自助解封包",
			Description:  "仅适用于因到期宽限耗尽触发的自动封禁，解封并赠送 3 天缓冲期。",
			ItemType:     ItemTypeUnbanPack,
			CostGranules: 150,
			DurationDays: 3,
			Badge:        "自助救急",
			FeaturesJSON: marshalJSON([]string{"立即恢复 Emby 登录", "赠送 3 天缓冲期，清零宽限天数"}),
			Enabled:      true,
			SortOrder:    50,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
		{
			ID:           "psi_invite_code",
			Name:         "个人邀请码（1 枚）",
			Description:  "生成 1 枚专属注册邀请链接，好友首次现金付费后您可获实付 10% 等值积分返利。",
			ItemType:     ItemTypeInviteCode,
			CostGranules: 200,
			ValidDays:    7,
			Badge:        "邀新返利",
			FeaturesJSON: marshalJSON([]string{"生成专属注册链接", "好友首次现金付费返 10% 等值积分"}),
			Enabled:      true,
			SortOrder:    60,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
	}
	if err := s.db.WithContext(ctx).Create(&defaults).Error; err != nil {
		return 0, err
	}
	return len(defaults), nil
}

// RedeemItem atomically consumes user points and applies the shop item entitlement.
func (s *Service) RedeemItem(ctx context.Context, userID, userName, itemID string) (*database.PointsRedeemOrder, error) {
	cfg := s.GetSettings(ctx)
	if !cfg.Enabled {
		return nil, ErrEconomyDisabled
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidParam
	}

	item, err := s.GetShopItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if !item.Enabled {
		return nil, ErrShopItemNotFound
	}

	// Unban pack delegates to the strict SelfUnban flow (with item's custom cost/days).
	if item.ItemType == ItemTypeUnbanPack {
		return s.redeemUnbanPack(ctx, userID, userName, item)
	}

	now := s.now()
	orderID := generateID("pro")
	var created *database.PointsRedeemOrder
	var needEnableEmby bool
	var needPoolReload bool

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Check ban status.
		var ban database.EmbyUserBanState
		hasActiveBan := false
		if err := tx.Where("emby_user_id = ? AND active = ?", userID, true).First(&ban).Error; err == nil {
			hasActiveBan = true
			if ban.Reason != BanReasonExpiredGrace {
				return ErrBanBlocksAction
			}
			// Grace-banned user can only redeem renew_days (which auto-unbans) or unban_pack.
			if item.ItemType != ItemTypeRenewDays {
				return ErrBanBlocksAction
			}
		}

		// Load account.
		var acct database.EmbyUserAccount
		if err := tx.Where("emby_user_id = ?", userID).First(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrInsufficientPoints
			}
			return err
		}
		if strings.TrimSpace(acct.EmbyUserName) != "" && userName == "" {
			userName = acct.EmbyUserName
		}

		// Per-user limit check.
		if item.PerUserLimit > 0 {
			var usedCount int64
			if err := tx.Model(&database.PointsRedeemOrder{}).
				Where("emby_user_id = ? AND item_id = ?", userID, item.ID).
				Count(&usedCount).Error; err != nil {
				return err
			}
			if int(usedCount) >= item.PerUserLimit {
				return ErrShopLimitReached
			}
		}

		// Pre-validate item-specific constraints BEFORE stock/points mutation.
		switch item.ItemType {
		case ItemTypeRenewDays:
			if acct.NeverExpires {
				return ErrAlreadyPermanent
			}
			if item.DurationDays <= 0 {
				return fmt.Errorf("%w: 续费天数配置无效", ErrInvalidParam)
			}
		case ItemTypeIPBoostTemp:
			if item.IPDelta <= 0 || item.DurationDays <= 0 {
				return fmt.Errorf("%w: 并发增量或体验天数无效", ErrInvalidParam)
			}
		case ItemTypeIPBoostPerm:
			if item.IPDelta <= 0 {
				return fmt.Errorf("%w: 并发增量无效", ErrInvalidParam)
			}
		case ItemTypeGroupTrial:
			if strings.TrimSpace(item.GroupID) == "" || item.DurationDays <= 0 {
				return fmt.Errorf("%w: 分组或体验天数未配置", ErrInvalidParam)
			}
			var grp database.EmbyUserGroup
			if err := tx.Where("id = ?", strings.TrimSpace(item.GroupID)).First(&grp).Error; err != nil {
				return fmt.Errorf("目标用户分组不存在")
			}
		case ItemTypeInviteCode:
			// valid
		default:
			return fmt.Errorf("%w: 不支持的商品类型", ErrInvalidParam)
		}

		// Reserve stock atomically if limited.
		if item.Stock > 0 {
			res := tx.Model(&database.PointsShopItem{}).
				Where("id = ? AND sold < stock AND enabled = ?", item.ID, true).
				Updates(map[string]any{
					"sold":       gorm.Expr("sold + 1"),
					"updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return ErrShopItemSoldOut
			}
		} else {
			_ = tx.Model(&database.PointsShopItem{}).
				Where("id = ?", item.ID).
				Updates(map[string]any{"sold": gorm.Expr("sold + 1"), "updated_at": now}).Error
		}

		// Deduct points atomically.
		if item.CostGranules > 0 {
			if _, _, err := s.adjustGranulesTx(tx, AdjustRequest{
				EmbyUserID:     userID,
				EmbyUserName:   userName,
				Delta:          -item.CostGranules,
				Type:           TxTypeShopRedeem,
				RelatedType:    "points_shop_item",
				RelatedID:      item.ID,
				RelatedOrderID: orderID,
				IdempotencyKey: fmt.Sprintf("redeem:%s", orderID),
				Note:           fmt.Sprintf("积分商城兑换「%s」", item.Name),
				Operator:       userName,
			}); err != nil {
				return err
			}
		}

		order := &database.PointsRedeemOrder{
			ID:           orderID,
			EmbyUserID:   userID,
			EmbyUserName: userName,
			ItemID:       item.ID,
			ItemName:     item.Name,
			ItemType:     item.ItemType,
			CostGranules: item.CostGranules,
			Status:       RedeemStatusDone,
			CreatedAt:    now,
			UpdatedAt:    now,
		}

		switch item.ItemType {
		case ItemTypeRenewDays:
			base := now
			if acct.ExpiresAt != nil && acct.ExpiresAt.After(now) {
				base = *acct.ExpiresAt
			}
			newExp := base.AddDate(0, 0, item.DurationDays)
			if err := tx.Model(&database.EmbyUserAccount{}).
				Where("emby_user_id = ?", userID).
				Updates(map[string]any{
					"expires_at":          newExp,
					"never_expires":       false,
					"grace_deducted_days": 0,
					"grace_started_at":    nil,
					"updated_at":          now,
				}).Error; err != nil {
				return err
			}
			if hasActiveBan && ban.Reason == BanReasonExpiredGrace {
				_ = tx.Model(&database.EmbyUserBanState{}).
					Where("emby_user_id = ? AND active = ? AND reason = ?", userID, true, BanReasonExpiredGrace).
					Updates(map[string]any{"active": false, "cleared_at": now, "updated_at": now}).Error
				needEnableEmby = true
			}
			order.ResultSummary = fmt.Sprintf("已续费 +%d 天，有效期至 %s", item.DurationDays, newExp.Local().Format("2006-01-02"))
			order.ResultJSON = marshalJSON(map[string]any{
				"duration_days":   item.DurationDays,
				"prev_expires_at": acct.ExpiresAt,
				"new_expires_at":  newExp,
				"auto_unbanned":   needEnableEmby,
			})

		case ItemTypeIPBoostTemp:
			newThreshold := acct.IPThreshold + item.IPDelta
			if err := tx.Model(&database.EmbyUserAccount{}).
				Where("emby_user_id = ?", userID).
				Updates(map[string]any{"ip_threshold": newThreshold, "updated_at": now}).Error; err != nil {
				return err
			}
			exp := now.AddDate(0, 0, item.DurationDays)
			order.Status = RedeemStatusActive
			order.ExpiresAt = &exp
			order.RevertPayloadJSON = marshalJSON(map[string]any{"ip_delta": item.IPDelta})
			order.ResultSummary = fmt.Sprintf("并发上限临时 +%d（当前 %d），%s 自动恢复", item.IPDelta, newThreshold, exp.Local().Format("2006-01-02"))
			order.ResultJSON = marshalJSON(map[string]any{
				"ip_delta":      item.IPDelta,
				"new_threshold": newThreshold,
				"expires_at":    exp,
			})

		case ItemTypeIPBoostPerm:
			newThreshold := acct.IPThreshold + item.IPDelta
			if err := tx.Model(&database.EmbyUserAccount{}).
				Where("emby_user_id = ?", userID).
				Updates(map[string]any{"ip_threshold": newThreshold, "updated_at": now}).Error; err != nil {
				return err
			}
			order.ResultSummary = fmt.Sprintf("并发上限永久 +%d（当前 %d）", item.IPDelta, newThreshold)
			order.ResultJSON = marshalJSON(map[string]any{
				"ip_delta":      item.IPDelta,
				"new_threshold": newThreshold,
			})

		case ItemTypeGroupTrial:
			gid := strings.TrimSpace(item.GroupID)
			var existingMember database.EmbyUserGroupMember
			alreadyMember := tx.Where("group_id = ? AND user_id = ?", gid, userID).First(&existingMember).Error == nil
			if !alreadyMember {
				if err := tx.Create(&database.EmbyUserGroupMember{
					GroupID: gid,
					UserID:  userID,
				}).Error; err != nil {
					return err
				}
				needPoolReload = true
			}
			exp := now.AddDate(0, 0, item.DurationDays)
			order.Status = RedeemStatusActive
			order.ExpiresAt = &exp
			order.RevertPayloadJSON = marshalJSON(map[string]any{
				"group_id":       gid,
				"already_member": alreadyMember,
			})
			order.ResultSummary = fmt.Sprintf("已加入分组体验 %d 天，%s 到期自动退出", item.DurationDays, exp.Local().Format("2006-01-02"))
			order.ResultJSON = marshalJSON(map[string]any{
				"group_id":   gid,
				"expires_at": exp,
			})

		case ItemTypeInviteCode:
			rawToken, err := generateRandomToken(24)
			if err != nil {
				return err
			}
			code := "inv_" + strings.TrimPrefix(generateID("u"), "u_")
			if len(code) > 32 {
				code = code[:32]
			}
			validDays := item.ValidDays
			if validDays <= 0 {
				validDays = cfg.InviteCodeAccountDays
			}
			inv := &database.EmbyInvite{
				Code:              code,
				TokenHash:         sha256Hex(rawToken),
				TokenPrefix:       rawToken[:8],
				ExpiresAt:         now.Add(time.Duration(cfg.InviteCodeExpireHours) * time.Hour),
				MaxUses:           1,
				UsedCount:         0,
				GroupID:           strings.TrimSpace(item.GroupID),
				LibraryScope:      "all",
				AccountValidDays:  validDays,
				InviterEmbyUserID: userID,
				CostGranules:      item.CostGranules,
				Note:              fmt.Sprintf("由用户 %s 积分兑换生成", userName),
				IsActive:          true,
				CreatedBy:         userName,
				CreatedAt:         now,
				UpdatedAt:         now,
			}
			if err := tx.Create(inv).Error; err != nil {
				return err
			}
			order.ResultSummary = fmt.Sprintf("已生成专属邀请码 %s（有效期 %d 小时，新号 %d 天）", inv.Code, cfg.InviteCodeExpireHours, validDays)
			order.ResultJSON = marshalJSON(map[string]any{
				"invite_code":        inv.Code,
				"invite_token":       rawToken,
				"invite_path":        "/invite/" + rawToken,
				"expires_at":         inv.ExpiresAt,
				"account_valid_days": validDays,
			})
		}

		if err := tx.Create(order).Error; err != nil {
			return err
		}
		created = order
		return nil
	})
	if err != nil {
		return nil, err
	}

	if needEnableEmby {
		if client := s.embyClient(); client != nil {
			_ = client.SetUserDisabled(ctx, userID, false)
		}
	}
	if needPoolReload && s.onPoolReload != nil {
		go s.onPoolReload()
	}
	return created, nil
}

func (s *Service) redeemUnbanPack(ctx context.Context, userID, userName string, item *database.PointsShopItem) (*database.PointsRedeemOrder, error) {
	bufferDays := item.DurationDays
	if bufferDays <= 0 {
		bufferDays = s.GetSettings(ctx).UnbanBufferDays
	}
	res, err := s.selfUnbanWithParams(ctx, userID, userName, item.CostGranules, bufferDays, item.ID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	order := &database.PointsRedeemOrder{
		ID:            generateID("pro"),
		EmbyUserID:    userID,
		EmbyUserName:  userName,
		ItemID:        item.ID,
		ItemName:      item.Name,
		ItemType:      item.ItemType,
		CostGranules:  item.CostGranules,
		Status:        RedeemStatusDone,
		ResultSummary: fmt.Sprintf("已解封账号并赠送 %d 天缓冲期", res.BufferDays),
		ResultJSON:    marshalJSON(res),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	_ = s.db.WithContext(ctx).Create(order).Error
	_ = s.db.WithContext(ctx).Model(&database.PointsShopItem{}).Where("id = ?", item.ID).Update("sold", gorm.Expr("sold + 1")).Error
	return order, nil
}

type PersonalInviteResult struct {
	Code             string    `json:"code"`
	Token            string    `json:"token"`
	InvitePath       string    `json:"invite_path"`
	CostGranules     int64     `json:"cost_granules"`
	ExpiresAt        time.Time `json:"expires_at"`
	AccountValidDays int       `json:"account_valid_days"`
	BalanceAfter     int64     `json:"balance_after"`
}

// CreatePersonalInvite lets a user directly mint a personal invite link using settings.InviteCodeCost.
func (s *Service) CreatePersonalInvite(ctx context.Context, userID, userName string) (*PersonalInviteResult, error) {
	cfg := s.GetSettings(ctx)
	if !cfg.Enabled {
		return nil, ErrEconomyDisabled
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidParam
	}

	now := s.now()
	var out *PersonalInviteResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ban database.EmbyUserBanState
		if err := tx.Where("emby_user_id = ? AND active = ?", userID, true).First(&ban).Error; err == nil {
			return ErrBanBlocksAction
		}
		rawToken, err := generateRandomToken(24)
		if err != nil {
			return err
		}
		code := "inv_" + strings.TrimPrefix(generateID("u"), "u_")
		if len(code) > 32 {
			code = code[:32]
		}
		var balanceAfter int64
		if cfg.InviteCodeCost > 0 {
			wtx, _, err := s.adjustGranulesTx(tx, AdjustRequest{
				EmbyUserID:     userID,
				EmbyUserName:   userName,
				Delta:          -cfg.InviteCodeCost,
				Type:           TxTypeShopRedeem,
				RelatedType:    "emby_invite",
				RelatedID:      code,
				IdempotencyKey: fmt.Sprintf("invite_mint:%s", code),
				Note:           fmt.Sprintf("积分生成个人邀请码 %s", code),
				Operator:       userName,
			})
			if err != nil {
				return err
			}
			balanceAfter = wtx.BalanceAfter
		} else {
			var acct database.EmbyUserAccount
			_ = tx.Select("granules").Where("emby_user_id = ?", userID).First(&acct).Error
			balanceAfter = acct.Granules
		}

		exp := now.Add(time.Duration(cfg.InviteCodeExpireHours) * time.Hour)
		inv := &database.EmbyInvite{
			Code:              code,
			TokenHash:         sha256Hex(rawToken),
			TokenPrefix:       rawToken[:8],
			ExpiresAt:         exp,
			MaxUses:           1,
			UsedCount:         0,
			LibraryScope:      "all",
			AccountValidDays:  cfg.InviteCodeAccountDays,
			InviterEmbyUserID: userID,
			CostGranules:      cfg.InviteCodeCost,
			Note:              fmt.Sprintf("用户 %s 个人中心生成", userName),
			IsActive:          true,
			CreatedBy:         userName,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if err := tx.Create(inv).Error; err != nil {
			return err
		}
		out = &PersonalInviteResult{
			Code:             code,
			Token:            rawToken,
			InvitePath:       "/invite/" + rawToken,
			CostGranules:     cfg.InviteCodeCost,
			ExpiresAt:        exp,
			AccountValidDays: cfg.InviteCodeAccountDays,
			BalanceAfter:     balanceAfter,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type UserInviteSummary struct {
	Code                string     `json:"code"`
	TokenPrefix         string     `json:"token_prefix"`
	Status              string     `json:"status"`
	ExpiresAt           time.Time  `json:"expires_at"`
	AccountValidDays    int        `json:"account_valid_days"`
	CostGranules        int64      `json:"cost_granules"`
	InviteeEmbyUserID   string     `json:"invitee_emby_user_id,omitempty"`
	InviteeEmbyUserName string     `json:"invitee_emby_user_name,omitempty"`
	RebateGranules      int64      `json:"rebate_granules"`
	RebatePaid          bool       `json:"rebate_paid"`
	CreatedAt           time.Time  `json:"created_at"`
	UsedAt              *time.Time `json:"used_at,omitempty"`
}

func (s *Service) ListUserInvites(ctx context.Context, userID string) ([]UserInviteSummary, int64, error) {
	userID = strings.TrimSpace(userID)
	var invites []database.EmbyInvite
	if err := s.db.WithContext(ctx).
		Where("inviter_emby_user_id = ?", userID).
		Order("created_at DESC").
		Limit(100).
		Find(&invites).Error; err != nil {
		return nil, 0, err
	}

	// Lookup invite first-pay rebate transactions credited to this inviter.
	var rebateTxs []database.WalletTransaction
	_ = s.db.WithContext(ctx).
		Where("emby_user_id = ? AND type = ?", userID, TxTypeInviteRebate).
		Find(&rebateTxs).Error
	rebateByInvitee := make(map[string]int64, len(rebateTxs))
	var totalRebate int64
	for _, tx := range rebateTxs {
		rebateByInvitee[tx.RelatedID] += tx.AmountGranules
		totalRebate += tx.AmountGranules
	}

	now := s.now()
	out := make([]UserInviteSummary, 0, len(invites))
	for _, inv := range invites {
		status := "active"
		if inv.MaxUses > 0 && inv.UsedCount >= inv.MaxUses {
			status = "used"
		} else if !inv.IsActive {
			status = "revoked"
		} else if !inv.ExpiresAt.IsZero() && !inv.ExpiresAt.After(now) {
			status = "expired"
		}
		rebate := int64(0)
		if inv.InviteeEmbyUserID != "" {
			rebate = rebateByInvitee[inv.InviteeEmbyUserID]
		}
		out = append(out, UserInviteSummary{
			Code:                inv.Code,
			TokenPrefix:         inv.TokenPrefix,
			Status:              status,
			ExpiresAt:           inv.ExpiresAt,
			AccountValidDays:    inv.AccountValidDays,
			CostGranules:        inv.CostGranules,
			InviteeEmbyUserID:   inv.InviteeEmbyUserID,
			InviteeEmbyUserName: inv.InviteeEmbyUserName,
			RebateGranules:      rebate,
			RebatePaid:          rebate > 0,
			CreatedAt:           inv.CreatedAt,
			UsedAt:              inv.UsedAt,
		})
	}
	return out, totalRebate, nil
}

// ListRedeemOrders returns paginated points shop redeem orders (admin or user scoped).
func (s *Service) ListRedeemOrders(ctx context.Context, userID, status string, page, pageSize int) ([]database.PointsRedeemOrder, int64, error) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 20
	}
	q := s.db.WithContext(ctx).Model(&database.PointsRedeemOrder{})
	if uid := strings.TrimSpace(userID); uid != "" {
		q = q.Where("emby_user_id = ?", uid)
	}
	if st := strings.TrimSpace(status); st != "" {
		q = q.Where("status = ?", st)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	items := make([]database.PointsRedeemOrder, 0)
	if err := q.Order("created_at DESC, id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func parseRevertPayload(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}
