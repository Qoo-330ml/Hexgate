package server

import (
	"context"
	"fmt"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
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
			store.LogSystem("warn", "wechatwork", fmt.Sprintf("同步企业微信菜单失败 | 应用=%s | 错误=%v", firstNonEmpty(app.Name, "未命名"), err))
			continue
		}
		store.LogSystem("info", "wechatwork", fmt.Sprintf("企业微信菜单已更新 | 应用=%s", firstNonEmpty(app.Name, "未命名")))
	}
}

func wechatWorkMenuButton(name, key string) map[string]string {
	return map[string]string{"type": "click", "name": name, "key": key}
}
