package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
)

type hexToolProperty struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

type hexToolSpec struct {
	Name        string                     `json:"name"`
	Method      string                     `json:"method"`
	Path        string                     `json:"path"`
	Summary     string                     `json:"summary"`
	Description string                     `json:"description"`
	ReadOnly    bool                       `json:"read_only"`
	Destructive bool                       `json:"destructive"`
	Properties  map[string]hexToolProperty `json:"properties"`
	Required    []string                   `json:"required,omitempty"`
}

func hexToolCatalog() []hexToolSpec {
	return []hexToolSpec{
		{
			Name:        "system_overview",
			Method:      http.MethodGet,
			Path:        "/api/dashboard/overview",
			Summary:     "获取 Hexgate 系统概览与运行状态",
			Description: "返回 115 配置就绪状态、Emby 连通配置以及定时任务数量概览。",
			ReadOnly:    true,
			Properties:  map[string]hexToolProperty{},
		},
		{
			Name:        "accounts_budget_status",
			Method:      http.MethodGet,
			Path:        "/api/accounts",
			Summary:     "查询 115 账号每日请求预算与 405 冷却状态",
			Description: "返回各 115 账号今日 API 请求数、后台 70% 水位上限及风控冷却状态（绝不返回 Cookie 明文）。",
			ReadOnly:    true,
			Properties: map[string]hexToolProperty{
				"account_name": {Type: "string", Description: "可选：按账号名称过滤"},
			},
		},
		{
			Name:        "tasks_list",
			Method:      http.MethodGet,
			Path:        "/api/tasks/scheduled",
			Summary:     "列出已注册的 STRM 与识别整理定时任务",
			Description: "返回 STRM 任务与整理任务的索引、名称、启用状态及下次调度时间。",
			ReadOnly:    true,
			Properties:  map[string]hexToolProperty{},
		},
		{
			Name:        "organizer_records_list",
			Method:      http.MethodGet,
			Path:        "/api/organizer/records",
			Summary:     "查询识别整理记录（含置信度与复核告警）",
			Description: "分页查询识别整理历史记录，支持按 status 过滤（planned/success/failed/skipped）。",
			ReadOnly:    true,
			Properties: map[string]hexToolProperty{
				"status": {Type: "string", Description: "可选：状态过滤"},
				"limit":  {Type: "integer", Description: "可选：每页条数，默认 20"},
			},
		},
		{
			Name:        "organizer_tmdb_search",
			Method:      http.MethodGet,
			Path:        "/api/organizer/tmdb/search",
			Summary:     "搜索 TMDB 影视条目（含豆瓣辅源回退）",
			Description: "按关键词与年份搜索电影或剧集候选，中文冷门条目自动尝试豆瓣辅源消歧。",
			ReadOnly:    true,
			Required:    []string{"query"},
			Properties: map[string]hexToolProperty{
				"query": {Type: "string", Description: "影视名称"},
				"type":  {Type: "string", Description: "movie 或 tv，默认 movie"},
				"year":  {Type: "integer", Description: "可选：发行年份"},
			},
		},
		{
			Name:        "deletions_pending_list",
			Method:      http.MethodGet,
			Path:        "/api/deletions/pending",
			Summary:     "列出延迟回收站待清理的云端文件",
			Description: "查看进入延迟回收保护期的 Emby 联动删除记录及自动清理倒计时。",
			ReadOnly:    true,
			Properties: map[string]hexToolProperty{
				"status": {Type: "string", Description: "pending / restored / purged / failed / all"},
			},
		},
		{
			Name:        "deletions_pending_restore",
			Method:      http.MethodPost,
			Path:        "/api/deletions/pending/{id}/restore",
			Summary:     "从延迟回收池恢复指定记录（取消待清理）",
			Description: "将待清理记录标记为 restored，阻止到期后删除远端 115 文件。",
			ReadOnly:    false,
			Required:    []string{"id"},
			Properties: map[string]hexToolProperty{
				"id": {Type: "integer", Description: "待删除记录 ID"},
			},
		},
		{
			Name:        "share_transfer_execute",
			Method:      http.MethodPost,
			Path:        "/api/organizer/share-transfer",
			Summary:     "执行 115 分享链接转存并触发整理",
			Description: "接收 115 分享链接及可选的 TMDB 锁定身份，转存到指定整理任务来源目录。",
			ReadOnly:    false,
			Destructive: true,
			Required:    []string{"link"},
			Properties: map[string]hexToolProperty{
				"link":       {Type: "string", Description: "115 分享链接（可含提取码）"},
				"tmdb_id":    {Type: "integer", Description: "可选：锁定 TMDB ID"},
				"media_type": {Type: "string", Description: "可选：movie 或 tv"},
				"confirm":    {Type: "boolean", Description: "危险/写操作显式确认标记，必须为 true"},
			},
		},
		{
			Name:        "strm_task_run",
			Method:      http.MethodPost,
			Path:        "/api/tasks/strm/{index}/run",
			Summary:     "触发指定索引的 STRM 生成任务",
			Description: "异步触发 STRM 任务（遵循每日后台预算与 405 冷却保护）。",
			ReadOnly:    false,
			Required:    []string{"index"},
			Properties: map[string]hexToolProperty{
				"index": {Type: "integer", Description: "STRM 任务索引（从 0 开始）"},
			},
		},
		{
			Name:        "subscriptions_health",
			Method:      http.MethodGet,
			Path:        "/api/subscriptions/health",
			Summary:     "查询资源订阅全链路健康状态",
			Description: "一次性检查 TMDB、目标云盘、Emby 影子库、外部资源源及 PT 下载器同盘硬链/落点刹车状态。",
			ReadOnly:    true,
			Properties:  map[string]hexToolProperty{},
		},
		{
			Name:        "subscriptions_list",
			Method:      http.MethodGet,
			Path:        "/api/subscriptions",
			Summary:     "列出资源订阅与追更进度（含智能等待预测）",
			Description: "返回订阅列表、已入库/缺口/等待/洗版计数、下次预计入库时刻与国产剧超集提示。",
			ReadOnly:    true,
			Properties: map[string]hexToolProperty{
				"status": {Type: "string", Description: "可选：all / active / paused / completed"},
			},
		},
		{
			Name:        "subscriptions_detail",
			Method:      http.MethodGet,
			Path:        "/api/subscriptions/{id}",
			Summary:     "查询单条资源订阅详情与单集缺口矩阵",
			Description: "返回指定订阅的单集状态、智能等待/历史发布预测倒计时、跟组锁定与洗版回收状态。",
			ReadOnly:    true,
			Required:    []string{"id"},
			Properties: map[string]hexToolProperty{
				"id": {Type: "integer", Description: "订阅 ID"},
			},
		},
		{
			Name:        "subscriptions_discover",
			Method:      http.MethodGet,
			Path:        "/api/discover/search",
			Summary:     "发现搜索电影/剧集并标注本地订阅与 Emby 已有集数",
			Description: "基于 TMDB 与豆瓣辅源搜索影视条目，附带本地订阅状态与 Emby 影子库对齐集数。",
			ReadOnly:    true,
			Required:    []string{"query"},
			Properties: map[string]hexToolProperty{
				"query": {Type: "string", Description: "影视名称、TMDB ID 或豆瓣链接"},
				"kind":  {Type: "string", Description: "可选：multi / movie / tv，默认 multi"},
				"year":  {Type: "integer", Description: "可选：发行年份"},
			},
		},
		{
			Name:        "subscriptions_create",
			Method:      http.MethodPost,
			Path:        "/api/subscriptions",
			Summary:     "按 TMDB 锚点创建 Cloud-First 资源订阅",
			Description: "幂等创建（或复用）指定电影/剧集的自动追更订阅，自动与 Emby 影子库对账并按五级 Cloud-First 路由获取。",
			ReadOnly:    false,
			Required:    []string{"kind", "tmdb_id"},
			Properties: map[string]hexToolProperty{
				"kind":              {Type: "string", Description: "movie 或 tv"},
				"tmdb_id":           {Type: "integer", Description: "TMDB 条目 ID"},
				"selection_mode":    {Type: "string", Description: "可选：smart（默认）或 rule"},
				"target_storage_id": {Type: "string", Description: "可选：目标云盘存储实例 ID"},
				"upgrade_enabled":   {Type: "boolean", Description: "可选：是否允许无痛洗版（旧文件入延迟回收站），默认 true"},
				"follow_future":     {Type: "boolean", Description: "可选：剧集是否追更未来播出集，默认 true"},
			},
		},
		{
			Name:        "subscriptions_search_now",
			Method:      http.MethodPost,
			Path:        "/api/subscriptions/{id}/search-now",
			Summary:     "立即触发指定订阅的搜源与投递",
			Description: "对指定订阅立刻执行固定分享追更、外部源搜索、智能等待/跟组匹配与投递/洗版评估。",
			ReadOnly:    false,
			Required:    []string{"id"},
			Properties: map[string]hexToolProperty{
				"id": {Type: "integer", Description: "订阅 ID"},
			},
		},
		{
			Name:        "downloaders_landing_health",
			Method:      http.MethodGet,
			Path:        "/api/downloaders/landing-health",
			Summary:     "检查 PT 下载器路径映射与同盘硬链落点健康",
			Description: "验证 downloader_path_mappings 宿主机可读性、与 staging_dir 同盘 st_dev 硬链状态及落点刹车状态。",
			ReadOnly:    true,
			Properties:  map[string]hexToolProperty{},
		},
	}
}

func serveOpenAPISpec(c *gin.Context) {
	paths := make(map[string]any)
	for _, spec := range hexToolCatalog() {
		methodKey := strings.ToLower(spec.Method)
		op := map[string]any{
			"operationId": spec.Name,
			"summary":     spec.Summary,
			"description": spec.Description,
			"responses": map[string]any{
				"200": map[string]any{"description": "成功"},
			},
		}
		if spec.Destructive {
			op["x-cli-dangerous"] = "confirm"
		}
		if spec.Method == http.MethodGet {
			var params []map[string]any
			for k, prop := range spec.Properties {
				req := false
				for _, r := range spec.Required {
					if r == k {
						req = true
					}
				}
				params = append(params, map[string]any{
					"name":        k,
					"in":          "query",
					"required":    req,
					"description": prop.Description,
					"schema":      map[string]any{"type": prop.Type},
				})
			}
			if len(params) > 0 {
				op["parameters"] = params
			}
		} else if len(spec.Properties) > 0 {
			op["requestBody"] = map[string]any{
				"required": len(spec.Required) > 0,
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": map[string]any{
							"type":       "object",
							"properties": spec.Properties,
							"required":   spec.Required,
						},
					},
				},
			}
		}
		pathItem, ok := paths[spec.Path].(map[string]any)
		if !ok {
			pathItem = make(map[string]any)
			paths[spec.Path] = pathItem
		}
		pathItem[methodKey] = op
	}
	c.JSON(http.StatusOK, gin.H{
		"openapi": "3.0.3",
		"info": gin.H{
			"title":   "Hexgate Management & Agent API",
			"version": "1.0.0",
		},
		"paths": paths,
	})
}

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func handleMCPEndpoint(c *gin.Context) {
	var req mcpRPCRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"jsonrpc": "2.0",
			"id":      nil,
			"error":   gin.H{"code": -32700, "message": "invalid JSON-RPC payload"},
		})
		return
	}
	switch req.Method {
	case "initialize":
		c.JSON(http.StatusOK, gin.H{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": gin.H{
				"protocolVersion": "2024-11-05",
				"capabilities": gin.H{
					"tools": gin.H{"listChanged": false},
				},
				"serverInfo": gin.H{
					"name":    "hexgate-mcp",
					"version": "1.0.0",
				},
			},
		})
	case "ping":
		c.JSON(http.StatusOK, gin.H{"jsonrpc": "2.0", "id": req.ID, "result": gin.H{}})
	case "tools/list":
		catalog := hexToolCatalog()
		tools := make([]gin.H, 0, len(catalog))
		for _, spec := range catalog {
			tools = append(tools, gin.H{
				"name":        spec.Name,
				"description": spec.Summary + " — " + spec.Description,
				"inputSchema": gin.H{
					"type":       "object",
					"properties": spec.Properties,
					"required":   spec.Required,
				},
				"annotations": gin.H{
					"readOnlyHint":    spec.ReadOnly,
					"destructiveHint": spec.Destructive,
				},
			})
		}
		c.JSON(http.StatusOK, gin.H{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  gin.H{"tools": tools},
		})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			c.JSON(http.StatusOK, gin.H{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   gin.H{"code": -32602, "message": "invalid tools/call params"},
			})
			return
		}
		result, err := dispatchMCPToolCall(c.Request.Context(), params.Name, params.Arguments)
		if err != nil {
			c.JSON(http.StatusOK, gin.H{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": gin.H{
					"isError": true,
					"content": []gin.H{{"type": "text", "text": err.Error()}},
				},
			})
			return
		}
		encoded, _ := json.MarshalIndent(result, "", "  ")
		c.JSON(http.StatusOK, gin.H{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": gin.H{
				"isError": false,
				"content": []gin.H{{"type": "text", "text": string(encoded)}},
			},
		})
	default:
		c.JSON(http.StatusOK, gin.H{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   gin.H{"code": -32601, "message": "method not found: " + req.Method},
		})
	}
}

func dispatchMCPToolCall(ctx context.Context, name string, args map[string]any) (any, error) {
	if args == nil {
		args = map[string]any{}
	}
	switch name {
	case "system_overview":
		cfg, err := gcfg.Load(configPath)
		if err != nil {
			return nil, err
		}
		return gin.H{
			"configured":      cfg.IsConfigured(),
			"emby_configured": strings.TrimSpace(cfg.Emby.URL) != "",
			"strm_tasks":      len(cfg.Strm.Tasks),
			"organizer_tasks": len(cfg.Organizer.Tasks),
			"delayed_delete":  cfg.Emby.DelayedDeleteEnabled,
			"scheduled_tasks": listScheduledTasks(),
		}, nil

	case "accounts_budget_status":
		filter, _ := args["account_name"].(string)
		filter = strings.TrimSpace(filter)
		snapshots, err := fetchPluginBudgetSnapshots(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("查询账号额度状态失败: %w", err)
		}
		if snapshots == nil {
			snapshots = []budgetSnapshotView{}
		}
		return gin.H{"accounts": snapshots}, nil

	case "tasks_list":
		cfg, err := gcfg.Load(configPath)
		if err != nil {
			return nil, err
		}
		return gin.H{
			"strm_tasks":      len(cfg.Strm.Tasks),
			"organizer_tasks": len(cfg.Organizer.Tasks),
			"scheduled":       listScheduledTasks(),
		}, nil

	case "organizer_records_list":
		if store == nil {
			return nil, fmt.Errorf("数据库未初始化")
		}
		status, _ := args["status"].(string)
		limit := intFromAny(args["limit"], 20)
		records, total, err := store.ListOrganizerRecords(database.OrganizerRecordQuery{
			Status: strings.TrimSpace(status),
			Page:   1,
			Limit:  limit,
		})
		if err != nil {
			return nil, err
		}
		return gin.H{"total": total, "records": records}, nil

	case "organizer_tmdb_search":
		query, _ := args["query"].(string)
		query = strings.TrimSpace(query)
		if query == "" {
			return nil, fmt.Errorf("query 不能为空")
		}
		mediaType, _ := args["type"].(string)
		if mediaType != "tv" {
			mediaType = "movie"
		}
		year := intFromAny(args["year"], 0)
		cfg, err := gcfg.Load(configPath)
		if err != nil {
			return nil, err
		}
		tmdb, _ := getSharedTMDBClient(cfg)
		results, err := tmdb.SearchOptions(ctx, mediaType, query, year)
		if err == nil && len(results) > 0 {
			return gin.H{"results": results}, nil
		}
		doubanSubj, dErr := getSharedDoubanClient().SearchSubject(ctx, query, mediaType)
		if dErr == nil && doubanSubj != nil {
			return gin.H{"results": results, "douban_hint": doubanSubj}, nil
		}
		if err != nil {
			return nil, err
		}
		return gin.H{"results": results}, nil

	case "deletions_pending_list":
		if store == nil {
			return nil, fmt.Errorf("数据库未初始化")
		}
		status, _ := args["status"].(string)
		if status == "" {
			status = database.PendingDeletionStatusPending
		} else if status == "all" {
			status = ""
		}
		items, err := store.ListPendingDeletions(status, 200)
		if err != nil {
			return nil, err
		}
		return gin.H{"items": items, "count": len(items)}, nil

	case "deletions_pending_restore":
		if store == nil {
			return nil, fmt.Errorf("数据库未初始化")
		}
		id := intFromAny(args["id"], 0)
		if id <= 0 {
			return nil, fmt.Errorf("id 必须大于 0")
		}
		item, err := store.GetPendingDeletion(uint(id))
		if err != nil {
			return nil, err
		}
		if err := store.UpdatePendingDeletion(item.ID, map[string]any{
			"status":        database.PendingDeletionStatusRestored,
			"error_message": "",
		}); err != nil {
			return nil, err
		}
		return gin.H{"restored_id": item.ID, "remote_path": item.RemotePath}, nil

	case "share_transfer_execute":
		confirm, _ := args["confirm"].(bool)
		if !confirm {
			return nil, fmt.Errorf("此操作会向 115 转存并触发整理，请传入 confirm=true 显式确认")
		}
		link, _ := args["link"].(string)
		link = strings.TrimSpace(link)
		if link == "" {
			return nil, fmt.Errorf("link 不能为空")
		}
		mediaType, _ := args["media_type"].(string)
		tmdbID := intFromAny(args["tmdb_id"], 0)
		return runShareTransfer(ctx, shareTransferRequest{
			Link:      link,
			MediaType: mediaType,
			TMDBID:    tmdbID,
			Origin:    "mcp",
		}, false)

	case "strm_task_run":
		idx := intFromAny(args["index"], -1)
		if idx < 0 {
			return nil, fmt.Errorf("index 无效")
		}
		if err := runStrmTaskBlocking(ctx, idx); err != nil {
			return nil, err
		}
		return gin.H{"message": fmt.Sprintf("STRM 任务 #%d 已触发", idx)}, nil

	case "subscriptions_health":
		svc, err := newSubscriptionServiceForRequest()
		if err != nil {
			return nil, err
		}
		return svc.PipelineHealth(), nil

	case "subscriptions_list":
		svc, err := newSubscriptionServiceForRequest()
		if err != nil {
			return nil, err
		}
		status, _ := args["status"].(string)
		items, err := svc.ListSubscriptions(strings.TrimSpace(status))
		if err != nil {
			return nil, err
		}
		return gin.H{"subscriptions": items, "count": len(items)}, nil

	case "subscriptions_detail":
		id := intFromAny(args["id"], 0)
		if id <= 0 {
			return nil, fmt.Errorf("id 必须大于 0")
		}
		svc, err := newSubscriptionServiceForRequest()
		if err != nil {
			return nil, err
		}
		return svc.GetSubscriptionDetail(uint(id))

	case "subscriptions_discover":
		query, _ := args["query"].(string)
		query = strings.TrimSpace(query)
		if query == "" {
			return nil, fmt.Errorf("query 不能为空")
		}
		kind, _ := args["kind"].(string)
		year := intFromAny(args["year"], 0)
		svc, err := newSubscriptionServiceForRequest()
		if err != nil {
			return nil, err
		}
		results, err := svc.Discover(ctx, query, strings.TrimSpace(kind), year)
		if err != nil {
			return nil, err
		}
		return gin.H{"results": results}, nil

	case "subscriptions_create":
		kind, _ := args["kind"].(string)
		tmdbID := intFromAny(args["tmdb_id"], 0)
		if (kind != "movie" && kind != "tv") || tmdbID <= 0 {
			return nil, fmt.Errorf("必须提供有效的 kind(movie|tv) 与 tmdb_id")
		}
		mode, _ := args["selection_mode"].(string)
		targetStorage, _ := args["target_storage_id"].(string)
		upgrade := true
		if v, ok := args["upgrade_enabled"].(bool); ok {
			upgrade = v
		}
		var followPtr *bool
		if v, ok := args["follow_future"].(bool); ok {
			followPtr = &v
		}
		svc, err := newSubscriptionServiceForRequest()
		if err != nil {
			return nil, err
		}
		detail, reused, err := svc.CreateSubscription(ctx, subscription.CreateSubscriptionRequest{
			Kind:            kind,
			TMDBID:          tmdbID,
			SelectionMode:   strings.TrimSpace(mode),
			TargetStorageID: strings.TrimSpace(targetStorage),
			UpgradeEnabled:  upgrade,
			FollowFuture:    followPtr,
			Origin:          "mcp",
		})
		if err != nil {
			return nil, err
		}
		return gin.H{"subscription": detail, "reused": reused}, nil

	case "subscriptions_search_now":
		id := intFromAny(args["id"], 0)
		if id <= 0 {
			return nil, fmt.Errorf("id 必须大于 0")
		}
		svc, err := newSubscriptionServiceForRequest()
		if err != nil {
			return nil, err
		}
		subID := uint(id)
		if !tryMarkSubscriptionSearching(subID) {
			return nil, fmt.Errorf("该订阅正在后台搜源中，请稍候")
		}
		defer unmarkSubscriptionSearching(subID)
		return svc.SearchAndDispatchSubscription(subscriptionDetachedContext(ctx), subID, true)

	case "downloaders_landing_health":
		svc, err := newSubscriptionServiceForRequest()
		if err != nil {
			return nil, err
		}
		checks := svc.CheckDownloaderLandingHealth()
		if checks == nil {
			checks = []subscription.LandingCheckResult{}
		}
		return gin.H{"checks": checks}, nil

	default:
		return nil, fmt.Errorf("未知工具: %s", name)
	}
}

func intFromAny(v any, fallback int) int {
	switch val := v.(type) {
	case float64:
		return int(val)
	case int:
		return val
	case int64:
		return int(val)
	default:
		return fallback
	}
}
