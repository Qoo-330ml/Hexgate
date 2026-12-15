package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/pkg/ptadapter"
)

type customPTAdapterView struct {
	ID                string                   `json:"id"`
	Name              string                   `json:"name"`
	Version           string                   `json:"version"`
	Description       string                   `json:"description"`
	Enabled           bool                     `json:"enabled"`
	Domains           []string                 `json:"domains"`
	NetworkDomains    []string                 `json:"network_domains"`
	CredentialDomains []string                 `json:"credential_domains"`
	Operations        []string                 `json:"operations"`
	SettingsFields    []ptadapter.SettingField `json:"settings_fields"`
	Settings          map[string]string        `json:"settings"`
	SecretSetKeys     []string                 `json:"secret_set_keys"`
	HasRollback       bool                     `json:"has_rollback"`
	PreviousVersion   string                   `json:"previous_version,omitempty"`
	PackageJSON       string                   `json:"package_json,omitempty"`
	UpdatedAt         time.Time                `json:"updated_at"`
}

func customAdaptersDiskDir() string {
	base := "data"
	if strings.TrimSpace(configPath) != "" {
		base = filepath.Dir(configPath)
	}
	return filepath.Join(base, "custom-adapters")
}

func syncCustomAdapterToDisk(rec *database.CustomPTSiteAdapter) {
	if rec == nil || strings.TrimSpace(rec.ID) == "" {
		return
	}
	dir := customAdaptersDiskDir()
	pkgPath := filepath.Join(dir, rec.ID+".json")
	settingsPath := filepath.Join(dir, rec.ID+".settings.json")
	if !rec.Enabled {
		_ = os.Remove(pkgPath)
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = os.WriteFile(pkgPath, []byte(rec.PackageJSON), 0o600)
	if strings.TrimSpace(rec.SettingsJSON) != "" {
		_ = os.WriteFile(settingsPath, []byte(rec.SettingsJSON), 0o600)
	} else {
		_ = os.Remove(settingsPath)
	}
}

func syncAllCustomAdaptersToDisk() {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		return
	}
	items, err := store.CustomPTAdapters.List(store.DB)
	if err != nil {
		return
	}
	for i := range items {
		syncCustomAdapterToDisk(&items[i])
	}
}

func removeCustomAdapterFromDisk(id string) {
	dir := customAdaptersDiskDir()
	normID := strings.ToLower(strings.TrimSpace(id))
	if normID == "" {
		return
	}
	_ = os.Remove(filepath.Join(dir, normID+".json"))
	_ = os.Remove(filepath.Join(dir, normID+".settings.json"))
}

func buildCustomPTAdapterView(rec database.CustomPTSiteAdapter, includePackage bool) customPTAdapterView {
	view := customPTAdapterView{
		ID:              rec.ID,
		Name:            rec.Name,
		Version:         rec.Version,
		Description:     rec.Description,
		Enabled:         rec.Enabled,
		HasRollback:     strings.TrimSpace(rec.PreviousPackageJSON) != "",
		PreviousVersion: rec.PreviousVersion,
		UpdatedAt:       rec.UpdatedAt,
		Settings:        map[string]string{},
		SecretSetKeys:   []string{},
	}
	if includePackage {
		view.PackageJSON = rec.PackageJSON
	}

	rawSettings := map[string]string{}
	if strings.TrimSpace(rec.SettingsJSON) != "" {
		_ = json.Unmarshal([]byte(rec.SettingsJSON), &rawSettings)
	}

	if pkg, err := ptadapter.ParsePackageJSON([]byte(rec.PackageJSON)); err == nil {
		view.Domains = pkg.Domains
		view.NetworkDomains = pkg.NetworkDomains
		view.CredentialDomains = pkg.CredentialDomains
		view.Operations = pkg.Operations
		view.SettingsFields = pkg.SettingsFields
		secretKeys := make(map[string]struct{})
		for _, f := range pkg.SettingsFields {
			if f.Secret {
				secretKeys[f.Key] = struct{}{}
			}
		}
		for k, v := range rawSettings {
			if _, isSecret := secretKeys[k]; isSecret {
				if strings.TrimSpace(v) != "" {
					view.SecretSetKeys = append(view.SecretSetKeys, k)
				}
				continue
			}
			view.Settings[k] = v
		}
	}
	return view
}

func listCustomPTAdaptersHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	items, err := store.CustomPTAdapters.List(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	views := make([]customPTAdapterView, 0, len(items))
	for _, rec := range items {
		views = append(views, buildCustomPTAdapterView(rec, false))
	}
	c.JSON(http.StatusOK, gin.H{"adapters": views})
}

func getCustomPTAdapterAIInstructionsHandler(c *gin.Context) {
	if strings.EqualFold(strings.TrimSpace(c.Query("format")), "json") {
		c.JSON(http.StatusOK, gin.H{
			"filename": "Hexgate-自定义站点-AI适配说明.md",
			"content":  ptadapter.AIGuideMarkdown,
		})
		return
	}
	c.Header("Content-Type", "text/markdown; charset=utf-8")
	c.Header("Content-Disposition", `attachment; filename="Hexgate-custom-site-ai-guide.md"`)
	c.String(http.StatusOK, ptadapter.AIGuideMarkdown)
}

func importCustomPTAdapterHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	var req struct {
		PackageJSON string          `json:"package_json"`
		Package     json.RawMessage `json:"package"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	raw := strings.TrimSpace(req.PackageJSON)
	if raw == "" && len(req.Package) > 0 {
		raw = strings.TrimSpace(string(req.Package))
	}
	if raw == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 .hexgate-site.json 适配包内容"})
		return
	}

	pkg, err := ptadapter.ParsePackageJSON([]byte(raw))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	normalizedJSON, err := pkg.MarshalExportJSON()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	rec, replaced, err := store.CustomPTAdapters.ImportOrReplace(
		store.DB, pkg.ID, pkg.Name, pkg.Version, pkg.Description, string(normalizedJSON),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// 新导入或替换后的适配包默认停用，并移除磁盘启用态文件，需人工预览确认后再启用
	syncCustomAdapterToDisk(rec)
	PublishServerEvent("subscriptions", map[string]any{"custom_adapter": rec.ID})

	msg := "已导入自定义站点适配包（默认停用，请安全预览后再启用）"
	if replaced {
		msg = "已更新自定义站点适配包并自动备份上一版本（默认停用，支持一键回退）"
	}
	c.JSON(http.StatusOK, gin.H{
		"message":  msg,
		"replaced": replaced,
		"adapter":  buildCustomPTAdapterView(*rec, true),
	})
}

func setCustomPTAdapterEnabledHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	id := strings.ToLower(strings.TrimSpace(c.Param("id")))
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	rec, err := store.CustomPTAdapters.SetEnabled(store.DB, id, req.Enabled)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到该自定义适配包"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	syncCustomAdapterToDisk(rec)
	PublishServerEvent("subscriptions", map[string]any{"custom_adapter": rec.ID, "enabled": rec.Enabled})
	c.JSON(http.StatusOK, gin.H{"adapter": buildCustomPTAdapterView(*rec, false)})
}

func updateCustomPTAdapterSettingsHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	id := strings.ToLower(strings.TrimSpace(c.Param("id")))
	rec, err := store.CustomPTAdapters.Get(store.DB, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到该自定义适配包"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var req struct {
		Settings map[string]string `json:"settings"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	existing := map[string]string{}
	if strings.TrimSpace(rec.SettingsJSON) != "" {
		_ = json.Unmarshal([]byte(rec.SettingsJSON), &existing)
	}
	for k, v := range req.Settings {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		// 密钥字段留空时保留原值；显式传 "__CLEAR__" 清空
		if v == "__CLEAR__" {
			delete(existing, k)
		} else if strings.TrimSpace(v) != "" {
			existing[k] = v
		}
	}
	encoded, _ := json.Marshal(existing)
	updated, err := store.CustomPTAdapters.UpdateSettings(store.DB, id, string(encoded))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	syncCustomAdapterToDisk(updated)
	c.JSON(http.StatusOK, gin.H{
		"message": "站点适配参数已保存",
		"adapter": buildCustomPTAdapterView(*updated, false),
	})
}

func rollbackCustomPTAdapterHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	id := strings.ToLower(strings.TrimSpace(c.Param("id")))
	rec, err := store.CustomPTAdapters.Get(store.DB, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到该自定义适配包"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(rec.PreviousPackageJSON) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "当前适配包没有可回退的历史版本"})
		return
	}
	prevPkg, err := ptadapter.ParsePackageJSON([]byte(rec.PreviousPackageJSON))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("历史版本校验失败: %v", err)})
		return
	}
	rolled, err := store.CustomPTAdapters.Rollback(store.DB, id, prevPkg.Name, prevPkg.Version, prevPkg.Description)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	syncCustomAdapterToDisk(rolled)
	PublishServerEvent("subscriptions", map[string]any{"custom_adapter": rolled.ID, "rollback": true})
	c.JSON(http.StatusOK, gin.H{
		"message": fmt.Sprintf("已回退至版本 %s（默认停用）", rolled.Version),
		"adapter": buildCustomPTAdapterView(*rolled, false),
	})
}

func exportCustomPTAdapterHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	id := strings.ToLower(strings.TrimSpace(c.Param("id")))
	rec, err := store.CustomPTAdapters.Get(store.DB, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到该自定义适配包"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	pkg, err := ptadapter.ParsePackageJSON([]byte(rec.PackageJSON))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// 严格导出纯净适配包，绝不包含本机 SettingsJSON 与站点 Cookie/APIKey
	exported, err := pkg.MarshalExportJSON()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.hexgate-site.json"`, pkg.ID))
	c.Data(http.StatusOK, "application/json; charset=utf-8", exported)
}

func deleteCustomPTAdapterHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	id := strings.ToLower(strings.TrimSpace(c.Param("id")))
	if err := store.CustomPTAdapters.Delete(store.DB, id); errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到该自定义适配包"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	removeCustomAdapterFromDisk(id)
	PublishServerEvent("subscriptions", map[string]any{"custom_adapter": id, "deleted": true})
	c.JSON(http.StatusOK, gin.H{"message": "已删除自定义站点适配包"})
}

func previewCustomPTAdapterHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.CustomPTAdapters == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	id := strings.ToLower(strings.TrimSpace(c.Param("id")))
	rec, err := store.CustomPTAdapters.Get(store.DB, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到该自定义适配包"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	pkg, err := ptadapter.ParsePackageJSON([]byte(rec.PackageJSON))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var req struct {
		Operation     string `json:"operation"`
		Query         string `json:"query"`
		BaseURL       string `json:"base_url"`
		Cookie        string `json:"cookie"`
		Authorization string `json:"authorization"`
		APIKey        string `json:"api_key"`
		RSSURL        string `json:"rss_url"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	op := strings.ToLower(strings.TrimSpace(req.Operation))
	if op == "" {
		op = "latest"
	}
	if !slices.Contains(ptadapter.PreviewOps, op) {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("安全预览仅允许只读操作 (%s)，禁止执行 %q", strings.Join(ptadapter.PreviewOps, "/"), op)})
		return
	}

	savedSettings := map[string]string{}
	if strings.TrimSpace(rec.SettingsJSON) != "" {
		_ = json.Unmarshal([]byte(rec.SettingsJSON), &savedSettings)
	}

	creds := ptadapter.AdapterCredentials{
		Cookie:        strings.TrimSpace(req.Cookie),
		Authorization: strings.TrimSpace(req.Authorization),
		APIKey:        strings.TrimSpace(req.APIKey),
		RSSURL:        strings.TrimSpace(req.RSSURL),
		Settings:      savedSettings,
	}
	baseURL := strings.TrimSpace(req.BaseURL)

	// 若未手填临时预览凭据，自动从已配置的同 site_id PT 插件实例回退凭据
	if creds.Cookie == "" && creds.APIKey == "" && strings.TrimSpace(configPath) != "" {
		if cfg, cfgErr := gcfg.Load(configPath); cfgErr == nil {
			for _, inst := range cfg.Plugins.Instances {
				if inst.Type != "pt" {
					continue
				}
				siteID := strings.ToLower(strings.TrimSpace(fmt.Sprint(inst.Extra["site_id"])))
				if siteID == pkg.ID {
					if baseURL == "" {
						baseURL = strings.TrimSpace(inst.BaseURL)
					}
					if creds.Cookie == "" {
						creds.Cookie = strings.TrimSpace(inst.Token)
					}
					if creds.APIKey == "" {
						creds.APIKey = strings.TrimSpace(inst.Token)
					}
					if creds.RSSURL == "" && inst.Extra["rss_url"] != nil {
						creds.RSSURL = strings.TrimSpace(fmt.Sprint(inst.Extra["rss_url"]))
					}
					break
				}
			}
		}
	}

	opts := ptadapter.RuntimeOptions{
		BaseURL:     baseURL,
		Credentials: creds,
		Timeout:     15 * time.Second,
	}
	start := time.Now()
	if op == "profile" {
		profile, execErr := ptadapter.ExecuteProfile(c.Request.Context(), pkg, opts)
		if execErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": execErr.Error(), "duration_ms": time.Since(start).Milliseconds()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":          true,
			"operation":   op,
			"duration_ms": time.Since(start).Milliseconds(),
			"profile":     profile,
		})
		return
	}

	items, execErr := ptadapter.ExecuteItems(c.Request.Context(), pkg, op, ptadapter.ExecutionInput{
		Query:    strings.TrimSpace(req.Query),
		Page:     1,
		MaxPages: 1,
		Limit:    ptadapter.MaxPreviewItems,
	}, opts)
	if execErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": execErr.Error(), "duration_ms": time.Since(start).Milliseconds()})
		return
	}
	if len(items) > ptadapter.MaxPreviewItems {
		items = items[:ptadapter.MaxPreviewItems]
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":          true,
		"operation":   op,
		"duration_ms": time.Since(start).Milliseconds(),
		"count":       len(items),
		"items":       items,
	})
}
