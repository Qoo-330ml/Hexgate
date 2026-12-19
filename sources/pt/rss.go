package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

var (
	rePasskeyParam = regexp.MustCompile(`(?i)passkey=([a-f0-9]{16,64})`)
	rePasskeyLabel = regexp.MustCompile(`(?is)(?:密钥|密匙|passkey)(?:\s*[\(（][^)）]{0,40}[\)）])?[^a-z0-9]{0,40}\b([a-f0-9]{32,64})\b`)
	reDetailSeeder = regexp.MustCompile(`(?i)(\d+)\s*(?:个做种者|个做种|做种者|做种中|seeders?|seeding)`)
	reDetailLeech  = regexp.MustCompile(`(?i)(\d+)\s*(?:个下载者|个下载|下载者|leechers?)`)
	rePeerPair     = regexp.MustCompile(`(?is)(?:同伴|peers?)\D{0,40}(\d+)\s*(?:个做种者|seeders?)\D{0,30}(\d+)\s*(?:个下载者|leechers?)`)
	reRSSFreeTag   = regexp.MustCompile(`(?i)(?:\[(?:2x\s*)?free\]|\[免费\]|\[2x免费\]|pro_free)`)
	reRSSHalfTag   = regexp.MustCompile(`(?i)(?:\[(?:2x\s*)?50%\]|\[半价\]|pro_50pctdown)`)
	reRSSHRTag     = regexp.MustCompile(`(?i)(?:\[h&r\]|hit\s*(?:and|&)\s*run|hitandrun)`)
	reHTMLTags     = regexp.MustCompile(`<[^>]+>`)
)

type rssDocument struct {
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
	GUID        string `xml:"guid"`
	Category    string `xml:"category"`
	Enclosure   struct {
		URL    string `xml:"url,attr"`
		Length string `xml:"length,attr"`
		Type   string `xml:"type,attr"`
	} `xml:"enclosure"`
}

func (p *ptInstance) effectiveFeedMode() string {
	switch strings.ToLower(strings.TrimSpace(p.feedMode)) {
	case "rss_only", "web_only", "auto":
		return strings.ToLower(strings.TrimSpace(p.feedMode))
	default:
		return "auto"
	}
}

func (p *ptInstance) effectivePasskey(ctx context.Context) string {
	pk, _ := p.discoverPasskey(ctx, false)
	return pk
}

func (p *ptInstance) discoverPasskey(ctx context.Context, force bool) (string, bool) {
	pk, discovered, _, _ := p.discoverPasskeyWithReason(ctx, force)
	return pk, discovered
}

func (p *ptInstance) discoverPasskeyWithReason(ctx context.Context, force bool) (string, bool, string, bool) {
	if !force {
		if pk := strings.TrimSpace(p.passkey); pk != "" {
			return pk, false, "", false
		}
		p.rssMu.Lock()
		cached := p.discoveredPasskey
		triedAt := p.passkeyTriedAt
		inFlight := p.passkeyInFlight
		p.rssMu.Unlock()
		if cached != "" {
			return cached, true, "", false
		}
		// Retry passkey discovery at most once every 30 minutes if unavailable.
		if !triedAt.IsZero() && time.Since(triedAt) < 30*time.Minute {
			return "", false, "", false
		}
		// Coalesce concurrent cold-start passkey discoveries instead of hitting usercp.php twice.
		if inFlight != nil {
			select {
			case <-ctx.Done():
				return "", false, ctx.Err().Error(), false
			case <-inFlight:
			}
			p.rssMu.Lock()
			cached = p.discoveredPasskey
			p.rssMu.Unlock()
			if cached != "" {
				return cached, true, "", false
			}
			return "", false, "", false
		}
	}
	if strings.TrimSpace(p.cookie) == "" || strings.TrimSpace(p.baseURL) == "" || p.siteCfg.AutoRSSDisabled {
		if pk := strings.TrimSpace(p.passkey); pk != "" {
			return pk, false, "", false
		}
		return "", false, "", false
	}

	var myFlight chan struct{}
	if !force {
		p.rssMu.Lock()
		if p.discoveredPasskey != "" {
			cached := p.discoveredPasskey
			p.rssMu.Unlock()
			return cached, true, "", false
		}
		if ch := p.passkeyInFlight; ch != nil {
			p.rssMu.Unlock()
			select {
			case <-ctx.Done():
				return "", false, ctx.Err().Error(), false
			case <-ch:
			}
			p.rssMu.Lock()
			cached := p.discoveredPasskey
			p.rssMu.Unlock()
			if cached != "" {
				return cached, true, "", false
			}
			return "", false, "", false
		}
		myFlight = make(chan struct{})
		p.passkeyInFlight = myFlight
		p.rssMu.Unlock()
		defer func() {
			p.rssMu.Lock()
			if p.passkeyInFlight == myFlight {
				p.passkeyInFlight = nil
			}
			close(myFlight)
			p.rssMu.Unlock()
		}()
	}

	pk, reason, confirmed := p.discoverPasskeyFromPath(ctx, "/usercp.php")
	if pk == "" {
		pk2, reason2, confirmed2 := p.discoverPasskeyFromPath(ctx, "/getrss.php")
		pk = pk2
		confirmed = confirmed || confirmed2
		if reason == "" {
			reason = reason2
		}
	}
	p.rssMu.Lock()
	p.passkeyTriedAt = time.Now()
	if pk != "" {
		p.discoveredPasskey = pk
	}
	p.rssMu.Unlock()
	if pk != "" {
		return pk, true, "", confirmed
	}
	if existing := strings.TrimSpace(p.passkey); existing != "" {
		return existing, false, "", confirmed
	}
	return "", false, reason, confirmed
}

func (p *ptInstance) discoverPasskeyFromUserCP(ctx context.Context) string {
	pk, _, _ := p.discoverPasskeyFromPath(ctx, "/usercp.php")
	return pk
}

func (p *ptInstance) discoverPasskeyFromPath(ctx context.Context, pagePath string) (string, string, bool) {
	targetURL := strings.TrimRight(p.baseURL, "/") + pagePath
	resp, raw, confirmed, err := p.fetchNexusPage(ctx, targetURL, 2*1024*1024)
	if err != nil {
		return "", fmt.Sprintf("站点请求失败（请检查站点域名、SSL 证书或代理配置）: %v", err), confirmed
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Sprintf("站点返回 HTTP %d（可能被 Cloudflare 拦截或无权限访问 %s）", resp.StatusCode, pagePath), confirmed
	}
	body := string(raw)
	if m := rePasskeyParam.FindStringSubmatch(body); len(m) > 1 {
		return strings.TrimSpace(m[1]), "", confirmed
	}
	// Strip HTML tags and decode HTML entities (e.g. &nbsp;) to match adjacent "密钥 / Passkey <32-hex>" elements.
	plain := cleanSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(body, " ")))
	if m := rePasskeyLabel.FindStringSubmatch(plain); len(m) > 1 {
		return strings.TrimSpace(m[1]), "", confirmed
	}
	return "", p.diagnosePasskeyPageReason(resp, body), confirmed
}

func (p *ptInstance) diagnosePasskeyPageReason(resp *http.Response, body string) string {
	finalURL := ""
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		finalURL = strings.ToLower(resp.Request.URL.String())
	}
	lowerBody := strings.ToLower(body)
	if strings.Contains(finalURL, "login.php") || strings.Contains(lowerBody, "takelogin.php") {
		return "Cookie 可能已失效或未登录（站点已跳转登录页），请重新同步 Cookie"
	}
	if isMandatoryAnnouncementPage(resp, body) {
		if hasVerificationChallenge(body) {
			return "站点存在带验证码的强制公告，请先在浏览器打开站点首页完成确认后重试"
		}
		if !p.autoConfirmAnnouncement {
			return "站点存在未确认的强制公告（已关闭自动确认），请开启“自动确认站点强制公告”或在浏览器确认后重试"
		}
		return "站点存在未确认的强制公告（未能自动确认），请先在浏览器打开站点首页确认公告后重试"
	}
	return ""
}

func (p *ptInstance) discoverRSSAction(ctx context.Context, force bool) (*vfsplugin.ActionResponse, error) {
	customRSS := strings.TrimSpace(p.rssURL)
	if p.siteCfg.Driver != "nexusphp" {
		channel := p.siteCfg.Driver
		if customRSS != "" && p.effectiveFeedMode() != "web_only" {
			channel = "custom_rss"
		}
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: fmt.Sprintf("站点 %s 使用 %s 驱动，无需从 Cookie 提取 passkey", p.siteCfg.ID, p.siteCfg.Driver),
			Data: map[string]any{
				"supported":         false,
				"auto_rss_disabled": false,
				"passkey":           "",
				"auto_rss_url":      "",
				"custom_rss_url":    customRSS,
				"effective_rss_url": customRSS,
				"feed_channel":      channel,
				"discovered":        false,
			},
		}, nil
	}
	if p.siteCfg.AutoRSSDisabled {
		channel := "web_torrents"
		if customRSS != "" && p.effectiveFeedMode() != "web_only" {
			channel = "custom_rss"
		}
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: fmt.Sprintf("站点 %s 不支持标准 passkey 自动拼接 RSS，请手填自定义 RSS 链接", p.siteCfg.ID),
			Data: map[string]any{
				"supported":         false,
				"auto_rss_disabled": true,
				"passkey":           strings.TrimSpace(p.passkey),
				"auto_rss_url":      "",
				"custom_rss_url":    customRSS,
				"effective_rss_url": customRSS,
				"feed_channel":      channel,
				"discovered":        false,
			},
		}, nil
	}

	pk, discovered, reason, announcementConfirmed := p.discoverPasskeyWithReason(ctx, force)
	if pk == "" {
		if reason != "" {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "未能从站点 %s 提取到 passkey：%s", p.siteCfg.ID, reason)
		}
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "未能从站点 %s 提取到 passkey（请检查 Cookie 是否有效、站点是否可访问，或手动填写 passkey / rss_url）", p.siteCfg.ID)
	}
	autoRSS, err := buildAutoRSSURL(p.baseURL, p.siteCfg, pk, 50)
	if err != nil {
		return nil, err
	}
	effectiveRSS := autoRSS
	channel := "auto_rss"
	if customRSS != "" {
		effectiveRSS = customRSS
		channel = "custom_rss"
	}
	if p.effectiveFeedMode() == "web_only" {
		channel = "web_torrents"
	}
	msg := fmt.Sprintf("已为站点 %s 自动生成标准 RSS 链接", p.siteCfg.ID)
	if discovered && announcementConfirmed {
		msg = fmt.Sprintf("已自动确认站点 %s 强制公告，并提取 passkey 生成 RSS 链接", p.siteCfg.ID)
	} else if discovered {
		msg = fmt.Sprintf("已从站点 %s 自动提取 passkey 并生成 RSS 链接", p.siteCfg.ID)
	}
	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: msg,
		Data: map[string]any{
			"supported":              true,
			"auto_rss_disabled":      false,
			"passkey":                pk,
			"auto_rss_url":           autoRSS,
			"custom_rss_url":         customRSS,
			"effective_rss_url":      effectiveRSS,
			"feed_channel":           channel,
			"discovered":             discovered,
			"announcement_confirmed": announcementConfirmed,
		},
	}, nil
}

func buildAutoRSSURL(baseURL string, cfg SiteConfig, passkey string, limit int) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "站点地址为空，无法自动拼接 RSS 链接")
	}
	if cfg.AutoRSSDisabled {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "站点 %s 不支持标准 passkey RSS 自动拼接，请手填 rss_url", cfg.ID)
	}
	pk := strings.TrimSpace(passkey)
	if pk == "" {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "缺少 passkey，无法自动拼接 RSS 链接")
	}
	rssPath := strings.TrimSpace(cfg.RSSPath)
	if rssPath == "" {
		rssPath = "/torrentrss.php"
	}
	if !strings.HasPrefix(rssPath, "/") {
		rssPath = "/" + rssPath
	}
	u, err := neturl.Parse(base + rssPath)
	if err != nil {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "构造 RSS 链接失败: %v", err)
	}
	q := u.Query()
	rows := limit
	if rows <= 0 {
		rows = 50
	}
	if rows > 100 {
		rows = 100
	}
	q.Set("rows", strconv.Itoa(rows))
	q.Set("linktype", "dl")
	q.Set("ismalldescr", "1")
	for k, v := range cfg.RSSQuery {
		if strings.TrimSpace(k) != "" {
			q.Set(strings.TrimSpace(k), v)
		}
	}
	q.Set("passkey", pk)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// resolveFeedRSSURL resolves the effective RSS URL according to priority:
// 1) explicit rss_url; 2) auto-built URL using passkey (configured or discovered from usercp.php).
func (p *ptInstance) resolveFeedRSSURL(ctx context.Context, limit int) (string, string) {
	if u := strings.TrimSpace(p.rssURL); u != "" {
		return u, "custom_rss"
	}
	if p.siteCfg.Driver != "nexusphp" || p.siteCfg.AutoRSSDisabled {
		return "", ""
	}
	pk := p.effectivePasskey(ctx)
	if pk == "" {
		return "", ""
	}
	u, err := buildAutoRSSURL(p.baseURL, p.siteCfg, pk, limit)
	if err != nil {
		return "", ""
	}
	return u, "auto_rss"
}

func (p *ptInstance) fetchNexusFeedSmart(ctx context.Context, req vfsplugin.SourceFeedRequest, useConditionalCache bool) (*vfsplugin.SourceItemsResponse, error) {
	mode := p.effectiveFeedMode()
	if mode != "web_only" {
		if rssURL, origin := p.resolveFeedRSSURL(ctx, req.Limit); rssURL != "" {
			res, err := p.fetchRSSFeed(ctx, rssURL, req, useConditionalCache)
			if err == nil {
				return res, nil
			}
			if mode == "rss_only" {
				return nil, err
			}
			// Auto mode: fall back to web torrents table if cookie is available.
			if strings.TrimSpace(p.cookie) != "" {
				webRes, webErr := p.feedNexusPHP(ctx, req)
				if webErr == nil {
					webRes.Warnings = append(webRes.Warnings, fmt.Sprintf("RSS(%s) 拉取失败已自动回退网页列表: %v", origin, err))
					return webRes, nil
				}
			}
			return nil, err
		}
		if mode == "rss_only" {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "站点 %s 已设为仅 RSS 模式，但未填写 rss_url 且无法获取 passkey", p.siteCfg.ID)
		}
	}
	return p.feedNexusPHP(ctx, req)
}

func (p *ptInstance) fetchRSSFeed(ctx context.Context, rssURL string, req vfsplugin.SourceFeedRequest, useConditionalCache bool) (*vfsplugin.SourceItemsResponse, error) {
	doFetch := func(withCookie bool) (*http.Response, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rssURL, nil)
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "构造 RSS 请求失败: %v", err)
		}
		httpReq.Header.Set("User-Agent", p.userAgent)
		httpReq.Header.Set("Accept", "application/rss+xml, application/xml, text/xml;q=0.9, */*;q=0.8")
		if withCookie && p.isTrustedOrigin(rssURL) && p.cookie != "" {
			httpReq.Header.Set("Cookie", p.cookie)
		}
		for k, v := range p.siteCfg.Headers {
			if strings.TrimSpace(k) != "" {
				httpReq.Header.Set(k, v)
			}
		}
		if useConditionalCache {
			p.rssMu.Lock()
			if p.rssCachedURL == rssURL {
				if p.rssETag != "" {
					httpReq.Header.Set("If-None-Match", p.rssETag)
				}
				if p.rssLastModified != "" {
					httpReq.Header.Set("If-Modified-Since", p.rssLastModified)
				}
			}
			p.rssMu.Unlock()
		}
		return p.client.Do(httpReq)
	}

	resp, err := doFetch(false)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 RSS 失败: %v", err)
	}
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && p.cookie != "" && p.isTrustedOrigin(rssURL) {
		resp.Body.Close()
		resp, err = doFetch(true)
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "重试带 Cookie 请求 RSS 失败: %v", err)
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return &vfsplugin.SourceItemsResponse{Items: []vfsplugin.SourceItem{}}, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "RSS 鉴权失败（请检查 rss_url 或 passkey）: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "RSS 触发站点限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "RSS 返回异常状态: HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取 RSS 响应失败: %v", err)
	}

	var doc rssDocument
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "解析 RSS XML 失败（可能返回了登录页或风控页）: %v", err)
	}

	if useConditionalCache {
		p.rssMu.Lock()
		p.rssCachedURL = rssURL
		p.rssETag = strings.TrimSpace(resp.Header.Get("ETag"))
		p.rssLastModified = strings.TrimSpace(resp.Header.Get("Last-Modified"))
		p.rssMu.Unlock()
	}

	loc := p.location()

	limit := req.Limit
	out := make([]vfsplugin.SourceItem, 0, len(doc.Channel.Items))
	for _, entry := range doc.Channel.Items {
		if limit > 0 && len(out) >= limit {
			break
		}
		item, ok := p.parseRSSItem(entry, loc)
		if !ok {
			continue
		}
		if req.SinceUnix > 0 && item.PublishedAt > 0 && item.PublishedAt < req.SinceUnix {
			continue
		}
		out = append(out, item)
	}
	return &vfsplugin.SourceItemsResponse{Items: out}, nil
}

func (p *ptInstance) parseRSSItem(entry rssItem, loc *time.Location) (vfsplugin.SourceItem, bool) {
	rawTitle := cleanSpace(entry.Title)
	if rawTitle == "" {
		return vfsplugin.SourceItem{}, false
	}

	title, subtitle := splitRSSTitleAndSubtitle(rawTitle)
	descPlain := cleanSpace(reHTMLTags.ReplaceAllString(entry.Description, " "))

	link := strings.TrimSpace(entry.Link)
	enclosureURL := strings.TrimSpace(entry.Enclosure.URL)
	guid := strings.TrimSpace(entry.GUID)

	var detailURL, downloadURL, extID string
	if enclosureURL != "" {
		downloadURL = resolveURL(p.baseURL, enclosureURL)
	}
	if link != "" {
		resolvedLink := resolveURL(p.baseURL, link)
		if strings.Contains(strings.ToLower(link), strings.ToLower(p.siteCfg.Selectors.DownloadHint)) {
			if downloadURL == "" {
				downloadURL = resolvedLink
			}
		} else {
			detailURL = resolvedLink
		}
	}
	for _, candidate := range []string{detailURL, downloadURL, link, guid} {
		if m := reTorrentID.FindStringSubmatch(candidate); len(m) > 1 {
			extID = m[1]
			break
		}
	}
	if extID == "" {
		extID = guid
	}
	if detailURL == "" && extID != "" && rePureDigits.MatchString(extID) && strings.TrimSpace(p.baseURL) != "" {
		detailURL = strings.TrimRight(p.baseURL, "/") + "/details.php?id=" + extID
	}
	if downloadURL == "" && extID != "" && rePureDigits.MatchString(extID) && strings.TrimSpace(p.baseURL) != "" {
		dlPath := p.siteCfg.DownloadPath
		if strings.Contains(dlPath, "%s") {
			downloadURL = resolveURL(p.baseURL, fmt.Sprintf(dlPath, extID))
		}
	}
	if downloadURL != "" && strings.TrimSpace(p.passkey) != "" && p.isTrustedOrigin(downloadURL) && !strings.Contains(strings.ToLower(downloadURL), "passkey=") {
		sep := "?"
		if strings.Contains(downloadURL, "?") {
			sep = "&"
		}
		downloadURL += sep + "passkey=" + neturl.QueryEscape(p.passkey)
	}
	if downloadURL == "" {
		return vfsplugin.SourceItem{}, false
	}

	var sizeBytes int64
	if l := strings.TrimSpace(entry.Enclosure.Length); l != "" {
		if n, err := strconv.ParseInt(l, 10, 64); err == nil && n > 0 {
			sizeBytes = n
		}
	}
	if sizeBytes == 0 {
		sizeBytes = parseHumanSize(rawTitle + " " + descPlain)
	}

	pubAt := parseRSSPubDate(entry.PubDate, loc)
	combinedMeta := rawTitle + " " + descPlain
	imdbID := ""
	if m := reIMDb.FindStringSubmatch(combinedMeta); len(m) > 1 {
		imdbID = strings.ToLower(m[1])
	}
	doubanID := ""
	if m := reDouban.FindStringSubmatch(combinedMeta); len(m) > 1 {
		doubanID = m[1]
	}

	// Only populate DownloadFactor / HitAndRun when explicitly signaled in RSS text;
	// keep nil otherwise so downstream detail hydration knows metadata is unverified.
	var downloadFactor *float64
	if reRSSFreeTag.MatchString(combinedMeta) {
		v := 0.0
		downloadFactor = &v
	} else if reRSSHalfTag.MatchString(combinedMeta) {
		v := 0.5
		downloadFactor = &v
	}
	var hitAndRun *bool
	if reRSSHRTag.MatchString(combinedMeta) {
		v := true
		hitAndRun = &v
	}

	return vfsplugin.SourceItem{
		ExternalID:     extID,
		SourceKind:     "torrent",
		Provider:       p.siteCfg.ID,
		Category:       inferRSSCategory(entry.Category),
		Title:          title,
		Subtitle:       subtitle,
		DetailURL:      detailURL,
		DownloadURL:    downloadURL,
		IMDbID:         imdbID,
		DoubanID:       doubanID,
		SizeBytes:      sizeBytes,
		PublishedAt:    pubAt,
		DownloadFactor: downloadFactor,
		HitAndRun:      hitAndRun,
	}, true
}

// splitRSSTitleAndSubtitle splits NexusPHP ismalldescr=1 titles such as
// "Movie.2025.2160p.WEB-DL[中文名 / 副标题]" into clean main title + subtitle.
func splitRSSTitleAndSubtitle(raw string) (string, string) {
	s := strings.TrimSpace(raw)
	if !strings.HasSuffix(s, "]") {
		return s, ""
	}
	openIdx := strings.LastIndex(s, "[")
	if openIdx <= 0 {
		return s, ""
	}
	mainPart := strings.TrimSpace(s[:openIdx])
	bracketPart := strings.TrimSpace(s[openIdx+1 : len(s)-1])
	if mainPart == "" || bracketPart == "" {
		return s, ""
	}
	// Heuristic: treat trailing [...] as subtitle when it contains non-ASCII characters (Chinese/Japanese/Korean)
	// or multi-word descriptive text (e.g., contains space or '/' or '|').
	hasNonASCII := false
	for _, r := range bracketPart {
		if r > 127 {
			hasNonASCII = true
			break
		}
	}
	if hasNonASCII || strings.ContainsAny(bracketPart, " /|") {
		return mainPart, bracketPart
	}
	return s, ""
}

func parseRSSPubDate(raw string, loc *time.Location) int64 {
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
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	}
	for _, layout := range layouts {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.UTC().Unix()
		}
		if loc != nil {
			if ts, err := time.ParseInLocation(layout, s, loc); err == nil {
				return ts.UTC().Unix()
			}
		}
	}
	return 0
}

func inferRSSCategory(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "":
		return ""
	case strings.Contains(s, "movie") || strings.Contains(s, "电影"):
		return "movie"
	case strings.Contains(s, "anime") || strings.Contains(s, "动漫") || strings.Contains(s, "动画"):
		return "anime"
	case strings.Contains(s, "doc") || strings.Contains(s, "纪录"):
		return "documentary"
	case strings.Contains(s, "tv") || strings.Contains(s, "series") || strings.Contains(s, "剧") || strings.Contains(s, "综艺"):
		return "tv"
	default:
		return "other"
	}
}

// GetSourceDetail implements vfsplugin.SourceDetailFetcher so Hexgate can lazily hydrate
// Free/discount, H&R, seeders, and IMDb/Douban metadata for RSS candidates that matched a subscription.
func (p *ptInstance) GetSourceDetail(ctx context.Context, req vfsplugin.SourceDetailRequest) (*vfsplugin.SourceItem, error) {
	if p.siteCfg.Driver == "mteam_api" {
		return p.getMTeamDetail(ctx, req)
	}
	return p.getNexusPHPDetail(ctx, req)
}

func (p *ptInstance) getNexusPHPDetail(ctx context.Context, req vfsplugin.SourceDetailRequest) (*vfsplugin.SourceItem, error) {
	detailURL := strings.TrimSpace(req.DetailURL)
	extID := strings.TrimSpace(req.ExternalID)
	if detailURL == "" && extID != "" {
		detailURL = strings.TrimRight(p.baseURL, "/") + "/details.php?id=" + neturl.QueryEscape(extID)
	}
	if detailURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "缺少 detail_url 或 external_id")
	}
	if !p.isTrustedOrigin(detailURL) {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "拒绝访问非本站详情地址: %s", detailURL)
	}
	if strings.TrimSpace(p.cookie) == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "站点 %s 未配置 Cookie，无法拉取详情页核验促销/H&R", p.siteCfg.ID)
	}

	resp, raw, _, err := p.fetchNexusPage(ctx, detailURL, 4*1024*1024)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求详情页失败: %v", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "详情页鉴权失败: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "详情页触发限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "详情页返回异常状态: HTTP %d", resp.StatusCode)
	}
	if resp.Request != nil && resp.Request.URL != nil && strings.Contains(strings.ToLower(resp.Request.URL.Path), "login.php") {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "详情页跳转登录页，Cookie 已失效")
	}
	bodyLower := strings.ToLower(string(raw))
	doc, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析详情页 HTML 失败: %v", err)
	}

	// Check login hints only when page lacks typical torrent detail markers.
	if !strings.Contains(bodyLower, "download.php") && !strings.Contains(bodyLower, "id=") {
		for _, hint := range p.siteCfg.AuthHints {
			if hint != "" && strings.Contains(bodyLower, strings.ToLower(hint)) {
				return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "详情页检测到登录提示（%s），请更新 Cookie", hint)
			}
		}
	}

	var title, subtitle, downloadHref, imdbID, doubanID string
	var downloadFactor *float64
	var hitAndRun *bool

	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		tag := strings.ToLower(n.Data)
		cls := strings.ToLower(getAttr(n, "class"))
		alt := strings.ToLower(getAttr(n, "alt"))
		ttl := strings.ToLower(getAttr(n, "title"))

		if tag == "h1" && title == "" {
			if t := cleanSpace(nodeText(n)); t != "" {
				title = t
			}
		}
		isBadgeEl := tag == "img" || tag == "span" || tag == "b" || tag == "font" || tag == "td" || tag == "strong"
		if downloadFactor == nil && isBadgeEl {
			for _, fc := range p.siteCfg.Selectors.FreeClasses {
				fcLow := strings.ToLower(strings.TrimSpace(fc))
				if fcLow != "" && (hasClassWord(cls, fcLow) || (tag == "img" && (strings.Contains(alt, fcLow) || strings.Contains(ttl, fcLow)))) {
					v := 0.0
					downloadFactor = &v
					break
				}
			}
		}
		if downloadFactor == nil && isBadgeEl {
			for _, hc := range p.siteCfg.Selectors.HalfClasses {
				hcLow := strings.ToLower(strings.TrimSpace(hc))
				if hcLow != "" && (hasClassWord(cls, hcLow) || (tag == "img" && (strings.Contains(alt, hcLow) || strings.Contains(ttl, hcLow)))) {
					v := 0.5
					downloadFactor = &v
					break
				}
			}
		}
		if downloadFactor == nil && isBadgeEl && (hasClassWord(cls, "pro_30pctdown") || (tag == "img" && strings.Contains(alt, "30%"))) {
			v := 0.3
			downloadFactor = &v
		}

		if hitAndRun == nil && isBadgeEl {
			for _, hrc := range p.siteCfg.Selectors.HRClasses {
				hrcLow := strings.ToLower(strings.TrimSpace(hrc))
				if hrcLow != "" && hasClassWord(cls, hrcLow) {
					v := true
					hitAndRun = &v
					break
				}
			}
		}
		if hitAndRun == nil && (tag == "img" || tag == "span" || tag == "font" || tag == "b" || tag == "strong") {
			metaText := alt + " " + ttl
			if tag != "img" {
				metaText += " " + strings.ToLower(strings.TrimSpace(nodeText(n)))
			}
			for _, hint := range p.siteCfg.Selectors.HRTextHints {
				if hint != "" && strings.Contains(metaText, strings.ToLower(hint)) {
					v := true
					hitAndRun = &v
					break
				}
			}
		}

		if tag == "a" {
			href := strings.TrimSpace(getAttr(n, "href"))
			if href != "" {
				if downloadHref == "" && strings.Contains(strings.ToLower(href), strings.ToLower(p.siteCfg.Selectors.DownloadHint)) {
					downloadHref = href
				}
				if imdbID == "" {
					if m := reIMDb.FindStringSubmatch(href); len(m) > 1 {
						imdbID = strings.ToLower(m[1])
					}
				}
				if doubanID == "" {
					if m := reDouban.FindStringSubmatch(href); len(m) > 1 {
						doubanID = m[1]
					}
				}
			}
		}
	})

	// Explicit confirmation: once the detail page parsed cleanly without promo/HR badges,
	// mark DownloadFactor=1.0 (normal) and HitAndRun=false (non-H&R) so callers stop re-checking.
	if downloadFactor == nil {
		v := 1.0
		downloadFactor = &v
	}
	if hitAndRun == nil {
		v := false
		hitAndRun = &v
	}

	plain := cleanSpace(nodeText(doc))
	if imdbID == "" {
		if m := reIMDb.FindStringSubmatch(plain); len(m) > 1 {
			imdbID = strings.ToLower(m[1])
		}
	}
	if doubanID == "" {
		if m := reDouban.FindStringSubmatch(plain); len(m) > 1 {
			doubanID = m[1]
		}
	}

	var seeders, leechers *int
	if m := rePeerPair.FindStringSubmatch(plain); len(m) > 2 {
		if s, err := strconv.Atoi(m[1]); err == nil {
			seeders = &s
		}
		if l, err := strconv.Atoi(m[2]); err == nil {
			leechers = &l
		}
	} else {
		if m := reDetailSeeder.FindStringSubmatch(plain); len(m) > 1 {
			if s, err := strconv.Atoi(m[1]); err == nil {
				seeders = &s
			}
		}
		if m := reDetailLeech.FindStringSubmatch(plain); len(m) > 1 {
			if l, err := strconv.Atoi(m[1]); err == nil {
				leechers = &l
			}
		}
	}

	dlURL := ""
	if downloadHref != "" {
		dlURL = resolveURL(p.baseURL, downloadHref)
	}
	if extID == "" {
		if m := reTorrentID.FindStringSubmatch(detailURL); len(m) > 1 {
			extID = m[1]
		}
	}

	return &vfsplugin.SourceItem{
		ExternalID:     extID,
		SourceKind:     "torrent",
		Provider:       p.siteCfg.ID,
		Title:          title,
		Subtitle:       subtitle,
		DetailURL:      detailURL,
		DownloadURL:    dlURL,
		IMDbID:         imdbID,
		DoubanID:       doubanID,
		Seeders:        seeders,
		Leechers:       leechers,
		DownloadFactor: downloadFactor,
		HitAndRun:      hitAndRun,
	}, nil
}

func (p *ptInstance) getMTeamDetail(ctx context.Context, req vfsplugin.SourceDetailRequest) (*vfsplugin.SourceItem, error) {
	tid := strings.TrimSpace(req.ExternalID)
	if tid == "" && strings.TrimSpace(req.DetailURL) != "" {
		parts := strings.Split(strings.TrimRight(req.DetailURL, "/"), "/")
		if len(parts) > 0 {
			tid = strings.TrimSpace(parts[len(parts)-1])
		}
	}
	if tid == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "缺少 M-Team 种子 ID")
	}
	apiBase := strings.TrimRight(p.apiURL, "/")
	if apiBase == "" {
		apiBase = strings.TrimRight(p.baseURL, "/")
	}
	form := neturl.Values{}
	form.Set("id", tid)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/api/torrent/detail", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpReq.Header.Set("Accept", "application/json")
	p.applyHeaders(httpReq)
	if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 M-Team 详情失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "M-Team API Key 失效: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "M-Team 详情触发限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "M-Team 详情失败: HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Code    string       `json:"code"`
		Message string       `json:"message"`
		Data    mteamTorrent `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&parsed); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 M-Team 详情响应失败: %v", err)
	}
	if parsed.Code != "" && parsed.Code != "0" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "M-Team 详情接口返回错误(%s): %s", parsed.Code, parsed.Message)
	}
	row := parsed.Data
	var seeders, leechers *int
	if v, ok := parseAnyInt(row.Status.Seeders); ok {
		seeders = &v
	}
	if v, ok := parseAnyInt(row.Status.Leechers); ok {
		leechers = &v
	}
	var sizeBytes int64
	if v, ok := parseAnyInt64(row.Size); ok {
		sizeBytes = v
	}
	factor := parseMTeamDiscount(row.Status.Discount)
	var hr *bool
	if v, ok := parseOptionalBool(row.HR); ok {
		hr = &v
	} else {
		f := false
		hr = &f
	}
	imdbID := ""
	if m := reIMDb.FindStringSubmatch(row.IMDb); len(m) > 1 {
		imdbID = strings.ToLower(m[1])
	}
	doubanID := ""
	if m := reDouban.FindStringSubmatch(row.Douban); len(m) > 1 {
		doubanID = m[1]
	}
	return &vfsplugin.SourceItem{
		ExternalID:     row.ID,
		SourceKind:     "torrent",
		Provider:       p.siteCfg.ID,
		Title:          strings.TrimSpace(row.Name),
		Subtitle:       strings.TrimSpace(row.SmallDescr),
		DetailURL:      strings.TrimRight(p.baseURL, "/") + "/detail/" + row.ID,
		DownloadURL:    "mteam-id://" + row.ID,
		IMDbID:         imdbID,
		DoubanID:       doubanID,
		SizeBytes:      sizeBytes,
		Seeders:        seeders,
		Leechers:       leechers,
		DownloadFactor: factor,
		HitAndRun:      hr,
	}, nil
}
