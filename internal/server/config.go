package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
)

const configRevisionHeader = "X-Hexgate-Config-Revision"

func writeConfigRevisionHeaders(c *gin.Context, revision string) {
	rev := gcfg.NormalizeRevision(revision)
	if rev == "" {
		return
	}
	c.Header(configRevisionHeader, rev)
	c.Header("ETag", `"`+rev+`"`)
}

func getConfig(c *gin.Context) {
	cfg, rev, err := gcfg.LoadWithRevision(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	normalizeGuestCookieBindings(cfg)
	sanitized := *cfg
	sanitized.Payment.XorPay.AppSecret = ""
	writeConfigRevisionHeaders(c, rev)
	c.JSON(http.StatusOK, gin.H{"data": &sanitized, "revision": rev})
}

func reloadCaddyConfig() {
	if err := EnsureCaddyfile(CaddyfileOptions{
		ConfigPath: configPath,
	}); err != nil {
		logger.Warnf("确保 Caddyfile 存在失败: %v", err)
	}
	reloadCaddy()
}

func reloadCaddy() {
	binPath := findCaddyBin()
	if binPath == "" {
		logger.Debugf("caddy 未找到，跳过 Caddy 热重载")
		return
	}
	caddyfilePath := filepath.Dir(configPath) + "/Caddyfile"
	cmd := exec.Command(binPath, "reload", "--config", caddyfilePath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		logger.Warnf("重载 Caddy 失败: %v, 输出: %s", err, string(out))
		return
	}
	logger.Infof("Caddy 已重载")
}

func findCaddyBin() string {
	if p := os.Getenv("CADDY_BIN"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("caddy"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/local/bin/caddy", "./caddy"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func putConfig(c *gin.Context) {
	var req struct {
		Data     gcfg.Config `json:"data"`
		Revision string      `json:"revision,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	req.Data.System.TrustedProxies = gcfg.NormalizeTrustedProxies(req.Data.System.TrustedProxies)
	if err := gcfg.ValidateTrustedProxies(req.Data.System.TrustedProxies); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "前置可信代理格式无效: " + err.Error()})
		return
	}
	if err := validatePlaybackPorts(&req.Data); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	normalizeGuestCookieBindings(&req.Data)
	// Preserve existing payment config when full /api/config saves omit secret or payment block.
	if existingCfg, loadErr := gcfg.Load(configPath); loadErr == nil && existingCfg != nil {
		if strings.TrimSpace(req.Data.Payment.XorPay.AppSecret) == "" {
			req.Data.Payment.XorPay.AppSecret = existingCfg.Payment.XorPay.AppSecret
		}
	}
	// HexPool sharing scope is locked to configured 115 STRM task paths,
	// and peer challenge-signing assistance is mandatory once HexPool is configured/enabled.
	req.Data.HexPool.PublishDriver = ""
	req.Data.HexPool.PublishMode = ""
	req.Data.HexPool.PublishDirs = nil
	if req.Data.HexPool.Enabled || strings.TrimSpace(req.Data.HexPool.PoolURL) != "" || strings.TrimSpace(req.Data.HexPool.NodeID) != "" {
		req.Data.HexPool.AssistEnabled = true
	}

	expectedRev := strings.TrimSpace(c.GetHeader(configRevisionHeader))
	if expectedRev == "" {
		expectedRev = strings.TrimSpace(c.GetHeader("If-Match"))
	}
	if expectedRev == "" {
		expectedRev = strings.TrimSpace(req.Revision)
	}

	newRev, currentRev, err := gcfg.SaveIfMatch(configPath, &req.Data, expectedRev)
	if errors.Is(err, gcfg.ErrConfigRevisionConflict) {
		writeConfigRevisionHeaders(c, currentRev)
		c.JSON(http.StatusPreconditionFailed, gin.H{
			"error":    "配置已在其他页面或终端被修改，请刷新最新配置后再保存",
			"code":     "CONFIG_REVISION_CONFLICT",
			"revision": currentRev,
		})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	writeConfigRevisionHeaders(c, newRev)
	c.JSON(http.StatusOK, gin.H{"message": "配置已保存", "data": req.Data, "revision": newRev})
	PublishServerEvent("config", map[string]any{"revision": newRev})
	PublishServerEvent("dashboard", map[string]any{"source": "config"})
	afterConfigSavedWG.Add(1)
	go func(cfg gcfg.Config) {
		defer afterConfigSavedWG.Done()
		afterConfigSaved(cfg)
	}(req.Data)
}

var (
	afterConfigSavedMu sync.Mutex
	afterConfigSavedWG sync.WaitGroup
)

func afterConfigSaved(cfg gcfg.Config) {
	afterConfigSavedMu.Lock()
	defer afterConfigSavedMu.Unlock()

	if locationService != nil {
		locationService.UpdateConfig(cfg.IPLocation)
	}
	reconcile115BindingGenerations(&cfg)
	reconcilePluginInstances(context.Background(), cfg)
	dailyBudget := cfg.Cookies.DailyBudget
	if dailyBudget < 0 {
		dailyBudget = 0
	}
	names := make([]string, 0, len(cfg.ActiveAllCookies()))
	for _, c := range cfg.ActiveAllCookies() {
		if strings.TrimSpace(c.Name) != "" {
			names = append(names, strings.TrimSpace(c.Name))
		}
	}
	if len(names) > 0 {
		if client, err := pluginhost.Default().EnsureClient(context.Background(), "115"); err == nil {
			_, _ = client.ExecutePluginAction(context.Background(), "set_daily_budget", map[string]any{
				"account_names": names,
				"daily_budget":  dailyBudget,
			})
		}
	}
	if watcher != nil {
		watcher.Reload()
	}
	reloadEmbyStrmWatcher()
	reloadEmbySessionMonitor()
	reloadHexPoolManager()
	reloadPaymentSubsystem()
	reloadCronScheduler()
	reloadStrmLifeEventPoller()
	reloadCaddyConfig()
	invalidateCaddyStatusCache()
	if logger != nil {
		logger.Debugf("系统配置已保存并热生效")
	}
	syncWeChatWorkMenus(cfg)
}

func validatePlaybackPorts(cfg *gcfg.Config) error {
	if cfg == nil {
		return nil
	}
	if cfg.System.PlaybackPort < 0 || cfg.System.PlaybackPort > 65535 {
		return fmt.Errorf("302 播放端口无效（需为 1–65535，留空或 0 使用默认 2083）")
	}
	mainPort := cfg.EffectivePlaybackPort()
	mgmtPort := effectiveManagementPort()
	if mainPort == mgmtPort {
		return fmt.Errorf("302 播放端口 %d 不能与管理面板端口 %d 相同", mainPort, mgmtPort)
	}
	if mainPort == caddyAdminPort {
		return fmt.Errorf("302 播放端口不能使用 Caddy 管理端口 %d", caddyAdminPort)
	}
	seenAdditional := map[int]bool{}
	for _, srv := range cfg.Emby.AdditionalServers {
		if srv.Port < 0 || srv.Port > 65535 {
			return fmt.Errorf("附加 Emby 端口无效（需为 1–65535，留空自动分配）")
		}
		if !srv.Enabled || srv.Port == 0 {
			continue
		}
		if srv.Port == mainPort {
			return fmt.Errorf("附加 Emby 端口 %d 不能与主 302 播放端口相同", srv.Port)
		}
		if srv.Port == mgmtPort {
			return fmt.Errorf("附加 Emby 端口 %d 不能与管理面板端口相同", srv.Port)
		}
		if srv.Port == caddyAdminPort {
			return fmt.Errorf("附加 Emby 端口不能使用 Caddy 管理端口 %d", caddyAdminPort)
		}
		if seenAdditional[srv.Port] {
			return fmt.Errorf("附加 Emby 存在重复端口 %d", srv.Port)
		}
		seenAdditional[srv.Port] = true
	}
	for _, task := range cfg.Strm.Tasks {
		if task.RedirectPort < 0 || task.RedirectPort > 65535 {
			return fmt.Errorf("STRM 任务「%s」的 302 跳转端口无效（需为 0 或 1–65535）", task.Name)
		}
	}
	return nil
}

func testConfigProxy(c *gin.Context) {
	var req struct {
		Proxy string `json:"proxy"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	proxyAddr := strings.TrimSpace(req.Proxy)
	if proxyAddr == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先填写代理地址"})
		return
	}

	proxyURL, err := url.Parse(proxyAddr)
	if err != nil || proxyURL.Scheme == "" || proxyURL.Host == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "代理地址格式无效，请填写完整地址，例如 http://127.0.0.1:7890"})
		return
	}

	targetURL := "https://api.themoviedb.org/3/configuration"
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(proxyURL)
	tr.TLSHandshakeTimeout = 5 * time.Second
	tr.ResponseHeaderTimeout = 8 * time.Second
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Timeout:   8 * time.Second,
		Transport: tr,
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	start := time.Now()
	resp, err := client.Do(httpReq)
	latency := time.Since(start)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":   err.Error(),
			"proxy":   proxyAddr,
			"target":  targetURL,
			"latency": latency.Milliseconds(),
		})
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	c.JSON(http.StatusOK, gin.H{
		"proxy":       proxyAddr,
		"target":      targetURL,
		"latency":     latency.Milliseconds(),
		"status_code": resp.StatusCode,
	})
}
