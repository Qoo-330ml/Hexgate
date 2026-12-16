package mediasegments

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

const maxSegmentResponseBytes = 2 << 20

// Fetcher 从 IntroDB 与 TODB 双源按熔断窗口拉取剧集片头片尾时间段。
type Fetcher struct {
	cfg     gcfg.EmbyMediaSegmentsConfig
	client  *http.Client
	breaker *CircuitBreaker
	nowFn   func() time.Time
}

func NewFetcher(cfg gcfg.EmbyMediaSegmentsConfig, store *database.Store, client *http.Client) *Fetcher {
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	return &Fetcher{
		cfg:     cfg,
		client:  client,
		breaker: NewCircuitBreaker(store),
		nowFn:   time.Now,
	}
}

// FetchResult 描述单次双源抓取的结果与可重试错误状态。
type FetchResult struct {
	Segments       []ResolvedSegment
	TriedSources   []string
	SkippedSources []string
	TransientError error
}

// FetchEpisodeSegments 按优先级拉取 IntroDB -> TODB，并将结果合并且完成异常校验。
func (f *Fetcher) FetchEpisodeSegments(ctx context.Context, meta ItemMeta) FetchResult {
	res := FetchResult{}
	if !meta.CanFetchExternal() {
		return res
	}
	now := f.nowFn()
	byType := make(map[string]ResolvedSegment)

	// 1. 主源 IntroDB（支持 IMDB ID，亦兼容 TMDB ID）
	if f.cfg.IsIntroDBEnabled() && (NormalizeIMDBID(meta.IMDBID) != "" || meta.TMDBID > 0) {
		if ok, _ := f.breaker.Allow(SourceIntroDB, now); ok {
			res.TriedSources = append(res.TriedSources, SourceIntroDB)
			segs, err := f.fetchFromIntroDB(ctx, meta, now)
			if err != nil {
				res.TransientError = err
			} else {
				for _, seg := range segs {
					byType[seg.SegmentType] = seg
				}
			}
		} else {
			res.SkippedSources = append(res.SkippedSources, SourceIntroDB)
		}
	}

	// 2. 备源 TODB（当主源未覆盖全部关键类型或主源熔断时补齐）
	needsMore := len(byType) == 0
	if !needsMore {
		_, hasIntro := byType[TypeIntro]
		_, hasCredits := byType[TypeCredits]
		needsMore = !hasIntro || !hasCredits
	}
	if needsMore && f.cfg.IsTODBEnabled() && (meta.TMDBID > 0 || NormalizeIMDBID(meta.IMDBID) != "") {
		if ok, _ := f.breaker.Allow(SourceTODB, now); ok {
			res.TriedSources = append(res.TriedSources, SourceTODB)
			segs, err := f.fetchFromTODB(ctx, meta, now)
			if err != nil {
				if res.TransientError == nil {
					res.TransientError = err
				}
			} else {
				for _, seg := range segs {
					if _, exists := byType[seg.SegmentType]; !exists {
						byType[seg.SegmentType] = seg
					}
				}
			}
		} else {
			res.SkippedSources = append(res.SkippedSources, SourceTODB)
		}
	}

	order := []string{TypeRecap, TypeIntro, TypeCredits, TypePreview}
	for _, t := range order {
		if seg, ok := byType[t]; ok {
			res.Segments = append(res.Segments, seg)
		}
	}
	return res
}

func (f *Fetcher) fetchFromIntroDB(ctx context.Context, meta ItemMeta, now time.Time) ([]ResolvedSegment, error) {
	base := f.cfg.EffectiveIntroDBBaseURL()
	q := url.Values{}
	if imdb := NormalizeIMDBID(meta.IMDBID); imdb != "" {
		q.Set("imdb_id", imdb)
	}
	if meta.TMDBID > 0 {
		q.Set("tmdb_id", strconv.Itoa(meta.TMDBID))
	}
	q.Set("season", strconv.Itoa(meta.SeasonNumber))
	q.Set("episode", strconv.Itoa(meta.EpisodeNumber))
	endpoint := base + "/segments?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Hexgate-MediaSegments/1.0")

	resp, err := f.client.Do(req)
	if err != nil {
		f.breaker.RecordFailure(SourceIntroDB, 0, err.Error(), 0, now)
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
		f.breaker.RecordSuccess(SourceIntroDB, now)
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSegmentResponseBytes))
	if err != nil {
		f.breaker.RecordFailure(SourceIntroDB, resp.StatusCode, err.Error(), 0, now)
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter := parseRetryAfterHeader(resp.Header.Get("Retry-After"), now)
		msg := fmt.Sprintf("IntroDB HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:minInt(len(body), 160)])))
		f.breaker.RecordFailure(SourceIntroDB, resp.StatusCode, msg, retryAfter, now)
		return nil, fmt.Errorf("%s", msg)
	}

	f.breaker.RecordSuccess(SourceIntroDB, now)
	return parseExternalSegmentPayload(body, meta.ItemID, SourceIntroDB), nil
}

func (f *Fetcher) fetchFromTODB(ctx context.Context, meta ItemMeta, now time.Time) ([]ResolvedSegment, error) {
	base := f.cfg.EffectiveTODBBaseURL()
	q := url.Values{}
	if meta.TMDBID > 0 {
		q.Set("tmdb_id", strconv.Itoa(meta.TMDBID))
	}
	if imdb := NormalizeIMDBID(meta.IMDBID); imdb != "" {
		q.Set("imdb_id", imdb)
	}
	q.Set("season", strconv.Itoa(meta.SeasonNumber))
	q.Set("episode", strconv.Itoa(meta.EpisodeNumber))
	endpoint := base + "/v1/media?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Hexgate-MediaSegments/1.0")
	if key := strings.TrimSpace(f.cfg.TODBAPIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-API-Key", key)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		f.breaker.RecordFailure(SourceTODB, 0, err.Error(), 0, now)
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
		f.breaker.RecordSuccess(SourceTODB, now)
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSegmentResponseBytes))
	if err != nil {
		f.breaker.RecordFailure(SourceTODB, resp.StatusCode, err.Error(), 0, now)
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter := parseRetryAfterHeader(resp.Header.Get("Retry-After"), now)
		msg := fmt.Sprintf("TODB HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:minInt(len(body), 160)])))
		f.breaker.RecordFailure(SourceTODB, resp.StatusCode, msg, retryAfter, now)
		return nil, fmt.Errorf("%s", msg)
	}

	f.breaker.RecordSuccess(SourceTODB, now)
	return parseExternalSegmentPayload(body, meta.ItemID, SourceTODB), nil
}

// parseExternalSegmentPayload 兼容 IntroDB 与 TODB 的对象格式（intro/recap/outro/credits/preview）与数组格式（segments/items）。
func parseExternalSegmentPayload(body []byte, itemID, source string) []ResolvedSegment {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil || len(raw) == 0 {
		return nil
	}
	out := make([]ResolvedSegment, 0, 4)
	seen := make(map[string]struct{}, 4)

	addSeg := func(segType string, startMs, endMs int64, confidence float64) {
		norm := NormalizeSegmentType(segType)
		if norm == "" {
			return
		}
		if _, dup := seen[norm]; dup {
			return
		}
		seen[norm] = struct{}{}
		status := StatusOK
		reason := ""
		if ok, r := ValidateSegment(norm, startMs, endMs); !ok {
			status = StatusAnomaly
			reason = r
		}
		out = append(out, ResolvedSegment{
			ItemID:        itemID,
			SegmentType:   norm,
			StartMs:       startMs,
			EndMs:         endMs,
			Source:        source,
			Confidence:    confidence,
			Status:        status,
			AnomalyReason: reason,
		})
	}

	// 格式 A: 顶层直接包含 start_ms / end_ms（单段 Intro 响应）
	if sMs, eMs, conf, ok := extractRangeObject(raw); ok {
		segType := TypeIntro
		if t, _ := raw["type"].(string); strings.TrimSpace(t) != "" {
			segType = t
		}
		addSeg(segType, sMs, eMs, conf)
	}

	// 格式 B: 按类型命名的字段 {"intro": {...}, "recap": {...}, "outro": {...}, "credits": {...}, "preview": {...}}
	for _, key := range []string{"recap", "intro", "credits", "outro", "preview"} {
		val, exists := raw[key]
		if !exists || val == nil {
			continue
		}
		if obj, ok := val.(map[string]any); ok {
			if sMs, eMs, conf, ok := extractRangeObject(obj); ok {
				addSeg(key, sMs, eMs, conf)
			}
		} else if list, ok := val.([]any); ok && len(list) > 0 {
			if obj, ok := list[0].(map[string]any); ok {
				if sMs, eMs, conf, ok := extractRangeObject(obj); ok {
					addSeg(key, sMs, eMs, conf)
				}
			}
		}
	}

	// 格式 C: 数组字段 {"segments": [...]} 或 {"items": [...]}
	for _, listKey := range []string{"segments", "items", "Items"} {
		listVal, ok := raw[listKey].([]any)
		if !ok {
			continue
		}
		for _, elem := range listVal {
			obj, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			rawType := firstNonEmptyStr(stringField(obj, "type"), stringField(obj, "Type"), stringField(obj, "segment_type"))
			if rawType == "" {
				continue
			}
			if sMs, eMs, conf, ok := extractRangeObject(obj); ok {
				addSeg(rawType, sMs, eMs, conf)
			}
		}
	}

	return out
}

func extractRangeObject(obj map[string]any) (startMs, endMs int64, confidence float64, ok bool) {
	confidence = floatField(obj, "confidence")
	if start, hasS := numberField(obj, "start_ms"); hasS {
		if end, hasE := numberField(obj, "end_ms"); hasE {
			return int64(start), int64(end), confidence, true
		}
	}
	if start, hasS := numberField(obj, "StartTicks"); hasS {
		if end, hasE := numberField(obj, "EndTicks"); hasE {
			return int64(start) / TicksPerMillisecond, int64(end) / TicksPerMillisecond, confidence, true
		}
	}
	for _, pair := range [][2]string{
		{"start_sec", "end_sec"},
		{"start_seconds", "end_seconds"},
		{"start", "end"},
	} {
		if start, hasS := numberField(obj, pair[0]); hasS {
			if end, hasE := numberField(obj, pair[1]); hasE {
				return int64(start * 1000), int64(end * 1000), confidence, true
			}
		}
	}
	return 0, 0, 0, false
}

func numberField(obj map[string]any, key string) (float64, bool) {
	v, ok := obj[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func floatField(obj map[string]any, key string) float64 {
	v, _ := numberField(obj, key)
	return v
}

func stringField(obj map[string]any, key string) string {
	if v, ok := obj[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
