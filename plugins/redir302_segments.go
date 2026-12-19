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
	"github.com/Qoo-330ml/Hexgate/internal/mediasegments"
)

var (
	embyMediaSegmentsRe      = regexp.MustCompile(`(?i)^/(?:emby/)?MediaSegments/([^/?]+)$`)
	embyItemMediaSegmentsRe  = regexp.MustCompile(`(?i)^/(?:emby/)?Items/([^/?]+)/MediaSegments$`)
	segmentMetaCacheEntryTTL = 15 * time.Minute
)

type segmentMetaCacheEntry struct {
	meta      mediasegments.ItemMeta
	expiresAt time.Time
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

func (r *Redir302) handleEmbyMediaSegments(w http.ResponseWriter, req *http.Request, itemID string) error {
	upstreamItems := r.fetchUpstreamMediaSegments(req.Context(), req)
	meta := r.resolveSegmentItemMeta(req.Context(), itemID)
	resolved := mediasegments.ResolveForItem(r.store, meta, upstreamItems, time.Now())

	if resolved.NeedsBackfill && r.store != nil && r.store.DB != nil && r.store.MediaSegments != nil {
		go r.enqueueSegmentBackfillAsync(meta, "playback", 100)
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
	queryURL := fmt.Sprintf("%s/emby/Items?Ids=%s&Fields=ProviderIds,SeriesId,SeriesName,ParentIndexNumber,IndexNumber&api_key=%s",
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
	meta.IMDBID = mediasegments.NormalizeIMDBID(lookupProviderIgnoreCase(it.ProviderIds, "Imdb"))
	meta.TMDBID = parsePositiveInt(lookupProviderIgnoreCase(it.ProviderIds, "Tmdb"))

	// Episode 往往把剧集级 IMDB/TMDB 存在父 Series 条目上
	if strings.EqualFold(meta.ItemType, "Episode") && meta.SeriesID != "" && (meta.IMDBID == "" || meta.TMDBID == 0) {
		r.fillSeriesProviderIDs(ctx, embyURL, apiKey, &meta)
	}
	meta.SeriesKey = meta.CanonicalSeriesKey()
	return meta
}

func (r *Redir302) fillSeriesProviderIDs(ctx context.Context, embyURL, apiKey string, meta *mediasegments.ItemMeta) {
	if meta == nil || meta.SeriesID == "" {
		return
	}
	queryURL := fmt.Sprintf("%s/emby/Items?Ids=%s&Fields=ProviderIds&api_key=%s",
		strings.TrimRight(embyURL, "/"),
		neturl.QueryEscape(meta.SeriesID),
		neturl.QueryEscape(apiKey),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, queryURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("X-Emby-Token", apiKey)
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		return
	}
	var raw struct {
		Items []struct {
			Name        string            `json:"Name"`
			ProviderIds map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || len(raw.Items) == 0 {
		return
	}
	if meta.SeriesName == "" {
		meta.SeriesName = strings.TrimSpace(raw.Items[0].Name)
	}
	if meta.IMDBID == "" {
		meta.IMDBID = mediasegments.NormalizeIMDBID(lookupProviderIgnoreCase(raw.Items[0].ProviderIds, "Imdb"))
	}
	if meta.TMDBID == 0 {
		meta.TMDBID = parsePositiveInt(lookupProviderIgnoreCase(raw.Items[0].ProviderIds, "Tmdb"))
	}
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

// proxyEmbyDetailWithChapters 在启用 Chapters 兼容模式时，把已解析的片头/片尾注入条目详情 JSON 的 Chapters 字段。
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
		meta := r.resolveSegmentItemMeta(req.Context(), itemID)
		resolved := mediasegments.ResolveForItem(r.store, meta, nil, time.Now())
		if len(resolved.Segments) > 0 {
			if merged, changed := mediasegments.MergeChaptersJSON(body, resolved.Segments); changed {
				body = merged
				resp.Header.Del("Content-Encoding")
				resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
				resp.Header.Set("X-Hexgate-Chapters-Merged", "1")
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

func lookupProviderIgnoreCase(m map[string]string, target string) string {
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parsePositiveInt(raw string) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return 0
	}
	return v
}
