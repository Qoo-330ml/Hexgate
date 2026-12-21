package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/cookiesync"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

type ptSiteCatalogItem struct {
	ptcatalog.SitePreset
	Configured   bool   `json:"configured"`
	InstanceID   string `json:"instance_id,omitempty"`
	InstanceName string `json:"instance_name,omitempty"`
	Enabled      bool   `json:"enabled"`
	HasToken     bool   `json:"has_token"`
	HasPasskey   bool   `json:"has_passkey"`
	HasAutoRSS   bool   `json:"has_auto_rss"`
	HasCustomRSS bool   `json:"has_custom_rss"`
}

type ptCookieSyncItemResult struct {
	SiteID        string `json:"site_id"`
	SiteName      string `json:"site_name"`
	InstanceID    string `json:"instance_id,omitempty"`
	Action        string `json:"action"` // "updated" | "created" | "unchanged" | "skipped"
	MatchedDomain string `json:"matched_domain,omitempty"`
	CookieCount   int    `json:"cookie_count,omitempty"`
	Message       string `json:"message,omitempty"`
}

type ptCookieSyncReport struct {
	Source    string                   `json:"source"` // "cookiecloud" | "extension"
	DryRun    bool                     `json:"dry_run"`
	SyncedAt  string                   `json:"synced_at"`
	Updated   int                      `json:"updated"`
	Created   int                      `json:"created"`
	Unchanged int                      `json:"unchanged"`
	Skipped   int                      `json:"skipped"`
	Summary   string                   `json:"summary"`
	Items     []ptCookieSyncItemResult `json:"items"`
}

var (
	ptCookieSyncMu     sync.Mutex
	lastPTCookieSyncMu sync.RWMutex
	lastPTCookieSync   *ptCookieSyncReport
)

func recordLastPTCookieSync(rep ptCookieSyncReport) {
	if rep.DryRun {
		return
	}
	cp := rep
	cp.Items = append([]ptCookieSyncItemResult(nil), rep.Items...)
	lastPTCookieSyncMu.Lock()
	lastPTCookieSync = &cp
	lastPTCookieSyncMu.Unlock()
}

func getLastPTCookieSync() *ptCookieSyncReport {
	lastPTCookieSyncMu.RLock()
	defer lastPTCookieSyncMu.RUnlock()
	if lastPTCookieSync == nil {
		return nil
	}
	cp := *lastPTCookieSync
	cp.Items = append([]ptCookieSyncItemResult(nil), lastPTCookieSync.Items...)
	return &cp
}

func ptDataDir() string {
	dir := filepath.Dir(configPath)
	if dir == "" || dir == "." {
		return "data"
	}
	return dir
}

func instanceSiteID(inst gcfg.PluginInstance) string {
	if inst.Extra != nil {
		if raw, ok := inst.Extra["site_id"]; ok && raw != nil {
			if s := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", raw))); s != "" {
				return s
			}
		}
	}
	return ""
}

func instanceDriver(inst gcfg.PluginInstance) string {
	if inst.Extra != nil {
		if raw, ok := inst.Extra["driver"]; ok && raw != nil {
			if s := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", raw))); s != "" {
				return s
			}
		}
	}
	if id := instanceSiteID(inst); id == "mteam" || id == "m-team" {
		return ptcatalog.DriverMTeamAPI
	}
	return ptcatalog.DriverNexusPHP
}

func findPTInstanceForPreset(instances []gcfg.PluginInstance, preset ptcatalog.SitePreset) *gcfg.PluginInstance {
	for i := range instances {
		inst := &instances[i]
		if gcfg.NormalizePluginStorageType(inst.Type) != "pt" {
			continue
		}
		if sid := instanceSiteID(*inst); sid != "" && (sid == preset.ID || (preset.ID == "mteam" && sid == "m-team")) {
			return inst
		}
		if instHost := ptcatalog.NormalizeHost(inst.BaseURL); instHost != "" {
			for _, dom := range preset.EffectiveDomains() {
				if ptcatalog.HostMatches(dom, instHost) {
					return inst
				}
			}
		}
	}
	return nil
}

func listPTSiteCatalogHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	presets := cookiesync.LoadSiteCatalog(ptDataDir())
	items := make([]ptSiteCatalogItem, 0, len(presets))
	for _, p := range presets {
		entry := ptSiteCatalogItem{SitePreset: p}
		if inst := findPTInstanceForPreset(cfg.Plugins.Instances, p); inst != nil {
			entry.Configured = true
			entry.InstanceID = inst.ID
			entry.InstanceName = inst.Name
			entry.Enabled = inst.Enabled
			entry.HasToken = strings.TrimSpace(inst.Token) != ""
			entry.HasPasskey = extraStringValue(inst.Extra, "passkey") != ""
			entry.HasAutoRSS = extraStringValue(inst.Extra, "auto_rss_url") != ""
			entry.HasCustomRSS = extraStringValue(inst.Extra, "rss_url") != ""
		}
		items = append(items, entry)
	}
	c.JSON(http.StatusOK, gin.H{
		"sites":           items,
		"site_config_dir": filepath.Join(ptDataDir(), "site-configs"),
	})
}

func maskSecretPreview(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "****" + s[len(s)-4:]
}

func buildPTCookieSyncConfigView(cfg *gcfg.Config) gin.H {
	sc := cfg.Subscription.PTCookieSync
	return gin.H{
		"cookiecloud_enabled":        sc.CookieCloudEnabled,
		"cookiecloud_url":            sc.CookieCloudURL,
		"cookiecloud_uuid":           sc.CookieCloudUUID,
		"cookiecloud_has_password":   strings.TrimSpace(sc.CookieCloudPassword) != "",
		"cookiecloud_interval_min":   sc.EffectiveCookieCloudIntervalMin(),
		"cookiecloud_auto_create":    sc.CookieCloudAutoCreate,
		"cookiecloud_user_agent":     sc.CookieCloudUserAgent,
		"extension_has_token":        strings.TrimSpace(sc.ExtensionSyncToken) != "",
		"extension_token_preview":    maskSecretPreview(sc.ExtensionSyncToken),
		"extension_auto_create":      sc.ExtensionAutoCreate,
		"pt_search_mode":             cfg.Subscription.EffectivePTSearchMode(),
		"pt_fallback_24h_enabled":    cfg.Subscription.PTFallback24hEnabled,
		"pt_verify_rss_metadata":     cfg.Subscription.EffectivePTVerifyRSSMetadata(),
		"feed_poll_interval_minutes": cfg.Subscription.EffectiveFeedPollIntervalMinutes(),
		"extension_endpoints": gin.H{
			"ping":    "/api/pt/extension/ping",
			"sites":   "/api/pt/extension/sites",
			"cookies": "/api/pt/extension/cookies",
		},
		"last_sync": getLastPTCookieSync(),
	}
}

func getPTCookieSyncConfigHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": buildPTCookieSyncConfigView(cfg)})
}

func putPTCookieSyncConfigHandler(c *gin.Context) {
	var req struct {
		CookieCloudEnabled      bool    `json:"cookiecloud_enabled"`
		CookieCloudURL          string  `json:"cookiecloud_url"`
		CookieCloudUUID         string  `json:"cookiecloud_uuid"`
		CookieCloudPassword     string  `json:"cookiecloud_password"`
		CookieCloudIntervalMin  int     `json:"cookiecloud_interval_min"`
		CookieCloudAutoCreate   bool    `json:"cookiecloud_auto_create"`
		CookieCloudUserAgent    string  `json:"cookiecloud_user_agent"`
		ExtensionAutoCreate     bool    `json:"extension_auto_create"`
		PTSearchMode            *string `json:"pt_search_mode"`
		PTFallback24hEnabled    *bool   `json:"pt_fallback_24h_enabled"`
		PTVerifyRSSMetadata     *bool   `json:"pt_verify_rss_metadata"`
		FeedPollIntervalMinutes *int    `json:"feed_poll_interval_minutes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	var savedCfg *gcfg.Config
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		sc := &cfg.Subscription.PTCookieSync
		sc.CookieCloudEnabled = req.CookieCloudEnabled
		sc.CookieCloudURL = strings.TrimRight(strings.TrimSpace(req.CookieCloudURL), "/")
		sc.CookieCloudUUID = strings.TrimSpace(req.CookieCloudUUID)
		if strings.TrimSpace(req.CookieCloudPassword) != "" {
			sc.CookieCloudPassword = strings.TrimSpace(req.CookieCloudPassword)
		}
		sc.CookieCloudIntervalMin = req.CookieCloudIntervalMin
		sc.CookieCloudIntervalMin = sc.EffectiveCookieCloudIntervalMin()
		sc.CookieCloudAutoCreate = req.CookieCloudAutoCreate
		sc.CookieCloudUserAgent = strings.TrimSpace(req.CookieCloudUserAgent)
		sc.ExtensionAutoCreate = req.ExtensionAutoCreate
		if req.PTSearchMode != nil {
			mode := strings.ToLower(strings.TrimSpace(*req.PTSearchMode))
			switch mode {
			case "initial_then_rss", "rss_only", "always_active":
				cfg.Subscription.PTSearchMode = mode
			default:
				cfg.Subscription.PTSearchMode = "initial_then_rss"
			}
		}
		if req.PTFallback24hEnabled != nil {
			cfg.Subscription.PTFallback24hEnabled = *req.PTFallback24hEnabled
		}
		if req.PTVerifyRSSMetadata != nil {
			v := *req.PTVerifyRSSMetadata
			cfg.Subscription.PTVerifyRSSMetadata = &v
		}
		if req.FeedPollIntervalMinutes != nil && *req.FeedPollIntervalMinutes > 0 {
			iv := *req.FeedPollIntervalMinutes
			if iv > 1440 {
				iv = 1440
			}
			cfg.Subscription.FeedPollIntervalMinutes = iv
		}
		savedCfg = cfg
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	reloadCronScheduler()
	if store != nil {
		hexlog.New("info", "subscription", "pt.sync_config_updated").
			Narrative("已更新 PT 站点 Cookie 同步与 RSS 找种策略，并重新加载调度计划").
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{"message": "PT 同步与找种策略已保存", "data": buildPTCookieSyncConfigView(savedCfg)})
}

func generateExtensionSyncToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "hgpt_" + base64.RawURLEncoding.EncodeToString(buf), nil
}

func rotatePTExtensionTokenHandler(c *gin.Context) {
	tok, err := generateExtensionSyncToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		cfg.Subscription.PTCookieSync.ExtensionSyncToken = tok
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if store != nil {
		hexlog.New("info", "subscription", "pt.ext_token_rotated").
			Narrative("已重新签发 PT 浏览器扩展同步令牌，旧令牌已即时失效").
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{
		"token":         tok,
		"token_preview": maskSecretPreview(tok),
	})
}

func revokePTExtensionTokenHandler(c *gin.Context) {
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		cfg.Subscription.PTCookieSync.ExtensionSyncToken = ""
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if store != nil {
		hexlog.New("info", "subscription", "pt.ext_token_revoked").
			Narrative("已吊销 PT 浏览器扩展同步令牌").
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{"message": "浏览器扩展同步令牌已吊销"})
}

type runCookieCloudSyncOptions struct {
	DryRun     bool
	AutoCreate *bool
	URL        string
	UUID       string
	Password   string
	UserAgent  string
}

func runPTCookieCloudSync(ctx context.Context, opts runCookieCloudSyncOptions) (*ptCookieSyncReport, error) {
	ptCookieSyncMu.Lock()
	defer ptCookieSyncMu.Unlock()

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		return nil, err
	}
	sc := cfg.Subscription.PTCookieSync
	serverURL := strings.TrimSpace(opts.URL)
	if serverURL == "" {
		serverURL = strings.TrimSpace(sc.CookieCloudURL)
	}
	uuid := strings.TrimSpace(opts.UUID)
	if uuid == "" {
		uuid = strings.TrimSpace(sc.CookieCloudUUID)
	}
	password := strings.TrimSpace(opts.Password)
	if password == "" {
		password = strings.TrimSpace(sc.CookieCloudPassword)
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = strings.TrimSpace(sc.CookieCloudUserAgent)
	}
	autoCreate := sc.CookieCloudAutoCreate
	if opts.AutoCreate != nil {
		autoCreate = *opts.AutoCreate
	}

	ccData, err := cookiesync.FetchCookieCloud(ctx, serverURL, uuid, password, cfg.System.Proxy)
	if err != nil {
		return nil, err
	}

	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	catalogByID := make(map[string]ptcatalog.SitePreset, len(catalog))
	for _, p := range catalog {
		catalogByID[p.ID] = p
	}

	now := time.Now()
	report := &ptCookieSyncReport{
		Source:   "cookiecloud",
		DryRun:   opts.DryRun,
		SyncedAt: now.Format(time.RFC3339),
		Items:    make([]ptCookieSyncItemResult, 0),
	}

	var changed bool
	var updatedCfg *gcfg.Config
	applySync := func(targetCfg *gcfg.Config) error {
		matchedPresets := make(map[string]bool)

		// Step 1: update existing PT instances
		for i := range targetCfg.Plugins.Instances {
			inst := &targetCfg.Plugins.Instances[i]
			if gcfg.NormalizePluginStorageType(inst.Type) != "pt" {
				continue
			}
			sid := instanceSiteID(*inst)
			drv := instanceDriver(*inst)
			preset, hasPreset := catalogByID[sid]
			if !hasPreset && sid == "m-team" {
				preset, hasPreset = catalogByID["mteam"]
			}
			if !hasPreset && inst.BaseURL != "" {
				if p, ok := ptcatalog.MatchPresetByHost(catalog, inst.BaseURL); ok {
					preset = p
					hasPreset = true
					if sid == "" {
						sid = p.ID
					}
				}
			}
			if hasPreset {
				matchedPresets[preset.ID] = true
			}

			siteLabel := inst.Name
			if siteLabel == "" {
				siteLabel = sid
			}
			if drv == ptcatalog.DriverMTeamAPI || (hasPreset && !preset.SupportsCookie()) {
				report.Skipped++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:     sid,
					SiteName:   siteLabel,
					InstanceID: inst.ID,
					Action:     "skipped",
					Message:    "API-Key 认证站点，跳过 Cookie 同步",
				})
				continue
			}

			domains := make([]string, 0, 4)
			if h := ptcatalog.NormalizeHost(inst.BaseURL); h != "" {
				domains = append(domains, h)
			}
			if hasPreset {
				domains = append(domains, preset.EffectiveDomains()...)
			}
			header, matchedDom, count := cookiesync.ExtractCookiesForDomains(ccData.CookieData, domains, now)
			if header == "" {
				report.Skipped++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:     sid,
					SiteName:   siteLabel,
					InstanceID: inst.ID,
					Action:     "skipped",
					Message:    "CookieCloud 中未找到该站点的有效 Cookie",
				})
				continue
			}

			if strings.TrimSpace(inst.Token) == header {
				report.Unchanged++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:        sid,
					SiteName:      siteLabel,
					InstanceID:    inst.ID,
					Action:        "unchanged",
					MatchedDomain: matchedDom,
					CookieCount:   count,
					Message:       "Cookie 无变化",
				})
				continue
			}

			if !opts.DryRun {
				inst.Token = header
				if userAgent != "" {
					if inst.Extra == nil {
						inst.Extra = map[string]any{}
					}
					if strings.TrimSpace(fmt.Sprintf("%v", inst.Extra["user_agent"])) == "" || inst.Extra["user_agent"] == nil {
						inst.Extra["user_agent"] = userAgent
					}
				}
			}
			changed = true
			report.Updated++
			report.Items = append(report.Items, ptCookieSyncItemResult{
				SiteID:        sid,
				SiteName:      siteLabel,
				InstanceID:    inst.ID,
				Action:        "updated",
				MatchedDomain: matchedDom,
				CookieCount:   count,
				Message:       fmt.Sprintf("已更新 %d 项 Cookie", count),
			})
		}

		// Step 2: optionally auto-create PT instances for matched built-in / custom catalog sites
		if autoCreate {
			for _, preset := range catalog {
				if matchedPresets[preset.ID] || !preset.SupportsCookie() {
					continue
				}
				if existing := findPTInstanceForPreset(targetCfg.Plugins.Instances, preset); existing != nil {
					continue
				}
				header, matchedDom, count := cookiesync.ExtractCookiesForDomains(ccData.CookieData, preset.EffectiveDomains(), now)
				if header == "" {
					continue
				}
				newInst := buildPTInstanceFromPreset(preset, header, userAgent)
				if !opts.DryRun {
					targetCfg.Plugins.Instances = append(targetCfg.Plugins.Instances, newInst)
				}
				changed = true
				report.Created++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:        preset.ID,
					SiteName:      preset.Name,
					InstanceID:    newInst.ID,
					Action:        "created",
					MatchedDomain: matchedDom,
					CookieCount:   count,
					Message:       fmt.Sprintf("已自动创建站点实例（%d 项 Cookie）", count),
				})
			}
		}

		updatedCfg = targetCfg
		return nil
	}

	if opts.DryRun {
		if err := applySync(cfg); err != nil {
			return nil, err
		}
	} else {
		if err := gcfg.Update(configPath, applySync); err != nil {
			return nil, err
		}
		if changed && updatedCfg != nil {
			reconcilePluginInstances(ctx, *updatedCfg)
		}
		// Auto-discover and persist passkey + auto_rss_url for synced PT sites missing them.
		autoFillIDs := make([]string, 0, len(report.Items))
		updatedCookieIDs := make([]string, 0, len(report.Items))
		for _, it := range report.Items {
			if it.InstanceID != "" && (it.Action == "created" || it.Action == "updated" || it.Action == "unchanged") {
				autoFillIDs = append(autoFillIDs, it.InstanceID)
			}
			if it.InstanceID != "" && (it.Action == "created" || it.Action == "updated") {
				updatedCookieIDs = append(updatedCookieIDs, it.InstanceID)
			}
		}
		if len(updatedCookieIDs) > 0 {
			onPTCookiesSynced(updatedCookieIDs)
		}
		if len(autoFillIDs) > 0 {
			fillCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			filled := autoFillPTRSSForInstances(fillCtx, autoFillIDs, false)
			cancel()
			for i := range report.Items {
				if res, ok := filled[report.Items[i].InstanceID]; ok && res.AutoRSSURL != "" {
					if report.Items[i].Message != "" {
						report.Items[i].Message += " · 已自动生成 RSS"
					} else {
						report.Items[i].Message = "已自动生成 RSS"
					}
				}
			}
		}
	}

	report.Summary = fmt.Sprintf("更新 %d 站、新建 %d 站、无变化 %d 站、跳过 %d 站", report.Updated, report.Created, report.Unchanged, report.Skipped)
	recordLastPTCookieSync(*report)
	if !opts.DryRun && store != nil {
		hexlog.New("info", "subscription", "pt.cookiecloud_synced").
			Narrative("PT CookieCloud 同步完成：%s", report.Summary).
			Group("同步摘要", hexlog.F("来源", "CookieCloud"), hexlog.F("结果", report.Summary)).
			Emit(store)
	}
	return report, nil
}

func buildPTInstanceFromPreset(preset ptcatalog.SitePreset, cookieHeader, userAgent string) gcfg.PluginInstance {
	extra := map[string]any{
		"site_id": preset.ID,
		"driver":  preset.Driver,
	}
	if strings.TrimSpace(userAgent) != "" {
		extra["user_agent"] = strings.TrimSpace(userAgent)
	}
	if strings.TrimSpace(preset.APIURL) != "" {
		extra["api_url"] = preset.APIURL
	}
	minInt := preset.MinIntervalSec
	if minInt <= 0 {
		minInt = 3.0
	}
	return gcfg.PluginInstance{
		ID:       gcfg.DefaultPluginInstanceID("pt", preset.ID),
		Name:     preset.Name,
		Category: "source",
		Type:     "pt",
		Enabled:  true,
		BaseURL:  preset.BaseURL,
		Token:    cookieHeader,
		Extra:    extra,
		HostPolicy: gcfg.PluginHostPolicy{
			MinIntervalSec: minInt,
			JitterRatio:    0.25,
			MaxConcurrent:  1,
		},
	}
}

func runPTCookieCloudSyncHandler(c *gin.Context) {
	var req struct {
		DryRun     bool   `json:"dry_run"`
		AutoCreate *bool  `json:"auto_create"`
		URL        string `json:"cookiecloud_url"`
		UUID       string `json:"cookiecloud_uuid"`
		Password   string `json:"cookiecloud_password"`
		UserAgent  string `json:"cookiecloud_user_agent"`
	}
	if err := bindOptionalJSON(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	rep, err := runPTCookieCloudSync(c.Request.Context(), runCookieCloudSyncOptions{
		DryRun:     req.DryRun,
		AutoCreate: req.AutoCreate,
		URL:        req.URL,
		UUID:       req.UUID,
		Password:   req.Password,
		UserAgent:  req.UserAgent,
	})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rep})
}

// ===========================================================================
// Browser Extension Sync API (Sync Token auth + permissive CORS for extension)
// ===========================================================================

func ptExtensionCORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Authorization, X-Sync-Token, Content-Type")
		c.Header("Access-Control-Max-Age", "600")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

func extractExtensionSyncToken(c *gin.Context) string {
	if tok := strings.TrimSpace(c.GetHeader("X-Sync-Token")); tok != "" {
		return tok
	}
	if auth := strings.TrimSpace(c.GetHeader("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func validPTExtensionSyncToken(cfg *gcfg.Config, token string) bool {
	if cfg == nil {
		return false
	}
	expected := strings.TrimSpace(cfg.Subscription.PTCookieSync.ExtensionSyncToken)
	token = strings.TrimSpace(token)
	if expected == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1
}

func ptExtensionAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg, err := gcfg.Load(configPath)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
			return
		}
		if !validPTExtensionSyncToken(cfg, extractExtensionSyncToken(c)) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "浏览器扩展同步令牌无效或未启用"})
			return
		}
		c.Set("hexgate_cfg", cfg)
		c.Next()
	}
}

func ptExtensionPingHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"ok":   true,
		"app":  "Hexgate",
		"time": time.Now().Format(time.RFC3339),
	})
}

func ptExtensionSitesHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	type extSiteView struct {
		SiteID       string   `json:"site_id"`
		Name         string   `json:"name"`
		BaseURL      string   `json:"base_url"`
		Domains      []string `json:"domains"`
		Configured   bool     `json:"configured"`
		InstanceID   string   `json:"instance_id,omitempty"`
		Enabled      bool     `json:"enabled"`
		HasToken     bool     `json:"has_token"`
		AutoCreateOK bool     `json:"auto_create_ok"`
	}
	views := make([]extSiteView, 0, len(catalog))
	for _, p := range catalog {
		if !p.SupportsCookie() {
			continue
		}
		v := extSiteView{
			SiteID:       p.ID,
			Name:         p.Name,
			BaseURL:      p.BaseURL,
			Domains:      p.EffectiveDomains(),
			AutoCreateOK: cfg.Subscription.PTCookieSync.ExtensionAutoCreate,
		}
		if inst := findPTInstanceForPreset(cfg.Plugins.Instances, p); inst != nil {
			v.Configured = true
			v.InstanceID = inst.ID
			v.Enabled = inst.Enabled
			v.HasToken = strings.TrimSpace(inst.Token) != ""
		}
		views = append(views, v)
	}
	c.JSON(http.StatusOK, gin.H{"sites": views})
}

type extensionCookiePushItem struct {
	SiteID    string                     `json:"site_id"`
	Domain    string                     `json:"domain"`
	URL       string                     `json:"url"`
	Cookie    string                     `json:"cookie"`
	Cookies   []cookiesync.BrowserCookie `json:"cookies"`
	UserAgent string                     `json:"user_agent"`
}

func ptExtensionPushCookiesHandler(c *gin.Context) {
	var req struct {
		SiteID     string                     `json:"site_id"`
		Domain     string                     `json:"domain"`
		URL        string                     `json:"url"`
		Cookie     string                     `json:"cookie"`
		Cookies    []cookiesync.BrowserCookie `json:"cookies"`
		UserAgent  string                     `json:"user_agent"`
		AutoCreate *bool                      `json:"auto_create"`
		Items      []extensionCookiePushItem  `json:"items"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	items := req.Items
	if len(items) == 0 && (req.SiteID != "" || req.Domain != "" || req.URL != "" || req.Cookie != "" || len(req.Cookies) > 0) {
		items = []extensionCookiePushItem{{
			SiteID:    req.SiteID,
			Domain:    req.Domain,
			URL:       req.URL,
			Cookie:    req.Cookie,
			Cookies:   req.Cookies,
			UserAgent: req.UserAgent,
		}}
	}
	if len(items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少提供一条站点 Cookie 同步记录"})
		return
	}

	ptCookieSyncMu.Lock()
	defer ptCookieSyncMu.Unlock()

	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	catalogByID := make(map[string]ptcatalog.SitePreset, len(catalog))
	for _, p := range catalog {
		catalogByID[p.ID] = p
	}

	now := time.Now()
	report := &ptCookieSyncReport{
		Source:   "extension",
		SyncedAt: now.Format(time.RFC3339),
		Items:    make([]ptCookieSyncItemResult, 0, len(items)),
	}
	var changed bool
	var savedCfg *gcfg.Config

	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		autoCreate := cfg.Subscription.PTCookieSync.ExtensionAutoCreate
		if req.AutoCreate != nil {
			autoCreate = *req.AutoCreate
		}

		for _, item := range items {
			cookieHeader := strings.TrimSpace(item.Cookie)
			cookieCount := 0
			if cookieHeader == "" && len(item.Cookies) > 0 {
				cookieHeader = cookiesync.FormatCookieHeader(item.Cookies, now)
			}
			if cookieHeader != "" {
				cookieCount = strings.Count(cookieHeader, ";") + 1
			}
			if cookieHeader == "" {
				report.Skipped++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:  item.SiteID,
					Action:  "skipped",
					Message: "未提供有效 Cookie",
				})
				continue
			}

			// Resolve preset or existing instance by site_id / url / domain
			sid := strings.ToLower(strings.TrimSpace(item.SiteID))
			hostHint := ptcatalog.NormalizeHost(item.URL)
			if hostHint == "" {
				hostHint = ptcatalog.NormalizeHost(item.Domain)
			}
			preset, hasPreset := catalogByID[sid]
			if !hasPreset && hostHint != "" {
				if p, ok := ptcatalog.MatchPresetByHost(catalog, hostHint); ok {
					preset = p
					hasPreset = true
					if sid == "" {
						sid = p.ID
					}
				}
			}

			if hasPreset && !preset.SupportsCookie() {
				report.Skipped++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:   preset.ID,
					SiteName: preset.Name,
					Action:   "skipped",
					Message:  "该站点使用 API-Key 认证，不接受浏览器 Cookie 覆盖",
				})
				continue
			}

			var targetInst *gcfg.PluginInstance
			if hasPreset {
				targetInst = findPTInstanceForPreset(cfg.Plugins.Instances, preset)
			} else if sid != "" || hostHint != "" {
				for i := range cfg.Plugins.Instances {
					inst := &cfg.Plugins.Instances[i]
					if gcfg.NormalizePluginStorageType(inst.Type) != "pt" {
						continue
					}
					if sid != "" && instanceSiteID(*inst) == sid {
						targetInst = inst
						break
					}
					if hostHint != "" && ptcatalog.HostMatches(inst.BaseURL, hostHint) {
						targetInst = inst
						break
					}
				}
			}

			if targetInst != nil {
				if instanceDriver(*targetInst) == ptcatalog.DriverMTeamAPI {
					report.Skipped++
					report.Items = append(report.Items, ptCookieSyncItemResult{
						SiteID:     sid,
						SiteName:   targetInst.Name,
						InstanceID: targetInst.ID,
						Action:     "skipped",
						Message:    "API-Key 认证实例，跳过 Cookie 覆盖",
					})
					continue
				}
				ua := strings.TrimSpace(item.UserAgent)
				if ua == "" {
					ua = strings.TrimSpace(req.UserAgent)
				}
				if strings.TrimSpace(targetInst.Token) == cookieHeader && (ua == "" || (targetInst.Extra != nil && targetInst.Extra["user_agent"] == ua)) {
					report.Unchanged++
					report.Items = append(report.Items, ptCookieSyncItemResult{
						SiteID:        sid,
						SiteName:      targetInst.Name,
						InstanceID:    targetInst.ID,
						Action:        "unchanged",
						MatchedDomain: hostHint,
						CookieCount:   cookieCount,
						Message:       "Cookie 无变化",
					})
					continue
				}
				targetInst.Token = cookieHeader
				if ua != "" {
					if targetInst.Extra == nil {
						targetInst.Extra = map[string]any{}
					}
					targetInst.Extra["user_agent"] = ua
				}
				changed = true
				report.Updated++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:        sid,
					SiteName:      targetInst.Name,
					InstanceID:    targetInst.ID,
					Action:        "updated",
					MatchedDomain: hostHint,
					CookieCount:   cookieCount,
					Message:       fmt.Sprintf("已更新 %d 项 Cookie", cookieCount),
				})
				continue
			}

			if autoCreate && hasPreset {
				ua := strings.TrimSpace(item.UserAgent)
				if ua == "" {
					ua = strings.TrimSpace(req.UserAgent)
				}
				newInst := buildPTInstanceFromPreset(preset, cookieHeader, ua)
				cfg.Plugins.Instances = append(cfg.Plugins.Instances, newInst)
				changed = true
				report.Created++
				report.Items = append(report.Items, ptCookieSyncItemResult{
					SiteID:        preset.ID,
					SiteName:      preset.Name,
					InstanceID:    newInst.ID,
					Action:        "created",
					MatchedDomain: hostHint,
					CookieCount:   cookieCount,
					Message:       fmt.Sprintf("已自动创建站点实例（%d 项 Cookie）", cookieCount),
				})
				continue
			}

			report.Skipped++
			msg := "未找到匹配的已配置 PT 实例"
			if hasPreset {
				msg = "站点未配置实例且未开启自动创建"
			}
			report.Items = append(report.Items, ptCookieSyncItemResult{
				SiteID:        sid,
				SiteName:      preset.Name,
				Action:        "skipped",
				MatchedDomain: hostHint,
				Message:       msg,
			})
		}

		savedCfg = cfg
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if changed && savedCfg != nil {
		reconcilePluginInstances(c.Request.Context(), *savedCfg)
	}
	autoFillIDs := make([]string, 0, len(report.Items))
	updatedCookieIDs := make([]string, 0, len(report.Items))
	for _, it := range report.Items {
		if it.InstanceID != "" && (it.Action == "created" || it.Action == "updated" || it.Action == "unchanged") {
			autoFillIDs = append(autoFillIDs, it.InstanceID)
		}
		if it.InstanceID != "" && (it.Action == "created" || it.Action == "updated") {
			updatedCookieIDs = append(updatedCookieIDs, it.InstanceID)
		}
	}
	if len(updatedCookieIDs) > 0 {
		onPTCookiesSynced(updatedCookieIDs)
	}
	if len(autoFillIDs) > 0 {
		fillCtx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
		filled := autoFillPTRSSForInstances(fillCtx, autoFillIDs, false)
		cancel()
		for i := range report.Items {
			if res, ok := filled[report.Items[i].InstanceID]; ok && res.AutoRSSURL != "" {
				if report.Items[i].Message != "" {
					report.Items[i].Message += " · 已自动生成 RSS"
				} else {
					report.Items[i].Message = "已自动生成 RSS"
				}
			}
		}
	}
	report.Summary = fmt.Sprintf("更新 %d 站、新建 %d 站、无变化 %d 站、跳过 %d 站", report.Updated, report.Created, report.Unchanged, report.Skipped)
	recordLastPTCookieSync(*report)
	if store != nil {
		hexlog.New("info", "subscription", "pt.extension_synced").
			Narrative("PT 浏览器扩展 Cookie 同步完成：%s", report.Summary).
			Group("同步摘要", hexlog.F("来源", "浏览器扩展"), hexlog.F("结果", report.Summary)).
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{"data": report})
}

func registerPTCookieSyncScheduler(cfg *gcfg.Config) {
	if cfg == nil || cronScheduler == nil {
		return
	}
	sc := cfg.Subscription.PTCookieSync
	if !sc.CookieCloudEnabled ||
		strings.TrimSpace(sc.CookieCloudURL) == "" ||
		strings.TrimSpace(sc.CookieCloudUUID) == "" ||
		strings.TrimSpace(sc.CookieCloudPassword) == "" {
		return
	}
	intervalMin := sc.EffectiveCookieCloudIntervalMin()
	spec := fmt.Sprintf("@every %dm", intervalMin)
	id, err := cronScheduler.AddFunc(spec, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		rep, syncErr := runPTCookieCloudSync(ctx, runCookieCloudSyncOptions{})
		if syncErr != nil {
			if store != nil {
				hexlog.New("warn", "subscription", "pt.cookiecloud_sync_failed").
					Narrative("定时执行 PT CookieCloud 同步失败").
					Error(syncErr).
					Emit(store)
			}
			return
		}
		logger.Infof("定时 CookieCloud 同步完成: %s", rep.Summary)
	})
	if err != nil {
		if store != nil {
			hexlog.New("error", "subscription", "cron.register_failed").
				Narrative("注册 PT CookieCloud 定时同步任务失败（计划：%s）", spec).
				Group("调度", hexlog.Mono("Cron", spec)).
				Error(err).
				Emit(store)
		}
		return
	}
	logger.Infof("已注册 PT CookieCloud 定时同步任务，间隔 %d 分钟（调度 #%d）", intervalMin, id)
	rememberScheduledTask(id, fmt.Sprintf("PT CookieCloud 同步（每 %d 分钟）", intervalMin))
}
