package server

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type pluginOAuthCallbackExecFunc func(ctx context.Context, pluginID, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error)

func resolvePluginOAuthCallbackAction(manifest *vfsplugin.Manifest) (actionID string, displayName string, ok bool) {
	if manifest == nil {
		return "", "", false
	}
	displayName = strings.TrimSpace(manifest.DisplayName)
	if displayName == "" {
		displayName = manifest.ID
	}
	for _, flow := range manifest.AuthFlows {
		if !strings.EqualFold(strings.TrimSpace(flow.Kind), "oauth") {
			continue
		}
		cb := strings.TrimSpace(flow.CallbackAction)
		if cb == "" {
			cb = "complete_oauth_callback"
		}
		return cb, displayName, true
	}
	return "", displayName, false
}

func executePluginOAuthCallbackAction(ctx context.Context, pluginID, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	client, err := pluginhost.Default().EnsureClient(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if cfg, lErr := gcfg.Load(configPath); lErr == nil && cfg != nil {
		params = injectSystemProxyIntoParams(pluginID, params, cfg.System.Proxy)
	}
	return client.ExecutePluginAction(ctx, actionID, params)
}

func handlePluginOAuthCallback(c *gin.Context) {
	pluginID := pluginhost.NormalizePluginType(c.Param("id"))
	if pluginID == "" {
		renderPluginOAuthResultPage(c, http.StatusBadRequest, false, "授权参数错误", "缺少插件标识。", false)
		return
	}
	manifest, err := pluginhost.Default().LookupPluginManifest(c.Request.Context(), pluginID)
	if err != nil || manifest == nil {
		renderPluginOAuthResultPage(c, http.StatusNotFound, false, "插件未就绪", fmt.Sprintf("未找到插件 %s 或插件暂不可用。", pluginID), false)
		return
	}
	actionID, displayName, ok := resolvePluginOAuthCallbackAction(manifest)
	if !ok {
		renderPluginOAuthResultPage(c, http.StatusBadRequest, false, displayName+" 不支持 OAuth 回调", "该插件未声明 OAuth 认证流。", false)
		return
	}
	handlePluginOAuthCallbackWithExec(c, pluginID, displayName, actionID, manifest, executePluginOAuthCallbackAction)
}

func handlePluginOAuthCallbackWithExec(
	c *gin.Context,
	pluginID, displayName, actionID string,
	manifest *vfsplugin.Manifest,
	execFn pluginOAuthCallbackExecFunc,
) {
	if strings.TrimSpace(displayName) == "" {
		displayName = pluginID
	}
	if strings.TrimSpace(actionID) == "" {
		actionID = "complete_oauth_callback"
	}

	sessionID := strings.TrimSpace(c.Param("session_id"))
	params := map[string]any{}
	if c.Request != nil && c.Request.URL != nil {
		for k, vals := range c.Request.URL.Query() {
			if len(vals) > 0 {
				params[k] = strings.TrimSpace(vals[0])
			}
		}
		params["callback_url"] = c.Request.URL.String()
	}
	if sessionID != "" {
		params["session_id"] = sessionID
	} else {
		sessionID = firstNonEmptyStr(extraStringValue(params, "session_id"))
	}

	state := extraStringValue(params, "state")
	pid := extraStringValue(params, "pid")
	if sessionID == "" && state == "" && pid == "" && extraStringValue(params, "code") == "" && extraStringValue(params, "access_token") == "" && extraStringValue(params, "token") == "" {
		renderPluginOAuthResultPage(c, http.StatusBadRequest, false, "授权参数不完整", "缺少授权会话标识，请返回 Hexgate 重新点击登录。", false)
		return
	}

	// Normalize common OAuth query aliases without overwriting explicit query keys.
	setParamIfEmpty := func(key string, candidates ...string) {
		if extraStringValue(params, key) != "" {
			return
		}
		if v := firstNonEmptyStr(candidates...); v != "" {
			params[key] = v
		}
	}
	setParamIfEmpty("access_token", c.Query("token"))
	setParamIfEmpty("userid", c.Query("user_id"), c.Query("userId"), c.Query("uid"), c.Query("id"))
	setParamIfEmpty("proxy_user_key", c.Query("proxyUserKey"), c.Query("user_key"), c.Query("userKey"), c.Query("key"))
	setParamIfEmpty("username", c.Query("name"), c.Query("nickname"), c.Query("display_name"))
	setParamIfEmpty("error", c.Query("err"))
	setParamIfEmpty("error_description", c.Query("message"))

	resp, err := execFn(c.Request.Context(), pluginID, actionID, params)
	if err != nil {
		renderPluginOAuthResultPage(c, http.StatusBadRequest, false, displayName+" 授权失败", err.Error(), false)
		return
	}
	if resp == nil || !resp.OK {
		msg := displayName + " 授权未完成，请返回 Hexgate 重试。"
		if resp != nil && strings.TrimSpace(resp.Message) != "" {
			msg = resp.Message
		}
		renderPluginOAuthResultPage(c, http.StatusBadRequest, false, displayName+" 授权失败", msg, false)
		return
	}

	autoSaved := false
	if instID := extraStringValue(resp.Data, "instance_id"); instID != "" {
		if persistPluginExtraFieldsWithManifest(c.Request.Context(), pluginID, instID, resp.Data, manifest) {
			autoSaved = true
		}
	}

	detail := strings.TrimSpace(resp.Message)
	if detail == "" {
		detail = displayName + " 账号授权已完成。"
	}
	renderPluginOAuthResultPage(c, http.StatusOK, true, displayName+" 账号授权成功", detail, autoSaved)
}

func persistPluginExtraFields(ctx context.Context, pluginID, instanceID string, data map[string]any) bool {
	manifest, _ := pluginhost.Default().LookupPluginManifest(ctx, pluginID)
	return persistPluginExtraFieldsWithManifest(ctx, pluginID, instanceID, data, manifest)
}

func persistPluginExtraFieldsWithManifest(
	ctx context.Context,
	pluginID, instanceID string,
	data map[string]any,
	manifest *vfsplugin.Manifest,
) bool {
	pluginID = pluginhost.NormalizePluginType(pluginID)
	instanceID = strings.TrimSpace(instanceID)
	if pluginID == "" || instanceID == "" || len(data) == 0 {
		return false
	}

	rawPersist, ok := data["persist_extra"].(map[string]any)
	if !ok || len(rawPersist) == 0 {
		return false
	}

	allowedKeys := allowedPluginSchemaKeys(manifest)
	extraUpdates := make(map[string]any, len(rawPersist))
	for k, v := range rawPersist {
		key := strings.TrimSpace(k)
		if key == "" || v == nil || strings.HasPrefix(key, "_") {
			continue
		}
		if len(allowedKeys) > 0 {
			if _, ok := allowedKeys[key]; !ok {
				continue
			}
		}
		extraUpdates[key] = v
	}
	if len(extraUpdates) == 0 {
		return false
	}

	var updatedInst gcfg.PluginInstance
	var updatedCfg *gcfg.Config
	found := false
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		for i := range cfg.Plugins.Instances {
			cur := &cfg.Plugins.Instances[i]
			if gcfg.NormalizePluginStorageType(cur.Type) != pluginID {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(cur.ID), instanceID) {
				continue
			}
			if cur.Extra == nil {
				cur.Extra = map[string]any{}
			}
			for k, v := range extraUpdates {
				cur.Extra[k] = v
			}
			updatedInst = *cur
			found = true
			break
		}
		if !found {
			return fmt.Errorf("未找到插件实例: %s", instanceID)
		}
		updatedCfg = cfg
		return nil
	}); err != nil {
		return false
	}

	if updatedCfg != nil && updatedInst.Enabled {
		if client, err := pluginhost.Default().EnsureClient(ctx, pluginID); err == nil {
			_ = client.UpsertInstance(ctx, toPluginRPCConfigWithSystem(updatedInst, updatedCfg.System.Proxy))
		}
	}
	return true
}

func allowedPluginSchemaKeys(manifest *vfsplugin.Manifest) map[string]struct{} {
	if manifest == nil {
		return nil
	}
	allowed := make(map[string]struct{}, len(manifest.ConfigSchema.Fields))
	for _, f := range manifest.ConfigSchema.Fields {
		if k := strings.TrimSpace(f.Key); k != "" {
			allowed[k] = struct{}{}
		}
	}
	if manifest.SettingsSchema != nil {
		for _, sec := range manifest.SettingsSchema.Sections {
			for _, f := range sec.Fields {
				if k := strings.TrimSpace(f.Key); k != "" {
					allowed[k] = struct{}{}
				}
			}
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	return allowed
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func renderPluginOAuthResultPage(c *gin.Context, status int, ok bool, title, detail string, autoSaved bool) {
	icon := "✕"
	accent := "#ef4444"
	accentBg := "rgba(239, 68, 68, 0.12)"
	hint := "请返回 Hexgate 页面重试授权。"
	autoCloseScript := ""
	if ok {
		icon = "✓"
		accent = "#10b981"
		accentBg = "rgba(16, 185, 129, 0.12)"
		if autoSaved {
			hint = "授权信息已自动回传并保存到当前实例，可以关闭此页面返回 Hexgate。"
		} else {
			hint = "授权信息已自动回传给 Hexgate，请切回原页面点击「保存实例」生效。"
		}
		autoCloseScript = `<script>setTimeout(function(){try{if(window.opener){window.close();}}catch(e){}},1200);</script>`
	}

	page := fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>%s - Hexgate</title>
<style>
  :root { color-scheme: light dark; }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    min-height: 100dvh;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 20px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    background: #f8fafc;
    color: #0f172a;
  }
  @media (prefers-color-scheme: dark) {
    body { background: #0b1120; color: #f8fafc; }
    .card { background: #111827 !important; border-color: rgba(148,163,184,0.2) !important; }
    .muted { color: #94a3b8 !important; }
    .btn-secondary { background: rgba(148,163,184,0.14) !important; color: #e2e8f0 !important; }
  }
  .card {
    width: 100%%;
    max-width: 420px;
    border-radius: 20px;
    border: 1px solid rgba(15,23,42,0.08);
    background: #ffffff;
    padding: 28px 24px;
    text-align: center;
    box-shadow: 0 18px 40px rgba(15,23,42,0.08);
  }
  .icon {
    width: 56px;
    height: 56px;
    margin: 0 auto 16px;
    border-radius: 999px;
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 28px;
    font-weight: 700;
    color: %s;
    background: %s;
  }
  h1 { margin: 0 0 8px; font-size: 19px; font-weight: 650; }
  p { margin: 0; font-size: 14px; line-height: 1.6; word-break: break-word; }
  .muted { margin-top: 10px; font-size: 13px; color: #64748b; }
  .actions { margin-top: 22px; display: flex; gap: 10px; justify-content: center; flex-wrap: wrap; }
  .btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    height: 40px;
    padding: 0 18px;
    border-radius: 12px;
    font-size: 14px;
    font-weight: 550;
    border: none;
    text-decoration: none;
    cursor: pointer;
  }
  .btn-primary { background: #2563eb; color: #ffffff; }
  .btn-secondary { background: #f1f5f9; color: #0f172a; }
</style>
</head>
<body>
  <main class="card">
    <div class="icon">%s</div>
    <h1>%s</h1>
    <p>%s</p>
    <p class="muted">%s</p>
    <div class="actions">
      <button type="button" class="btn btn-primary" onclick="window.close()">关闭此页</button>
      <a class="btn btn-secondary" href="/">返回 Hexgate</a>
    </div>
  </main>
  %s
</body>
</html>`,
		html.EscapeString(title),
		accent,
		accentBg,
		icon,
		html.EscapeString(title),
		html.EscapeString(detail),
		html.EscapeString(hint),
		autoCloseScript,
	)

	c.Header("Cache-Control", "no-store")
	c.Data(status, "text/html; charset=utf-8", []byte(page))
}
