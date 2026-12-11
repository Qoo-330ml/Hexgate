package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

type ptRSSDiscoverResult struct {
	Supported       bool   `json:"supported"`
	AutoRSSDisabled bool   `json:"auto_rss_disabled"`
	Passkey         string `json:"passkey"`
	AutoRSSURL      string `json:"auto_rss_url"`
	CustomRSSURL    string `json:"custom_rss_url"`
	EffectiveRSSURL string `json:"effective_rss_url"`
	FeedChannel     string `json:"feed_channel"`
	Discovered      bool   `json:"discovered"`
	Message         string `json:"message"`
}

var ptDiscoverRSSInvoker = defaultPTDiscoverRSSInvoker

func defaultPTDiscoverRSSInvoker(ctx context.Context, inst gcfg.PluginInstance, systemProxy string, force bool) (*ptRSSDiscoverResult, error) {
	client, err := pluginhost.Default().EnsureClient(ctx, "pt")
	if err != nil {
		return nil, err
	}
	rpcCfg := toPluginRPCConfigWithSystem(inst, systemProxy)
	if err := client.UpsertInstance(ctx, rpcCfg); err != nil {
		return nil, err
	}
	resp, err := client.ExecuteAction(ctx, rpcCfg.ID, "discover_rss", map[string]any{"force": force})
	if err != nil {
		return nil, err
	}
	return parsePTDiscoverRSSResponse(resp), nil
}

func parsePTDiscoverRSSResponse(resp *vfsplugin.ActionResponse) *ptRSSDiscoverResult {
	if resp == nil {
		return nil
	}
	out := &ptRSSDiscoverResult{
		Message: strings.TrimSpace(resp.Message),
	}
	if resp.Data == nil {
		return out
	}
	if b, ok := resp.Data["supported"].(bool); ok {
		out.Supported = b
	}
	if b, ok := resp.Data["auto_rss_disabled"].(bool); ok {
		out.AutoRSSDisabled = b
	}
	if b, ok := resp.Data["discovered"].(bool); ok {
		out.Discovered = b
	}
	out.Passkey = extraStringValue(resp.Data, "passkey")
	out.AutoRSSURL = extraStringValue(resp.Data, "auto_rss_url")
	out.CustomRSSURL = extraStringValue(resp.Data, "custom_rss_url")
	out.EffectiveRSSURL = extraStringValue(resp.Data, "effective_rss_url")
	out.FeedChannel = extraStringValue(resp.Data, "feed_channel")
	return out
}

func ptInstanceNeedsAutoRSSFill(inst gcfg.PluginInstance, force bool) bool {
	if !inst.Enabled || gcfg.NormalizePluginStorageType(inst.Type) != "pt" {
		return false
	}
	if instanceDriver(inst) != ptcatalog.DriverNexusPHP {
		return false
	}
	hasCookie := strings.TrimSpace(inst.Token) != ""
	hasPasskey := extraStringValue(inst.Extra, "passkey") != ""
	hasAutoRSS := extraStringValue(inst.Extra, "auto_rss_url") != ""
	if !hasCookie && !hasPasskey {
		return false
	}
	if force {
		return true
	}
	return !hasPasskey || !hasAutoRSS
}

// autoFillPTRSSForInstances probes enabled NexusPHP PT instances that have a Cookie or passkey
// and persists discovered passkey + auto_rss_url into config.yaml without overriding custom rss_url.
func autoFillPTRSSForInstances(ctx context.Context, instanceIDs []string, force bool) map[string]ptRSSDiscoverResult {
	results := make(map[string]ptRSSDiscoverResult)
	if strings.TrimSpace(configPath) == "" {
		return results
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil || cfg == nil {
		return results
	}

	var wantSet map[string]bool
	if len(instanceIDs) > 0 {
		wantSet = make(map[string]bool, len(instanceIDs))
		for _, id := range instanceIDs {
			if s := strings.ToLower(strings.TrimSpace(id)); s != "" {
				wantSet[s] = true
			}
		}
	}

	candidates := make([]gcfg.PluginInstance, 0)
	for _, inst := range cfg.Plugins.Instances {
		if wantSet != nil && !wantSet[strings.ToLower(strings.TrimSpace(inst.ID))] {
			continue
		}
		if ptInstanceNeedsAutoRSSFill(inst, force) {
			candidates = append(candidates, inst)
		}
	}
	if len(candidates) == 0 {
		return results
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)

	for _, inst := range candidates {
		inst := inst
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			res, probeErr := ptDiscoverRSSInvoker(probeCtx, inst, cfg.System.Proxy, force)
			if probeErr != nil || res == nil || !res.Supported {
				return
			}
			if res.Passkey == "" && res.AutoRSSURL == "" {
				return
			}
			mu.Lock()
			results[inst.ID] = *res
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(results) == 0 {
		return results
	}

	var updatedInsts []gcfg.PluginInstance
	var updatedProxy string
	if err := gcfg.Update(configPath, func(target *gcfg.Config) error {
		updatedProxy = target.System.Proxy
		for i := range target.Plugins.Instances {
			inst := &target.Plugins.Instances[i]
			res, ok := results[inst.ID]
			if !ok {
				continue
			}
			if inst.Extra == nil {
				inst.Extra = map[string]any{}
			}
			changed := false
			curPK := extraStringValue(inst.Extra, "passkey")
			if res.Passkey != "" && (curPK == "" || force) && curPK != res.Passkey {
				inst.Extra["passkey"] = res.Passkey
				changed = true
			}
			curAuto := extraStringValue(inst.Extra, "auto_rss_url")
			if res.AutoRSSURL != "" && curAuto != res.AutoRSSURL {
				inst.Extra["auto_rss_url"] = res.AutoRSSURL
				changed = true
			}
			if changed {
				updatedInsts = append(updatedInsts, *inst)
			}
		}
		return nil
	}); err != nil {
		if logger != nil {
			logger.Warnf("回填 PT 自动 RSS 配置失败: %v", err)
		}
		return results
	}

	if len(updatedInsts) > 0 {
		// Sync refreshed passkey into live plugin process when pluginhost is active.
		if client, cErr := pluginhost.Default().EnsureClient(ctx, "pt"); cErr == nil && client != nil {
			for _, inst := range updatedInsts {
				_ = client.UpsertInstance(ctx, toPluginRPCConfigWithSystem(inst, updatedProxy))
			}
		}
		names := make([]string, 0, len(updatedInsts))
		for _, inst := range updatedInsts {
			names = append(names, inst.Name)
		}
		msg := fmt.Sprintf("已为 %d 个 PT 站点自动提取 Passkey 并生成 RSS 订阅链接（%s）", len(names), strings.Join(names, "、"))
		if logger != nil {
			logger.Infof("%s", msg)
		}
		if store != nil {
			hexlog.New("info", "subscription", "pt.rss_autofilled").
				Narrative("%s", msg).
				Metric("已更新站点", fmt.Sprintf("%d 个", len(names)), "good").
				Group("站点", hexlog.F("列表", strings.Join(names, "、"))).
				Emit(store)
		}
	}
	return results
}

func persistPTDiscoverRSSActionResult(ctx context.Context, instanceID string, resp *vfsplugin.ActionResponse, overwritePasskey bool) *gcfg.PluginInstance {
	res := parsePTDiscoverRSSResponse(resp)
	if res == nil || !res.Supported || (res.Passkey == "" && res.AutoRSSURL == "") {
		return nil
	}
	var updated *gcfg.PluginInstance
	var updatedProxy string
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		updatedProxy = cfg.System.Proxy
		for i := range cfg.Plugins.Instances {
			inst := &cfg.Plugins.Instances[i]
			if !strings.EqualFold(inst.ID, instanceID) {
				continue
			}
			if inst.Extra == nil {
				inst.Extra = map[string]any{}
			}
			curPK := extraStringValue(inst.Extra, "passkey")
			if res.Passkey != "" && (curPK == "" || overwritePasskey) {
				inst.Extra["passkey"] = res.Passkey
			}
			if res.AutoRSSURL != "" {
				inst.Extra["auto_rss_url"] = res.AutoRSSURL
			}
			cp := *inst
			updated = &cp
			break
		}
		return nil
	}); err != nil {
		if logger != nil {
			logger.Warnf("持久化 PT discover_rss 结果失败 | 实例=%s | 错误=%v", instanceID, err)
		}
		return nil
	}
	if updated != nil {
		if client, cErr := pluginhost.Default().EnsureClient(ctx, "pt"); cErr == nil && client != nil {
			_ = client.UpsertInstance(ctx, toPluginRPCConfigWithSystem(*updated, updatedProxy))
		}
	}
	return updated
}
