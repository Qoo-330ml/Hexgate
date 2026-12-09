package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const pluginVersion = "1.0.0"

type ptPlugin struct {
	mu       sync.RWMutex
	stateDir string
}

func (p *ptPlugin) SetStateDir(dir string) {
	p.mu.Lock()
	p.stateDir = strings.TrimSpace(dir)
	p.mu.Unlock()
}

func (p *ptPlugin) getStateDir() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.stateDir
}

func (p *ptPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          "pt",
		Category:    vfsplugin.CategorySource,
		DisplayName: "声明式 PT 站点引擎",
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
			APIQPS:         0.33,
			MinIntervalSec: 3.0,
			JitterRatio:    0.25,
			MaxConcurrent:  1,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{
					Key:         "site_id",
					Label:       "站点标识（如 hdsky / mteam）",
					Type:        "text",
					Required:    true,
					Placeholder: "hdsky",
					Help:        "自动匹配 data/site-configs/<site_id>.yaml 热覆盖配置（如存在）",
				},
				{
					Key:     "driver",
					Label:   "站点驱动类型",
					Type:    "select",
					Default: "nexusphp",
					Options: []string{"nexusphp", "mteam_api"},
					Help:    "nexusphp 适配大多数 NexusPHP 站点；mteam_api 适配 M-Team 官方 API",
				},
				{
					Key:         "base_url",
					Label:       "站点 Web 地址",
					Type:        "url",
					Required:    true,
					Placeholder: "https://example-pt.org",
				},
				{
					Key:         "api_url",
					Label:       "API 基地址（API 站必填）",
					Type:        "url",
					Placeholder: "https://api.m-team.cc",
				},
				{
					Key:         "token",
					Label:       "Cookie / API Key",
					Type:        "password",
					Required:    true,
					Placeholder: "NexusPHP 填 Cookie；M-Team API 填 x-api-key",
				},
				{
					Key:         "passkey",
					Label:       "下载 Passkey（可选）",
					Type:        "password",
					Placeholder: "NexusPHP 种子直下时自动追加 passkey 参数",
				},
				{
					Key:         "user_agent",
					Label:       "User-Agent",
					Type:        "text",
					Placeholder: "Mozilla/5.0 ...",
				},
				{
					Key:         "site_config_yaml",
					Label:       "自定义站点 YAML 覆盖（可选）",
					Type:        "text",
					Placeholder: "timezone: Asia/Shanghai",
				},
			},
		},
	}
}

func (p *ptPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	siteID := strings.TrimSpace(extraString(cfg.Extra, "site_id"))
	if siteID == "" {
		siteID = strings.TrimSpace(cfg.Name)
	}
	driver := strings.TrimSpace(extraString(cfg.Extra, "driver"))
	inlineYAML := extraString(cfg.Extra, "site_config_yaml")

	siteCfg, err := loadSiteConfig(siteID, driver, p.getStateDir(), inlineYAML)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "%v", err)
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(siteCfg.BaseURL)
	}
	if baseURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "站点 Web 地址不能为空")
	}
	apiURL := strings.TrimSpace(extraString(cfg.Extra, "api_url"))
	if apiURL == "" {
		apiURL = strings.TrimSpace(siteCfg.APIURL)
	}
	ua := strings.TrimSpace(extraString(cfg.Extra, "user_agent"))
	if ua == "" {
		ua = "Mozilla/5.0 (compatible; Hexgate-PT/1.0)"
	}

	transport := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: cfg.InsecureTLS},
	}

	token := strings.TrimSpace(cfg.Token)
	inst := &ptInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind("pt"),
			Name:       cfg.Name,
		},
		siteCfg:   siteCfg,
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiURL:    strings.TrimRight(apiURL, "/"),
		passkey:   strings.TrimSpace(extraString(cfg.Extra, "passkey")),
		userAgent: ua,
		client: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				if len(via) > 0 && !sameURLHost(via[0].URL, req.URL) {
					req.Header.Del("Cookie")
					req.Header.Del("x-api-key")
					req.Header.Del("Authorization")
				}
				return nil
			},
		},
	}
	if siteCfg.Driver == "mteam_api" {
		inst.apiKey = token
	} else {
		inst.cookie = token
	}
	return inst, nil
}

type ptInstance struct {
	vfsplugin.BaseNonStorageInstance
	siteCfg   SiteConfig
	baseURL   string
	apiURL    string
	cookie    string
	apiKey    string
	passkey   string
	userAgent string
	client    *http.Client
}

func (p *ptInstance) Close() error {
	if p != nil && p.client != nil && p.client.Transport != nil {
		if tr, ok := p.client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func sameURLHost(a, b *neturl.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func (p *ptInstance) isTrustedOrigin(rawURL string) bool {
	target, err := neturl.Parse(rawURL)
	if err != nil {
		return false
	}
	for _, base := range []string{p.baseURL, p.apiURL} {
		if base == "" {
			continue
		}
		if bu, err := neturl.Parse(base); err == nil && sameURLHost(bu, target) {
			return true
		}
	}
	return false
}

func (p *ptInstance) applyHeaders(req *http.Request) {
	req.Header.Set("User-Agent", p.userAgent)
	if p.cookie != "" {
		req.Header.Set("Cookie", p.cookie)
	}
	for k, v := range p.siteCfg.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
}

func (p *ptInstance) LoginCheck(ctx context.Context) error {
	diag, err := p.DiagnoseSource(ctx)
	if err != nil {
		return err
	}
	if !diag.OK {
		return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "%s", diag.Message)
	}
	return nil
}

func (p *ptInstance) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	start := time.Now()
	checks := []vfsplugin.DiagnoseCheck{
		{
			Name:    "site_config",
			OK:      true,
			Message: fmt.Sprintf("site_id=%s driver=%s tz=%s", p.siteCfg.ID, p.siteCfg.Driver, p.siteCfg.Timezone),
		},
	}
	res, err := p.FetchFeed(ctx, vfsplugin.SourceFeedRequest{Limit: 10})
	if err != nil {
		checks = append(checks, vfsplugin.DiagnoseCheck{Name: "site_fetch", OK: false, Message: err.Error()})
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
			Checks:    checks,
		}, nil
	}
	checks = append(checks, vfsplugin.DiagnoseCheck{
		Name:    "site_fetch",
		OK:      true,
		Message: fmt.Sprintf("成功解析 %d 条种子样本", len(res.Items)),
	})
	return &vfsplugin.SourceDiagnoseResponse{
		OK:          true,
		LatencyMs:   time.Since(start).Milliseconds(),
		Message:     fmt.Sprintf("站点 %s (%s) 连接正常，解析 %d 条样本", p.siteCfg.ID, p.siteCfg.Driver, len(res.Items)),
		SampleCount: len(res.Items),
		Checks:      checks,
	}, nil
}

func (p *ptInstance) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	if p.siteCfg.Driver == "mteam_api" {
		return p.searchMTeamAPI(ctx, req)
	}
	return p.searchNexusPHP(ctx, req)
}

func (p *ptInstance) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	if p.siteCfg.Driver == "mteam_api" {
		return p.feedMTeamAPI(ctx, req)
	}
	return p.feedNexusPHP(ctx, req)
}

func (p *ptInstance) FetchSourcePayload(ctx context.Context, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	dlURL := strings.TrimSpace(req.DownloadURL)
	if strings.HasPrefix(dlURL, "mteam-id://") {
		tid := strings.TrimPrefix(dlURL, "mteam-id://")
		resolved, err := p.resolveMTeamDownloadURL(ctx, tid)
		if err != nil {
			return nil, err
		}
		dlURL = resolved
	} else if dlURL == "" && p.siteCfg.Driver == "mteam_api" && strings.TrimSpace(req.ExternalID) != "" {
		resolved, err := p.resolveMTeamDownloadURL(ctx, req.ExternalID)
		if err != nil {
			return nil, err
		}
		dlURL = resolved
	}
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
	if p.isTrustedOrigin(dlURL) {
		p.applyHeaders(httpReq)
	} else {
		httpReq.Header.Set("User-Agent", p.userAgent)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "下载种子失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "下载种子鉴权失败: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "下载种子触发限流: HTTP 429")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "下载种子失败: HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, vfsplugin.MaxTorrentBytes+1))
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取种子载荷失败: %v", err)
	}
	if len(raw) > vfsplugin.MaxTorrentBytes {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "种子载荷超过 8 MiB 安全上限")
	}
	meta, err := vfsplugin.ParseTorrentMeta(raw)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "种子 Bencode 校验失败（可能 Cookie 失效返回了登录页）: %v", err)
	}
	return &vfsplugin.SourcePayloadResponse{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(raw),
		InfoHash:   meta.InfoHash,
		FileName:   meta.Name,
		SizeBytes:  meta.TotalSize,
	}, nil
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
	vfsplugin.ServeCLI(&ptPlugin{})
}
