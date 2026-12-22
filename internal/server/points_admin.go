package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/economy"
)

func toAdminShopItemView(it database.PointsShopItem) gin.H {
	return gin.H{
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
		"per_user_limit": it.PerUserLimit,
		"badge":          it.Badge,
		"features":       parseJSONStringSlice(it.FeaturesJSON),
		"enabled":        it.Enabled,
		"sort_order":     it.SortOrder,
		"created_at":     it.CreatedAt,
		"updated_at":     it.UpdatedAt,
	}
}

type adminShopItemPayload struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	ItemType     string   `json:"item_type"`
	CostGranules int64    `json:"cost_granules"`
	DurationDays int      `json:"duration_days"`
	IPDelta      int      `json:"ip_delta"`
	GroupID      string   `json:"group_id"`
	ValidDays    int      `json:"valid_days"`
	Stock        int      `json:"stock"`
	PerUserLimit int      `json:"per_user_limit"`
	Badge        string   `json:"badge"`
	Features     []string `json:"features"`
	Enabled      *bool    `json:"enabled"`
	SortOrder    int      `json:"sort_order"`
}

func (p adminShopItemPayload) toModel(id string) *database.PointsShopItem {
	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	featuresBytes, _ := json.Marshal(p.Features)
	if len(p.Features) == 0 {
		featuresBytes = []byte("[]")
	}
	return &database.PointsShopItem{
		ID:           id,
		Name:         p.Name,
		Description:  p.Description,
		ItemType:     p.ItemType,
		CostGranules: p.CostGranules,
		DurationDays: p.DurationDays,
		IPDelta:      p.IPDelta,
		GroupID:      p.GroupID,
		ValidDays:    p.ValidDays,
		Stock:        p.Stock,
		PerUserLimit: p.PerUserLimit,
		Badge:        p.Badge,
		FeaturesJSON: string(featuresBytes),
		Enabled:      enabled,
		SortOrder:    p.SortOrder,
	}
}

// GET /api/admin/points/items
func listAdminPointsItemsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	items, err := svc.ListShopItems(c.Request.Context(), true)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载积分商品失败"})
		return
	}
	out := make([]gin.H, 0, len(items))
	for _, it := range items {
		out = append(out, toAdminShopItemView(it))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// POST /api/admin/points/items
func createAdminPointsItemHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req adminShopItemPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	saved, err := svc.SaveShopItem(c.Request.Context(), req.toModel(""))
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toAdminShopItemView(*saved)})
}

// PUT /api/admin/points/items/:id
func updateAdminPointsItemHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req adminShopItemPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	saved, err := svc.SaveShopItem(c.Request.Context(), req.toModel(c.Param("id")))
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toAdminShopItemView(*saved)})
}

// DELETE /api/admin/points/items/:id
func deleteAdminPointsItemHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	if err := svc.DeleteShopItem(c.Request.Context(), c.Param("id")); err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "积分商品已删除"})
}

// POST /api/admin/points/items/seed
func seedAdminPointsItemsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	inserted, err := svc.SeedDefaultShopItems(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "初始化默认积分商品失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"inserted": inserted})
}

// POST /api/admin/points/airdrop
func adminPointsAirdropHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req economy.AirdropRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if claims, ok := currentSession(c); ok && claims.User != "" {
		req.Operator = claims.User
	}
	res, err := svc.Airdrop(c.Request.Context(), req)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": res})
}

// GET /api/admin/points/redpackets
func listAdminPointsRedPacketsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	items, err := svc.ListCoupons(c.Request.Context(), "", 100)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载口令红包失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

// POST /api/admin/points/redpackets
func createAdminPointsRedPacketHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req economy.CreateCouponRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if claims, ok := currentSession(c); ok && claims.User != "" {
		req.Operator = claims.User
	}
	item, err := svc.CreateAdminCoupon(c.Request.Context(), req)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": item})
}

// PUT /api/admin/points/redpackets/:id
func updateAdminPointsRedPacketHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	item, err := svc.SetCouponEnabled(c.Request.Context(), c.Param("id"), req.Enabled)
	if err != nil {
		status, msg := mapEconomyError(err)
		c.JSON(status, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": item})
}

// GET /api/admin/points/redeems
func listAdminPointsRedeemsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	userID := strings.TrimSpace(c.Query("emby_user_id"))
	status := strings.TrimSpace(c.Query("status"))
	items, total, err := svc.ListRedeemOrders(c.Request.Context(), userID, status, page, pageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载积分兑换记录失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "total": total, "page": page, "page_size": pageSize})
}

// GET /api/admin/points/transactions
func listAdminPointsTransactionsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	userID := strings.TrimSpace(c.Query("emby_user_id"))
	txType := strings.TrimSpace(c.Query("type"))
	items, total, err := svc.ListTransactions(c.Request.Context(), userID, txType, page, pageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载积分流水失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "total": total, "page": page, "page_size": pageSize})
}

// GET /api/admin/points/stats
func getAdminPointsStatsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	stats, err := svc.GetInflationStats(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "获取积分统计失败"})
		return
	}
	var workerStatus *economy.GraceWorkerStatus
	if w := getEconomyGraceWorker(); w != nil {
		st := w.Status()
		workerStatus = &st
	}
	c.JSON(http.StatusOK, gin.H{
		"data":         stats,
		"grace_worker": workerStatus,
	})
}

// GET /api/admin/points/settings
func getAdminPointsSettingsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": svc.GetSettings(c.Request.Context())})
}

// PUT /api/admin/points/settings
func putAdminPointsSettingsHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	var req economy.Settings
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	saved, err := svc.SaveSettings(c.Request.Context(), req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存积分规则失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": saved})
}

// POST /api/admin/points/grace/run
func runAdminPointsGracePassHandler(c *gin.Context) {
	svc := getEconomyService()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "积分服务尚未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	if w := getEconomyGraceWorker(); w != nil {
		sum := w.RunNow(ctx)
		c.JSON(http.StatusOK, gin.H{"data": sum, "grace_worker": w.Status()})
		return
	}
	sum := svc.RunGraceAndExpiryPass(ctx, time.Now())
	c.JSON(http.StatusOK, gin.H{"data": sum})
}
