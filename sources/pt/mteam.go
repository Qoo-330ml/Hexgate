package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type mteamSearchResp struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Data []mteamTorrent `json:"data"`
	} `json:"data"`
}

type mteamTorrent struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	SmallDescr  string `json:"smallDescr"`
	Size        any    `json:"size"`
	CreatedDate string `json:"createdDate"`
	Category    string `json:"category"`
	IMDb        string `json:"imdb"`
	Douban      string `json:"douban"`
	Status      struct {
		Seeders  any    `json:"seeders"`
		Leechers any    `json:"leechers"`
		Discount string `json:"discount"`
	} `json:"status"`
	HR any `json:"hr"`
}

func (p *ptInstance) searchMTeamAPI(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	keyword := strings.TrimSpace(req.Query)
	if keyword == "" && strings.TrimSpace(req.IMDbID) != "" {
		keyword = strings.TrimSpace(req.IMDbID)
	}
	if keyword == "" && strings.TrimSpace(req.DoubanID) != "" {
		keyword = strings.TrimSpace(req.DoubanID)
	}
	pageSize := req.Limit
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 30
	}
	mode := "normal"
	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case "movie":
		mode = "movie"
	case "tv":
		mode = "tvshow"
	}
	payload := map[string]any{
		"mode":       mode,
		"pageNumber": 1,
		"pageSize":   pageSize,
		"visible":    1,
	}
	if keyword != "" {
		payload["keyword"] = keyword
	}
	return p.queryMTeamAPI(ctx, payload)
}

func (p *ptInstance) feedMTeamAPI(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	pageSize := req.Limit
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 30
	}
	res, err := p.queryMTeamAPI(ctx, map[string]any{
		"mode":       "normal",
		"pageNumber": 1,
		"pageSize":   pageSize,
		"visible":    1,
	})
	if err != nil {
		return nil, err
	}
	if req.SinceUnix > 0 {
		filtered := res.Items[:0]
		for _, it := range res.Items {
			if it.PublishedAt == 0 || it.PublishedAt >= req.SinceUnix {
				filtered = append(filtered, it)
			}
		}
		res.Items = filtered
	}
	return res, nil
}

func (p *ptInstance) queryMTeamAPI(ctx context.Context, body map[string]any) (*vfsplugin.SourceItemsResponse, error) {
	apiBase := strings.TrimRight(p.apiURL, "/")
	if apiBase == "" {
		apiBase = strings.TrimRight(p.baseURL, "/")
	}
	rawBody, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/api/torrent/search", bytes.NewReader(rawBody))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "构造 API 请求失败: %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	p.applyHeaders(httpReq)
	if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 M-Team API 失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "M-Team API Key 失效: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "触发 M-Team API 限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "M-Team API 异常: HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取 API 响应失败: %v", err)
	}
	var parsed mteamSearchResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 API JSON 失败: %v", err)
	}
	if parsed.Code != "" && parsed.Code != "0" && parsed.Code != "200" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "M-Team API 错误 [%s]: %s", parsed.Code, parsed.Message)
	}

	loc, err := time.LoadLocation(p.siteCfg.Timezone)
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	webBase := strings.TrimRight(p.baseURL, "/")
	items := make([]vfsplugin.SourceItem, 0, len(parsed.Data.Data))
	for _, row := range parsed.Data.Data {
		if strings.TrimSpace(row.ID) == "" || strings.TrimSpace(row.Name) == "" {
			continue
		}
		var seeders, leechers *int
		if v, ok := parseAnyInt(row.Status.Seeders); ok && v >= 0 {
			seeders = &v
		}
		if v, ok := parseAnyInt(row.Status.Leechers); ok && v >= 0 {
			leechers = &v
		}
		sizeBytes, _ := parseAnyInt64(row.Size)
		factor := parseMTeamDiscount(row.Status.Discount)
		var hr *bool
		if b, ok := parseOptionalBool(row.HR); ok {
			hr = &b
		}
		var pubAt int64
		for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05"} {
			if ts, err := time.ParseInLocation(layout, strings.TrimSpace(row.CreatedDate), loc); err == nil {
				pubAt = ts.UTC().Unix()
				break
			}
		}
		detailURL := ""
		if webBase != "" {
			detailURL = webBase + "/detail/" + neturl.PathEscape(row.ID)
		}
		imdbID := ""
		if m := reIMDb.FindStringSubmatch(row.IMDb); len(m) > 1 {
			imdbID = strings.ToLower(m[1])
		}
		doubanID := ""
		if m := reDouban.FindStringSubmatch(row.Douban); len(m) > 1 {
			doubanID = m[1]
		} else if _, err := strconv.Atoi(strings.TrimSpace(row.Douban)); err == nil && len(strings.TrimSpace(row.Douban)) >= 5 {
			doubanID = strings.TrimSpace(row.Douban)
		}

		items = append(items, vfsplugin.SourceItem{
			ExternalID:     row.ID,
			SourceKind:     "torrent",
			Provider:       p.siteCfg.ID,
			Title:          strings.TrimSpace(row.Name),
			Subtitle:       strings.TrimSpace(row.SmallDescr),
			DetailURL:      detailURL,
			DownloadURL:    "mteam-id://" + row.ID,
			IMDbID:         imdbID,
			DoubanID:       doubanID,
			SizeBytes:      sizeBytes,
			Seeders:        seeders,
			Leechers:       leechers,
			PublishedAt:    pubAt,
			DownloadFactor: factor,
			HitAndRun:      hr,
		})
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

func (p *ptInstance) resolveMTeamDownloadURL(ctx context.Context, torrentID string) (string, error) {
	apiBase := strings.TrimRight(p.apiURL, "/")
	if apiBase == "" {
		apiBase = strings.TrimRight(p.baseURL, "/")
	}
	form := neturl.Values{}
	form.Set("id", strings.TrimSpace(torrentID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/api/torrent/genDlToken", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpReq.Header.Set("Accept", "application/json")
	p.applyHeaders(httpReq)
	if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeInternal, "签发 M-Team 下载链接失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeAuth, "M-Team API Key 失效: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "M-Team genDlToken 触发限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeInternal, "M-Team genDlToken 失败: HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 genDlToken 响应失败: %v", err)
	}
	if parsed.Code != "" && parsed.Code != "0" {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeInternal, "M-Team genDlToken 返回错误(%s): %s", parsed.Code, parsed.Message)
	}
	if strings.TrimSpace(parsed.Data) == "" {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeInternal, "genDlToken 未返回下载链接: %s", parsed.Message)
	}
	return strings.TrimSpace(parsed.Data), nil
}

func parseMTeamDiscount(raw string) *float64 {
	s := strings.ToUpper(strings.TrimSpace(raw))
	var v float64
	switch s {
	case "FREE", "_2X_FREE", "2XFREE":
		v = 0.0
	case "PERCENT_30":
		v = 0.3
	case "PERCENT_50", "_2X_PERCENT_50":
		v = 0.5
	case "PERCENT_70":
		v = 0.7
	case "", "NORMAL", "_2X":
		v = 1.0
	default:
		return nil
	}
	return &v
}

func parseAnyInt(v any) (int, bool) {
	n, ok := parseAnyInt64(v)
	return int(n), ok
}

func parseAnyInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case float64:
		return int64(val), true
	case int:
		return int64(val), true
	case int64:
		return val, true
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return 0, false
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func parseOptionalBool(v any) (bool, bool) {
	switch val := v.(type) {
	case bool:
		return val, true
	case string:
		s := strings.ToLower(strings.TrimSpace(val))
		if s == "true" || s == "1" || s == "yes" {
			return true, true
		}
		if s == "false" || s == "0" || s == "no" {
			return false, true
		}
	case float64:
		if val == 1 {
			return true, true
		}
		if val == 0 {
			return false, true
		}
	}
	return false, false
}

func _unusedFmtCheck() { _ = fmt.Sprint }
