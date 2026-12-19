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
	"math"
	"net/http"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	pluginID      = "anime"
	pluginVersion = "1.0.0"

	siteMikan = "mikan"
	siteNyaa  = "nyaa"
	siteDMHY  = "dmhy"
)

var (
	mikanHashRE     = regexp.MustCompile(`(?i)/([0-9a-f]{40})\.torrent(?:[?#]|$)`)
	animeFreeFactor = 0.0
	animeNoHR       = false
)

type sitePreset struct {
	ID          string
	DisplayName string
	DefaultBase string
}

var sitePresets = map[string]sitePreset{
	siteMikan: {
		ID:          siteMikan,
		DisplayName: "蜜柑计划 (Mikan)",
		DefaultBase: "https://mikanani.me",
	},
	siteNyaa: {
		ID:          siteNyaa,
		DisplayName: "Nyaa",
		DefaultBase: "https://nyaa.si",
	},
	siteDMHY: {
		ID:          siteDMHY,
		DisplayName: "动漫花园 (DMHY)",
		DefaultBase: "https://share.dmhy.org",
	},
}

type animePlugin struct{}

func (p *animePlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          pluginID,
		Category:    vfsplugin.CategorySource,
		DisplayName: "动漫 / 公开 BT 源",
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
			APIQPS:         1.0,
			MinIntervalSec: 1.5,
			JitterRatio:    0.2,
			MaxConcurrent:  2,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{
					Key:      "site",
					Label:    "站点预设",
					Type:     "select",
					Required: true,
					Default:  siteMikan,
					Options:  []string{siteMikan, siteNyaa, siteDMHY},
					Help:     "mikan = 蜜柑计划；nyaa = Nyaa.si；dmhy = 动漫花园。所有公开 BT 条目自动标记免流、无 H&R",
				},
				{
					Key:         "base_url",
					Label:       "站点地址 / 镜像域名（可选）",
					Type:        "url",
					Required:    false,
					Placeholder: "留空自动使用所选站点官方地址（如 https://mikanani.me / https://nyaa.si / https://share.dmhy.org）",
					Help:        "需要切换镜像域名时填写（如 https://mikanime.tv），留空按站点预设自动填充",
				},
				{
					Key:         "custom_rss_url",
					Label:       "自定义 RSS 订阅链接（可选）",
					Type:        "url",
					Required:    false,
					Placeholder: "如蜜柑计划「我的订阅」或单部番剧/字幕组 RSS 链接",
					Help:        "填写后被动 Feed 轮询优先拉取此链接；主动搜索仍自动调用所选站点的搜索接口",
				},
				{
					Key:         "subgroups",
					Label:       "字幕组 / 发布组白名单（可选）",
					Type:        "text",
					Placeholder: "LoliHouse,ANi,桜都字幕组,北宇治字幕组",
					Help:        "逗号分隔，不区分大小写；留空不限制，填写后仅保留标题或发布者命中任一关键词的条目",
				},
				{
					Key:         "exclude_keywords",
					Label:       "排除关键词（可选）",
					Type:        "text",
					Placeholder: "720p,Baha,繁日双语",
					Help:        "逗号分隔，命中任一关键词的条目将被过滤",
				},
				{
					Key:         "nyaa_category",
					Label:       "Nyaa 分类代码（仅 Nyaa 生效）",
					Type:        "text",
					Default:     "1_0",
					Placeholder: "1_0(全部动漫) / 1_2(英翻) / 1_3(非英文) / 1_4(生肉) / 0_0(全站)",
					Help:        "选择 Nyaa 站点时附加的 c 参数，默认 1_0",
				},
				{
					Key:     "nyaa_filter",
					Label:   "Nyaa 过滤模式（仅 Nyaa 生效）",
					Type:    "select",
					Default: "0",
					Options: []string{"0", "1", "2"},
					Help:    "0 = 全部；1 = 排除重制；2 = 仅认证发布组",
				},
				{
					Key:         "proxy_url",
					Label:       "独立代理地址（可选，留空跟随系统代理）",
					Type:        "text",
					Placeholder: "留空自动继承系统代理；填 direct 强制直连；或填 http://IP:端口 / socks5://IP:端口",
					Help:        "拉取 RSS 与下载 .torrent 均共用此代理配置",
				},
				{
					Key:     "timeout_sec",
					Label:   "请求超时（秒）",
					Type:    "number",
					Default: 25,
				},
			},
		},
	}
}

func (p *animePlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	site := normalizeSite(extraString(cfg.Extra, "site"))
	preset, ok := sitePresets[site]
	if !ok {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不支持的动漫/公开 BT 站点预设: %q（仅支持 mikan / nyaa / dmhy）", site)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = preset.DefaultBase
	}
	parsedBase, err := neturl.Parse(baseURL)
	if err != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "站点地址无效: %s", baseURL)
	}

	customRSS := strings.TrimSpace(extraString(cfg.Extra, "custom_rss_url"))
	if customRSS != "" {
		parsedRSS, rErr := neturl.Parse(customRSS)
		if rErr != nil || parsedRSS.Scheme == "" || parsedRSS.Host == "" {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "自定义 RSS 链接无效: %s", customRSS)
		}
	}

	nyaaCategory := strings.TrimSpace(extraString(cfg.Extra, "nyaa_category"))
	if nyaaCategory == "" {
		nyaaCategory = "1_0"
	}
	nyaaFilter := strings.TrimSpace(extraString(cfg.Extra, "nyaa_filter"))
	if nyaaFilter != "1" && nyaaFilter != "2" {
		nyaaFilter = "0"
	}

	timeout := 25 * time.Second
	if raw := extraInt(cfg.Extra, "timeout_sec"); raw > 0 {
		timeout = time.Duration(raw) * time.Second
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 32
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.ForceAttemptHTTP2 = true
	if cfg.InsecureTLS {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{}
		}
		tr.TLSClientConfig.InsecureSkipVerify = true
	}

	proxySource := extraString(cfg.Extra, "_proxy_source")
	if proxyRaw := extraString(cfg.Extra, "proxy_url"); proxyRaw != "" {
		switch strings.ToLower(proxyRaw) {
		case "direct", "none", "off":
			tr.Proxy = nil
			proxySource = "direct"
		default:
			pu, pErr := neturl.Parse(proxyRaw)
			if pErr != nil || pu.Scheme == "" || pu.Host == "" {
				return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "代理地址格式无效（%q），请填写完整地址如 http://127.0.0.1:7890 / socks5://127.0.0.1:7891 或填 direct 强制直连", proxyRaw)
			}
			tr.Proxy = http.ProxyURL(pu)
			if proxySource == "" {
				proxySource = "instance"
			}
		}
	}

	providerLabel := preset.ID
	if customProvider := strings.TrimSpace(extraString(cfg.Extra, "provider_label")); customProvider != "" {
		providerLabel = customProvider
	}

	return &animeInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind(pluginID),
			Name:       strings.TrimSpace(cfg.Name),
		},
		site:            site,
		preset:          preset,
		baseURL:         baseURL,
		customRSSURL:    customRSS,
		subgroups:       splitKeywords(extraString(cfg.Extra, "subgroups")),
		excludeKeywords: splitKeywords(extraString(cfg.Extra, "exclude_keywords")),
		nyaaCategory:    nyaaCategory,
		nyaaFilter:      nyaaFilter,
		providerLabel:   providerLabel,
		proxySource:     proxySource,
		userAgent:       "Hexgate-AnimeBT/1.0",
		rssCache:        make(map[string]cachedRSSFeed),
		client: &http.Client{
			Transport: tr,
			Timeout:   timeout,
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

type cachedRSSFeed struct {
	etag            string
	lastModified    string
	rawCount        int
	items           []vfsplugin.SourceItem
	complete        bool
	hasFullRawCount bool
	cachedLimit     int
	fetchedAt       time.Time
}

type animeInstance struct {
	vfsplugin.BaseNonStorageInstance
	site            string
	preset          sitePreset
	baseURL         string
	customRSSURL    string
	subgroups       []string
	excludeKeywords []string
	nyaaCategory    string
	nyaaFilter      string
	providerLabel   string
	proxySource     string
	userAgent       string
	client          *http.Client

	rssCacheMu sync.RWMutex
	rssCache   map[string]cachedRSSFeed
}

func (a *animeInstance) Close() error {
	if a != nil && a.client != nil && a.client.Transport != nil {
		if tr, ok := a.client.Transport.(*http.Transport); ok && tr != nil {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (a *animeInstance) LoginCheck(ctx context.Context) error {
	diag, err := a.DiagnoseSource(ctx)
	if err != nil {
		return err
	}
	if !diag.OK {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s", diag.Message)
	}
	return nil
}

func (a *animeInstance) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	start := time.Now()
	targetURL := a.buildFeedURL()
	rawCount, items, err := a.fetchAndParseRSS(ctx, targetURL, 10, true)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: latency,
			Message:   fmt.Sprintf("%s 连通失败: %v", a.preset.DisplayName, err),
			Checks: []vfsplugin.DiagnoseCheck{
				{Name: "rss_fetch", OK: false, Message: err.Error()},
			},
		}, nil
	}
	msg := fmt.Sprintf("%s 连通正常，拉取 %d 条，过滤后 %d 条", a.preset.DisplayName, rawCount, len(items))
	if a.proxySource != "" {
		msg += fmt.Sprintf("（代理: %s）", a.proxySource)
	}
	return &vfsplugin.SourceDiagnoseResponse{
		OK:          true,
		LatencyMs:   latency,
		SampleCount: len(items),
		Message:     msg,
		Checks: []vfsplugin.DiagnoseCheck{
			{Name: "site", OK: true, Message: fmt.Sprintf("%s · %s", a.preset.DisplayName, targetURL)},
			{Name: "rss_fetch", OK: true, Message: fmt.Sprintf("原始 %d 条，匹配过滤规则 %d 条", rawCount, len(items))},
		},
	}, nil
}

func (a *animeInstance) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	_, items, err := a.fetchAndParseRSS(ctx, a.buildFeedURL(), limit, false)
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

func (a *animeInstance) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return a.FetchFeed(ctx, vfsplugin.SourceFeedRequest{Limit: req.Limit})
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	targetURL := a.buildSearchURL(q)
	_, items, err := a.fetchAndParseRSS(ctx, targetURL, limit, false)
	if err != nil {
		return nil, err
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

func (a *animeInstance) FetchSourcePayload(ctx context.Context, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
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
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "构造种子下载请求失败: %v", err)
	}
	httpReq.Header.Set("User-Agent", a.userAgent)

	resp, err := a.client.Do(httpReq)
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
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "站点拒绝下载种子: HTTP %d", resp.StatusCode)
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
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "种子 Bencode 校验失败（可能被站方风控拦截或返回了 HTML 页面）: %v", err)
	}
	return &vfsplugin.SourcePayloadResponse{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(raw),
		InfoHash:   meta.InfoHash,
		FileName:   meta.Name,
		SizeBytes:  meta.TotalSize,
	}, nil
}

func (a *animeInstance) buildFeedURL() string {
	if a.customRSSURL != "" {
		return a.customRSSURL
	}
	switch a.site {
	case siteMikan:
		return a.baseURL + "/RSS/Classic"
	case siteNyaa:
		q := neturl.Values{}
		q.Set("page", "rss")
		q.Set("c", a.nyaaCategory)
		q.Set("f", a.nyaaFilter)
		return a.baseURL + "/?" + q.Encode()
	case siteDMHY:
		return a.baseURL + "/topics/rss/rss.xml"
	default:
		return a.baseURL
	}
}

func (a *animeInstance) buildSearchURL(query string) string {
	switch a.site {
	case siteMikan:
		q := neturl.Values{}
		q.Set("searchstr", query)
		return a.baseURL + "/RSS/Search?" + q.Encode()
	case siteNyaa:
		q := neturl.Values{}
		q.Set("page", "rss")
		q.Set("q", query)
		q.Set("c", a.nyaaCategory)
		q.Set("f", a.nyaaFilter)
		return a.baseURL + "/?" + q.Encode()
	case siteDMHY:
		q := neturl.Values{}
		q.Set("keyword", query)
		return a.baseURL + "/topics/rss/rss.xml?" + q.Encode()
	default:
		return a.baseURL
	}
}

type mikanTorrentMeta struct {
	Link          string `xml:"link"`
	ContentLength string `xml:"contentLength"`
	PubDate       string `xml:"pubDate"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length string `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type rssItem struct {
	Title     string            `xml:"title"`
	GUID      string            `xml:"guid"`
	Link      string            `xml:"link"`
	Author    string            `xml:"author"`
	PubDate   string            `xml:"pubDate"`
	Category  []string          `xml:"category"`
	Enclosure []rssEnclosure    `xml:"enclosure"`
	Torrent   *mikanTorrentMeta `xml:"torrent"`
	// Nyaa namespace elements (xmlns:nyaa="https://nyaa.si/xmlns/nyaa")
	NyaaSeeders    string `xml:"seeders"`
	NyaaLeechers   string `xml:"leechers"`
	NyaaInfoHash   string `xml:"infoHash"`
	NyaaCategoryID string `xml:"categoryId"`
	NyaaCategory   string `xml:"https://nyaa.si/xmlns/nyaa category"`
	NyaaSize       string `xml:"size"`
}

func (a *animeInstance) parseRSSStream(r io.Reader, limit int, countAll bool) (int, []vfsplugin.SourceItem, error) {
	rawCount, out, _, err := a.parseRSSStreamDetailed(r, limit, countAll)
	return rawCount, out, err
}

func (a *animeInstance) parseRSSStreamDetailed(r io.Reader, limit int, countAll bool) (int, []vfsplugin.SourceItem, bool, error) {
	dec := xml.NewDecoder(r)
	rawCount := 0
	initCap := 16
	if limit > 0 && limit < 128 {
		initCap = limit
	}
	out := make([]vfsplugin.SourceItem, 0, initCap)
	sawRSS := false
	truncated := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, nil, false, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "rss" {
			sawRSS = true
			continue
		}
		if se.Name.Local != "item" {
			continue
		}
		if limit > 0 && len(out) >= limit {
			truncated = true
			if !countAll {
				break
			}
			rawCount++
			if err := dec.Skip(); err != nil {
				return 0, nil, false, err
			}
			continue
		}
		rawCount++
		var ri rssItem
		if err := dec.DecodeElement(&ri, &se); err != nil {
			return 0, nil, false, err
		}
		if !a.matchesFilter(ri) {
			continue
		}
		item := a.convertRSSItem(ri)
		if item.Title == "" || item.DownloadURL == "" {
			continue
		}
		out = append(out, item)
	}
	if !sawRSS {
		return 0, nil, false, fmt.Errorf("missing <rss> root element")
	}
	return rawCount, out, truncated, nil
}

func (a *animeInstance) fetchAndParseRSS(ctx context.Context, targetURL string, limit int, countAll bool) (int, []vfsplugin.SourceItem, error) {
	var cached cachedRSSFeed
	var hasCached bool
	a.rssCacheMu.RLock()
	if a.rssCache != nil {
		cached, hasCached = a.rssCache[targetURL]
	}
	a.rssCacheMu.RUnlock()

	canUseCache := hasCached &&
		(cached.complete || (limit > 0 && cached.cachedLimit >= limit)) &&
		(!countAll || cached.hasFullRawCount)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "创建请求失败: %v", err)
	}
	httpReq.Header.Set("User-Agent", a.userAgent)
	httpReq.Header.Set("Accept", "application/rss+xml, application/xml, text/xml;q=0.9, */*;q=0.8")
	if canUseCache {
		if cached.etag != "" {
			httpReq.Header.Set("If-None-Match", cached.etag)
		}
		if cached.lastModified != "" {
			httpReq.Header.Set("If-Modified-Since", cached.lastModified)
		}
	}

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return 0, nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 %s RSS 失败: %v", a.preset.DisplayName, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && canUseCache {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		items := cached.items
		if limit > 0 && len(items) > limit {
			items = items[:limit]
		}
		cloned := make([]vfsplugin.SourceItem, len(items))
		copy(cloned, items)
		return cached.rawCount, cloned, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		return 0, nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "站点拒绝访问: HTTP %d（可尝试切换镜像或配置代理）", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		return 0, nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "触发站点限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		return 0, nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "站点返回 HTTP %d", resp.StatusCode)
	}

	rawCount, out, truncated, err := a.parseRSSStreamDetailed(io.LimitReader(resp.Body, 16*1024*1024), limit, countAll)
	if err != nil {
		return 0, nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 RSS XML 失败（请检查地址、镜像或代理是否返回了验证页）: %v", err)
	}
	// Drain any remaining unread bytes cleanly if early-stopped so HTTP keep-alive can reuse the connection.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256<<10))

	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	lastMod := strings.TrimSpace(resp.Header.Get("Last-Modified"))
	if etag != "" || lastMod != "" {
		complete := !truncated
		hasFullRawCount := complete || countAll
		stored := make([]vfsplugin.SourceItem, len(out))
		copy(stored, out)
		a.rssCacheMu.Lock()
		if a.rssCache == nil {
			a.rssCache = make(map[string]cachedRSSFeed)
		}
		existing, existed := a.rssCache[targetURL]
		sameValidator := existed && existing.etag == etag && existing.lastModified == lastMod
		shouldStore := true
		if sameValidator {
			if existing.complete && !complete {
				shouldStore = false
			} else if !complete && existing.cachedLimit > limit {
				shouldStore = false
			} else if existing.hasFullRawCount && !hasFullRawCount && existing.cachedLimit >= limit {
				shouldStore = false
			}
		}
		if shouldStore {
			if len(a.rssCache) >= 64 && !existed {
				clear(a.rssCache)
			}
			a.rssCache[targetURL] = cachedRSSFeed{
				etag:            etag,
				lastModified:    lastMod,
				rawCount:        rawCount,
				items:           stored,
				complete:        complete,
				hasFullRawCount: hasFullRawCount,
				cachedLimit:     limit,
				fetchedAt:       time.Now(),
			}
		}
		a.rssCacheMu.Unlock()
	}
	return rawCount, out, nil
}

func (a *animeInstance) matchesFilter(ri rssItem) bool {
	if len(a.subgroups) == 0 && len(a.excludeKeywords) == 0 {
		return true
	}
	haystack := strings.ToLower(strings.TrimSpace(ri.Title + " " + ri.Author))
	if len(a.subgroups) > 0 {
		matched := false
		for _, kw := range a.subgroups {
			if strings.Contains(haystack, kw) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, ex := range a.excludeKeywords {
		if strings.Contains(haystack, ex) {
			return false
		}
	}
	return true
}

func (a *animeInstance) convertRSSItem(ri rssItem) vfsplugin.SourceItem {
	title := strings.TrimSpace(ri.Title)
	dlURL := ""
	var sizeBytes int64

	for _, enc := range ri.Enclosure {
		if n := parsePositiveInt64(enc.Length); n > 0 && sizeBytes == 0 {
			sizeBytes = n
		}
		if u := strings.TrimSpace(enc.URL); u != "" {
			encType := strings.ToLower(strings.TrimSpace(enc.Type))
			uLower := strings.ToLower(u)
			if strings.Contains(encType, "bittorrent") || strings.HasPrefix(uLower, "magnet:?") || strings.Contains(uLower, ".torrent") {
				dlURL = u
				break
			}
			if dlURL == "" {
				dlURL = u
			}
		}
	}

	// Nyaa puts .torrent download URL in <link> and detail page in <guid>.
	if dlURL == "" {
		if a.site == siteNyaa {
			dlURL = strings.TrimSpace(ri.Link)
		} else if ri.Torrent != nil && strings.TrimSpace(ri.Torrent.Link) != "" {
			dlURL = strings.TrimSpace(ri.Torrent.Link)
		} else {
			dlURL = strings.TrimSpace(ri.Link)
		}
	}

	guidTrimmed := strings.TrimSpace(ri.GUID)
	linkTrimmed := strings.TrimSpace(ri.Link)
	guidIsHTTP := len(guidTrimmed) >= 4 && strings.EqualFold(guidTrimmed[:4], "http")
	detailURL := ""
	if a.site == siteNyaa && guidIsHTTP {
		detailURL = guidTrimmed
	}
	if detailURL == "" && linkTrimmed != "" && linkTrimmed != dlURL {
		detailURL = linkTrimmed
	}
	if detailURL == "" && guidIsHTTP {
		detailURL = guidTrimmed
	}

	// Size resolution across Mikan (<torrent><contentLength>), enclosure length, and Nyaa (<nyaa:size>).
	if sizeBytes <= 0 && ri.Torrent != nil {
		sizeBytes = parsePositiveInt64(ri.Torrent.ContentLength)
	}
	if sizeBytes <= 0 && strings.TrimSpace(ri.NyaaSize) != "" {
		sizeBytes = parseHumanSizeBytes(ri.NyaaSize)
	}

	sourceKind := "torrent"
	if len(dlURL) >= 8 && strings.EqualFold(dlURL[:8], "magnet:?") {
		sourceKind = "magnet"
	}

	infoHash := strings.ToLower(strings.TrimSpace(ri.NyaaInfoHash))
	if infoHash == "" && sourceKind == "magnet" {
		infoHash = vfsplugin.ExtractMagnetInfoHash(dlURL)
	}
	if infoHash == "" && a.site == siteMikan {
		if m := mikanHashRE.FindStringSubmatch(dlURL); len(m) == 2 {
			infoHash = strings.ToLower(m[1])
		}
	}

	var seeders *int
	if s := strings.TrimSpace(ri.NyaaSeeders); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			seeders = &v
		}
	}
	var leechers *int
	if s := strings.TrimSpace(ri.NyaaLeechers); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			leechers = &v
		}
	}

	pubAt := parseFlexiblePubDate(ri.PubDate)
	if pubAt == 0 && ri.Torrent != nil {
		pubAt = parseFlexiblePubDate(ri.Torrent.PubDate)
	}

	extID := guidTrimmed
	if extID == "" {
		extID = infoHash
	}
	if extID == "" {
		sum := sha256.Sum256([]byte(a.site + "|" + dlURL + "|" + title))
		extID = a.site + "-" + hex.EncodeToString(sum[:8])
	}

	subtitle := strings.TrimSpace(ri.Author)
	if subtitle == "" {
		subtitle = strings.TrimSpace(ri.NyaaCategory)
	}

	return vfsplugin.SourceItem{
		ExternalID:     extID,
		SourceKind:     sourceKind,
		Provider:       a.providerLabel,
		Category:       a.inferCategory(ri),
		Title:          title,
		Subtitle:       subtitle,
		DetailURL:      detailURL,
		DownloadURL:    dlURL,
		InfoHash:       infoHash,
		SizeBytes:      sizeBytes,
		Seeders:        seeders,
		Leechers:       leechers,
		PublishedAt:    pubAt,
		DownloadFactor: &animeFreeFactor,
		HitAndRun:      &animeNoHR,
	}
}

func (a *animeInstance) inferCategory(ri rssItem) string {
	if a.site == siteNyaa {
		cid := strings.TrimSpace(ri.NyaaCategoryID)
		switch {
		case strings.HasPrefix(cid, "1_"):
			return "anime"
		case strings.HasPrefix(cid, "4_"):
			return "tv"
		case cid != "":
			return "other"
		}
	}
	for _, c := range ri.Category {
		cl := strings.ToLower(strings.TrimSpace(c))
		if strings.Contains(cl, "日劇") || strings.Contains(cl, "日剧") || strings.Contains(cl, "特攝") || strings.Contains(cl, "特摄") {
			return "tv"
		}
	}
	return "anime"
}

func normalizeSite(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "mikan", "mikanani", "mikanime":
		return siteMikan
	case "nyaa", "nyaa.si":
		return siteNyaa
	case "dmhy", "share.dmhy.org":
		return siteDMHY
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func splitKeywords(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	replacer := strings.NewReplacer("，", ",", "、", ",", "\n", ",", "\r", ",", ";", ",", "；", ",")
	parts := strings.Split(replacer.Replace(raw), ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		clean := strings.ToLower(strings.TrimSpace(part))
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func parsePositiveInt64(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 {
		return v
	}
	return 0
}

func parseHumanSizeBytes(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	numEnd := 0
	dotSeen := false
	for numEnd < len(s) {
		c := s[numEnd]
		if c >= '0' && c <= '9' {
			numEnd++
			continue
		}
		if c == '.' && !dotSeen && numEnd > 0 {
			dotSeen = true
			numEnd++
			continue
		}
		break
	}
	if numEnd == 0 || s[numEnd-1] == '.' {
		return 0
	}
	val, err := strconv.ParseFloat(s[:numEnd], 64)
	if err != nil || val <= 0 {
		return 0
	}
	unit := strings.ToLower(strings.TrimSpace(s[numEnd:]))
	var mult float64
	switch unit {
	case "b":
		mult = 1
	case "kib":
		mult = 1024
	case "kb":
		mult = 1000
	case "mib":
		mult = 1024 * 1024
	case "mb":
		mult = 1000 * 1000
	case "gib":
		mult = 1024 * 1024 * 1024
	case "gb":
		mult = 1000 * 1000 * 1000
	case "tib":
		mult = 1024 * 1024 * 1024 * 1024
	case "tb":
		mult = 1000 * 1000 * 1000 * 1000
	default:
		return 0
	}
	return int64(math.Round(val * mult))
}

var animePubDateLayouts = [...]string{
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	time.RFC3339,
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05 -0700",
	"2006-01-02 15:04:05",
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
}

func parseFlexiblePubDate(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	for _, layout := range animePubDateLayouts {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.UTC().Unix()
		}
	}
	return 0
}

func extraString(extra map[string]any, key string) string {
	if extra == nil {
		return ""
	}
	if s, ok := extra[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func extraInt(extra map[string]any, key string) int {
	if extra == nil {
		return 0
	}
	switch v := extra[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n
	default:
		return 0
	}
}

func main() {
	vfsplugin.ServeCLI(&animePlugin{})
}
