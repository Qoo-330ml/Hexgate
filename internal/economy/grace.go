package economy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type SelfUnbanResult struct {
	CostGranules int64     `json:"cost_granules"`
	BufferDays   int       `json:"buffer_days"`
	NewExpiresAt time.Time `json:"new_expires_at"`
	BalanceAfter int64     `json:"balance_after"`
}

// SelfUnban allows a user banned specifically due to expired_grace_exhausted to
// consume points to restore their Emby account and receive a short buffer period.
// NEVER allows unbanning concurrent_ip, admin_manual, or any other ban reason.
func (s *Service) SelfUnban(ctx context.Context, userID, userName string) (*SelfUnbanResult, error) {
	cfg := s.GetSettings(ctx)
	if !cfg.Enabled {
		return nil, ErrEconomyDisabled
	}
	return s.selfUnbanWithParams(ctx, userID, userName, cfg.UnbanCost, cfg.UnbanBufferDays, "self_unban")
}

func (s *Service) selfUnbanWithParams(ctx context.Context, userID, userName string, cost int64, bufferDays int, relatedID string) (*SelfUnbanResult, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidParam
	}

	var ban database.EmbyUserBanState
	if err := s.db.WithContext(ctx).Where("emby_user_id = ? AND active = ?", userID, true).First(&ban).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUnbanNotEligible
		}
		return nil, err
	}
	if ban.Reason != BanReasonExpiredGrace {
		return nil, ErrUnbanNotEligible
	}
	if userName == "" {
		userName = ban.EmbyUserName
	}

	now := s.now()
	unbanOpID := generateID("unban")
	var balanceAfter int64

	// 1. Atomically deduct points first.
	if cost > 0 {
		wtx, _, err := s.AdjustGranules(ctx, AdjustRequest{
			EmbyUserID:     userID,
			EmbyUserName:   userName,
			Delta:          -cost,
			Type:           TxTypeSelfUnban,
			RelatedType:    "unban",
			RelatedID:      relatedID,
			IdempotencyKey: fmt.Sprintf("self_unban:%s", unbanOpID),
			Note:           fmt.Sprintf("积分解封到期封禁账号（赠送 %d 天缓冲期）", bufferDays),
			Operator:       userName,
		})
		if err != nil {
			return nil, err
		}
		balanceAfter = wtx.BalanceAfter
	} else {
		bal, _ := s.GetUserBalance(ctx, userID)
		balanceAfter = bal
	}

	// 2. Re-enable user on Emby server; if Emby fails, refund points immediately!
	if client := s.embyClient(); client != nil {
		if err := client.SetUserDisabled(ctx, userID, false); err != nil {
			if cost > 0 {
				_, _, _ = s.AdjustGranules(ctx, AdjustRequest{
					EmbyUserID:     userID,
					EmbyUserName:   userName,
					Delta:          cost,
					Type:           TxTypeAdminAdjust,
					RelatedType:    "unban_rollback",
					RelatedID:      unbanOpID,
					IdempotencyKey: fmt.Sprintf("self_unban_refund:%s", unbanOpID),
					Note:           "Emby 恢复账号失败，原路退回解封积分",
					Operator:       "system",
				})
			}
			return nil, fmt.Errorf("恢复 Emby 账号失败，积分已退回: %w", err)
		}
	}

	// 3. Clear ban state, reset grace days, and grant buffer period.
	var newExp time.Time
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&database.EmbyUserBanState{}).
			Where("emby_user_id = ? AND active = ? AND reason = ?", userID, true, BanReasonExpiredGrace).
			Updates(map[string]any{
				"active":     false,
				"cleared_at": now,
				"updated_at": now,
			}).Error; err != nil {
			return err
		}

		var acct database.EmbyUserAccount
		_ = tx.Where("emby_user_id = ?", userID).First(&acct).Error
		base := now
		if acct.ExpiresAt != nil && acct.ExpiresAt.After(now) {
			base = *acct.ExpiresAt
		}
		newExp = base.AddDate(0, 0, bufferDays)

		return tx.Model(&database.EmbyUserAccount{}).
			Where("emby_user_id = ?", userID).
			Updates(map[string]any{
				"expires_at":          newExp,
				"grace_deducted_days": 0,
				"grace_started_at":    nil,
				"updated_at":          now,
			}).Error
	})
	if err != nil {
		return nil, err
	}

	return &SelfUnbanResult{
		CostGranules: cost,
		BufferDays:   bufferDays,
		NewExpiresAt: newExp,
		BalanceAfter: balanceAfter,
	}, nil
}

type GracePassSummary struct {
	Date              string `json:"date"`
	ExpiredScanned    int    `json:"expired_scanned"`
	GraceDeducted     int    `json:"grace_deducted"`
	GraceWarned       int    `json:"grace_warned"`
	AutoBanned        int    `json:"auto_banned"`
	TempPerksReverted int    `json:"temp_perks_reverted"`
	Errors            int    `json:"errors"`
}

// RunGraceAndExpiryPass performs one idempotent pass of:
//  1. Daily grace deduction for expired non-permanent accounts (up to MaxGraceDays),
//     or auto-ban (expired_grace_exhausted) when points run out or grace limit is reached.
//  2. Reversion of expired temporary shop perks (ip_boost_temp and group_trial).
func (s *Service) RunGraceAndExpiryPass(ctx context.Context, now time.Time) GracePassSummary {
	if now.IsZero() {
		now = s.now()
	}
	todayStr := LocalDateString(now)
	sum := GracePassSummary{Date: todayStr}

	cfg := s.GetSettings(ctx)
	if cfg.Enabled {
		s.runDailyGraceDeduction(ctx, now, todayStr, cfg, &sum)
	}
	s.revertExpiredTempPerks(ctx, now, &sum)
	return sum
}

func (s *Service) runDailyGraceDeduction(ctx context.Context, now time.Time, todayStr string, cfg Settings, sum *GracePassSummary) {
	if cfg.DailyGraceCost <= 0 {
		return
	}
	todayStart := LocalDayStart(now)
	var expired []database.EmbyUserAccount
	if err := s.db.WithContext(ctx).
		Where("enabled = ? AND never_expires = ? AND expires_at IS NOT NULL AND expires_at < ?", true, false, todayStart).
		Find(&expired).Error; err != nil {
		sum.Errors++
		return
	}

	// Build active ban lookup so already-banned accounts are skipped.
	var activeBans []database.EmbyUserBanState
	_ = s.db.WithContext(ctx).Where("active = ?", true).Find(&activeBans).Error
	bannedSet := make(map[string]bool, len(activeBans))
	for _, b := range activeBans {
		bannedSet[b.EmbyUserID] = true
	}

	client := s.embyClient()
	for _, acct := range expired {
		if !database.EmbyUserAccountExpired(acct, now) {
			continue
		}
		if bannedSet[acct.EmbyUserID] {
			continue
		}
		sum.ExpiredScanned++

		idemKey := fmt.Sprintf("grace:%s:%s", acct.EmbyUserID, todayStr)
		var alreadyCount int64
		_ = s.db.WithContext(ctx).Model(&database.WalletTransaction{}).
			Where("idempotency_key = ?", idemKey).
			Count(&alreadyCount).Error
		if alreadyCount > 0 {
			continue
		}

		// Eligible for today's grace deduction?
		if acct.GraceDeductedDays < cfg.MaxGraceDays && acct.Granules >= cfg.DailyGraceCost {
			_, applied, err := s.AdjustGranules(ctx, AdjustRequest{
				EmbyUserID:     acct.EmbyUserID,
				EmbyUserName:   acct.EmbyUserName,
				Delta:          -cfg.DailyGraceCost,
				Type:           TxTypeGraceDeduct,
				RelatedType:    "grace_day",
				RelatedID:      todayStr,
				IdempotencyKey: idemKey,
				Note:           fmt.Sprintf("会员到期保号扣分（第 %d/%d 天）", acct.GraceDeductedDays+1, cfg.MaxGraceDays),
				Operator:       "system",
			})
			if err != nil {
				if errors.Is(err, ErrInsufficientPoints) {
					// Fell below balance concurrently -> proceed to ban below.
				} else {
					sum.Errors++
					continue
				}
			} else if applied {
				newDays := acct.GraceDeductedDays + 1
				updates := map[string]any{
					"grace_deducted_days": newDays,
					"updated_at":          now,
				}
				if acct.GraceStartedAt == nil {
					updates["grace_started_at"] = now
				}
				_ = s.db.WithContext(ctx).Model(&database.EmbyUserAccount{}).
					Where("emby_user_id = ?", acct.EmbyUserID).
					Updates(updates).Error
				sum.GraceDeducted++
				if newDays >= cfg.GraceWarnDay {
					sum.GraceWarned++
					s.emitAlert("economy.grace_warning",
						fmt.Sprintf("用户 %s 宽限扣分即将耗尽", acct.EmbyUserName),
						fmt.Sprintf("用户 %s 会员已过期，当前已连续宽限扣分 %d/%d 天，耗尽后将自动封禁",
							acct.EmbyUserName, newDays, cfg.MaxGraceDays))
				}
				continue
			} else {
				// Already applied earlier today.
				continue
			}
		}

		// Grace exhausted or insufficient points -> auto-ban!
		if client != nil {
			if err := client.SetUserDisabled(ctx, acct.EmbyUserID, true); err != nil {
				sum.Errors++
				continue
			}
		}
		banMsg := fmt.Sprintf("会员到期且积分不足或已达最大宽限 %d 天，已自动封禁（可通过 /my 积分解封或 /pay 续费自动恢复）", cfg.MaxGraceDays)
		state := database.EmbyUserBanState{
			EmbyUserID:   acct.EmbyUserID,
			EmbyUserName: acct.EmbyUserName,
			Reason:       BanReasonExpiredGrace,
			Active:       true,
			Message:      banMsg,
			UpdatedAt:    now,
		}
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "emby_user_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"emby_user_name": state.EmbyUserName,
				"reason":         state.Reason,
				"active":         true,
				"message":        state.Message,
				"updated_at":     now,
				"cleared_at":     nil,
			}),
		}).Create(&state).Error; err != nil {
			sum.Errors++
			continue
		}
		sum.AutoBanned++
		s.emitAlert("economy.grace_autoban",
			fmt.Sprintf("用户 %s 到期宽限耗尽已自动封禁", acct.EmbyUserName),
			fmt.Sprintf("用户 %s (ID=%s) 已扣宽限 %d/%d 天、剩余积分 %d，系统已禁用其 Emby 账号",
				acct.EmbyUserName, acct.EmbyUserID, acct.GraceDeductedDays, cfg.MaxGraceDays, acct.Granules))
	}
}

func (s *Service) revertExpiredTempPerks(ctx context.Context, now time.Time, sum *GracePassSummary) {
	var due []database.PointsRedeemOrder
	if err := s.db.WithContext(ctx).
		Where("status = ? AND expires_at IS NOT NULL AND expires_at <= ?", RedeemStatusActive, now).
		Limit(100).
		Find(&due).Error; err != nil {
		sum.Errors++
		return
	}
	reloadPool := false
	for _, ord := range due {
		payload := parseRevertPayload(ord.RevertPayloadJSON)
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// CAS check still active.
			res := tx.Model(&database.PointsRedeemOrder{}).
				Where("id = ? AND status = ?", ord.ID, RedeemStatusActive).
				Updates(map[string]any{
					"status":      RedeemStatusReverted,
					"reverted_at": now,
					"updated_at":  now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil
			}

			switch ord.ItemType {
			case ItemTypeIPBoostTemp:
				delta := int(toFloat64(payload["ip_delta"]))
				if delta > 0 {
					var acct database.EmbyUserAccount
					if err := tx.Where("emby_user_id = ?", ord.EmbyUserID).First(&acct).Error; err == nil {
						nextThreshold := acct.IPThreshold - delta
						if nextThreshold < 0 {
							nextThreshold = 0
						}
						if err := tx.Model(&database.EmbyUserAccount{}).
							Where("emby_user_id = ?", ord.EmbyUserID).
							Updates(map[string]any{"ip_threshold": nextThreshold, "updated_at": now}).Error; err != nil {
							return err
						}
					}
				}
			case ItemTypeGroupTrial:
				alreadyMember, _ := payload["already_member"].(bool)
				gid, _ := payload["group_id"].(string)
				if !alreadyMember && strings.TrimSpace(gid) != "" {
					if err := tx.Where("group_id = ? AND user_id = ?", strings.TrimSpace(gid), ord.EmbyUserID).
						Delete(&database.EmbyUserGroupMember{}).Error; err != nil {
						return err
					}
					reloadPool = true
				}
			}
			return nil
		})
		if err != nil {
			sum.Errors++
			continue
		}
		sum.TempPerksReverted++
	}
	if reloadPool && s.onPoolReload != nil {
		go s.onPoolReload()
	}
}

func toFloat64(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

// GraceWorker runs RunGraceAndExpiryPass periodically in the background.
type GraceWorker struct {
	svc       *Service
	interval  time.Duration
	mu        sync.Mutex
	stopCh    chan struct{}
	doneCh    chan struct{}
	running   bool
	lastRunAt *time.Time
	lastSum   GracePassSummary
	runCount  int64
}

type GraceWorkerStatus struct {
	Running         bool             `json:"running"`
	IntervalSeconds int              `json:"interval_seconds"`
	LastRunAt       *time.Time       `json:"last_run_at,omitempty"`
	RunCount        int64            `json:"run_count"`
	LastSummary     GracePassSummary `json:"last_summary"`
}

func NewGraceWorker(svc *Service, interval time.Duration) *GraceWorker {
	if interval <= 0 {
		interval = time.Hour
	}
	return &GraceWorker{svc: svc, interval: interval}
}

func (w *GraceWorker) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopCh != nil {
		return
	}
	w.stopCh = make(chan struct{})
	w.doneCh = make(chan struct{})
	w.running = true
	go w.loop(w.stopCh, w.doneCh)
}

func (w *GraceWorker) Stop() {
	w.mu.Lock()
	stopCh := w.stopCh
	doneCh := w.doneCh
	w.stopCh = nil
	w.doneCh = nil
	w.running = false
	w.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
		<-doneCh
	}
}

func (w *GraceWorker) RunNow(ctx context.Context) GracePassSummary {
	now := w.svc.now()
	sum := w.svc.RunGraceAndExpiryPass(ctx, now)
	w.mu.Lock()
	t := now
	w.lastRunAt = &t
	w.lastSum = sum
	w.runCount++
	w.mu.Unlock()
	return sum
}

func (w *GraceWorker) Status() GraceWorkerStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	var lastCopy *time.Time
	if w.lastRunAt != nil {
		t := *w.lastRunAt
		lastCopy = &t
	}
	return GraceWorkerStatus{
		Running:         w.running,
		IntervalSeconds: int(w.interval.Seconds()),
		LastRunAt:       lastCopy,
		RunCount:        w.runCount,
		LastSummary:     w.lastSum,
	}
}

func (w *GraceWorker) loop(stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			w.RunNow(ctx)
			cancel()
		}
	}
}
