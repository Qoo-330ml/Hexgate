package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const pluginVersion = "1.0.0"

var (
	imdbRE   = regexp.MustCompile(`(?i)\b(tt\d{6,9})\b`)
	doubanRE = regexp.MustCompile(`(?i)(?:douban\.com/subject/|豆瓣\s*[:：]?\s*)(\d{5,10})`)
)

type torznabPlugin struct{}

func (p *torznabPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          "torznab",
		Category:    vfsplugin.CategorySource,
		DisplayName: "Torznab / RSS 种子源",
		Version:     pluginVersion,
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapSourceSearch,
			vfsplugin.CapSourceFeed,
			vfsplugin.CapSourcePayload,
			vfsplugin.CapSourceDiagnose,
			vfsplugin.CapSourceTorrent,
		},
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:         0.5,
			MinIntervalSec: 2.0,
			JitterRatio:    0.25,
			MaxConcurrent:  2,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{
					Key:         "base_url",
					Label:       "Torznab / RSS 地址",
					Type:        "url",
					Required:    true,
					Placeholder: "http://127.0.0.1:9696/1/api 或 https://mikanani.me/RSS/Bangumi",
					Help:        "支持 Prowlarr/Jackett Torznab 端点，或任意标准 PT/动漫 RSS 订阅链接",
				},
				{
					Key:         "token",
					Label:       "API Key（Torznab 可选）",
					Type:        "password",
					Placeholder: "Prowlarr / Jackett API Key",
				},
				{
					Key:     "mode",
					Label:   "协议模式",
					Type:    "select",
					Default: "torznab",
					Options: []string{"torznab", "rss"},
					Help:    "torznab 支持主动按关键词/IMDb/TMDB 搜索；rss 仅拉取最新 Feed 并按关键词过滤",
				},
				{
					Key:         "categories",
					Label:       "分类过滤（逗号分隔）",
					Type:        "text",
					Placeholder: "2000,5000",
					Help:        "Torznab cat 参数，例如 2000(电影),5000(剧集)",
				},
				{
					Key:         "provider_label",
					Label:       "站点标识",
					Type:        "text",
					Placeholder: "prowlarr-hd",
					Help:        "用于候选池中标记来源站名，留空自动使用实例名",
				},
				{
					Key:         "user_agent",
					Label:       "User-Agent",
					Type:        "text",
					Placeholder: "Hexgate/1.0",
				},
			},
		},
	}
}

func (p *torznabPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "Torznab / RSS 地址不能为空")
	}
	if _, err := neturl.ParseRequestURI(baseURL); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的 URL: %v", err)
	}
	mode := strings.ToLower(strings.TrimSpace(extraString(cfg.Extra, "mode")))
	if mode != "rss" {
		mode = "torznab"
	}
	provider := strings.TrimSpace(extraString(cfg.Extra, "provider_label"))
	if provider == "" {
		provider = strings.TrimSpace(cfg.Name)
	}
	if provider == "" {
		provider = "torznab"
	}
	ua := strings.TrimSpace(extraString(cfg.Extra, "user_agent"))
	if ua == "" {
		ua = "Hexgate-Torznab/1.0"
	}
	transport := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: cfg.InsecureTLS},
	}
	return &torznabInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind("torznab"),
			Name:       cfg.Name,
		},
		baseURL:       baseURL,
		apiKey:        strings.TrimSpace(cfg.Token),
		mode:          mode,
		categories:    strings.TrimSpace(extraString(cfg.Extra, "categories")),
		providerLabel: provider,
		userAgent:     ua,
		client: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if strings.EqualFold(req.URL.Scheme, "magnet") {
					return http.ErrUseLastResponse
				}
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				return nil
			},
		},
	}, nil
}

type torznabInstance struct {
	vfsplugin.BaseNonStorageInstance
	baseURL       string
	apiKey        string
	mode          string
	categories    string
	providerLabel string
	userAgent     string
	client        *http.Client
}

func (t *torznabInstance) Close() error {
	if t != nil && t.client != nil && t.client.Transport != nil {
		if tr, ok := t.client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (t *torznabInstance) LoginCheck(ctx context.Context) error {
	diag, err := t.DiagnoseSource(ctx)
	if err != nil {
		return err
	}
	if !diag.OK {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s", diag.Message)
	}
	return nil
}

func (t *torznabInstance) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	start := time.Now()
	var checks []vfsplugin.DiagnoseCheck

	res, err := t.FetchFeed(ctx, vfsplugin.SourceFeedRequest{Limit: 10})
	if err != nil {
		checks = append(checks, vfsplugin.DiagnoseCheck{Name: "feed_fetch", OK: false, Message: err.Error()})
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
			Checks:    checks,
		}, nil
	}
	checks = append(checks, vfsplugin.DiagnoseCheck{
		Name:    "feed_fetch",
		OK:      true,
		Message: fmt.Sprintf("解析到 %d 条种子条目（模式=%s）", len(res.Items), t.mode),
	})
	return &vfsplugin.SourceDiagnoseResponse{
		OK:          true,
		LatencyMs:   time.Since(start).Milliseconds(),
		Message:     fmt.Sprintf("连接正常，返回 %d 条样本", len(res.Items)),
		SampleCount: len(res.Items),
		Checks:      checks,
	}, nil
}

func (t *torznabInstance) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	targetURL, err := t.buildFeedURL(req.Limit)
	if err != nil {
		return nil, err
	}
	items, err := t.fetchAndParseRSS(ctx, targetURL, req.Limit)
	if err != nil {
		return nil, err
	}
	if req.SinceUnix > 0 {
		filtered := items[:0]
		for _, it := range items {
			if it.PublishedAt == 0 || it.PublishedAt >= req.SinceUnix {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

func (t *torznabInstance) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	if t.mode == "rss" {
		feed, err := t.FetchFeed(ctx, vfsplugin.SourceFeedRequest{Limit: 100})
		if err != nil {
			return nil, err
		}
		q := strings.ToLower(strings.TrimSpace(req.Query))
		if q == "" {
			return feed, nil
		}
		var out []vfsplugin.SourceItem
		for _, it := range feed.Items {
			hay := strings.ToLower(it.Title + " " + it.Subtitle)
			if strings.Contains(hay, q) {
				out = append(out, it)
			}
			if req.Limit > 0 && len(out) >= req.Limit {
				break
			}
		}
		return &vfsplugin.SourceItemsResponse{Items: out}, nil
	}

	targetURL, err := t.buildSearchURL(req)
	if err != nil {
		return nil, err
	}
	items, err := t.fetchAndParseRSS(ctx, targetURL, req.Limit)
	if err != nil {
		return nil, err
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

func (t *torznabInstance) FetchSourcePayload(ctx context.Context, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	dlURL := strings.TrimSpace(req.DownloadURL)
	if dlURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "download_url 不能为空")
	}
	if strings.HasPrefix(strings.ToLower(dlURL), "magnet:?") {
		return &vfsplugin.SourcePayloadResponse{
			Kind:     "magnet",
			Magnet:   dlURL,
			InfoHash: vfsplugin.ExtractMagnetInfoHash(dlURL),
		}, nil
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "构造下载请求失败: %v", err)
	}
	httpReq.Header.Set("User-Agent", t.userAgent)

	resp, err := t.client.Do(httpReq)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "下载种子失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if strings.HasPrefix(strings.ToLower(loc), "magnet:?") {
			return &vfsplugin.SourcePayloadResponse{
				Kind:     "magnet",
				Magnet:   loc,
				InfoHash: vfsplugin.ExtractMagnetInfoHash(loc),
			}, nil
		}
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "下载种子遇到未处理重定向 HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "种子下载鉴权失败: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "触发站点限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "下载种子失败: HTTP %d", resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, vfsplugin.MaxTorrentBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取种子内容失败: %v", err)
	}
	if len(raw) > vfsplugin.MaxTorrentBytes {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "种子文件超过 8 MiB 安全上限")
	}
	meta, err := vfsplugin.ParseTorrentMeta(raw)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "种子 Bencode 校验失败（可能返回了登录页或损坏文件）: %v", err)
	}
	return &vfsplugin.SourcePayloadResponse{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(raw),
		InfoHash:   meta.InfoHash,
		FileName:   meta.Name,
		SizeBytes:  meta.TotalSize,
	}, nil
}

func (t *torznabInstance) buildFeedURL(limit int) (string, error) {
	u, err := neturl.Parse(t.baseURL)
	if err != nil {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的 URL: %v", err)
	}
	if t.mode == "rss" {
		return u.String(), nil
	}
	q := u.Query()
	if q.Get("t") == "" {
		q.Set("t", "search")
	}
	if t.apiKey != "" && q.Get("apikey") == "" {
		q.Set("apikey", t.apiKey)
	}
	if t.categories != "" && q.Get("cat") == "" {
		q.Set("cat", t.categories)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (t *torznabInstance) buildSearchURL(req vfsplugin.SourceSearchRequest) (string, error) {
	u, err := neturl.Parse(t.baseURL)
	if err != nil {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的 URL: %v", err)
	}
	q := u.Query()
	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case "movie":
		q.Set("t", "movie")
	case "tv":
		q.Set("t", "tvsearch")
	default:
		q.Set("t", "search")
	}
	if t.apiKey != "" && q.Get("apikey") == "" {
		q.Set("apikey", t.apiKey)
	}
	if t.categories != "" && q.Get("cat") == "" {
		q.Set("cat", t.categories)
	}
	if trimmed := strings.TrimSpace(req.Query); trimmed != "" {
		q.Set("q", trimmed)
	}
	if imdb := strings.TrimSpace(req.IMDbID); imdb != "" {
		q.Set("imdbid", strings.TrimPrefix(strings.ToLower(imdb), "tt"))
	}
	if req.TMDBID > 0 {
		q.Set("tmdbid", strconv.Itoa(req.TMDBID))
	}
	if req.Season > 0 {
		q.Set("season", strconv.Itoa(req.Season))
	}
	if req.Episode > 0 {
		q.Set("ep", strconv.Itoa(req.Episode))
	}
	if req.Limit > 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type rssDocument struct {
	XMLName xml.Name   `xml:"rss"`
	Channel rssChannel `xml:"channel"`
	// Torznab error envelope
	Code int    `xml:"code,attr"`
	Desc string `xml:"description,attr"`
}

type rssChannel struct {
	Title string    `xml:"title"`
	Items []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string         `xml:"title"`
	GUID        string         `xml:"guid"`
	Link        string         `xml:"link"`
	Comments    string         `xml:"comments"`
	PubDate     string         `xml:"pubDate"`
	Size        string         `xml:"size"`
	Description string         `xml:"description"`
	Category    []string       `xml:"category"`
	Enclosure   []rssEnclosure `xml:"enclosure"`
	Attrs       []torznabAttr  `xml:"attr"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length string `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type torznabAttr struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

func (t *torznabInstance) fetchAndParseRSS(ctx context.Context, targetURL string, limit int) ([]vfsplugin.SourceItem, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "创建请求失败: %v", err)
	}
	httpReq.Header.Set("User-Agent", t.userAgent)
	httpReq.Header.Set("Accept", "application/rss+xml, application/xml, text/xml;q=0.9, */*;q=0.8")

	resp, err := t.client.Do(httpReq)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 Torznab/RSS 失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "鉴权失败: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "触发站点限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取响应失败: %v", err)
	}

	var errDoc struct {
		XMLName xml.Name `xml:"error"`
		Code    int      `xml:"code,attr"`
		Desc    string   `xml:"description,attr"`
	}
	if xml.Unmarshal(raw, &errDoc) == nil && errDoc.XMLName.Local == "error" {
		if errDoc.Code == 100 || errDoc.Code == 101 || errDoc.Code == 102 {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "Torznab 错误 %d: %s", errDoc.Code, errDoc.Desc)
		}
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Torznab 错误 %d: %s", errDoc.Code, errDoc.Desc)
	}

	var doc rssDocument
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 XML 失败: %v", err)
	}

	out := make([]vfsplugin.SourceItem, 0, len(doc.Channel.Items))
	for i, ri := range doc.Channel.Items {
		if limit > 0 && len(out) >= limit {
			break
		}
		item := t.convertRSSItem(ri, i)
		if item.Title == "" || item.DownloadURL == "" {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func parseFlexibleInt64(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 {
		return v
	}
	return 0
}

func (t *torznabInstance) convertRSSItem(ri rssItem, _ int) vfsplugin.SourceItem {
	attrs := make(map[string]string, len(ri.Attrs))
	var attrCats []string
	for _, a := range ri.Attrs {
		k := strings.ToLower(strings.TrimSpace(a.Name))
		v := strings.TrimSpace(a.Value)
		if k == "category" && v != "" {
			attrCats = append(attrCats, v)
		}
		if k != "" && attrs[k] == "" {
			attrs[k] = v
		}
	}

	dlURL := ""
	sizeBytes := parseFlexibleInt64(ri.Size)
	for _, enc := range ri.Enclosure {
		if encLen := parseFlexibleInt64(enc.Length); encLen > 0 && sizeBytes == 0 {
			sizeBytes = encLen
		}
		if u := strings.TrimSpace(enc.URL); u != "" {
			encType := strings.ToLower(strings.TrimSpace(enc.Type))
			if strings.Contains(encType, "bittorrent") {
				dlURL = u
			} else if dlURL == "" && (encType == "" || encType == "application/octet-stream" || strings.HasPrefix(strings.ToLower(u), "magnet:") || strings.Contains(strings.ToLower(u), ".torrent")) {
				dlURL = u
			}
		}
	}
	if dlURL == "" {
		dlURL = strings.TrimSpace(attrs["magneturl"])
	}
	if dlURL == "" {
		dlURL = strings.TrimSpace(ri.Link)
	}

	detailURL := strings.TrimSpace(ri.Comments)
	if detailURL == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(ri.GUID)), "http") {
		detailURL = strings.TrimSpace(ri.GUID)
	}
	if detailURL == "" {
		detailURL = strings.TrimSpace(ri.Link)
	}

	sourceKind := "torrent"
	if strings.HasPrefix(strings.ToLower(dlURL), "magnet:?") {
		sourceKind = "magnet"
	}

	infoHash := strings.ToLower(strings.TrimSpace(attrs["infohash"]))
	if infoHash == "" && sourceKind == "magnet" {
		infoHash = vfsplugin.ExtractMagnetInfoHash(dlURL)
	}

	if sizeBytes <= 0 {
		if v, err := strconv.ParseInt(attrs["size"], 10, 64); err == nil && v > 0 {
			sizeBytes = v
		}
	}

	var seeders *int
	if rawSeed, ok := attrs["seeders"]; ok && rawSeed != "" {
		if v, err := strconv.Atoi(rawSeed); err == nil && v >= 0 {
			seeders = &v
		}
	}
	var leechers *int
	if rawLeech, ok := attrs["leechers"]; ok && rawLeech != "" {
		if v, err := strconv.Atoi(rawLeech); err == nil && v >= 0 {
			leechers = &v
		}
	} else if rawPeers, ok := attrs["peers"]; ok && rawPeers != "" && seeders != nil {
		if p, err := strconv.Atoi(rawPeers); err == nil && p >= *seeders {
			l := p - *seeders
			leechers = &l
		}
	}

	var downloadFactor *float64
	if rawFactor, ok := attrs["downloadvolumefactor"]; ok && rawFactor != "" {
		if f, err := strconv.ParseFloat(rawFactor, 64); err == nil && f >= 0 {
			downloadFactor = &f
		}
	}

	// Explicit tri-state H&R: only trust explicit ratio/seedtime requirements.
	var hitAndRun *bool
	if rawMinRatio, ok := attrs["minimumratio"]; ok && rawMinRatio != "" {
		if f, err := strconv.ParseFloat(rawMinRatio, 64); err == nil && f > 0 {
			v := true
			hitAndRun = &v
		}
	}
	if hitAndRun == nil {
		if rawMinSeed, ok := attrs["minimumseedtime"]; ok && rawMinSeed != "" {
			if sec, err := strconv.ParseInt(rawMinSeed, 10, 64); err == nil && sec > 0 {
				v := true
				hitAndRun = &v
			}
		}
	}

	imdbID := normalizeIMDb(attrs["imdbid"])
	if imdbID == "" {
		if m := imdbRE.FindStringSubmatch(ri.Description + " " + detailURL); len(m) > 1 {
			imdbID = strings.ToLower(m[1])
		}
	}
	doubanID := strings.TrimSpace(attrs["doubanid"])
	if doubanID == "" {
		if m := doubanRE.FindStringSubmatch(ri.Description); len(m) > 1 {
			doubanID = m[1]
		}
	}
	tmdbID, _ := strconv.Atoi(strings.TrimSpace(attrs["tmdbid"]))

	extID := strings.TrimSpace(ri.GUID)
	if extID == "" {
		extID = infoHash
	}
	if extID == "" {
		sum := sha256.Sum256([]byte(dlURL + "|" + strings.TrimSpace(ri.Title)))
		extID = "rss-" + hex.EncodeToString(sum[:8])
	}

	pubAt := parseRSSPubDate(ri.PubDate)
	cat := inferCategory(ri.Category, attrCats)

	return vfsplugin.SourceItem{
		ExternalID:     extID,
		SourceKind:     sourceKind,
		Provider:       t.providerLabel,
		Category:       cat,
		Title:          strings.TrimSpace(ri.Title),
		DetailURL:      detailURL,
		DownloadURL:    dlURL,
		InfoHash:       infoHash,
		IMDbID:         imdbID,
		DoubanID:       doubanID,
		TMDBID:         tmdbID,
		SizeBytes:      sizeBytes,
		Seeders:        seeders,
		Leechers:       leechers,
		PublishedAt:    pubAt,
		DownloadFactor: downloadFactor,
		HitAndRun:      hitAndRun,
	}
}

func normalizeIMDb(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "tt") {
		return s
	}
	if _, err := strconv.Atoi(s); err == nil && len(s) >= 6 {
		return "tt" + s
	}
	return ""
}

func parseRSSPubDate(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	layouts := []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		time.RFC3339,
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05",
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
	}
	for _, layout := range layouts {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.UTC().Unix()
		}
	}
	return 0
}

func inferCategory(cats []string, attrCats []string) string {
	all := make([]string, 0, len(cats)+len(attrCats))
	all = append(all, cats...)
	all = append(all, attrCats...)
	// First pass: check more specific categories (anime / documentary) before broad movie/tv buckets.
	for _, c := range all {
		cl := strings.ToLower(strings.TrimSpace(c))
		if cl == "5070" || strings.Contains(cl, "anime") || strings.Contains(cl, "动漫") {
			return "anime"
		}
		if cl == "5080" || cl == "2080" || strings.Contains(cl, "doc") || strings.Contains(cl, "纪录") {
			return "documentary"
		}
	}
	for _, c := range all {
		cl := strings.ToLower(strings.TrimSpace(c))
		if n, err := strconv.Atoi(cl); err == nil {
			if n >= 2000 && n < 3000 {
				return "movie"
			}
			if n >= 5000 && n < 6000 {
				return "tv"
			}
		}
		if strings.Contains(cl, "movie") || strings.Contains(cl, "电影") {
			return "movie"
		}
		if strings.Contains(cl, "tv") || strings.Contains(cl, "剧") {
			return "tv"
		}
	}
	return ""
}

func extraString(extra map[string]any, key string) string {
	if extra == nil {
		return ""
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	default:
		return fmt.Sprintf("%v", val)
	}
}

func main() {
	vfsplugin.ServeCLI(&torznabPlugin{})
}
