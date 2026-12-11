package server

import (
	"context"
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
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
)

func getConfig(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	normalizeGuestCookieBindings(cfg)
	c.JSON(http.StatusOK, gin.H{"data": cfg})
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
		Data gcfg.Config `json:"data"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	normalizeGuestCookieBindings(&req.Data)
	if err := gcfg.Save(configPath, &req.Data); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "配置已保存", "data": req.Data})
	go afterConfigSaved(req.Data)
}

var afterConfigSavedMu sync.Mutex

func afterConfigSaved(cfg gcfg.Config) {
	afterConfigSavedMu.Lock()
	defer afterConfigSavedMu.Unlock()

	if locationService != nil {
		locationService.UpdateConfig(cfg.IPLocation)
	}
	reconcilePluginInstances(context.Background(), cfg)
	if cfg.Cookies.DailyBudget > 0 {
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
					"daily_budget":  cfg.Cookies.DailyBudget,
				})
			}
		}
	}
	if watcher != nil {
		watcher.Reload()
	}
	reloadEmbyStrmWatcher()
	reloadEmbySessionMonitor()
	reloadHexPoolManager()
	reloadCronScheduler()
	reloadCaddyConfig()
	hexlog.New("success", "system", "config.saved").
		Narrative("系统配置已保存并热生效").
		Group("操作", hexlog.F("来源", "管理面板")).
		Emit(store)
	syncWeChatWorkMenus(cfg)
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
	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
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
