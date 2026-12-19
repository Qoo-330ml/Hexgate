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
	"sync"
	"sync/atomic"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const pluginID = "pansou"

var (
	pwdParamRE    = regexp.MustCompile(`(?i)(?:password|pwd|code|receive_code)=([a-z0-9]{4,8})`)
	pwdFragmentRE = regexp.MustCompile(`(?i)#([a-z0-9]{4,8})(?:\s|$)`)
	pwdLabelRE    = regexp.MustCompile(`(?i)(?:提取码|密码|访问码|pwd)\s*[:：]?\s*([a-z0-9]{4,8})`)
	archivePwdRE  = regexp.MustCompile(`(?i)(?:解压密码|解压码|压缩密码|unzip\s*(?:pwd|pass|password)?)\s*[:：]?\s*[a-z0-9]{4,8}`)
)

type PanSouPlugin struct{}

func (p *PanSouPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          pluginID,
		Category:    vfsplugin.CategorySource,
		DisplayName: "PanSou 多网盘聚合源",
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
				{Key: "base_url", Label: "PanSou 服务地址", Type: "url", Required: true, Placeholder: "http://127.0.0.1:8888", Help: "自托管 fish2018/pansou 实例地址（不含 /api/search）"},
				{Key: "token", Label: "API Token（可选）", Type: "password", Placeholder: "Bearer Token 或 X-API-Key"},
				{Key: "cloud_types", Label: "网盘类型过滤（可选）", Type: "text", Placeholder: "115,quark,123,aliyun,baidu,magnet", Help: "逗号分隔；留空返回全部网盘"},
				{Key: "feed_keywords", Label: "被动 Feed 关键词（可选）", Type: "text", Placeholder: "4K,HDR,杜比视界", Help: "定时拉取最新资源时使用的逗号分隔关键词"},
				{Key: "proxy_url", Label: "独立代理地址（可选，留空跟随系统代理）", Type: "text", Placeholder: "公网地址留空自动继承系统代理；填 direct 强制直连；或填 http://IP:端口", Help: "内网/本机服务地址会自动跳过系统代理；可填写代理地址单独覆盖，或填 direct 强制直连"},
				{Key: "timeout_sec", Label: "请求超时（秒）", Type: "number", Default: 20},
			},
		},
	}
}

func (p *PanSouPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "PanSou 服务地址不能为空")
	}
	parsed, err := neturl.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "PanSou 服务地址无效: %s", baseURL)
	}
	timeout := 20 * time.Second
	if rawTimeout := extraInt(cfg.Extra, "timeout_sec"); rawTimeout > 0 {
		timeout = time.Duration(rawTimeout) * time.Second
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
	cloudTypes := splitCSV(extraString(cfg.Extra, "cloud_types"))
	feedKeywords := splitCSV(extraString(cfg.Extra, "feed_keywords"))
	return &panSouInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind(pluginID),
			Name:       strings.TrimSpace(cfg.Name),
		},
		baseURL:      baseURL,
		token:        strings.TrimSpace(cfg.Token),
		cloudTypes:   cloudTypes,
		feedKeywords: feedKeywords,
		client:       &http.Client{Transport: tr, Timeout: timeout},
	}, nil
}

type panSouInstance struct {
	vfsplugin.BaseNonStorageInstance
	baseURL      string
	token        string
	cloudTypes   []string
	feedKeywords []string
	client       *http.Client
	preferGET    atomic.Bool
}

func (i *panSouInstance) Close() error {
	if i.client != nil {
		if tr, ok := i.client.Transport.(*http.Transport); ok && tr != nil {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (i *panSouInstance) LoginCheck(ctx context.Context) error {
	diag, err := i.DiagnoseSource(ctx)
	if err != nil {
		return err
	}
	if !diag.OK {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s", diag.Message)
	}
	return nil
}

func (i *panSouInstance) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	start := time.Now()
	var checks []vfsplugin.DiagnoseCheck

	// Probe /api/health if available; fall back gracefully to a lightweight search probe.
	healthReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, i.baseURL+"/api/health", nil)
	i.applyAuthHeaders(healthReq)
	if resp, err := i.client.Do(healthReq); err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			checks = append(checks, vfsplugin.DiagnoseCheck{Name: "health", OK: true, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)})
		} else {
			checks = append(checks, vfsplugin.DiagnoseCheck{Name: "health", OK: false, Message: fmt.Sprintf("HTTP %d（继续尝试 /api/search）", resp.StatusCode)})
		}
	}

	res, err := i.SearchSources(ctx, vfsplugin.SourceSearchRequest{Query: "2024", Limit: 5})
	latency := time.Since(start).Milliseconds()
	if err != nil {
		checks = append(checks, vfsplugin.DiagnoseCheck{Name: "search", OK: false, Message: err.Error()})
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: latency,
			Message:   fmt.Sprintf("PanSou 搜索探活失败: %v", err),
			Checks:    checks,
		}, nil
	}
	checks = append(checks, vfsplugin.DiagnoseCheck{
		Name:    "search",
		OK:      true,
		Message: fmt.Sprintf("返回 %d 条样本", len(res.Items)),
	})
	return &vfsplugin.SourceDiagnoseResponse{
		OK:          true,
		LatencyMs:   latency,
		SampleCount: len(res.Items),
		Message:     fmt.Sprintf("PanSou 连通正常，样本 %d 条", len(res.Items)),
		Checks:      checks,
	}, nil
}

func (i *panSouInstance) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	keywords := i.feedKeywords
	if len(keywords) == 0 {
		keywords = []string{"4K", "2160p"}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	perKw := limit / len(keywords)
	if perKw < 10 {
		perKw = 10
	}

	type kwResult struct {
		items []vfsplugin.SourceItem
		err   error
	}
	seen := make(map[string]struct{}, limit)
	out := make([]vfsplugin.SourceItem, 0, limit)
	var warnings []string

	// Process keywords in small bounded waves (max 2 concurrent) so we keep latency low while
	// preserving early exit once len(out) >= limit instead of firing all keywords unconditionally.
	const waveSize = 2
	for start := 0; start < len(keywords); start += waveSize {
		end := start + waveSize
		if end > len(keywords) {
			end = len(keywords)
		}
		wave := keywords[start:end]
		results := make([]kwResult, len(wave))
		if len(wave) == 1 {
			res, err := i.SearchSources(ctx, vfsplugin.SourceSearchRequest{Query: wave[0], Limit: perKw})
			if err != nil {
				results[0].err = err
			} else if res != nil {
				results[0].items = res.Items
			}
		} else {
			var wg sync.WaitGroup
			for pos, kw := range wave {
				wg.Add(1)
				go func(idx int, keyword string) {
					defer wg.Done()
					if ctx.Err() != nil {
						results[idx].err = ctx.Err()
						return
					}
					res, err := i.SearchSources(ctx, vfsplugin.SourceSearchRequest{Query: keyword, Limit: perKw})
					if err != nil {
						results[idx].err = err
					} else if res != nil {
						results[idx].items = res.Items
					}
				}(pos, kw)
			}
			wg.Wait()
		}

		for pos, kw := range wave {
			r := results[pos]
			if r.err != nil {
				warnings = append(warnings, fmt.Sprintf("关键词 %q 拉取失败: %v", kw, r.err))
				continue
			}
			for _, item := range r.items {
				if req.SinceUnix > 0 && item.PublishedAt > 0 && item.PublishedAt < req.SinceUnix {
					continue
				}
				if _, ok := seen[item.ExternalID]; ok {
					continue
				}
				seen[item.ExternalID] = struct{}{}
				out = append(out, item)
				if len(out) >= limit {
					return &vfsplugin.SourceItemsResponse{Items: out, Warnings: warnings}, nil
				}
			}
		}
	}
	if len(out) == 0 && len(warnings) == len(keywords) {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "PanSou 所有 Feed 关键词拉取均失败: %s", strings.Join(warnings, "; "))
	}
	return &vfsplugin.SourceItemsResponse{Items: out, Warnings: warnings}, nil
}

func (i *panSouInstance) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	kw := strings.TrimSpace(req.Query)
	if kw == "" && req.IMDbID != "" {
		kw = strings.TrimSpace(req.IMDbID)
	}
	if kw == "" {
		return &vfsplugin.SourceItemsResponse{Items: []vfsplugin.SourceItem{}}, nil
	}

	providers := req.Providers
	if len(providers) == 0 {
		providers = i.cloudTypes
	}
	if len(providers) > 0 {
		norm := make([]string, 0, len(providers))
		seen := make(map[string]struct{}, len(providers))
		for _, p := range providers {
			if np := normalizeProvider(p); np != "" {
				if _, ok := seen[np]; !ok {
					seen[np] = struct{}{}
					norm = append(norm, np)
				}
			}
		}
		providers = norm
	}

	body, err := i.queryPanSou(ctx, kw, providers)
	if err != nil {
		return nil, err
	}

	items, err := parsePanSouPayload(body, providers)
	if err != nil {
		return nil, err
	}
	if req.Limit > 0 && len(items) > req.Limit {
		items = items[:req.Limit]
	}
	return &vfsplugin.SourceItemsResponse{Items: items}, nil
}

type panSouSearchReqBody struct {
	KW         string   `json:"kw"`
	Res        string   `json:"res"`
	Src        string   `json:"src"`
	CloudTypes []string `json:"cloud_types,omitempty"`
}

func (i *panSouInstance) queryPanSouGET(ctx context.Context, endpoint, kw string, providers []string) ([]byte, error) {
	q := neturl.Values{}
	q.Set("kw", kw)
	q.Set("res", "merge")
	if len(providers) > 0 {
		q.Set("cloud_types", strings.Join(providers, ","))
	}
	getReq, gErr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+q.Encode(), nil)
	if gErr != nil {
		return nil, gErr
	}
	i.applyAuthHeaders(getReq)
	getResp, gErr := i.client.Do(getReq)
	if gErr != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 PanSou 失败: %v", gErr)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(getResp.Body, 8<<10))
		return nil, mapHTTPStatusError(getResp.StatusCode, "PanSou 搜索返回错误")
	}
	return io.ReadAll(io.LimitReader(getResp.Body, 8<<20))
}

func (i *panSouInstance) queryPanSou(ctx context.Context, kw string, providers []string) ([]byte, error) {
	endpoint := i.baseURL + "/api/search"
	if i.preferGET.Load() {
		return i.queryPanSouGET(ctx, endpoint, kw, providers)
	}

	rawBody, _ := json.Marshal(panSouSearchReqBody{
		KW:         kw,
		Res:        "merge",
		Src:        "all",
		CloudTypes: providers,
	})

	postReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	postReq.Header.Set("Content-Type", "application/json")
	i.applyAuthHeaders(postReq)

	resp, err := i.client.Do(postReq)
	if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		defer resp.Body.Close()
		return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	}
	postStatus := 0
	if resp != nil {
		postStatus = resp.StatusCode
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
	}

	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 PanSou 失败: %v", err)
	}

	// Fallback to GET /api/search?kw=... only when endpoint rejects POST with 405/404,
	// and remember GET preference to avoid a wasted POST round-trip on subsequent queries.
	if postStatus == http.StatusMethodNotAllowed || postStatus == http.StatusNotFound {
		body, gErr := i.queryPanSouGET(ctx, endpoint, kw, providers)
		if gErr == nil {
			i.preferGET.Store(true)
		}
		return body, gErr
	}
	return nil, mapHTTPStatusError(postStatus, "PanSou 搜索返回错误")
}

func (i *panSouInstance) applyAuthHeaders(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Set("User-Agent", "Hexgate-Source-PanSou/0.1")
	if i.token != "" {
		req.Header.Set("Authorization", "Bearer "+i.token)
		req.Header.Set("X-API-Key", i.token)
	}
}

func mapHTTPStatusError(status int, prefix string) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "%s (HTTP %d)", prefix, status)
	case http.StatusTooManyRequests:
		return vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "%s (HTTP %d)", prefix, status)
	case http.StatusNotFound:
		return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "%s (HTTP %d)", prefix, status)
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s (HTTP %d)", prefix, status)
	}
}

type panSouRecord struct {
	URL       string
	Password  string
	Note      string
	Title     string
	Source    string
	Datetime  string
	Provider  string
	SizeBytes int64
}

type panSouFlexInt64 int64

func (f *panSouFlexInt64) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = 0
		return nil
	}
	if b[0] == '"' && len(b) >= 2 && b[len(b)-1] == '"' {
		b = bytes.TrimSpace(b[1 : len(b)-1])
	}
	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil && n > 0 {
		*f = panSouFlexInt64(n)
		return nil
	}
	if fl, err := strconv.ParseFloat(string(b), 64); err == nil && fl > 0 {
		*f = panSouFlexInt64(int64(fl))
		return nil
	}
	*f = 0
	return nil
}

type panSouFlexString string

func (f *panSouFlexString) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err == nil {
			*f = panSouFlexString(s)
			return nil
		}
	}
	// Accept JSON numbers / booleans transparently (e.g. Unix timestamps, numeric passwords).
	if b[0] != '{' && b[0] != '[' {
		*f = panSouFlexString(string(b))
		return nil
	}
	*f = ""
	return nil
}

type panSouRawItem struct {
	URL         panSouFlexString `json:"url"`
	Link        panSouFlexString `json:"link"`
	DownloadURL panSouFlexString `json:"download_url"`
	Password    panSouFlexString `json:"password"`
	Pwd         panSouFlexString `json:"pwd"`
	Code        panSouFlexString `json:"code"`
	ReceiveCode panSouFlexString `json:"receive_code"`
	Note        panSouFlexString `json:"note"`
	Title       panSouFlexString `json:"title"`
	Name        panSouFlexString `json:"name"`
	Source      panSouFlexString `json:"source"`
	Channel     panSouFlexString `json:"channel"`
	Site        panSouFlexString `json:"site"`
	Datetime    panSouFlexString `json:"datetime"`
	Time        panSouFlexString `json:"time"`
	CreatedAt   panSouFlexString `json:"created_at"`
	PublishedAt panSouFlexString `json:"published_at"`
	Type        panSouFlexString `json:"type"`
	CloudType   panSouFlexString `json:"cloud_type"`
	Provider    panSouFlexString `json:"provider"`
	Size        panSouFlexInt64  `json:"size"`
	SizeBytes   panSouFlexInt64  `json:"size_bytes"`
	Links       []panSouRawItem  `json:"links"`
}

type panSouData struct {
	MergedByType map[string][]panSouRawItem `json:"merged_by_type"`
	Results      []panSouRawItem            `json:"results"`
}

func (d *panSouData) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	// Tolerate PanSou deployments returning "data": [] or non-object placeholders on empty results.
	if b[0] == '[' {
		var items []panSouRawItem
		if err := json.Unmarshal(b, &items); err == nil {
			d.Results = items
		}
		return nil
	}
	if b[0] != '{' {
		return nil
	}
	type alias panSouData
	var aux alias
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*d = panSouData(aux)
	return nil
}

type panSouEnvelope struct {
	Data         *panSouData                `json:"data"`
	MergedByType map[string][]panSouRawItem `json:"merged_by_type"`
	Results      []panSouRawItem            `json:"results"`
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func (r *panSouRawItem) toRecord(fallbackProvider string) panSouRecord {
	prov := firstNonEmptyStr(string(r.Type), string(r.CloudType), string(r.Provider), fallbackProvider)
	size := int64(r.Size)
	if size <= 0 {
		size = int64(r.SizeBytes)
	}
	return panSouRecord{
		URL:       firstNonEmptyStr(string(r.URL), string(r.Link), string(r.DownloadURL)),
		Password:  firstNonEmptyStr(string(r.Password), string(r.Pwd), string(r.Code), string(r.ReceiveCode)),
		Note:      firstNonEmptyStr(string(r.Note), string(r.Title), string(r.Name)),
		Title:     firstNonEmptyStr(string(r.Title), string(r.Name), string(r.Note)),
		Source:    firstNonEmptyStr(string(r.Source), string(r.Channel), string(r.Site)),
		Datetime:  firstNonEmptyStr(string(r.Datetime), string(r.Time), string(r.CreatedAt), string(r.PublishedAt)),
		Provider:  prov,
		SizeBytes: size,
	}
}

func appendTypedResults(dst []panSouRecord, arr []panSouRawItem) []panSouRecord {
	for idx := range arr {
		obj := &arr[idx]
		if len(obj.Links) > 0 {
			baseTitle := firstNonEmptyStr(string(obj.Title), string(obj.Note), string(obj.Name))
			baseTime := firstNonEmptyStr(string(obj.Datetime), string(obj.Time), string(obj.PublishedAt))
			baseSrc := firstNonEmptyStr(string(obj.Channel), string(obj.Source))
			for lIdx := range obj.Links {
				lObj := &obj.Links[lIdx]
				rec := lObj.toRecord(firstNonEmptyStr(string(lObj.Type), string(lObj.CloudType)))
				if rec.Title == "" {
					rec.Title = baseTitle
				}
				if rec.Note == "" {
					rec.Note = baseTitle
				}
				if rec.Datetime == "" {
					rec.Datetime = baseTime
				}
				if rec.Source == "" {
					rec.Source = baseSrc
				}
				if rec.URL != "" {
					dst = append(dst, rec)
				}
			}
			continue
		}
		rec := obj.toRecord(firstNonEmptyStr(string(obj.Type), string(obj.CloudType), string(obj.Provider)))
		if rec.URL != "" {
			dst = append(dst, rec)
		}
	}
	return dst
}

func parsePanSouPayload(raw []byte, allowProviders []string) ([]vfsplugin.SourceItem, error) {
	var env panSouEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "PanSou 返回非 JSON 响应: %v", err)
	}

	var allowed map[string]struct{}
	if len(allowProviders) > 0 {
		allowed = make(map[string]struct{}, len(allowProviders))
		for _, p := range allowProviders {
			if norm := normalizeProvider(p); norm != "" {
				allowed[norm] = struct{}{}
			}
		}
	}

	estCap := len(env.Results)
	for _, list := range env.MergedByType {
		estCap += len(list)
	}
	if env.Data != nil {
		estCap += len(env.Data.Results)
		for _, list := range env.Data.MergedByType {
			estCap += len(list)
		}
	}
	records := make([]panSouRecord, 0, estCap)
	collectMerged := func(m map[string][]panSouRawItem) {
		for cloudKey, arr := range m {
			for idx := range arr {
				rec := arr[idx].toRecord(cloudKey)
				if rec.URL != "" {
					records = append(records, rec)
				}
			}
		}
	}

	if env.Data != nil {
		if len(env.Data.MergedByType) > 0 {
			collectMerged(env.Data.MergedByType)
		}
		if len(env.Data.Results) > 0 {
			records = appendTypedResults(records, env.Data.Results)
		}
	}
	if len(env.MergedByType) > 0 {
		collectMerged(env.MergedByType)
	}
	if len(env.Results) > 0 {
		records = appendTypedResults(records, env.Results)
	}

	seen := make(map[string]struct{}, len(records))
	out := make([]vfsplugin.SourceItem, 0, len(records))
	for _, rec := range records {
		provider, kind := classifyLink(rec.URL, rec.Provider)
		if provider == "" {
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[provider]; !ok {
				continue
			}
		}
		receiveCode := strings.TrimSpace(rec.Password)
		if receiveCode == "" {
			receiveCode = extractReceiveCode(rec.URL, rec.Note, rec.Title)
		}
		title := strings.TrimSpace(rec.Note)
		if title == "" {
			title = strings.TrimSpace(rec.Title)
		}
		if title == "" {
			title = rec.URL
		}
		subtitle := strings.TrimSpace(rec.Source)
		if rec.Title != "" && rec.Note != "" && rec.Title != rec.Note {
			if subtitle != "" {
				subtitle = rec.Title + " · " + subtitle
			} else {
				subtitle = rec.Title
			}
		}
		extID := hashKey(provider, rec.URL)
		if _, dup := seen[extID]; dup {
			continue
		}
		seen[extID] = struct{}{}

		item := vfsplugin.SourceItem{
			ExternalID:  extID,
			SourceKind:  kind,
			Provider:    provider,
			Title:       title,
			Subtitle:    subtitle,
			DownloadURL: rec.URL,
			ReceiveCode: receiveCode,
			SizeBytes:   rec.SizeBytes,
			PublishedAt: parseFlexibleTime(rec.Datetime),
		}
		if len(rec.URL) >= 7 && strings.EqualFold(rec.URL[:7], "ed2k://") {
			item.ED2K = rec.URL
		}
		if kind == "magnet" {
			if hash := vfsplugin.ExtractMagnetInfoHash(rec.URL); hash != "" {
				item.InfoHash = hash
			}
		}
		out = append(out, item)
	}
	return out, nil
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
	norm := normalizeProvider(hint)
	if norm == "magnet" || norm == "ed2k" {
		return norm, "magnet"
	}
	if norm != "" {
		return norm, "cloud_share"
	}
	return "", ""
}

func normalizeProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "115", "115pan", "115cdn":
		return "115"
	case "quark", "夸克":
		return "quark"
	case "123", "123pan":
		return "123"
	case "aliyun", "alipan", "aliyundrive", "阿里":
		return "aliyun"
	case "baidu", "baidupan", "百度":
		return "baidu"
	case "uc":
		return "uc"
	case "xunlei", "迅雷":
		return "xunlei"
	case "189", "tianyi", "天翼":
		return "189"
	case "139", "mobile", "移动":
		return "139"
	case "pikpak":
		return "pikpak"
	case "magnet", "bt":
		return "magnet"
	case "ed2k":
		return "ed2k"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func extractReceiveCode(rawURL, note, title string) string {
	if strings.IndexByte(rawURL, '=') >= 0 {
		if m := pwdParamRE.FindStringSubmatch(rawURL); len(m) == 2 {
			return m[1]
		}
	}
	if strings.IndexByte(rawURL, '#') >= 0 {
		if m := pwdFragmentRE.FindStringSubmatch(rawURL); len(m) == 2 {
			return m[1]
		}
	}
	var text string
	switch {
	case note == "":
		text = title
	case title == "" || title == note:
		text = note
	default:
		text = note + " " + title
	}
	if text == "" {
		return ""
	}
	if strings.Contains(text, "解压") || strings.Contains(text, "压缩") || strings.Contains(strings.ToLower(text), "unzip") {
		text = archivePwdRE.ReplaceAllString(text, " ")
	}
	if m := pwdLabelRE.FindStringSubmatch(text); len(m) == 2 {
		return m[1]
	}
	return ""
}

var panSouTimeLayouts = [...]string{
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseFlexibleTime(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if raw[0] >= '0' && raw[0] <= '9' && !strings.ContainsAny(raw, "-:T ") {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			if n > 1e12 {
				return n / 1000
			}
			return n
		}
	}
	for _, layout := range panSouTimeLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func hashKey(parts ...string) string {
	var stackBuf [256]byte
	buf := stackBuf[:0]
	for _, p := range parts {
		buf = append(buf, strings.TrimSpace(p)...)
		buf = append(buf, 0)
	}
	sum := sha256.Sum256(buf)
	var hexBuf [24]byte
	hex.Encode(hexBuf[:], sum[:12])
	return string(hexBuf[:])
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
	vfsplugin.ServeCLI(&PanSouPlugin{})
}
