package economy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type CheckinResult struct {
	Date           string `json:"date"`
	Streak         int    `json:"streak"`
	BaseReward     int64  `json:"base_reward"`
	VIPBonus       int64  `json:"vip_bonus"`
	MilestoneBonus int64  `json:"milestone_bonus"`
	TotalReward    int64  `json:"total_reward"`
	BalanceAfter   int64  `json:"balance_after"`
	IsVIP          bool   `json:"is_vip"`
}

type CheckinDayStatus struct {
	Date           string `json:"date"`
	CheckedIn      bool   `json:"checked_in"`
	RewardGranules int64  `json:"reward_granules"`
	IsToday        bool   `json:"is_today"`
}

type CheckinCalendar struct {
	CheckedInToday bool               `json:"checked_in_today"`
	Streak         int                `json:"streak"`
	NextMilestone  int                `json:"next_milestone"`
	NextBonus      int64              `json:"next_bonus"`
	Days           []CheckinDayStatus `json:"days"`
}

// Checkin executes daily check-in with local-day idempotency, streak milestone bonuses,
// and optional paid-member multiplier.
func (s *Service) Checkin(ctx context.Context, userID, userName string) (*CheckinResult, error) {
	cfg := s.GetSettings(ctx)
	if !cfg.Enabled {
		return nil, ErrEconomyDisabled
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidParam
	}

	now := s.now()
	todayStr := LocalDateString(now)
	yesterdayStr := LocalDateString(now.AddDate(0, 0, -1))

	var out *CheckinResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Check ban status: non-grace bans cannot check in.
		var ban database.EmbyUserBanState
		if err := tx.Where("emby_user_id = ? AND active = ?", userID, true).First(&ban).Error; err == nil {
			if ban.Reason != BanReasonExpiredGrace {
				return ErrBanBlocksAction
			}
		}

		// Idempotency check on checkin_records.
		var existing database.CheckinRecord
		if err := tx.Where("emby_user_id = ? AND checkin_date = ?", userID, todayStr).First(&existing).Error; err == nil {
			return ErrAlreadyCheckedIn
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// Load or initialize account.
		var acct database.EmbyUserAccount
		err := tx.Where("emby_user_id = ?", userID).First(&acct).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			acct = database.EmbyUserAccount{
				EmbyUserID:   userID,
				EmbyUserName: userName,
				DisplayName:  userName,
				Role:         "user",
				Enabled:      true,
			}
			if err := tx.Create(&acct).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if strings.TrimSpace(acct.EmbyUserName) != "" && userName == "" {
			userName = acct.EmbyUserName
		}

		streak := 1
		if acct.LastCheckinDate == yesterdayStr {
			streak = acct.CheckinStreak + 1
		}

		base := cfg.CheckinBaseMin
		if cfg.CheckinBaseMax > cfg.CheckinBaseMin {
			span := int(cfg.CheckinBaseMax - cfg.CheckinBaseMin + 1)
			base = cfg.CheckinBaseMin + int64(s.randIntn(span))
		}

		isVIP := acct.NeverExpires || (acct.ExpiresAt != nil && !database.EmbyUserAccountExpired(acct, now))
		vipBonus := int64(0)
		if isVIP && cfg.CheckinVIPMultiplier > 1.0 && base > 0 {
			boosted := int64(math.Round(float64(base) * cfg.CheckinVIPMultiplier))
			if boosted > base {
				vipBonus = boosted - base
			}
		}

		milestoneBonus := int64(0)
		switch {
		case streak == 7:
			milestoneBonus = cfg.CheckinStreak7Bonus
		case streak == 14:
			milestoneBonus = cfg.CheckinStreak14Bonus
		case streak > 0 && streak%30 == 0:
			milestoneBonus = cfg.CheckinStreak30Bonus
		}

		totalReward := base + vipBonus + milestoneBonus

		rec := database.CheckinRecord{
			EmbyUserID:     userID,
			EmbyUserName:   userName,
			CheckinDate:    todayStr,
			RewardGranules: totalReward,
			Streak:         streak,
			CreatedAt:      now,
		}
		if err := tx.Create(&rec).Error; err != nil {
			return ErrAlreadyCheckedIn
		}

		if err := tx.Model(&database.EmbyUserAccount{}).
			Where("emby_user_id = ?", userID).
			Updates(map[string]any{
				"last_checkin_date": todayStr,
				"checkin_streak":    streak,
				"updated_at":        now,
			}).Error; err != nil {
			return err
		}

		note := fmt.Sprintf("每日签到第 %d 天（基础 +%d", streak, base)
		if vipBonus > 0 {
			note += fmt.Sprintf("，会员加成 +%d", vipBonus)
		}
		if milestoneBonus > 0 {
			note += fmt.Sprintf("，连签里程碑 +%d", milestoneBonus)
		}
		note += "）"

		wtx, _, err := s.adjustGranulesTx(tx, AdjustRequest{
			EmbyUserID:     userID,
			EmbyUserName:   userName,
			Delta:          totalReward,
			Type:           TxTypeCheckin,
			RelatedType:    "checkin",
			RelatedID:      todayStr,
			IdempotencyKey: fmt.Sprintf("checkin:%s:%s", userID, todayStr),
			Note:           note,
			Operator:       "system",
		})
		if err != nil {
			return err
		}

		out = &CheckinResult{
			Date:           todayStr,
			Streak:         streak,
			BaseReward:     base,
			VIPBonus:       vipBonus,
			MilestoneBonus: milestoneBonus,
			TotalReward:    totalReward,
			BalanceAfter:   wtx.BalanceAfter,
			IsVIP:          isVIP,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetCheckinCalendar returns the recent N-day (default 7) check-in strip and streak info.
func (s *Service) GetCheckinCalendar(ctx context.Context, userID string, days int) (*CheckinCalendar, error) {
	if days <= 0 || days > 31 {
		days = 7
	}
	cfg := s.GetSettings(ctx)
	now := s.now()
	todayStr := LocalDateString(now)
	yesterdayStr := LocalDateString(now.AddDate(0, 0, -1))
	startStr := LocalDateString(now.AddDate(0, 0, -(days - 1)))

	var records []database.CheckinRecord
	_ = s.db.WithContext(ctx).
		Where("emby_user_id = ? AND checkin_date >= ?", strings.TrimSpace(userID), startStr).
		Find(&records).Error
	recMap := make(map[string]database.CheckinRecord, len(records))
	for _, r := range records {
		recMap[r.CheckinDate] = r
	}

	var acct database.EmbyUserAccount
	_ = s.db.WithContext(ctx).Select("last_checkin_date, checkin_streak").Where("emby_user_id = ?", strings.TrimSpace(userID)).First(&acct).Error

	checkedToday := acct.LastCheckinDate == todayStr
	effectiveStreak := 0
	if acct.LastCheckinDate == todayStr || acct.LastCheckinDate == yesterdayStr {
		effectiveStreak = acct.CheckinStreak
	}

	nextMilestone := 7
	nextBonus := cfg.CheckinStreak7Bonus
	if effectiveStreak >= 7 && effectiveStreak < 14 {
		nextMilestone = 14
		nextBonus = cfg.CheckinStreak14Bonus
	} else if effectiveStreak >= 14 {
		nextMilestone = ((effectiveStreak / 30) + 1) * 30
		nextBonus = cfg.CheckinStreak30Bonus
	}

	dayList := make([]CheckinDayStatus, 0, days)
	for i := days - 1; i >= 0; i-- {
		d := LocalDateString(now.AddDate(0, 0, -i))
		rec, ok := recMap[d]
		dayList = append(dayList, CheckinDayStatus{
			Date:           d,
			CheckedIn:      ok,
			RewardGranules: rec.RewardGranules,
			IsToday:        d == todayStr,
		})
	}

	return &CheckinCalendar{
		CheckedInToday: checkedToday,
		Streak:         effectiveStreak,
		NextMilestone:  nextMilestone,
		NextBonus:      nextBonus,
		Days:           dayList,
	}, nil
}
