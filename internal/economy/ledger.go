package economy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type ServiceDeps struct {
	DB           *gorm.DB
	AccountStore *database.EmbyUserAccountStore
	GroupStore   *database.EmbyUserGroupStore
	InviteStore  *database.EmbyInviteStore
	EmbyClientFn func() EmbyClient
	OnPoolReload func()
	OnAlert      func(action, title, detail string)
	NowFn        func() time.Time
	RandIntnFn   func(n int) int
}

type Service struct {
	db           *gorm.DB
	accountStore *database.EmbyUserAccountStore
	groupStore   *database.EmbyUserGroupStore
	inviteStore  *database.EmbyInviteStore
	embyClientFn func() EmbyClient
	onPoolReload func()
	onAlert      func(action, title, detail string)
	nowFn        func() time.Time
	randIntnFn   func(n int) int
}

func NewService(deps ServiceDeps) *Service {
	if deps.AccountStore == nil {
		deps.AccountStore = database.NewEmbyUserAccountStore()
	}
	if deps.GroupStore == nil {
		deps.GroupStore = database.NewEmbyUserGroupStore()
	}
	if deps.InviteStore == nil {
		deps.InviteStore = database.NewEmbyInviteStore()
	}
	return &Service{
		db:           deps.DB,
		accountStore: deps.AccountStore,
		groupStore:   deps.GroupStore,
		inviteStore:  deps.InviteStore,
		embyClientFn: deps.EmbyClientFn,
		onPoolReload: deps.OnPoolReload,
		onAlert:      deps.OnAlert,
		nowFn:        deps.NowFn,
		randIntnFn:   deps.RandIntnFn,
	}
}

func (s *Service) DB() *gorm.DB { return s.db }

func (s *Service) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Service) randIntn(n int) int {
	if n <= 1 {
		return 0
	}
	if s != nil && s.randIntnFn != nil {
		return s.randIntnFn(n)
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

func (s *Service) embyClient() EmbyClient {
	if s == nil || s.embyClientFn == nil {
		return nil
	}
	return s.embyClientFn()
}

func (s *Service) emitAlert(action, title, detail string) {
	if s != nil && s.onAlert != nil {
		s.onAlert(action, title, detail)
	}
}

// AdjustRequest specifies a single atomic balance mutation with idempotency protection.
type AdjustRequest struct {
	EmbyUserID       string
	EmbyUserName     string
	Delta            int64
	Type             string
	RelatedType      string
	RelatedID        string
	RelatedOrderID   string
	IdempotencyKey   string
	Note             string
	Operator         string
	AllowClampToZero bool // if true and Delta < 0, clamps deduction to available balance instead of failing
}

// AdjustGranules performs an atomic balance update and appends an immutable WalletTransaction.
// Returns (tx, applied, err); if IdempotencyKey already exists, returns (existingTx, false, nil).
func (s *Service) AdjustGranules(ctx context.Context, req AdjustRequest) (*database.WalletTransaction, bool, error) {
	var result *database.WalletTransaction
	var applied bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		wtx, ok, err := s.adjustGranulesTx(tx, req)
		if err != nil {
			return err
		}
		result = wtx
		applied = ok
		return nil
	})
	return result, applied, err
}

func (s *Service) adjustGranulesTx(tx *gorm.DB, req AdjustRequest) (*database.WalletTransaction, bool, error) {
	userID := strings.TrimSpace(req.EmbyUserID)
	if userID == "" {
		return nil, false, fmt.Errorf("%w: Emby 用户 ID 不能为空", ErrInvalidParam)
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey != "" {
		var existing database.WalletTransaction
		if err := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; err == nil {
			return &existing, false, nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, err
		}
	}

	now := s.now()
	userName := strings.TrimSpace(req.EmbyUserName)
	if userName == "" {
		userName = userID
	}

	// Ensure user account exists.
	var acct database.EmbyUserAccount
	err := tx.Where("emby_user_id = ?", userID).First(&acct).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if req.Delta < 0 && !req.AllowClampToZero {
			return nil, false, ErrInsufficientPoints
		}
		acct = database.EmbyUserAccount{
			EmbyUserID:   userID,
			EmbyUserName: userName,
			DisplayName:  userName,
			Role:         "user",
			Enabled:      true,
			Granules:     0,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&acct).Error; err != nil {
			return nil, false, err
		}
		if err := tx.Where("emby_user_id = ?", userID).First(&acct).Error; err != nil {
			return nil, false, err
		}
	} else if err != nil {
		return nil, false, err
	}

	if strings.TrimSpace(acct.EmbyUserName) != "" && req.EmbyUserName == "" {
		userName = acct.EmbyUserName
	}

	effectiveDelta := req.Delta
	if effectiveDelta < 0 {
		if req.AllowClampToZero {
			if acct.Granules <= 0 {
				effectiveDelta = 0
			} else if acct.Granules+effectiveDelta < 0 {
				effectiveDelta = -acct.Granules
			}
		}
		if effectiveDelta < 0 {
			res := tx.Model(&database.EmbyUserAccount{}).
				Where("emby_user_id = ? AND granules + ? >= 0", userID, effectiveDelta).
				Updates(map[string]any{
					"granules":   gorm.Expr("granules + ?", effectiveDelta),
					"updated_at": now,
				})
			if res.Error != nil {
				return nil, false, res.Error
			}
			if res.RowsAffected == 0 {
				return nil, false, ErrInsufficientPoints
			}
		}
	} else if effectiveDelta > 0 {
		if err := tx.Model(&database.EmbyUserAccount{}).
			Where("emby_user_id = ?", userID).
			Updates(map[string]any{
				"granules":   gorm.Expr("granules + ?", effectiveDelta),
				"updated_at": now,
			}).Error; err != nil {
			return nil, false, err
		}
	}

	if err := tx.Select("granules").Where("emby_user_id = ?", userID).First(&acct).Error; err != nil {
		return nil, false, err
	}

	wtx := &database.WalletTransaction{
		ID:             generateID("wtx"),
		EmbyUserID:     userID,
		EmbyUserName:   userName,
		AmountGranules: effectiveDelta,
		BalanceAfter:   acct.Granules,
		Type:           strings.TrimSpace(req.Type),
		RelatedType:    strings.TrimSpace(req.RelatedType),
		RelatedID:      strings.TrimSpace(req.RelatedID),
		RelatedOrderID: strings.TrimSpace(req.RelatedOrderID),
		IdempotencyKey: idemKey,
		Note:           strings.TrimSpace(req.Note),
		Operator:       strings.TrimSpace(req.Operator),
		CreatedAt:      now,
	}
	if err := tx.Create(wtx).Error; err != nil {
		// Handle concurrent duplicate idempotency key cleanly.
		if idemKey != "" {
			var existing database.WalletTransaction
			if gErr := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; gErr == nil {
				return &existing, false, nil
			}
		}
		return nil, false, err
	}
	return wtx, true, nil
}

// GetUserBalance returns current points balance for an Emby user.
func (s *Service) GetUserBalance(ctx context.Context, userID string) (int64, error) {
	var acct database.EmbyUserAccount
	err := s.db.WithContext(ctx).Select("granules").Where("emby_user_id = ?", strings.TrimSpace(userID)).First(&acct).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	return acct.Granules, err
}

// ListTransactions returns paginated wallet transactions for a user (or all users if userID is empty).
func (s *Service) ListTransactions(ctx context.Context, userID, txType string, page, pageSize int) ([]database.WalletTransaction, int64, error) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 20
	}
	q := s.db.WithContext(ctx).Model(&database.WalletTransaction{})
	if uid := strings.TrimSpace(userID); uid != "" {
		q = q.Where("emby_user_id = ?", uid)
	}
	if t := strings.TrimSpace(txType); t != "" {
		q = q.Where("type = ?", t)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	items := make([]database.WalletTransaction, 0)
	if err := q.Order("created_at DESC, id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

type TypeBreakdown struct {
	Type          string `json:"type"`
	Count         int64  `json:"count"`
	TotalGranules int64  `json:"total_granules"`
}

type InflationStats struct {
	TotalSupply       int64           `json:"total_supply"`
	TotalEarned       int64           `json:"total_earned"`
	TotalBurned       int64           `json:"total_burned"`
	Earned7d          int64           `json:"earned_7d"`
	Burned7d          int64           `json:"burned_7d"`
	TodayCheckinCount int64           `json:"today_checkin_count"`
	GraceDeductUsers  int64           `json:"grace_deduct_users"`
	GraceBannedUsers  int64           `json:"grace_banned_users"`
	ActiveTempPerks   int64           `json:"active_temp_perks"`
	ByType            []TypeBreakdown `json:"by_type"`
}

func (s *Service) GetInflationStats(ctx context.Context) (*InflationStats, error) {
	st := &InflationStats{}
	db := s.db.WithContext(ctx)
	now := s.now()
	sevenDaysAgo := now.AddDate(0, 0, -7)
	todayStr := LocalDateString(now)

	_ = db.Model(&database.EmbyUserAccount{}).Select("COALESCE(SUM(granules), 0)").Scan(&st.TotalSupply).Error
	_ = db.Model(&database.WalletTransaction{}).Where("amount_granules > 0").Select("COALESCE(SUM(amount_granules), 0)").Scan(&st.TotalEarned).Error
	_ = db.Model(&database.WalletTransaction{}).Where("amount_granules < 0").Select("COALESCE(SUM(-amount_granules), 0)").Scan(&st.TotalBurned).Error
	_ = db.Model(&database.WalletTransaction{}).Where("amount_granules > 0 AND created_at >= ?", sevenDaysAgo).Select("COALESCE(SUM(amount_granules), 0)").Scan(&st.Earned7d).Error
	_ = db.Model(&database.WalletTransaction{}).Where("amount_granules < 0 AND created_at >= ?", sevenDaysAgo).Select("COALESCE(SUM(-amount_granules), 0)").Scan(&st.Burned7d).Error
	_ = db.Model(&database.CheckinRecord{}).Where("checkin_date = ?", todayStr).Count(&st.TodayCheckinCount).Error
	_ = db.Model(&database.EmbyUserAccount{}).Where("grace_deducted_days > 0").Count(&st.GraceDeductUsers).Error
	_ = db.Model(&database.EmbyUserBanState{}).Where("active = ? AND reason = ?", true, BanReasonExpiredGrace).Count(&st.GraceBannedUsers).Error
	_ = db.Model(&database.PointsRedeemOrder{}).Where("status = ?", RedeemStatusActive).Count(&st.ActiveTempPerks).Error

	rows := make([]TypeBreakdown, 0)
	_ = db.Model(&database.WalletTransaction{}).
		Select("type, COUNT(*) AS count, COALESCE(SUM(amount_granules), 0) AS total_granules").
		Group("type").
		Order("ABS(COALESCE(SUM(amount_granules), 0)) DESC").
		Scan(&rows).Error
	if rows == nil {
		rows = make([]TypeBreakdown, 0)
	}
	st.ByType = rows
	return st, nil
}
