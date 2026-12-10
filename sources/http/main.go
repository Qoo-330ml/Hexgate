package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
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

const pluginID = "http"

var (
	pwdParamRE    = regexp.MustCompile(`(?i)(?:password|pwd|code|receive_code)=([a-z0-9]{4,8})`)
	pwdFragmentRE = regexp.MustCompile(`(?i)#([a-z0-9]{4,8})(?:\s|$)`)
)

type HTTPJSONSourcePlugin struct{}

func (p *HTTPJSONSourcePlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          pluginID,
		Category:    vfsplugin.CategorySource,
		DisplayName: "通用 HTTP/JSON 资源源模板",
		Version:     "0.1.0",
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapSourceSearch,
			vfsplugin.CapSourceFeed,
			vfsplugin.CapSourceDiagnose,
			vfsplugin.CapSourceCloudShare,
		},
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:         1,
			MinIntervalSec: 1.5,
			JitterRatio:    0.2,
			MaxConcurrent:  2,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{Key: "base_url", Label: "API 基址", Type: "url", Required: true, Placeholder: "https://api.example.com", Help: "资源站或自建服务根地址"},
				{Key: "token", Label: "API Key / Bearer Token（可选）", Type: "password", Placeholder: "填入站点 API Key"},
				{Key: "auth_header", Label: "鉴权 Header 名称", Type: "text", Default: "Authorization", Placeholder: "Authorization 或 X-API-Key"},
				{Key: "auth_prefix", Label: "鉴权值前缀", Type: "text", Default: "Bearer ", Placeholder: "Bearer （若 X-API-Key 可留空）"},
				{Key: "search_path", Label: "搜索路径模板", Type: "text", Required: true, Default: "/api/search?q={query}", Placeholder: "/api/resources?tmdb_id={tmdb_id}&q={query}", Help: "支持占位符 {query} {tmdb_id} {imdb_id} {kind} {year} {season} {episode}"},
				{Key: "feed_path", Label: "最新列表路径（可选）", Type: "text", Placeholder: "/api/latest?limit={limit}"},
				{Key: "method", Label: "HTTP 方法", Type: "select", Default: "GET", Options: []string{"GET", "POST"}},
				{Key: "body_template", Label: "POST JSON 模板（可选）", Type: "text", Placeholder: `{"query":"{query}","tmdb_id":{tmdb_id}}`},
				{Key: "items_path", Label: "结果数组 JSON 路径", Type: "text", Default: "data.items", Placeholder: "data.items 或 items 或空(根数组)"},
				{Key: "field_map_json", Label: "字段映射 JSON（可选）", Type: "text", Placeholder: `{"title":"name","url":"share_url","receive_code":"pwd","provider":"pan_type"}`},
				{Key: "headers_json", Label: "附加请求头 JSON（可选）", Type: "text", Placeholder: `{"Accept":"application/json"}`},
				{Key: "default_provider", Label: "默认网盘类型（可选）", Type: "text", Placeholder: "115 / quark / 123"},
				{Key: "proxy_url", Label: "独立代理地址（可选，留空跟随系统代理）", Type: "text", Placeholder: "公网地址留空自动继承系统代理；填 direct 强制直连；或填 http://IP:端口", Help: "内网/本机服务地址会自动跳过系统代理；可填写代理地址单独覆盖，或填 direct 强制直连"},
				{Key: "timeout_sec", Label: "请求超时（秒）", Type: "number", Default: 20},
			},
		},
	}
}

func (p *HTTPJSONSourcePlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "API 基址不能为空")
	}
	parsed, err := neturl.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "API 基址无效: %s", baseURL)
	}
	searchPath := extraString(cfg.Extra, "search_path")
	if searchPath == "" {
		searchPath = "/api/search?q={query}"
	}
	method := strings.ToUpper(extraString(cfg.Extra, "method"))
	if method != http.MethodPost {
		method = http.MethodGet
	}
	authHeader := extraString(cfg.Extra, "auth_header")
	if authHeader == "" {
		authHeader = "Authorization"
	}
	authPrefix := extraStringRaw(cfg.Extra, "auth_prefix")
	if authPrefix == "" && strings.EqualFold(authHeader, "Authorization") {
		authPrefix = "Bearer "
	}

	headers := map[string]string{}
	if rawHeaders := extraString(cfg.Extra, "headers_json"); rawHeaders != "" {
		if err := json.Unmarshal([]byte(rawHeaders), &headers); err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "headers_json 格式错误: %v", err)
		}
	}
	fieldMap := map[string]string{}
	if rawMap := extraString(cfg.Extra, "field_map_json"); rawMap != "" {
		if err := json.Unmarshal([]byte(rawMap), &fieldMap); err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "field_map_json 格式错误: %v", err)
		}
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
		switch strings.ToLower(proxyRaw) {
		case "direct", "none", "off":
			tr.Proxy = nil
		default:
			pu, pErr := neturl.Parse(proxyRaw)
			if pErr != nil || pu.Scheme == "" || pu.Host == "" {
				return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "代理地址格式无效（%q），请填写完整地址如 http://127.0.0.1:7890 或填 direct 强制直连", proxyRaw)
			}
			tr.Proxy = http.ProxyURL(pu)
		}
	}

	return &httpSourceInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind(pluginID),
			Name:       strings.TrimSpace(cfg.Name),
		},
		baseURL:         baseURL,
		token:           strings.TrimSpace(cfg.Token),
		authHeader:      authHeader,
		authPrefix:      authPrefix,
		searchPath:      searchPath,
		feedPath:        extraString(cfg.Extra, "feed_path"),
		method:          method,
		bodyTemplate:    extraString(cfg.Extra, "body_template"),
		itemsPath:       extraString(cfg.Extra, "items_path"),
		fieldMap:        fieldMap,
		headers:         headers,
		defaultProvider: strings.ToLower(extraString(cfg.Extra, "default_provider")),
		client:          &http.Client{Transport: tr, Timeout: timeout},
	}, nil
}

type httpSourceInstance struct {
	vfsplugin.BaseNonStorageInstance
	baseURL         string
	token           string
	authHeader      string
	authPrefix      string
	searchPath      string
	feedPath        string
	method          string
	bodyTemplate    string
	itemsPath       string
	fieldMap        map[string]string
	headers         map[string]string
	defaultProvider string
	client          *http.Client
}

func (i *httpSourceInstance) Close() error {
	if i.client != nil {
		if tr, ok := i.client.Transport.(*http.Transport); ok && tr != nil {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (i *httpSourceInstance) LoginCheck(ctx context.Context) error {
	diag, err := i.DiagnoseSource(ctx)
	if err != nil {
		return err
	}
	if !diag.OK {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s", diag.Message)
	}
	return nil
}

func (i *httpSourceInstance) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	start := time.Now()
	var (
		res *vfsplugin.SourceItemsResponse
		err error
	)
	if i.feedPath != "" {
		res, err = i.FetchFeed(ctx, vfsplugin.SourceFeedRequest{Limit: 5})
	} else {
		res, err = i.SearchSources(ctx, vfsplugin.SourceSearchRequest{Query: "2024", Limit: 5})
	}
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: latency,
			Message:   fmt.Sprintf("HTTP 模板源探活失败: %v", err),
			Checks:    []vfsplugin.DiagnoseCheck{{Name: "request", OK: false, Message: err.Error()}},
		}, nil
	}
	return &vfsplugin.SourceDiagnoseResponse{
		OK:          true,
		LatencyMs:   latency,
		SampleCount: len(res.Items),
		Message:     fmt.Sprintf("连通正常，解析到 %d 条样本", len(res.Items)),
		Checks:      []vfsplugin.DiagnoseCheck{{Name: "request", OK: true, Message: fmt.Sprintf("返回 %d 条", len(res.Items))}},
	}, nil
}

func (i *httpSourceInstance) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	if i.feedPath == "" {
		return &vfsplugin.SourceItemsResponse{Items: []vfsplugin.SourceItem{}}, nil
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	vars := map[string]string{
		"limit":      strconv.Itoa(limit),
		"since_unix": strconv.FormatInt(req.SinceUnix, 10),
		"cursor":     req.Cursor,
	}
	raw, err := i.executeRequest(ctx, i.feedPath, http.MethodGet, "", vars)
	if err != nil {
		return nil, err
	}
	items, err := i.parseItems(raw, limit)
	if err != nil {
		return nil, err
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

func (i *httpSourceInstance) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	vars := map[string]string{
		"query":     req.Query,
		"tmdb_id":   strconv.Itoa(req.TMDBID),
		"imdb_id":   req.IMDbID,
		"douban_id": req.DoubanID,
		"kind":      req.Kind,
		"year":      strconv.Itoa(req.Year),
		"season":    strconv.Itoa(req.Season),
		"episode":   strconv.Itoa(req.Episode),
		"limit":     strconv.Itoa(limit),
	}
	raw, err := i.executeRequest(ctx, i.searchPath, i.method, i.bodyTemplate, vars)
	if err != nil {
		return nil, err
	}
	items, err := i.parseItems(raw, limit)
	if err != nil {
		return nil, err
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

func (i *httpSourceInstance) executeRequest(ctx context.Context, pathTmpl, method, bodyTmpl string, vars map[string]string) ([]byte, error) {
	renderedPath := renderTemplate(pathTmpl, vars, true)
	targetURL := renderedPath
	if !strings.HasPrefix(strings.ToLower(renderedPath), "http://") && !strings.HasPrefix(strings.ToLower(renderedPath), "https://") {
		if !strings.HasPrefix(renderedPath, "/") {
			renderedPath = "/" + renderedPath
		}
		targetURL = i.baseURL + renderedPath
	}

	var body io.Reader
	if method == http.MethodPost {
		payload := renderJSONTemplate(bodyTmpl, vars)
		if strings.TrimSpace(payload) == "" {
			b, _ := json.Marshal(vars)
			payload = string(b)
		}
		body = bytes.NewReader([]byte(payload))
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Hexgate-Source-HTTP/0.1")
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range i.headers {
		req.Header.Set(k, v)
	}
	if i.token != "" && i.authHeader != "" {
		req.Header.Set(i.authHeader, i.authPrefix+i.token)
	}

	resp, err := i.client.Do(req)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "HTTP 请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "鉴权失败 (HTTP %d)", resp.StatusCode)
		case http.StatusTooManyRequests:
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "触发限流 (HTTP 429)")
		default:
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "上游返回 HTTP %d", resp.StatusCode)
		}
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

func (i *httpSourceInstance) parseItems(raw []byte, limit int) ([]vfsplugin.SourceItem, error) {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "HTTP 源返回非 JSON 响应: %v", err)
	}
	var node any
	if strings.TrimSpace(i.itemsPath) != "" {
		node = extractJSONPath(parsed, i.itemsPath)
	} else if _, isArr := parsed.([]any); isArr {
		node = parsed
	} else {
		for _, path := range []string{"data.items", "data.list", "data.results", "items", "results", "data"} {
			if candidate := extractJSONPath(parsed, path); candidate != nil {
				if _, ok := candidate.([]any); ok {
					node = candidate
					break
				}
			}
		}
	}
	arr, ok := node.([]any)
	if !ok {
		return nil, nil
	}

	out := make([]vfsplugin.SourceItem, 0, min(len(arr), limit))
	for _, elem := range arr {
		obj, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		downloadURL := i.getString(obj, "url", "download_url", "share_url", "link")
		if downloadURL == "" {
			continue
		}
		title := i.getString(obj, "title", "name", "note")
		if title == "" {
			title = downloadURL
		}
		subtitle := i.getString(obj, "subtitle", "description", "remark")
		providerHint := i.getString(obj, "provider", "pan_type", "cloud_type", "type")
		if providerHint == "" {
			providerHint = i.defaultProvider
		}
		provider, kind := classifyLink(downloadURL, providerHint)
		if provider == "" {
			continue
		}
		code := i.getString(obj, "receive_code", "password", "pwd", "code", "access_code")
		if code == "" {
			code = extractReceiveCode(downloadURL)
		}
		extID := i.getString(obj, "external_id", "id", "slug")
		if extID == "" {
			extID = hashKey(provider, downloadURL)
		}

		item := vfsplugin.SourceItem{
			ExternalID:  extID,
			SourceKind:  kind,
			Provider:    provider,
			Category:    i.getString(obj, "category", "media_type"),
			Title:       title,
			Subtitle:    subtitle,
			DetailURL:   i.getString(obj, "detail_url", "page_url"),
			DownloadURL: downloadURL,
			ReceiveCode: code,
			IMDbID:      i.getString(obj, "imdb_id", "imdb"),
			DoubanID:    i.getString(obj, "douban_id", "douban"),
			TMDBID:      int(i.getInt64(obj, "tmdb_id", "tmdb")),
			Season:      int(i.getInt64(obj, "season")),
			Episode:     int(i.getInt64(obj, "episode")),
			SizeBytes:   i.getInt64(obj, "size_bytes", "size"),
			PublishedAt: parseFlexibleTime(i.getString(obj, "published_at", "created_at", "updated_at", "time")),
		}
		if strings.HasPrefix(strings.ToLower(downloadURL), "ed2k://") {
			item.ED2K = downloadURL
		}
		if hash := vfsplugin.ExtractMagnetInfoHash(downloadURL); hash != "" {
			item.InfoHash = hash
		}
		out = append(out, item)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (i *httpSourceInstance) getString(obj map[string]any, logical string, fallbacks ...string) string {
	if mapped, ok := i.fieldMap[logical]; ok && strings.TrimSpace(mapped) != "" {
		if v := extractJSONPath(obj, mapped); v != nil {
			if s := stringifyValue(v); s != "" {
				return s
			}
		}
	}
	keys := append([]string{logical}, fallbacks...)
	for _, k := range keys {
		if v := extractJSONPath(obj, k); v != nil {
			if s := stringifyValue(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func (i *httpSourceInstance) getInt64(obj map[string]any, logical string, fallbacks ...string) int64 {
	raw := i.getString(obj, logical, fallbacks...)
	if raw == "" {
		return 0
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return int64(f)
	}
	return 0
}

func extractJSONPath(root any, path string) any {
	path = strings.TrimSpace(path)
	if path == "" {
		return root
	}
	cur := root
	for _, seg := range strings.Split(path, ".") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[seg]
		if !ok {
			return nil
		}
	}
	return cur
}

func stringifyValue(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	default:
		return ""
	}
}

func renderTemplate(tmpl string, vars map[string]string, urlEncode bool) string {
	if tmpl == "" || len(vars) == 0 {
		return tmpl
	}
	pairs := make([]string, 0, len(vars)*2)
	for k, v := range vars {
		val := v
		if urlEncode {
			val = neturl.QueryEscape(v)
		}
		pairs = append(pairs, "{"+k+"}", val)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

func renderJSONTemplate(tmpl string, vars map[string]string) string {
	if tmpl == "" || len(vars) == 0 {
		return tmpl
	}
	pairs := make([]string, 0, len(vars)*2)
	for k, v := range vars {
		escaped := ""
		if b, err := json.Marshal(v); err == nil && len(b) >= 2 {
			escaped = string(b[1 : len(b)-1])
		}
		pairs = append(pairs, "{"+k+"}", escaped)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

func classifyLink(rawURL, hint string) (provider string, sourceKind string) {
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
	}
	h := strings.ToLower(strings.TrimSpace(hint))
	if h == "magnet" || h == "ed2k" {
		return h, "magnet"
	}
	if h != "" {
		return h, "cloud_share"
	}
	return "http", "cloud_share"
}

func extractReceiveCode(rawURL string) string {
	if m := pwdParamRE.FindStringSubmatch(rawURL); len(m) == 2 {
		return m[1]
	}
	if m := pwdFragmentRE.FindStringSubmatch(rawURL); len(m) == 2 {
		return m[1]
	}
	return ""
}

func parseFlexibleTime(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		if n > 1e12 {
			return n / 1000
		}
		return n
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.Unix()
		}
	}
	return 0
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

func extraStringRaw(extra map[string]any, key string) string {
	if extra == nil {
		return ""
	}
	if s, ok := extra[key].(string); ok {
		return s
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
	vfsplugin.ServeCLI(&HTTPJSONSourcePlugin{})
}
