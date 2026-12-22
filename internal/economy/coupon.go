package economy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type AirdropRequest struct {
	Scope        string `json:"scope"` // single | group | all_active
	EmbyUserID   string `json:"emby_user_id"`
	EmbyUserName string `json:"emby_user_name"`
	GroupID      string `json:"group_id"`
	Amount       int64  `json:"amount"`
	Note         string `json:"note"`
	Operator     string `json:"operator"`
}

type AirdropResult struct {
	BatchID       string `json:"batch_id"`
	TargetCount   int    `json:"target_count"`
	CreditedCount int    `json:"credited_count"`
	TotalGranules int64  `json:"total_granules"`
}

// Airdrop grants points directly to a single user, a user group, or all active accounts.
func (s *Service) Airdrop(ctx context.Context, req AirdropRequest) (*AirdropResult, error) {
	if req.Amount <= 0 {
		return nil, fmt.Errorf("%w: 空投积分必须大于 0", ErrInvalidParam)
	}
	scope := strings.ToLower(strings.TrimSpace(req.Scope))
	if scope == "" {
		scope = "single"
	}
	operator := strings.TrimSpace(req.Operator)
	if operator == "" {
		operator = "admin"
	}
	note := strings.TrimSpace(req.Note)
	if note == "" {
		note = "管理员运营空投"
	}

	var targets []database.EmbyUserAccount
	db := s.db.WithContext(ctx)

	switch scope {
	case "single":
		uid := strings.TrimSpace(req.EmbyUserID)
		uname := strings.TrimSpace(req.EmbyUserName)
		if uid == "" && uname == "" {
			return nil, fmt.Errorf("%w: 请指定目标用户 ID 或用户名", ErrInvalidParam)
		}
		var acct database.EmbyUserAccount
		var err error
		if uid != "" {
			err = db.Where("emby_user_id = ?", uid).First(&acct).Error
		} else {
			err = db.Where("LOWER(emby_user_name) = LOWER(?)", uname).First(&acct).Error
		}
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				if uid != "" {
					acct = database.EmbyUserAccount{EmbyUserID: uid, EmbyUserName: uname}
				} else {
					return nil, fmt.Errorf("未找到用户「%s」", uname)
				}
			} else {
				return nil, err
			}
		}
		targets = []database.EmbyUserAccount{acct}

	case "group":
		gid := strings.TrimSpace(req.GroupID)
		if gid == "" {
			return nil, fmt.Errorf("%w: 请指定目标分组 ID", ErrInvalidParam)
		}
		var members []database.EmbyUserGroupMember
		if err := db.Where("group_id = ?", gid).Find(&members).Error; err != nil {
			return nil, err
		}
		if len(members) > 0 {
			ids := make([]string, 0, len(members))
			for _, m := range members {
				ids = append(ids, m.UserID)
			}
			_ = db.Where("emby_user_id IN ?", ids).Find(&targets).Error
		}

	case "all_active":
		if err := db.Where("enabled = ?", true).Find(&targets).Error; err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("%w: 不支持的空投范围 %s", ErrInvalidParam, scope)
	}

	batchID := generateID("airdrop")
	res := &AirdropResult{
		BatchID:     batchID,
		TargetCount: len(targets),
	}
	for _, acct := range targets {
		_, applied, err := s.AdjustGranules(ctx, AdjustRequest{
			EmbyUserID:     acct.EmbyUserID,
			EmbyUserName:   acct.EmbyUserName,
			Delta:          req.Amount,
			Type:           TxTypeAirdrop,
			RelatedType:    "airdrop",
			RelatedID:      batchID,
			IdempotencyKey: fmt.Sprintf("airdrop:%s:%s", batchID, acct.EmbyUserID),
			Note:           note,
			Operator:       operator,
		})
		if err == nil && applied {
			res.CreditedCount++
			res.TotalGranules += req.Amount
		}
	}
	return res, nil
}

type CreateCouponRequest struct {
	Code             string     `json:"code"`
	Title            string     `json:"title"`
	SplitMode        string     `json:"split_mode"` // fixed | random
	TotalGranules    int64      `json:"total_granules"`
	PerClaimGranules int64      `json:"per_claim_granules"`
	MaxClaims        int        `json:"max_claims"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	Note             string     `json:"note"`
	Operator         string     `json:"operator"`
}

func normalizeCouponCode(raw string) string {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if code == "" {
		tok, _ := generateRandomToken(6)
		code = "HG" + strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(tok, "-", ""), "_", ""))
		if len(code) > 10 {
			code = code[:10]
		}
	}
	return code
}

// CreateAdminCoupon creates a limited-quota activity password red packet (no creator deduction).
func (s *Service) CreateAdminCoupon(ctx context.Context, req CreateCouponRequest) (*database.PointsCoupon, error) {
	if req.MaxClaims <= 0 {
		return nil, fmt.Errorf("%w: 领取份数必须大于 0", ErrInvalidParam)
	}
	splitMode := strings.ToLower(strings.TrimSpace(req.SplitMode))
	if splitMode != "random" {
		splitMode = "fixed"
	}

	total := req.TotalGranules
	perClaim := req.PerClaimGranules
	if splitMode == "fixed" {
		if perClaim <= 0 && total > 0 {
			perClaim = total / int64(req.MaxClaims)
		}
		if perClaim <= 0 {
			return nil, fmt.Errorf("%w: 每份积分必须大于 0", ErrInvalidParam)
		}
		total = perClaim * int64(req.MaxClaims)
	} else {
		if total < int64(req.MaxClaims) {
			return nil, fmt.Errorf("%w: 拼手气红包总积分不能小于份数", ErrInvalidParam)
		}
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "活动口令红包"
	}
	operator := strings.TrimSpace(req.Operator)
	if operator == "" {
		operator = "admin"
	}

	now := s.now()
	c := &database.PointsCoupon{
		ID:                generateID("cpn"),
		Code:              normalizeCouponCode(req.Code),
		Title:             title,
		CreatorType:       "admin",
		CreatorName:       operator,
		SplitMode:         splitMode,
		TotalGranules:     total,
		RemainingGranules: total,
		PerClaimGranules:  perClaim,
		MaxClaims:         req.MaxClaims,
		ClaimedCount:      0,
		ExpiresAt:         req.ExpiresAt,
		Enabled:           true,
		Note:              strings.TrimSpace(req.Note),
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := s.db.WithContext(ctx).Create(c).Error; err != nil {
		return nil, fmt.Errorf("创建口令红包失败（口令可能已存在）: %w", err)
	}
	return c, nil
}

type CreateUserRedPacketRequest struct {
	Title         string `json:"title"`
	SplitMode     string `json:"split_mode"` // fixed | random
	TotalGranules int64  `json:"total_granules"`
	MaxClaims     int    `json:"max_claims"`
	ExpireHours   int    `json:"expire_hours"`
	Note          string `json:"note"`
}

// CreateUserRedPacket lets a user mint a password red packet by paying TotalGranules + feePct%.
func (s *Service) CreateUserRedPacket(ctx context.Context, userID, userName string, req CreateUserRedPacketRequest) (*database.PointsCoupon, int64, error) {
	cfg := s.GetSettings(ctx)
	if !cfg.Enabled {
		return nil, 0, ErrEconomyDisabled
	}
	if !cfg.UserRedPacketEnabled {
		return nil, 0, ErrUserRedPacketClosed
	}
	if req.MaxClaims <= 0 || req.MaxClaims > 100 {
		return nil, 0, fmt.Errorf("%w: 红包份数需在 1~100 之间", ErrInvalidParam)
	}
	if req.TotalGranules < int64(req.MaxClaims) {
		return nil, 0, fmt.Errorf("%w: 红包总积分不能小于份数", ErrInvalidParam)
	}

	splitMode := strings.ToLower(strings.TrimSpace(req.SplitMode))
	if splitMode != "random" {
		splitMode = "fixed"
	}
	perClaim := int64(0)
	total := req.TotalGranules
	if splitMode == "fixed" {
		perClaim = total / int64(req.MaxClaims)
		if perClaim <= 0 {
			return nil, 0, fmt.Errorf("%w: 固定红包每份至少 1 积分", ErrInvalidParam)
		}
		total = perClaim * int64(req.MaxClaims)
	}

	fee := int64(0)
	if cfg.UserRedPacketFeePct > 0 {
		fee = int64(math.Ceil(float64(total) * float64(cfg.UserRedPacketFeePct) / 100.0))
	}

	expireHours := req.ExpireHours
	if expireHours <= 0 || expireHours > 168 {
		expireHours = 72
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("%s 的积分红包", userName)
	}

	now := s.now()
	exp := now.Add(time.Duration(expireHours) * time.Hour)
	couponID := generateID("cpn")
	var created *database.PointsCoupon
	var balanceAfter int64

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ban database.EmbyUserBanState
		if err := tx.Where("emby_user_id = ? AND active = ?", userID, true).First(&ban).Error; err == nil {
			return ErrBanBlocksAction
		}
		wtx, _, err := s.adjustGranulesTx(tx, AdjustRequest{
			EmbyUserID:     userID,
			EmbyUserName:   userName,
			Delta:          -total,
			Type:           TxTypeCouponCreate,
			RelatedType:    "points_coupon",
			RelatedID:      couponID,
			IdempotencyKey: fmt.Sprintf("coupon_create:%s", couponID),
			Note:           fmt.Sprintf("发送口令红包「%s」（%d 份，共 %d 积分）", title, req.MaxClaims, total),
			Operator:       userName,
		})
		if err != nil {
			return err
		}
		balanceAfter = wtx.BalanceAfter

		if fee > 0 {
			ftx, _, err := s.adjustGranulesTx(tx, AdjustRequest{
				EmbyUserID:     userID,
				EmbyUserName:   userName,
				Delta:          -fee,
				Type:           TxTypeCouponFee,
				RelatedType:    "points_coupon",
				RelatedID:      couponID,
				IdempotencyKey: fmt.Sprintf("coupon_fee:%s", couponID),
				Note:           fmt.Sprintf("口令红包手续费（%d%%）", cfg.UserRedPacketFeePct),
				Operator:       userName,
			})
			if err != nil {
				return err
			}
			balanceAfter = ftx.BalanceAfter
		}

		c := &database.PointsCoupon{
			ID:                couponID,
			Code:              normalizeCouponCode(""),
			Title:             title,
			CreatorType:       "user",
			CreatorEmbyUserID: userID,
			CreatorName:       userName,
			SplitMode:         splitMode,
			TotalGranules:     total,
			RemainingGranules: total,
			FeeGranules:       fee,
			PerClaimGranules:  perClaim,
			MaxClaims:         req.MaxClaims,
			ClaimedCount:      0,
			ExpiresAt:         &exp,
			Enabled:           true,
			Note:              strings.TrimSpace(req.Note),
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if err := tx.Create(c).Error; err != nil {
			return err
		}
		created = c
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return created, balanceAfter, nil
}

type ClaimCouponResult struct {
	CouponID       string `json:"coupon_id"`
	Code           string `json:"code"`
	Title          string `json:"title"`
	AmountGranules int64  `json:"amount_granules"`
	BalanceAfter   int64  `json:"balance_after"`
}

// ClaimCoupon atomically claims one share of a password red packet with 1-claim-per-user enforcement.
func (s *Service) ClaimCoupon(ctx context.Context, code, userID, userName string) (*ClaimCouponResult, error) {
	cfg := s.GetSettings(ctx)
	if !cfg.Enabled {
		return nil, ErrEconomyDisabled
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	userID = strings.TrimSpace(userID)
	if code == "" || userID == "" {
		return nil, ErrInvalidParam
	}

	now := s.now()
	var out *ClaimCouponResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ban database.EmbyUserBanState
		if err := tx.Where("emby_user_id = ? AND active = ?", userID, true).First(&ban).Error; err == nil {
			if ban.Reason != BanReasonExpiredGrace {
				return ErrBanBlocksAction
			}
		}

		var c database.PointsCoupon
		if err := tx.Where("code = ?", code).First(&c).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrCouponNotFound
			}
			return err
		}
		if !c.Enabled || (c.ExpiresAt != nil && !c.ExpiresAt.After(now)) {
			return ErrCouponInactive
		}
		if c.ClaimedCount >= c.MaxClaims || c.RemainingGranules <= 0 {
			return ErrCouponExhausted
		}

		// One claim per user check.
		var existingClaim database.PointsCouponClaim
		if err := tx.Where("coupon_id = ? AND emby_user_id = ?", c.ID, userID).First(&existingClaim).Error; err == nil {
			return ErrCouponAlreadyClaim
		}

		leftCount := c.MaxClaims - c.ClaimedCount
		var amount int64
		if leftCount == 1 {
			amount = c.RemainingGranules
		} else if c.SplitMode == "fixed" {
			amount = c.PerClaimGranules
			if amount > c.RemainingGranules {
				amount = c.RemainingGranules
			}
		} else {
			// Double-mean random split ensuring at least 1 granule remains for every remaining claim.
			maxAllowed := c.RemainingGranules - int64(leftCount-1)
			doubleMean := (c.RemainingGranules * 2) / int64(leftCount)
			upper := doubleMean
			if upper > maxAllowed {
				upper = maxAllowed
			}
			if upper < 1 {
				upper = 1
			}
			amount = 1 + int64(s.randIntn(int(upper)))
		}
		if amount <= 0 {
			return ErrCouponExhausted
		}

		res := tx.Model(&database.PointsCoupon{}).
			Where("id = ? AND enabled = ? AND claimed_count < max_claims AND remaining_granules >= ?", c.ID, true, amount).
			Updates(map[string]any{
				"claimed_count":      gorm.Expr("claimed_count + 1"),
				"remaining_granules": gorm.Expr("remaining_granules - ?", amount),
				"updated_at":         now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrCouponExhausted
		}

		claim := &database.PointsCouponClaim{
			CouponID:       c.ID,
			EmbyUserID:     userID,
			EmbyUserName:   userName,
			AmountGranules: amount,
			CreatedAt:      now,
		}
		if err := tx.Create(claim).Error; err != nil {
			return ErrCouponAlreadyClaim
		}

		wtx, _, err := s.adjustGranulesTx(tx, AdjustRequest{
			EmbyUserID:     userID,
			EmbyUserName:   userName,
			Delta:          amount,
			Type:           TxTypeCouponClaim,
			RelatedType:    "points_coupon",
			RelatedID:      c.ID,
			IdempotencyKey: fmt.Sprintf("coupon:%s:%s", c.ID, userID),
			Note:           fmt.Sprintf("领取口令红包「%s」(%s)", c.Title, c.Code),
			Operator:       userName,
		})
		if err != nil {
			return err
		}

		out = &ClaimCouponResult{
			CouponID:       c.ID,
			Code:           c.Code,
			Title:          c.Title,
			AmountGranules: amount,
			BalanceAfter:   wtx.BalanceAfter,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) ListCoupons(ctx context.Context, creatorUserID string, limit int) ([]database.PointsCoupon, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q := s.db.WithContext(ctx).Model(&database.PointsCoupon{})
	if uid := strings.TrimSpace(creatorUserID); uid != "" {
		q = q.Where("creator_emby_user_id = ?", uid)
	}
	items := make([]database.PointsCoupon, 0)
	if err := q.Order("created_at DESC").Limit(limit).Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Service) SetCouponEnabled(ctx context.Context, id string, enabled bool) (*database.PointsCoupon, error) {
	now := s.now()
	res := s.db.WithContext(ctx).Model(&database.PointsCoupon{}).
		Where("id = ?", strings.TrimSpace(id)).
		Updates(map[string]any{"enabled": enabled, "updated_at": now})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, ErrCouponNotFound
	}
	var c database.PointsCoupon
	if err := s.db.WithContext(ctx).Where("id = ?", strings.TrimSpace(id)).First(&c).Error; err != nil {
		return nil, err
	}
	return &c, nil
}
