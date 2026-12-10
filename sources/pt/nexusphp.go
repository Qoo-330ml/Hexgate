package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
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
	reTorrentID  = regexp.MustCompile(`[?&]id=(\d+)`)
	reCatID      = regexp.MustCompile(`[?&]cat=(\d+)`)
	reIMDb       = regexp.MustCompile(`(?i)\b(tt\d{6,9})\b`)
	reDouban     = regexp.MustCompile(`(?i)douban\.com/subject/(\d{5,10})`)
	reSize       = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(tib|gib|mib|kib|tb|gb|mb|kb|b)\b`)
	reDateTime   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2}(?::\d{2})?`)
	rePureDigits = regexp.MustCompile(`^\d+(?:,\d{3})*$`)
)

func (p *ptInstance) searchNexusPHP(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	targetURL, err := p.buildNexusSearchURL(req)
	if err != nil {
		return nil, err
	}
	items, err := p.fetchNexusList(ctx, targetURL, req.Limit)
	if err != nil {
		return nil, err
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

func (p *ptInstance) feedNexusPHP(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	targetURL, err := p.buildNexusSearchURL(vfsplugin.SourceSearchRequest{Limit: req.Limit})
	if err != nil {
		return nil, err
	}
	items, err := p.fetchNexusList(ctx, targetURL, req.Limit)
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

func (p *ptInstance) buildNexusSearchURL(req vfsplugin.SourceSearchRequest) (string, error) {
	base := strings.TrimRight(p.baseURL, "/")
	path := p.siteCfg.SearchPath
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u, err := neturl.Parse(base + path)
	if err != nil {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效站点地址: %v", err)
	}
	q := u.Query()
	for k, v := range p.siteCfg.ExtraQuery {
		q.Set(k, v)
	}
	switch {
	case strings.TrimSpace(req.IMDbID) != "" && p.siteCfg.IMDbAreaVal != "":
		q.Set(p.siteCfg.SearchParam, strings.TrimSpace(req.IMDbID))
		if p.siteCfg.SearchAreaKey != "" {
			q.Set(p.siteCfg.SearchAreaKey, p.siteCfg.IMDbAreaVal)
		}
	case strings.TrimSpace(req.DoubanID) != "" && p.siteCfg.DoubanAreaVal != "":
		q.Set(p.siteCfg.SearchParam, strings.TrimSpace(req.DoubanID))
		if p.siteCfg.SearchAreaKey != "" {
			q.Set(p.siteCfg.SearchAreaKey, p.siteCfg.DoubanAreaVal)
		}
	case strings.TrimSpace(req.Query) != "":
		q.Set(p.siteCfg.SearchParam, strings.TrimSpace(req.Query))
		if p.siteCfg.SearchAreaKey != "" && p.siteCfg.TitleAreaVal != "" {
			q.Set(p.siteCfg.SearchAreaKey, p.siteCfg.TitleAreaVal)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p *ptInstance) fetchNexusList(ctx context.Context, targetURL string, limit int) ([]vfsplugin.SourceItem, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "构造请求失败: %v", err)
	}
	p.applyHeaders(httpReq)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求站点失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "站点 Cookie/认证失效: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "触发站点限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "站点返回异常状态: HTTP %d", resp.StatusCode)
	}
	if resp.Request != nil && resp.Request.URL != nil {
		finalPath := strings.ToLower(resp.Request.URL.Path)
		if strings.Contains(finalPath, "login.php") {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "站点已跳转登录页，请更新 Cookie")
		}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取页面失败: %v", err)
	}

	bodyLower := strings.ToLower(string(raw))
	doc, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 HTML 失败: %v", err)
	}

	table := findTorrentsTable(doc, p.siteCfg.Selectors.TableClass)
	if table == nil {
		for _, hint := range p.siteCfg.AuthHints {
			if hint != "" && strings.Contains(bodyLower, strings.ToLower(hint)) {
				return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "未发现种子表格且检测到登录提示（%s），请检查 Cookie", hint)
			}
		}
		return []vfsplugin.SourceItem{}, nil
	}

	loc, err := time.LoadLocation(p.siteCfg.Timezone)
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}

	rows := collectDirectTableRows(table)
	out := make([]vfsplugin.SourceItem, 0, len(rows))
	for _, row := range rows {
		if limit > 0 && len(out) >= limit {
			break
		}
		item, ok := p.parseNexusRow(row, loc)
		if !ok {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (p *ptInstance) parseNexusRow(row *html.Node, loc *time.Location) (vfsplugin.SourceItem, bool) {
	cells := directChildrenByTag(row, "td")
	if len(cells) < 3 {
		return vfsplugin.SourceItem{}, false
	}

	var detailHref, downloadHref, title, subtitle, torrentID, category string
	var imdbID, doubanID string
	var downloadFactor *float64
	var hitAndRun *bool

	// Find primary title link & download link & discount/H&R markers across the row.
	walkHTML(row, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		tag := strings.ToLower(n.Data)
		cls := strings.ToLower(getAttr(n, "class"))
		alt := strings.ToLower(getAttr(n, "alt"))
		ttl := strings.ToLower(getAttr(n, "title"))

		// Explicit free/discount detection: only inspect badge/icon/cell elements, never <a> torrent title text.
		isBadgeEl := tag == "img" || tag == "span" || tag == "b" || tag == "font" || tag == "td"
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

		// Explicit tri-state H&R detection (never guess from site defaults).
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
		if hitAndRun == nil && (tag == "img" || tag == "span" || tag == "font" || tag == "b") {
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

		if tag == "form" && downloadHref == "" {
			action := strings.TrimSpace(getAttr(n, "action"))
			if action != "" && strings.Contains(strings.ToLower(action), strings.ToLower(p.siteCfg.Selectors.DownloadHint)) {
				downloadHref = action
				if torrentID == "" {
					if m := reTorrentID.FindStringSubmatch(action); len(m) > 1 {
						torrentID = m[1]
					}
				}
			}
		}

		if tag == "a" {
			href := strings.TrimSpace(getAttr(n, "href"))
			if href == "" {
				return
			}
			hrefLower := strings.ToLower(href)
			if category == "" && len(p.siteCfg.Categories) > 0 {
				if m := reCatID.FindStringSubmatch(hrefLower); len(m) > 1 {
					if cid, err := strconv.Atoi(m[1]); err == nil {
						category = matchSiteCategory(p.siteCfg.Categories, cid)
					}
				}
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
			if detailHref == "" && strings.Contains(hrefLower, strings.ToLower(p.siteCfg.Selectors.TitleLinkHint)) {
				candTitle := strings.TrimSpace(getAttr(n, "title"))
				if candTitle == "" {
					candTitle = cleanSpace(nodeText(n))
				}
				if candTitle != "" {
					detailHref = href
					title = candTitle
					if m := reTorrentID.FindStringSubmatch(href); len(m) > 1 {
						torrentID = m[1]
					}
					// Try capturing subtitle right after <br> inside the same parent <td>.
					subtitle = extractSubtitleNearLink(n)
				}
			}
			if downloadHref == "" && strings.Contains(hrefLower, strings.ToLower(p.siteCfg.Selectors.DownloadHint)) {
				downloadHref = href
				if torrentID == "" {
					if m := reTorrentID.FindStringSubmatch(href); len(m) > 1 {
						torrentID = m[1]
					}
				}
			}
		}
	})

	if title == "" {
		return vfsplugin.SourceItem{}, false
	}

	if downloadHref == "" && torrentID != "" && p.siteCfg.DownloadPath != "" {
		downloadHref = fmt.Sprintf(p.siteCfg.DownloadPath, torrentID)
	}
	if downloadHref == "" {
		return vfsplugin.SourceItem{}, false
	}

	detailURL := resolveURL(p.baseURL, detailHref)
	downloadURL := resolveURL(p.baseURL, downloadHref)
	if p.passkey != "" && !strings.Contains(strings.ToLower(downloadURL), "passkey=") {
		sep := "?"
		if strings.Contains(downloadURL, "?") {
			sep = "&"
		}
		downloadURL = downloadURL + sep + "passkey=" + neturl.QueryEscape(p.passkey)
	}

	// Parse size, published_at, seeders, leechers from row cells.
	var sizeBytes int64
	var pubAt int64
	var numericTail []int
	sizeCellIdx := -1
	for i, td := range cells {
		txt := cleanSpace(nodeText(td))
		if pubAt == 0 {
			if ts := parseCellTimestamp(td, txt, loc); ts > 0 {
				pubAt = ts
			}
		}
		if sizeBytes == 0 && i >= 2 {
			if sz := parseHumanSize(txt); sz > 0 {
				sizeBytes = sz
				sizeCellIdx = i
				continue
			}
		}
		if sizeCellIdx >= 0 && i > sizeCellIdx {
			cleanNum := strings.ReplaceAll(txt, ",", "")
			if rePureDigits.MatchString(cleanNum) {
				if v, err := strconv.Atoi(cleanNum); err == nil && v >= 0 {
					numericTail = append(numericTail, v)
				}
			}
		}
	}

	var seeders, leechers *int
	if len(numericTail) >= 1 {
		v := numericTail[0]
		seeders = &v
	}
	if len(numericTail) >= 2 {
		v := numericTail[1]
		leechers = &v
	}

	if downloadFactor == nil {
		v := 1.0
		downloadFactor = &v
	}

	extID := torrentID
	if extID == "" {
		extID = detailURL
	}

	return vfsplugin.SourceItem{
		ExternalID:     extID,
		SourceKind:     "torrent",
		Provider:       p.siteCfg.ID,
		Category:       category,
		Title:          title,
		Subtitle:       subtitle,
		DetailURL:      detailURL,
		DownloadURL:    downloadURL,
		IMDbID:         imdbID,
		DoubanID:       doubanID,
		SizeBytes:      sizeBytes,
		Seeders:        seeders,
		Leechers:       leechers,
		PublishedAt:    pubAt,
		DownloadFactor: downloadFactor,
		HitAndRun:      hitAndRun,
	}, true
}

func matchSiteCategory(catMap map[string][]int, catID int) string {
	for _, key := range []string{"anime", "documentary", "movie", "tv"} {
		for _, id := range catMap[key] {
			if id == catID {
				return key
			}
		}
	}
	for key, ids := range catMap {
		for _, id := range ids {
			if id == catID {
				return key
			}
		}
	}
	return ""
}

func extractSubtitleNearLink(link *html.Node) string {
	parent := link.Parent
	if parent == nil {
		return ""
	}
	if parent.Type == html.ElementNode && (parent.Data == "b" || parent.Data == "strong") && parent.Parent != nil {
		parent = parent.Parent
	}
	sawBR := false
	var parts []string
	for c := parent.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, "br") {
			sawBR = true
			continue
		}
		if !sawBR {
			continue
		}
		if c.Type == html.TextNode {
			if s := cleanSpace(c.Data); s != "" {
				parts = append(parts, s)
			}
		} else if c.Type == html.ElementNode && (c.Data == "span" || c.Data == "font") {
			if s := cleanSpace(nodeText(c)); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func parseCellTimestamp(td *html.Node, text string, loc *time.Location) int64 {
	var candidate string
	walkHTML(td, func(n *html.Node) {
		if candidate != "" || n.Type != html.ElementNode {
			return
		}
		if t := strings.TrimSpace(getAttr(n, "title")); reDateTime.MatchString(t) {
			candidate = reDateTime.FindString(t)
		}
	})
	if candidate == "" && reDateTime.MatchString(text) {
		candidate = reDateTime.FindString(text)
	}
	if candidate == "" {
		return 0
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if ts, err := time.ParseInLocation(layout, candidate, loc); err == nil {
			return ts.UTC().Unix()
		}
	}
	return 0
}

func parseHumanSize(s string) int64 {
	m := reSize.FindStringSubmatch(s)
	if len(m) < 3 {
		return 0
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil || val <= 0 {
		return 0
	}
	unit := strings.ToLower(m[2])
	var mult float64
	switch unit {
	case "b":
		mult = 1
	case "kb", "kib":
		mult = 1024
	case "mb", "mib":
		mult = 1024 * 1024
	case "gb", "gib":
		mult = 1024 * 1024 * 1024
	case "tb", "tib":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0
	}
	return int64(math.Round(val * mult))
}

func findTorrentsTable(root *html.Node, tableClass string) *html.Node {
	var found *html.Node
	walkHTML(root, func(n *html.Node) {
		if found != nil || n.Type != html.ElementNode || !strings.EqualFold(n.Data, "table") {
			return
		}
		if tableClass == "" || hasClassWord(strings.ToLower(getAttr(n, "class")), strings.ToLower(tableClass)) {
			found = n
		}
	})
	return found
}

func collectDirectTableRows(table *html.Node) []*html.Node {
	var rows []*html.Node
	for c := table.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		tag := strings.ToLower(c.Data)
		if tag == "tr" {
			rows = append(rows, c)
		} else if tag == "tbody" || tag == "thead" {
			for rc := c.FirstChild; rc != nil; rc = rc.NextSibling {
				if rc.Type == html.ElementNode && strings.EqualFold(rc.Data, "tr") {
					rows = append(rows, rc)
				}
			}
		}
	}
	return rows
}

func directChildrenByTag(n *html.Node, tag string) []*html.Node {
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, tag) {
			out = append(out, c)
		}
	}
	return out
}

func walkHTML(n *html.Node, fn func(*html.Node)) {
	if n == nil {
		return
	}
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkHTML(c, fn)
	}
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasClassWord(classAttr, needle string) bool {
	if classAttr == "" || needle == "" {
		return false
	}
	for _, word := range strings.Fields(classAttr) {
		if word == needle {
			return true
		}
	}
	return false
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	walkHTML(n, func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			b.WriteByte(' ')
		}
	})
	return b.String()
}

func cleanSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func resolveURL(baseURL, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(href), "http://") || strings.HasPrefix(strings.ToLower(href), "https://") {
		return href
	}
	base, err := neturl.Parse(baseURL)
	if err != nil {
		return href
	}
	rel, err := neturl.Parse(href)
	if err != nil {
		return href
	}
	return base.ResolveReference(rel).String()
}
