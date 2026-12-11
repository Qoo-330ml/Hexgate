package server

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/gin-gonic/gin"
)

var embyShadowMu sync.Mutex

const embyShadowSyncStateName = "emby_shadow_episodes"
const embyShadowIncrementalLookback = 24 * time.Hour
const embyShadowSyncTimeout = 15 * time.Minute

type embyShadowSyncResult struct {
	Total int  `json:"total"`
	Saved int  `json:"saved"`
	Stale int  `json:"stale"`
	Full  bool `json:"full"`
}

type embyEpisodeStatusResponse struct {
	TMDBID          int    `json:"tmdb_id"`
	SeasonNumber    int    `json:"season_number"`
	EpisodeCount    int    `json:"episode_count"`
	LibraryEpisodes []int  `json:"library_episodes"`
	ShadowUpdatedAt string `json:"shadow_updated_at,omitempty"`
}

func syncEmbyShadow(ctx context.Context, full bool) (embyShadowSyncResult, error) {
	result := embyShadowSyncResult{Full: full}
	if store == nil || store.DB == nil {
		return result, fmt.Errorf("数据库未初始化")
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		return result, err
	}
	client := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey)
	if !client.Configured() {
		return result, fmt.Errorf("Emby 未配置")
	}
	var lastSynced *time.Time
	if !full {
		var err error
		lastSynced, err = store.EmbyShadowEpisodes.LastSynced(store.DB, embyShadowSyncStateName)
		if err != nil {
			return result, err
		}
		existingCount, err := store.EmbyShadowEpisodes.Count(store.DB)
		if err != nil {
			return result, err
		}
		if existingCount == 0 {
			lastSynced = nil
			result.Full = true
		} else if lastSynced != nil {
			lookback := lastSynced.Add(-embyShadowIncrementalLookback)
			lastSynced = &lookback
		}
	}
	items, err := client.TVEpisodesForShadow(ctx, lastSynced)
	if err != nil {
		return result, err
	}
	now := time.Now()
	episodes := make([]database.EmbyShadowEpisode, 0, len(items))
	seriesTMDB := make(map[string]int)
	for _, item := range items {
		tmdbID := embyEpisodeTMDBID(item, client, seriesTMDB, ctx)
		if tmdbID <= 0 {
			continue
		}
		episodes = append(episodes, database.EmbyShadowEpisode{
			ItemID:            item.ID,
			SeriesID:          item.SeriesID,
			SeriesName:        item.SeriesName,
			TMDBID:            tmdbID,
			SeasonNumber:      item.ParentIndexNumber,
			EpisodeNumber:     item.IndexNumber,
			Path:              item.Path,
			EmbyDateCreated:   item.DateCreated,
			EmbyDateLastSaved: item.DateLastSaved,
			SeenAt:            now,
		})
	}
	result.Total = len(items)
	episodes = dedupeEmbyShadowEpisodes(episodes)
	existingKeys, err := store.EmbyShadowEpisodes.FindExistingKeys(store.DB, episodes)
	if err != nil {
		return result, err
	}
	newCount := 0
	for _, ep := range episodes {
		key := fmt.Sprintf("%d-%d-%d", ep.TMDBID, ep.SeasonNumber, ep.EpisodeNumber)
		if !existingKeys[key] {
			newCount++
		}
	}
	result.Saved = newCount
	if err := store.EmbyShadowEpisodes.UpsertBatch(store.DB, episodes); err != nil {
		return result, err
	}
	if err := store.EmbyShadowEpisodes.SetLastSynced(store.DB, embyShadowSyncStateName, now); err != nil {
		return result, err
	}
	if result.Full {
		deleted, err := store.EmbyShadowEpisodes.DeleteStale(store.DB, now.Add(-24*time.Hour))
		if err != nil {
			return result, err
		}
		result.Stale = int(deleted)
	}
	return result, nil
}

// embyShadowEpisodeCount 统计 Emby 影子库中该剧（可限定季）已入库的集数。
func embyShadowEpisodeCount(tmdbID, seasonNumber int) int {
	if tmdbID <= 0 || store == nil || store.DB == nil {
		return 0
	}
	episodes, err := store.EmbyShadowEpisodes.ListEpisodes(store.DB, tmdbID, seasonNumber)
	if err != nil {
		return 0
	}
	seen := map[int]bool{}
	for _, ep := range episodes {
		if ep.EpisodeNumber > 0 {
			seen[ep.EpisodeNumber] = true
		}
	}
	return len(seen)
}

// tvLibraryCoverage describes how much of a TV season is already in Emby shadow.
// Complete is true only when Total is known and every episode in [Start, Total] is present.
type tvLibraryCoverage struct {
	Season   int
	Start    int
	Total    int
	Have     []int
	Complete bool
}

func loadTVLibraryCoverage(ctx context.Context, tmdbID, seasonNumber, startEpisodeNumber, totalEpisodeCount int) (tvLibraryCoverage, error) {
	cov := tvLibraryCoverage{
		Season: seasonNumber,
		Start:  startEpisodeNumber,
		Total:  totalEpisodeCount,
	}
	if cov.Start < 1 {
		cov.Start = 1
	}
	if tmdbID <= 0 || store == nil || store.DB == nil {
		return cov, nil
	}
	episodes, err := store.EmbyShadowEpisodes.ListEpisodes(store.DB, tmdbID, seasonNumber)
	if err != nil {
		return cov, err
	}
	seen := map[int]bool{}
	for _, ep := range episodes {
		if ep.EpisodeNumber > 0 {
			seen[ep.EpisodeNumber] = true
		}
	}
	have := make([]int, 0, len(seen))
	for number := range seen {
		have = append(have, number)
	}
	sort.Ints(have)
	cov.Have = have
	if cov.Total <= 0 {
		return cov, nil
	}
	for ep := cov.Start; ep <= cov.Total; ep++ {
		if !seen[ep] {
			return cov, nil
		}
	}
	cov.Complete = true
	return cov, nil
}

func movieInEmbyLibrary(ctx context.Context, tmdbID int) (bool, error) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		return false, err
	}
	client := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey)
	if !client.Configured() {
		return false, nil
	}
	return client.MovieExistsByTMDBID(ctx, tmdbID)
}

func triggerEmbyShadowSync(c *gin.Context) {
	if !embyShadowMu.TryLock() {
		c.JSON(409, gin.H{"error": "Emby 影子库同步已在运行"})
		return
	}
	defer embyShadowMu.Unlock()
	ctx, cancel := context.WithTimeout(c.Request.Context(), embyShadowSyncTimeout)
	defer cancel()
	result, err := syncEmbyShadow(ctx, true)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	hexlog.New("success", "emby", "emby.shadow_sync").
		Narrative("Emby 影子库手动全量同步完成：扫描 %d 集，新增入库 %d 集，清理过期 %d 集", result.Total, result.Saved, result.Stale).
		Metric("扫描", fmt.Sprintf("%d 集", result.Total)).
		Metric("新增", fmt.Sprintf("%d 集", result.Saved), "good").
		Metric("清理", fmt.Sprintf("%d 集", result.Stale)).
		Group("同步", hexlog.F("模式", "全量"), hexlog.F("触发", "手动")).
		Data("total", result.Total).
		Data("saved", result.Saved).
		Data("stale", result.Stale).
		Emit(store)
	c.JSON(200, gin.H{"result": result})
}

func runEmbyShadowSync(reason string, full bool) {
	if !embyShadowMu.TryLock() {
		hexlog.New("info", "emby", "emby.shadow_sync_skipped").
			Narrative("已跳过本次 Emby 影子库同步（触发：%s），当前已有同步任务正在运行", firstNonEmpty(reason, "未知")).
			Group("同步", hexlog.F("触发", firstNonEmpty(reason, "未知"))).
			Emit(store)
		return
	}
	defer embyShadowMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), embyShadowSyncTimeout)
	defer cancel()
	result, err := syncEmbyShadow(ctx, full)
	if err != nil {
		mode := "增量"
		if full {
			mode = "全量"
		}
		hexlog.New("warn", "emby", "emby.shadow_sync_failed").
			Narrative("Emby 影子库%s同步失败（触发：%s）", mode, firstNonEmpty(reason, "未知")).
			Group("同步", hexlog.F("模式", mode), hexlog.F("触发", firstNonEmpty(reason, "未知"))).
			Error(err).
			Emit(store)
		return
	}
	mode := "增量"
	if result.Full {
		mode = "全量"
	}
	hexlog.New("success", "emby", "emby.shadow_sync").
		Narrative("Emby 影子库%s同步完成（%s）：扫描 %d 集，新增入库 %d 集，清理过期 %d 集", mode, firstNonEmpty(reason, "自动"), result.Total, result.Saved, result.Stale).
		Metric("扫描", fmt.Sprintf("%d 集", result.Total)).
		Metric("新增", fmt.Sprintf("%d 集", result.Saved), "good").
		Metric("清理", fmt.Sprintf("%d 集", result.Stale)).
		Group("同步", hexlog.F("模式", mode), hexlog.F("触发", firstNonEmpty(reason, "自动"))).
		Data("total", result.Total).
		Data("saved", result.Saved).
		Data("stale", result.Stale).
		Emit(store)
}

func embyEpisodeTMDBID(item emby.EpisodeLibraryItem, client *emby.Client, seriesTMDB map[string]int, ctx context.Context) int {
	seriesID := strings.TrimSpace(item.SeriesID)
	if seriesID == "" || client == nil {
		return 0
	}
	if id, ok := seriesTMDB[seriesID]; ok {
		return id
	}
	seriesTMDB[seriesID] = 0
	series, err := client.ItemProviderIDs(ctx, seriesID)
	if err != nil {
		return 0
	}
	id := embyProviderTMDBID(series.ProviderIDs)
	seriesTMDB[seriesID] = id
	return id
}

func dedupeEmbyShadowEpisodes(episodes []database.EmbyShadowEpisode) []database.EmbyShadowEpisode {
	type episodeKey struct {
		tmdbID  int
		season  int
		episode int
	}
	seen := make(map[episodeKey]int, len(episodes))
	deduped := make([]database.EmbyShadowEpisode, 0, len(episodes))
	for _, ep := range episodes {
		key := episodeKey{tmdbID: ep.TMDBID, season: ep.SeasonNumber, episode: ep.EpisodeNumber}
		if index, ok := seen[key]; ok {
			deduped[index] = ep
			continue
		}
		seen[key] = len(deduped)
		deduped = append(deduped, ep)
	}
	return deduped
}

func embyProviderTMDBID(providerIDs map[string]string) int {
	for key, value := range providerIDs {
		if !strings.EqualFold(key, "Tmdb") && !strings.EqualFold(key, "TMDB") {
			continue
		}
		id, _ := strconv.Atoi(strings.TrimSpace(value))
		return id
	}
	return 0
}
