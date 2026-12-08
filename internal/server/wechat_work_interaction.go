package server

import (
	"context"
	"encoding/xml"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
)

type wechatWorkInboundMessage struct {
	FromUserName string `xml:"FromUserName"`
	CreateTime   int64  `xml:"CreateTime"`
	MsgType      string `xml:"MsgType"`
	Content      string `xml:"Content"`
	MsgID        string `xml:"MsgId"`
	Event        string `xml:"Event"`
	EventKey     string `xml:"EventKey"`
	AgentID      string `xml:"AgentID"`
}

var wechatWorkInteractionState = struct {
	sync.Mutex
	Seen map[string]time.Time
}{Seen: make(map[string]time.Time)}

func handleWeChatWorkInteraction(cfg *gcfg.Config, app gcfg.WeChatWorkAppNotificationConfig, plain string) {
	var msg wechatWorkInboundMessage
	if err := xml.Unmarshal([]byte(plain), &msg); err != nil {
		store.LogSystem("warn", "wechatwork", "解析企业微信消息失败: "+err.Error())
		return
	}
	msg.FromUserName = strings.TrimSpace(msg.FromUserName)
	if msg.FromUserName == "" || !wechatWorkAdminAllowed(app.AdminUsers, msg.FromUserName) {
		return
	}
	if duplicateWeChatWorkMessage(msg) {
		return
	}
	if strings.EqualFold(strings.TrimSpace(msg.MsgType), "event") {
		handleWeChatWorkMenu(cfg, app, msg.FromUserName, strings.TrimSpace(msg.EventKey))
		return
	}
	if !strings.EqualFold(strings.TrimSpace(msg.MsgType), "text") {
		replyWeChatWork(app, msg.FromUserName, "暂不支持", "请发送115分享链接或资源名称。")
		return
	}
	handleWeChatWorkText(cfg, app, msg.FromUserName, strings.TrimSpace(msg.Content))
}

func handleWeChatWorkMenu(cfg *gcfg.Config, app gcfg.WeChatWorkAppNotificationConfig, user, key string) {
	switch key {
	case "hexgate_search":
		replyWeChatWork(app, user, "搜索资源", "请直接发送电影或剧集名称。")
	case "hexgate_transfer":
		replyWeChatWork(app, user, "转存115", "请直接发送115分享链接。")
	case "hexgate_status":
		replyWeChatWork(app, user, "系统状态", wechatWorkStatus(cfg))
	case "hexgate_tasks":
		replyWeChatWork(app, user, "任务状态", wechatWorkTasks())
	case "hexgate_errors":
		replyWeChatWork(app, user, "最近错误", wechatWorkErrors())
	case "hexgate_panel":
		replyWeChatWorkLink(cfg, app, user, "Hexgate 面板", "/")
	case "hexgate_users":
		replyWeChatWorkLink(cfg, app, user, "用户管理", "/monitor?section=management&tab=users")
	case "hexgate_invites":
		replyWeChatWorkLink(cfg, app, user, "邀请码", "/monitor?section=management&tab=invites")
	default:
		replyWeChatWork(app, user, "使用帮助", wechatWorkHelp())
	}
}

func handleWeChatWorkText(cfg *gcfg.Config, app gcfg.WeChatWorkAppNotificationConfig, user, content string) {
	if content == "" {
		return
	}
	if _, _, err := parse115ShareLink(content); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		result, err := runShareTransfer(ctx, shareTransferRequest{Link: content}, false)
		cancel()
		if err != nil {
			replyWeChatWork(app, user, "转存失败", err.Error())
			return
		}
		replyWeChatWork(app, user, "转存已接收", fmt.Sprintf("保存目录：%s\n识别整理任务：%d", result.SavePath, result.OrganizerTask+1))
		return
	}
	switch strings.ToLower(content) {
	case "帮助", "help":
		replyWeChatWork(app, user, "使用帮助", wechatWorkHelp())
		return
	case "状态", "status":
		replyWeChatWork(app, user, "系统状态", wechatWorkStatus(cfg))
		return
	case "任务", "tasks":
		replyWeChatWork(app, user, "任务状态", wechatWorkTasks())
		return
	case "错误", "errors":
		replyWeChatWork(app, user, "最近错误", wechatWorkErrors())
		return
	}
	handleWeChatWorkTransferOnly(app, user)
}

// handleWeChatWorkTransferOnly 提示当前仅支持分享链接转存。
func handleWeChatWorkTransferOnly(app gcfg.WeChatWorkAppNotificationConfig, user string) {
	replyWeChatWork(app, user, "暂不支持", "请直接发送 115 分享链接进行转存。")
}

func wechatWorkStatus(cfg *gcfg.Config) string {
	configured := cfg != nil && cfg.IsConfigured()
	return fmt.Sprintf("Hexgate：%s\nCaddy：%s\nEmby：%s",
		onOff(configured), detectCaddyStatus(), onOff(cfg != nil && strings.TrimSpace(cfg.Emby.URL) != ""))
}

func wechatWorkTasks() string {
	tasks := listScheduledTasks()
	if len(tasks) == 0 {
		return "暂无计划任务。"
	}
	if len(tasks) > 5 {
		tasks = tasks[:5]
	}
	lines := make([]string, 0, len(tasks))
	for _, task := range tasks {
		lines = append(lines, fmt.Sprintf("%s\n下次：%s", task.Name, task.NextAt.Format("01-02 15:04")))
	}
	return strings.Join(lines, "\n")
}

func wechatWorkErrors() string {
	if store == nil || store.DB == nil || store.SystemLogs == nil {
		return "日志服务未初始化。"
	}
	logs, _, err := store.SystemLogs.List(store.DB, database.SystemLogQuery{Level: "error", Limit: 5, Page: 1})
	if err != nil {
		return err.Error()
	}
	if len(logs) == 0 {
		return "最近没有错误。"
	}
	lines := make([]string, 0, len(logs))
	for _, entry := range logs {
		lines = append(lines, entry.CreatedAt.Format("01-02 15:04")+" "+truncateWeChatWorkText(entry.Message, 80))
	}
	return strings.Join(lines, "\n")
}

func wechatWorkHelp() string {
	return "发送115分享链接：直接转存\n命令：状态、任务、错误、帮助"
}

func replyWeChatWorkLink(cfg *gcfg.Config, app gcfg.WeChatWorkAppNotificationConfig, user, title, path string) {
	base := ""
	if cfg != nil {
		base = normalizePublicBaseURL(firstNonEmptyString(cfg.System.PublicHost, cfg.System.Host))
	}
	if base == "" {
		replyWeChatWork(app, user, title, "请先配置 system.public_host。")
		return
	}
	replyWeChatWork(app, user, title, base+path)
}

func replyWeChatWork(app gcfg.WeChatWorkAppNotificationConfig, user, title, content string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := notificationSender.SendWeChatWorkAppTo(ctx, app, user, notification.Message{Title: title, Content: content}); err != nil {
		store.LogSystem("warn", "wechatwork", "回复企业微信消息失败: "+err.Error())
	}
}

func wechatWorkAdminAllowed(adminUsers, user string) bool {
	users := wechatWorkToUsers(adminUsers)
	if len(users) == 0 {
		return true
	}
	for _, allowed := range users {
		if strings.EqualFold(allowed, user) {
			return true
		}
	}
	return false
}

func wechatWorkToUsers(users string) []string {
	return strings.FieldsFunc(users, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	})
}

func duplicateWeChatWorkMessage(msg wechatWorkInboundMessage) bool {
	key := strings.TrimSpace(msg.MsgID)
	if key == "" {
		key = fmt.Sprintf("%s:%d:%s:%s", msg.FromUserName, msg.CreateTime, msg.Event, msg.EventKey)
	}
	now := time.Now()
	wechatWorkInteractionState.Lock()
	defer wechatWorkInteractionState.Unlock()
	for existing, expiresAt := range wechatWorkInteractionState.Seen {
		if now.After(expiresAt) {
			delete(wechatWorkInteractionState.Seen, existing)
		}
	}
	if _, ok := wechatWorkInteractionState.Seen[key]; ok {
		return true
	}
	wechatWorkInteractionState.Seen[key] = now.Add(10 * time.Minute)
	return false
}

func truncateWeChatWorkText(value string, max int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max]) + "…"
}

func onOff(value bool) string {
	if value {
		return "正常"
	}
	return "未就绪"
}
