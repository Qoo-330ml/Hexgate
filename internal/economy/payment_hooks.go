package economy

import (
	"context"
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

// PointsDiscountQuote describes how many points can be applied to a cash order
// and the resulting payable amount + estimated cashback.
type PointsDiscountQuote struct {
	Enabled             bool  `json:"enabled"`
	UserBalance         int64 `json:"user_balance"`
	PointsPerYuan       int64 `json:"points_per_yuan"`
	MaxDiscountPct      int   `json:"max_discount_pct"`
	MaxUsablePoints     int64 `json:"max_usable_points"`
	MaxDiscountCents    int64 `json:"max_discount_cents"`
	AppliedPoints       int64 `json:"applied_points"`
	DiscountCents       int64 `json:"discount_cents"`
	OriginalAmountCents int64 `json:"original_amount_cents"`
	FinalAmountCents    int64 `json:"final_amount_cents"`
	EstimatedCashback   int64 `json:"estimated_cashback"`
}

// QuotePointsDiscount computes the exact points discount for a given cash price and user balance.
// Guarantee: FinalAmountCents >= 1 cent, and DiscountCents <= original * MaxPointsDiscountPct / 100.
func (s *Service) QuotePointsDiscount(ctx context.Context, userID string, originalAmountCents int64, requestedPoints int64) (*PointsDiscountQuote, error) {
	cfg := s.GetSettings(ctx)
	bal, err := s.GetUserBalance(ctx, userID)
	if err != nil {
		return nil, err
	}

	q := &PointsDiscountQuote{
		Enabled:             cfg.Enabled && cfg.MaxPointsDiscountPct > 0,
		UserBalance:         bal,
		PointsPerYuan:       cfg.PointsPerYuan,
		MaxDiscountPct:      cfg.MaxPointsDiscountPct,
		OriginalAmountCents: originalAmountCents,
		FinalAmountCents:    originalAmountCents,
	}

	if q.Enabled && originalAmountCents > 1 && bal > 0 {
		maxDisc := (originalAmountCents * int64(cfg.MaxPointsDiscountPct)) / 100
		if maxDisc >= originalAmountCents {
			maxDisc = originalAmountCents - 1
		}
		if maxDisc > 0 {
			maxPtsByCap := (maxDisc * cfg.PointsPerYuan) / 100
			maxUsable := bal
			if maxUsable > maxPtsByCap {
				maxUsable = maxPtsByCap
			}
			// Snap maxUsable to integer cents so no fractional points are wasted.
			maxDiscExact := (maxUsable * 100) / cfg.PointsPerYuan
			if maxDiscExact > 0 {
				maxUsable = (maxDiscExact*cfg.PointsPerYuan + 99) / 100
				if maxUsable > bal {
					maxUsable = bal
					maxDiscExact = (maxUsable * 100) / cfg.PointsPerYuan
				}
			} else {
				maxUsable = 0
			}
			q.MaxUsablePoints = maxUsable
			q.MaxDiscountCents = maxDiscExact

			if requestedPoints > 0 && maxUsable > 0 {
				usePts := requestedPoints
				if usePts > maxUsable {
					usePts = maxUsable
				}
				disc := (usePts * 100) / cfg.PointsPerYuan
				if disc > 0 {
					usePts = (disc*cfg.PointsPerYuan + 99) / 100
					if usePts > maxUsable {
						usePts = maxUsable
						disc = (usePts * 100) / cfg.PointsPerYuan
					}
					q.AppliedPoints = usePts
					q.DiscountCents = disc
					q.FinalAmountCents = originalAmountCents - disc
				}
			}
		}
	}

	if cfg.Enabled && cfg.CashbackRatePct > 0 && q.FinalAmountCents > 0 {
		q.EstimatedCashback = (q.FinalAmountCents * cfg.PointsPerYuan * int64(cfg.CashbackRatePct)) / 10000
	}
	return q, nil
}

// HoldOrderPoints atomically freezes points when a cash order is created.
func (s *Service) HoldOrderPoints(ctx context.Context, orderID, userID, userName string, points int64) error {
	if points <= 0 {
		return nil
	}
	_, _, err := s.AdjustGranules(ctx, AdjustRequest{
		EmbyUserID:     userID,
		EmbyUserName:   userName,
		Delta:          -points,
		Type:           TxTypeOrderPointsHold,
		RelatedType:    "payment_order",
		RelatedID:      orderID,
		RelatedOrderID: orderID,
		IdempotencyKey: fmt.Sprintf("hold:%s", orderID),
		Note:           fmt.Sprintf("订单 %s 积分抵扣预扣", orderID),
		Operator:       userName,
	})
	return err
}

// UnholdOrderPoints returns previously held points when an unpaid order fails, expires, or closes.
func (s *Service) UnholdOrderPoints(ctx context.Context, orderID, userID, userName string, points int64, reason string) error {
	if points <= 0 || strings.TrimSpace(userID) == "" {
		return nil
	}
	note := fmt.Sprintf("订单 %s 未支付退回预扣积分", orderID)
	if strings.TrimSpace(reason) != "" {
		note += "（" + strings.TrimSpace(reason) + "）"
	}
	_, _, err := s.AdjustGranules(ctx, AdjustRequest{
		EmbyUserID:     userID,
		EmbyUserName:   userName,
		Delta:          points,
		Type:           TxTypeOrderPointsUnhold,
		RelatedType:    "payment_order",
		RelatedID:      orderID,
		RelatedOrderID: orderID,
		IdempotencyKey: fmt.Sprintf("unhold:%s", orderID),
		Note:           note,
		Operator:       "system",
	})
	return err
}

type OrderFulfilledEvent struct {
	OrderID      string
	EmbyUserID   string
	EmbyUserName string
	AmountCents  int64 // actual cash paid (after points discount)
}

type OrderFulfilledPointsResult struct {
	CashbackGranules     int64  `json:"cashback_granules"`
	InviteRebateGranules int64  `json:"invite_rebate_granules"`
	InviterEmbyUserID    string `json:"inviter_emby_user_id,omitempty"`
	AutoUnbanned         bool   `json:"auto_unbanned"`
}

// OnOrderFulfilled runs after a cash order's entitlement has been granted:
//  1. Resets grace_deducted_days and auto-unbans if banned due to expired_grace_exhausted.
//  2. Credits cashback calculated strictly on actual cash paid (AmountCents).
//  3. Credits inviter 10% first-pay rebate (idempotent per invitee; blocks self-invite).
func (s *Service) OnOrderFulfilled(ctx context.Context, ev OrderFulfilledEvent) (*OrderFulfilledPointsResult, error) {
	res := &OrderFulfilledPointsResult{}
	userID := strings.TrimSpace(ev.EmbyUserID)
	if userID == "" {
		return res, nil
	}
	now := s.now()

	// 1. Always reset grace deduction state on successful cash fulfillment.
	_ = s.db.WithContext(ctx).Model(&database.EmbyUserAccount{}).
		Where("emby_user_id = ?", userID).
		Updates(map[string]any{
			"grace_deducted_days": 0,
			"grace_started_at":    nil,
			"updated_at":          now,
		}).Error

	// Auto-unban if the user was banned solely due to expired_grace_exhausted.
	var ban database.EmbyUserBanState
	if err := s.db.WithContext(ctx).
		Where("emby_user_id = ? AND active = ? AND reason = ?", userID, true, BanReasonExpiredGrace).
		First(&ban).Error; err == nil {
		if client := s.embyClient(); client != nil {
			_ = client.SetUserDisabled(ctx, userID, false)
		}
		_ = s.db.WithContext(ctx).Model(&database.EmbyUserBanState{}).
			Where("emby_user_id = ? AND active = ? AND reason = ?", userID, true, BanReasonExpiredGrace).
			Updates(map[string]any{"active": false, "cleared_at": now, "updated_at": now}).Error
		res.AutoUnbanned = true
	}

	cfg := s.GetSettings(ctx)
	if !cfg.Enabled || ev.AmountCents <= 0 {
		return res, nil
	}

	// 2. Cashback strictly on actual cash paid (AmountCents, NOT OriginalAmountCents).
	if cfg.CashbackRatePct > 0 {
		cashback := (ev.AmountCents * cfg.PointsPerYuan * int64(cfg.CashbackRatePct)) / 10000
		if cashback > 0 {
			wtx, _, err := s.AdjustGranules(ctx, AdjustRequest{
				EmbyUserID:     userID,
				EmbyUserName:   ev.EmbyUserName,
				Delta:          cashback,
				Type:           TxTypeCashback,
				RelatedType:    "payment_order",
				RelatedID:      ev.OrderID,
				RelatedOrderID: ev.OrderID,
				IdempotencyKey: fmt.Sprintf("cashback:%s", ev.OrderID),
				Note:           fmt.Sprintf("订单 %s 消费返积分（实付 ¥%.2f × %d%%）", ev.OrderID, float64(ev.AmountCents)/100.0, cfg.CashbackRatePct),
				Operator:       "system",
			})
			if err == nil && wtx != nil {
				res.CashbackGranules = wtx.AmountGranules
				_ = s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
					Where("order_id = ?", ev.OrderID).
					Update("cashback_granules", wtx.AmountGranules).Error
			}
		}
	}

	// 3. Inviter first-pay rebate (10% equivalent points on invitee's first cash order).
	if cfg.InviteFirstPayPct > 0 {
		var acct database.EmbyUserAccount
		if err := s.db.WithContext(ctx).Select("inviter_emby_user_id").Where("emby_user_id = ?", userID).First(&acct).Error; err == nil {
			inviterID := strings.TrimSpace(acct.InviterEmbyUserID)
			if inviterID != "" && inviterID != userID {
				rebate := (ev.AmountCents * cfg.PointsPerYuan * int64(cfg.InviteFirstPayPct)) / 10000
				if rebate > 0 {
					var inviter database.EmbyUserAccount
					_ = s.db.WithContext(ctx).Select("emby_user_name").Where("emby_user_id = ?", inviterID).First(&inviter).Error
					wtx, applied, err := s.AdjustGranules(ctx, AdjustRequest{
						EmbyUserID:     inviterID,
						EmbyUserName:   inviter.EmbyUserName,
						Delta:          rebate,
						Type:           TxTypeInviteRebate,
						RelatedType:    "invite_first_pay",
						RelatedID:      userID,
						RelatedOrderID: ev.OrderID,
						IdempotencyKey: fmt.Sprintf("invite_first_pay:%s", userID),
						Note:           fmt.Sprintf("邀请好友 %s 首次现金付费返利（实付 ¥%.2f × %d%%）", ev.EmbyUserName, float64(ev.AmountCents)/100.0, cfg.InviteFirstPayPct),
						Operator:       "system",
					})
					if err == nil && applied && wtx != nil {
						res.InviteRebateGranules = wtx.AmountGranules
						res.InviterEmbyUserID = inviterID
					}
				}
			}
		}
	}

	return res, nil
}

type OrderRefundedEvent struct {
	RefundID          string
	OrderID           string
	EmbyUserID        string
	EmbyUserName      string
	OrderAmountCents  int64
	RefundAmountCents int64
	FullRefund        bool
	PointsUsed        int64
	PointsHeld        bool
	CashbackGranules  int64
}

// OnOrderRefunded returns held discount points and claws back cashback & inviter first-pay rebate
// (clamped to zero so a refund is never blocked by insufficient points).
func (s *Service) OnOrderRefunded(ctx context.Context, ev OrderRefundedEvent) error {
	userID := strings.TrimSpace(ev.EmbyUserID)
	if userID == "" || ev.OrderAmountCents <= 0 {
		return nil
	}

	// 1. Return held points used for discount.
	if ev.PointsUsed > 0 && ev.PointsHeld {
		returnPts := ev.PointsUsed
		if !ev.FullRefund && ev.RefundAmountCents < ev.OrderAmountCents {
			returnPts = (ev.PointsUsed * ev.RefundAmountCents) / ev.OrderAmountCents
		}
		if returnPts > 0 {
			_, _, _ = s.AdjustGranules(ctx, AdjustRequest{
				EmbyUserID:     userID,
				EmbyUserName:   ev.EmbyUserName,
				Delta:          returnPts,
				Type:           TxTypeOrderPointsRefund,
				RelatedType:    "payment_refund",
				RelatedID:      ev.RefundID,
				RelatedOrderID: ev.OrderID,
				IdempotencyKey: fmt.Sprintf("refund_pts:%s", ev.RefundID),
				Note:           fmt.Sprintf("订单 %s 退款退回抵扣积分", ev.OrderID),
				Operator:       "system",
			})
		}
	}

	// 2. Claw back cashback (clamped to 0).
	if ev.CashbackGranules > 0 {
		clawback := ev.CashbackGranules
		if !ev.FullRefund && ev.RefundAmountCents < ev.OrderAmountCents {
			clawback = (ev.CashbackGranules * ev.RefundAmountCents) / ev.OrderAmountCents
		}
		if clawback > 0 {
			_, _, _ = s.AdjustGranules(ctx, AdjustRequest{
				EmbyUserID:       userID,
				EmbyUserName:     ev.EmbyUserName,
				Delta:            -clawback,
				Type:             TxTypeCashbackClawback,
				RelatedType:      "payment_refund",
				RelatedID:        ev.RefundID,
				RelatedOrderID:   ev.OrderID,
				IdempotencyKey:   fmt.Sprintf("clawback_cashback:%s", ev.RefundID),
				Note:             fmt.Sprintf("订单 %s 退款扣回消费返积分", ev.OrderID),
				Operator:         "system",
				AllowClampToZero: true,
			})
		}
	}

	// 3. Claw back inviter first-pay rebate if this exact order triggered it (clamped to 0).
	var invTx database.WalletTransaction
	if err := s.db.WithContext(ctx).
		Where("type = ? AND related_order_id = ?", TxTypeInviteRebate, ev.OrderID).
		First(&invTx).Error; err == nil && invTx.AmountGranules > 0 {
		clawback := invTx.AmountGranules
		if !ev.FullRefund && ev.RefundAmountCents < ev.OrderAmountCents {
			clawback = (invTx.AmountGranules * ev.RefundAmountCents) / ev.OrderAmountCents
		}
		if clawback > 0 {
			_, _, _ = s.AdjustGranules(ctx, AdjustRequest{
				EmbyUserID:       invTx.EmbyUserID,
				EmbyUserName:     invTx.EmbyUserName,
				Delta:            -clawback,
				Type:             TxTypeInviteRebateClawback,
				RelatedType:      "payment_refund",
				RelatedID:        ev.RefundID,
				RelatedOrderID:   ev.OrderID,
				IdempotencyKey:   fmt.Sprintf("clawback_invite:%s", ev.RefundID),
				Note:             fmt.Sprintf("被邀好友订单 %s 退款扣回首单返利积分", ev.OrderID),
				Operator:         "system",
				AllowClampToZero: true,
			})
		}
	}

	return nil
}
