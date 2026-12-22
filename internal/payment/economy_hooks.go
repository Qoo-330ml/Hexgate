package payment

import (
	"context"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

// PointsDiscountQuote mirrors economy.PointsDiscountQuote without creating a
// package import cycle between internal/payment and internal/economy.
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

// EconomyHooks decouples payment order lifecycle from the points economy engine.
type EconomyHooks interface {
	QuotePointsDiscount(ctx context.Context, userID string, originalAmountCents int64, requestedPoints int64) (*PointsDiscountQuote, error)
	HoldOrderPoints(ctx context.Context, orderID, userID, userName string, points int64) error
	UnholdOrderPoints(ctx context.Context, orderID, userID, userName string, points int64, reason string) error
	OnOrderFulfilled(ctx context.Context, order *database.PaymentOrder) (cashback int64, inviteRebate int64, autoUnbanned bool, err error)
	OnOrderRefunded(ctx context.Context, order *database.PaymentOrder, refund *database.PaymentRefund, fullRefund bool) error
}
