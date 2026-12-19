package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/gin-gonic/gin"
)

func listOrganizerEpisodePlansHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EpisodePlans == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	planKey := strings.TrimSpace(c.Query("plan_key"))
	if planKey != "" {
		items, err := store.EpisodePlans.ListByPlanKey(store.DB, planKey)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		organizer.EnrichDownloadEpisodePlans(items)
		splitDetected := false
		splitReason := ""
		selectedCount := 0
		for _, it := range items {
			if it.Selected {
				selectedCount++
			}
			if it.SplitPackageDetected {
				splitDetected = true
				if splitReason == "" && it.SplitPackageReason != "" {
					splitReason = it.SplitPackageReason
				}
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"plan_key":               planKey,
			"items":                  items,
			"total_count":            len(items),
			"selected_count":         selectedCount,
			"split_package_detected": splitDetected,
			"split_package_reason":   splitReason,
		})
		return
	}

	subID64, _ := strconv.ParseUint(strings.TrimSpace(c.Query("subscription_id")), 10, 64)
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "30"))
	summaries, err := store.EpisodePlans.ListRecentSummaries(store.DB, uint(subID64), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"plans": summaries})
}

type previewOrganizerEpisodePlanRequest struct {
	PlanKey              string                           `json:"plan_key"`
	SubscriptionID       *uint                            `json:"subscription_id,omitempty"`
	AttemptID            *uint                            `json:"attempt_id,omitempty"`
	PipelineJobID        *uint                            `json:"pipeline_job_id,omitempty"`
	TMDBID               int                              `json:"tmdb_id"`
	MediaType            string                           `json:"media_type"`
	MediaTitle           string                           `json:"media_title"`
	SeasonHint           int                              `json:"season_hint"`
	SeasonEpisodes       map[int]int                      `json:"season_episodes,omitempty"`
	LibrarySeasonOffset  int                              `json:"library_season_offset,omitempty"`
	LibraryEpisodeOffset int                              `json:"library_episode_offset,omitempty"`
	Files                []organizer.EpisodePlanFileInput `json:"files"`
	Persist              bool                             `json:"persist"`
}

func previewOrganizerEpisodePlanHandler(c *gin.Context) {
	var req previewOrganizerEpisodePlanRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效: " + err.Error()})
		return
	}
	if len(req.Files) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "文件列表不能为空"})
		return
	}
	planKey := strings.TrimSpace(req.PlanKey)
	if planKey == "" {
		planKey = "preview:" + strconv.FormatInt(time.Now().UnixMilli(), 10)
	}

	seasonEpisodes := req.SeasonEpisodes
	if len(seasonEpisodes) == 0 && req.TMDBID > 0 && store != nil && store.DB != nil && store.Subscriptions != nil {
		if media, err := store.Subscriptions.GetMediaItemByTMDB(store.DB, firstNonEmpty(strings.ToLower(req.MediaType), "tv"), req.TMDBID); err == nil && media != nil {
			if seasons, sErr := store.Subscriptions.ListMediaSeasons(store.DB, media.ID); sErr == nil && len(seasons) > 0 {
				seasonEpisodes = make(map[int]int, len(seasons))
				for _, sc := range seasons {
					if sc.SeasonNumber > 0 && sc.EpisodeCount > 0 {
						seasonEpisodes[sc.SeasonNumber] = sc.EpisodeCount
					}
				}
			}
		}
	}

	result, err := organizer.BuildDownloadEpisodePlan(organizer.EpisodePlanBuildInput{
		PlanKey:              planKey,
		SubscriptionID:       req.SubscriptionID,
		AttemptID:            req.AttemptID,
		PipelineJobID:        req.PipelineJobID,
		TMDBID:               req.TMDBID,
		MediaType:            req.MediaType,
		MediaTitle:           req.MediaTitle,
		SeasonHint:           req.SeasonHint,
		SeasonEpisodes:       seasonEpisodes,
		LibrarySeasonOffset:  req.LibrarySeasonOffset,
		LibraryEpisodeOffset: req.LibraryEpisodeOffset,
		Files:                req.Files,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.Persist && store != nil && store.DB != nil && store.EpisodePlans != nil {
		if err := store.EpisodePlans.ReplaceForPlanKey(store.DB, planKey, result.Items); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "持久化整理计划失败: " + err.Error()})
			return
		}
		if saved, err := store.EpisodePlans.ListByPlanKey(store.DB, planKey); err == nil {
			organizer.EnrichDownloadEpisodePlans(saved)
			result.Items = saved
		}
		PublishServerEvent("downloads", map[string]any{"action": "episode_plan_saved", "plan_key": planKey})
	}

	c.JSON(http.StatusOK, result)
}

type patchOrganizerEpisodePlanRequest struct {
	Patches []database.EpisodePlanSelectionPatch `json:"patches"`
}

func patchOrganizerEpisodePlanHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EpisodePlans == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	planKey := strings.TrimSpace(c.Param("plan_key"))
	if planKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 plan_key"})
		return
	}
	var req patchOrganizerEpisodePlanRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效: " + err.Error()})
		return
	}
	updated, err := store.EpisodePlans.BatchUpdateSelection(store.DB, planKey, req.Patches)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	organizer.EnrichDownloadEpisodePlans(updated)
	PublishServerEvent("downloads", map[string]any{"action": "episode_plan_updated", "plan_key": planKey})
	c.JSON(http.StatusOK, gin.H{
		"plan_key": planKey,
		"items":    updated,
	})
}

func deleteOrganizerEpisodePlanHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EpisodePlans == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	planKey := strings.TrimSpace(c.Param("plan_key"))
	if planKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 plan_key"})
		return
	}
	if err := store.EpisodePlans.DeleteByPlanKey(store.DB, planKey); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	PublishServerEvent("downloads", map[string]any{"action": "episode_plan_deleted", "plan_key": planKey})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func listSubscriptionClaimsHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EpisodeClaims == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	subID64, _ := strconv.ParseUint(strings.TrimSpace(c.Query("subscription_id")), 10, 64)
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "200"))
	claims, err := store.EpisodeClaims.ListActive(store.DB, uint(subID64), time.Now().UTC(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"claims": claims, "total": len(claims)})
}

func releaseSubscriptionClaimHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EpisodeClaims == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	id64, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id64 == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的抢占锁 ID"})
		return
	}
	if err := store.EpisodeClaims.ReleaseByIDs(store.DB, []uint{uint(id64)}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	PublishServerEvent("subscriptions", map[string]any{"action": "episode_claim_released", "claim_id": id64})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func getSubscriptionScheduleReschedulesHandler(c *gin.Context) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	rescheduled, movies, err := svc.ListScheduleReschedules(limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"rescheduled":     rescheduled,
		"movie_schedules": movies,
	})
}
