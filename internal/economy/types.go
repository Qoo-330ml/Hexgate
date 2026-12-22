package economy

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// BanReasonExpiredGrace is the ONLY ban reason eligible for points self-unban
	// and automatic unban upon cash renewal.
	BanReasonExpiredGrace = "expired_grace_exhausted"

	// Points shop item types.
	ItemTypeRenewDays   = "renew_days"
	ItemTypeIPBoostTemp = "ip_boost_temp"
	ItemTypeIPBoostPerm = "ip_boost_perm"
	ItemTypeGroupTrial  = "group_trial"
	ItemTypeUnbanPack   = "unban_pack"
	ItemTypeInviteCode  = "invite_code"

	// Points redeem order statuses.
	RedeemStatusDone     = "done"
	RedeemStatusActive   = "active"
	RedeemStatusReverted = "reverted"

	// Wallet transaction types.
	TxTypeCheckin              = "checkin"
	TxTypeCashback             = "cashback"
	TxTypeInviteRebate         = "invite_rebate"
	TxTypeAirdrop              = "airdrop"
	TxTypeCouponClaim          = "coupon_claim"
	TxTypeOrderPointsUnhold    = "order_points_unhold"
	TxTypeOrderPointsRefund    = "order_points_refund"
	TxTypeShopRedeem           = "shop_redeem"
	TxTypeGraceDeduct          = "grace_deduct"
	TxTypeSelfUnban            = "self_unban"
	TxTypeOrderPointsHold      = "order_points_hold"
	TxTypeCouponCreate         = "coupon_create"
	TxTypeCouponFee            = "coupon_fee"
	TxTypeCashbackClawback     = "cashback_clawback"
	TxTypeInviteRebateClawback = "invite_rebate_clawback"
	TxTypeAdminAdjust          = "admin_adjust"
)

var (
	ErrEconomyDisabled     = errors.New("积分系统暂未开启")
	ErrInsufficientPoints  = errors.New("积分余额不足")
	ErrAlreadyCheckedIn    = errors.New("今日已签到，明天再来吧")
	ErrShopItemNotFound    = errors.New("积分商品不存在或已下架")
	ErrShopItemSoldOut     = errors.New("该积分商品库存已兑完")
	ErrShopLimitReached    = errors.New("已达到该商品的每人兑换上限")
	ErrAlreadyPermanent    = errors.New("您的账号已是永久有效，无需兑换续费天数")
	ErrUnbanNotEligible    = errors.New("当前账号不存在可积分解封的到期封禁状态")
	ErrBanBlocksAction     = errors.New("账号当前处于封禁状态，暂不可执行该操作")
	ErrCouponNotFound      = errors.New("口令红包不存在")
	ErrCouponInactive      = errors.New("该口令红包已停用或已过期")
	ErrCouponExhausted     = errors.New("手慢了，该口令红包已被抢光")
	ErrCouponAlreadyClaim  = errors.New("您已经领取过该口令红包")
	ErrUserRedPacketClosed = errors.New("管理员未开启用户发红包功能")
	ErrInvalidParam        = errors.New("参数无效")
)

// EmbyClient defines the minimal Emby API needed by the economy package.
type EmbyClient interface {
	SetUserDisabled(ctx context.Context, userID string, disabled bool) error
}

// Settings holds all configurable points economy, check-in, grace-deduction,
// and cash-payment discount parameters. Persisted as JSON in economy_settings.
type Settings struct {
	Enabled               bool    `json:"enabled"`
	PointsPerYuan         int64   `json:"points_per_yuan"`
	CheckinBaseMin        int64   `json:"checkin_base_min"`
	CheckinBaseMax        int64   `json:"checkin_base_max"`
	CheckinStreak7Bonus   int64   `json:"checkin_streak_7_bonus"`
	CheckinStreak14Bonus  int64   `json:"checkin_streak_14_bonus"`
	CheckinStreak30Bonus  int64   `json:"checkin_streak_30_bonus"`
	CheckinVIPMultiplier  float64 `json:"checkin_vip_multiplier"`
	CashbackRatePct       int     `json:"cashback_rate_pct"`
	InviteFirstPayPct     int     `json:"invite_first_pay_pct"`
	DailyGraceCost        int64   `json:"daily_grace_cost"`
	MaxGraceDays          int     `json:"max_grace_days"`
	GraceWarnDay          int     `json:"grace_warn_day"`
	UnbanCost             int64   `json:"unban_cost"`
	UnbanBufferDays       int     `json:"unban_buffer_days"`
	MaxPointsDiscountPct  int     `json:"max_points_discount_pct"`
	UserRedPacketEnabled  bool    `json:"user_redpacket_enabled"`
	UserRedPacketFeePct   int     `json:"user_redpacket_fee_pct"`
	InviteCodeCost        int64   `json:"invite_code_cost"`
	InviteCodeAccountDays int     `json:"invite_code_account_days"`
	InviteCodeExpireHours int     `json:"invite_code_expire_hours"`
}

func DefaultSettings() Settings {
	return Settings{
		Enabled:               true,
		PointsPerYuan:         10,
		CheckinBaseMin:        5,
		CheckinBaseMax:        10,
		CheckinStreak7Bonus:   20,
		CheckinStreak14Bonus:  45,
		CheckinStreak30Bonus:  100,
		CheckinVIPMultiplier:  1.2,
		CashbackRatePct:       5,
		InviteFirstPayPct:     10,
		DailyGraceCost:        15,
		MaxGraceDays:          30,
		GraceWarnDay:          25,
		UnbanCost:             150,
		UnbanBufferDays:       3,
		MaxPointsDiscountPct:  25,
		UserRedPacketEnabled:  true,
		UserRedPacketFeePct:   5,
		InviteCodeCost:        200,
		InviteCodeAccountDays: 7,
		InviteCodeExpireHours: 72,
	}
}

func (s *Settings) Normalize() {
	if s.PointsPerYuan < 1 {
		s.PointsPerYuan = 10
	}
	if s.PointsPerYuan > 1000 {
		s.PointsPerYuan = 1000
	}
	if s.CheckinBaseMin < 0 {
		s.CheckinBaseMin = 0
	}
	if s.CheckinBaseMax < s.CheckinBaseMin {
		s.CheckinBaseMax = s.CheckinBaseMin
	}
	if s.CheckinStreak7Bonus < 0 {
		s.CheckinStreak7Bonus = 0
	}
	if s.CheckinStreak14Bonus < 0 {
		s.CheckinStreak14Bonus = 0
	}
	if s.CheckinStreak30Bonus < 0 {
		s.CheckinStreak30Bonus = 0
	}
	if s.CheckinVIPMultiplier < 1.0 {
		s.CheckinVIPMultiplier = 1.0
	}
	if s.CheckinVIPMultiplier > 5.0 {
		s.CheckinVIPMultiplier = 5.0
	}
	if s.CashbackRatePct < 0 {
		s.CashbackRatePct = 0
	}
	if s.CashbackRatePct > 50 {
		s.CashbackRatePct = 50
	}
	if s.InviteFirstPayPct < 0 {
		s.InviteFirstPayPct = 0
	}
	if s.InviteFirstPayPct > 50 {
		s.InviteFirstPayPct = 50
	}
	if s.DailyGraceCost < 0 {
		s.DailyGraceCost = 0
	}
	if s.MaxGraceDays < 1 {
		s.MaxGraceDays = 30
	}
	if s.MaxGraceDays > 90 {
		s.MaxGraceDays = 90
	}
	if s.GraceWarnDay < 1 {
		s.GraceWarnDay = 1
	}
	if s.GraceWarnDay > s.MaxGraceDays {
		s.GraceWarnDay = s.MaxGraceDays
	}
	if s.UnbanCost < 0 {
		s.UnbanCost = 0
	}
	if s.UnbanBufferDays < 0 {
		s.UnbanBufferDays = 0
	}
	if s.UnbanBufferDays > 30 {
		s.UnbanBufferDays = 30
	}
	if s.MaxPointsDiscountPct < 0 {
		s.MaxPointsDiscountPct = 0
	}
	// Hard safety cap: points discount can never exceed 50% of cash price.
	if s.MaxPointsDiscountPct > 50 {
		s.MaxPointsDiscountPct = 50
	}
	if s.UserRedPacketFeePct < 0 {
		s.UserRedPacketFeePct = 0
	}
	if s.UserRedPacketFeePct > 30 {
		s.UserRedPacketFeePct = 30
	}
	if s.InviteCodeCost < 0 {
		s.InviteCodeCost = 0
	}
	if s.InviteCodeAccountDays < 1 {
		s.InviteCodeAccountDays = 7
	}
	if s.InviteCodeExpireHours < 1 {
		s.InviteCodeExpireHours = 72
	}
}

func generateID(prefix string) string {
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%s_%s_%s", prefix, time.Now().Format("20060102150405"), hex.EncodeToString(buf[:4]))
}

func generateRandomToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// HashPortalPassword derives a salted PBKDF2-SHA256 verifier used ONLY as a fallback
// login verifier for users whose Emby account was auto-disabled due to expired_grace_exhausted,
// so they can still sign in to /my and redeem points to self-unban.
func HashPortalPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, 100000, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2_sha256$100000$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk)), nil
}

// VerifyPortalPassword checks a plaintext password against a stored HashPortalPassword string.
func VerifyPortalPassword(password, encoded string) bool {
	parts := strings.Split(strings.TrimSpace(encoded), "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(expected) == 0 {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, 100000, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expected) == 1
}

// LocalDateString formats a timestamp as YYYY-MM-DD in local time.
func LocalDateString(t time.Time) string {
	return t.Local().Format("2006-01-02")
}

// LocalDayStart returns 00:00:00 local time for the given timestamp.
func LocalDayStart(t time.Time) time.Time {
	l := t.Local()
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, l.Location())
}
