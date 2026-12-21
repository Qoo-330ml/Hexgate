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

	"github.com/Qoo-330ml/Hexgate/pkg/ptadapter"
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
	ensureSiteConfigTemplate(dir)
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
			vfsplugin.CapSourceDetail,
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
					Options: []string{"nexusphp", "mteam_api", "custom_script"},
					Help:    "nexusphp 适配大多数 NexusPHP 站点；mteam_api 适配 M-Team 官方 API；custom_script 运行导入的 Goja 自定义脚本适配包",
				},
				{
					Key:         "base_url",
					Label:       "站点 Web 地址（内置站可留空）",
					Type:        "url",
					Required:    false,
					Placeholder: "内置站点自动填充，自定义站请填 https://example-pt.org",
					Help:        "若 site_id 命中内置预设（如 hdsky / mteam / chdbits），可留空自动填充默认域名",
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
					Required:    false,
					Placeholder: "NexusPHP 填 Cookie；M-Team API 填 x-api-key（仅跑自定义 RSS 时可留空）",
					Help:        "主动搜索、详情页核验 Free/H&R 及自动提取 passkey 需要 Cookie/API Key；纯 RSS 订阅可只填 rss_url",
				},
				{
					Key:         "passkey",
					Label:       "下载 / RSS Passkey（可选）",
					Type:        "password",
					Placeholder: "填入后可自动拼接 NexusPHP RSS 链接并支持种子直下",
					Help:        "留空时若已配置 Cookie，程序会尝试从站点 usercp.php 自动提取 passkey",
				},
				{
					Key:         "rss_url",
					Label:       "自定义 RSS 订阅链接（可选，优先级最高）",
					Type:        "url",
					Placeholder: "留空则按 passkey 自动拼接 torrentrss.php（支持粘贴站点专属筛选 RSS）",
					Help:        "如在 PT 站勾选了「仅电影+剧集+免费」生成的专属 RSS，直接粘贴到此处优先级最高",
				},
				{
					Key:     "feed_mode",
					Label:   "被动巡检（Feed）模式",
					Type:    "select",
					Default: "auto",
					Options: []string{"auto", "rss_only", "web_only"},
					Help:    "auto（推荐）：优先走 RSS（手填或自动拼），失败再回退网页列表；rss_only：仅走 RSS；web_only：仅抓网页列表",
				},
				{
					Key:     "auto_confirm_announcement",
					Label:   "自动确认站点强制公告",
					Type:    "boolean",
					Default: true,
					Help:    "当站点因未读强制公告将页面重定向回首页时，自动提交无验证码的确认动作并重试原请求（同时在日志记录公告摘要）",
				},
				{
					Key:     "keepalive_enabled",
					Label:   "开启低频网页保活",
					Type:    "boolean",
					Default: true,
					Help:    "仅对 Cookie 型 NexusPHP 站点生效：每 N 天随机时段访问站点首页刷新 last_access 并检测 Cookie 是否失效；M-Team 等 API 站会自动跳过并改为人工登录提醒",
				},
				{
					Key:     "keepalive_interval_days",
					Label:   "网页保活间隔（天）",
					Type:    "number",
					Default: 2,
					Help:    "建议 1–5 天；定时执行将自动附加随机时间抖动，避免固定整点规律访问",
				},
				{
					Key:     "auto_checkin",
					Label:   "开启每日自动签到（仅标准 NexusPHP）",
					Type:    "boolean",
					Default: false,
					Help:    "默认关闭；仅对支持无验证码 attendance.php 的站点生效。M-Team、HDSky、Audiences、SSD、TTG 等不支持或高风控站点将自动跳过，遇验证码立即中止",
				},
				{
					Key:     "inactivity_days",
					Label:   "不登录清理红线（天，0 按站点预设）",
					Type:    "number",
					Default: 0,
					Help:    "站点连续未登录可能封号/删号的天数（留 0 使用内置预设，如 M-Team 40 天、多数站 60 天）",
				},
				{
					Key:     "manual_login_remind_days",
					Label:   "人工浏览器登录提醒周期（天）",
					Type:    "number",
					Default: 25,
					Help:    "用于 M-Team 等人工保活站（及任意站点防忘登）：距上次手动打卡超过该天数时推送提醒",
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
					Type:        "textarea",
					Placeholder: "timezone: Asia/Shanghai",
				},
			},
		},
		Actions: []vfsplugin.ActionSpec{
			{
				ID:          "list_site_catalog",
				Title:       "列出内置与自定义 PT 站点目录",
				Description: "返回内置站点预设与 data/site-configs/*.yaml 合并后的站点清单",
			},
			{
				ID:          "discover_rss",
				Title:       "自动提取 Passkey 并生成 RSS 链接",
				Description: "使用当前站点 Cookie 从 usercp.php 自动提取 passkey 并生成标准 torrentrss.php 链接",
			},
			{
				ID:          "keepalive",
				Title:       "执行网页保活与登录态检测",
				Description: "Cookie 型站点低频访问首页刷新活跃时间并检测 Cookie 是否失效；M-Team 等 API 站仅返回人工保活策略，绝不调用禁用接口",
			},
			{
				ID:          "checkin",
				Title:       "执行标准 NexusPHP 站点签到",
				Description: "仅对声明支持无验证码签到的站点执行每日 attendance 签到，遇验证码或风控立即中止",
			},
		},
	}
}

func (p *ptPlugin) ExecutePluginAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	switch strings.TrimSpace(actionID) {
	case "list_site_catalog":
		sites := listAllSiteConfigs(p.getStateDir())
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: fmt.Sprintf("已加载 %d 个 PT 站点定义", len(sites)),
			Data: map[string]any{
				"sites": sites,
			},
		}, nil
	case "discover_rss":
		extra := map[string]any{
			"site_id":          extraString(params, "site_id"),
			"driver":           extraString(params, "driver"),
			"api_url":          extraString(params, "api_url"),
			"passkey":          extraString(params, "passkey"),
			"rss_url":          extraString(params, "rss_url"),
			"feed_mode":        extraString(params, "feed_mode"),
			"user_agent":       extraString(params, "user_agent"),
			"site_config_yaml": extraString(params, "site_config_yaml"),
			"proxy_url":        extraString(params, "proxy_url"),
		}
		if rawAutoConfirm, ok := params["auto_confirm_announcement"]; ok {
			extra["auto_confirm_announcement"] = rawAutoConfirm
		}
		tmpCfg := vfsplugin.InstanceConfig{
			ID:      "tmp-discover-rss",
			Name:    extraString(params, "name"),
			Type:    "pt",
			BaseURL: extraString(params, "base_url"),
			Token:   extraString(params, "token"),
			Extra:   extra,
		}
		rawInst, err := p.BuildInstance(ctx, tmpCfg)
		if err != nil {
			return nil, err
		}
		ptInst, ok := rawInst.(*ptInstance)
		if !ok {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "初始化临时 PT 实例失败")
		}
		defer ptInst.Close()
		return ptInst.discoverRSSAction(ctx, true)
	default:
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "不支持的插件动作: %s", actionID)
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

	var (
		customPkg      *ptadapter.AdapterPackage
		customSettings map[string]string
	)
	if strings.EqualFold(siteCfg.Driver, driverCustomScript) {
		adapterID := strings.TrimSpace(extraString(cfg.Extra, "custom_adapter_id"))
		if adapterID == "" {
			adapterID = siteID
		}
		inlineJSON := extraString(cfg.Extra, "custom_adapter_json")
		customPkg, customSettings, err = loadCustomAdapterPackage(adapterID, p.getStateDir(), inlineJSON)
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "%v", err)
		}
		if siteCfg.BaseURL == "" {
			siteCfg.BaseURL = customPkg.PrimaryBaseURL()
		}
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

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 16
	transport.IdleConnTimeout = 90 * time.Second
	transport.ForceAttemptHTTP2 = true
	if cfg.InsecureTLS {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.InsecureSkipVerify = true
	}
	if rawProxy := strings.TrimSpace(extraString(cfg.Extra, "proxy_url")); rawProxy != "" &&
		!strings.EqualFold(rawProxy, "direct") && !strings.EqualFold(rawProxy, "none") {
		if parsedProxy, pErr := neturl.Parse(rawProxy); pErr == nil && parsedProxy.Scheme != "" && parsedProxy.Host != "" {
			transport.Proxy = http.ProxyURL(parsedProxy)
		}
	}

	siteLoc, locErr := time.LoadLocation(siteCfg.Timezone)
	if locErr != nil {
		siteLoc = time.FixedZone("CST", 8*3600)
	}
	trimmedBase := strings.TrimRight(baseURL, "/")
	parsedBase, _ := neturl.Parse(trimmedBase)

	token := strings.TrimSpace(cfg.Token)
	rssURL := strings.TrimSpace(extraString(cfg.Extra, "rss_url"))
	feedMode := strings.TrimSpace(extraString(cfg.Extra, "feed_mode"))
	passkey := strings.TrimSpace(extraString(cfg.Extra, "passkey"))
	if token == "" && rssURL == "" && passkey == "" && !strings.EqualFold(siteCfg.Driver, driverCustomScript) {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "Cookie/API Key、passkey 与 rss_url 不能同时为空")
	}
	inst := &ptInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind("pt"),
			Name:       cfg.Name,
		},
		siteCfg:                 siteCfg,
		siteLoc:                 siteLoc,
		parsedBaseURL:           parsedBase,
		customAdapter:           customPkg,
		customSettings:          customSettings,
		baseURL:                 trimmedBase,
		apiURL:                  strings.TrimRight(apiURL, "/"),
		authorization:           strings.TrimSpace(extraString(cfg.Extra, "authorization")),
		passkey:                 passkey,
		rssURL:                  rssURL,
		feedMode:                feedMode,
		userAgent:               ua,
		autoConfirmAnnouncement: extraBoolDefault(cfg.Extra, "auto_confirm_announcement", true),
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
	} else if strings.EqualFold(siteCfg.Driver, driverCustomScript) {
		inst.cookie = token
		inst.apiKey = token
	} else {
		inst.cookie = token
	}
	return inst, nil
}

type ptInstance struct {
	vfsplugin.BaseNonStorageInstance
	siteCfg                 SiteConfig
	siteLoc                 *time.Location
	parsedBaseURL           *neturl.URL
	customAdapter           *ptadapter.AdapterPackage
	customSettings          map[string]string
	baseURL                 string
	apiURL                  string
	cookie                  string
	authorization           string
	apiKey                  string
	passkey                 string
	rssURL                  string
	feedMode                string
	userAgent               string
	autoConfirmAnnouncement bool
	client                  *http.Client

	announcementMu            sync.Mutex
	announcementInFlight      chan struct{}
	announcementLastErr       error
	lastAnnouncementConfirmAt time.Time

	rssMu             sync.Mutex
	passkeyInFlight   chan struct{}
	discoveredPasskey string
	passkeyTriedAt    time.Time
	rssCachedURL      string
	rssETag           string
	rssLastModified   string
}

var (
	tzCacheMu sync.RWMutex
	tzCache   = map[string]*time.Location{}
	cstLoc    = time.FixedZone("CST", 8*3600)
)

func loadCachedLocation(tz string) *time.Location {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return cstLoc
	}
	tzCacheMu.RLock()
	if loc, ok := tzCache[tz]; ok {
		tzCacheMu.RUnlock()
		return loc
	}
	tzCacheMu.RUnlock()

	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = cstLoc
	}
	tzCacheMu.Lock()
	tzCache[tz] = loc
	tzCacheMu.Unlock()
	return loc
}

func (p *ptInstance) location() *time.Location {
	if p != nil && p.siteLoc != nil {
		return p.siteLoc
	}
	if p != nil {
		return loadCachedLocation(p.siteCfg.Timezone)
	}
	return cstLoc
}

func (p *ptInstance) resolveBaseURL(href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	if len(href) >= 7 && (strings.EqualFold(href[:7], "http://") || (len(href) >= 8 && strings.EqualFold(href[:8], "https://"))) {
		return href
	}
	base := p.parsedBaseURL
	if base == nil {
		return resolveURL(p.baseURL, href)
	}
	rel, err := neturl.Parse(href)
	if err != nil {
		return href
	}
	return base.ResolveReference(rel).String()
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

func (p *ptInstance) ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	switch strings.TrimSpace(actionID) {
	case "discover_rss":
		force := false
		if params != nil {
			if raw, ok := params["force"]; ok {
				if b, ok := raw.(bool); ok {
					force = b
				}
			}
		}
		return p.discoverRSSAction(ctx, force)
	case "keepalive":
		return p.keepaliveAction(ctx, params)
	case "checkin":
		return p.checkinAction(ctx, params)
	default:
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "不支持的实例动作: %s", actionID)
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
	feedChannel := p.siteCfg.Driver
	var res *vfsplugin.SourceItemsResponse
	var err error
	if strings.EqualFold(p.siteCfg.Driver, driverCustomScript) {
		feedChannel = "custom_script"
		res, err = p.feedCustomScript(ctx, vfsplugin.SourceFeedRequest{Limit: 10})
	} else if p.siteCfg.Driver == "mteam_api" {
		if strings.TrimSpace(p.rssURL) != "" && p.effectiveFeedMode() != "web_only" {
			feedChannel = "custom_rss"
			res, err = p.fetchRSSFeed(ctx, p.rssURL, vfsplugin.SourceFeedRequest{Limit: 10}, false)
		} else {
			feedChannel = "mteam_api"
			res, err = p.feedMTeamAPI(ctx, vfsplugin.SourceFeedRequest{Limit: 10})
		}
	} else {
		if p.effectiveFeedMode() != "web_only" {
			if _, origin := p.resolveFeedRSSURL(ctx, 10); origin != "" {
				feedChannel = origin
			} else {
				feedChannel = "web_torrents"
			}
		} else {
			feedChannel = "web_torrents"
		}
		res, err = p.fetchNexusFeedSmart(ctx, vfsplugin.SourceFeedRequest{Limit: 10}, false)
	}
	if err != nil {
		checks = append(checks, vfsplugin.DiagnoseCheck{Name: "site_fetch", OK: false, Message: fmt.Sprintf("[%s] %v", feedChannel, err)})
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
		Message: fmt.Sprintf("通道=%s，成功解析 %d 条种子样本", feedChannel, len(res.Items)),
	})
	return &vfsplugin.SourceDiagnoseResponse{
		OK:          true,
		LatencyMs:   time.Since(start).Milliseconds(),
		Message:     fmt.Sprintf("站点 %s (%s/%s) 连接正常，解析 %d 条样本", p.siteCfg.ID, p.siteCfg.Driver, feedChannel, len(res.Items)),
		SampleCount: len(res.Items),
		Checks:      checks,
	}, nil
}

func (p *ptInstance) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	if strings.EqualFold(p.siteCfg.Driver, driverCustomScript) {
		return p.searchCustomScript(ctx, req)
	}
	if p.siteCfg.Driver == "mteam_api" {
		return p.searchMTeamAPI(ctx, req)
	}
	return p.searchNexusPHP(ctx, req)
}

func (p *ptInstance) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	if strings.EqualFold(p.siteCfg.Driver, driverCustomScript) {
		return p.feedCustomScript(ctx, req)
	}
	if p.siteCfg.Driver == "mteam_api" {
		if strings.TrimSpace(p.rssURL) != "" && p.effectiveFeedMode() != "web_only" {
			return p.fetchRSSFeed(ctx, p.rssURL, req, true)
		}
		return p.feedMTeamAPI(ctx, req)
	}
	return p.fetchNexusFeedSmart(ctx, req, true)
}

func (p *ptInstance) FetchSourcePayload(ctx context.Context, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	if strings.EqualFold(p.siteCfg.Driver, driverCustomScript) {
		if customResp, err := p.payloadCustomScript(ctx, req); err != nil {
			return nil, err
		} else if customResp != nil {
			return customResp, nil
		}
	}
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
		// If downloading from this trusted site returned a mandatory announcement HTML page,
		// acknowledge it once and retry the torrent download.
		if p.isTrustedOrigin(dlURL) && p.autoConfirmAnnouncement && strings.TrimSpace(p.cookie) != "" {
			bodyStr := string(raw)
			if isMandatoryAnnouncementPage(resp, bodyStr) && !hasVerificationChallenge(bodyStr) {
				if confirmed, cErr := p.tryConfirmMandatoryAnnouncement(ctx, resp, bodyStr); cErr == nil && confirmed {
					if retryReq, rErr := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil); rErr == nil {
						p.applyHeaders(retryReq)
						if retryResp, doErr := p.client.Do(retryReq); doErr == nil {
							defer retryResp.Body.Close()
							if retryResp.StatusCode < 400 {
								if retryRaw, readErr := io.ReadAll(io.LimitReader(retryResp.Body, vfsplugin.MaxTorrentBytes+1)); readErr == nil && len(retryRaw) <= vfsplugin.MaxTorrentBytes {
									if retryMeta, parseErr := vfsplugin.ParseTorrentMeta(retryRaw); parseErr == nil {
										raw = retryRaw
										meta = retryMeta
										err = nil
									}
								}
							}
						}
					}
				}
			}
		}
	}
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

func extraBoolDefault(extra map[string]any, key string, def bool) bool {
	if extra == nil {
		return def
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return def
	}
	switch val := v.(type) {
	case bool:
		return val
	case string:
		s := strings.ToLower(strings.TrimSpace(val))
		if s == "" {
			return def
		}
		if s == "false" || s == "0" || s == "no" || s == "off" {
			return false
		}
		if s == "true" || s == "1" || s == "yes" || s == "on" {
			return true
		}
		return def
	case int:
		return val != 0
	case int64:
		return val != 0
	case float64:
		return val != 0
	default:
		return def
	}
}

func main() {
	vfsplugin.ServeCLI(&ptPlugin{})
}
