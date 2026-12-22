package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/payment"
)

func currentAdminName(c *gin.Context) string {
	if claims, ok := currentSession(c); ok && strings.TrimSpace(claims.User) != "" {
		return "admin:" + strings.TrimSpace(claims.User)
	}
	return "admin"
}

// --- Admin Products CRUD ---

type adminProductPayload struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	ProductType       string   `json:"product_type"`
	PriceCents        int64    `json:"price_cents"`
	Currency          string   `json:"currency"`
	DurationDays      int      `json:"duration_days"`
	GroupID           string   `json:"group_id"`
	LibraryScope      string   `json:"library_scope"`
	AllowedLibraryIDs []string `json:"allowed_library_ids"`
	Badge             string   `json:"badge"`
	Features          []string `json:"features"`
	Enabled           *bool    `json:"enabled"`
	SortOrder         int      `json:"sort_order"`
	Stock             int      `json:"stock"`
	PerUserLimit      int      `json:"per_user_limit"`
}

func validateAdminProductPayload(req *adminProductPayload, isCreate bool) error {
	if isCreate {
		req.ID = strings.TrimSpace(req.ID)
		if req.ID == "" || len(req.ID) > 64 {
			return errors.New("商品 ID 不能为空且不超过 64 字符")
		}
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return errors.New("商品名称不能为空")
	}
	req.ProductType = strings.TrimSpace(req.ProductType)
	if !payment.IsValidProductType(req.ProductType) {
		return errors.New("商品类型仅支持 plan_renew / permanent / plan_new / whitelist")
	}
	if req.PriceCents < 1 || req.PriceCents > 100000 {
		return errors.New("价格需在 1 分（¥0.01）至 100000 分（¥1000.00，支付宝单笔上限）之间")
	}
	if (req.ProductType == payment.ProductTypePlanRenew || req.ProductType == payment.ProductTypePlanNew) && req.DurationDays <= 0 {
		return errors.New("续费与开号套餐必须设置大于 0 的有效天数")
	}
	if req.Stock < 0 || req.PerUserLimit < 0 {
		return errors.New("库存与限购不能为负数")
	}
	scope := strings.ToLower(strings.TrimSpace(req.LibraryScope))
	if scope != "selected" {
		req.LibraryScope = "all"
	} else {
		req.LibraryScope = "selected"
	}
	if strings.TrimSpace(req.Currency) == "" {
		req.Currency = "CNY"
	}
	return nil
}

func listAdminPayProductsHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	items, err := svc.Store().ListProducts(c.Request.Context(), false)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载商品列表失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func createAdminPayProductHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	var req adminProductPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if err := validateAdminProductPayload(&req, true); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	libBytes, _ := json.Marshal(req.AllowedLibraryIDs)
	featBytes, _ := json.Marshal(req.Features)
	if req.AllowedLibraryIDs == nil {
		libBytes = []byte("[]")
	}
	if req.Features == nil {
		featBytes = []byte("[]")
	}
	prod := &database.PaymentProduct{
		ID:                    req.ID,
		Name:                  req.Name,
		Description:           strings.TrimSpace(req.Description),
		ProductType:           req.ProductType,
		PriceCents:            req.PriceCents,
		Currency:              req.Currency,
		DurationDays:          req.DurationDays,
		GroupID:               strings.TrimSpace(req.GroupID),
		LibraryScope:          req.LibraryScope,
		AllowedLibraryIDsJSON: string(libBytes),
		Badge:                 strings.TrimSpace(req.Badge),
		FeaturesJSON:          string(featBytes),
		Enabled:               enabled,
		SortOrder:             req.SortOrder,
		Stock:                 req.Stock,
		PerUserLimit:          req.PerUserLimit,
	}
	if err := svc.Store().CreateProduct(c.Request.Context(), prod); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "创建商品失败（商品 ID 可能已存在）: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": prod})
}

func updateAdminPayProductHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少商品 ID"})
		return
	}
	var req adminProductPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if err := validateAdminProductPayload(&req, false); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	libBytes, _ := json.Marshal(req.AllowedLibraryIDs)
	featBytes, _ := json.Marshal(req.Features)
	if req.AllowedLibraryIDs == nil {
		libBytes = []byte("[]")
	}
	if req.Features == nil {
		featBytes = []byte("[]")
	}
	fields := map[string]any{
		"name":                     req.Name,
		"description":              strings.TrimSpace(req.Description),
		"product_type":             req.ProductType,
		"price_cents":              req.PriceCents,
		"currency":                 req.Currency,
		"duration_days":            req.DurationDays,
		"group_id":                 strings.TrimSpace(req.GroupID),
		"library_scope":            req.LibraryScope,
		"allowed_library_ids_json": string(libBytes),
		"badge":                    strings.TrimSpace(req.Badge),
		"features_json":            string(featBytes),
		"sort_order":               req.SortOrder,
		"stock":                    req.Stock,
		"per_user_limit":           req.PerUserLimit,
	}
	if req.Enabled != nil {
		fields["enabled"] = *req.Enabled
	}
	updated, err := svc.Store().UpdateProduct(c.Request.Context(), id, fields)
	if err != nil {
		if errors.Is(err, payment.ErrProductNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "商品不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新商品失败: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": updated})
}

func deleteAdminPayProductHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if err := svc.Store().SoftDeleteProduct(c.Request.Context(), id); err != nil {
		if errors.Is(err, payment.ErrProductNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "商品不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "删除商品失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "商品已下架并软删除"})
}

func seedAdminPayProductsHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	inserted, err := svc.Store().SeedDefaultProducts(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "初始化示例商品失败: " + err.Error()})
		return
	}
	items, _ := svc.Store().ListProducts(c.Request.Context(), false)
	c.JSON(http.StatusOK, gin.H{"inserted": inserted, "data": items})
}

// --- Admin Orders, Resync, Retry Grant, Close, Refund ---

func parseOptionalTime(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return &t
		}
	}
	return nil
}

func listAdminPayOrdersHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	page, _ := strconv.Atoi(c.Query("page"))
	pageSize, _ := strconv.Atoi(c.Query("page_size"))
	res, err := svc.Store().ListOrders(c.Request.Context(), payment.OrderListFilter{
		ProductType: c.Query("product_type"),
		PayStatus:   c.Query("pay_status"),
		GrantStatus: c.Query("grant_status"),
		Query:       c.Query("q"),
		From:        parseOptionalTime(c.Query("from")),
		To:          parseOptionalTime(c.Query("to")),
		Page:        page,
		PageSize:    pageSize,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询订单失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": res})
}

func getAdminPayOrderDetailHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	orderID := strings.TrimSpace(c.Param("order_id"))
	ord, events, refunds, err := svc.GetOrderWithDetails(c.Request.Context(), orderID)
	if err != nil {
		if errors.Is(err, payment.ErrOrderNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载订单详情失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"order":          ord,
			"display_status": payment.DisplayStatus(ord.PayStatus, ord.GrantStatus),
			"events":         events,
			"refunds":        refunds,
		},
	})
}

func resyncAdminPayOrderHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	orderID := strings.TrimSpace(c.Param("order_id"))
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	ord, err := svc.RefreshOrder(ctx, orderID, currentAdminName(c), false)
	if err != nil {
		if errors.Is(err, payment.ErrOrderNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "查询通道状态失败: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": ord})
}

func retryGrantAdminPayOrderHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	orderID := strings.TrimSpace(c.Param("order_id"))
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	ord, err := svc.RetryGrant(ctx, orderID, currentAdminName(c))
	if err != nil {
		if errors.Is(err, payment.ErrOrderNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在"})
			return
		}
		if errors.Is(err, payment.ErrInvalidTransition) {
			c.JSON(http.StatusConflict, gin.H{"error": "只有已支付订单可以重试发放"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "重试发放失败: " + err.Error(), "data": ord})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": ord, "message": "权益发放已完成"})
}

func closeAdminPayOrderHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	orderID := strings.TrimSpace(c.Param("order_id"))
	var req struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&req)
	ord, err := svc.CloseOrder(c.Request.Context(), orderID, currentAdminName(c), req.Reason)
	if err != nil {
		if errors.Is(err, payment.ErrOrderNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "订单不存在"})
			return
		}
		if errors.Is(err, payment.ErrInvalidTransition) {
			c.JSON(http.StatusConflict, gin.H{"error": "仅待支付订单可以手动关闭"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": ord, "message": "订单已关闭并释放预占库存"})
}

func refundAdminPayOrderHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	orderID := strings.TrimSpace(c.Param("order_id"))
	var req struct {
		AmountCents       int64  `json:"amount_cents"`
		Reason            string `json:"reason"`
		RevokeEntitlement *bool  `json:"revoke_entitlement"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	revoke := true
	if req.RevokeEntitlement != nil {
		revoke = *req.RevokeEntitlement
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	out, err := svc.RefundOrder(ctx, payment.RefundOrderInput{
		OrderID:           orderID,
		AmountCents:       req.AmountCents,
		Reason:            req.Reason,
		RevokeEntitlement: revoke,
		Operator:          currentAdminName(c),
	})
	if err != nil {
		switch {
		case errors.Is(err, payment.ErrRefundDisabled):
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		case errors.Is(err, payment.ErrOrderNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		case errors.Is(err, payment.ErrInvalidTransition), errors.Is(err, payment.ErrRefundExceedsPaid):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		default:
			c.JSON(http.StatusBadGateway, gin.H{"error": "退款失败: " + err.Error()})
		}
		return
	}
	if store != nil {
		hexlog.New("info", "payment", "payment.refunded").
			Narrative("订单 %s 退款成功 ¥%s（回收权益：%v）", orderID, payment.CentsToYuan(out.Refund.AmountCents), revoke).
			Group("退款", hexlog.F("订单号", orderID), hexlog.F("金额", "¥"+payment.CentsToYuan(out.Refund.AmountCents))).
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "message": "退款成功"})
}

// --- Admin Stats ---

func getAdminPayStatsHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	days, _ := strconv.Atoi(c.Query("days"))
	st, err := svc.Store().Stats(c.Request.Context(), days)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载支付统计失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": st})
}

// --- Admin Dedicated Payment Settings (AppSecret masked on GET, preserved when empty on PUT) ---

type adminPaySettingsView struct {
	Enabled              bool   `json:"enabled"`
	Provider             string `json:"provider"`
	SupportContact       string `json:"support_contact"`
	AID                  string `json:"aid"`
	AppSecretSet         bool   `json:"app_secret_set"`
	PayType              string `json:"pay_type"`
	APIBase              string `json:"api_base"`
	NotifyBaseURL        string `json:"notify_base_url"`
	EffectiveNotifyURL   string `json:"effective_notify_url"`
	DefaultExpireSeconds int    `json:"default_expire_seconds"`
	QueryIntervalSeconds int    `json:"query_interval_seconds"`
	OrderPendingLimit    int    `json:"order_pending_limit"`
	RateLimitPerIPPerMin int    `json:"rate_limit_per_ip_per_min"`
	MinAmountCents       int64  `json:"min_amount_cents"`
	MaxAmountCents       int64  `json:"max_amount_cents"`
	RefundEnabled        bool   `json:"refund_enabled"`
}

func buildAdminPaySettingsView(cfg *gcfg.Config) adminPaySettingsView {
	p := cfg.Payment
	rt := resolvePaymentRuntimeConfig(cfg)
	effNotify := ""
	if rt.NotifyBaseURL != "" {
		effNotify = rt.NotifyBaseURL + "/api/public/pay/callback/xorpay"
	}
	return adminPaySettingsView{
		Enabled:              p.Enabled,
		Provider:             p.EffectiveProvider(),
		SupportContact:       p.SupportContact,
		AID:                  p.XorPay.AID,
		AppSecretSet:         strings.TrimSpace(p.XorPay.AppSecret) != "",
		PayType:              p.XorPay.EffectivePayType(),
		APIBase:              p.XorPay.EffectiveAPIBase(),
		NotifyBaseURL:        p.XorPay.NotifyBaseURL,
		EffectiveNotifyURL:   effNotify,
		DefaultExpireSeconds: p.XorPay.EffectiveExpireSeconds(),
		QueryIntervalSeconds: p.XorPay.EffectiveQueryIntervalSeconds(),
		OrderPendingLimit:    p.EffectivePendingLimit(),
		RateLimitPerIPPerMin: p.EffectiveRateLimitPerIP(),
		MinAmountCents:       p.EffectiveMinAmountCents(),
		MaxAmountCents:       p.EffectiveMaxAmountCents(),
		RefundEnabled:        p.RefundEnabled,
	}
}

func getAdminPaySettingsHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": buildAdminPaySettingsView(cfg)})
}

func putAdminPaySettingsHandler(c *gin.Context) {
	var req struct {
		Enabled              bool   `json:"enabled"`
		Provider             string `json:"provider"`
		SupportContact       string `json:"support_contact"`
		AID                  string `json:"aid"`
		AppSecret            string `json:"app_secret"` // 留空则保留原密钥
		PayType              string `json:"pay_type"`
		APIBase              string `json:"api_base"`
		NotifyBaseURL        string `json:"notify_base_url"`
		DefaultExpireSeconds int    `json:"default_expire_seconds"`
		QueryIntervalSeconds int    `json:"query_interval_seconds"`
		OrderPendingLimit    int    `json:"order_pending_limit"`
		RateLimitPerIPPerMin int    `json:"rate_limit_per_ip_per_min"`
		MinAmountCents       int64  `json:"min_amount_cents"`
		MaxAmountCents       int64  `json:"max_amount_cents"`
		RefundEnabled        bool   `json:"refund_enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if nb := strings.TrimSpace(req.NotifyBaseURL); nb != "" {
		u, err := url.Parse(nb)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "notify_base_url 必须是完整的 http(s) 公网地址"})
			return
		}
	}

	var savedCfg *gcfg.Config
	err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		cfg.Payment.Enabled = req.Enabled
		if strings.TrimSpace(req.Provider) != "" {
			cfg.Payment.Provider = strings.TrimSpace(req.Provider)
		}
		cfg.Payment.SupportContact = strings.TrimSpace(req.SupportContact)
		cfg.Payment.XorPay.AID = strings.TrimSpace(req.AID)
		if strings.TrimSpace(req.AppSecret) != "" {
			cfg.Payment.XorPay.AppSecret = strings.TrimSpace(req.AppSecret)
		}
		if strings.TrimSpace(req.PayType) != "" {
			cfg.Payment.XorPay.PayType = strings.TrimSpace(req.PayType)
		}
		if strings.TrimSpace(req.APIBase) != "" {
			cfg.Payment.XorPay.APIBase = strings.TrimRight(strings.TrimSpace(req.APIBase), "/")
		}
		cfg.Payment.XorPay.NotifyBaseURL = strings.TrimRight(strings.TrimSpace(req.NotifyBaseURL), "/")
		if req.DefaultExpireSeconds > 0 {
			cfg.Payment.XorPay.DefaultExpireSeconds = req.DefaultExpireSeconds
		}
		if req.QueryIntervalSeconds > 0 {
			cfg.Payment.XorPay.QueryIntervalSeconds = req.QueryIntervalSeconds
		}
		if req.OrderPendingLimit > 0 {
			cfg.Payment.OrderPendingLimit = req.OrderPendingLimit
		}
		if req.RateLimitPerIPPerMin > 0 {
			cfg.Payment.RateLimitPerIPPerMin = req.RateLimitPerIPPerMin
		}
		if req.MinAmountCents > 0 {
			cfg.Payment.MinAmountCents = req.MinAmountCents
		}
		if req.MaxAmountCents > 0 {
			cfg.Payment.MaxAmountCents = req.MaxAmountCents
		}
		cfg.Payment.RefundEnabled = req.RefundEnabled
		savedCfg = cfg
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存支付配置失败: " + err.Error()})
		return
	}
	reloadPaymentSubsystem()
	c.JSON(http.StatusOK, gin.H{"data": buildAdminPaySettingsView(savedCfg), "message": "支付配置已保存"})
}

func testAdminPaySettingsHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	cfg := svc.Config()
	checks := make([]gin.H, 0, 3)
	okAll := true

	// 1. Credentials check via XorPay query2 on a synthetic non-existent order_id.
	if strings.TrimSpace(cfg.Payment.XorPay.AID) == "" || strings.TrimSpace(cfg.Payment.XorPay.AppSecret) == "" {
		okAll = false
		checks = append(checks, gin.H{"name": "xorpay_credentials", "ok": false, "message": "未填写 XorPay AID 或 AppSecret"})
	} else {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
		qResp, err := svc.Provider().QueryOrder(ctx, "HG_HEALTHCHECK_PING")
		cancel()
		if err != nil {
			okAll = false
			checks = append(checks, gin.H{"name": "xorpay_credentials", "ok": false, "message": "通道鉴权或联通性失败: " + err.Error()})
		} else {
			checks = append(checks, gin.H{"name": "xorpay_credentials", "ok": true, "message": "XorPay 签名与接口联通正常（status=" + qResp.RawStatus + "）"})
		}
	}

	// 2. Notify URL check.
	notifyURL := svc.NotifyCallbackURL()
	if notifyURL == "" {
		okAll = false
		checks = append(checks, gin.H{"name": "notify_url", "ok": false, "message": "未配置回调公网地址（notify_base_url 或系统公网域名）"})
	} else {
		checks = append(checks, gin.H{"name": "notify_url", "ok": true, "message": "回调地址已就绪: " + notifyURL})
	}

	// 3. Emby configuration check.
	appCfg, _ := gcfg.Load(configPath)
	if appCfg == nil || !embyConfigured(appCfg) {
		okAll = false
		checks = append(checks, gin.H{"name": "emby", "ok": false, "message": "Emby 服务器未配置，付款后将无法自动开号或核身"})
	} else {
		checks = append(checks, gin.H{"name": "emby", "ok": true, "message": "Emby 服务器已配置"})
	}

	c.JSON(http.StatusOK, gin.H{"ok": okAll, "checks": checks})
}

// --- M7/M8: Daily Reconciliation, Anomaly Inspection, Stock Repair, CSV Export & Go-Live Readiness ---

func getAdminPayReconcileReportHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	days, _ := strconv.Atoi(c.Query("days"))
	if days <= 0 {
		days = 14
	}
	report, err := svc.Store().BuildReconciliationReport(c.Request.Context(), days, time.Now())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成对账报表失败: " + err.Error()})
		return
	}
	var recStatus payment.ReconcilerStatus
	if rec := getPaymentReconciler(); rec != nil {
		recStatus = rec.Status()
	}
	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"report":     report,
			"reconciler": recStatus,
		},
	})
}

func runAdminPayReconcileHandler(c *gin.Context) {
	rec := getPaymentReconciler()
	if rec == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "对账服务尚未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	sum := rec.RunOnce(ctx, time.Now())
	if store != nil {
		hexlog.New("info", "payment", "payment.reconcile_manual").
			Narrative("手动执行支付对账巡检：检查超时 %d，关闭 %d，补单恢复 %d，重试发放 %d",
				sum.ExpiredChecked, sum.ExpiredClosed, sum.PaidRecovered, sum.GrantsRetried).
			Group("支付对账",
				hexlog.F("操作人", currentAdminName(c)),
				hexlog.F("补单恢复", fmt.Sprintf("%d", sum.PaidRecovered)),
				hexlog.F("超时关闭", fmt.Sprintf("%d", sum.ExpiredClosed)),
			).Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"summary":    sum,
			"reconciler": rec.Status(),
		},
		"message": "对账巡检已执行完成",
	})
}

func repairAdminPayStockHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	repaired, err := svc.Store().RepairStockReservations(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "校准预占库存失败: " + err.Error()})
		return
	}
	if store != nil && len(repaired) > 0 {
		hexlog.New("info", "payment", "payment.stock_repaired").
			Narrative("手动校准 %d 个商品的预占库存", len(repaired)).
			Group("库存校准", hexlog.F("操作人", currentAdminName(c)), hexlog.F("校准商品数", fmt.Sprintf("%d", len(repaired)))).
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"repaired_count": len(repaired),
			"repaired":       repaired,
		},
		"message": fmt.Sprintf("已校准 %d 个商品的预占库存", len(repaired)),
	})
}

func exportAdminPayReconcileCSVHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	days, _ := strconv.Atoi(c.Query("days"))
	if days <= 0 {
		days = 30
	}
	now := time.Now()
	orders, err := svc.Store().ListOrdersForReconcileExport(c.Request.Context(), days, now)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "导出对账明细失败: " + err.Error()})
		return
	}
	csvBytes, err := payment.FormatReconcileCSV(orders)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成 CSV 失败: " + err.Error()})
		return
	}
	filename := fmt.Sprintf("hexgate-pay-reconcile-%dd-%s.csv", days, now.Format("20060102"))
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "text/csv; charset=utf-8", csvBytes)
}

type payReadinessCheck struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Status     string `json:"status"` // pass | warn | fail
	Message    string `json:"message"`
	ActionHint string `json:"action_hint,omitempty"`
	TargetTab  string `json:"target_tab,omitempty"` // settings | products | orders | reconcile
}

func hasAnyNotificationTarget(cfg *gcfg.Config) bool {
	if cfg == nil || !cfg.Notification.Enabled {
		return false
	}
	n := cfg.Notification
	if n.Email.Enabled && strings.TrimSpace(n.Email.Host) != "" {
		return true
	}
	for _, b := range n.Barks {
		if b.Enabled && strings.TrimSpace(b.URL) != "" {
			return true
		}
	}
	for _, w := range n.Webhooks {
		if w.Enabled && strings.TrimSpace(w.URL) != "" {
			return true
		}
	}
	for _, sc := range n.ServerChans {
		if sc.Enabled && strings.TrimSpace(sc.SendKey) != "" {
			return true
		}
	}
	for _, wc := range n.WeChatWorkApps {
		if wc.Enabled && strings.TrimSpace(wc.CorpID) != "" && strings.TrimSpace(wc.Secret) != "" {
			return true
		}
	}
	return false
}

func getAdminPayReadinessHandler(c *gin.Context) {
	svc := getPaymentService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "支付服务尚未初始化"})
		return
	}
	liveProbe := c.Query("live") == "1" || strings.EqualFold(c.Query("live"), "true")
	appCfg, _ := gcfg.Load(configPath)
	rtCfg := svc.Config()
	checks := make([]payReadinessCheck, 0, 10)

	// 1. Master switch.
	if rtCfg.Payment.Enabled {
		checks = append(checks, payReadinessCheck{
			Key: "payment_enabled", Title: "在线支付总开关", Status: "pass",
			Message: "已开启，用户可访问 /pay 自助下单",
		})
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "payment_enabled", Title: "在线支付总开关", Status: "warn",
			Message:    "当前处于关闭状态（/pay 展示维护提示），自检全部通过后再开启上线",
			ActionHint: "前往「通道与风控」开启总开关", TargetTab: "settings",
		})
	}

	// 2. XorPay credentials (+ optional live query2 check).
	aid := strings.TrimSpace(rtCfg.Payment.XorPay.AID)
	secretSet := strings.TrimSpace(rtCfg.Payment.XorPay.AppSecret) != ""
	if aid == "" || !secretSet {
		checks = append(checks, payReadinessCheck{
			Key: "xorpay_credentials", Title: "支付通道凭证（AID / AppSecret）", Status: "fail",
			Message:    "未完整填写 XorPay AID 或 AppSecret",
			ActionHint: "前往「通道与风控」补充凭证", TargetTab: "settings",
		})
	} else if liveProbe {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
		qResp, err := svc.Provider().QueryOrder(ctx, "HG_READINESS_PING")
		cancel()
		if err != nil {
			checks = append(checks, payReadinessCheck{
				Key: "xorpay_credentials", Title: "支付通道凭证（实时探测）", Status: "fail",
				Message:    "XorPay 接口探测失败：" + err.Error(),
				ActionHint: "核对 AID、AppSecret 及服务器出网连通性", TargetTab: "settings",
			})
		} else {
			checks = append(checks, payReadinessCheck{
				Key: "xorpay_credentials", Title: "支付通道凭证（实时探测）", Status: "pass",
				Message: "XorPay 签名鉴权与连通性正常（status=" + qResp.RawStatus + "）",
			})
		}
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "xorpay_credentials", Title: "支付通道凭证（AID / AppSecret）", Status: "pass",
			Message: fmt.Sprintf("已配置（AID=%s，AppSecret 已设置）；点「深度自检」可实时探测通道", aid),
		})
	}

	// 3. Notify callback URL reachability & HTTPS check.
	notifyStatus, notifyMsg := payment.InspectNotifyURL(svc.NotifyCallbackURL())
	checks = append(checks, payReadinessCheck{
		Key: "notify_url", Title: "公网回调地址（notify_url）", Status: notifyStatus,
		Message: notifyMsg,
		ActionHint: func() string {
			if notifyStatus != "pass" {
				return "填写可被外网访问的 HTTPS 域名（如 https://pay.example.com）"
			}
			return ""
		}(),
		TargetTab: "settings",
	})

	// 4. Emby server check.
	if appCfg == nil || !embyConfigured(appCfg) {
		checks = append(checks, payReadinessCheck{
			Key: "emby_server", Title: "Emby 服务对接", Status: "fail",
			Message:    "Emby 服务器地址或 API Key 未配置，支付成功后无法自动开号或续期",
			ActionHint: "前往「设置 → Emby → 接入与风控」完成 Emby 配置",
		})
	} else if liveProbe {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
		users, err := emby.NewClient(appCfg.Emby.URL, appCfg.Emby.APIKey).Users(ctx)
		cancel()
		if err != nil {
			checks = append(checks, payReadinessCheck{
				Key: "emby_server", Title: "Emby 服务对接（实时探测）", Status: "fail",
				Message:    "无法连接 Emby API：" + err.Error(),
				ActionHint: "检查 Emby 地址、API Key 及网络可达性",
			})
		} else {
			checks = append(checks, payReadinessCheck{
				Key: "emby_server", Title: "Emby 服务对接（实时探测）", Status: "pass",
				Message: fmt.Sprintf("Emby API 连通正常（当前共 %d 个账号）", len(users)),
			})
		}
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "emby_server", Title: "Emby 服务对接", Status: "pass",
			Message: "已配置 Emby 服务：" + strings.TrimRight(appCfg.Emby.URL, "/"),
		})
	}

	// 5. Published products check.
	activeProds, prodErr := svc.Store().ListProducts(c.Request.Context(), true)
	if prodErr != nil || len(activeProds) == 0 {
		checks = append(checks, payReadinessCheck{
			Key: "active_products", Title: "在售套餐商品", Status: "fail",
			Message:    "当前没有已上架的套餐，用户在 /pay 将无商品可选",
			ActionHint: "前往「套餐商品」新建或一键初始化示例套餐", TargetTab: "products",
		})
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "active_products", Title: "在售套餐商品", Status: "pass",
			Message: fmt.Sprintf("已有 %d 个在售套餐正常上架", len(activeProds)),
		})
	}

	// 6. Support contact check (XorPay compliance).
	if strings.TrimSpace(rtCfg.Payment.SupportContact) == "" {
		checks = append(checks, payReadinessCheck{
			Key: "support_contact", Title: "公开页客服联系方式", Status: "warn",
			Message:    "未填写客服联系方式，支付平台风控巡检建议页面提供有效售后入口",
			ActionHint: "前往「通道与风控」填写客服 TG / 邮箱", TargetTab: "settings",
		})
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "support_contact", Title: "公开页客服联系方式", Status: "pass",
			Message: "已配置：" + rtCfg.Payment.SupportContact,
		})
	}

	// 7. Provisioning encryption key persistence.
	if strings.TrimSpace(os.Getenv("HEXGATE_ENCRYPT_KEY")) != "" {
		checks = append(checks, payReadinessCheck{
			Key: "encrypt_key", Title: "开号密文加密密钥", Status: "pass",
			Message: "已通过环境变量 HEXGATE_ENCRYPT_KEY 固定密钥",
		})
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "encrypt_key", Title: "开号密文加密密钥", Status: "warn",
			Message:    "未显式设置 HEXGATE_ENCRYPT_KEY（当前派生自 JWT 密钥）；若重置 JWT 密钥会导致在途未完成开号单无法解密",
			ActionHint: "生产环境建议在容器/systemd 固定 HEXGATE_ENCRYPT_KEY",
		})
	}

	// 8. Admin alert notification channel.
	if hasAnyNotificationTarget(appCfg) {
		checks = append(checks, payReadinessCheck{
			Key: "notification_channel", Title: "管理员异常告警通知", Status: "pass",
			Message: "已启用通知通道，发放失败、通道余额不足或回调金额异常将自动推送",
		})
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "notification_channel", Title: "管理员异常告警通知", Status: "warn",
			Message:    "未启用外部通知通道（仅记录系统日志），建议配置 Bark / 企微 / Webhook 及时接收支付异常",
			ActionHint: "前往「设置 → 通知通道」开启至少一个渠道",
		})
	}

	// 9. Reconciler worker status & anomalies check.
	var recStatus payment.ReconcilerStatus
	if rec := getPaymentReconciler(); rec != nil {
		recStatus = rec.Status()
	}
	if recStatus.Running {
		msg := fmt.Sprintf("后台兜底对账协程运行中（每 %ds 巡检一次，累计执行 %d 次）", recStatus.IntervalSeconds, recStatus.RunCount)
		checks = append(checks, payReadinessCheck{
			Key: "reconciler", Title: "定时兜底对账协程", Status: "pass",
			Message: msg,
		})
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "reconciler", Title: "定时兜底对账协程", Status: "fail",
			Message: "后台对账协程未运行，超时库存回收与丢回调补单将不会自动执行",
		})
	}

	// 10. Current anomalies & 30-day inactivity check.
	anomalies, _ := svc.Store().InspectAnomalies(c.Request.Context(), time.Now())
	if anomalies.TotalCount == 0 {
		checks = append(checks, payReadinessCheck{
			Key: "anomalies", Title: "待处理异常订单与库存一致性", Status: "pass",
			Message: "当前无发放失败、卡死发放、退款异常或预占库存漂移",
		})
	} else {
		checks = append(checks, payReadinessCheck{
			Key: "anomalies", Title: "待处理异常订单与库存一致性", Status: "warn",
			Message: fmt.Sprintf("发现 %d 项待处理异常（发放失败 %d / 卡死 %d / 退款异常 %d / 库存漂移 %d）",
				anomalies.TotalCount, len(anomalies.FailedGrants), len(anomalies.StuckGrants),
				len(anomalies.RefundIssues), len(anomalies.StockDrifts)),
			ActionHint: "在下方异常巡检列表中逐项处理或校准", TargetTab: "reconcile",
		})
	}

	passCount, warnCount, failCount := 0, 0, 0
	for _, ch := range checks {
		switch ch.Status {
		case "pass":
			passCount++
		case "warn":
			warnCount++
		case "fail":
			failCount++
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"ready_for_live":  failCount == 0,
			"live_probed":     liveProbe,
			"pass_count":      passCount,
			"warn_count":      warnCount,
			"fail_count":      failCount,
			"anomalies_count": anomalies.TotalCount,
			"reconciler":      recStatus,
			"checks":          checks,
		},
	})
}
