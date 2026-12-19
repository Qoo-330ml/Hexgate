package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/mediasegments"
)

var (
	embyMediaSegmentsRe      = regexp.MustCompile(`(?i)^/(?:emby/)?MediaSegments/([^/?]+)$`)
	embyItemMediaSegmentsRe  = regexp.MustCompile(`(?i)^/(?:emby/)?Items/([^/?]+)/MediaSegments$`)
	embyShowEpisodesRe       = regexp.MustCompile(`(?i)^/(?:emby/)?Shows/([^/]+)/Episodes$`)
	embyShowNextUpRe         = regexp.MustCompile(`(?i)^/(?:emby/)?Shows/NextUp$`)
	embyUserResumeItemsRe    = regexp.MustCompile(`(?i)^/(?:emby/)?Users/([^/]+)/Items/Resume$`)
	embyUserItemsListRe      = regexp.MustCompile(`(?i)^/(?:emby/)?(?:Users/([^/]+)/)?Items$`)
	segmentMetaCacheEntryTTL = 15 * time.Minute
	seriesMetaCacheEntryTTL  = 30 * time.Minute
	inlineSegmentFetchBudget = 2500 * time.Millisecond
)

type segmentMetaCacheEntry struct {
	meta      mediasegments.ItemMeta
	expiresAt time.Time
}

type seriesProviderCacheEntry struct {
	seriesName string
	imdbID     string
	tmdbID     int
	tvdbID     int
	expiresAt  time.Time
}

func matchEmbyMediaSegmentsRequest(path string) (string, bool) {
	if m := embyMediaSegmentsRe.FindStringSubmatch(path); m != nil {
		return strings.TrimSpace(m[1]), true
	}
	if m := embyItemMediaSegmentsRe.FindStringSubmatch(path); m != nil {
		return strings.TrimSpace(m[1]), true
	}
	return "", false
}

// matchEmbyEpisodeListRequest 匹配 Emby 客户端获取剧集列表、下一集、继续观看与批量条目详情的接口，
// 这些接口往往直接携带 Chapters 给播放器用于起播和连播下一集。
func matchEmbyEpisodeListRequest(req *http.Request) bool {
	if req == nil || req.Method != http.MethodGet {
		return false
	}
	path := req.URL.Path
	if embyShowEpisodesRe.MatchString(path) || embyShowNextUpRe.MatchString(path) || embyUserResumeItemsRe.MatchString(path) {
		return true
	}
	if embyUserItemsListRe.MatchString(path) {
		q := req.URL.Query()
		if strings.TrimSpace(queryGetIgnoreCase(q, "Ids")) != "" {
			return true
		}
		if strings.Contains(strings.ToLower(queryGetIgnoreCase(q, "IncludeItemTypes")), "episode") {
			return true
		}
		if strings.Contains(strings.ToLower(queryGetIgnoreCase(q, "Fields")), "chapters") {
			return true
		}
	}
	return false
}

func queryGetIgnoreCase(q neturl.Values, key string) string {
	if v := q.Get(key); v != "" {
		return v
	}
	for k, vals := range q {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func (r *Redir302) getMediaSegmentsEnabled() bool {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.MediaSegmentsEnabled == nil || *r.MediaSegmentsEnabled
}

func (r *Redir302) getMediaSegmentsMergeChapters() bool {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.MediaSegmentsMergeChapters
}

func (r *Redir302) getMediaSegmentsConfig() *gcfg.EmbyMediaSegmentsConfig {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	if r.mediaSegmentsCfg == nil {
		return nil
	}
	cp := *r.mediaSegmentsCfg
	return &cp
}

func (r *Redir302) getSystemProxy() string {
	r.stateMu.RLock()
	defer r.stateMu.RUnlock()
	return r.systemProxy
}

func (r *Redir302) handleEmbyMediaSegments(w http.ResponseWriter, req *http.Request, itemID string) error {
	upstreamItems := r.fetchUpstreamMediaSegments(req.Context(), req)
	meta := r.resolveSegmentItemMeta(req.Context(), itemID)
	resolved := mediasegments.ResolveForItem(r.store, meta, upstreamItems, time.Now())

	if resolved.NeedsBackfill && r.store != nil && r.store.DB != nil && r.store.MediaSegments != nil {
		if r.fetchSegmentsSyncForColdCache(req.Context(), meta, "playback", 100) {
			resolved = mediasegments.ResolveForItem(r.store, meta, upstreamItems, time.Now())
		}
	}

	respPayload := mediasegments.EmbySegmentsResponse{
		Items:            resolved.EmbyItems,
		TotalRecordCount: len(resolved.EmbyItems),
	}
	if respPayload.Items == nil {
		respPayload.Items = []mediasegments.EmbySegmentItem{}
	}
	body, err := json.Marshal(respPayload)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Hexgate-Segments", resolved.SourceTag)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return nil
}

// fetchSegmentsSyncForColdCache 在冷缓存首播/首开详情页时尝试在短预算（2.5s）内直接拉取并落库，
// 使客户端在首次请求即拿到跳过标记；若超时或发生临时错误，则无缝回退至后台回填队列。
// 当未加载外部源配置（如无配置文件的单元测试环境）时直接入队异步回填，避免发起外网请求。
func (r *Redir302) fetchSegmentsSyncForColdCache(ctx context.Context, meta mediasegments.ItemMeta, reason string, priority int) bool {
	if r.store == nil || r.store.DB == nil || r.store.MediaSegments == nil || !meta.CanFetchExternal() {
		return false
	}
	segCfg := r.getMediaSegmentsConfig()
	if segCfg == nil || !segCfg.IsEnabled() {
		go r.enqueueSegmentBackfillAsync(meta, reason, priority)
		return false
	}

	v, _, _ := r.segmentFetchGroup.Do(meta.ItemID, func() (any, error) {
		subCtx, cancel := context.WithTimeout(ctx, inlineSegmentFetchBudget)
		defer cancel()

		var fetcher *mediasegments.Fetcher
		if r.segmentHTTPClient != nil {
			fetcher = mediasegments.NewFetcher(*segCfg, r.store, r.segmentHTTPClient)
		} else {
			fetcher = mediasegments.NewFetcherWithProxy(*segCfg, r.store, r.getSystemProxy(), inlineSegmentFetchBudget)
		}

		res := fetcher.FetchEpisodeSegments(subCtx, meta)
		now := time.Now()
		saved, wroteMissing := mediasegments.PersistFetchResult(r.store, meta, res, now)
		if saved {
			return true, nil
		}
		if wroteMissing {
			return false, nil
		}
		// 超时、网络波动或熔断时入队，由 hexgate-server 后台重试
		r.enqueueSegmentBackfillAsync(meta, reason, priority)
		return false, nil
	})
	saved, _ := v.(bool)
	return saved
}

func (r *Redir302) fetchUpstreamMediaSegments(ctx context.Context, req *http.Request) []mediasegments.EmbySegmentItem {
	embyURL := r.getEmbyURL()
	if embyURL == "" {
		return nil
	}
	upstreamURL, err := neturl.Parse(strings.TrimRight(embyURL, "/") + req.URL.RequestURI())
	if err != nil {
		return nil
	}
	subCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	proxyReq, err := http.NewRequestWithContext(subCtx, http.MethodGet, upstreamURL.String(), nil)
	if err != nil {
		return nil
	}
	proxyReq.Header = req.Header.Clone()
	proxyReq.Header.Del("Accept-Encoding")
	r.applyForwardedClientHeaders(proxyReq.Header, req)
	proxyReq.Host = upstreamURL.Host

	resp, err := embyAPIHTTPClient.Do(proxyReq)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil || len(body) == 0 {
		return nil
	}
	var parsed mediasegments.EmbySegmentsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}
	return parsed.Items
}

func (r *Redir302) resolveSegmentItemMeta(ctx context.Context, itemID string) mediasegments.ItemMeta {
	itemID = strings.TrimSpace(itemID)
	base := mediasegments.ItemMeta{ItemID: itemID}
	if itemID == "" {
		return base
	}
	now := time.Now()
	if raw, ok := r.segmentItemMetaCache.Load(itemID); ok {
		if entry, ok := raw.(segmentMetaCacheEntry); ok && now.Before(entry.expiresAt) {
			return entry.meta
		}
		r.segmentItemMetaCache.Delete(itemID)
	}

	embyURL := r.getEmbyURL()
	apiKey := r.getEmbyAPIKey()
	if embyURL == "" || apiKey == "" {
		return base
	}

	v, _, _ := r.segmentMetaGroup.Do(itemID, func() (any, error) {
		subCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		meta := r.fetchSegmentItemMetaFromEmby(subCtx, embyURL, apiKey, itemID)
		r.segmentItemMetaCache.Store(itemID, segmentMetaCacheEntry{
			meta:      meta,
			expiresAt: time.Now().Add(segmentMetaCacheEntryTTL),
		})
		return meta, nil
	})
	if meta, ok := v.(mediasegments.ItemMeta); ok {
		return meta
	}
	return base
}

func (r *Redir302) fetchSegmentItemMetaFromEmby(ctx context.Context, embyURL, apiKey, itemID string) mediasegments.ItemMeta {
	meta := mediasegments.ItemMeta{ItemID: itemID}
	queryURL := fmt.Sprintf("%s/emby/Items?Ids=%s&Fields=ProviderIds,SeriesId,SeriesName,ParentIndexNumber,IndexNumber,RunTimeTicks&api_key=%s",
		strings.TrimRight(embyURL, "/"),
		neturl.QueryEscape(itemID),
		neturl.QueryEscape(apiKey),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, queryURL, nil)
	if err != nil {
		return meta
	}
	req.Header.Set("X-Emby-Token", apiKey)
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		return meta
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return meta
	}
	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		return meta
	}
	var raw struct {
		Items []struct {
			ID                string            `json:"Id"`
			Type              string            `json:"Type"`
			Name              string            `json:"Name"`
			SeriesID          string            `json:"SeriesId"`
			SeriesName        string            `json:"SeriesName"`
			ParentIndexNumber int               `json:"ParentIndexNumber"`
			IndexNumber       int               `json:"IndexNumber"`
			RunTimeTicks      int64             `json:"RunTimeTicks"`
			ProviderIds       map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || len(raw.Items) == 0 {
		return meta
	}
	it := raw.Items[0]
	meta.ItemType = strings.TrimSpace(it.Type)
	meta.EpisodeName = strings.TrimSpace(it.Name)
	meta.SeriesID = strings.TrimSpace(it.SeriesID)
	meta.SeriesName = strings.TrimSpace(it.SeriesName)
	meta.SeasonNumber = it.ParentIndexNumber
	meta.EpisodeNumber = it.IndexNumber
	meta.RunTimeMs = it.RunTimeTicks / mediasegments.TicksPerMillisecond
	meta.IMDBID = mediasegments.NormalizeIMDBID(lookupProviderIgnoreCase(it.ProviderIds, "Imdb"))
	meta.TMDBID = parsePositiveInt(lookupProviderIgnoreCase(it.ProviderIds, "Tmdb"))
	meta.TVDBID = parsePositiveInt(lookupProviderIgnoreCase(it.ProviderIds, "Tvdb"))

	// Episode 在 Emby 中往往携带单集级 IMDb/TMDB ID，必须始终查询父 Series 并优先采用剧集级 ID
	if strings.EqualFold(meta.ItemType, "Episode") && meta.SeriesID != "" {
		r.applySeriesProviderIDs(ctx, embyURL, apiKey, &meta)
	}
	meta.SeriesKey = meta.CanonicalSeriesKey()
	return meta
}

func (r *Redir302) applySeriesProviderIDs(ctx context.Context, embyURL, apiKey string, meta *mediasegments.ItemMeta) {
	if meta == nil || meta.SeriesID == "" {
		return
	}
	entry, ok := r.resolveSeriesProviderIDs(ctx, embyURL, apiKey, meta.SeriesID)
	if !ok {
		return
	}
	if meta.SeriesName == "" && entry.seriesName != "" {
		meta.SeriesName = entry.seriesName
	}
	if entry.imdbID != "" {
		meta.IMDBID = entry.imdbID
	}
	if entry.tmdbID > 0 {
		meta.TMDBID = entry.tmdbID
	}
	if entry.tvdbID > 0 {
		meta.TVDBID = entry.tvdbID
	}
}

func (r *Redir302) resolveSeriesProviderIDs(ctx context.Context, embyURL, apiKey, seriesID string) (seriesProviderCacheEntry, bool) {
	seriesID = strings.TrimSpace(seriesID)
	if seriesID == "" || embyURL == "" || apiKey == "" {
		return seriesProviderCacheEntry{}, false
	}
	now := time.Now()
	if raw, ok := r.seriesMetaCache.Load(seriesID); ok {
		if entry, ok := raw.(seriesProviderCacheEntry); ok && now.Before(entry.expiresAt) {
			return entry, true
		}
		r.seriesMetaCache.Delete(seriesID)
	}

	v, _, _ := r.seriesMetaGroup.Do(seriesID, func() (any, error) {
		subCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		entry, ok := fetchSeriesProviderIDsFromEmby(subCtx, embyURL, apiKey, seriesID)
		if !ok {
			return seriesProviderCacheEntry{}, fmt.Errorf("series lookup empty")
		}
		entry.expiresAt = time.Now().Add(seriesMetaCacheEntryTTL)
		r.seriesMetaCache.Store(seriesID, entry)
		return entry, nil
	})
	if entry, ok := v.(seriesProviderCacheEntry); ok && (entry.imdbID != "" || entry.tmdbID > 0 || entry.tvdbID > 0 || entry.seriesName != "") {
		return entry, true
	}
	return seriesProviderCacheEntry{}, false
}

func fetchSeriesProviderIDsFromEmby(ctx context.Context, embyURL, apiKey, seriesID string) (seriesProviderCacheEntry, bool) {
	queryURL := fmt.Sprintf("%s/emby/Items?Ids=%s&Fields=ProviderIds&api_key=%s",
		strings.TrimRight(embyURL, "/"),
		neturl.QueryEscape(seriesID),
		neturl.QueryEscape(apiKey),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, queryURL, nil)
	if err != nil {
		return seriesProviderCacheEntry{}, false
	}
	req.Header.Set("X-Emby-Token", apiKey)
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		return seriesProviderCacheEntry{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return seriesProviderCacheEntry{}, false
	}
	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		return seriesProviderCacheEntry{}, false
	}
	var raw struct {
		Items []struct {
			Name        string            `json:"Name"`
			ProviderIds map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || len(raw.Items) == 0 {
		return seriesProviderCacheEntry{}, false
	}
	return seriesProviderCacheEntry{
		seriesName: strings.TrimSpace(raw.Items[0].Name),
		imdbID:     mediasegments.NormalizeIMDBID(lookupProviderIgnoreCase(raw.Items[0].ProviderIds, "Imdb")),
		tmdbID:     parsePositiveInt(lookupProviderIgnoreCase(raw.Items[0].ProviderIds, "Tmdb")),
		tvdbID:     parsePositiveInt(lookupProviderIgnoreCase(raw.Items[0].ProviderIds, "Tvdb")),
	}, true
}

// itemMetaFromEmbyHead 直接从轻量 EmbyItemHead 构造 ItemMeta，并结合缓存的父 Series ProviderIds，
// 避免将整条 Emby BaseItemDto 反序列化为 map[string]any。
func (r *Redir302) itemMetaFromEmbyHead(ctx context.Context, head mediasegments.EmbyItemHead, fallbackItemID string) (mediasegments.ItemMeta, bool) {
	itemID := firstNonEmptyString(strings.TrimSpace(head.ID), fallbackItemID)
	itemType := strings.TrimSpace(head.Type)
	if itemType != "" && !strings.EqualFold(itemType, "Episode") {
		return mediasegments.ItemMeta{ItemID: itemID, ItemType: itemType}, false
	}
	meta := mediasegments.ItemMeta{
		ItemID:        itemID,
		ItemType:      itemType,
		EpisodeName:   strings.TrimSpace(head.Name),
		SeriesID:      strings.TrimSpace(head.SeriesID),
		SeriesName:    strings.TrimSpace(head.SeriesName),
		SeasonNumber:  head.ParentIndexNumber,
		EpisodeNumber: head.IndexNumber,
		RunTimeMs:     head.RunTimeTicks / mediasegments.TicksPerMillisecond,
	}
	if len(head.ProviderIds) > 0 {
		meta.IMDBID = mediasegments.NormalizeIMDBID(lookupProviderIgnoreCase(head.ProviderIds, "Imdb"))
		meta.TMDBID = parsePositiveInt(lookupProviderIgnoreCase(head.ProviderIds, "Tmdb"))
		meta.TVDBID = parsePositiveInt(lookupProviderIgnoreCase(head.ProviderIds, "Tvdb"))
	}
	if meta.SeriesID != "" {
		r.applySeriesProviderIDs(ctx, r.getEmbyURL(), r.getEmbyAPIKey(), &meta)
	}
	meta.SeriesKey = meta.CanonicalSeriesKey()
	complete := strings.EqualFold(meta.ItemType, "Episode") && meta.SeriesID != "" && meta.SeasonNumber > 0 && meta.EpisodeNumber > 0
	return meta, complete
}

// itemMetaFromEmbyMap 直接从已拉取的 Emby BaseItemDto JSON 构造 ItemMeta，并结合缓存的父 Series ProviderIds。
func (r *Redir302) itemMetaFromEmbyMap(ctx context.Context, item map[string]any, fallbackItemID string) (mediasegments.ItemMeta, bool) {
	itemID := firstNonEmptyString(jsonStringField(item, "Id"), fallbackItemID)
	itemType := jsonStringField(item, "Type")
	if itemType != "" && !strings.EqualFold(itemType, "Episode") {
		return mediasegments.ItemMeta{ItemID: itemID, ItemType: itemType}, false
	}
	meta := mediasegments.ItemMeta{
		ItemID:        itemID,
		ItemType:      itemType,
		EpisodeName:   jsonStringField(item, "Name"),
		SeriesID:      jsonStringField(item, "SeriesId"),
		SeriesName:    jsonStringField(item, "SeriesName"),
		SeasonNumber:  jsonIntField(item, "ParentIndexNumber"),
		EpisodeNumber: jsonIntField(item, "IndexNumber"),
		RunTimeMs:     jsonInt64Field(item, "RunTimeTicks") / mediasegments.TicksPerMillisecond,
	}
	if pids, ok := item["ProviderIds"].(map[string]any); ok {
		meta.IMDBID = mediasegments.NormalizeIMDBID(lookupAnyProviderIgnoreCase(pids, "Imdb"))
		meta.TMDBID = parsePositiveInt(lookupAnyProviderIgnoreCase(pids, "Tmdb"))
		meta.TVDBID = parsePositiveInt(lookupAnyProviderIgnoreCase(pids, "Tvdb"))
	}
	if meta.SeriesID != "" {
		r.applySeriesProviderIDs(ctx, r.getEmbyURL(), r.getEmbyAPIKey(), &meta)
	}
	meta.SeriesKey = meta.CanonicalSeriesKey()
	complete := strings.EqualFold(meta.ItemType, "Episode") && meta.SeriesID != "" && meta.SeasonNumber > 0 && meta.EpisodeNumber > 0
	return meta, complete
}

func (r *Redir302) enqueueDetailViewSegmentBackfill(itemID string) {
	if r.store == nil || r.store.DB == nil || r.store.MediaSegments == nil || strings.TrimSpace(itemID) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		meta := r.resolveSegmentItemMeta(ctx, itemID)
		if !strings.EqualFold(meta.ItemType, "Episode") || !meta.CanFetchExternal() {
			return
		}
		resolved := mediasegments.ResolveForItem(r.store, meta, nil, time.Now())
		if resolved.NeedsBackfill {
			r.enqueueSegmentBackfillAsync(meta, "detail_view", 60)
		}
	}()
}

// enqueuePlaybackSegmentBackfill 在 PlaybackInfo 命中后异步检查并补齐剧集分段，覆盖从首页直点播放跳过详情页的场景。
func (r *Redir302) enqueuePlaybackSegmentBackfill(itemID string) {
	if r.store == nil || r.store.DB == nil || r.store.MediaSegments == nil || strings.TrimSpace(itemID) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		meta := r.resolveSegmentItemMeta(ctx, itemID)
		if !strings.EqualFold(meta.ItemType, "Episode") || !meta.CanFetchExternal() {
			return
		}
		resolved := mediasegments.ResolveForItem(r.store, meta, nil, time.Now())
		if resolved.NeedsBackfill {
			r.fetchSegmentsSyncForColdCache(ctx, meta, "playback", 100)
		}
	}()
}

func (r *Redir302) enqueueSegmentBackfillAsync(meta mediasegments.ItemMeta, reason string, priority int) {
	if r.store == nil || r.store.DB == nil || r.store.MediaSegments == nil {
		return
	}
	err := r.store.MediaSegments.EnqueueBackfill(r.store.DB, &database.SegmentBackfillQueue{
		ItemID:        meta.ItemID,
		SeriesID:      meta.SeriesID,
		SeriesKey:     meta.CanonicalSeriesKey(),
		SeriesName:    meta.SeriesName,
		EpisodeName:   meta.EpisodeName,
		IMDBID:        meta.IMDBID,
		TMDBID:        meta.TMDBID,
		SeasonNumber:  meta.SeasonNumber,
		EpisodeNumber: meta.EpisodeNumber,
		Reason:        reason,
		Priority:      priority,
		Status:        "pending",
		NextRetryAt:   time.Now(),
	}, false)
	if err != nil && r.logger != nil {
		r.logger.Debug("入队片头片尾回填失败", zap.String("item", meta.ItemID), zap.Error(err))
	}
}

// proxyEmbyDetailWithChapters 在 Emby 单集详情 JSON 的 Chapters 字段注入跳过标记（IntroStart/IntroEnd/CreditsStart），
// 并在冷缓存时执行短超时同步拉取，确保客户端首次打开即可生效。
func (r *Redir302) proxyEmbyDetailWithChapters(w http.ResponseWriter, req *http.Request, itemID string) (bool, error) {
	embyURL := r.getEmbyURL()
	if embyURL == "" || r.store == nil || r.store.DB == nil || r.store.MediaSegments == nil {
		return false, nil
	}
	upstreamURL, err := neturl.Parse(strings.TrimRight(embyURL, "/") + req.URL.RequestURI())
	if err != nil {
		return false, nil
	}
	proxyReq, err := http.NewRequestWithContext(req.Context(), req.Method, upstreamURL.String(), nil)
	if err != nil {
		return false, nil
	}
	proxyReq.Header = req.Header.Clone()
	proxyReq.Header.Del("Accept-Encoding")
	// 去除条件缓存请求头，防止客户端在回填完成后仍命中 Emby 304 Not Modified 而跳过 Chapters 注入
	proxyReq.Header.Del("If-None-Match")
	proxyReq.Header.Del("If-Modified-Since")
	r.applyForwardedClientHeaders(proxyReq.Header, req)
	proxyReq.Host = upstreamURL.Host

	resp, err := embyAPIHTTPClient.Do(proxyReq)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		return false, nil
	}
	if resp.StatusCode == http.StatusOK && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json") {
		if head, ok := mediasegments.ParseEmbyItemHead(body); ok {
			itemType := strings.TrimSpace(head.Type)
			if itemType == "" || strings.EqualFold(itemType, "Episode") {
				meta, complete := r.itemMetaFromEmbyHead(req.Context(), head, itemID)
				if !complete {
					meta = r.resolveSegmentItemMeta(req.Context(), itemID)
				}
				if meta.ItemType == "" || strings.EqualFold(meta.ItemType, "Episode") {
					resolved := mediasegments.ResolveForItem(r.store, meta, nil, time.Now())
					if resolved.NeedsBackfill {
						if r.fetchSegmentsSyncForColdCache(req.Context(), meta, "detail_view", 80) {
							resolved = mediasegments.ResolveForItem(r.store, meta, nil, time.Now())
						}
					}
					if len(resolved.Segments) > 0 {
						if merged, changed := mediasegments.MergeChaptersJSON(body, resolved.Segments); changed {
							body = merged
							resp.Header.Del("Content-Encoding")
							resp.Header.Del("ETag")
							resp.Header.Del("Last-Modified")
							resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
							resp.Header.Set("X-Hexgate-Chapters-Merged", "1")
						}
					}
				}
			}
		}
	}

	for k, vals := range resp.Header {
		if hopByHopHeaders[k] {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return true, nil
}

// proxyEmbyItemsListWithChapters 为 /Shows/{id}/Episodes、/Shows/NextUp、/Users/{u}/Items/Resume 与 /Items?Ids=...
// 响应中的每个 Episode 注入本地缓存/手工季标 Chapters，并异步预热未命中的剧集。
func (r *Redir302) proxyEmbyItemsListWithChapters(w http.ResponseWriter, req *http.Request) (bool, error) {
	embyURL := r.getEmbyURL()
	if embyURL == "" || r.store == nil || r.store.DB == nil || r.store.MediaSegments == nil {
		return false, nil
	}
	upstreamURL, err := neturl.Parse(strings.TrimRight(embyURL, "/") + req.URL.RequestURI())
	if err != nil {
		return false, nil
	}
	proxyReq, err := http.NewRequestWithContext(req.Context(), req.Method, upstreamURL.String(), nil)
	if err != nil {
		return false, nil
	}
	proxyReq.Header = req.Header.Clone()
	proxyReq.Header.Del("Accept-Encoding")
	proxyReq.Header.Del("If-None-Match")
	proxyReq.Header.Del("If-Modified-Since")
	r.applyForwardedClientHeaders(proxyReq.Header, req)
	proxyReq.Host = upstreamURL.Host

	resp, err := embyAPIHTTPClient.Do(proxyReq)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		return false, nil
	}

	if resp.StatusCode == http.StatusOK && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json") {
		now := time.Now()
		var toBackfill []mediasegments.ItemMeta
		const maxListBackfillPerReq = 40

		merged, changed := mediasegments.MergeChaptersIntoItemsListRaw(body, func(heads []mediasegments.EmbyItemHead) [][]mediasegments.ResolvedSegment {
			episodeIDs := make([]string, 0, len(heads))
			for i := range heads {
				if !strings.EqualFold(strings.TrimSpace(heads[i].Type), "Episode") {
					continue
				}
				if id := strings.TrimSpace(heads[i].ID); id != "" {
					episodeIDs = append(episodeIDs, id)
				}
			}
			if len(episodeIDs) == 0 {
				return nil
			}
			// 一次性批量预热本页全部剧集的缓存分段，把 N 次 SQLite 单查合并为最多 1 次 IN 查询
			_, _ = r.store.MediaSegments.ListByItemIDs(r.store.DB, episodeIDs)

			out := make([][]mediasegments.ResolvedSegment, len(heads))
			for i := range heads {
				if !strings.EqualFold(strings.TrimSpace(heads[i].Type), "Episode") {
					continue
				}
				meta, _ := r.itemMetaFromEmbyHead(req.Context(), heads[i], "")
				if meta.ItemID == "" {
					continue
				}
				resolved := mediasegments.ResolveForItem(r.store, meta, nil, now)
				if resolved.NeedsBackfill && len(toBackfill) < maxListBackfillPerReq {
					toBackfill = append(toBackfill, meta)
				}
				if len(resolved.Segments) > 0 {
					out[i] = resolved.Segments
				}
			}
			return out
		})
		if len(toBackfill) > 0 {
			go func(items []mediasegments.ItemMeta) {
				for _, m := range items {
					r.enqueueSegmentBackfillAsync(m, "episode_list", 40)
				}
			}(toBackfill)
		}
		if changed {
			body = merged
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("ETag")
			resp.Header.Del("Last-Modified")
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			resp.Header.Set("X-Hexgate-Chapters-Merged", "1")
		}
	}

	for k, vals := range resp.Header {
		if hopByHopHeaders[k] {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return true, nil
}

func lookupProviderIgnoreCase(m map[string]string, target string) string {
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func lookupAnyProviderIgnoreCase(m map[string]any, target string) string {
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func jsonStringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func jsonIntField(m map[string]any, key string) int {
	return int(jsonInt64Field(m, key))
}

func jsonInt64Field(m map[string]any, key string) int64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	case string:
		i, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i
	default:
		return 0
	}
}

func parsePositiveInt(raw string) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return 0
	}
	return v
}
