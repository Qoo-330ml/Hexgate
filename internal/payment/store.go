package payment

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

// Product types.
const (
	ProductTypePlanRenew = "plan_renew"
	ProductTypePermanent = "permanent"
	ProductTypePlanNew   = "plan_new"
	ProductTypeWhitelist = "whitelist"
)

// Payment dimension statuses (pay_status).
const (
	PayStatusUnpaid          = "unpaid"
	PayStatusPaid            = "paid"
	PayStatusExpired         = "expired"
	PayStatusClosed          = "closed"
	PayStatusPartialRefunded = "partial_refunded"
	PayStatusRefunded        = "refunded"
)

// Fulfillment dimension statuses (grant_status).
const (
	GrantStatusNone    = "none"
	GrantStatusPending = "pending"
	GrantStatusDone    = "done"
	GrantStatusFailed  = "failed"
	GrantStatusRevoked = "revoked"
)

// Derived display statuses for user-facing /pay UI.
const (
	DisplayStatusPending   = "pending"
	DisplayStatusPaid      = "paid"
	DisplayStatusFulfilled = "fulfilled"
	DisplayStatusFailed    = "failed"
	DisplayStatusExpired   = "expired"
	DisplayStatusClosed    = "closed"
	DisplayStatusRefunded  = "refunded"
)

// Refund statuses.
const (
	RefundStatusPending = "pending"
	RefundStatusSuccess = "success"
	RefundStatusFailed  = "failed"
)

// Event types for payment_events.
const (
	EventCreated            = "created"
	EventProviderCreated    = "provider_created"
	EventNotifyReceived     = "notify_received"
	EventNotifyRejected     = "notify_rejected"
	EventQuerySynced        = "query_synced"
	EventPaid               = "paid"
	EventLatePaid           = "late_paid"
	EventGrantStarted       = "grant_started"
	EventGrantSucceeded     = "grant_succeeded"
	EventGrantFailed        = "grant_failed"
	EventExpired            = "expired"
	EventClosed             = "closed"
	EventRefundCreated      = "refund_created"
	EventRefundSucceeded    = "refund_succeeded"
	EventRefundFailed       = "refund_failed"
	EventEntitlementRevoked = "entitlement_revoked"
)

var (
	ErrProductNotFound   = errors.New("商品不存在")
	ErrOutOfStock        = errors.New("商品库存不足")
	ErrOrderNotFound     = errors.New("订单不存在")
	ErrInvalidTransition = errors.New("订单状态不允许此操作")
	ErrRefundExceedsPaid = errors.New("退款金额超过可退余额")
)

func IsValidProductType(t string) bool {
	switch strings.TrimSpace(t) {
	case ProductTypePlanRenew, ProductTypePermanent, ProductTypePlanNew, ProductTypeWhitelist:
		return true
	default:
		return false
	}
}

// DisplayStatus derives the simplified user-facing status from pay_status x grant_status.
func DisplayStatus(payStatus, grantStatus string) string {
	switch payStatus {
	case PayStatusUnpaid:
		return DisplayStatusPending
	case PayStatusExpired:
		return DisplayStatusExpired
	case PayStatusClosed:
		return DisplayStatusClosed
	case PayStatusPartialRefunded, PayStatusRefunded:
		return DisplayStatusRefunded
	case PayStatusPaid:
		switch grantStatus {
		case GrantStatusDone:
			return DisplayStatusFulfilled
		case GrantStatusFailed:
			return DisplayStatusFailed
		default:
			return DisplayStatusPaid
		}
	default:
		return DisplayStatusPending
	}
}

// EntitlementSnapshot freezes product grant parameters at order creation time.
type EntitlementSnapshot struct {
	ProductType       string   `json:"product_type"`
	DurationDays      int      `json:"duration_days"`
	GroupID           string   `json:"group_id,omitempty"`
	LibraryScope      string   `json:"library_scope,omitempty"`
	AllowedLibraryIDs []string `json:"allowed_library_ids,omitempty"`
}

// Store encapsulates all CAS-protected database operations for the payment domain.
type Store struct {
	db *gorm.DB
}

func NewStore(db *gorm.DB) *Store {
	return &Store{db: db}
}

func (s *Store) DB() *gorm.DB { return s.db }

func (s *Store) runTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return database.RetryTransactionOnBusyWithPolicy(ctx, database.InteractiveBusyRetryPolicy(), s.db, fn)
}

// --- Products ---

func (s *Store) ListProducts(ctx context.Context, enabledOnly bool) ([]database.PaymentProduct, error) {
	var out []database.PaymentProduct
	q := s.db.WithContext(ctx).Where("deleted_at IS NULL")
	if enabledOnly {
		q = q.Where("enabled = ?", true)
	}
	err := q.Order("sort_order ASC, created_at ASC").Find(&out).Error
	return out, err
}

func (s *Store) GetProduct(ctx context.Context, id string) (*database.PaymentProduct, error) {
	var p database.PaymentProduct
	err := s.db.WithContext(ctx).Where("id = ? AND deleted_at IS NULL", strings.TrimSpace(id)).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrProductNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) CreateProduct(ctx context.Context, p *database.PaymentProduct) error {
	return s.db.WithContext(ctx).Create(p).Error
}

func (s *Store) UpdateProduct(ctx context.Context, id string, fields map[string]any) (*database.PaymentProduct, error) {
	fields["updated_at"] = time.Now()
	tx := s.db.WithContext(ctx).Model(&database.PaymentProduct{}).
		Where("id = ? AND deleted_at IS NULL", strings.TrimSpace(id)).
		Updates(fields)
	if tx.Error != nil {
		return nil, tx.Error
	}
	if tx.RowsAffected == 0 {
		return nil, ErrProductNotFound
	}
	return s.GetProduct(ctx, id)
}

func (s *Store) SoftDeleteProduct(ctx context.Context, id string) error {
	now := time.Now()
	tx := s.db.WithContext(ctx).Model(&database.PaymentProduct{}).
		Where("id = ? AND deleted_at IS NULL", strings.TrimSpace(id)).
		Updates(map[string]any{
			"enabled":    false,
			"deleted_at": &now,
			"updated_at": now,
		})
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		return ErrProductNotFound
	}
	return nil
}

// SeedDefaultProducts inserts the 5 recommended starter products if not already present.
func (s *Store) SeedDefaultProducts(ctx context.Context) (int, error) {
	defaults := []database.PaymentProduct{
		{
			ID: "month_30", Name: "月度会员", Description: "按月灵活续期，付款后自动延长账号有效期",
			ProductType: ProductTypePlanRenew, PriceCents: 1500, Currency: "CNY", DurationDays: 30,
			LibraryScope: "all", AllowedLibraryIDsJSON: "[]", Badge: "",
			FeaturesJSON: `["有效期 +30 天","到期日自动顺延累加","付款后秒级生效"]`,
			Enabled:      true, SortOrder: 10,
		},
		{
			ID: "quarter_90", Name: "季度会员", Description: "90 天畅享，折合日均更划算",
			ProductType: ProductTypePlanRenew, PriceCents: 4000, Currency: "CNY", DurationDays: 90,
			LibraryScope: "all", AllowedLibraryIDsJSON: "[]", Badge: "推荐",
			FeaturesJSON: `["有效期 +90 天","约合 ¥0.44 / 天","支持在剩余时长上顺延"]`,
			Enabled:      true, SortOrder: 20,
		},
		{
			ID: "year_365", Name: "年度会员", Description: "全年无忧续期，最超值年卡方案",
			ProductType: ProductTypePlanRenew, PriceCents: 13800, Currency: "CNY", DurationDays: 365,
			LibraryScope: "all", AllowedLibraryIDsJSON: "[]", Badge: "最超值",
			FeaturesJSON: `["有效期 +365 天","约合 ¥0.38 / 天","全年免频繁续费"]`,
			Enabled:      true, SortOrder: 30,
		},
		{
			ID: "perm_1", Name: "永久会员", Description: "一次买断，账号永久有效不再到期",
			ProductType: ProductTypePermanent, PriceCents: 39800, Currency: "CNY", DurationDays: 0,
			LibraryScope: "all", AllowedLibraryIDsJSON: "[]", Badge: "买断",
			FeaturesJSON: `["账号标记为永久有效","免去到期停用烦恼","立即可用"]`,
			Enabled:      true, SortOrder: 40,
		},
		{
			ID: "new_month_30", Name: "新用户开号 · 月度", Description: "自动创建全新 Emby 账号并附带 30 天初始时长",
			ProductType: ProductTypePlanNew, PriceCents: 1500, Currency: "CNY", DurationDays: 30,
			LibraryScope: "all", AllowedLibraryIDsJSON: "[]", Badge: "新客",
			FeaturesJSON: `["全程免登录自助开号","付款后自动创建账号","含 30 天初始有效期"]`,
			Enabled:      true, SortOrder: 50,
		},
	}

	inserted := 0
	for _, item := range defaults {
		var count int64
		if err := s.db.WithContext(ctx).Model(&database.PaymentProduct{}).Where("id = ?", item.ID).Count(&count).Error; err != nil {
			return inserted, err
		}
		if count > 0 {
			continue
		}
		p := item
		if err := s.db.WithContext(ctx).Create(&p).Error; err != nil {
			return inserted, err
		}
		inserted++
	}
	return inserted, nil
}

// --- Orders & Stock CAS ---

// CreateOrderWithReserve atomically reserves limited stock (if stock > 0), inserts the order,
// and appends the initial "created" event.
func (s *Store) CreateOrderWithReserve(ctx context.Context, order *database.PaymentOrder, hasLimitedStock bool) error {
	return s.runTx(ctx, func(tx *gorm.DB) error {
		if hasLimitedStock {
			res := tx.Model(&database.PaymentProduct{}).
				Where("id = ? AND deleted_at IS NULL AND enabled = ? AND stock > 0 AND (sold + reserved) < stock", order.ProductID, true).
				Updates(map[string]any{
					"reserved":   gorm.Expr("reserved + 1"),
					"updated_at": time.Now(),
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrOutOfStock
			}
			order.StockReserved = true
		}
		if err := tx.Create(order).Error; err != nil {
			return err
		}
		return appendEventTx(tx, order.OrderID, EventCreated, "user",
			fmt.Sprintf("创建订单（%s · ¥%s）", order.ProductName, CentsToYuan(order.AmountCents)), "")
	})
}

func (s *Store) AttachProviderOrder(ctx context.Context, orderID, providerOrderID, payURL, qrCode, raw string) error {
	return s.runTx(ctx, func(tx *gorm.DB) error {
		if err := tx.Model(&database.PaymentOrder{}).
			Where("order_id = ?", orderID).
			Updates(map[string]any{
				"provider_order_id": providerOrderID,
				"pay_url":           payURL,
				"qr_code":           qrCode,
				"updated_at":        time.Now(),
			}).Error; err != nil {
			return err
		}
		return appendEventTx(tx, orderID, EventProviderCreated, "system",
			fmt.Sprintf("已创建支付单（%s）", providerOrderID), raw)
	})
}

// AbortUnpaidOrder closes an unpaid order (e.g., provider creation failed), wipes any encrypted
// provisioning payload, and releases reserved stock atomically.
func (s *Store) AbortUnpaidOrder(ctx context.Context, orderID, actor, reason string) error {
	_, err := s.transitionUnpaidToTerminal(ctx, orderID, PayStatusClosed, EventClosed, actor, reason)
	return err
}

func (s *Store) ExpireOrderCAS(ctx context.Context, orderID, actor, reason string) (bool, error) {
	return s.transitionUnpaidToTerminal(ctx, orderID, PayStatusExpired, EventExpired, actor, reason)
}

func (s *Store) CloseOrderCAS(ctx context.Context, orderID, actor, reason string) (bool, error) {
	return s.transitionUnpaidToTerminal(ctx, orderID, PayStatusClosed, EventClosed, actor, reason)
}

func (s *Store) transitionUnpaidToTerminal(ctx context.Context, orderID, targetStatus, eventType, actor, reason string) (bool, error) {
	var transitioned bool
	err := s.runTx(ctx, func(tx *gorm.DB) error {
		var ord database.PaymentOrder
		if err := tx.Where("order_id = ?", orderID).First(&ord).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOrderNotFound
			}
			return err
		}
		now := time.Now()
		res := tx.Model(&database.PaymentOrder{}).
			Where("order_id = ? AND pay_status = ?", orderID, PayStatusUnpaid).
			Updates(map[string]any{
				"pay_status":               targetStatus,
				"provisioning_payload_enc": "",
				"stock_reserved":           false,
				"last_error":               reason,
				"updated_at":               now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		transitioned = true
		if ord.StockReserved {
			if err := tx.Model(&database.PaymentProduct{}).
				Where("id = ? AND reserved > 0", ord.ProductID).
				Updates(map[string]any{
					"reserved":   gorm.Expr("reserved - 1"),
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
		}
		return appendEventTx(tx, orderID, eventType, actor, reason, "")
	})
	return transitioned, err
}

// MarkPaidCAS atomically transitions an unpaid or expired order to paid, converts reserved stock
// into sold (or increments sold for unlimited/late-paid orders), and records the audit event.
func (s *Store) MarkPaidCAS(ctx context.Context, orderID, providerOrderID, verifySource string, paidAt time.Time, rawPayload string) (*database.PaymentOrder, bool, bool, error) {
	var updated database.PaymentOrder
	var transitioned bool
	var latePayment bool

	err := s.runTx(ctx, func(tx *gorm.DB) error {
		var ord database.PaymentOrder
		if err := tx.Where("order_id = ?", orderID).First(&ord).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOrderNotFound
			}
			return err
		}

		if ord.PayStatus == PayStatusPaid || ord.PayStatus == PayStatusPartialRefunded || ord.PayStatus == PayStatusRefunded {
			updated = ord
			return nil
		}
		if ord.PayStatus != PayStatusUnpaid && ord.PayStatus != PayStatusExpired {
			return ErrInvalidTransition
		}

		isLate := ord.PayStatus == PayStatusExpired
		now := time.Now()
		if paidAt.IsZero() {
			paidAt = now
		}
		updates := map[string]any{
			"pay_status":     PayStatusPaid,
			"verify_source":  verifySource,
			"paid_at":        &paidAt,
			"late_payment":   isLate,
			"stock_reserved": false,
			"updated_at":     now,
		}
		if strings.TrimSpace(providerOrderID) != "" {
			updates["provider_order_id"] = strings.TrimSpace(providerOrderID)
		}

		res := tx.Model(&database.PaymentOrder{}).
			Where("order_id = ? AND pay_status IN ?", orderID, []string{PayStatusUnpaid, PayStatusExpired}).
			Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			if err := tx.Where("order_id = ?", orderID).First(&updated).Error; err != nil {
				return err
			}
			return nil
		}

		transitioned = true
		latePayment = isLate

		// Commit reserved stock or increment sold counter.
		if ord.StockReserved {
			if err := tx.Model(&database.PaymentProduct{}).
				Where("id = ?", ord.ProductID).
				Updates(map[string]any{
					"reserved":   gorm.Expr("CASE WHEN reserved > 0 THEN reserved - 1 ELSE 0 END"),
					"sold":       gorm.Expr("sold + 1"),
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Model(&database.PaymentProduct{}).
				Where("id = ?", ord.ProductID).
				Updates(map[string]any{
					"sold":       gorm.Expr("sold + 1"),
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
		}

		evType := EventPaid
		evMsg := fmt.Sprintf("支付成功确认（来源：%s）", verifySource)
		if isLate {
			evType = EventLatePaid
			evMsg = fmt.Sprintf("订单超时后收到晚到款（来源：%s），已转入已支付等待发放", verifySource)
		}
		if err := appendEventTx(tx, orderID, evType, verifySource, evMsg, rawPayload); err != nil {
			return err
		}
		return tx.Where("order_id = ?", orderID).First(&updated).Error
	})
	if err != nil {
		return nil, false, false, err
	}
	return &updated, transitioned, latePayment, nil
}

// AcquireGrantLockCAS atomically claims an order for fulfillment (none/failed -> pending).
func (s *Store) AcquireGrantLockCAS(ctx context.Context, orderID string) (*database.PaymentOrder, bool, error) {
	var ord database.PaymentOrder
	var acquired bool
	err := s.runTx(ctx, func(tx *gorm.DB) error {
		now := time.Now()
		res := tx.Model(&database.PaymentOrder{}).
			Where("order_id = ? AND pay_status = ? AND grant_status IN ?", orderID, PayStatusPaid, []string{GrantStatusNone, GrantStatusFailed}).
			Updates(map[string]any{
				"grant_status":   GrantStatusPending,
				"grant_attempts": gorm.Expr("grant_attempts + 1"),
				"updated_at":     now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		acquired = true
		if err := appendEventTx(tx, orderID, EventGrantStarted, "system", "开始执行权益发放", ""); err != nil {
			return err
		}
		return tx.Where("order_id = ?", orderID).First(&ord).Error
	})
	if err != nil {
		return nil, false, err
	}
	if !acquired {
		return nil, false, nil
	}
	return &ord, true, nil
}

// CompleteGrantCAS marks fulfillment done and immediately destroys provisioning_payload_enc.
func (s *Store) CompleteGrantCAS(ctx context.Context, orderID, embyUserID, grantResultJSON string, grantedAt time.Time) error {
	return s.runTx(ctx, func(tx *gorm.DB) error {
		now := time.Now()
		if grantedAt.IsZero() {
			grantedAt = now
		}
		updates := map[string]any{
			"grant_status":             GrantStatusDone,
			"grant_result_json":        grantResultJSON,
			"granted_at":               &grantedAt,
			"last_error":               "",
			"provisioning_payload_enc": "",
			"updated_at":               now,
		}
		if strings.TrimSpace(embyUserID) != "" {
			updates["emby_user_id"] = strings.TrimSpace(embyUserID)
		}
		if err := tx.Model(&database.PaymentOrder{}).
			Where("order_id = ? AND grant_status = ?", orderID, GrantStatusPending).
			Updates(updates).Error; err != nil {
			return err
		}
		return appendEventTx(tx, orderID, EventGrantSucceeded, "system", "权益发放完成", grantResultJSON)
	})
}

func (s *Store) FailGrantCAS(ctx context.Context, orderID, errMsg string) error {
	return s.runTx(ctx, func(tx *gorm.DB) error {
		now := time.Now()
		if err := tx.Model(&database.PaymentOrder{}).
			Where("order_id = ? AND grant_status = ?", orderID, GrantStatusPending).
			Updates(map[string]any{
				"grant_status": GrantStatusFailed,
				"last_error":   errMsg,
				"updated_at":   now,
			}).Error; err != nil {
			return err
		}
		return appendEventTx(tx, orderID, EventGrantFailed, "system", "权益发放失败: "+errMsg, "")
	})
}

// --- Queries & Pre-checks ---

func (s *Store) GetOrder(ctx context.Context, orderID string) (*database.PaymentOrder, error) {
	var ord database.PaymentOrder
	err := s.db.WithContext(ctx).Where("order_id = ?", strings.TrimSpace(orderID)).First(&ord).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrOrderNotFound
	}
	return &ord, err
}

func (s *Store) GetOrderByTokenHash(ctx context.Context, orderID, tokenHash string) (*database.PaymentOrder, error) {
	var ord database.PaymentOrder
	err := s.db.WithContext(ctx).
		Where("order_id = ? AND query_token_hash = ?", strings.TrimSpace(orderID), strings.TrimSpace(tokenHash)).
		First(&ord).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrOrderNotFound
	}
	return &ord, err
}

func (s *Store) CountActivePendingByIP(ctx context.Context, clientIP string, now time.Time) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Where("client_ip = ? AND pay_status = ? AND expires_at > ?", clientIP, PayStatusUnpaid, now).
		Count(&n).Error
	return n, err
}

func (s *Store) CountActivePendingByUser(ctx context.Context, embyUserID string, now time.Time) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Where("emby_user_id = ? AND pay_status = ? AND expires_at > ?", embyUserID, PayStatusUnpaid, now).
		Count(&n).Error
	return n, err
}

func (s *Store) HasActivePendingNewUsername(ctx context.Context, username string, now time.Time) (bool, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Where("product_type = ? AND LOWER(emby_user_name) = LOWER(?) AND pay_status = ? AND expires_at > ?",
			ProductTypePlanNew, strings.TrimSpace(username), PayStatusUnpaid, now).
		Count(&n).Error
	return n > 0, err
}

func (s *Store) CountPaidByUserProduct(ctx context.Context, embyUserID, productID string) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Where("emby_user_id = ? AND product_id = ? AND pay_status IN ?",
			embyUserID, productID, []string{PayStatusPaid, PayStatusPartialRefunded}).
		Count(&n).Error
	return n, err
}

func (s *Store) ListExpiredUnpaid(ctx context.Context, now time.Time, limit int) ([]database.PaymentOrder, error) {
	if limit <= 0 {
		limit = 50
	}
	var out []database.PaymentOrder
	err := s.db.WithContext(ctx).
		Where("pay_status = ? AND expires_at <= ?", PayStatusUnpaid, now).
		Order("expires_at ASC").Limit(limit).Find(&out).Error
	return out, err
}

func (s *Store) ListStaleUnpaid(ctx context.Context, createdBefore, now time.Time, limit int) ([]database.PaymentOrder, error) {
	if limit <= 0 {
		limit = 50
	}
	var out []database.PaymentOrder
	err := s.db.WithContext(ctx).
		Where("pay_status = ? AND created_at <= ? AND expires_at > ?", PayStatusUnpaid, createdBefore, now).
		Order("created_at ASC").Limit(limit).Find(&out).Error
	return out, err
}

func (s *Store) ListRetryableFailedGrants(ctx context.Context, maxAttempts, limit int) ([]database.PaymentOrder, error) {
	if limit <= 0 {
		limit = 30
	}
	var out []database.PaymentOrder
	err := s.db.WithContext(ctx).
		Where("pay_status = ? AND grant_status = ? AND grant_attempts < ?", PayStatusPaid, GrantStatusFailed, maxAttempts).
		Order("updated_at ASC").Limit(limit).Find(&out).Error
	return out, err
}

// --- Events ---

func appendEventTx(tx *gorm.DB, orderID, eventType, actor, message, payloadJSON string) error {
	return tx.Create(&database.PaymentEvent{
		OrderID:     orderID,
		EventType:   eventType,
		Actor:       actor,
		Message:     message,
		PayloadJSON: payloadJSON,
	}).Error
}

func (s *Store) RecordEvent(ctx context.Context, orderID, eventType, actor, message, payloadJSON string) error {
	return appendEventTx(s.db.WithContext(ctx), orderID, eventType, actor, message, payloadJSON)
}

func (s *Store) ListEvents(ctx context.Context, orderID string) ([]database.PaymentEvent, error) {
	var out []database.PaymentEvent
	err := s.db.WithContext(ctx).Where("order_id = ?", orderID).Order("id ASC").Find(&out).Error
	return out, err
}

// --- Refunds ---

func (s *Store) ListRefunds(ctx context.Context, orderID string) ([]database.PaymentRefund, error) {
	var out []database.PaymentRefund
	err := s.db.WithContext(ctx).Where("order_id = ?", orderID).Order("created_at ASC").Find(&out).Error
	return out, err
}

func (s *Store) CreateRefundPending(ctx context.Context, refund *database.PaymentRefund) error {
	return s.runTx(ctx, func(tx *gorm.DB) error {
		var ord database.PaymentOrder
		if err := tx.Where("order_id = ?", refund.OrderID).First(&ord).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOrderNotFound
			}
			return err
		}
		if ord.PayStatus != PayStatusPaid && ord.PayStatus != PayStatusPartialRefunded {
			return ErrInvalidTransition
		}
		if refund.AmountCents <= 0 || ord.RefundedCents+refund.AmountCents > ord.AmountCents {
			return ErrRefundExceedsPaid
		}
		if err := tx.Create(refund).Error; err != nil {
			return err
		}
		return appendEventTx(tx, refund.OrderID, EventRefundCreated, refund.Operator,
			fmt.Sprintf("发起退款 ¥%s（原因：%s）", CentsToYuan(refund.AmountCents), refund.Reason), "")
	})
}

func (s *Store) CompleteRefundCAS(ctx context.Context, refundID, orderID string, amountCents int64, providerRaw string, revokeDone bool, revokeResultJSON, operator string) (*database.PaymentOrder, error) {
	var updated database.PaymentOrder
	err := s.runTx(ctx, func(tx *gorm.DB) error {
		now := time.Now()
		var ord database.PaymentOrder
		if err := tx.Where("order_id = ?", orderID).First(&ord).Error; err != nil {
			return err
		}
		newRefunded := ord.RefundedCents + amountCents
		newPayStatus := PayStatusPartialRefunded
		if newRefunded >= ord.AmountCents {
			newRefunded = ord.AmountCents
			newPayStatus = PayStatusRefunded
		}
		if err := tx.Model(&database.PaymentRefund{}).Where("id = ?", refundID).Updates(map[string]any{
			"status":             RefundStatusSuccess,
			"provider_raw":       providerRaw,
			"revoke_result_json": revokeResultJSON,
			"updated_at":         now,
		}).Error; err != nil {
			return err
		}
		orderUpdates := map[string]any{
			"refunded_cents": newRefunded,
			"pay_status":     newPayStatus,
			"updated_at":     now,
		}
		if revokeDone {
			orderUpdates["grant_status"] = GrantStatusRevoked
		}
		if err := tx.Model(&database.PaymentOrder{}).Where("order_id = ?", orderID).Updates(orderUpdates).Error; err != nil {
			return err
		}
		if err := appendEventTx(tx, orderID, EventRefundSucceeded, operator,
			fmt.Sprintf("退款成功 ¥%s（累计已退 ¥%s）", CentsToYuan(amountCents), CentsToYuan(newRefunded)), providerRaw); err != nil {
			return err
		}
		if revokeDone {
			if err := appendEventTx(tx, orderID, EventEntitlementRevoked, operator, "已同步回收订单对应权益", revokeResultJSON); err != nil {
				return err
			}
		}
		return tx.Where("order_id = ?", orderID).First(&updated).Error
	})
	return &updated, err
}

func (s *Store) FailRefund(ctx context.Context, refundID, orderID, operator, errMsg, providerRaw string) error {
	return s.runTx(ctx, func(tx *gorm.DB) error {
		if err := tx.Model(&database.PaymentRefund{}).Where("id = ?", refundID).Updates(map[string]any{
			"status":       RefundStatusFailed,
			"provider_raw": providerRaw,
			"updated_at":   time.Now(),
		}).Error; err != nil {
			return err
		}
		return appendEventTx(tx, orderID, EventRefundFailed, operator, "退款失败: "+errMsg, providerRaw)
	})
}

// --- Admin Listing & Stats ---

type OrderListFilter struct {
	ProductType string
	PayStatus   string
	GrantStatus string
	Query       string
	From        *time.Time
	To          *time.Time
	Page        int
	PageSize    int
}

type OrderListResult struct {
	Items    []database.PaymentOrder `json:"items"`
	Total    int64                   `json:"total"`
	Page     int                     `json:"page"`
	PageSize int                     `json:"page_size"`
}

func (s *Store) ListOrders(ctx context.Context, f OrderListFilter) (*OrderListResult, error) {
	page := f.Page
	if page <= 0 {
		page = 1
	}
	pageSize := f.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}

	q := s.db.WithContext(ctx).Model(&database.PaymentOrder{})
	if t := strings.TrimSpace(f.ProductType); t != "" && t != "all" {
		q = q.Where("product_type = ?", t)
	}
	if ps := strings.TrimSpace(f.PayStatus); ps != "" && ps != "all" {
		q = q.Where("pay_status = ?", ps)
	}
	if gs := strings.TrimSpace(f.GrantStatus); gs != "" && gs != "all" {
		q = q.Where("grant_status = ?", gs)
	}
	if kw := strings.TrimSpace(f.Query); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("order_id LIKE ? OR provider_order_id LIKE ? OR emby_user_name LIKE ? OR emby_user_id LIKE ? OR product_name LIKE ?",
			like, like, like, like, like)
	}
	if f.From != nil {
		q = q.Where("created_at >= ?", *f.From)
	}
	if f.To != nil {
		q = q.Where("created_at <= ?", *f.To)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var items []database.PaymentOrder
	if err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, err
	}
	return &OrderListResult{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

type PaymentStats struct {
	Days              int                `json:"days"`
	TotalOrders       int64              `json:"total_orders"`
	PaidOrders        int64              `json:"paid_orders"`
	UnpaidOrders      int64              `json:"unpaid_orders"`
	FailedGrantOrders int64              `json:"failed_grant_orders"`
	GMVCents          int64              `json:"gmv_cents"`
	RefundedCents     int64              `json:"refunded_cents"`
	NetCents          int64              `json:"net_cents"`
	ConversionRate    float64            `json:"conversion_rate"`
	ByProduct         []ProductSalesStat `json:"by_product"`
	ByType            []ProductTypeStat  `json:"by_type"`
}

type ProductSalesStat struct {
	ProductID   string `json:"product_id"`
	ProductName string `json:"product_name"`
	ProductType string `json:"product_type"`
	PaidCount   int64  `json:"paid_count"`
	GMVCents    int64  `json:"gmv_cents"`
}

type ProductTypeStat struct {
	ProductType string `json:"product_type"`
	PaidCount   int64  `json:"paid_count"`
	GMVCents    int64  `json:"gmv_cents"`
}

func (s *Store) Stats(ctx context.Context, days int) (*PaymentStats, error) {
	if days <= 0 {
		days = 7
	}
	if days > 365 {
		days = 365
	}
	since := time.Now().AddDate(0, 0, -days)
	st := &PaymentStats{
		Days:      days,
		ByProduct: make([]ProductSalesStat, 0),
		ByType:    make([]ProductTypeStat, 0),
	}

	paidStatuses := []string{PayStatusPaid, PayStatusPartialRefunded, PayStatusRefunded}

	if err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Where("created_at >= ?", since).Count(&st.TotalOrders).Error; err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Where("created_at >= ? AND pay_status = ?", since, PayStatusUnpaid).Count(&st.UnpaidOrders).Error; err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Where("pay_status = ? AND grant_status = ?", PayStatusPaid, GrantStatusFailed).Count(&st.FailedGrantOrders).Error; err != nil {
		return nil, err
	}

	var agg struct {
		PaidCount     int64
		GMVCents      int64
		RefundedCents int64
	}
	if err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Select("COUNT(*) AS paid_count, COALESCE(SUM(amount_cents), 0) AS gmv_cents, COALESCE(SUM(refunded_cents), 0) AS refunded_cents").
		Where("created_at >= ? AND pay_status IN ?", since, paidStatuses).
		Scan(&agg).Error; err != nil {
		return nil, err
	}
	st.PaidOrders = agg.PaidCount
	st.GMVCents = agg.GMVCents
	st.RefundedCents = agg.RefundedCents
	st.NetCents = agg.GMVCents - agg.RefundedCents
	if st.TotalOrders > 0 {
		st.ConversionRate = float64(st.PaidOrders) / float64(st.TotalOrders)
	}

	if err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Select("product_id, product_name, product_type, COUNT(*) AS paid_count, COALESCE(SUM(amount_cents), 0) AS gmv_cents").
		Where("created_at >= ? AND pay_status IN ?", since, paidStatuses).
		Group("product_id, product_name, product_type").
		Order("gmv_cents DESC").
		Scan(&st.ByProduct).Error; err != nil {
		return nil, err
	}
	if st.ByProduct == nil {
		st.ByProduct = make([]ProductSalesStat, 0)
	}
	if err := s.db.WithContext(ctx).Model(&database.PaymentOrder{}).
		Select("product_type, COUNT(*) AS paid_count, COALESCE(SUM(amount_cents), 0) AS gmv_cents").
		Where("created_at >= ? AND pay_status IN ?", since, paidStatuses).
		Group("product_type").
		Order("gmv_cents DESC").
		Scan(&st.ByType).Error; err != nil {
		return nil, err
	}
	if st.ByType == nil {
		st.ByType = make([]ProductTypeStat, 0)
	}
	return st, nil
}

func MarshalJSONString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
