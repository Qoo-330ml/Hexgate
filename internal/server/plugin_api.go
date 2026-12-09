package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func listPluginsHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	categoryFilter := strings.ToLower(strings.TrimSpace(c.Query("category")))
	allDescriptors := pluginhost.Default().DiscoverPlugins(c.Request.Context())
	descriptors := make([]pluginhost.PluginDescriptor, 0, len(allDescriptors))
	for _, d := range allDescriptors {
		cat := string(d.Manifest.NormalizedCategory())
		if categoryFilter != "" && categoryFilter != "all" && cat != categoryFilter {
			continue
		}
		descriptors = append(descriptors, d)
	}

	allInstances := cfg.Plugins.Instances
	instances := make([]gcfg.PluginInstance, 0, len(allInstances))
	for _, inst := range allInstances {
		if categoryFilter != "" && categoryFilter != "all" && inst.NormalizedCategory() != categoryFilter {
			continue
		}
		instances = append(instances, inst)
	}

	c.JSON(http.StatusOK, gin.H{
		"plugins":   descriptors,
		"instances": instances,
	})
}

func upsertPluginInstanceHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}
	if pluginID == string(vfsplugin.Kind115) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "115 网盘账号池暂请在“115 网盘号池”标签页管理"})
		return
	}

	var req gcfg.PluginInstance
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	paramInstanceID := strings.TrimSpace(c.Param("instance_id"))
	if paramInstanceID != "" {
		req.ID = paramInstanceID
	}
	req.Type = pluginID
	req.Category = req.NormalizedCategory()
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "实例名称不能为空"})
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		req.ID = gcfg.DefaultPluginInstanceID(pluginID, req.Name)
	}

	var savedInst gcfg.PluginInstance
	var savedCfg *gcfg.Config
	var replacedOldID string
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		updated := false
		for i := range cfg.Plugins.Instances {
			cur := &cfg.Plugins.Instances[i]
			if strings.EqualFold(cur.ID, req.ID) || (paramInstanceID == "" && strings.EqualFold(cur.Name, req.Name) && gcfg.NormalizePluginStorageType(cur.Type) == pluginID) {
				if !strings.EqualFold(cur.ID, req.ID) {
					replacedOldID = cur.ID
				}
				// Preserve existing secrets on partial updates when omitted for the same endpoint.
				if req.Password == "" && strings.TrimSpace(req.BaseURL) == strings.TrimSpace(cur.BaseURL) && cur.Password != "" {
					req.Password = cur.Password
				}
				if req.Token == "" && strings.TrimSpace(req.BaseURL) == strings.TrimSpace(cur.BaseURL) && cur.Token != "" {
					req.Token = cur.Token
				}
				*cur = req
				updated = true
				break
			}
		}
		if !updated {
			cfg.Plugins.Instances = append(cfg.Plugins.Instances, req)
		}
		cfg.SyncStoragesFromPlugins()
		savedCfg = cfg
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if savedCfg != nil {
		for _, inst := range savedCfg.Plugins.Instances {
			if strings.EqualFold(inst.ID, req.ID) {
				savedInst = inst
				break
			}
		}
		if savedInst.ID == "" {
			for _, inst := range savedCfg.Plugins.Instances {
				if strings.EqualFold(inst.Name, req.Name) && gcfg.NormalizePluginStorageType(inst.Type) == pluginID {
					savedInst = inst
					break
				}
			}
		}
		if store != nil {
			go afterConfigSaved(*savedCfg)
		}
	}

	if replacedOldID != "" {
		_ = pluginhost.Default().DeleteManagedInstance(c.Request.Context(), pluginID, replacedOldID)
	}
	if savedInst.Enabled {
		if client, err := pluginhost.Default().EnsureClient(c.Request.Context(), pluginID); err == nil {
			_ = client.UpsertInstance(c.Request.Context(), toPluginRPCConfig(savedInst))
		}
	} else if savedInst.ID != "" {
		_ = pluginhost.Default().DeleteManagedInstance(c.Request.Context(), pluginID, savedInst.ID)
	}

	c.JSON(http.StatusOK, gin.H{"instance": savedInst, "instances": savedCfg.Plugins.Instances})
}

func reconcilePluginInstances(ctx context.Context, cfg gcfg.Config) {
	rpcInstances := make([]vfsplugin.InstanceConfig, 0, len(cfg.Plugins.Instances))
	policies := make(map[string]pluginhost.HostPolicy, len(cfg.Plugins.Instances))
	for _, inst := range cfg.Plugins.Instances {
		rpcInst := toPluginRPCConfig(inst)
		rpcInstances = append(rpcInstances, rpcInst)
		policies[rpcInst.ID] = pluginhost.HostPolicy{
			APIQPS:         inst.HostPolicy.QPS,
			DownloadQPS:    inst.HostPolicy.DownloadQPS,
			MinIntervalSec: inst.HostPolicy.MinIntervalSec,
			JitterRatio:    inst.HostPolicy.JitterRatio,
			MaxConcurrent:  inst.HostPolicy.MaxConcurrent,
		}
	}
	pluginhost.Default().ReconcileInstances(ctx, rpcInstances, policies)
}

func deletePluginInstanceHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	targetID := strings.TrimSpace(c.Param("instance_id"))
	if pluginID == "" || targetID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 和实例 ID 不能为空"})
		return
	}

	var removedID string
	var savedCfg *gcfg.Config
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		next := make([]gcfg.PluginInstance, 0, len(cfg.Plugins.Instances))
		for _, inst := range cfg.Plugins.Instances {
			matchType := gcfg.NormalizePluginStorageType(inst.Type) == pluginID
			matchKey := strings.EqualFold(inst.ID, targetID) || strings.EqualFold(inst.Name, targetID)
			if matchType && matchKey {
				removedID = inst.ID
				continue
			}
			next = append(next, inst)
		}
		if removedID == "" {
			return fmt.Errorf("未找到插件实例: %s", targetID)
		}
		cfg.Plugins.Instances = next
		cfg.SyncStoragesFromPlugins()
		savedCfg = cfg
		return nil
	}); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	_ = pluginhost.Default().DeleteManagedInstance(c.Request.Context(), pluginID, removedID)
	if savedCfg != nil && store != nil {
		go afterConfigSaved(*savedCfg)
	}

	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted_id": removedID})
}

func testPluginInstanceHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}

	var req gcfg.PluginInstance
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	req.Type = pluginID

	count, manifest, err := pluginhost.Default().TestEphemeralInstance(c.Request.Context(), toPluginRPCConfig(req))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("连接失败: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":           true,
		"name":         req.Name,
		"type":         pluginID,
		"root_entries": count,
		"manifest":     manifest,
	})
}

func startPluginAuthFlowHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	flowID := strings.TrimSpace(c.Param("flow"))
	if pluginID == "" || flowID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件或认证流标识不能为空"})
		return
	}

	var req vfsplugin.AuthStartRequest
	if err := bindOptionalJSON(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), pluginID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	resp, err := client.StartAuthFlow(c.Request.Context(), flowID, req.Params)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, resp)
}

func pollPluginAuthFlowHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	flowID := strings.TrimSpace(c.Param("flow"))
	sessionID := strings.TrimSpace(c.Query("session_id"))
	if pluginID == "" || flowID == "" || sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "参数不完整"})
		return
	}

	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), pluginID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	resp, err := client.PollAuthFlow(c.Request.Context(), flowID, sessionID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, resp)
}

func executePluginActionHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	instanceID := strings.TrimSpace(c.Param("instance_id"))
	actionID := strings.TrimSpace(c.Param("action"))
	if pluginID == "" || instanceID == "" || actionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件、实例和动作参数均不能为空"})
		return
	}

	var req vfsplugin.ActionRequest
	if err := bindOptionalJSON(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	inst := cfg.FindPluginInstanceAny(instanceID)
	var rpcCfg vfsplugin.InstanceConfig
	if inst != nil {
		rpcCfg = toPluginRPCConfig(*inst)
	} else if pluginID == string(vfsplugin.Kind115) {
		var found bool
		rpcCfg, found = find115CookieRPCConfig(cfg, instanceID)
		if !found {
			c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("未找到插件实例: %s", instanceID)})
			return
		}
	} else {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("未找到插件实例: %s", instanceID)})
		return
	}

	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), pluginID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if err := client.UpsertInstance(c.Request.Context(), rpcCfg); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	resp, err := client.ExecuteAction(c.Request.Context(), rpcCfg.ID, actionID, req.Params)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, resp)
}

func executePluginLevelActionHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	actionID := strings.TrimSpace(c.Param("action"))
	if pluginID == "" || actionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件和动作参数不能为空"})
		return
	}
	var req vfsplugin.ActionRequest
	if err := bindOptionalJSON(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), pluginID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	resp, err := client.ExecutePluginAction(c.Request.Context(), actionID, req.Params)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, resp)
}

func bindOptionalJSON(c *gin.Context, dst any) error {
	if c == nil || c.Request == nil || c.Request.Body == nil {
		return nil
	}
	if err := c.ShouldBindJSON(dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func diagnosePluginInstanceHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	instanceID := strings.TrimSpace(c.Param("instance_id"))
	if pluginID == "" || instanceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 和实例 ID 不能为空"})
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	inst := cfg.FindPluginInstanceAny(instanceID)
	if inst == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("未找到插件实例: %s", instanceID)})
		return
	}
	pol := pluginhost.HostPolicy{
		APIQPS:         inst.HostPolicy.QPS,
		DownloadQPS:    inst.HostPolicy.DownloadQPS,
		MinIntervalSec: inst.HostPolicy.MinIntervalSec,
		JitterRatio:    inst.HostPolicy.JitterRatio,
		MaxConcurrent:  inst.HostPolicy.MaxConcurrent,
	}
	srcCli, err := pluginhost.Default().AcquireSourceClient(toPluginRPCConfig(*inst), pol)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	diag, err := srcCli.DiagnoseSource(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, diag)
}

func find115CookieRPCConfig(cfg *gcfg.Config, instanceID string) (vfsplugin.InstanceConfig, bool) {
	if cfg == nil {
		return vfsplugin.InstanceConfig{}, false
	}
	target := strings.TrimSpace(instanceID)
	checkEntries := func(entries []gcfg.CookieEntry, role string) (vfsplugin.InstanceConfig, bool) {
		for idx, entry := range entries {
			if strings.TrimSpace(entry.Cookie) == "" {
				continue
			}
			id := fmt.Sprintf("115-%s-%d", role, idx+1)
			name := strings.TrimSpace(entry.Name)
			if strings.EqualFold(id, target) || (name != "" && strings.EqualFold(name, target)) {
				if name == "" {
					name = id
				}
				return vfsplugin.InstanceConfig{
					ID:      id,
					Name:    name,
					Type:    string(vfsplugin.Kind115),
					Enabled: entry.Enabled,
					Token:   entry.Cookie,
					Extra:   map[string]any{"role": role, "cookie": entry.Cookie},
				}, true
			}
		}
		return vfsplugin.InstanceConfig{}, false
	}
	if cfgRes, ok := checkEntries(cfg.Cookies.MainCookies, "main"); ok {
		return cfgRes, true
	}
	return checkEntries(cfg.Cookies.GuestCookies, "guest")
}

func toPluginRPCConfig(inst gcfg.PluginInstance) vfsplugin.InstanceConfig {
	return vfsplugin.InstanceConfig{
		ID:          inst.ID,
		Name:        inst.Name,
		Type:        gcfg.NormalizePluginStorageType(inst.Type),
		Enabled:     inst.Enabled,
		BaseURL:     inst.BaseURL,
		RootPath:    inst.RootPath,
		Username:    inst.Username,
		Password:    inst.Password,
		Token:       inst.Token,
		StreamMode:  inst.StreamMode,
		InsecureTLS: inst.InsecureTLS,
		Extra:       inst.Extra,
	}
}
