package server

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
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
		hexlog.New("warn", "wechatwork", "wecom.parse_failed").
			Narrative("解析企业微信应用「%s」的回调 XML 消息失败", firstNonEmpty(app.Name, "未命名")).
			Group("企业微信", hexlog.F("应用", firstNonEmpty(app.Name, "未命名"))).
			Error(err).
			Emit(store)
		return
	}
	msg.FromUserName = strings.TrimSpace(msg.FromUserName)
	if msg.FromUserName == "" || !wechatWorkAdminAllowed(app.AdminUsers, msg.FromUserName) {
		if store != nil {
			hexlog.New("warn", "wechatwork", "wecom.unauthorized").
				Narrative("已拒绝未授权企业微信用户「%s」向应用「%s」发起交互", firstNonEmpty(msg.FromUserName, "空"), firstNonEmpty(app.Name, "未命名")).
				Group("企业微信", hexlog.F("应用", firstNonEmpty(app.Name, "未命名")), hexlog.Mono("企微用户", firstNonEmpty(msg.FromUserName, "空"))).
				Emit(store)
		}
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
	case "hexgate_subscriptions":
		replyWeChatWork(app, user, "我的订阅", wechatWorkSubscriptionsList())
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
	case "预算", "budget":
		replyWeChatWork(app, user, "115 账号预算", wechatWorkBudgets())
		return
	case "回收", "待删除", "deletions":
		replyWeChatWork(app, user, "延迟回收站", wechatWorkPendingDeletions())
		return
	case "订阅", "subs", "subscriptions":
		replyWeChatWork(app, user, "我的订阅", wechatWorkSubscriptionsList())
		return
	case "体检", "health":
		replyWeChatWork(app, user, "订阅全链路体检", wechatWorkSubscriptionHealth())
		return
	}
	if arg, ok := trimWeChatCommandPrefix(content, "订阅 ", "sub "); ok {
		handleWeChatWorkQuickSubscribe(app, user, arg)
		return
	}
	if arg, ok := trimWeChatCommandPrefix(content, "追更 ", "搜源 ", "searchsub "); ok {
		handleWeChatWorkSearchSubscription(app, user, arg)
		return
	}
	handleWeChatWorkSearchOrHelp(cfg, app, user, content)
}

func handleWeChatWorkSearchOrHelp(cfg *gcfg.Config, app gcfg.WeChatWorkAppNotificationConfig, user, content string) {
	query := strings.TrimSpace(content)
	for _, prefix := range []string{"搜 ", "搜索 ", "search "} {
		if strings.HasPrefix(strings.ToLower(query), prefix) {
			query = strings.TrimSpace(query[len(prefix):])
			break
		}
	}
	if query == "" || cfg == nil || strings.TrimSpace(cfg.Organizer.TMDBAPIKey) == "" {
		replyWeChatWork(app, user, "使用帮助", wechatWorkHelp())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tmdb := organizer.NewTMDBClient(cfg.Organizer.TMDBAPIKey, cfg.Organizer.Language, cfg.Organizer.Region)
	_ = tmdb.SetProxy(cfg.System.Proxy)
	results, err := tmdb.SearchOptions(ctx, "movie", query, 0)
	if len(results) == 0 {
		if tvResults, tvErr := tmdb.SearchOptions(ctx, "tv", query, 0); tvErr == nil && len(tvResults) > 0 {
			results = tvResults
			err = nil
		}
	}
	if err != nil || len(results) == 0 {
		replyWeChatWork(app, user, "搜索无结果", fmt.Sprintf("未找到「%s」的 TMDB 条目。\n发送 115 分享链接可直接转存。", query))
		return
	}
	if len(results) > 5 {
		results = results[:5]
	}
	lines := make([]string, 0, len(results))
	for _, item := range results {
		kind := "电影"
		if item.Type == "tv" {
			kind = "剧集"
		}
		lines = append(lines, fmt.Sprintf("[%s] %s (%d) | TMDB:%d", kind, item.Title, item.Year, item.ID))
	}
	replyWeChatWork(app, user, "搜索结果："+query, strings.Join(lines, "\n"))
}

type budgetSnapshotView struct {
	AccountName       string `json:"account_name"`
	Date              string `json:"date"`
	Used              int    `json:"used"`
	DailyBudget       int    `json:"daily_budget"`
	BackgroundLimit   int    `json:"background_limit"`
	CooldownUntil     string `json:"cooldown_until,omitempty"`
	RateLimitStrikes  int    `json:"rate_limit_strikes"`
	BackgroundBlocked bool   `json:"background_blocked"`
}

func fetchPluginBudgetSnapshots(ctx context.Context, filter string) ([]budgetSnapshotView, error) {
	client, err := pluginhost.Default().EnsureClient(ctx, "115")
	if err != nil {
		return nil, err
	}
	params := map[string]any{}
	if strings.TrimSpace(filter) != "" {
		params["account_name"] = strings.TrimSpace(filter)
	}
	resp, err := client.ExecutePluginAction(ctx, "budget_snapshots", params)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(resp.Data["accounts"])
	var snapshots []budgetSnapshotView
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &snapshots)
	}
	return snapshots, nil
}

func wechatWorkBudgets() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snapshots, err := fetchPluginBudgetSnapshots(ctx, "")
	if err != nil || len(snapshots) == 0 {
		return "暂无 115 账号调用记录。"
	}
	lines := make([]string, 0, len(snapshots))
	for _, s := range snapshots {
		status := "正常"
		if s.DailyBudget <= 0 {
			if s.BackgroundBlocked {
				status = "风控冷却中"
			}
			lines = append(lines, fmt.Sprintf("%s：已用 %d（不限额度）| %s", s.AccountName, s.Used, status))
			continue
		}
		if s.BackgroundBlocked {
			status = "后台已让路/冷却"
		}
		lines = append(lines, fmt.Sprintf("%s：%d/%d（后台上限 %d）| %s", s.AccountName, s.Used, s.DailyBudget, s.BackgroundLimit, status))
	}
	return strings.Join(lines, "\n")
}

func wechatWorkPendingDeletions() string {
	if store == nil || store.DB == nil || store.PendingDeletions == nil {
		return "延迟回收服务未初始化。"
	}
	items, err := store.ListPendingDeletions(database.PendingDeletionStatusPending, 10)
	if err != nil {
		return err.Error()
	}
	if len(items) == 0 {
		return "延迟回收站当前为空。"
	}
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, fmt.Sprintf("#%d %s（清理时间 %s）", it.ID, truncateWeChatWorkText(it.RemotePath, 40), it.PurgeAfter.Format("01-02 15:04")))
	}
	return strings.Join(lines, "\n")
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
	return "发送115分享链接：直接转存\n发送「订阅 片名」或「订阅 tv 12345」：一键追更订阅\n发送「追更 订阅ID」：立即搜源投递\n发送片名或「搜 片名」：搜索 TMDB\n命令：订阅、体检、状态、预算、回收、任务、错误、帮助"
}

func trimWeChatCommandPrefix(content string, prefixes ...string) (string, bool) {
	trimmed := strings.TrimSpace(content)
	lower := strings.ToLower(trimmed)
	for _, p := range prefixes {
		if strings.HasPrefix(lower, strings.ToLower(p)) {
			arg := strings.TrimSpace(trimmed[len(p):])
			if arg != "" {
				return arg, true
			}
		}
	}
	return "", false
}

func wechatWorkSubscriptionsList() string {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		return "订阅服务未就绪：" + err.Error()
	}
	items, err := svc.ListSubscriptions("all")
	if err != nil {
		return "查询订阅失败：" + err.Error()
	}
	if len(items) == 0 {
		return "当前暂无资源订阅。\n发送「订阅 片名」即可一键创建追更订阅。"
	}
	if len(items) > 10 {
		items = items[:10]
	}
	lines := make([]string, 0, len(items)+1)
	for _, it := range items {
		state := "追更"
		switch it.Status {
		case database.SubscriptionStatusCompleted:
			state = "收齐"
		case database.SubscriptionStatusPaused:
			state = "暂停"
		}
		line := fmt.Sprintf("#%d [%s] %s (%d/%d)", it.ID, state, truncateWeChatWorkText(it.Title, 18), it.FulfilledUnits, it.TotalUnits)
		if it.WaitingUnits > 0 && it.NextExpectedImportAt != nil {
			line += fmt.Sprintf(" 预计%s入库", it.NextExpectedImportAt.Local().Format("01-02 15:04"))
		} else if it.UpgradingUnits > 0 {
			line += " 洗版中"
		} else if len(it.PendingHints) > 0 {
			line += fmt.Sprintf(" 建议扩至%d集", it.PendingHints[0].Suggested)
		}
		lines = append(lines, line)
	}
	lines = append(lines, "回复「追更 ID」立即搜源，或「订阅 片名」新增追更。")
	return strings.Join(lines, "\n")
}

func wechatWorkSubscriptionHealth() string {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		return "订阅服务未就绪：" + err.Error()
	}
	rep := svc.PipelineHealth()
	lines := make([]string, 0, len(rep.Checks)+1)
	lines = append(lines, fmt.Sprintf("总体状态：%s", strings.ToUpper(rep.Status)))
	for _, chk := range rep.Checks {
		icon := "✅"
		if chk.Status == "warn" {
			icon = "⚠️"
		} else if chk.Status == "error" {
			icon = "❌"
		}
		lines = append(lines, fmt.Sprintf("%s %s：%s", icon, chk.Label, truncateWeChatWorkText(chk.Detail, 45)))
	}
	return strings.Join(lines, "\n")
}

func handleWeChatWorkQuickSubscribe(app gcfg.WeChatWorkAppNotificationConfig, user, arg string) {
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		replyWeChatWork(app, user, "订阅失败", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	kind := ""
	tmdbID := 0
	fields := strings.Fields(arg)
	if len(fields) == 2 {
		k := strings.ToLower(fields[0])
		if k == "movie" || k == "电影" {
			kind = "movie"
		} else if k == "tv" || k == "剧集" || k == "剧" {
			kind = "tv"
		}
		if kind != "" {
			if id, pErr := strconv.Atoi(fields[1]); pErr == nil && id > 0 {
				tmdbID = id
			}
		}
	}

	if tmdbID == 0 {
		results, dErr := svc.Discover(ctx, arg, "multi", 0)
		if dErr != nil || len(results) == 0 {
			replyWeChatWork(app, user, "订阅失败", fmt.Sprintf("未找到「%s」的 TMDB 条目，请尝试精确片名或发送「订阅 tv TMDB_ID」。", arg))
			return
		}
		kind = results[0].Kind
		tmdbID = results[0].TMDBID
	}

	follow := kind == "tv"
	detail, reused, cErr := svc.CreateSubscription(ctx, subscription.CreateSubscriptionRequest{
		Kind:           kind,
		TMDBID:         tmdbID,
		SelectionMode:  database.SelectionModeSmart,
		FollowFuture:   &follow,
		UpgradeEnabled: true,
		Origin:         "wechatwork",
	})
	if cErr != nil {
		replyWeChatWork(app, user, "订阅失败", cErr.Error())
		return
	}
	title := "已创建订阅"
	if reused {
		title = "已复用订阅"
	}
	replyWeChatWork(app, user, title, fmt.Sprintf(
		"#%d《%s》(%d)\n进度：%d/%d 已入库（缺口 %d）\n目标云盘：%s\n回复「追更 %d」可立即触发搜源。",
		detail.ID, detail.Title, detail.Year, detail.FulfilledUnits, detail.TotalUnits, detail.MissingUnits,
		firstNonEmptyString(detail.TargetStorageID, "默认云盘"), detail.ID,
	))
}

func handleWeChatWorkSearchSubscription(app gcfg.WeChatWorkAppNotificationConfig, user, arg string) {
	id64, err := strconv.ParseUint(strings.TrimSpace(arg), 10, 64)
	if err != nil || id64 == 0 {
		replyWeChatWork(app, user, "参数错误", "请发送「追更 订阅ID」，例如：追更 1")
		return
	}
	svc, err := newSubscriptionServiceForRequest()
	if err != nil {
		replyWeChatWork(app, user, "搜源失败", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rep, sErr := svc.SearchAndDispatchSubscription(ctx, uint(id64), true)
	if sErr != nil {
		replyWeChatWork(app, user, "搜源失败", sErr.Error())
		return
	}
	replyWeChatWork(app, user, "搜源完成："+rep.Title, fmt.Sprintf(
		"查询源：%d · 抓取：%d · 命中：%d · 本轮投递：%d 单元",
		rep.QueriedSources, rep.FetchedItems, rep.MatchedItems, rep.DispatchedUnits,
	))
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
		hexlog.New("warn", "wechatwork", "wecom.reply_failed").
			Narrative("回复企业微信用户「%s」消息失败（标题：%s）", user, title).
			Group("企业微信", hexlog.F("应用", firstNonEmpty(app.Name, "未命名")), hexlog.Mono("企微用户", user), hexlog.F("标题", title)).
			Error(err).
			Emit(store)
	}
}

func wechatWorkAdminAllowed(adminUsers, user string) bool {
	users := wechatWorkToUsers(adminUsers)
	if len(users) == 0 {
		return false
	}
	for _, allowed := range users {
		if allowed == "*" || strings.EqualFold(allowed, "@all") || strings.EqualFold(allowed, user) {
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
	const maxWeChatWorkSeenEntries = 10000
	if len(wechatWorkInteractionState.Seen) >= maxWeChatWorkSeenEntries {
		for k := range wechatWorkInteractionState.Seen {
			delete(wechatWorkInteractionState.Seen, k)
			if len(wechatWorkInteractionState.Seen) < maxWeChatWorkSeenEntries/2 {
				break
			}
		}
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
