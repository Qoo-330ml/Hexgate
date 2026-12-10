package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"net/http"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const pluginID = "tg"

var (
	msgWrapSplitRE = regexp.MustCompile(`<div class="tgme_widget_message_wrap[^"]*"`)
	dataPostRE     = regexp.MustCompile(`data-post="([^"]+)"`)
	msgTextRE      = regexp.MustCompile(`(?s)<div class="tgme_widget_message_text[^"]*"[^>]*>(.*?)</div>`)
	timeAttrRE     = regexp.MustCompile(`<time[^>]*datetime="([^"]+)"`)
	hrefRE         = regexp.MustCompile(`href="([^"]+)"`)
	htmlTagRE      = regexp.MustCompile(`<[^>]+>`)
	brTagRE        = regexp.MustCompile(`(?i)<br\s*/?>`)
	plainURLRE     = regexp.MustCompile(`(?i)(?:https?://[^\s"'<>]+|magnet:\?xt=urn:btih:[a-z0-9]+[^\s"'<>]*|ed2k://\|file\|[^\s"'<>]+)`)
	pwdParamRE     = regexp.MustCompile(`(?i)(?:password|pwd|code|receive_code)=([a-z0-9]{4,8})`)
	pwdFragmentRE  = regexp.MustCompile(`(?i)#([a-z0-9]{4,8})(?:\s|$)`)
	pwdLabelRE     = regexp.MustCompile(`(?i)(?:提取码|密码|访问码|pwd)\s*[:：]?\s*([a-z0-9]{4,8})`)
	imdbRE         = regexp.MustCompile(`(?i)\b(tt\d{7,9})\b`)
	tmdbRE         = regexp.MustCompile(`(?i)(?:tmdb(?:\s*id)?\s*[:：#]?\s*|themoviedb\.org/(?:movie|tv)/)(\d{2,9})`)
	doubanRE       = regexp.MustCompile(`(?i)(?:(?:douban|豆瓣)(?:\s*id)?\s*[:：#]?\s*|movie\.douban\.com/subject/)(\d{5,10})`)
	archivePwdRE   = regexp.MustCompile(`(?i)(?:解压密码|解压码|压缩密码|unzip\s*(?:pwd|pass|password)?)\s*[:：]?\s*[a-z0-9]{4,8}`)
)

type TGSourcePlugin struct{}

func (p *TGSourcePlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          pluginID,
		Category:    vfsplugin.CategorySource,
		DisplayName: "Telegram 公开频道网盘源",
		Version:     "0.1.0",
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapSourceSearch,
			vfsplugin.CapSourceFeed,
			vfsplugin.CapSourceDiagnose,
			vfsplugin.CapSourceCloudShare,
		},
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:         0.5,
			MinIntervalSec: 2.0,
			JitterRatio:    0.25,
			MaxConcurrent:  2,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{Key: "channels", Label: "公开频道列表", Type: "text", Required: true, Placeholder: "channel_a,channel_b 或 https://t.me/s/channel_a", Help: "逗号或换行分隔，无需 Bot Token，直接抓取 t.me/s/<channel>"},
				{Key: "base_url", Label: "Telegram 预览基址（可选）", Type: "url", Default: "https://t.me/s", Placeholder: "https://t.me/s", Help: "可填自建反代地址"},
				{Key: "cloud_types", Label: "仅保留网盘类型（可选）", Type: "text", Placeholder: "115,quark,123,aliyun,magnet"},
				{Key: "proxy_url", Label: "HTTP 代理（可选）", Type: "url", Placeholder: "http://127.0.0.1:7890"},
				{Key: "timeout_sec", Label: "请求超时（秒）", Type: "number", Default: 20},
			},
		},
	}
}

func (p *TGSourcePlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	channels := parseChannelList(extraString(cfg.Extra, "channels"))
	if len(channels) == 0 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "请至少配置一个 Telegram 公开频道名称")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://t.me/s"
	}
	timeout := 20 * time.Second
	if raw := extraInt(cfg.Extra, "timeout_sec"); raw > 0 {
		timeout = time.Duration(raw) * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.InsecureTLS {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{}
		}
		tr.TLSClientConfig.InsecureSkipVerify = true
	}
	if proxyRaw := extraString(cfg.Extra, "proxy_url"); proxyRaw != "" {
		if pu, pErr := neturl.Parse(proxyRaw); pErr == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &tgInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind(pluginID),
			Name:       strings.TrimSpace(cfg.Name),
		},
		baseURL:    baseURL,
		channels:   channels,
		cloudTypes: splitCSV(extraString(cfg.Extra, "cloud_types")),
		client:     &http.Client{Transport: tr, Timeout: timeout},
	}, nil
}

type tgInstance struct {
	vfsplugin.BaseNonStorageInstance
	baseURL    string
	channels   []string
	cloudTypes []string
	client     *http.Client
}

func (i *tgInstance) Close() error {
	if i.client != nil {
		if tr, ok := i.client.Transport.(*http.Transport); ok && tr != nil {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (i *tgInstance) LoginCheck(ctx context.Context) error {
	diag, err := i.DiagnoseSource(ctx)
	if err != nil {
		return err
	}
	if !diag.OK {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s", diag.Message)
	}
	return nil
}

func (i *tgInstance) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	start := time.Now()
	var checks []vfsplugin.DiagnoseCheck
	totalSamples := 0
	okCount := 0
	for idx, ch := range i.channels {
		if idx >= 3 {
			break
		}
		items, err := i.fetchChannel(ctx, ch, "")
		if err != nil {
			checks = append(checks, vfsplugin.DiagnoseCheck{Name: ch, OK: false, Message: err.Error()})
			continue
		}
		okCount++
		totalSamples += len(items)
		checks = append(checks, vfsplugin.DiagnoseCheck{Name: ch, OK: true, Message: fmt.Sprintf("解析到 %d 条网盘资源", len(items))})
	}
	latency := time.Since(start).Milliseconds()
	if okCount == 0 {
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: latency,
			Message:   "所有探测频道均访问失败，请检查代理或频道名",
			Checks:    checks,
		}, nil
	}
	return &vfsplugin.SourceDiagnoseResponse{
		OK:          true,
		LatencyMs:   latency,
		SampleCount: totalSamples,
		Message:     fmt.Sprintf("%d/%d 个探测频道连通正常，解析 %d 条资源", okCount, len(checks), totalSamples),
		Checks:      checks,
	}, nil
}

func (i *tgInstance) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 60
	}
	return i.collectChannels(ctx, "", i.cloudTypes, req.SinceUnix, limit)
}

func (i *tgInstance) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	providers := req.Providers
	if len(providers) == 0 {
		providers = i.cloudTypes
	}
	return i.collectChannels(ctx, strings.TrimSpace(req.Query), providers, 0, limit)
}

func (i *tgInstance) collectChannels(ctx context.Context, query string, allowProviders []string, sinceUnix int64, limit int) (*vfsplugin.SourceItemsResponse, error) {
	allowed := make(map[string]struct{}, len(allowProviders))
	for _, p := range allowProviders {
		if norm := normalizeProvider(p); norm != "" {
			allowed[norm] = struct{}{}
		}
	}
	seen := make(map[string]struct{})
	out := make([]vfsplugin.SourceItem, 0, limit)
	var warnings []string

	for _, ch := range i.channels {
		items, err := i.fetchChannel(ctx, ch, query)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("频道 %s 拉取失败: %v", ch, err))
			continue
		}
		for _, item := range items {
			if sinceUnix > 0 && item.PublishedAt > 0 && item.PublishedAt < sinceUnix {
				continue
			}
			if len(allowed) > 0 {
				if _, ok := allowed[item.Provider]; !ok {
					continue
				}
			}
			if _, dup := seen[item.ExternalID]; dup {
				continue
			}
			seen[item.ExternalID] = struct{}{}
			out = append(out, item)
			if len(out) >= limit {
				if len(out) == 0 && len(warnings) == len(i.channels) {
					return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "所有 Telegram 频道拉取均失败: %s", strings.Join(warnings, "; "))
				}
				return &vfsplugin.SourceItemsResponse{Items: out, Warnings: warnings}, nil
			}
		}
	}
	if len(out) == 0 && len(warnings) == len(i.channels) {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "所有 Telegram 频道拉取均失败: %s", strings.Join(warnings, "; "))
	}
	return &vfsplugin.SourceItemsResponse{Items: out, Warnings: warnings}, nil
}

func (i *tgInstance) fetchChannel(ctx context.Context, channel, query string) ([]vfsplugin.SourceItem, error) {
	endpoint := i.baseURL + "/" + neturl.PathEscape(channel)
	if query != "" {
		endpoint += "?q=" + neturl.QueryEscape(query)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Hexgate-Source-TG/0.1)")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	resp, err := i.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return parseTelegramChannelHTML(channel, string(raw)), nil
}

func parseTelegramChannelHTML(channel, doc string) []vfsplugin.SourceItem {
	chunks := msgWrapSplitRE.Split(doc, -1)
	if len(chunks) <= 1 {
		return nil
	}
	var out []vfsplugin.SourceItem
	for _, chunk := range chunks[1:] {
		postID := ""
		if m := dataPostRE.FindStringSubmatch(chunk); len(m) == 2 {
			postID = strings.TrimSpace(m[1])
		}
		var publishedAt int64
		if m := timeAttrRE.FindStringSubmatch(chunk); len(m) == 2 {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(m[1])); err == nil {
				publishedAt = t.Unix()
			}
		}
		textHTML := ""
		if m := msgTextRE.FindStringSubmatch(chunk); len(m) == 2 {
			textHTML = m[1]
		}
		if strings.TrimSpace(textHTML) == "" {
			continue
		}

		// Collect candidate URLs from href attributes and plain text.
		urlSet := make(map[string]struct{})
		var rawURLs []string
		addURL := func(u string) {
			u = strings.TrimSpace(html.UnescapeString(u))
			u = strings.TrimRight(u, ".,;)>]】）")
			if u == "" {
				return
			}
			if _, ok := urlSet[u]; ok {
				return
			}
			urlSet[u] = struct{}{}
			rawURLs = append(rawURLs, u)
		}
		for _, m := range hrefRE.FindAllStringSubmatch(textHTML, -1) {
			addURL(m[1])
		}
		plainText := htmlToPlainLines(textHTML)
		for _, u := range plainURLRE.FindAllString(plainText, -1) {
			addURL(u)
		}
		if len(rawURLs) == 0 {
			continue
		}

		title, subtitle := extractTitleAndSubtitle(plainText)
		if title == "" {
			continue
		}
		imdbID := firstSubmatch(imdbRE, plainText)
		doubanID := firstSubmatch(doubanRE, plainText)
		tmdbID, _ := strconv.Atoi(firstSubmatch(tmdbRE, plainText))
		detailURL := ""
		if postID != "" {
			detailURL = "https://t.me/" + postID
		}

		for _, u := range rawURLs {
			provider, kind := classifyLink(u)
			if provider == "" {
				continue
			}
			code := extractReceiveCode(u, plainText)
			extID := hashKey(channel, postID, provider, u)
			item := vfsplugin.SourceItem{
				ExternalID:  extID,
				SourceKind:  kind,
				Provider:    provider,
				Title:       title,
				Subtitle:    appendChannelSubtitle(subtitle, channel),
				DetailURL:   detailURL,
				DownloadURL: u,
				ReceiveCode: code,
				IMDbID:      imdbID,
				DoubanID:    doubanID,
				TMDBID:      tmdbID,
				PublishedAt: publishedAt,
			}
			if strings.HasPrefix(strings.ToLower(u), "ed2k://") {
				item.ED2K = u
			}
			if hash := vfsplugin.ExtractMagnetInfoHash(u); hash != "" {
				item.InfoHash = hash
			}
			out = append(out, item)
		}
	}
	return out
}

func htmlToPlainLines(raw string) string {
	s := brTagRE.ReplaceAllString(raw, "\n")
	s = htmlTagRE.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return s
}

func extractTitleAndSubtitle(plain string) (string, string) {
	lines := strings.Split(plain, "\n")
	var clean []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(t), "http://") || strings.HasPrefix(strings.ToLower(t), "https://") ||
			strings.HasPrefix(strings.ToLower(t), "magnet:?") || strings.HasPrefix(strings.ToLower(t), "ed2k://") {
			continue
		}
		// Strip common Telegram channel label prefixes.
		for _, prefix := range []string{"名称：", "名称:", "片名：", "片名:", "标题：", "标题:"} {
			if strings.HasPrefix(t, prefix) {
				t = strings.TrimSpace(strings.TrimPrefix(t, prefix))
			}
		}
		if t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) == 0 {
		return "", ""
	}
	title := clean[0]
	if len(clean) == 1 {
		return title, ""
	}
	sub := strings.Join(clean[1:min(len(clean), 3)], " | ")
	if runes := []rune(sub); len(runes) > 220 {
		sub = string(runes[:220])
	}
	return title, sub
}

func appendChannelSubtitle(sub, channel string) string {
	tag := "tg:@" + channel
	if sub == "" {
		return tag
	}
	return sub + " · " + tag
}

func classifyLink(rawURL string) (provider string, sourceKind string) {
	u := strings.ToLower(strings.TrimSpace(rawURL))
	switch {
	case strings.HasPrefix(u, "magnet:?"):
		return "magnet", "magnet"
	case strings.HasPrefix(u, "ed2k://"):
		return "ed2k", "magnet"
	case strings.Contains(u, "115.com/s/") || strings.Contains(u, "115cdn.com/s/") || strings.Contains(u, "anxia.com/s/"):
		return "115", "cloud_share"
	case strings.Contains(u, "pan.quark.cn/s/"):
		return "quark", "cloud_share"
	case strings.Contains(u, "123pan.com/s/") || strings.Contains(u, "123pan.cn/s/") || strings.Contains(u, "123684.com/s/") || strings.Contains(u, "123865.com/s/") || strings.Contains(u, "123912.com/s/"):
		return "123", "cloud_share"
	case strings.Contains(u, "alipan.com/s/") || strings.Contains(u, "aliyundrive.com/s/"):
		return "aliyun", "cloud_share"
	case strings.Contains(u, "pan.baidu.com/s/"):
		return "baidu", "cloud_share"
	case strings.Contains(u, "drive.uc.cn/s/"):
		return "uc", "cloud_share"
	case strings.Contains(u, "pan.xunlei.com/s/"):
		return "xunlei", "cloud_share"
	case strings.Contains(u, "cloud.189.cn/"):
		return "189", "cloud_share"
	case strings.Contains(u, "caiyun.139.com/"):
		return "139", "cloud_share"
	case strings.Contains(u, "mypikpak.com/s/"):
		return "pikpak", "cloud_share"
	default:
		return "", ""
	}
}

func normalizeProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "115", "115pan", "115cdn":
		return "115"
	case "quark", "夸克":
		return "quark"
	case "123", "123pan":
		return "123"
	case "aliyun", "alipan", "aliyundrive":
		return "aliyun"
	case "baidu":
		return "baidu"
	case "uc":
		return "uc"
	case "xunlei":
		return "xunlei"
	case "189":
		return "189"
	case "139":
		return "139"
	case "pikpak":
		return "pikpak"
	case "magnet":
		return "magnet"
	case "ed2k":
		return "ed2k"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func extractReceiveCode(rawURL, text string) string {
	if m := pwdParamRE.FindStringSubmatch(rawURL); len(m) == 2 {
		return m[1]
	}
	if m := pwdFragmentRE.FindStringSubmatch(rawURL); len(m) == 2 {
		return m[1]
	}
	// Strip archive/unzip passwords so they are never mistaken for cloud share receive codes.
	sanitized := archivePwdRE.ReplaceAllString(text, " ")
	// Prefer the local window right around rawURL so multi-link posts don't cross-contaminate codes.
	if idx := strings.Index(sanitized, rawURL); idx >= 0 {
		after := sanitized[idx+len(rawURL):]
		if nl := strings.IndexByte(after, '\n'); nl >= 0 {
			after = after[:nl]
		}
		if runes := []rune(after); len(runes) > 64 {
			after = string(runes[:64])
		}
		if m := pwdLabelRE.FindStringSubmatch(after); len(m) == 2 {
			return m[1]
		}
	}
	// Only fall back to full message when there is at most one URL in the post.
	if len(plainURLRE.FindAllString(sanitized, 2)) > 1 {
		return ""
	}
	if m := pwdLabelRE.FindStringSubmatch(sanitized); len(m) == 2 {
		return m[1]
	}
	return ""
}

func parseChannelList(raw string) []string {
	parts := splitCSV(raw)
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		p = strings.TrimPrefix(p, "@")
		if strings.Contains(p, "t.me/") {
			idx := strings.Index(p, "t.me/")
			p = p[idx+len("t.me/"):]
			p = strings.TrimPrefix(p, "s/")
			p = strings.SplitN(p, "/", 2)[0]
			p = strings.SplitN(p, "?", 2)[0]
		}
		p = strings.Trim(p, "/ ")
		if p == "" {
			continue
		}
		key := strings.ToLower(p)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, p)
	}
	return out
}

func firstSubmatch(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func hashKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(strings.TrimSpace(p)))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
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

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '，'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func main() {
	vfsplugin.ServeCLI(&TGSourcePlugin{})
}
