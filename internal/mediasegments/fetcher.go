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
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

const (
	maxSegmentResponseBytes    = 2 << 20
	syntheticCreditsDurationMs = 60 * 1000
)

var (
	proxyTransportMu    sync.Mutex
	proxyTransportCache = map[string]*http.Transport{}
)

// NewHTTPClient 构造复用连接池且支持 system.proxy 的片头数据源 HTTP 客户端。
func NewHTTPClient(proxyURL string, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	trimmedProxy := strings.TrimSpace(proxyURL)

	proxyTransportMu.Lock()
	tr, ok := proxyTransportCache[trimmedProxy]
	if !ok {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			tr = dt.Clone()
		} else {
			tr = &http.Transport{}
		}
		tr.MaxIdleConnsPerHost = 16
		tr.IdleConnTimeout = 90 * time.Second
		if trimmedProxy != "" {
			if pu, err := url.Parse(trimmedProxy); err == nil && pu.Scheme != "" && pu.Host != "" {
				tr.Proxy = http.ProxyURL(pu)
			}
		}
		proxyTransportCache[trimmedProxy] = tr
	}
	proxyTransportMu.Unlock()

	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

// Fetcher 从 IntroDB 与 TheIntroDB v4 双源按熔断窗口拉取剧集片头片尾时间段。
type Fetcher struct {
	cfg     gcfg.EmbyMediaSegmentsConfig
	client  *http.Client
	breaker *CircuitBreaker
	nowFn   func() time.Time
}

func NewFetcher(cfg gcfg.EmbyMediaSegmentsConfig, store *database.Store, client *http.Client) *Fetcher {
	if client == nil {
		client = NewHTTPClient("", 8*time.Second)
	}
	return &Fetcher{
		cfg:     cfg,
		client:  client,
		breaker: NewCircuitBreaker(store),
		nowFn:   time.Now,
	}
}

func NewFetcherWithProxy(cfg gcfg.EmbyMediaSegmentsConfig, store *database.Store, proxyURL string, timeout time.Duration) *Fetcher {
	return NewFetcher(cfg, store, NewHTTPClient(proxyURL, timeout))
}

// FetchResult 描述单次双源抓取的结果与可重试错误状态。
type FetchResult struct {
	Segments       []ResolvedSegment
	TriedSources   []string
	SkippedSources []string
	TransientError error
}

// PersistFetchResult 将外部拉取结果统一落库（成功分段或 missing 哨兵行），供网关热路径与后台 worker 共用。
func PersistFetchResult(store *database.Store, meta ItemMeta, res FetchResult, now time.Time) (savedSegments bool, wroteMissing bool) {
	if store == nil || store.DB == nil || store.MediaSegments == nil || strings.TrimSpace(meta.ItemID) == "" {
		return false, false
	}
	if len(res.Segments) > 0 {
		rows := make([]database.MediaSegment, 0, len(res.Segments))
		for _, seg := range res.Segments {
			rows = append(rows, database.MediaSegment{
				ItemID:        meta.ItemID,
				SegmentType:   seg.SegmentType,
				SeriesID:      meta.SeriesID,
				SeriesKey:     meta.CanonicalSeriesKey(),
				SeriesName:    meta.SeriesName,
				EpisodeName:   meta.EpisodeName,
				IMDBID:        meta.IMDBID,
				TMDBID:        meta.TMDBID,
				SeasonNumber:  meta.SeasonNumber,
				EpisodeNumber: meta.EpisodeNumber,
				StartMs:       seg.StartMs,
				EndMs:         seg.EndMs,
				Source:        seg.Source,
				Confidence:    seg.Confidence,
				Status:        seg.Status,
				AnomalyReason: seg.AnomalyReason,
				CheckedAt:     now,
			})
		}
		_ = store.MediaSegments.ReplaceItemSegments(store.DB, meta.ItemID, rows)
		return true, false
	}
	if len(res.TriedSources) > 0 && res.TransientError == nil {
		_ = store.MediaSegments.UpsertSegment(store.DB, &database.MediaSegment{
			ItemID:        meta.ItemID,
			SegmentType:   TypeIntro,
			SeriesID:      meta.SeriesID,
			SeriesKey:     meta.CanonicalSeriesKey(),
			SeriesName:    meta.SeriesName,
			EpisodeName:   meta.EpisodeName,
			IMDBID:        meta.IMDBID,
			TMDBID:        meta.TMDBID,
			SeasonNumber:  meta.SeasonNumber,
			EpisodeNumber: meta.EpisodeNumber,
			Source:        "none",
			Status:        StatusMissing,
			CheckedAt:     now,
		})
		return false, true
	}
	return false, false
}

// FetchEpisodeSegments 按优先级拉取 IntroDB -> TheIntroDB v4，并将结果合并且完成异常校验。
func (f *Fetcher) FetchEpisodeSegments(ctx context.Context, meta ItemMeta) FetchResult {
	res := FetchResult{}
	if !meta.CanFetchExternal() {
		return res
	}
	now := f.nowFn()
	byType := make(map[string]ResolvedSegment)

	// 1. 主源 IntroDB（api.introdb.app/segments 强制要求 imdb_id，仅在存在 imdb_id 时调用，避免 400 误触发熔断）
	if f.cfg.IsIntroDBEnabled() && NormalizeIMDBID(meta.IMDBID) != "" {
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

	// 2. 备源 TheIntroDB v4（当主源未覆盖全部关键类型、无 imdb_id 或主源熔断时补齐）
	needsMore := len(byType) == 0
	if !needsMore {
		_, hasIntro := byType[TypeIntro]
		_, hasCredits := byType[TypeCredits]
		needsMore = !hasIntro || !hasCredits
	}
	if needsMore && f.cfg.IsTODBEnabled() && (meta.TVDBID > 0 || meta.TMDBID > 0 || NormalizeIMDBID(meta.IMDBID) != "") {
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
	imdb := NormalizeIMDBID(meta.IMDBID)
	if imdb == "" {
		return nil, nil
	}
	base := f.cfg.EffectiveIntroDBBaseURL()
	q := url.Values{}
	q.Set("imdb_id", imdb)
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
	return parseExternalSegmentPayloadWithRuntime(body, meta.ItemID, SourceIntroDB, meta.RunTimeMs), nil
}

func buildTODBEndpoint(base string, meta ItemMeta) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	path := "/v4/media"
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, "/v4") || strings.HasSuffix(lower, "/v3") || strings.HasSuffix(lower, "/v2") {
		path = "/media"
	}
	q := url.Values{}
	switch {
	case meta.TVDBID > 0:
		q.Set("tvdbId", strconv.Itoa(meta.TVDBID))
	case meta.TMDBID > 0:
		q.Set("tmdbId", strconv.Itoa(meta.TMDBID))
	case NormalizeIMDBID(meta.IMDBID) != "":
		q.Set("imdbId", NormalizeIMDBID(meta.IMDBID))
	}
	q.Set("season", strconv.Itoa(meta.SeasonNumber))
	q.Set("episode", strconv.Itoa(meta.EpisodeNumber))
	return base + path + "?" + q.Encode()
}

func (f *Fetcher) fetchFromTODB(ctx context.Context, meta ItemMeta, now time.Time) ([]ResolvedSegment, error) {
	base := f.cfg.EffectiveTODBBaseURL()
	endpoint := buildTODBEndpoint(base, meta)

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
	return parseExternalSegmentPayloadWithRuntime(body, meta.ItemID, SourceTODB, meta.RunTimeMs), nil
}

// parseExternalSegmentPayload 兼容 IntroDB 与 TheIntroDB v4 的对象格式、数组格式与 null 边界。
func parseExternalSegmentPayload(body []byte, itemID, source string) []ResolvedSegment {
	return parseExternalSegmentPayloadWithRuntime(body, itemID, source, 0)
}

func parseExternalSegmentPayloadWithRuntime(body []byte, itemID, source string, runTimeMs int64) []ResolvedSegment {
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
	topType := TypeIntro
	if t, _ := raw["type"].(string); strings.TrimSpace(t) != "" && NormalizeSegmentType(t) != "" {
		topType = t
	}
	if sMs, eMs, conf, ok := extractRangeObject(raw, topType, runTimeMs); ok {
		addSeg(topType, sMs, eMs, conf)
	}

	// 格式 B: 按类型命名的字段 {"intro": {...} | [...], "recap": ..., "outro": ..., "credits": ..., "preview": ...}
	for _, key := range []string{"recap", "intro", "credits", "outro", "preview"} {
		val, exists := raw[key]
		if !exists || val == nil {
			continue
		}
		if obj, ok := val.(map[string]any); ok {
			if sMs, eMs, conf, ok := extractRangeObject(obj, key, runTimeMs); ok {
				addSeg(key, sMs, eMs, conf)
			}
		} else if list, ok := val.([]any); ok {
			for _, elem := range list {
				obj, ok := elem.(map[string]any)
				if !ok {
					continue
				}
				if sMs, eMs, conf, ok := extractRangeObject(obj, key, runTimeMs); ok {
					addSeg(key, sMs, eMs, conf)
					break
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
			if sMs, eMs, conf, ok := extractRangeObject(obj, rawType, runTimeMs); ok {
				addSeg(rawType, sMs, eMs, conf)
			}
		}
	}

	return out
}

// extractRangeObject 解析时间区间，并兼容 TheIntroDB v4 用 null 表示片头从 0 开始或片尾直至结尾的语义。
func extractRangeObject(obj map[string]any, segType string, runTimeMs int64) (startMs, endMs int64, confidence float64, ok bool) {
	confidence = floatField(obj, "confidence")
	norm := NormalizeSegmentType(segType)

	resolveNullBounds := func(startVal float64, hasStart, startKeyPresent bool, endVal float64, hasEnd, endKeyPresent bool, scale float64) (int64, int64, bool) {
		if hasStart && hasEnd {
			return int64(startVal * scale), int64(endVal * scale), true
		}
		// start_ms: null 且 end_ms > 0 => 从 0 开始（TheIntroDB v4 常见于片头/前情）
		if !hasStart && startKeyPresent && hasEnd {
			e := int64(endVal * scale)
			if e > 0 {
				return 0, e, true
			}
		}
		// start_ms > 0 且 end_ms: null => 持续到片尾（TheIntroDB v4 常见于 credits/outro）
		if hasStart && !hasEnd && endKeyPresent {
			s := int64(startVal * scale)
			if s >= 0 {
				if runTimeMs > s {
					return s, runTimeMs, true
				}
				if norm == TypeCredits {
					return s, s + syntheticCreditsDurationMs, true
				}
			}
		}
		return 0, 0, false
	}

	if s, hasS, sKey, e, hasE, eKey := pairFields(obj, "start_ms", "end_ms"); sKey || eKey {
		if sMs, eMs, matched := resolveNullBounds(s, hasS, sKey, e, hasE, eKey, 1); matched {
			return sMs, eMs, confidence, true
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
		if s, hasS, sKey, e, hasE, eKey := pairFields(obj, pair[0], pair[1]); sKey || eKey {
			if sMs, eMs, matched := resolveNullBounds(s, hasS, sKey, e, hasE, eKey, 1000); matched {
				return sMs, eMs, confidence, true
			}
		}
	}
	return 0, 0, 0, false
}

func pairFields(obj map[string]any, startKey, endKey string) (start float64, hasStart, startPresent bool, end float64, hasEnd, endPresent bool) {
	_, startPresent = obj[startKey]
	_, endPresent = obj[endKey]
	start, hasStart = numberField(obj, startKey)
	end, hasEnd = numberField(obj, endKey)
	return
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
