package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
)

func listPluginPackagesHandler(c *gin.Context) {
	categoryFilter := strings.ToLower(strings.TrimSpace(c.Query("category")))
	resp := pluginhost.Default().ListPackages(c.Request.Context(), categoryFilter)
	c.JSON(http.StatusOK, resp)
}

func inspectPluginPackageURLHandler(c *gin.Context) {
	var req struct {
		URL        string `json:"url"`
		AuthHeader string `json:"auth_header"`
		UseProxy   *bool  `json:"use_proxy"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	proxyURL := resolvePackageDownloadProxy(req.UseProxy)
	res, err := pluginhost.Default().InspectURL(c.Request.Context(), pluginhost.InstallOptions{
		URL:        req.URL,
		AuthHeader: req.AuthHeader,
		ProxyURL:   proxyURL,
	})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

func installPluginPackageUploadHandler(c *gin.Context) {
	fileHeader, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择要上传的插件文件"})
		return
	}
	file, err := fileHeader.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无法读取上传的文件"})
		return
	}
	defer file.Close()

	allowOverwrite := parseLooseBool(c.PostForm("allow_overwrite"))
	expectedSHA := strings.TrimSpace(c.PostForm("sha256"))

	res, err := pluginhost.Default().InstallFromReader(c.Request.Context(), file, fileHeader.Filename, pluginhost.InstallOptions{
		ExpectedSHA256: expectedSHA,
		AllowOverwrite: allowOverwrite,
		InstallMethod:  "upload",
	})
	if err != nil {
		writePluginInstallError(c, err)
		return
	}

	onPluginPackagesChanged(c.Request.Context(), res.Package.ID, "installed")
	c.JSON(http.StatusOK, res)
}

func installPluginPackageURLHandler(c *gin.Context) {
	var req struct {
		URL            string `json:"url"`
		PluginID       string `json:"plugin_id"`
		SHA256         string `json:"sha256"`
		AuthHeader     string `json:"auth_header"`
		UseProxy       *bool  `json:"use_proxy"`
		AllowOverwrite bool   `json:"allow_overwrite"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	proxyURL := resolvePackageDownloadProxy(req.UseProxy)
	res, err := pluginhost.Default().InstallFromURL(c.Request.Context(), pluginhost.InstallOptions{
		URL:            req.URL,
		PluginID:       req.PluginID,
		ExpectedSHA256: req.SHA256,
		AuthHeader:     req.AuthHeader,
		ProxyURL:       proxyURL,
		AllowOverwrite: req.AllowOverwrite,
	})
	if err != nil {
		writePluginInstallError(c, err)
		return
	}

	onPluginPackagesChanged(c.Request.Context(), res.Package.ID, "installed")
	c.JSON(http.StatusOK, res)
}

func checkPluginPackageUpdateHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}
	var req struct {
		AuthHeader string `json:"auth_header"`
		UseProxy   *bool  `json:"use_proxy"`
	}
	_ = bindOptionalJSON(c, &req)
	proxyURL := resolvePackageDownloadProxy(req.UseProxy)
	res, err := pluginhost.Default().CheckUpdate(c.Request.Context(), pluginID, req.AuthHeader, proxyURL)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

func upgradePluginPackageHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}
	var req struct {
		AuthHeader string `json:"auth_header"`
		UseProxy   *bool  `json:"use_proxy"`
	}
	_ = bindOptionalJSON(c, &req)
	proxyURL := resolvePackageDownloadProxy(req.UseProxy)
	res, err := pluginhost.Default().UpgradeFromManifest(c.Request.Context(), pluginID, req.AuthHeader, proxyURL)
	if err != nil {
		writePluginInstallError(c, err)
		return
	}
	onPluginPackagesChanged(c.Request.Context(), res.Package.ID, "upgraded")
	c.JSON(http.StatusOK, res)
}

func uninstallPluginPackageHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}
	deleteInstances := parseLooseBool(c.Query("delete_instances"))
	deleteState := parseLooseBool(c.Query("delete_state"))

	res, err := pluginhost.Default().UninstallPlugin(c.Request.Context(), pluginID, deleteState)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	deletedInstanceCount := 0
	if deleteInstances {
		var savedCfg *gcfg.Config
		if uErr := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
			next := make([]gcfg.PluginInstance, 0, len(cfg.Plugins.Instances))
			for _, inst := range cfg.Plugins.Instances {
				if gcfg.NormalizePluginStorageType(inst.Type) == pluginID {
					deletedInstanceCount++
					cfg.Subscription.SourceOrder = gcfg.RemoveFromSourceOrder(cfg.Subscription.SourceOrder, inst.ID)
					continue
				}
				next = append(next, inst)
			}
			cfg.Plugins.Instances = next
			savedCfg = cfg
			return nil
		}); uErr == nil && savedCfg != nil {
			config = savedCfg
			if store != nil {
				go afterConfigSaved(*savedCfg)
			}
		}
	}

	onPluginPackagesChanged(c.Request.Context(), pluginID, "uninstalled")
	c.JSON(http.StatusOK, gin.H{
		"ok":                     res.OK,
		"deleted_id":             res.DeletedID,
		"fallback_builtin":       res.FallbackBuiltin,
		"removed_state":          res.RemovedState,
		"deleted_instance_count": deletedInstanceCount,
	})
}

func resolvePackageDownloadProxy(useProxy *bool) string {
	if useProxy != nil && !*useProxy {
		return "direct"
	}
	if cfg, err := gcfg.Load(configPath); err == nil && cfg != nil {
		return strings.TrimSpace(cfg.System.Proxy)
	}
	return ""
}

func parseLooseBool(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return false
	}
	if b, err := strconv.ParseBool(s); err == nil {
		return b
	}
	return s == "yes" || s == "on"
}

func writePluginInstallError(c *gin.Context, err error) {
	var conflict *pluginhost.PluginConflictError
	if errors.As(err, &conflict) && conflict != nil {
		c.JSON(http.StatusConflict, gin.H{
			"error":            conflict.Error(),
			"conflict":         true,
			"plugin_id":        conflict.PluginID,
			"existing_version": conflict.ExistingVersion,
			"incoming_version": conflict.IncomingVersion,
			"existing_source":  conflict.ExistingSource,
		})
		return
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
}

func onPluginPackagesChanged(ctx context.Context, pluginID, action string) {
	if cfg, err := gcfg.Load(configPath); err == nil && cfg != nil {
		reconcilePluginInstances(ctx, *cfg)
		if cronScheduler != nil {
			go reloadCronScheduler()
		}
	}
	PublishServerEvent("plugins", map[string]any{
		"scope":     "plugin_packages",
		"plugin_id": pluginID,
		"action":    action,
	})
}
