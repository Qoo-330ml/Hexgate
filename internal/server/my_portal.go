package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/economy"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
	"github.com/Qoo-330ml/Hexgate/internal/payment"
)

var (
	economyServiceMu   sync.RWMutex
	economyService     *economy.Service
	economyGraceWorker *economy.GraceWorker
	myLoginLimiter     = payment.NewSlidingWindowLimiter(10, 5*time.Minute)
)

func initEconomySubsystem() {
	if store == nil || store.DB == nil {
		return
	}
	embyFn := func() economy.EmbyClient {
		c, err := gcfg.Load(configPath)
		if err != nil || !embyConfigured(c) {
			return nil
		}
		return emby.NewClient(c.Emby.URL, c.Emby.APIKey)
	}
	alertFn := func(action, title, detail string) {
		if store != nil {
			hexlog.New("warn", "economy", action).
				Narrative("%s：%s", title, detail).
				Group("积分系统", hexlog.F("事件", title), hexlog.F("详情", detail)).
				Emit(store)
		}
		if shouldEmitPaymentNotification(action+"|"+title, time.Now()) {
			go sendNotificationForEvent("system", notification.Message{
				Title:   "[Hexgate 积分系统] " + title,
				Content: detail,
			})
		}
	}

	svc := economy.NewService(economy.ServiceDeps{
		DB:           store.DB,
		AccountStore: store.EmbyUserAccounts,
		GroupStore:   store.EmbyUserGroups,
		InviteStore:  store.EmbyInvites,
		EmbyClientFn: embyFn,
		OnPoolReload: notifyRedir302PoolReload,
		OnAlert:      alertFn,
	})
	worker := economy.NewGraceWorker(svc, time.Hour)

	economyServiceMu.Lock()
	if economyGraceWorker != nil {
		economyGraceWorker.Stop()
	}
	economyService = svc
	economyGraceWorker = worker
	economyServiceMu.Unlock()

	worker.Start()
}

func stopEconomySubsystem() {
	economyServiceMu.Lock()
	w := economyGraceWorker
	economyGraceWorker = nil
	economyServiceMu.Unlock()
	if w != nil {
		w.Stop()
	}
}

func getEconomyService() *economy.Service {
	economyServiceMu.RLock()
	svc := economyService
	economyServiceMu.RUnlock()
	return svc
}

func getEconomyGraceWorker() *economy.GraceWorker {
	economyServiceMu.RLock()
	w := economyGraceWorker
	economyServiceMu.RUnlock()
	return w
}

// paymentEconomyAdapter bridges internal/payment.EconomyHooks to *economy.Service
// without creating a circular import between internal/payment and internal/economy.
type paymentEconomyAdapter struct{}

func (a *paymentEconomyAdapter) QuotePointsDiscount(ctx context.Context, userID string, originalAmountCents int64, requestedPoints int64) (*payment.PointsDiscountQuote, error) {
	svc := getEconomyService()
	if svc == nil {
		return &payment.PointsDiscountQuote{
			Enabled:             false,
			OriginalAmountCents: originalAmountCents,
			FinalAmountCents:    originalAmountCents,
		}, nil
	}
	q, err := svc.QuotePointsDiscount(ctx, userID, originalAmountCents, requestedPoints)
	if err != nil || q == nil {
		return nil, err
	}
	return &payment.PointsDiscountQuote{
		Enabled:             q.Enabled,
		UserBalance:         q.UserBalance,
		PointsPerYuan:       q.PointsPerYuan,
		MaxDiscountPct:      q.MaxDiscountPct,
		MaxUsablePoints:     q.MaxUsablePoints,
		MaxDiscountCents:    q.MaxDiscountCents,
		AppliedPoints:       q.AppliedPoints,
		DiscountCents:       q.DiscountCents,
		OriginalAmountCents: q.OriginalAmountCents,
		FinalAmountCents:    q.FinalAmountCents,
		EstimatedCashback:   q.EstimatedCashback,
	}, nil
}

func (a *paymentEconomyAdapter) HoldOrderPoints(ctx context.Context, orderID, userID, userName string, points int64) error {
	svc := getEconomyService()
	if svc == nil {
		return nil
	}
	return svc.HoldOrderPoints(ctx, orderID, userID, userName, points)
}

func (a *paymentEconomyAdapter) UnholdOrderPoints(ctx context.Context, orderID, userID, userName string, points int64, reason string) error {
	svc := getEconomyService()
	if svc == nil {
		return nil
	}
	return svc.UnholdOrderPoints(ctx, orderID, userID, userName, points, reason)
}

func (a *paymentEconomyAdapter) OnOrderFulfilled(ctx context.Context, order *database.PaymentOrder) (int64, int64, bool, error) {
	svc := getEconomyService()
	if svc == nil || order == nil {
		return 0, 0, false, nil
	}
	res, err := svc.OnOrderFulfilled(ctx, economy.OrderFulfilledEvent{
		OrderID:      order.OrderID,
		EmbyUserID:   order.EmbyUserID,
		EmbyUserName: order.EmbyUserName,
		AmountCents:  order.AmountCents,
	})
	if err != nil || res == nil {
		return 0, 0, false, err
	}
	return res.CashbackGranules, res.InviteRebateGranules, res.AutoUnbanned, nil
}

func (a *paymentEconomyAdapter) OnOrderRefunded(ctx context.Context, order *database.PaymentOrder, refund *database.PaymentRefund, fullRefund bool) error {
	svc := getEconomyService()
	if svc == nil || order == nil || refund == nil {
		return nil
	}
	return svc.OnOrderRefunded(ctx, economy.OrderRefundedEvent{
		RefundID:          refund.ID,
		OrderID:           order.OrderID,
		EmbyUserID:        order.EmbyUserID,
		EmbyUserName:      order.EmbyUserName,
		OrderAmountCents:  order.AmountCents,
		RefundAmountCents: refund.AmountCents,
		FullRefund:        fullRefund,
		PointsUsed:        order.PointsUsed,
		PointsHeld:        order.PointsHeld,
		CashbackGranules:  order.CashbackGranules,
	})
}

func savePortalPassHash(ctx context.Context, userID, userName, password string) {
	if store == nil || store.DB == nil || strings.TrimSpace(userID) == "" || strings.TrimSpace(password) == "" {
		return
	}
	if store.EmbyUserAccounts != nil {
		_, _ = store.EmbyUserAccounts.UpsertLogin(store.DB, userID, userName)
	}
	if hash, err := economy.HashPortalPassword(password); err == nil {
		_ = store.DB.WithContext(ctx).Model(&database.EmbyUserAccount{}).
			Where("emby_user_id = ?", userID).
			Update("portal_pass_hash", hash).Error
	}
}

// fallbackGraceBannedAuth allows a user whose Emby account was auto-disabled solely due to
// expired_grace_exhausted to sign into /my or /pay using their cached PBKDF2 password hash
// so they can self-unban with points or renew with cash.
func fallbackGraceBannedAuth(ctx context.Context, username, password string) (string, string, bool) {
	if store == nil || store.DB == nil || strings.TrimSpace(username) == "" || strings.TrimSpace(password) == "" {
		return "", "", false
	}
	var acct database.EmbyUserAccount
	if err := store.DB.WithContext(ctx).
		Where("LOWER(emby_user_name) = LOWER(?)", strings.TrimSpace(username)).
		First(&acct).Error; err != nil {
		return "", "", false
	}
	if strings.TrimSpace(acct.PortalPassHash) == "" {
		return "", "", false
	}
	var ban database.EmbyUserBanState
	if err := store.DB.WithContext(ctx).
		Where("emby_user_id = ? AND active = ? AND reason = ?", acct.EmbyUserID, true, economy.BanReasonExpiredGrace).
		First(&ban).Error; err != nil {
		return "", "", false
	}
	if !economy.VerifyPortalPassword(password, acct.PortalPassHash) {
		return "", "", false
	}
	return acct.EmbyUserID, acct.EmbyUserName, true
}

func resolvePublicPortalBaseURL(c *gin.Context) string {
	if cfg, err := gcfg.Load(configPath); err == nil && cfg != nil {
		if base := normalizePublicBaseURL(cfg.System.PublicHost); base != "" {
			return base
		}
		if base := normalizePublicBaseURL(cfg.System.Host); base != "" {
			return base
		}
	}
	if c != nil && c.Request != nil && c.Request.Host != "" {
		scheme := "http"
		if c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		return scheme + "://" + c.Request.Host
	}
	return ""
}

// --- Public /my Auth Handler ---

// POST /api/public/my/login
func myPortalLoginHandler(c *gin.Context) {
	if store == nil || store.DB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "服务尚未就绪"})
		return
	}
	clientIP := c.ClientIP()
	if !myLoginLimiter.Allow(clientIP, time.Now()) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "尝试次数过多，请稍后再试"})
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	username := strings.TrimSpace(req.Username)
	password := strings.TrimSpace(req.Password)
	if username == "" || password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请输入 Emby 用户名和密码"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()

	var embyUserID, embyUserName string
	var authOK bool

	// Try live Emby auth first (using payment service's EmbyClientFn when available so tests can inject fakes).
	var client payment.EmbyClient
	if cfg, err := gcfg.Load(configPath); err == nil && embyConfigured(cfg) {
		client = emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey)
	}
	if myPortalEmbyClientOverride != nil {
		client = myPortalEmbyClientOverride()
	}

	if client != nil {
		if authUser, err := client.AuthenticateByName(ctx, username, password); err == nil && authUser != nil && strings.TrimSpace(authUser.ID) != "" {
			embyUserID = authUser.ID
			embyUserName = authUser.Name
			authOK = true
			savePortalPassHash(ctx, embyUserID, embyUserName, password)
		}
	}
	if !authOK {
		if uid, uname, ok := fallbackGraceBannedAuth(ctx, username, password); ok {
			embyUserID = uid
			embyUserName = uname
			authOK = true
		}
	}
	if !authOK {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Emby 用户名或密码错误"})
		return
	}

	tokenStr, expiresAt, err := issueUserToken(embyUserID, embyUserName)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "签发用户令牌失败"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token":        tokenStr,
		"expires_at":   expiresAt,
		"emby_user_id": embyUserID,
		"user":         embyUserName,
		"role":         roleUser,
	})
}

// Test hook for injecting mock Emby client into /api/public/my/login.
var myPortalEmbyClientOverride func() payment.EmbyClient

// --- Protected /api/my/* Handlers ---

// GET /api/my/me
func myPortalMeHandler(c *gin.Context) {
	claims, ok := currentUserSession(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未登录"})
		return
	}
	svc := getEconomyService()
	if svc == nil || store == nil || store.DB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}

	ctx := c.Request.Context()
	acct, err := store.EmbyUserAccounts.GetByEmbyUserID(store.DB, claims.EmbyUserID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		acct, err = store.EmbyUserAccounts.UpsertLogin(store.DB, claims.EmbyUserID, claims.User)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取账号信息失败"})
		return
	}

	settings := svc.GetSettings(ctx)
	cal, _ := svc.GetCheckinCalendar(ctx, claims.EmbyUserID, 7)
	if cal == nil {
		cal = &economy.CheckinCalendar{Days: make([]economy.CheckinDayStatus, 0)}
	} else if cal.Days == nil {
		cal.Days = make([]economy.CheckinDayStatus, 0)
	}

	var ban database.EmbyUserBanState
	hasBan := store.DB.WithContext(ctx).
		Where("emby_user_id = ? AND active = ?", claims.EmbyUserID, true).
		First(&ban).Error == nil

	activePerks := make([]database.PointsRedeemOrder, 0)
	_ = store.DB.WithContext(ctx).
		Where("emby_user_id = ? AND status = ?", claims.EmbyUserID, economy.RedeemStatusActive).
		Order("expires_at ASC").
		Find(&activePerks).Error
	if activePerks == nil {
		activePerks = make([]database.PointsRedeemOrder, 0)
	}

	groups := make([]database.EmbyUserGroup, 0)
	var memberships []database.EmbyUserGroupMember
	_ = store.DB.WithContext(ctx).Where("user_id = ?", claims.EmbyUserID).Find(&memberships).Error
	if len(memberships) > 0 {
		gids := make([]string, 0, len(memberships))
		for _, m := range memberships {
			gids = append(gids, m.GroupID)
		}
		_ = store.DB.WithContext(ctx).Where("id IN ?", gids).Find(&groups).Error
	}
	if groups == nil {
		groups = make([]database.EmbyUserGroup, 0)
	}

	payEnabled := false
	embyURL := ""
	if cfg, err := gcfg.Load(configPath); err == nil && cfg != nil {
		payEnabled = cfg.Payment.Enabled
		embyURL = strings.TrimRight(strings.TrimSpace(cfg.Emby.URL), "/")
	}

	now := time.Now()
	isExpired := database.EmbyUserAccountExpired(*acct, now)
	daysLeft := 0
	if !acct.NeverExpires && acct.ExpiresAt != nil && !isExpired {
		daysLeft = int(acct.ExpiresAt.Sub(now).Hours()/24) + 1
	}

	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"emby_user_id":        acct.EmbyUserID,
			"emby_user_name":      acct.EmbyUserName,
			"display_name":        firstNonEmpty(acct.DisplayName, acct.EmbyUserName),
			"email":               acct.Email,
			"expires_at":          acct.ExpiresAt,
			"never_expires":       acct.NeverExpires,
			"is_expired":          isExpired,
			"days_left":           daysLeft,
			"ip_threshold":        acct.IPThreshold,
			"granules":            acct.Granules,
			"checkin_streak":      acct.CheckinStreak,
			"last_checkin_date":   acct.LastCheckinDate,
			"grace_deducted_days": acct.GraceDeductedDays,
			"grace_started_at":    acct.GraceStartedAt,
			"groups":              groups,
			"ban": gin.H{
				"active":            hasBan,
				"reason":            ban.Reason,
				"message":           ban.Message,
				"can_self_unban":    hasBan && ban.Reason == economy.BanReasonExpiredGrace,
				"unban_cost":        settings.UnbanCost,
				"unban_buffer_days": settings.UnbanBufferDays,
			},
			"checkin_calendar": cal,
			"active_perks":     activePerks,
			"settings": gin.H{
				"enabled":                  settings.Enabled,
				"points_per_yuan":          settings.PointsPerYuan,
				"daily_grace_cost":         settings.DailyGraceCost,
				"max_grace_days":           settings.MaxGraceDays,
				"grace_warn_day":           settings.GraceWarnDay,
				"unban_cost":               settings.UnbanCost,
				"unban_buffer_days":        settings.UnbanBufferDays,
				"cashback_rate_pct":        settings.CashbackRatePct,
				"invite_first_pay_pct":     settings.InviteFirstPayPct,
				"max_points_discount_pct":  settings.MaxPointsDiscountPct,
				"user_redpacket_enabled":   settings.UserRedPacketEnabled,
				"user_redpacket_fee_pct":   settings.UserRedPacketFeePct,
				"invite_code_cost":         settings.InviteCodeCost,
				"invite_code_account_days": settings.InviteCodeAccountDays,
			},
			"emby_url":    embyURL,
			"pay_enabled": payEnabled,
		},
	})
}

// POST /api/my/checkin
func myPortalCheckinHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	res, err := svc.Checkin(c.Request.Context(), claims.EmbyUserID, claims.User)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": res})
}

// GET /api/my/shop
func myPortalShopHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	items, err := svc.ListShopItems(c.Request.Context(), false)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载积分商城失败"})
		return
	}

	// Compute user's redeemed count per item.
	type cntRow struct {
		ItemID string
		Cnt    int
	}
	var cnts []cntRow
	_ = store.DB.WithContext(c.Request.Context()).
		Model(&database.PointsRedeemOrder{}).
		Select("item_id, COUNT(*) AS cnt").
		Where("emby_user_id = ?", claims.EmbyUserID).
		Group("item_id").
		Scan(&cnts).Error
	usedMap := make(map[string]int, len(cnts))
	for _, r := range cnts {
		usedMap[r.ItemID] = r.Cnt
	}

	views := make([]gin.H, 0, len(items))
	for _, it := range items {
		remaining := -1
		soldOut := false
		if it.Stock > 0 {
			remaining = it.Stock - it.Sold
			if remaining < 0 {
				remaining = 0
			}
			soldOut = remaining == 0
		}
		views = append(views, gin.H{
			"id":             it.ID,
			"name":           it.Name,
			"description":    it.Description,
			"item_type":      it.ItemType,
			"cost_granules":  it.CostGranules,
			"duration_days":  it.DurationDays,
			"ip_delta":       it.IPDelta,
			"group_id":       it.GroupID,
			"valid_days":     it.ValidDays,
			"stock":          it.Stock,
			"sold":           it.Sold,
			"remaining":      remaining,
			"sold_out":       soldOut,
			"per_user_limit": it.PerUserLimit,
			"user_redeemed":  usedMap[it.ID],
			"badge":          it.Badge,
			"features":       parseJSONStringSlice(it.FeaturesJSON),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": views})
}

// POST /api/my/shop/:id/redeem
func myPortalRedeemShopItemHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	ord, err := svc.RedeemItem(ctx, claims.EmbyUserID, claims.User, c.Param("id"))
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	var parsedResult any
	if strings.TrimSpace(ord.ResultJSON) != "" {
		var m map[string]any
		if json.Unmarshal([]byte(ord.ResultJSON), &m) == nil {
			if path, ok := m["invite_path"].(string); ok && path != "" {
				if base := resolvePublicPortalBaseURL(c); base != "" {
					m["invite_url"] = base + path
				}
			}
			parsedResult = m
		}
	}
	bal, _ := svc.GetUserBalance(ctx, claims.EmbyUserID)
	c.JSON(http.StatusOK, gin.H{
		"data":          ord,
		"result":        parsedResult,
		"balance_after": bal,
	})
}

// POST /api/my/unban
func myPortalSelfUnbanHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	res, err := svc.SelfUnban(ctx, claims.EmbyUserID, claims.User)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": res})
}

// GET /api/my/transactions
func myPortalTransactionsHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	txType := strings.TrimSpace(c.Query("type"))
	items, total, err := svc.ListTransactions(c.Request.Context(), claims.EmbyUserID, txType, page, pageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载积分流水失败"})
		return
	}
	if items == nil {
		items = make([]database.WalletTransaction, 0)
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "total": total, "page": page, "page_size": pageSize})
}

// GET /api/my/orders
func myPortalOrdersHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil || store == nil || store.DB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "服务尚未初始化"})
		return
	}
	var payOrders []database.PaymentOrder
	_ = store.DB.WithContext(c.Request.Context()).
		Where("emby_user_id = ?", claims.EmbyUserID).
		Order("created_at DESC").
		Limit(50).
		Find(&payOrders).Error

	cashViews := make([]gin.H, 0, len(payOrders))
	for _, ord := range payOrders {
		cashViews = append(cashViews, gin.H{
			"order_id":              ord.OrderID,
			"product_name":          ord.ProductName,
			"product_type":          ord.ProductType,
			"original_amount_cents": ord.OriginalAmountCents,
			"points_used":           ord.PointsUsed,
			"points_discount_cents": ord.PointsDiscountCents,
			"amount_cents":          ord.AmountCents,
			"amount_yuan":           payment.CentsToYuan(ord.AmountCents),
			"cashback_granules":     ord.CashbackGranules,
			"pay_status":            ord.PayStatus,
			"grant_status":          ord.GrantStatus,
			"status":                payment.DisplayStatus(ord.PayStatus, ord.GrantStatus),
			"created_at":            ord.CreatedAt,
			"paid_at":               ord.PaidAt,
		})
	}

	redeems, _, _ := svc.ListRedeemOrders(c.Request.Context(), claims.EmbyUserID, "", 1, 50)
	if redeems == nil {
		redeems = make([]database.PointsRedeemOrder, 0)
	}
	c.JSON(http.StatusOK, gin.H{
		"cash_orders":   cashViews,
		"redeem_orders": redeems,
	})
}

// GET /api/my/invites
func myPortalListInvitesHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	items, totalRebate, err := svc.ListUserInvites(c.Request.Context(), claims.EmbyUserID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载邀请记录失败"})
		return
	}
	if items == nil {
		items = make([]economy.UserInviteSummary, 0)
	}
	settings := svc.GetSettings(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{
		"data":                     items,
		"total_rebate_granules":    totalRebate,
		"invite_code_cost":         settings.InviteCodeCost,
		"invite_code_account_days": settings.InviteCodeAccountDays,
		"invite_first_pay_pct":     settings.InviteFirstPayPct,
		"public_base_url":          resolvePublicPortalBaseURL(c),
	})
}

// POST /api/my/invites
func myPortalCreateInviteHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	res, err := svc.CreatePersonalInvite(c.Request.Context(), claims.EmbyUserID, claims.User)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	inviteURL := res.InvitePath
	if base := resolvePublicPortalBaseURL(c); base != "" {
		inviteURL = base + res.InvitePath
	}
	c.JSON(http.StatusOK, gin.H{
		"data":       res,
		"invite_url": inviteURL,
	})
}

// POST /api/my/coupons/claim
func myPortalClaimCouponHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请输入口令"})
		return
	}
	res, err := svc.ClaimCoupon(c.Request.Context(), req.Code, claims.EmbyUserID, claims.User)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": res})
}

// POST /api/my/coupons/create
func myPortalCreateRedPacketHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req economy.CreateUserRedPacketRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	coupon, balAfter, err := svc.CreateUserRedPacket(c.Request.Context(), claims.EmbyUserID, claims.User, req)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": coupon, "balance_after": balAfter})
}

// GET /api/my/coupons/mine
func myPortalListMyCouponsHandler(c *gin.Context) {
	claims, _ := currentUserSession(c)
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	items, err := svc.ListCoupons(c.Request.Context(), claims.EmbyUserID, 50)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载我的红包失败"})
		return
	}
	if items == nil {
		items = make([]database.PointsCoupon, 0)
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func mapEconomyError(err error) (int, string) {
	switch {
	case errors.Is(err, economy.ErrEconomyDisabled), errors.Is(err, economy.ErrUserRedPacketClosed):
		return http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, economy.ErrInsufficientPoints),
		errors.Is(err, economy.ErrAlreadyCheckedIn),
		errors.Is(err, economy.ErrShopItemSoldOut),
		errors.Is(err, economy.ErrShopLimitReached),
		errors.Is(err, economy.ErrAlreadyPermanent),
		errors.Is(err, economy.ErrCouponExhausted),
		errors.Is(err, economy.ErrCouponAlreadyClaim),
		errors.Is(err, economy.ErrCouponInactive):
		return http.StatusConflict, err.Error()
	case errors.Is(err, economy.ErrUnbanNotEligible), errors.Is(err, economy.ErrBanBlocksAction):
		return http.StatusForbidden, err.Error()
	case errors.Is(err, economy.ErrShopItemNotFound), errors.Is(err, economy.ErrCouponNotFound):
		return http.StatusNotFound, err.Error()
	case errors.Is(err, economy.ErrInvalidParam):
		return http.StatusBadRequest, err.Error()
	default:
		return http.StatusInternalServerError, err.Error()
	}
}
