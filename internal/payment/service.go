package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

var UsernamePattern = regexp.MustCompile(`^[a-zA-Z0-9._\-\p{Han}]{2,40}$`)

// Sentinel HTTP-mappable errors from Service.
var (
	ErrPaymentDisabled       = errors.New("在线支付暂未开启")
	ErrRateLimited           = errors.New("操作过于频繁，请稍后再试")
	ErrPendingLimitExceeded  = errors.New("待支付订单数量过多，请先完成或等待旧订单过期")
	ErrAmountOutOfRange      = errors.New("订单金额超出允许范围")
	ErrUsernameInvalid       = errors.New("用户名需为 2–40 位字母、数字、中文或 ._- 字符")
	ErrPasswordInvalid       = errors.New("密码长度需在 6–128 位之间")
	ErrUsernameAlreadyExists = errors.New("该用户名已被占用，请更换用户名")
	ErrEmbyAuthFailed        = errors.New("Emby 用户名或密码验证失败")
	ErrAlreadyPermanent      = errors.New("该账号已是永久有效，无需购买续费套餐")
	ErrPerUserLimitReached   = errors.New("已达到该商品的每人限购次数")
	ErrNotifyAmountMismatch  = errors.New("回调金额与订单金额不一致")
	ErrRefundDisabled        = errors.New("系统未开启退款功能")
)

// SlidingWindowLimiter is a lightweight in-memory per-key sliding-window rate limiter.
type SlidingWindowLimiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	limit  int
	window time.Duration
}

func NewSlidingWindowLimiter(limit int, window time.Duration) *SlidingWindowLimiter {
	return &SlidingWindowLimiter{
		hits:   make(map[string][]time.Time),
		limit:  limit,
		window: window,
	}
}

func (l *SlidingWindowLimiter) Allow(key string, now time.Time) bool {
	if l == nil || l.limit <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	arr := l.hits[key]
	kept := arr[:0]
	for _, ts := range arr {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= l.limit {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	// Periodic cleanup to avoid unbounded map growth.
	if len(l.hits) > 4096 {
		for k, v := range l.hits {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(l.hits, k)
			}
		}
	}
	return true
}

type RuntimeConfig struct {
	Payment       gcfg.PaymentConfig
	NotifyBaseURL string
	EmbyPublicURL string
}

type ServiceDeps struct {
	Store          *Store
	AccountStore   *database.EmbyUserAccountStore
	GroupStore     *database.EmbyUserGroupStore
	Grant          *GrantService
	Economy        EconomyHooks
	ProviderFn     func(cfg gcfg.PaymentConfig) Provider
	EmbyClientFn   func() EmbyClient
	FallbackAuthFn func(ctx context.Context, username, password string) (userID, userName string, ok bool)
	OnAuthSuccess  func(ctx context.Context, userID, userName, password string)
	ProvisionKey   []byte
	OnAlert        func(action, title, detail string)
	OnLog          func(level, action, msg string)
	// SyncFulfill runs Grant.Fulfill synchronously in notify/refresh (useful in unit tests).
	SyncFulfill bool
}

type Service struct {
	deps         ServiceDeps
	mu           sync.RWMutex
	cfg          RuntimeConfig
	orderLimiter *SlidingWindowLimiter
	authLimiter  *SlidingWindowLimiter
	refreshLimit *SlidingWindowLimiter
}

func NewService(cfg RuntimeConfig, deps ServiceDeps) *Service {
	if deps.AccountStore == nil {
		deps.AccountStore = database.NewEmbyUserAccountStore()
	}
	if deps.GroupStore == nil {
		deps.GroupStore = database.NewEmbyUserGroupStore()
	}
	if deps.Grant == nil {
		deps.Grant = NewGrantService(GrantServiceDeps{
			Store:        deps.Store,
			AccountStore: deps.AccountStore,
			GroupStore:   deps.GroupStore,
			EmbyClientFn: deps.EmbyClientFn,
			ProvisionKey: deps.ProvisionKey,
			Economy:      deps.Economy,
			OnAlert:      deps.OnAlert,
		})
	}
	if deps.ProviderFn == nil {
		deps.ProviderFn = func(pcfg gcfg.PaymentConfig) Provider {
			return NewXorPayProvider(XorPayConfig{
				AID:       pcfg.XorPay.AID,
				AppSecret: pcfg.XorPay.AppSecret,
				PayType:   pcfg.XorPay.EffectivePayType(),
				APIBase:   pcfg.XorPay.EffectiveAPIBase(),
			}, nil)
		}
	}
	s := &Service{
		deps:         deps,
		cfg:          cfg,
		orderLimiter: NewSlidingWindowLimiter(cfg.Payment.EffectiveRateLimitPerIP(), time.Minute),
		authLimiter:  NewSlidingWindowLimiter(10, 5*time.Minute),
		refreshLimit: NewSlidingWindowLimiter(1, 10*time.Second),
	}
	return s
}

func (s *Service) UpdateConfig(cfg RuntimeConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
	s.orderLimiter = NewSlidingWindowLimiter(cfg.Payment.EffectiveRateLimitPerIP(), time.Minute)
}

func (s *Service) Config() RuntimeConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Service) Store() *Store        { return s.deps.Store }
func (s *Service) Grant() *GrantService { return s.deps.Grant }

func (s *Service) Provider() Provider {
	cfg := s.Config()
	return s.deps.ProviderFn(cfg.Payment)
}

func (s *Service) NotifyCallbackURL() string {
	cfg := s.Config()
	base := strings.TrimRight(strings.TrimSpace(cfg.Payment.XorPay.NotifyBaseURL), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(cfg.NotifyBaseURL), "/")
	}
	if base == "" {
		return ""
	}
	return base + "/api/public/pay/callback/xorpay"
}

type CreateOrderInput struct {
	ProductID      string
	Username       string
	Password       string
	Email          string
	ClientIP       string
	UsePoints      int64
	AuthedUserID   string // optional: pre-verified /my user session ID (bypasses password re-entry)
	AuthedUserName string
}

type PreviewDiscountInput struct {
	ProductID      string
	Username       string
	Password       string
	ClientIP       string
	UsePoints      int64
	AuthedUserID   string
	AuthedUserName string
}

type PreviewDiscountOutput struct {
	EmbyUserID   string               `json:"emby_user_id"`
	EmbyUserName string               `json:"emby_user_name"`
	Quote        *PointsDiscountQuote `json:"quote"`
}

func (s *Service) authenticateReturningUser(ctx context.Context, client EmbyClient, username, password, clientIP string, now time.Time) (string, string, error) {
	if username == "" || password == "" {
		return "", "", ErrEmbyAuthFailed
	}
	if !s.authLimiter.Allow(clientIP, now) {
		return "", "", ErrRateLimited
	}
	authUser, err := client.AuthenticateByName(ctx, username, password)
	if err == nil && authUser != nil && strings.TrimSpace(authUser.ID) != "" {
		if s.deps.OnAuthSuccess != nil {
			s.deps.OnAuthSuccess(ctx, authUser.ID, authUser.Name, password)
		}
		return authUser.ID, authUser.Name, nil
	}
	if s.deps.FallbackAuthFn != nil {
		if uid, uname, ok := s.deps.FallbackAuthFn(ctx, username, password); ok && strings.TrimSpace(uid) != "" {
			return uid, uname, nil
		}
	}
	return "", "", ErrEmbyAuthFailed
}

// PreviewPointsDiscount verifies a returning user (via /my JWT or Emby credentials)
// and calculates available points discount and estimated cashback for a product.
func (s *Service) PreviewPointsDiscount(ctx context.Context, in PreviewDiscountInput) (*PreviewDiscountOutput, error) {
	cfg := s.Config()
	if !cfg.Payment.Enabled {
		return nil, ErrPaymentDisabled
	}
	prod, err := s.deps.Store.GetProduct(ctx, in.ProductID)
	if err != nil {
		return nil, err
	}
	if !prod.Enabled || prod.ProductType == ProductTypePlanNew {
		return nil, ErrProductNotFound
	}
	uid := strings.TrimSpace(in.AuthedUserID)
	uname := strings.TrimSpace(in.AuthedUserName)
	if uid == "" {
		embyClient := s.deps.EmbyClientFn()
		if embyClient == nil {
			return nil, errors.New("Emby 服务器尚未配置")
		}
		clientIP := strings.TrimSpace(in.ClientIP)
		if clientIP == "" {
			clientIP = "unknown"
		}
		uid, uname, err = s.authenticateReturningUser(ctx, embyClient, strings.TrimSpace(in.Username), strings.TrimSpace(in.Password), clientIP, time.Now())
		if err != nil {
			return nil, err
		}
	}
	var quote *PointsDiscountQuote
	if s.deps.Economy != nil {
		quote, err = s.deps.Economy.QuotePointsDiscount(ctx, uid, prod.PriceCents, in.UsePoints)
		if err != nil {
			return nil, err
		}
	} else {
		quote = &PointsDiscountQuote{
			Enabled:             false,
			OriginalAmountCents: prod.PriceCents,
			FinalAmountCents:    prod.PriceCents,
		}
	}
	return &PreviewDiscountOutput{
		EmbyUserID:   uid,
		EmbyUserName: uname,
		Quote:        quote,
	}, nil
}

type CreateOrderOutput struct {
	Order          *database.PaymentOrder
	QueryToken     string
	AlipayDeeplink string
}

// CreateOrder executes pre-checks, reserves limited stock, creates the order locally,
// calls the external payment provider, and returns the QR/token details.
func (s *Service) CreateOrder(ctx context.Context, in CreateOrderInput) (*CreateOrderOutput, error) {
	cfg := s.Config()
	if !cfg.Payment.Enabled {
		return nil, ErrPaymentDisabled
	}

	now := time.Now()
	clientIP := strings.TrimSpace(in.ClientIP)
	if clientIP == "" {
		clientIP = "unknown"
	}
	if !s.orderLimiter.Allow(clientIP, now) {
		return nil, ErrRateLimited
	}

	pendingLimit := cfg.Payment.EffectivePendingLimit()
	if ipPending, err := s.deps.Store.CountActivePendingByIP(ctx, clientIP, now); err == nil && int(ipPending) >= pendingLimit {
		return nil, ErrPendingLimitExceeded
	}

	prod, err := s.deps.Store.GetProduct(ctx, in.ProductID)
	if err != nil {
		return nil, err
	}
	if !prod.Enabled {
		return nil, ErrProductNotFound
	}
	minCents := cfg.Payment.EffectiveMinAmountCents()
	maxCents := cfg.Payment.EffectiveMaxAmountCents()
	if prod.PriceCents < minCents || prod.PriceCents > maxCents {
		return nil, fmt.Errorf("%w（允许 ¥%s ~ ¥%s）", ErrAmountOutOfRange, CentsToYuan(minCents), CentsToYuan(maxCents))
	}

	embyClient := s.deps.EmbyClientFn()
	if embyClient == nil {
		return nil, errors.New("Emby 服务器尚未配置")
	}

	username := strings.TrimSpace(in.Username)
	password := strings.TrimSpace(in.Password)
	email := strings.TrimSpace(in.Email)

	var targetUserID string
	var targetUserName string
	var encryptedPayload string

	switch prod.ProductType {
	case ProductTypePlanNew:
		if !UsernamePattern.MatchString(username) {
			return nil, ErrUsernameInvalid
		}
		if len(password) < 6 || len(password) > 128 {
			return nil, ErrPasswordInvalid
		}
		// Ensure no active pending new-account order for the same username.
		if hasPending, err := s.deps.Store.HasActivePendingNewUsername(ctx, username, now); err == nil && hasPending {
			return nil, ErrUsernameAlreadyExists
		}
		// Check Emby server for existing username.
		users, err := embyClient.Users(ctx)
		if err != nil {
			return nil, fmt.Errorf("检查 Emby 用户名可用性失败: %w", err)
		}
		for _, u := range users {
			if strings.EqualFold(strings.TrimSpace(u.Name), username) {
				return nil, ErrUsernameAlreadyExists
			}
		}
		enc, err := EncryptProvisioningPayload(s.deps.ProvisionKey, ProvisioningPayload{
			Username: username,
			Password: password,
			Email:    email,
		})
		if err != nil {
			return nil, fmt.Errorf("加密开号信息失败: %w", err)
		}
		encryptedPayload = enc
		targetUserName = username

	case ProductTypePlanRenew, ProductTypePermanent, ProductTypeWhitelist:
		if strings.TrimSpace(in.AuthedUserID) != "" {
			targetUserID = strings.TrimSpace(in.AuthedUserID)
			targetUserName = strings.TrimSpace(in.AuthedUserName)
			if targetUserName == "" {
				targetUserName = targetUserID
			}
		} else {
			uid, uname, authErr := s.authenticateReturningUser(ctx, embyClient, username, password, clientIP, now)
			if authErr != nil {
				return nil, authErr
			}
			targetUserID = uid
			targetUserName = uname
		}

		// Per-user active pending limit.
		if userPending, err := s.deps.Store.CountActivePendingByUser(ctx, targetUserID, now); err == nil && int(userPending) >= pendingLimit {
			return nil, ErrPendingLimitExceeded
		}
		// Prevent permanent users from accidentally buying a renewal package.
		if prod.ProductType == ProductTypePlanRenew {
			if acct, err := s.deps.AccountStore.GetByEmbyUserID(s.deps.Store.DB(), targetUserID); err == nil && acct.NeverExpires {
				return nil, ErrAlreadyPermanent
			}
		}
		// Per-user purchase limit.
		if prod.PerUserLimit > 0 {
			if bought, err := s.deps.Store.CountPaidByUserProduct(ctx, targetUserID, prod.ID); err == nil && int(bought) >= prod.PerUserLimit {
				return nil, ErrPerUserLimitReached
			}
		}

	default:
		return nil, fmt.Errorf("不支持的商品类型: %s", prod.ProductType)
	}

	rawToken, tokenHash, err := GenerateQueryToken()
	if err != nil {
		return nil, fmt.Errorf("生成查询令牌失败: %w", err)
	}

	var allowedLibIDs []string
	if strings.TrimSpace(prod.AllowedLibraryIDsJSON) != "" {
		_ = json.Unmarshal([]byte(prod.AllowedLibraryIDsJSON), &allowedLibIDs)
	}
	snap := EntitlementSnapshot{
		ProductType:       prod.ProductType,
		DurationDays:      prod.DurationDays,
		GroupID:           prod.GroupID,
		LibraryScope:      prod.LibraryScope,
		AllowedLibraryIDs: allowedLibIDs,
	}

	expireSeconds := cfg.Payment.XorPay.EffectiveExpireSeconds()
	orderID := GenerateOrderID(now)
	currency := strings.TrimSpace(prod.Currency)
	if currency == "" {
		currency = "CNY"
	}
	payType := cfg.Payment.XorPay.EffectivePayType()
	provider := s.Provider()

	finalAmountCents := prod.PriceCents
	var pointsUsed int64
	var pointsDiscountCents int64
	pointsHeld := false
	if in.UsePoints > 0 && targetUserID != "" && prod.ProductType != ProductTypePlanNew && s.deps.Economy != nil {
		quote, qErr := s.deps.Economy.QuotePointsDiscount(ctx, targetUserID, prod.PriceCents, in.UsePoints)
		if qErr != nil {
			return nil, qErr
		}
		if quote != nil && quote.AppliedPoints > 0 && quote.DiscountCents > 0 {
			if err := s.deps.Economy.HoldOrderPoints(ctx, orderID, targetUserID, targetUserName, quote.AppliedPoints); err != nil {
				return nil, err
			}
			pointsUsed = quote.AppliedPoints
			pointsDiscountCents = quote.DiscountCents
			finalAmountCents = quote.FinalAmountCents
			pointsHeld = true
		}
	}

	order := &database.PaymentOrder{
		OrderID:                 orderID,
		ProductID:               prod.ID,
		ProductName:             prod.Name,
		ProductType:             prod.ProductType,
		EntitlementSnapshotJSON: MarshalJSONString(snap),
		EmbyUserID:              targetUserID,
		EmbyUserName:            targetUserName,
		OriginalAmountCents:     prod.PriceCents,
		PointsUsed:              pointsUsed,
		PointsDiscountCents:     pointsDiscountCents,
		AmountCents:             finalAmountCents,
		PointsHeld:              pointsHeld,
		Currency:                currency,
		Provider:                provider.Name(),
		PayType:                 payType,
		PayStatus:               PayStatusUnpaid,
		GrantStatus:             GrantStatusNone,
		QueryTokenHash:          tokenHash,
		ProvisioningPayloadEnc:  encryptedPayload,
		ClientIP:                clientIP,
		ExpiresAt:               now.Add(time.Duration(expireSeconds) * time.Second),
	}

	if err := s.deps.Store.CreateOrderWithReserve(ctx, order, prod.Stock > 0); err != nil {
		if pointsHeld && s.deps.Economy != nil {
			_ = s.deps.Economy.UnholdOrderPoints(ctx, orderID, targetUserID, targetUserName, pointsUsed, "下单落库失败")
		}
		return nil, err
	}

	notifyURL := s.NotifyCallbackURL()
	if notifyURL == "" {
		_ = s.deps.Store.AbortUnpaidOrder(ctx, orderID, "system", "未配置回调公网地址 notify_base_url")
		s.releaseHeldPointsIfNeeded(ctx, orderID, "未配置回调地址")
		return nil, errors.New("管理员尚未配置支付回调公网地址")
	}

	payResp, err := provider.CreateOrder(ctx, CreatePayRequest{
		OrderID:       orderID,
		Name:          prod.Name,
		PayType:       payType,
		AmountCents:   order.AmountCents,
		NotifyURL:     notifyURL,
		OrderUID:      targetUserID,
		More:          prod.ProductType,
		ExpireSeconds: expireSeconds,
	})
	if err != nil {
		_ = s.deps.Store.AbortUnpaidOrder(ctx, orderID, "system", "调用支付通道失败: "+err.Error())
		s.releaseHeldPointsIfNeeded(ctx, orderID, "通道下单失败")
		if errors.Is(err, ErrProviderFeeInsufficient) && s.deps.OnAlert != nil {
			s.deps.OnAlert("payment.fee_error", "XorPay 平台手续费余额不足",
				fmt.Sprintf("订单 %s 创建失败：XorPay 返回 fee_error，请尽快充值 XorPay 余额", orderID))
		}
		return nil, err
	}

	if err := s.deps.Store.AttachProviderOrder(ctx, orderID, payResp.ProviderOrderID, payResp.PayURL, payResp.QRCode, payResp.Raw); err != nil {
		return nil, err
	}
	order.ProviderOrderID = payResp.ProviderOrderID
	order.PayURL = payResp.PayURL
	order.QRCode = payResp.QRCode

	return &CreateOrderOutput{
		Order:          order,
		QueryToken:     rawToken,
		AlipayDeeplink: payResp.PayURL,
	}, nil
}

// HandleXorPayNotify validates the callback signature and amount, performs CAS mark-paid,
// and dispatches entitlement fulfillment asynchronously so the webhook can reply 200 immediately.
func (s *Service) HandleXorPayNotify(ctx context.Context, form url.Values) error {
	provider := s.Provider()
	payload, err := provider.VerifyNotify(form)
	if err != nil {
		orderID := strings.TrimSpace(form.Get("order_id"))
		if orderID != "" {
			_ = s.deps.Store.RecordEvent(ctx, orderID, EventNotifyRejected, "xorpay", "回调签名验证失败", form.Encode())
		}
		return err
	}

	ord, err := s.deps.Store.GetOrder(ctx, payload.OrderID)
	if err != nil {
		return err
	}

	_ = s.deps.Store.RecordEvent(ctx, ord.OrderID, EventNotifyReceived, "xorpay",
		fmt.Sprintf("收到回调通知（aoid=%s, pay_price=%s）", payload.ProviderOrderID, payload.PayPriceRaw), payload.Raw)

	if payload.PayPriceCents != ord.AmountCents {
		msg := fmt.Sprintf("回调金额 ¥%s 与订单金额 ¥%s 不一致", CentsToYuan(payload.PayPriceCents), CentsToYuan(ord.AmountCents))
		_ = s.deps.Store.RecordEvent(ctx, ord.OrderID, EventNotifyRejected, "xorpay", msg, payload.Raw)
		if s.deps.OnAlert != nil {
			s.deps.OnAlert("payment.amount_mismatch", fmt.Sprintf("订单 %s 回调金额异常", ord.OrderID), msg)
		}
		return ErrNotifyAmountMismatch
	}

	updated, transitioned, latePayment, err := s.deps.Store.MarkPaidCAS(
		ctx, ord.OrderID, payload.ProviderOrderID, "notify", payload.PayTime, payload.Raw,
	)
	if err != nil {
		return err
	}
	if latePayment && s.deps.OnAlert != nil {
		s.deps.OnAlert("payment.late_payment", fmt.Sprintf("订单 %s 超时后晚到款", ord.OrderID),
			fmt.Sprintf("订单 %s (%s · ¥%s) 已过期后收到实付通知，已自动入账并触发发放",
				ord.OrderID, ord.ProductName, CentsToYuan(ord.AmountCents)))
	}
	if transitioned || (updated.PayStatus == PayStatusPaid && updated.GrantStatus == GrantStatusNone) {
		s.dispatchFulfill(ord.OrderID)
	}
	return nil
}

func (s *Service) dispatchFulfill(orderID string) {
	if s.deps.SyncFulfill {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.deps.Grant.Fulfill(ctx, orderID)
		return
	}
	go func(id string) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.deps.Grant.Fulfill(ctx, id)
	}(orderID)
}

// RefreshOrder queries the upstream payment provider and synchronizes local state.
// If isPublic is true, a per-order 1/10s rate limit is applied.
func (s *Service) RefreshOrder(ctx context.Context, orderID, actor string, isPublic bool) (*database.PaymentOrder, error) {
	ord, err := s.deps.Store.GetOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if ord.PayStatus != PayStatusUnpaid && ord.PayStatus != PayStatusExpired {
		return ord, nil
	}
	if isPublic && !s.refreshLimit.Allow(orderID, time.Now()) {
		return ord, nil
	}

	qResp, err := s.Provider().QueryOrder(ctx, ord.OrderID)
	if err != nil {
		return nil, err
	}
	_ = s.deps.Store.RecordEvent(ctx, ord.OrderID, EventQuerySynced, actor,
		fmt.Sprintf("主动查询状态：%s (raw=%s)", qResp.Status, qResp.RawStatus), qResp.Raw)

	switch qResp.Status {
	case RemoteStatusPaid:
		updated, transitioned, latePayment, err := s.deps.Store.MarkPaidCAS(
			ctx, ord.OrderID, qResp.ProviderOrderID, "query", time.Now(), qResp.Raw,
		)
		if err != nil {
			return nil, err
		}
		if latePayment && s.deps.OnAlert != nil {
			s.deps.OnAlert("payment.late_payment", fmt.Sprintf("订单 %s 补单发现晚到款", ord.OrderID),
				fmt.Sprintf("主动查询发现已过期订单 %s 已支付，已转入已支付并发放", ord.OrderID))
		}
		if transitioned || (updated.PayStatus == PayStatusPaid && updated.GrantStatus == GrantStatusNone) {
			s.dispatchFulfill(ord.OrderID)
		}
		return s.deps.Store.GetOrder(ctx, ord.OrderID)

	case RemoteStatusExpired:
		if ok, _ := s.deps.Store.ExpireOrderCAS(ctx, ord.OrderID, actor, "通道查询确认订单已过期"); ok {
			s.releaseHeldPointsIfNeeded(ctx, ord.OrderID, "订单支付超时过期")
		}
		return s.deps.Store.GetOrder(ctx, ord.OrderID)

	case RemoteStatusFeeError:
		if s.deps.OnAlert != nil {
			s.deps.OnAlert("payment.fee_error", "XorPay 平台手续费余额不足",
				fmt.Sprintf("查询订单 %s 返回 fee_error，请充值 XorPay 余额", ord.OrderID))
		}
		return ord, nil

	default:
		return ord, nil
	}
}

func (s *Service) RetryGrant(ctx context.Context, orderID, actor string) (*database.PaymentOrder, error) {
	ord, err := s.deps.Store.GetOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if ord.PayStatus != PayStatusPaid {
		return nil, ErrInvalidTransition
	}
	if ord.GrantStatus == GrantStatusDone {
		return ord, nil
	}
	_ = s.deps.Store.RecordEvent(ctx, ord.OrderID, "grant_retry_requested", actor, "管理员手动触发重试发放", "")
	if err := s.deps.Grant.Fulfill(ctx, ord.OrderID); err != nil {
		updated, _ := s.deps.Store.GetOrder(ctx, ord.OrderID)
		return updated, err
	}
	return s.deps.Store.GetOrder(ctx, ord.OrderID)
}

func (s *Service) CloseOrder(ctx context.Context, orderID, actor, reason string) (*database.PaymentOrder, error) {
	if strings.TrimSpace(reason) == "" {
		reason = "管理员手动关闭订单"
	}
	transitioned, err := s.deps.Store.CloseOrderCAS(ctx, orderID, actor, reason)
	if err != nil {
		return nil, err
	}
	if !transitioned {
		return nil, ErrInvalidTransition
	}
	s.releaseHeldPointsIfNeeded(ctx, orderID, reason)
	return s.deps.Store.GetOrder(ctx, orderID)
}

func (s *Service) releaseHeldPointsIfNeeded(ctx context.Context, orderID, reason string) {
	if s.deps.Economy == nil {
		return
	}
	ord, err := s.deps.Store.GetOrder(ctx, orderID)
	if err != nil || ord == nil || !ord.PointsHeld || ord.PointsUsed <= 0 {
		return
	}
	if err := s.deps.Economy.UnholdOrderPoints(ctx, ord.OrderID, ord.EmbyUserID, ord.EmbyUserName, ord.PointsUsed, reason); err == nil {
		_ = s.deps.Store.DB().WithContext(ctx).Model(&database.PaymentOrder{}).
			Where("order_id = ? AND points_held = ?", ord.OrderID, true).
			Update("points_held", false).Error
	}
}

type RefundOrderInput struct {
	OrderID           string
	AmountCents       int64 // <= 0 defaults to full remaining refundable amount
	Reason            string
	RevokeEntitlement bool
	Operator          string
}

type RefundOrderOutput struct {
	Order  *database.PaymentOrder  `json:"order"`
	Refund *database.PaymentRefund `json:"refund"`
	Revoke *RevokeResult           `json:"revoke,omitempty"`
}

func (s *Service) RefundOrder(ctx context.Context, in RefundOrderInput) (*RefundOrderOutput, error) {
	cfg := s.Config()
	if !cfg.Payment.RefundEnabled {
		return nil, ErrRefundDisabled
	}
	ord, err := s.deps.Store.GetOrder(ctx, in.OrderID)
	if err != nil {
		return nil, err
	}
	if ord.PayStatus != PayStatusPaid && ord.PayStatus != PayStatusPartialRefunded {
		return nil, ErrInvalidTransition
	}
	remaining := ord.AmountCents - ord.RefundedCents
	if remaining <= 0 {
		return nil, ErrRefundExceedsPaid
	}
	amt := in.AmountCents
	if amt <= 0 {
		amt = remaining
	}
	if amt > remaining {
		return nil, ErrRefundExceedsPaid
	}
	if strings.TrimSpace(ord.ProviderOrderID) == "" {
		return nil, errors.New("订单缺少渠道交易号 (aoid)，无法发起线上退款")
	}

	operator := strings.TrimSpace(in.Operator)
	if operator == "" {
		operator = "admin"
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "管理员后台退款"
	}

	refund := &database.PaymentRefund{
		ID:                GenerateRefundID(time.Now()),
		OrderID:           ord.OrderID,
		Provider:          ord.Provider,
		ProviderOrderID:   ord.ProviderOrderID,
		AmountCents:       amt,
		Status:            RefundStatusPending,
		RevokeEntitlement: in.RevokeEntitlement,
		Reason:            reason,
		Operator:          operator,
	}
	if err := s.deps.Store.CreateRefundPending(ctx, refund); err != nil {
		return nil, err
	}

	resp, err := s.Provider().Refund(ctx, ord.ProviderOrderID, amt)
	raw := ""
	if resp != nil {
		raw = resp.Raw
	}
	if err != nil {
		_ = s.deps.Store.FailRefund(ctx, refund.ID, ord.OrderID, operator, err.Error(), raw)
		return nil, err
	}

	var revokeRes *RevokeResult
	revokeDone := false
	revokeJSON := ""
	if in.RevokeEntitlement && ord.GrantStatus == GrantStatusDone {
		rRes, rErr := s.deps.Grant.Revoke(ctx, ord)
		if rErr != nil {
			revokeJSON = MarshalJSONString(map[string]string{"error": rErr.Error()})
		} else {
			revokeRes = rRes
			revokeDone = true
			revokeJSON = MarshalJSONString(rRes)
		}
	}

	updatedOrder, err := s.deps.Store.CompleteRefundCAS(ctx, refund.ID, ord.OrderID, amt, raw, revokeDone, revokeJSON, operator)
	if err != nil {
		return nil, err
	}
	refund.Status = RefundStatusSuccess
	refund.ProviderRaw = raw
	refund.RevokeResultJSON = revokeJSON

	if s.deps.Economy != nil {
		_ = s.deps.Economy.OnOrderRefunded(ctx, updatedOrder, refund, updatedOrder.PayStatus == PayStatusRefunded)
	}

	return &RefundOrderOutput{
		Order:  updatedOrder,
		Refund: refund,
		Revoke: revokeRes,
	}, nil
}

// GetOrderWithDetails loads order + audit events + refund records for admin inspection.
func (s *Service) GetOrderWithDetails(ctx context.Context, orderID string) (*database.PaymentOrder, []database.PaymentEvent, []database.PaymentRefund, error) {
	ord, err := s.deps.Store.GetOrder(ctx, orderID)
	if err != nil {
		return nil, nil, nil, err
	}
	events, err := s.deps.Store.ListEvents(ctx, orderID)
	if err != nil {
		return nil, nil, nil, err
	}
	refunds, err := s.deps.Store.ListRefunds(ctx, orderID)
	if err != nil {
		return nil, nil, nil, err
	}
	return ord, events, refunds, nil
}

func (s *Service) emitAlert(action, title, detail string) {
	if s != nil && s.deps.OnAlert != nil {
		s.deps.OnAlert(action, title, detail)
	}
}

// CheckOrderExists helper used when checking errors.
var _ = gorm.ErrRecordNotFound
