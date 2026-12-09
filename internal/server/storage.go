package server

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/playbackstate"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type resolvedServerDriver struct {
	Driver      *dualdriver.DualDriver
	Name        string
	StorageType string
}

func resolveServerDualDriver(cfg *gcfg.Config, requestedName string) (*resolvedServerDriver, error) {
	if cfg == nil {
		return nil, fmt.Errorf("配置不能为空")
	}
	name := strings.TrimSpace(requestedName)

	if name != "" {
		if inst := cfg.FindPluginInstance(name); inst != nil && gcfg.NormalizePluginStorageType(inst.Type) != string(vfs.Kind115) {
			dd, err := dualdriver.NewPluginInstanceDualDriver(*inst)
			if err != nil {
				return nil, fmt.Errorf("初始化存储驱动失败 [%s]: %w", name, err)
			}
			if err := dd.LoginCheck(); err != nil {
				return nil, fmt.Errorf("网盘连接检查失败 [%s]: %w", name, err)
			}
			return &resolvedServerDriver{
				Driver:      dd,
				Name:        strings.TrimSpace(inst.Name),
				StorageType: gcfg.NormalizePluginStorageType(inst.Type),
			}, nil
		}
		if storage := cfg.FindStorageByName(name); storage != nil && strings.EqualFold(strings.TrimSpace(storage.Name), name) {
			dd, err := dualdriver.NewStorageDualDriver(*storage)
			if err != nil {
				return nil, fmt.Errorf("初始化存储驱动失败 [%s]: %w", name, err)
			}
			if err := dd.LoginCheck(); err != nil {
				return nil, fmt.Errorf("网盘连接检查失败 [%s]: %w", name, err)
			}
			return &resolvedServerDriver{
				Driver:      dd,
				Name:        strings.TrimSpace(storage.Name),
				StorageType: strings.ToLower(strings.TrimSpace(storage.Type)),
			}, nil
		}
	}

	driverRef := cfg.FindIdleDualDriverByName(name, playbackstate.HasActiveAccount)
	if driverRef != nil && driverRef.Cookie != nil && strings.TrimSpace(driverRef.Cookie.Cookie) != "" {
		dd, err := dualdriver.NewCookie115DualDriver(driverRef.Cookie.Name, driverRef.Cookie.Cookie, cfg.Cookies.QPS, "")
		if err != nil {
			return nil, err
		}
		if err := dd.LoginCheck(); err != nil {
			return nil, fmt.Errorf("115 Cookie 登录失败 [%s]: %w", driverRef.Cookie.Name, err)
		}
		return &resolvedServerDriver{
			Driver:      dd,
			Name:        driverRef.Cookie.Name,
			StorageType: string(vfs.Kind115),
		}, nil
	}

	if name == "" {
		if storage := cfg.FindStorageByName(""); storage != nil {
			dd, err := dualdriver.NewStorageDualDriver(*storage)
			if err != nil {
				return nil, fmt.Errorf("初始化默认存储驱动失败 [%s]: %w", storage.Name, err)
			}
			if err := dd.LoginCheck(); err != nil {
				return nil, fmt.Errorf("默认网盘连接检查失败 [%s]: %w", storage.Name, err)
			}
			return &resolvedServerDriver{
				Driver:      dd,
				Name:        strings.TrimSpace(storage.Name),
				StorageType: strings.ToLower(strings.TrimSpace(storage.Type)),
			}, nil
		}
	}

	if name != "" {
		return nil, fmt.Errorf("指定的网盘存储不可用: %s", name)
	}
	return nil, fmt.Errorf("没有可用的 115 Cookie 账号或 WebDAV/OpenList 网盘存储")
}

func listConfiguredStorages(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	type storageSummary struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Type        string `json:"type"`
		Enabled     bool   `json:"enabled"`
		BaseURL     string `json:"base_url,omitempty"`
		RootPath    string `json:"root_path,omitempty"`
		StreamMode  string `json:"stream_mode,omitempty"`
		InsecureTLS bool   `json:"insecure_tls,omitempty"`
	}
	items := make([]storageSummary, 0, len(cfg.Plugins.Instances)+len(cfg.Storages)+len(cfg.Cookies.MainCookies))
	seen := make(map[string]struct{})
	addItem := func(item storageSummary) {
		key := strings.ToLower(strings.TrimSpace(item.ID))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(item.Name))
		}
		if key == "" {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		if nameKey := strings.ToLower(strings.TrimSpace(item.Name)); nameKey != "" {
			seen[nameKey] = struct{}{}
		}
		items = append(items, item)
	}
	for _, inst := range cfg.Plugins.Instances {
		if inst.NormalizedCategory() != "storage" {
			continue
		}
		id := strings.TrimSpace(inst.ID)
		name := strings.TrimSpace(inst.Name)
		if id == "" {
			id = name
		}
		if name == "" {
			name = id
		}
		addItem(storageSummary{
			ID:          id,
			Name:        name,
			Type:        inst.Type,
			Enabled:     inst.Enabled,
			BaseURL:     inst.BaseURL,
			RootPath:    inst.RootPath,
			StreamMode:  inst.StreamMode,
			InsecureTLS: inst.InsecureTLS,
		})
	}
	for _, s := range cfg.Storages {
		name := strings.TrimSpace(s.Name)
		addItem(storageSummary{
			ID:          name,
			Name:        name,
			Type:        s.Type,
			Enabled:     s.Enabled,
			BaseURL:     s.BaseURL,
			RootPath:    s.RootPath,
			StreamMode:  s.StreamMode,
			InsecureTLS: s.InsecureTLS,
		})
	}
	for idx, mc := range cfg.Cookies.MainCookies {
		if !mc.Enabled || strings.TrimSpace(mc.Cookie) == "" || strings.Contains(mc.Cookie, "请填写") {
			continue
		}
		name := strings.TrimSpace(mc.Name)
		if name == "" {
			name = fmt.Sprintf("cookie#%d", idx+1)
		}
		addItem(storageSummary{
			ID:      name,
			Name:    name,
			Type:    "115",
			Enabled: true,
		})
	}
	c.JSON(http.StatusOK, gin.H{"storages": items})
}

func testConfiguredStorage(c *gin.Context) {
	var req gcfg.StorageEntry
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	pluginType := pluginhost.NormalizePluginType(req.Type)
	count, _, err := pluginhost.Default().TestEphemeralInstance(c.Request.Context(), vfsplugin.InstanceConfig{
		Name:        req.Name,
		Type:        pluginType,
		Enabled:     req.Enabled,
		BaseURL:     req.BaseURL,
		RootPath:    req.RootPath,
		Username:    req.Username,
		Password:    req.Password,
		Token:       req.Token,
		StreamMode:  req.StreamMode,
		InsecureTLS: req.InsecureTLS,
	})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("连接失败: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":           true,
		"name":         req.Name,
		"type":         pluginType,
		"root_entries": count,
	})
}

func listStorageFolders(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}
	driverName := strings.TrimSpace(c.Query("driver_name"))
	if driverName == "" {
		driverName = strings.TrimSpace(c.Query("storage"))
	}
	resolved, err := resolveServerDualDriver(cfg, driverName)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	reqPath := strings.Trim(strings.TrimSpace(c.Query("path")), "/")
	ctx := c.Request.Context()
	targetPath := "/"
	if reqPath != "" {
		targetPath = "/" + reqPath
	}
	current, err := resolved.Driver.GetFileByPath(ctx, targetPath)
	if err != nil || current == nil || !current.IsDir() {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("目录不存在: %v", err)})
		return
	}
	files, err := resolved.Driver.ListFiles(ctx, current.ID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("读取目录失败: %v", err)})
		return
	}
	folders := make([]folderItem, 0)
	for _, f := range files {
		if !f.IsDir() {
			continue
		}
		childPath := f.Name
		if reqPath != "" {
			childPath = reqPath + "/" + f.Name
		}
		folders = append(folders, folderItem{
			ID:   f.ID,
			Name: f.Name,
			Path: childPath,
		})
	}
	sort.Slice(folders, func(i, j int) bool {
		return strings.ToLower(folders[i].Name) < strings.ToLower(folders[j].Name)
	})
	c.JSON(http.StatusOK, gin.H{
		"path":        reqPath,
		"id":          current.ID,
		"driver_name": resolved.Name,
		"driver_type": resolved.StorageType,
		"folders":     folders,
	})
}
