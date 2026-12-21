package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	pluginSecretMaskSentinel = "••••••••"
	pluginUITicketTTL        = 60 * time.Second
	maxActiveUITickets       = 512
)

// pluginSandboxCSP strictly isolates sandboxed plugin UI documents:
// - connect-src 'none' blocks direct XHR/fetch to main site or external exfiltration
// - frame-ancestors 'self' allows embedding only inside Hexgate
// - base-uri 'none' and form-action 'none' block navigation hijacking
const pluginSandboxCSP = "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; font-src 'self' data:; connect-src 'none'; frame-ancestors 'self'; form-action 'none'; base-uri 'none'"

type pluginUITicketRecord struct {
	PluginID   string
	InstanceID string
	Username   string
	EntryPath  string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

type pluginUITicketStore struct {
	mu      sync.Mutex
	now     func() time.Time
	tickets map[string]pluginUITicketRecord // key: sha256(rawToken)
}

func newPluginUITicketStore() *pluginUITicketStore {
	return &pluginUITicketStore{
		now:     time.Now,
		tickets: make(map[string]pluginUITicketRecord),
	}
}

var defaultPluginUITickets = newPluginUITicketStore()

func hashPluginUITicket(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

func (s *pluginUITicketStore) Issue(pluginID, instanceID, username, entryPath string, ttl time.Duration) (string, pluginUITicketRecord, error) {
	if ttl <= 0 {
		ttl = pluginUITicketTTL
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", pluginUITicketRecord{}, err
	}
	raw := hex.EncodeToString(buf[:])
	now := s.now()
	rec := pluginUITicketRecord{
		PluginID:   pluginhost.NormalizePluginType(pluginID),
		InstanceID: strings.TrimSpace(instanceID),
		Username:   strings.TrimSpace(username),
		EntryPath:  strings.TrimSpace(entryPath),
		CreatedAt:  now,
		ExpiresAt:  now.Add(ttl),
	}
	key := hashPluginUITicket(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	if len(s.tickets) >= maxActiveUITickets {
		// Evict oldest ticket to bound memory under bursty requests.
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.tickets {
			if oldestKey == "" || v.CreatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.CreatedAt
			}
		}
		if oldestKey != "" {
			delete(s.tickets, oldestKey)
		}
	}
	s.tickets[key] = rec
	return raw, rec, nil
}

// Consume validates and atomically invalidates a one-time UI ticket for pluginID.
func (s *pluginUITicketStore) Consume(pluginID, rawTicket string) (pluginUITicketRecord, error) {
	rawTicket = strings.TrimSpace(rawTicket)
	if rawTicket == "" {
		return pluginUITicketRecord{}, errors.New("缺少一次性 UI 票据")
	}
	normPlugin := pluginhost.NormalizePluginType(pluginID)
	key := hashPluginUITicket(rawTicket)
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	rec, ok := s.tickets[key]
	if !ok {
		return pluginUITicketRecord{}, errors.New("UI 票据无效或已使用")
	}
	if !strings.EqualFold(rec.PluginID, normPlugin) {
		// Do not consume a ticket belonging to another plugin, just reject cross-plugin use.
		return pluginUITicketRecord{}, errors.New("UI 票据与目标插件不匹配")
	}
	// Strictly single-use: delete immediately on first valid consumption.
	delete(s.tickets, key)
	if now.After(rec.ExpiresAt) {
		return pluginUITicketRecord{}, errors.New("UI 票据已过期")
	}
	return rec, nil
}

func (s *pluginUITicketStore) pruneExpiredLocked(now time.Time) {
	for k, v := range s.tickets {
		if now.After(v.ExpiresAt) {
			delete(s.tickets, k)
		}
	}
}

func isKnownPluginSecretKey(key string, manifest *vfsplugin.Manifest) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return false
	}
	switch k {
	case "password", "token", "passkey", "api_key", "apikey", "api_hash", "secret", "client_secret", "cookie", "access_token", "refresh_token":
		return true
	}
	if manifest != nil {
		secrets := manifest.SecretFieldKeys()
		if secrets[key] || secrets[k] {
			return true
		}
	}
	return false
}

func resolvePluginInstanceForKey(cfg *gcfg.Config, pluginID, instanceID string) (*gcfg.PluginInstance, error) {
	if cfg == nil {
		return nil, fmt.Errorf("配置未加载")
	}
	normType := pluginhost.NormalizePluginType(pluginID)
	instanceID = strings.TrimSpace(instanceID)
	if instanceID != "" {
		for i := range cfg.Plugins.Instances {
			inst := &cfg.Plugins.Instances[i]
			if gcfg.NormalizePluginStorageType(inst.Type) != normType {
				continue
			}
			if strings.EqualFold(inst.ID, instanceID) || strings.EqualFold(inst.Name, instanceID) {
				return inst, nil
			}
		}
		return nil, fmt.Errorf("未找到插件实例: %s", instanceID)
	}
	var matched []*gcfg.PluginInstance
	for i := range cfg.Plugins.Instances {
		inst := &cfg.Plugins.Instances[i]
		if gcfg.NormalizePluginStorageType(inst.Type) == normType {
			matched = append(matched, inst)
		}
	}
	if len(matched) == 1 {
		return matched[0], nil
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("插件 %s 暂无已配置实例", normType)
	}
	return nil, fmt.Errorf("存在多个实例，请指定 instance_id")
}

func readPluginInstanceFieldValue(inst *gcfg.PluginInstance, key string) (string, bool) {
	if inst == nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "password":
		return inst.Password, inst.Password != ""
	case "token":
		return inst.Token, inst.Token != ""
	}
	if inst.Extra != nil {
		if raw, ok := inst.Extra[key]; ok && raw != nil {
			val := fmt.Sprint(raw)
			return val, val != ""
		}
	}
	return "", false
}

// getPluginSecretHandler handles GET /api/plugins/:id/secrets/:key (admin-only).
// Reveals a single sensitive field on demand without exposing all secrets in list APIs.
func getPluginSecretHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	key := strings.TrimSpace(c.Param("key"))
	instanceID := strings.TrimSpace(c.Query("instance_id"))
	if pluginID == "" || key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 和字段键名不能为空"})
		return
	}

	manifest, _ := pluginhost.Default().LookupPluginManifest(c.Request.Context(), pluginID)
	if !isKnownPluginSecretKey(key, manifest) {
		c.JSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("字段 %q 非声明的敏感密钥字段，拒绝读取", key)})
		return
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	inst, err := resolvePluginInstanceForKey(cfg, pluginID, instanceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	val, hasVal := readPluginInstanceFieldValue(inst, key)
	c.Header("Cache-Control", "no-store, private")
	c.Header("Pragma", "no-cache")
	c.Header("X-Content-Type-Options", "nosniff")
	c.JSON(http.StatusOK, gin.H{
		"plugin_id":   pluginID,
		"instance_id": inst.ID,
		"key":         key,
		"has_value":   hasVal,
		"value":       val,
	})
}

type pluginFormOptionsRequest struct {
	FieldKey      string         `json:"field_key"`
	InstanceID    string         `json:"instance_id,omitempty"`
	Action        string         `json:"action,omitempty"`
	CurrentValues map[string]any `json:"current_values,omitempty"`
	Query         string         `json:"query,omitempty"`
}

// queryPluginFormOptionsHandler handles POST /api/plugins/:id/form-options (admin-only).
func queryPluginFormOptionsHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}
	var req pluginFormOptionsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	req.FieldKey = strings.TrimSpace(req.FieldKey)
	if req.FieldKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "field_key 不能为空"})
		return
	}

	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), pluginID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	actionName := strings.TrimSpace(req.Action)
	if actionName != "" && actionName != "form_options" {
		params := map[string]any{
			"field_key":      req.FieldKey,
			"instance_id":    strings.TrimSpace(req.InstanceID),
			"current_values": req.CurrentValues,
			"query":          strings.TrimSpace(req.Query),
		}
		if cfg, lErr := gcfg.Load(configPath); lErr == nil && cfg != nil {
			params = injectSystemProxyIntoParams(pluginID, params, cfg.System.Proxy)
		}
		actResp, err := client.ExecutePluginAction(c.Request.Context(), actionName, params)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, vfsplugin.ParseOptionsFromActionResponse(req.FieldKey, actResp))
		return
	}

	resp, err := client.GetFormOptions(c.Request.Context(), vfsplugin.FormOptionsRequest{
		FieldKey:      req.FieldKey,
		InstanceID:    strings.TrimSpace(req.InstanceID),
		CurrentValues: req.CurrentValues,
		Query:         strings.TrimSpace(req.Query),
	})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, resp)
}

type issuePluginUITicketRequest struct {
	InstanceID string `json:"instance_id,omitempty"`
}

// issuePluginUITicketHandler handles POST /api/plugins/:id/ui-ticket (admin-only).
// Mints a 60s single-use ticket scoped strictly to loading this plugin's static UI assets.
func issuePluginUITicketHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}
	var req issuePluginUITicketRequest
	if err := bindOptionalJSON(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	manifest, err := pluginhost.Default().LookupPluginManifest(c.Request.Context(), pluginID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if manifest == nil || !manifest.HasUIEntry() {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("插件 %s 未启用自定义 UI 入口", pluginID)})
		return
	}
	cleanEntry, err := vfsplugin.SanitizeUIAssetPath(manifest.UIEntry.EntryPath, "index.html")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	username := ""
	if v, ok := c.Get("username"); ok {
		username = fmt.Sprint(v)
	}
	rawTicket, rec, err := defaultPluginUITickets.Issue(pluginID, req.InstanceID, username, cleanEntry, pluginUITicketTTL)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "签发 UI 票据失败"})
		return
	}

	entryURL := fmt.Sprintf("/api/plugins/%s/ui-assets/%s?ticket=%s", pluginID, cleanEntry, rawTicket)
	c.Header("Cache-Control", "no-store, private")
	c.JSON(http.StatusOK, gin.H{
		"ticket":      rawTicket,
		"plugin_id":   pluginID,
		"instance_id": rec.InstanceID,
		"entry_path":  cleanEntry,
		"entry_url":   entryURL,
		"ttl_seconds": int(pluginUITicketTTL.Seconds()),
		"expires_at":  rec.ExpiresAt.UTC().Format(time.RFC3339),
		"ui_entry":    manifest.UIEntry,
	})
}

// servePluginUIAssetHandler handles GET /api/plugins/:id/ui-assets/*filepath (public, ticket-gated).
// Main-site JWTs are intentionally NOT accepted here; access requires a valid 60s single-use ui-ticket.
func servePluginUIAssetHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 不能为空"})
		return
	}

	rawTicket := strings.TrimSpace(c.Query("ticket"))
	rec, err := defaultPluginUITickets.Consume(pluginID, rawTicket)
	if err != nil {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}

	rawPath := strings.TrimPrefix(c.Param("filepath"), "/")
	if rawPath == "" {
		rawPath = rec.EntryPath
	}
	asset, err := pluginhost.Default().ResolveUIAsset(c.Request.Context(), pluginID, rawPath)
	if err != nil {
		status := http.StatusNotFound
		var pe *vfsplugin.PluginError
		if errors.As(err, &pe) && pe != nil {
			status = vfsplugin.HTTPStatusForCode(pe.Code)
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}

	c.Header("Content-Security-Policy", pluginSandboxCSP)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("Cache-Control", "no-store, private")
	c.Header("Pragma", "no-cache")
	c.Data(http.StatusOK, asset.ContentType, asset.Data)
}

func maskPluginInstanceSecrets(inst gcfg.PluginInstance, manifest *vfsplugin.Manifest) (map[string]any, []string) {
	secretSet := make([]string, 0)
	extra := make(map[string]any, len(inst.Extra))
	for k, v := range inst.Extra {
		if isKnownPluginSecretKey(k, manifest) {
			if s := strings.TrimSpace(fmt.Sprint(v)); v != nil && s != "" {
				extra[k] = pluginSecretMaskSentinel
				secretSet = append(secretSet, k)
			} else {
				extra[k] = ""
			}
		} else {
			extra[k] = v
		}
	}
	password := ""
	if inst.Password != "" {
		password = pluginSecretMaskSentinel
		secretSet = append(secretSet, "password")
	}
	token := ""
	if inst.Token != "" {
		token = pluginSecretMaskSentinel
		secretSet = append(secretSet, "token")
	}
	return map[string]any{
		"id":           inst.ID,
		"name":         inst.Name,
		"category":     inst.NormalizedCategory(),
		"type":         inst.Type,
		"enabled":      inst.Enabled,
		"base_url":     inst.BaseURL,
		"root_path":    inst.RootPath,
		"username":     inst.Username,
		"password":     password,
		"token":        token,
		"stream_mode":  inst.StreamMode,
		"insecure_tls": inst.InsecureTLS,
		"extra":        extra,
	}, secretSet
}

// getPluginUIBridgeConfigHandler handles GET /api/plugins/:id/instances/:instance_id/ui-config (admin-only).
// Returns masked instance configuration suitable for handing into a sandboxed plugin iframe via postMessage.
func getPluginUIBridgeConfigHandler(c *gin.Context) {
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
	inst, err := resolvePluginInstanceForKey(cfg, pluginID, instanceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	manifest, _ := pluginhost.Default().LookupPluginManifest(c.Request.Context(), pluginID)
	masked, secretSet := maskPluginInstanceSecrets(*inst, manifest)
	c.Header("Cache-Control", "no-store, private")
	c.JSON(http.StatusOK, gin.H{
		"config":            masked,
		"secret_fields_set": secretSet,
	})
}

var bridgeForbiddenConfigKeys = map[string]bool{
	"enabled":     true,
	"host_policy": true,
	"permissions": true,
	"category":    true,
	"type":        true,
	"id":          true,
}

// savePluginUIBridgeConfigHandler handles PATCH /api/plugins/:id/instances/:instance_id/ui-config (admin-only).
// Enforces server-side defense-in-depth: explicitly forbids mutating enabled, host_policy, permissions, type, category, or id.
func savePluginUIBridgeConfigHandler(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	instanceID := strings.TrimSpace(c.Param("instance_id"))
	if pluginID == "" || instanceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "插件 ID 和实例 ID 不能为空"})
		return
	}

	var raw map[string]any
	if err := c.ShouldBindJSON(&raw); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	for key := range raw {
		normKey := strings.ToLower(strings.TrimSpace(key))
		if bridgeForbiddenConfigKeys[normKey] {
			c.JSON(http.StatusForbidden, gin.H{
				"error": fmt.Sprintf("插件 UI Bridge 禁止修改受保护字段 %q（enabled/权限策略/实例标识仅限宿主管理）", key),
			})
			return
		}
	}
	if extraMap, ok := raw["extra"].(map[string]any); ok {
		for k := range extraMap {
			normKey := strings.ToLower(strings.TrimSpace(k))
			if normKey == "enabled" || normKey == "permissions" || normKey == "host_policy" {
				c.JSON(http.StatusForbidden, gin.H{
					"error": fmt.Sprintf("插件 UI Bridge 禁止通过 extra 修改受保护字段 %q", k),
				})
				return
			}
		}
	}

	manifest, _ := pluginhost.Default().LookupPluginManifest(c.Request.Context(), pluginID)
	var updatedInst gcfg.PluginInstance
	var savedCfg *gcfg.Config
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		target, findErr := resolvePluginInstanceForKey(cfg, pluginID, instanceID)
		if findErr != nil {
			return findErr
		}
		if v, ok := raw["name"].(string); ok && strings.TrimSpace(v) != "" {
			target.Name = strings.TrimSpace(v)
		}
		if v, ok := raw["base_url"].(string); ok {
			target.BaseURL = strings.TrimSpace(v)
		}
		if v, ok := raw["root_path"].(string); ok {
			target.RootPath = strings.TrimSpace(v)
		}
		if v, ok := raw["username"].(string); ok {
			target.Username = strings.TrimSpace(v)
		}
		if v, ok := raw["stream_mode"].(string); ok {
			target.StreamMode = strings.TrimSpace(v)
		}
		if v, ok := raw["insecure_tls"].(bool); ok {
			target.InsecureTLS = v
		}
		if v, ok := raw["password"].(string); ok && v != "" && v != pluginSecretMaskSentinel {
			target.Password = v
		}
		if v, ok := raw["token"].(string); ok && v != "" && v != pluginSecretMaskSentinel {
			target.Token = v
		}
		if extraMap, ok := raw["extra"].(map[string]any); ok {
			nextExtra := make(map[string]any, len(target.Extra)+len(extraMap))
			maps.Copy(nextExtra, target.Extra)
			for k, v := range extraMap {
				if isKnownPluginSecretKey(k, manifest) {
					if strVal, isStr := v.(string); isStr && (strVal == "" || strVal == pluginSecretMaskSentinel) {
						// Preserve existing secret when omitted or masked sentinel is echoed back.
						continue
					}
				}
				nextExtra[k] = v
			}
			target.Extra = nextExtra
		}
		updatedInst = *target
		savedCfg = cfg
		return nil
	}); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	if savedCfg != nil && store != nil {
		go afterConfigSaved(*savedCfg)
	}
	if updatedInst.Enabled {
		if client, err := pluginhost.Default().EnsureClient(c.Request.Context(), pluginID); err == nil {
			sysProxy := ""
			if savedCfg != nil {
				sysProxy = savedCfg.System.Proxy
			}
			_ = client.UpsertInstance(c.Request.Context(), toPluginRPCConfigWithSystem(updatedInst, sysProxy))
		}
	}

	masked, secretSet := maskPluginInstanceSecrets(updatedInst, manifest)
	PublishServerEvent("config", map[string]any{"scope": "plugin_ui_config", "plugin_id": pluginID, "instance_id": updatedInst.ID})
	c.JSON(http.StatusOK, gin.H{
		"ok":                true,
		"config":            masked,
		"secret_fields_set": secretSet,
	})
}
