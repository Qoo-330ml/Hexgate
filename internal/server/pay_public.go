package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/economy"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
	"github.com/Qoo-330ml/Hexgate/internal/payment"
)

var (
	paymentServiceMu   sync.RWMutex
	paymentService     *payment.Service
	paymentReconciler  *payment.Reconciler
	paymentAlertMu     sync.Mutex
	paymentAlertLastAt = map[string]time.Time{}
)

func shouldEmitPaymentNotification(key string, now time.Time) bool {
	paymentAlertMu.Lock()
	defer paymentAlertMu.Unlock()
	if prev, ok := paymentAlertLastAt[key]; ok && now.Sub(prev) < 5*time.Minute {
		return false
	}
	paymentAlertLastAt[key] = now
	if len(paymentAlertLastAt) > 256 {
		for k, ts := range paymentAlertLastAt {
			if now.Sub(ts) >= 30*time.Minute {
				delete(paymentAlertLastAt, k)
			}
		}
	}
	return true
}

func resolvePaymentRuntimeConfig(cfg *gcfg.Config) payment.RuntimeConfig {
	if cfg == nil {
		return payment.RuntimeConfig{}
	}
	notifyBase := strings.TrimRight(strings.TrimSpace(cfg.Payment.XorPay.NotifyBaseURL), "/")
	if notifyBase == "" {
		notifyBase = normalizePublicBaseURL(cfg.System.PublicHost)
	}
	if notifyBase == "" {
		notifyBase = normalizePublicBaseURL(cfg.System.Host)
	}
	var reserved []string
	if adminUser := strings.TrimSpace(cfg.Admin.User); adminUser != "" {
		reserved = append(reserved, adminUser)
	}
	return payment.RuntimeConfig{
		Payment:           cfg.Payment,
		NotifyBaseURL:     notifyBase,
		EmbyPublicURL:     strings.TrimRight(strings.TrimSpace(cfg.Emby.URL), "/"),
		ReservedUsernames: reserved,
	}
}

func resolveProvisioningMasterSecret() []byte {
	if envKey := strings.TrimSpace(os.Getenv("HEXGATE_ENCRYPT_KEY")); envKey != "" {
		return []byte(envKey)
	}
	return jwtSecret
}

func initPaymentSubsystem() {
	if store == nil || store.DB == nil {
		return
	}
	cfg, _ := gcfg.Load(configPath)
	key, err := payment.DeriveProvisioningKey(resolveProvisioningMasterSecret())
	if err != nil {
		if logger != nil {
			logger.Warnf("初始化支付加密密钥失败: %v", err)
		}
		return
	}

	payStore := payment.NewStore(store.DB)
	embyFn := func() payment.EmbyClient {
		c, err := gcfg.Load(configPath)
		if err != nil || !embyConfigured(c) {
			return nil
		}
		return emby.NewClient(c.Emby.URL, c.Emby.APIKey)
	}
	alertFn := func(action, title, detail string) {
		if store != nil {
			hexlog.New("error", "payment", action).
				Narrative("%s：%s", title, detail).
				Group("支付告警", hexlog.F("事件", title), hexlog.F("详情", detail)).
				Emit(store)
		}
		if shouldEmitPaymentNotification(action+"|"+title, time.Now()) {
			go sendNotificationForEvent("system", notification.Message{
				Title:   "[Hexgate 支付告警] " + title,
				Content: detail,
			})
		}
	}

	econAdapter := &paymentEconomyAdapter{}
	reservedNamesFn := func() []string {
		c, err := gcfg.Load(configPath)
		if err != nil || c == nil {
			return nil
		}
		if u := strings.TrimSpace(c.Admin.User); u != "" {
			return []string{u}
		}
		return nil
	}
	grantSvc := payment.NewGrantService(payment.GrantServiceDeps{
		Store:             payStore,
		AccountStore:      store.EmbyUserAccounts,
		GroupStore:        store.EmbyUserGroups,
		EmbyClientFn:      embyFn,
		ProvisionKey:      key,
		Economy:           econAdapter,
		ReservedNamesFn:   reservedNamesFn,
		OnUserProvisioned: savePortalPassHash,
		OnPoolReload:      notifyRedir302PoolReload,
		OnAlert:           alertFn,
	})
	svc := payment.NewService(resolvePaymentRuntimeConfig(cfg), payment.ServiceDeps{
		Store:          payStore,
		AccountStore:   store.EmbyUserAccounts,
		GroupStore:     store.EmbyUserGroups,
		Grant:          grantSvc,
		Economy:        econAdapter,
		EmbyClientFn:   embyFn,
		FallbackAuthFn: fallbackGraceBannedAuth,
		OnAuthSuccess:  savePortalPassHash,
		ProvisionKey:   key,
		OnAlert:        alertFn,
	})
	rec := payment.NewReconciler(svc)

	paymentServiceMu.Lock()
	if paymentReconciler != nil {
		paymentReconciler.Stop()
	}
	paymentService = svc
	paymentReconciler = rec
	paymentServiceMu.Unlock()

	rec.Start()
}

func reloadPaymentSubsystem() {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		return
	}
	paymentServiceMu.RLock()
	svc := paymentService
	paymentServiceMu.RUnlock()
	if svc != nil {
		svc.UpdateConfig(resolvePaymentRuntimeConfig(cfg))
	}
}

func stopPaymentSubsystem() {
	paymentServiceMu.Lock()
	rec := paymentReconciler
	paymentReconciler = nil
	paymentServiceMu.Unlock()
	if rec != nil {
		rec.Stop()
	}
}

func getPaymentService() *payment.Service {
	paymentServiceMu.RLock()
	svc := paymentService
	paymentServiceMu.RUnlock()
	return svc
}

func getPaymentReconciler() *payment.Reconciler {
	paymentServiceMu.RLock()
	rec := paymentReconciler
	paymentServiceMu.RUnlock()
	return rec
}

// --- Public view helpers (intentionally hide provider names / internal jargon) ---

type publicPaymentCategory struct {
	Type  string `json:"type"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type publicPaymentProductView struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	ProductType  string   `json:"product_type"`
	PriceCents   int64    `json:"price_cents"`
	PriceYuan    string   `json:"price_yuan"`
	Currency     string   `json:"currency"`
	DurationDays int      `json:"duration_days"`
	Badge        string   `json:"badge"`
	Features     []string `json:"features"`
	SortOrder    int      `json:"sort_order"`
	Stock        int      `json:"stock"`
	Remaining    int      `json:"remaining"` // -1 = unlimited
	SoldOut      bool     `json:"sold_out"`
	PerUserLimit int      `json:"per_user_limit"`
}

func toPublicProductView(p database.PaymentProduct) publicPaymentProductView {
	remaining := -1
	soldOut := false
	if p.Stock > 0 {
		remaining = p.Stock - p.Sold - p.Reserved
		if remaining < 0 {
			remaining = 0
		}
		soldOut = remaining == 0
	}
	return publicPaymentProductView{
		ID:           p.ID,
		Name:         p.Name,
		Description:  p.Description,
		ProductType:  p.ProductType,
		PriceCents:   p.PriceCents,
		PriceYuan:    payment.CentsToYuan(p.PriceCents),
		Currency:     firstNonEmpty(p.Currency, "CNY"),
		DurationDays: p.DurationDays,
		Badge:        p.Badge,
		Features:     parseJSONStringSlice(p.FeaturesJSON),
		SortOrder:    p.SortOrder,
		Stock:        p.Stock,
		Remaining:    remaining,
		SoldOut:      soldOut,
		PerUserLimit: p.PerUserLimit,
	}
}

func buildPublicCategories(items []publicPaymentProductView) []publicPaymentCategory {
	order := []struct {
		t     string
		label string
	}{
		{payment.ProductTypePlanRenew, "会员续费"},
		{payment.ProductTypePermanent, "永久买断"},
		{payment.ProductTypePlanNew, "新用户开号"},
		{payment.ProductTypeWhitelist, "白名单"},
	}
	counts := make(map[string]int, len(order))
	for _, it := range items {
		counts[it.ProductType]++
	}
	out := make([]publicPaymentCategory, 0, len(order))
	for _, o := range order {
		if counts[o.t] > 0 {
			out = append(out, publicPaymentCategory{Type: o.t, Label: o.label, Count: counts[o.t]})
		}
	}
	return out
}

func toPublicOrderView(ord *database.PaymentOrder, embyURL string) gin.H {
	var grantResult any
	if strings.TrimSpace(ord.GrantResultJSON) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(ord.GrantResultJSON), &parsed); err == nil {
			grantResult = parsed
		}
	}
	resp := gin.H{
		"order_id":              ord.OrderID,
		"product_id":            ord.ProductID,
		"product_name":          ord.ProductName,
		"product_type":          ord.ProductType,
		"emby_user_name":        ord.EmbyUserName,
		"original_amount_cents": ord.OriginalAmountCents,
		"points_used":           ord.PointsUsed,
		"points_discount_cents": ord.PointsDiscountCents,
		"cashback_granules":     ord.CashbackGranules,
		"amount_cents":          ord.AmountCents,
		"amount_yuan":           payment.CentsToYuan(ord.AmountCents),
		"currency":              firstNonEmpty(ord.Currency, "CNY"),
		"pay_status":            ord.PayStatus,
		"grant_status":          ord.GrantStatus,
		"status":                payment.DisplayStatus(ord.PayStatus, ord.GrantStatus),
		"qr":                    ord.QRCode,
		"alipays_deeplink":      ord.PayURL,
		"expires_at":            ord.ExpiresAt,
		"paid_at":               ord.PaidAt,
		"granted_at":            ord.GrantedAt,
		"created_at":            ord.CreatedAt,
		"grant_result":          grantResult,
		"emby_url":              embyURL,
	}
	if ord.PayStatus == payment.PayStatusPaid && ord.GrantStatus == payment.GrantStatusFailed {
		resp["error_message"] = "订单已支付，权益发放暂未完成，请联系管理员处理或稍后刷新。"
	}
	return resp
}

// --- Public HTTP Handlers ---

// GET /api/public/pay/products
func listPublicPayProductsHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	cfg := svc.Config()
	if !cfg.Payment.Enabled {
		c.JSON(http.StatusOK, gin.H{
			"pay_enabled":     false,
			"support_contact": cfg.Payment.SupportContact,
			"categories":      []publicPaymentCategory{},
			"data":            []publicPaymentProductView{},
		})
		return
	}

	rows, err := svc.Store().ListProducts(c.Request.Context(), true)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载商品列表失败"})
		return
	}
	views := make([]publicPaymentProductView, 0, len(rows))
	for _, p := range rows {
		views = append(views, toPublicProductView(p))
	}
	pointsDiscountEnabled := false
	var pointsPerYuan int64 = 10
	maxDiscountPct := 0
	cashbackRatePct := 0
	if esvc := getEconomyService(); esvc != nil {
		es := esvc.GetSettings(c.Request.Context())
		pointsDiscountEnabled = es.Enabled && es.MaxPointsDiscountPct > 0
		pointsPerYuan = es.PointsPerYuan
		maxDiscountPct = es.MaxPointsDiscountPct
		cashbackRatePct = es.CashbackRatePct
	}
	c.JSON(http.StatusOK, gin.H{
		"pay_enabled":             true,
		"support_contact":         cfg.Payment.SupportContact,
		"points_discount_enabled": pointsDiscountEnabled,
		"points_per_yuan":         pointsPerYuan,
		"max_points_discount_pct": maxDiscountPct,
		"cashback_rate_pct":       cashbackRatePct,
		"categories":              buildPublicCategories(views),
		"data":                    views,
	})
}

// POST /api/public/pay/preview-discount
func previewPublicPayDiscountHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	var req struct {
		ProductID string `json:"product_id"`
		Username  string `json:"username"`
		Password  string `json:"password"`
		UsePoints int64  `json:"use_points"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	in := payment.PreviewDiscountInput{
		ProductID: req.ProductID,
		Username:  req.Username,
		Password:  req.Password,
		ClientIP:  c.ClientIP(),
		UsePoints: req.UsePoints,
	}
	if claims, ok := parseUserBearerClaims(c); ok {
		in.AuthedUserID = claims.EmbyUserID
		in.AuthedUserName = claims.User
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()
	out, err := svc.PreviewPointsDiscount(ctx, in)
	if err != nil {
		status, msg := mapPaymentCreateError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// POST /api/public/pay/orders
func createPublicPayOrderHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	var req struct {
		ProductID string `json:"product_id"`
		Username  string `json:"username"`
		Password  string `json:"password"`
		Email     string `json:"email"`
		UsePoints int64  `json:"use_points"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()

	in := payment.CreateOrderInput{
		ProductID: req.ProductID,
		Username:  req.Username,
		Password:  req.Password,
		Email:     req.Email,
		ClientIP:  c.ClientIP(),
		UsePoints: req.UsePoints,
	}
	if claims, ok := parseUserBearerClaims(c); ok {
		in.AuthedUserID = claims.EmbyUserID
		in.AuthedUserName = claims.User
	}

	out, err := svc.CreateOrder(ctx, in)
	if err != nil {
		status, msg := mapPaymentCreateError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}

	view := toPublicOrderView(out.Order, svc.Config().EmbyPublicURL)
	view["query_token"] = out.QueryToken
	c.JSON(http.StatusOK, gin.H{"data": view})
}

func mapPaymentCreateError(err error) (int, string) {
	switch {
	case errors.Is(err, payment.ErrPaymentDisabled):
		return http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, payment.ErrRateLimited), errors.Is(err, payment.ErrPendingLimitExceeded):
		return http.StatusTooManyRequests, err.Error()
	case errors.Is(err, payment.ErrProductNotFound):
		return http.StatusNotFound, "套餐不存在或已下架"
	case errors.Is(err, payment.ErrOutOfStock),
		errors.Is(err, payment.ErrAlreadyPermanent),
		errors.Is(err, payment.ErrPerUserLimitReached),
		errors.Is(err, payment.ErrUsernameAlreadyExists),
		errors.Is(err, economy.ErrInsufficientPoints):
		return http.StatusConflict, err.Error()
	case errors.Is(err, payment.ErrUsernameInvalid),
		errors.Is(err, payment.ErrPasswordInvalid),
		errors.Is(err, payment.ErrAmountOutOfRange):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, payment.ErrEmbyAuthFailed):
		return http.StatusUnauthorized, err.Error()
	case errors.Is(err, payment.ErrProviderFeeInsufficient),
		errors.Is(err, payment.ErrProviderSignInvalid),
		errors.Is(err, payment.ErrProviderAppOff):
		return http.StatusBadGateway, "支付通道暂时不可用，请稍后重试或联系管理员"
	default:
		return http.StatusBadGateway, "创建订单失败，请稍后重试"
	}
}

// GET /api/public/pay/orders/:order_id?token=...
func getPublicPayOrderHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	orderID := strings.TrimSpace(c.Param("order_id"))
	token := strings.TrimSpace(c.Query("token"))
	if orderID == "" || len(token) < 16 {
		c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在或查询令牌无效"})
		return
	}

	ord, err := svc.Store().GetOrderByTokenHash(c.Request.Context(), orderID, payment.HashQueryToken(token))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在或查询令牌无效"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toPublicOrderView(ord, svc.Config().EmbyPublicURL)})
}

// POST /api/public/pay/orders/:order_id/refresh?token=...
func refreshPublicPayOrderHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	orderID := strings.TrimSpace(c.Param("order_id"))
	token := strings.TrimSpace(c.Query("token"))
	if orderID == "" || len(token) < 16 {
		c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在或查询令牌无效"})
		return
	}

	if _, err := svc.Store().GetOrderByTokenHash(c.Request.Context(), orderID, payment.HashQueryToken(token)); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在或查询令牌无效"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()
	ord, err := svc.RefreshOrder(ctx, orderID, "user", true)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "刷新订单状态失败，请稍后重试"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toPublicOrderView(ord, svc.Config().EmbyPublicURL)})
}

// POST /api/public/pay/callback/xorpay
func xorPayCallbackHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.String(http.StatusServiceUnavailable, "not ready")
		return
	}
	const maxNotifyBody = 64 * 1024
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxNotifyBody+1))
	if err != nil {
		c.String(http.StatusBadRequest, "read body failed")
		return
	}
	if len(raw) > maxNotifyBody {
		c.String(http.StatusRequestEntityTooLarge, "body too large")
		return
	}

	form, err := url.ParseQuery(string(raw))
	if err != nil {
		c.String(http.StatusBadRequest, "invalid form")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	if err := svc.HandleXorPayNotify(ctx, form); err != nil {
		switch {
		case errors.Is(err, payment.ErrNotifySignatureInvalid),
			errors.Is(err, payment.ErrNotifyAmountMismatch),
			errors.Is(err, payment.ErrOrderNotFound):
			c.String(http.StatusBadRequest, err.Error())
		default:
			c.String(http.StatusInternalServerError, fmt.Sprintf("error: %v", err))
		}
		return
	}
	c.String(http.StatusOK, "ok")
}
