package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
)

func bindingScopeFor115Account(name string) string {
	return "115:account:" + strings.TrimSpace(name)
}

func bindingScopeForStrmTask(index int) string {
	return fmt.Sprintf("strm:task:%d", index)
}

// extract115AccountFingerprint 从 115 Cookie 或 OAuth 令牌提取稳定的账号身份指纹：
// - Cookie 含 UID=<userId>_... 时提取 UID 主体（同账号重新扫码刷新 Cookie 不会误判为换号）
// - 否则对非空凭据做 SHA-256 短哈希
func extract115AccountFingerprint(cookie, token, refreshToken string) string {
	if uid := extract115UIDFromCookie(cookie); uid != "" {
		return "uid:" + uid
	}
	raw := strings.TrimSpace(firstNonEmpty(cookie, refreshToken, token))
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("hexgate-115-fp:" + raw))
	return "hash:" + hex.EncodeToString(sum[:8])
}

func extract115UIDFromCookie(cookie string) string {
	for _, part := range strings.Split(cookie, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "UID") {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if idx := strings.IndexByte(v, '_'); idx > 0 {
			return strings.TrimSpace(v[:idx])
		}
		return v
	}
	return ""
}

func bindingAccountFingerprintsFromConfig(cfg *gcfg.Config) map[string]string {
	out := make(map[string]string)
	if cfg == nil {
		return out
	}
	for _, inst := range cfg.Plugins.Instances {
		if !inst.Enabled || gcfg.NormalizePluginStorageType(inst.Type) != "115" {
			continue
		}
		name := strings.TrimSpace(inst.Name)
		if name == "" {
			continue
		}
		cookie := strings.TrimSpace(inst.Token)
		if cookie == "" && inst.Extra != nil {
			if raw, ok := inst.Extra["cookie"].(string); ok {
				cookie = strings.TrimSpace(raw)
			}
		}
		refreshTok := ""
		if inst.Extra != nil {
			if raw, ok := inst.Extra["refresh_token"].(string); ok {
				refreshTok = strings.TrimSpace(raw)
			}
		}
		if fp := extract115AccountFingerprint(cookie, inst.Token, refreshTok); fp != "" {
			out[name] = fp
		}
	}
	for i, c := range cfg.Cookies.MainCookies {
		if !c.Enabled || strings.TrimSpace(c.Cookie) == "" {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = fmt.Sprintf("主账号 #%d", i+1)
		}
		if _, exists := out[name]; !exists {
			if fp := extract115AccountFingerprint(c.Cookie, "", ""); fp != "" {
				out[name] = fp
			}
		}
	}
	for i, c := range cfg.Cookies.GuestCookies {
		if !c.Enabled || strings.TrimSpace(c.Cookie) == "" {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = fmt.Sprintf("游客账号 #%d", i+1)
		}
		if _, exists := out[name]; !exists {
			if fp := extract115AccountFingerprint(c.Cookie, "", ""); fp != "" {
				out[name] = fp
			}
		}
	}
	for i, acc := range cfg.Open115.Accounts {
		if !acc.Enabled || strings.TrimSpace(acc.RefreshToken) == "" {
			continue
		}
		name := strings.TrimSpace(acc.Name)
		if name == "" {
			name = fmt.Sprintf("Open115 #%d", i+1)
		}
		if _, exists := out[name]; !exists {
			if fp := extract115AccountFingerprint("", acc.AccessToken, acc.RefreshToken); fp != "" {
				out[name] = fp
			}
		}
	}
	return out
}

func currentBindingGenerationHighWater() int64 {
	if store == nil || store.DB == nil || store.BindingGenerations == nil {
		return 1
	}
	gen, err := store.BindingGenerations.HighWater(store.DB)
	if err != nil || gen < 1 {
		return 1
	}
	return gen
}

func currentBindingGenerationForAccount(accountName string) int64 {
	if store == nil || store.DB == nil || store.BindingGenerations == nil {
		return 1
	}
	gen, err := store.BindingGenerations.CurrentGeneration(store.DB, bindingScopeFor115Account(accountName))
	if err != nil || gen < 1 {
		return currentBindingGenerationHighWater()
	}
	return gen
}

func currentBindingGenerationForTask(taskIndex int, driverName string) int64 {
	hw := currentBindingGenerationHighWater()
	if store == nil || store.DB == nil || store.BindingGenerations == nil {
		return hw
	}
	best := hw
	if taskIndex >= 0 {
		if g, err := store.BindingGenerations.CurrentGeneration(store.DB, bindingScopeForStrmTask(taskIndex)); err == nil && g > best {
			best = g
		}
	}
	if strings.TrimSpace(driverName) != "" {
		if g, err := store.BindingGenerations.CurrentGeneration(store.DB, bindingScopeFor115Account(driverName)); err == nil && g > best {
			best = g
		}
	}
	return best
}

// reconcile115BindingGenerations 在服务启动与配置保存后检查所有 115 账号与 STRM 根目录绑定，
// 若检测到换绑，自动递增单调代际号并清理旧 PickCode/目录缓存、重置生活事件游标并通知 115 插件与 302 缓存失效。
func reconcile115BindingGenerations(cfg *gcfg.Config) (bumpedScopes []string, highWater int64) {
	if cfg == nil || store == nil || store.DB == nil || store.BindingGenerations == nil {
		return nil, 1
	}

	fps := bindingAccountFingerprintsFromConfig(cfg)
	affectedDrivers := make(map[string]int64)

	for name, fp := range fps {
		gen, bumped, err := store.BindingGenerations.EnsureAndCheck(
			store.DB,
			bindingScopeFor115Account(name),
			fp,
			"",
			"115_account_rebound",
		)
		if err != nil {
			continue
		}
		if bumped {
			bumpedScopes = append(bumpedScopes, name)
			affectedDrivers[name] = gen
		}
	}

	for idx, task := range cfg.Strm.Tasks {
		driverName := strings.TrimSpace(task.DriverName)
		fp := fps[driverName]
		gen, bumped, err := store.BindingGenerations.EnsureAndCheck(
			store.DB,
			bindingScopeForStrmTask(idx),
			fp,
			strings.TrimSpace(task.Path),
			"strm_binding_changed",
		)
		if err != nil {
			continue
		}
		if bumped {
			label := firstNonEmpty(strings.TrimSpace(task.Name), fmt.Sprintf("STRM#%d", idx+1))
			bumpedScopes = append(bumpedScopes, label)
			if driverName != "" {
				if prev := affectedDrivers[driverName]; gen > prev {
					affectedDrivers[driverName] = gen
				}
			} else {
				strmIncrementalTracker.InvalidateDriver("")
			}
		}
	}

	highWater = currentBindingGenerationHighWater()
	if len(bumpedScopes) > 0 {
		_, _ = store.PathPickCodes.DeleteBeforeGeneration(store.DB, highWater)
		for drvName, gen := range affectedDrivers {
			_ = store.PurgeDriverRemoteCaches(drvName)
			strmIncrementalTracker.InvalidateDriver(drvName)
			if store.StrmLifeEvents != nil {
				_ = store.StrmLifeEvents.ResetCursorForGeneration(store.DB, drvName, gen)
			}
		}
		sync115PluginBindingGeneration(highWater)
		go invalidateAllRedir302Caches(cfg)

		hexlog.New("warn", "115", "115.binding_generation_bumped").
			Narrative("检测到 115 账号或绑定目录变更，已推进绑定代际号至 #%d 并作废旧缓存", highWater).
			Group("代际隔离",
				hexlog.Mono("全局高水位", fmt.Sprintf("#%d", highWater)),
				hexlog.F("受影响绑定", strings.Join(bumpedScopes, "、")),
			).
			Emit(store)
		PublishServerEvent("strm", map[string]any{"binding_generation": highWater, "reason": "rebind"})
		PublishServerEvent("playback", map[string]any{"binding_generation": highWater, "reason": "rebind"})
	} else {
		sync115PluginBindingGeneration(highWater)
	}
	return bumpedScopes, highWater
}

func sync115PluginBindingGeneration(gen int64) {
	if gen <= 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		client, err := pluginhost.Default().EnsureClient(ctx, "115")
		if err != nil || client == nil {
			return
		}
		_, _ = client.ExecutePluginAction(ctx, "sync_binding_generation", map[string]any{
			"generation": gen,
		})
	}()
}

func get115BindingGenerationsHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.BindingGenerations == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	items, err := store.BindingGenerations.ListAll(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询绑定代际状态失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"high_water": currentBindingGenerationHighWater(),
		"items":      items,
	})
}
