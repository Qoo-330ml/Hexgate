package server

import (
	"context"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

func syncWeChatWorkMenus(cfg gcfg.Config) {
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
	for _, app := range cfg.Notification.WeChatWorkApps {
		if !app.Enabled {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := notificationSender.ReplaceWeChatWorkAppMenu(ctx, app, menu)
		cancel()
		if err != nil {
			hexlog.New("warn", "wechatwork", "wecom.menu_sync_failed").
				Narrative("同步企业微信应用「%s」自定义菜单失败", firstNonEmpty(app.Name, "未命名")).
				Group("企业微信", hexlog.F("应用", firstNonEmpty(app.Name, "未命名"))).
				Error(err).
				Emit(store)
			continue
		}
		hexlog.New("info", "wechatwork", "wecom.menu_synced").
			Narrative("已更新企业微信应用「%s」自定义菜单", firstNonEmpty(app.Name, "未命名")).
			Group("企业微信", hexlog.F("应用", firstNonEmpty(app.Name, "未命名"))).
			Emit(store)
	}
}

func wechatWorkMenuButton(name, key string) map[string]string {
	return map[string]string{"type": "click", "name": name, "key": key}
}
