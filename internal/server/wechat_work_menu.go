package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

var (
	wechatWorkMenuSyncMu     sync.Mutex
	wechatWorkMenuSyncedHash = make(map[string]string)
)

type wechatWorkMenuSyncItem struct {
	app         gcfg.WeChatWorkAppNotificationConfig
	key         string
	fingerprint string
}

func seedWeChatWorkMenuSyncState(cfg gcfg.Config) {
	next := make(map[string]string)
	for i, app := range cfg.Notification.WeChatWorkApps {
		if !app.Enabled {
			continue
		}
		key := wechatWorkMenuAppKey(i, app)
		next[key] = wechatWorkMenuAppFingerprint(app)
	}
	wechatWorkMenuSyncMu.Lock()
	wechatWorkMenuSyncedHash = next
	wechatWorkMenuSyncMu.Unlock()
}

func resetWeChatWorkMenuSyncState() {
	wechatWorkMenuSyncMu.Lock()
	wechatWorkMenuSyncedHash = make(map[string]string)
	wechatWorkMenuSyncMu.Unlock()
}

func wechatWorkMenuAppKey(index int, app gcfg.WeChatWorkAppNotificationConfig) string {
	corpID := strings.TrimSpace(app.CorpID)
	agentID := strings.TrimSpace(app.AgentID)
	if corpID != "" || agentID != "" {
		return corpID + "\x00" + agentID
	}
	return fmt.Sprintf("idx:%d", index)
}

func wechatWorkMenuAppFingerprint(app gcfg.WeChatWorkAppNotificationConfig) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(app.CorpID),
		strings.TrimSpace(app.AgentID),
		strings.TrimSpace(app.Secret),
		strings.TrimSpace(app.ProxyURL),
		strings.TrimSpace(app.Token),
		strings.TrimSpace(app.EncodingAESKey),
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func syncWeChatWorkMenus(cfg gcfg.Config) {
	activeKeys := make(map[string]struct{})
	pending := make([]wechatWorkMenuSyncItem, 0, len(cfg.Notification.WeChatWorkApps))
	seenPending := make(map[string]struct{})

	wechatWorkMenuSyncMu.Lock()
	for i, app := range cfg.Notification.WeChatWorkApps {
		if !app.Enabled {
			continue
		}
		key := wechatWorkMenuAppKey(i, app)
		activeKeys[key] = struct{}{}
		fp := wechatWorkMenuAppFingerprint(app)
		if wechatWorkMenuSyncedHash[key] == fp {
			continue
		}
		if _, dup := seenPending[key]; dup {
			continue
		}
		seenPending[key] = struct{}{}
		pending = append(pending, wechatWorkMenuSyncItem{
			app:         app,
			key:         key,
			fingerprint: fp,
		})
	}
	for key := range wechatWorkMenuSyncedHash {
		if _, active := activeKeys[key]; !active {
			delete(wechatWorkMenuSyncedHash, key)
		}
	}
	wechatWorkMenuSyncMu.Unlock()

	if len(pending) == 0 {
		return
	}

	menu := map[string]any{"button": []any{
		map[string]any{"name": "资源", "sub_button": []any{
			wechatWorkMenuButton("搜索资源", "hexgate_search"),
			wechatWorkMenuButton("转存115", "hexgate_transfer"),
			wechatWorkMenuButton("我的订阅", "hexgate_subscriptions"),
		}},
		map[string]any{"name": "管理", "sub_button": []any{
			wechatWorkMenuButton("系统状态", "hexgate_status"),
			wechatWorkMenuButton("任务状态", "hexgate_tasks"),
			wechatWorkMenuButton("最近错误", "hexgate_errors"),
		}},
		map[string]any{"name": "Hexgate", "sub_button": []any{
			wechatWorkMenuButton("打开面板", "hexgate_panel"),
			wechatWorkMenuButton("用户管理", "hexgate_users"),
			wechatWorkMenuButton("邀请码", "hexgate_invites"),
			wechatWorkMenuButton("使用帮助", "hexgate_help"),
		}},
	}}

	for _, item := range pending {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := notificationSender.ReplaceWeChatWorkAppMenu(ctx, item.app, menu)
		cancel()

		wechatWorkMenuSyncMu.Lock()
		wechatWorkMenuSyncedHash[item.key] = item.fingerprint
		wechatWorkMenuSyncMu.Unlock()

		appName := firstNonEmpty(item.app.Name, "未命名")
		if err != nil {
			if store != nil {
				hexlog.New("warn", "wechatwork", "wecom.menu_sync_failed").
					Narrative("同步企业微信应用「%s」自定义菜单失败", appName).
					Group("企业微信", hexlog.F("应用", appName)).
					Error(err).
					Emit(store)
			}
			continue
		}
		if logger != nil {
			logger.Debugf("已更新企业微信应用「%s」自定义菜单", appName)
		}
	}
}

func wechatWorkMenuButton(name, key string) map[string]string {
	return map[string]string{"type": "click", "name": name, "key": key}
}
