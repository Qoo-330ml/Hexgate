package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func newSubscriptionServiceForRequest() (*subscription.Service, error) {
	if store == nil {
		return nil, errors.New("数据库未初始化")
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		return nil, err
	}
	var tmdbClient *organizer.TMDBClient
	if strings.TrimSpace(cfg.Organizer.TMDBAPIKey) != "" {
		tmdbClient = organizer.NewTMDBClient(cfg.Organizer.TMDBAPIKey, cfg.Organizer.Language, cfg.Organizer.Region)
		_ = tmdbClient.SetProxy(cfg.System.Proxy)
	}
	doubanClient := organizer.NewDoubanClient()
	meta := subscription.NewDefaultMetadataProvider(tmdbClient, doubanClient)
	svc := subscription.NewService(store, meta, func() *gcfg.Config { return cfg })
	svc.SetSourceCatalog(&serverSourceCatalog{cfg: cfg})
	svc.SetDownloaderCatalog(&serverDownloaderCatalog{cfg: cfg})
	svc.SetDeliveryBackend(&serverDeliveryBackend{cfg: cfg})
	return svc, nil
}

func discoverMediaHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		query = strings.TrimSpace(c.Query("query"))
	}
	kind := strings.TrimSpace(c.Query("kind"))
	year, _ := strconv.Atoi(c.Query("year"))
	results, err := svc.Discover(c.Request.Context(), query, kind, year)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"results": results})
}

func getSubscriptionHealthHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, svc.PipelineHealth())
}

func prepareSubscriptionHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req struct {
		Kind   string `json:"kind"`
		TMDBID int    `json:"tmdb_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	res, err := svc.PrepareSubscription(c.Request.Context(), req.Kind, req.TMDBID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

func listSubscriptionsHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	items, err := svc.ListSubscriptions(c.Query("status"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscriptions": items})
}

func createSubscriptionHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req subscription.CreateSubscriptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	if req.Origin == "" {
		req.Origin = "web"
	}
	detail, reused, err := svc.CreateSubscription(c.Request.Context(), req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscription": detail, "reused": reused})
}

func getSubscriptionDetailHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	detail, err := svc.GetSubscriptionDetail(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "订阅不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscription": detail})
}

func updateSubscriptionHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	rawBody, err := c.GetRawData()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "读取请求体失败"})
		return
	}
	var req subscription.UpdateSubscriptionRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &rawMap); err == nil {
		_, req.HasSeasons = rawMap["seasons"]
		_, req.HasEpisodeCaps = rawMap["episode_caps"]
		_, req.HasPinnedShares = rawMap["pinned_shares"]
	}
	detail, err := svc.UpdateSubscription(id, req)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "订阅不存在"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscription": detail})
}

func pauseSubscriptionHandler(c *gin.Context) {
	setSubscriptionPaused(c, true)
}

func resumeSubscriptionHandler(c *gin.Context) {
	setSubscriptionPaused(c, false)
}

func setSubscriptionPaused(c *gin.Context, paused bool) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	detail, err := svc.SetSubscriptionPaused(id, paused)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "订阅不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscription": detail})
}

func deleteSubscriptionHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := svc.DeleteSubscription(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func applyEpisodeFloorHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req struct {
		SeasonNumber int  `json:"season_number"`
		Floor        int  `json:"floor"`
		Dismiss      bool `json:"dismiss"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	detail, err := svc.ApplyEpisodeFloor(id, req.SeasonNumber, req.Floor, req.Dismiss)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscription": detail})
}

func listSubscriptionActivitiesHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	items, total, err := svc.ListActivities(id, limit, offset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"activities": items, "total": total})
}

func getSmartMemoryHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	mem, err := svc.GetSmartMemory()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, mem)
}

func updateSmartMemoryHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req subscription.SmartMemoryView
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	updated, err := svc.UpdateSmartMemory(req)
	if err != nil {
		if errors.Is(err, database.ErrSmartMemoryConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": "智能记忆已被其他会话更新，请刷新后重试"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, updated)
}

func listSubscriptionRuleSetsHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	rules, err := svc.ListRuleSets()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"rules": rules})
}

func saveSubscriptionRuleSetHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req subscription.RuleSetView
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	if idStr := c.Param("id"); idStr != "" {
		id, ok := parseUintParam(c, "id")
		if !ok {
			return
		}
		req.ID = id
	}
	saved, err := svc.SaveRuleSet(req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"rule": saved})
}

func deleteSubscriptionRuleSetHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := svc.DeleteRuleSet(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func listSubscriptionCandidatesHandler(c *gin.Context) {
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	query := c.Query("q")
	kind := c.Query("source_kind")
	tmdbID, _ := strconv.Atoi(c.Query("tmdb_id"))
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	items, err := store.Subscriptions.ListCandidates(store.DB, query, kind, tmdbID, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"candidates": items})
}

func evaluateSubscriptionCandidateHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req matcher.CandidateInput
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	if req.SourceKind == "" {
		req.SourceKind = "cloud_share"
	}
	cand, evals, err := svc.IngestAndEvaluateCandidate(req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"candidate": cand, "matches": evals})
}

func ingestSubscriptionCandidatesHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req struct {
		SourceID string                 `json:"source_id"`
		Items    []vfsplugin.SourceItem `json:"items"`
		Dispatch *bool                  `json:"dispatch"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	if len(req.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "items 不能为空"})
		return
	}
	sourceID := strings.TrimSpace(req.SourceID)
	if sourceID == "" {
		sourceID = "manual_ingest"
	}
	triggerMatch := true
	if req.Dispatch != nil {
		triggerMatch = *req.Dispatch
	}
	sum, err := svc.IngestSourceItems(c.Request.Context(), sourceID, req.Items, triggerMatch)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, sum)
}

func pollSubscriptionFeedsHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	sum, err := svc.PollAllSourceFeeds(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, sum)
}

func searchSubscriptionNowHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	rep, err := svc.SearchAndDispatchSubscription(c.Request.Context(), id, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, rep)
}

func watchSubscriptionSharesNowHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	rep, err := svc.RunPinnedShareWatch(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, rep)
}

func grabWantedNowHandler(c *gin.Context) {
	subID, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	wantedID, ok := parseUintParam(c, "wanted_id")
	if !ok {
		return
	}
	var req struct {
		CandidateID uint `json:"candidate_id"`
	}
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
			return
		}
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	rep, err := svc.GrabWantedItemNow(c.Request.Context(), subID, wantedID, req.CandidateID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, rep)
}

func reselectWantedHandler(c *gin.Context) {
	subID, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	wantedID, ok := parseUintParam(c, "wanted_id")
	if !ok {
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	detail, err := svc.ReselectWantedItem(subID, wantedID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscription": detail})
}

func pollOrganizingNowHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	rep, err := svc.PollOrganizingWanted(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, rep)
}

func pollPTAttemptsNowHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	rep, err := svc.PollPTAttempts(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, rep)
}

func listSubscriptionAttemptsHandler(c *gin.Context) {
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	items, err := store.Subscriptions.ListAttemptsBySubscription(store.DB, id, 50)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"attempts": items})
}

func listDownloaderTasksHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	cat := &serverDownloaderCatalog{cfg: cfg}
	targetID := strings.TrimSpace(c.Query("downloader_id"))
	category := strings.TrimSpace(c.Query("category"))

	downloaders := cat.ListActiveDownloaders()
	type downloaderTaskEntry struct {
		DownloaderID   string                   `json:"downloader_id"`
		DownloaderName string                   `json:"downloader_name"`
		Task           vfsplugin.DownloaderTask `json:"task"`
	}
	var all []downloaderTaskEntry
	var warnings []string

	for _, dl := range downloaders {
		if targetID != "" && !strings.EqualFold(dl.ID, targetID) && !strings.EqualFold(dl.Name, targetID) {
			continue
		}
		res, lErr := cat.ListTasks(c.Request.Context(), dl.ID, vfsplugin.DownloaderListRequest{Category: category})
		if lErr != nil {
			warnings = append(warnings, dl.Name+": "+lErr.Error())
			continue
		}
		if res != nil {
			for _, t := range res.Tasks {
				all = append(all, downloaderTaskEntry{
					DownloaderID:   dl.ID,
					DownloaderName: dl.Name,
					Task:           t,
				})
			}
		}
	}
	if all == nil {
		all = []downloaderTaskEntry{}
	}
	c.JSON(http.StatusOK, gin.H{"tasks": all, "warnings": warnings})
}

func getDownloaderStatusHandler(c *gin.Context) {
	instanceID := strings.TrimSpace(c.Param("instance_id"))
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	cat := &serverDownloaderCatalog{cfg: cfg}
	st, err := cat.GetStatus(c.Request.Context(), instanceID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, st)
}

func getDownloaderLandingHealthHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	checks := svc.CheckDownloaderLandingHealth()
	if checks == nil {
		checks = []subscription.LandingCheckResult{}
	}
	c.JSON(http.StatusOK, gin.H{"checks": checks})
}

func parseUintParam(c *gin.Context, name string) (uint, bool) {
	v, err := strconv.ParseUint(c.Param(name), 10, 64)
	if err != nil || v == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的 ID"})
		return 0, false
	}
	return uint(v), true
}
