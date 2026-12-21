package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	pluginID      = "dian115"
	pluginVersion = "0.4.0"
)

type Dian115Plugin struct {
	mu       sync.RWMutex
	stateDir string
}

func (p *Dian115Plugin) SetStateDir(dir string) {
	p.mu.Lock()
	p.stateDir = strings.TrimSpace(dir)
	p.mu.Unlock()
}

func (p *Dian115Plugin) getStateDir() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.stateDir
}

func (p *Dian115Plugin) Manifest() vfsplugin.Manifest {
	minInterval := 1.0
	maxInterval := 30.0
	stepHalf := 0.5
	minZero := 0.0
	minTurnstileTimeout := 15.0
	maxTurnstileTimeout := 120.0
	hour8 := 8
	return vfsplugin.Manifest{
		ID:          pluginID,
		Category:    vfsplugin.CategorySource,
		DisplayName: "颠影（MADREEL）115 影视库",
		Version:     pluginVersion,
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapSourceSearch,
			vfsplugin.CapSourcePayload,
			vfsplugin.CapSourceDiagnose,
			vfsplugin.CapSourceCloudShare,
			vfsplugin.CapSourceTMDBIndexed,
		},
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:         0.8,
			MinIntervalSec: 1.0,
			JitterRatio:    0.2,
			MaxConcurrent:  2,
		},
		ScheduledActions: []vfsplugin.ScheduledActionSpec{
			{
				ID:               "auto_signin",
				ActionID:         "checkin",
				Title:            "自动签到",
				DefaultCron:      "0 5 8 * * *",
				EnableExtraKey:   "auto_signin",
				ModeExtraKey:     "signin_mode",
				CatchupAfterHour: &hour8,
			},
		},
		UIEntry: &vfsplugin.PluginUIEntry{
			Enabled:     true,
			Title:       "颠影资源与权益",
			Description: "多账号积分/解锁额度看板、大包专区搜索与解锁投递、公开片单浏览与一键订阅",
			EntryPath:   "index.html",
			Width:       "1060px",
			Height:      720,
			Permissions: []string{"action", "dispatch_source", "read_subscriptions", "read_search_meta", "create_subscription"},
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{
					Key:         "base_url",
					Label:       "站点地址",
					Type:        "url",
					Default:     defaultBaseURL,
					Placeholder: defaultBaseURL,
					Help:        "默认 https://m.dian115.com，国内网络需通过海外节点代理访问",
				},
				{
					Key:         "username",
					Label:       "登录邮箱",
					Type:        "text",
					Placeholder: "颠影账号注册邮箱",
					Help:        "使用邮箱与密码自动登录并缓存 30 天登录态，过期自动重登",
				},
				{
					Key:         "password",
					Label:       "登录密码",
					Type:        "password",
					Placeholder: "颠影账号登录密码",
					Help:        "与登录邮箱配合使用；站点开启 Turnstile 时优先用高级设置里的求解服务自动获取 token，未配置求解服务则需粘贴 Cookie 兜底",
				},
				{
					Key:         "token",
					Label:       "portal_token Cookie（可选，Turnstile 兜底）",
					Type:        "password",
					Advanced:    true,
					Placeholder: "留空即使用邮箱密码登录；仅在开启 Turnstile 时粘贴",
					Help:        "在浏览器登录颠影后复制 portal_token 值或完整 Cookie；若填写则优先使用该 Cookie，不触发 Turnstile 求解",
				},
				{
					Key:         "accounts",
					Label:       "多账号列表（每行一个，解锁自动负载均衡）",
					Type:        "textarea",
					Placeholder: "user1@example.com|password1\nuser2@example.com|password2\n# 带 Cookie 兜底：user3@example.com|password3|portal_token=eyJ...",
					Help:        "每行一个账号，用 | 分隔：邮箱|密码 或 邮箱|密码|portal_token Cookie（密码留空可写 邮箱||Cookie）。# 开头为注释行。上方主账号会自动合并；搜索优先使用主账号，解锁时按各账号当日解锁次数、风控状态与积分保底自动负载均衡",
				},
				{
					Key:         "turnstile_solver_url",
					Label:       "Turnstile 求解服务地址（可选）",
					Type:        "url",
					Advanced:    true,
					Placeholder: "如 http://127.0.0.1:8191",
					Help:        "站点开启 Turnstile 时用于自动生成登录/解锁 token。支持同步网关 POST /solve 或 YesCaptcha/CapSolver 风格 POST /createTask + /getTaskResult；FlareSolverr/Byparr 不支持 Turnstile。留空则需 Cookie 兜底",
				},
				{
					Key:         "turnstile_solver_key",
					Label:       "Turnstile 求解服务 Key（可选）",
					Type:        "password",
					Advanced:    true,
					Placeholder: "求解网关的 X-API-Key / clientKey",
					Help:        "求解网关需要鉴权时填写：同步 /solve 走 X-API-Key 请求头，任务 /createTask 走 clientKey；自建无鉴权求解网关可留空",
				},
				{
					Key:      "turnstile_timeout_sec",
					Label:    "Turnstile 求解超时（秒）",
					Type:     "number",
					Default:  defaultTurnstileTimeoutSec,
					Min:      &minTurnstileTimeout,
					Max:      &maxTurnstileTimeout,
					Advanced: true,
					Help:     "单次等待 Turnstile token 的最长时间（15–120 秒）；求解等待可能较久，签名时间戳会在 token 生成之后再生成",
				},
				{
					Key:         "proxy_url",
					Label:       "独立代理地址（可选，留空跟随系统代理）",
					Type:        "text",
					Advanced:    true,
					Placeholder: "如 http://127.0.0.1:7890；填 direct 强制直连",
					Help:        "留空自动继承系统代理，确保走海外节点以通过 Cloudflare",
				},
				{
					Key:     "auto_unlock_paid",
					Label:   "订阅自动消耗积分解锁",
					Type:    "boolean",
					Default: false,
					Help:    "默认关闭以保护积分：关闭时订阅仅自动使用免费/已解锁资源；手动搜源仍可按需点击解锁",
				},
				{
					Key:      "max_unlock_cost_per_item",
					Label:    "单资源自动解锁积分上限",
					Type:     "number",
					Default:  10,
					Min:      &minZero,
					Advanced: true,
					Help:     "超过该积分的资源不会由自动订阅解锁（0 表示不限）",
				},
				{
					Key:     "daily_point_budget",
					Label:   "每日自动解锁积分预算",
					Type:    "number",
					Default: 30,
					Min:     &minZero,
					Help:    "当日累计自动消耗达到上限后停止付费解锁（0 表示不限）",
				},
				{
					Key:      "min_points_reserve",
					Label:    "保底保留积分",
					Type:     "number",
					Default:  50,
					Min:      &minZero,
					Advanced: true,
					Help:     "自动解锁后剩余积分低于该阈值时拒绝解锁",
				},
				{
					Key:      "daily_unlock_reserve",
					Label:    "单号每日保留解锁次数",
					Type:     "number",
					Default:  0,
					Min:      &minZero,
					Advanced: true,
					Help:     "为网页/TG 手动使用预留的每日解锁次数；自动订阅在某账号当日剩余解锁次数不高于该值时跳过该账号（0 表示不预留）",
				},
				{
					Key:      "include_offline",
					Label:    "返回磁力 / ED2K 离线资源",
					Type:     "boolean",
					Default:  true,
					Advanced: true,
					Help:     "开启后同时返回颠影站内的 115 分享与离线（磁力/ED2K）资源",
				},
				{
					Key:     "auto_signin",
					Label:   "每日自动签到",
					Type:    "boolean",
					Default: false,
					Help:    "开启后由 Hexgate 每日 08:05 自动签到（重启漏签时自动补签），并记录系统日志与通知",
				},
				{
					Key:     "signin_mode",
					Label:   "签到模式",
					Type:    "select",
					Default: "normal",
					Options: []string{"normal", "lucky"},
					Help:    "normal 普通签到（稳定） / lucky 幸运签到（随机波动）",
				},
				{
					Key:      "min_interval_sec",
					Label:    "最小请求间隔（秒）",
					Type:     "number",
					Default:  defaultMinIntervalSec,
					Min:      &minInterval,
					Max:      &maxInterval,
					Step:     &stepHalf,
					Advanced: true,
					Help:     "单实例两次请求间的最小冷却间隔（建议 >= 2.0 秒以防封号）",
				},
				{
					Key:      "timeout_sec",
					Label:    "请求超时（秒）",
					Type:     "number",
					Default:  20,
					Advanced: true,
				},
			},
		},
		Actions: []vfsplugin.ActionSpec{
			{
				ID:          "checkin",
				Title:       "立即签到",
				Description: "调用颠影每日签到接口获取积分（多账号时依次签到全部账号，可用参数 account 指定单个账号）",
			},
			{
				ID:          "account_info",
				Title:       "查询账号与积分",
				Description: "查询所有颠影账号积分、每日解锁额度、VIP 状态与本地解锁缓存统计",
			},
			{
				ID:          "entitlements",
				Title:       "刷新每日解锁额度",
				Description: "同步所有颠影账号的今日普通解锁与大包解锁剩余额度（参数 force=true 强制绕过缓存）",
			},
			{
				ID:          "list_big_packages",
				Title:       "浏览大包专区",
				Description: "检索与筛选颠影大包专区资源（支持关键词、排序、解锁状态、积分/体积/发布时间筛选）",
			},
			{
				ID:          "big_package_detail",
				Title:       "查看大包详情",
				Description: "获取指定大包资源的详情与可解锁分享版本（参数 resource_id）",
			},
			{
				ID:          "list_collections",
				Title:       "浏览公开片单",
				Description: "检索与筛选颠影公开片单（支持关键词、排序、条目数与更新时间筛选）",
			},
			{
				ID:          "collection_detail",
				Title:       "查看片单详情",
				Description: "获取片单元数据、条目列表与去重后的可订阅 TMDB 影视清单（参数 collection_id）",
			},
			{
				ID:          "unlock_share",
				Title:       "手动解锁单个分享",
				Description: "使用多账号负载均衡手动解锁指定 share_id（支持大包配额校验与指定账号）",
			},
			{
				ID:          "relogin",
				Title:       "刷新账号登录态",
				Description: "使用已保存的邮箱与密码重新登录颠影并刷新本地缓存的 portal_token（多账号时依次刷新，可用参数 account 指定单个账号）",
			},
			{
				ID:          "test_turnstile",
				Title:       "测试 Turnstile 求解",
				Description: "按当前站点策略调用 Turnstile 求解服务生成一次登录 token（不登录、不消耗积分）",
			},
			{
				ID:          "clear_unlock_cache",
				Title:       "清理本地解锁缓存",
				Description: "清空本地已解锁链接缓存（已解锁资源再次取链仍为 0 积分）",
			},
		},
	}
}

func (p *Dian115Plugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	parsed, err := neturl.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "颠影站点地址无效: %s", baseURL)
	}

	token := strings.TrimSpace(cfg.Token)
	email := strings.TrimSpace(cfg.Username)
	password := strings.TrimSpace(cfg.Password)

	extraSpecs, parseErr := parseExtraAccountLines(extraString(cfg.Extra, "accounts"))
	if parseErr != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "颠影多账号列表格式错误: %v", parseErr)
	}
	specs := make([]dian115AccountSpec, 0, 1+len(extraSpecs))
	seenAccounts := make(map[string]bool, 1+len(extraSpecs))
	if token != "" || (email != "" && password != "") {
		primarySpec := dian115AccountSpec{Email: email, Password: password, Token: token, Primary: true}
		specs = append(specs, primarySpec)
		seenAccounts[accountDedupKey(primarySpec.Email, primarySpec.Token)] = true
	}
	for _, spec := range extraSpecs {
		dedup := accountDedupKey(spec.Email, spec.Token)
		if seenAccounts[dedup] {
			continue
		}
		seenAccounts[dedup] = true
		specs = append(specs, spec)
	}
	if len(specs) == 0 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "请填写登录邮箱与密码（或在高级设置中提供 portal_token Cookie / 多账号列表）")
	}
	if !specs[0].Primary {
		specs[0].Primary = true
	}

	timeout := 20 * time.Second
	if rawTimeout := extraInt(cfg.Extra, "timeout_sec"); rawTimeout > 0 {
		timeout = time.Duration(rawTimeout) * time.Second
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 32
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.ForceAttemptHTTP2 = true
	if cfg.InsecureTLS {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{}
		}
		tr.TLSClientConfig.InsecureSkipVerify = true
	}
	if proxyRaw := extraString(cfg.Extra, "proxy_url"); proxyRaw != "" {
		switch strings.ToLower(proxyRaw) {
		case "direct", "none", "off":
			tr.Proxy = nil
		default:
			pu, pErr := neturl.Parse(proxyRaw)
			if pErr != nil || pu.Scheme == "" || pu.Host == "" {
				return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "代理地址格式无效（%q），请填写完整地址如 http://127.0.0.1:7890 或填 direct 强制直连", proxyRaw)
			}
			tr.Proxy = http.ProxyURL(pu)
		}
	}

	minIntervalSec := extraFloatDefault(cfg.Extra, "min_interval_sec", defaultMinIntervalSec)
	if minIntervalSec < 1.0 {
		minIntervalSec = 1.0
	}
	maxUnlocksPerMin := extraIntDefault(cfg.Extra, "max_unlocks_per_min", defaultMaxUnlocksPerMin)

	instanceID := firstNonEmpty(cfg.ID, cfg.Name, "default")
	store := newStateStore(p.getStateDir(), instanceID)
	httpClient := &http.Client{Transport: tr, Timeout: timeout}
	solverURL := extraString(cfg.Extra, "turnstile_solver_url")
	if solverURL != "" {
		if su, sErr := neturl.Parse(solverURL); sErr != nil || su.Scheme == "" || su.Host == "" {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "Turnstile 求解服务地址无效（%q），请填写完整地址如 http://127.0.0.1:8191", solverURL)
		}
	}
	solverKey := extraString(cfg.Extra, "turnstile_solver_key")
	solverTimeoutSec := extraIntDefault(cfg.Extra, "turnstile_timeout_sec", defaultTurnstileTimeoutSec)
	minIntervalDur := time.Duration(minIntervalSec * float64(time.Second))
	accounts := make([]*dian115Account, 0, len(specs))
	for idx, spec := range specs {
		acctClient := newDian115Client(
			baseURL,
			spec.Token,
			spec.Email,
			spec.Password,
			httpClient,
			store,
			minIntervalDur,
			maxUnlocksPerMin,
		)
		acctClient.configureTurnstileSolver(solverURL, solverKey, solverTimeoutSec)
		isPrimary := spec.Primary || idx == 0
		accounts = append(accounts, &dian115Account{
			Key:       buildAccountKey(spec, isPrimary, idx),
			Label:     buildAccountLabel(spec, isPrimary, idx),
			Email:     strings.ToLower(strings.TrimSpace(spec.Email)),
			IsPrimary: isPrimary,
			Client:    acctClient,
		})
	}
	pool := newDian115AccountPool(accounts)
	cli := accounts[0].Client

	signinMode := strings.ToLower(strings.TrimSpace(extraString(cfg.Extra, "signin_mode")))
	if signinMode != "lucky" {
		signinMode = "normal"
	}

	inst := &dian115Instance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind(pluginID),
			Name:       strings.TrimSpace(cfg.Name),
		},
		client:               cli,
		pool:                 pool,
		store:                store,
		autoUnlockPaid:       extraBoolDefault(cfg.Extra, "auto_unlock_paid", false),
		maxUnlockCostPerItem: extraIntDefault(cfg.Extra, "max_unlock_cost_per_item", 10),
		dailyPointBudget:     extraIntDefault(cfg.Extra, "daily_point_budget", 30),
		minPointsReserve:     extraIntDefault(cfg.Extra, "min_points_reserve", 50),
		dailyUnlockReserve:   extraIntDefault(cfg.Extra, "daily_unlock_reserve", 0),
		includeOffline:       extraBoolDefault(cfg.Extra, "include_offline", true),
		signinMode:           signinMode,
		autoSignin:           extraBoolDefault(cfg.Extra, "auto_signin", false),
		knownShares:          make(map[int64]knownShareMeta),
	}
	return inst, nil
}

type dian115Instance struct {
	vfsplugin.BaseNonStorageInstance
	client               *dian115Client
	pool                 *dian115AccountPool
	store                *stateStore
	autoUnlockPaid       bool
	maxUnlockCostPerItem int
	dailyPointBudget     int
	minPointsReserve     int
	dailyUnlockReserve   int
	includeOffline       bool
	signinMode           string
	autoSignin           bool

	knownMu     sync.RWMutex
	knownShares map[int64]knownShareMeta
}

func (i *dian115Instance) Close() error {
	if i.client != nil && i.client.httpClient != nil {
		if tr, ok := i.client.httpClient.Transport.(*http.Transport); ok && tr != nil {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (i *dian115Instance) LoginCheck(ctx context.Context) error {
	accounts := i.accountList()
	if len(accounts) <= 1 {
		_, err := i.client.GetMe(ctx)
		return err
	}
	var firstErr error
	for _, acc := range accounts {
		if acc == nil || acc.Client == nil {
			continue
		}
		if _, err := acc.Client.GetMe(ctx); err == nil {
			return nil
		} else if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		return fmt.Errorf("未配置可用账号")
	}
	return firstErr
}

func (i *dian115Instance) accountList() []*dian115Account {
	if i.pool != nil && len(i.pool.all()) > 0 {
		return i.pool.all()
	}
	if i.client != nil {
		return []*dian115Account{{Key: "primary", Label: "主账号", IsPrimary: true, Client: i.client}}
	}
	return nil
}

func (i *dian115Instance) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	start := time.Now()
	var checks []vfsplugin.DiagnoseCheck
	accounts := i.accountList()

	var (
		pol  *portalPolicy
		pErr error
	)
	for _, acc := range i.readClients(i.client.now()) {
		if acc == nil || acc.Client == nil {
			continue
		}
		pol, pErr = acc.Client.GetPolicy(ctx)
		if pErr == nil {
			break
		}
	}
	if pol == nil && pErr == nil {
		pErr = fmt.Errorf("未配置可用账号")
	}
	if pErr != nil {
		checks = append(checks, vfsplugin.DiagnoseCheck{Name: "policy", OK: false, Message: pErr.Error()})
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   fmt.Sprintf("颠影连通失败: %v", pErr),
			Checks:    checks,
		}, nil
	}
	turnstileDesc := "关闭"
	if pol.TurnstileEnabled {
		if i.client.turnstileSolverConfigured() {
			turnstileDesc = "已开启（已配置自动求解服务）"
		} else {
			turnstileDesc = "已开启（未配置求解服务，仅 Cookie 兜底）"
		}
	}
	checks = append(checks, vfsplugin.DiagnoseCheck{
		Name:    "policy",
		OK:      true,
		Message: "站点可达，Turnstile " + turnstileDesc,
	})
	if pol.TurnstileEnabled {
		solverCheckOK := true
		solverCheckMsg := "已配置 Turnstile 求解服务，登录/解锁可自动获取 token"
		if !i.client.turnstileSolverConfigured() {
			solverCheckOK = false
			solverCheckMsg = "未配置 Turnstile 求解服务（turnstile_solver_url）；未保存持久 Cookie 时将无法自动登录"
		}
		checks = append(checks, vfsplugin.DiagnoseCheck{
			Name:    "turnstile_solver",
			OK:      solverCheckOK,
			Message: solverCheckMsg,
		})
	}

	now := i.client.now()
	totalPoints := 0
	totalUnlockRem := 0
	totalUnlockLimit := 0
	hasUnlimitedUnlock := false
	totalBigPkgRem := 0
	totalBigPkgLimit := 0
	hasUnlimitedBigPkg := false
	hasAnyEntitlements := false
	available := 0
	var (
		firstMe  *portalMeResponse
		firstAcc *dian115Account
		firstErr error
	)
	for idx, acc := range accounts {
		if acc == nil || acc.Client == nil {
			continue
		}
		me, mErr := acc.Client.GetMe(ctx)
		checkName := "account"
		if len(accounts) > 1 {
			checkName = fmt.Sprintf("account_%d", idx+1)
		}
		if mErr != nil {
			checks = append(checks, vfsplugin.DiagnoseCheck{Name: checkName, OK: false, Message: fmt.Sprintf("%s: %v", acc.Label, mErr)})
			if firstErr == nil {
				firstErr = mErr
			}
			continue
		}
		available++
		totalPoints += me.User.Points
		if firstMe == nil {
			firstMe = me
			firstAcc = acc
		}
		userLabel := firstNonEmpty(me.User.Nickname, me.User.Username, fmt.Sprintf("UID %d", me.User.ID))
		vipLabel := "普通用户"
		if me.User.VIP {
			vipLabel = "VIP"
		}
		quotaPart := ""
		if ent, eErr := acc.Client.GetEntitlements(ctx, false); eErr == nil && ent != nil {
			hasAnyEntitlements = true
			if ent.Benefits.UnlockDaily < 0 {
				hasUnlimitedUnlock = true
			} else {
				totalUnlockLimit += ent.Benefits.UnlockDaily
				if ent.Remaining.UnlockDaily > 0 {
					totalUnlockRem += ent.Remaining.UnlockDaily
				}
			}
			if ent.Benefits.BigPackageDaily < 0 {
				hasUnlimitedBigPkg = true
			} else {
				totalBigPkgLimit += ent.Benefits.BigPackageDaily
				if ent.Remaining.BigPackageDaily > 0 {
					totalBigPkgRem += ent.Remaining.BigPackageDaily
				}
			}
			quotaPart = fmt.Sprintf(" · 今日解锁余 %s/%s · 大包余 %s/%s",
				formatQuotaVal(ent.Remaining.UnlockDaily), formatQuotaVal(ent.Benefits.UnlockDaily),
				formatQuotaVal(ent.Remaining.BigPackageDaily), formatQuotaVal(ent.Benefits.BigPackageDaily))
		}
		checkMsg := fmt.Sprintf("%s（%s · %s）· 积分 %d%s · 连续签到 %d 天 · 已解锁 %d 条", userLabel, vipLabel, acc.Client.authModeLabel(), me.User.Points, quotaPart, me.User.ConsecutiveSignin, me.UnlockCount)
		if len(accounts) > 1 {
			checkMsg = fmt.Sprintf("%s: %s", acc.Label, checkMsg)
		}
		checks = append(checks, vfsplugin.DiagnoseCheck{Name: checkName, OK: true, Message: checkMsg})
	}
	latency := time.Since(start).Milliseconds()
	if available == 0 || firstMe == nil {
		errMsg := fmt.Errorf("未知错误")
		if firstErr != nil {
			errMsg = firstErr
		}
		return &vfsplugin.SourceDiagnoseResponse{
			OK:        false,
			LatencyMs: latency,
			Message:   fmt.Sprintf("颠影账号验证失败: %v", errMsg),
			Checks:    checks,
		}, nil
	}

	userLabel := firstNonEmpty(firstMe.User.Nickname, firstMe.User.Username, fmt.Sprintf("UID %d", firstMe.User.ID))
	todaySpent := i.store.TodaySpent(now)
	autoDesc := "自动积分解锁：关闭"
	if i.autoUnlockPaid {
		autoDesc = fmt.Sprintf("自动积分解锁：开启（单次上限 %d / 每日预算 %d / 保底 %d）", i.maxUnlockCostPerItem, i.dailyPointBudget, i.minPointsReserve)
	}
	accountDesc := ""
	if len(accounts) > 1 {
		accountDesc = fmt.Sprintf(" · 账号 %d/%d 可用", available, len(accounts))
	}
	quotaSummaryDesc := ""
	if hasAnyEntitlements {
		uSummary := fmt.Sprintf("%d/%d", totalUnlockRem, totalUnlockLimit)
		if hasUnlimitedUnlock {
			uSummary = "不限"
		}
		bpSummary := fmt.Sprintf("%d/%d", totalBigPkgRem, totalBigPkgLimit)
		if hasUnlimitedBigPkg {
			bpSummary = "不限"
		}
		reserveNote := ""
		if i.dailyUnlockReserve > 0 {
			reserveNote = fmt.Sprintf("，单号预留 %d 次", i.dailyUnlockReserve)
		}
		quotaSummaryDesc = fmt.Sprintf(" · 号池今日解锁余 %s · 大包余 %s%s", uSummary, bpSummary, reserveNote)
	}
	checks = append(checks, vfsplugin.DiagnoseCheck{
		Name:    "budget",
		OK:      true,
		Message: fmt.Sprintf("%s · 今日已消耗 %d 积分 · 本地缓存 %d 条%s%s", autoDesc, todaySpent, i.store.UnlockedCount(), accountDesc, quotaSummaryDesc),
	})

	signinModeLabel := "普通"
	if i.signinMode == "lucky" {
		signinModeLabel = "幸运"
	}
	signinDesc := fmt.Sprintf("每日自动签到：关闭（模式：%s）", signinModeLabel)
	if i.autoSignin {
		signinDesc = fmt.Sprintf("每日自动签到：开启（08:05 · %s模式）", signinModeLabel)
	}
	if lastDate, lastRes := i.store.GetCheckinState(); lastDate != "" {
		signinDesc = fmt.Sprintf("%s · 最近签到 %s（%s）", signinDesc, lastDate, firstNonEmpty(lastRes, "已签到"))
	}
	checks = append(checks, vfsplugin.DiagnoseCheck{
		Name:    "signin",
		OK:      true,
		Message: signinDesc,
	})

	message := fmt.Sprintf("颠影连接正常：%s，当前积分 %d", userLabel, firstMe.User.Points)
	if len(accounts) > 1 {
		message = fmt.Sprintf("颠影连接正常：%d/%d 个账号可用，总积分 %d（%s 等）", available, len(accounts), totalPoints, firstNonEmpty(firstAcc.Label, userLabel))
	}
	return &vfsplugin.SourceDiagnoseResponse{
		OK:        true,
		LatencyMs: latency,
		Message:   message,
		Checks:    checks,
	}, nil
}

func (i *dian115Instance) ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	switch strings.ToLower(strings.TrimSpace(actionID)) {
	case "checkin", "signin":
		mode := extraString(params, "mode")
		if mode == "" {
			mode = i.signinMode
		}
		accounts, selErr := i.selectAccounts(params)
		if selErr != nil {
			return nil, selErr
		}
		today := shanghaiDateKey(i.client.now())
		skipIfDone := extraBoolDefault(params, "skip_if_done_today", false)
		type checkinEntry struct {
			acc          *dian115Account
			already      bool
			skippedLocal bool
			delta        int
			balance      int
			streak       int
			msg          string
			err          error
		}
		entries := make([]checkinEntry, 0, len(accounts))
		for _, acc := range accounts {
			entry := checkinEntry{acc: acc}
			if skipIfDone {
				if lastDate, lastRes := i.store.GetCheckinStateFor(acc.Key); lastDate == today {
					entry.already = true
					entry.skippedLocal = true
					entry.msg = firstNonEmpty(lastRes, "今日已签到")
					entries = append(entries, entry)
					continue
				}
			}
			res, err := acc.Client.Signin(ctx, mode)
			if err != nil {
				entry.err = err
				entries = append(entries, entry)
				continue
			}
			pointsBalance := res.PointsBalance
			streak := res.ConsecutiveSignin
			if pointsBalance == 0 {
				if me, mErr := acc.Client.GetMe(ctx); mErr == nil && me != nil {
					pointsBalance = me.User.Points
					if streak == 0 {
						streak = me.User.ConsecutiveSignin
					}
				}
			}
			msg := res.Message
			if pointsBalance > 0 && !strings.Contains(msg, "当前积分") {
				msg = fmt.Sprintf("%s，当前积分 %d", msg, pointsBalance)
			}
			i.store.SaveCheckinResultFor(acc.Key, today, msg)
			entry.already = res.AlreadySigned
			entry.delta = res.PointsDelta
			entry.balance = pointsBalance
			entry.streak = streak
			entry.msg = msg
			entries = append(entries, entry)
		}

		if len(entries) == 1 {
			entry := entries[0]
			if entry.err != nil {
				return nil, entry.err
			}
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: entry.msg,
				Data: map[string]any{
					"already_signed":     entry.already,
					"skipped_local":      entry.skippedLocal,
					"points_delta":       entry.delta,
					"points_balance":     entry.balance,
					"consecutive_signin": entry.streak,
					"mode":               mode,
					"date":               today,
				},
			}, nil
		}

		signedCount, alreadyCount, failedCount, skippedLocalCount := 0, 0, 0, 0
		totalDelta, totalBalance, maxStreak := 0, 0, 0
		var firstErr error
		summaryParts := make([]string, 0, len(entries))
		accountData := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			item := map[string]any{
				"account_key":   entry.acc.Key,
				"account_label": entry.acc.Label,
				"email":         entry.acc.Email,
			}
			if entry.err != nil {
				failedCount++
				if firstErr == nil {
					firstErr = entry.err
				}
				item["ok"] = false
				item["error"] = entry.err.Error()
				summaryParts = append(summaryParts, fmt.Sprintf("%s 失败：%v", entry.acc.Label, entry.err))
			} else {
				if entry.already {
					alreadyCount++
					if entry.skippedLocal {
						skippedLocalCount++
					}
				} else {
					signedCount++
				}
				totalDelta += entry.delta
				totalBalance += entry.balance
				if entry.streak > maxStreak {
					maxStreak = entry.streak
				}
				item["ok"] = true
				item["already_signed"] = entry.already
				item["skipped_local"] = entry.skippedLocal
				item["points_delta"] = entry.delta
				item["points_balance"] = entry.balance
				item["consecutive_signin"] = entry.streak
				item["message"] = entry.msg
				summaryParts = append(summaryParts, fmt.Sprintf("%s %s", entry.acc.Label, entry.msg))
			}
			accountData = append(accountData, item)
		}
		if failedCount == len(entries) {
			if firstErr != nil {
				return nil, fmt.Errorf("所有颠影账号签到失败: %v", firstErr)
			}
			return nil, fmt.Errorf("所有颠影账号签到失败")
		}
		msg := fmt.Sprintf("多账号签到完成：成功 %d，已签到 %d，失败 %d", signedCount, alreadyCount, failedCount)
		if len(summaryParts) > 0 {
			msg = msg + "（" + strings.Join(summaryParts, "；") + "）"
		}
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: msg,
			Data: map[string]any{
				"already_signed":     signedCount == 0 && failedCount == 0,
				"skipped_local":      failedCount == 0 && skippedLocalCount == len(entries),
				"points_delta":       totalDelta,
				"points_balance":     totalBalance,
				"consecutive_signin": maxStreak,
				"mode":               mode,
				"date":               today,
				"accounts":           accountData,
				"signed_count":       signedCount,
				"already_count":      alreadyCount,
				"failed_count":       failedCount,
			},
		}, nil

	case "account_info":
		accounts, selErr := i.selectAccounts(params)
		if selErr != nil {
			return nil, selErr
		}
		type accountInfoEntry struct {
			acc *dian115Account
			me  *portalMeResponse
			err error
		}
		entries := make([]accountInfoEntry, 0, len(accounts))
		successes := make([]accountInfoEntry, 0, len(accounts))
		for _, acc := range accounts {
			me, err := acc.Client.GetMe(ctx)
			entry := accountInfoEntry{acc: acc, me: me, err: err}
			entries = append(entries, entry)
			if err == nil && me != nil {
				successes = append(successes, entry)
			}
		}
		if len(successes) == 0 {
			if len(entries) == 1 {
				return nil, entries[0].err
			}
			var firstErr error
			for _, entry := range entries {
				if entry.err != nil {
					firstErr = entry.err
					break
				}
			}
			if firstErr != nil {
				return nil, fmt.Errorf("所有颠影账号查询失败: %v", firstErr)
			}
			return nil, fmt.Errorf("所有颠影账号查询失败")
		}
		now := i.client.now()
		totalPoints := 0
		totalUnlocks := 0
		totalUnlockRem := 0
		totalUnlockLimit := 0
		hasUnlimitedUnlock := false
		totalBigPkgRem := 0
		totalBigPkgLimit := 0
		hasUnlimitedBigPkg := false
		hasAnyEntitlements := false
		accountData := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			item := map[string]any{
				"account_key":   entry.acc.Key,
				"account_label": entry.acc.Label,
				"email":         entry.acc.Email,
				"is_primary":    entry.acc.IsPrimary,
				"auth_mode":     entry.acc.Client.authModeLabel(),
				"today_unlocks": i.store.AccountTodayUnlocks(entry.acc.Key, now),
			}
			if entry.err != nil || entry.me == nil {
				item["ok"] = false
				if entry.err != nil {
					item["error"] = entry.err.Error()
				}
				accountData = append(accountData, item)
				continue
			}
			totalPoints += entry.me.User.Points
			totalUnlocks += entry.me.UnlockCount
			item["ok"] = true
			item["user_id"] = entry.me.User.ID
			item["username"] = entry.me.User.Username
			item["nickname"] = entry.me.User.Nickname
			item["points"] = entry.me.User.Points
			item["vip"] = entry.me.User.VIP
			item["vip_until"] = entry.me.User.VIPUntil
			item["consecutive_signin"] = entry.me.User.ConsecutiveSignin
			item["unlock_count"] = entry.me.UnlockCount
			if ent, eErr := entry.acc.Client.GetEntitlements(ctx, false); eErr == nil && ent != nil {
				hasAnyEntitlements = true
				item["entitlements"] = ent.toMap()
				if ent.Benefits.UnlockDaily < 0 {
					hasUnlimitedUnlock = true
				} else {
					totalUnlockLimit += ent.Benefits.UnlockDaily
					if ent.Remaining.UnlockDaily > 0 {
						totalUnlockRem += ent.Remaining.UnlockDaily
					}
				}
				if ent.Benefits.BigPackageDaily < 0 {
					hasUnlimitedBigPkg = true
				} else {
					totalBigPkgLimit += ent.Benefits.BigPackageDaily
					if ent.Remaining.BigPackageDaily > 0 {
						totalBigPkgRem += ent.Remaining.BigPackageDaily
					}
				}
			}
			accountData = append(accountData, item)
		}
		firstEntry := successes[0]
		firstMe := firstEntry.me
		lastCheckinDate, lastCheckinResult := i.store.GetCheckinState()
		if len(accounts) == 1 {
			lastCheckinDate, lastCheckinResult = i.store.GetCheckinStateFor(firstEntry.acc.Key)
		}
		quotaMsg := ""
		if hasAnyEntitlements {
			uText := fmt.Sprintf("%d/%d", totalUnlockRem, totalUnlockLimit)
			if hasUnlimitedUnlock {
				uText = "不限"
			}
			bpText := fmt.Sprintf("%d/%d", totalBigPkgRem, totalBigPkgLimit)
			if hasUnlimitedBigPkg {
				bpText = "不限"
			}
			quotaMsg = fmt.Sprintf(" · 今日解锁余 %s · 大包余 %s", uText, bpText)
		}
		message := fmt.Sprintf("当前积分 %d（连续签到 %d 天）%s", firstMe.User.Points, firstMe.User.ConsecutiveSignin, quotaMsg)
		if len(accounts) > 1 {
			message = fmt.Sprintf("%d/%d 个账号可用，总积分 %d%s", len(successes), len(accounts), totalPoints, quotaMsg)
		}
		data := map[string]any{
			"user_id":               firstMe.User.ID,
			"username":              firstMe.User.Username,
			"nickname":              firstMe.User.Nickname,
			"points":                totalPoints,
			"vip":                   firstMe.User.VIP,
			"vip_until":             firstMe.User.VIPUntil,
			"consecutive_signin":    firstMe.User.ConsecutiveSignin,
			"unlock_count":          totalUnlocks,
			"cached_unlocked_count": i.store.UnlockedCount(),
			"today_spent_points":    i.store.TodaySpent(now),
			"daily_point_budget":    i.dailyPointBudget,
			"daily_unlock_reserve":  i.dailyUnlockReserve,
			"auto_unlock_paid":      i.autoUnlockPaid,
			"last_checkin_date":     lastCheckinDate,
			"last_checkin_result":   lastCheckinResult,
			"account_count":         len(accounts),
			"accounts":              accountData,
		}
		if hasAnyEntitlements {
			data["total_unlock_remaining"] = totalUnlockRem
			data["total_unlock_limit"] = totalUnlockLimit
			data["has_unlimited_unlock"] = hasUnlimitedUnlock
			data["total_big_package_remaining"] = totalBigPkgRem
			data["total_big_package_limit"] = totalBigPkgLimit
			data["has_unlimited_big_package"] = hasUnlimitedBigPkg
		}
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: message,
			Data:    data,
		}, nil

	case "entitlements":
		return i.handleEntitlementsAction(ctx, params)

	case "list_big_packages":
		return i.handleListBigPackagesAction(ctx, params)

	case "big_package_detail":
		return i.handleBigPackageDetailAction(ctx, params)

	case "list_collections":
		return i.handleListCollectionsAction(ctx, params)

	case "collection_detail":
		return i.handleCollectionDetailAction(ctx, params)

	case "unlock_share":
		return i.handleUnlockShareAction(ctx, params)

	case "relogin":
		accounts, selErr := i.selectAccounts(params)
		if selErr != nil {
			return nil, selErr
		}
		type reloginEntry struct {
			acc *dian115Account
			me  *portalMeResponse
			err error
		}
		entries := make([]reloginEntry, 0, len(accounts))
		successes := make([]reloginEntry, 0, len(accounts))
		for _, acc := range accounts {
			entry := reloginEntry{acc: acc}
			if err := acc.Client.relogin(ctx); err != nil {
				entry.err = err
				entries = append(entries, entry)
				continue
			}
			me, err := acc.Client.GetMe(ctx)
			if err != nil {
				entry.err = err
				entries = append(entries, entry)
				continue
			}
			entry.me = me
			entries = append(entries, entry)
			successes = append(successes, entry)
		}
		if len(successes) == 0 {
			if len(entries) == 1 {
				return nil, entries[0].err
			}
			var firstErr error
			for _, entry := range entries {
				if entry.err != nil {
					firstErr = entry.err
					break
				}
			}
			if firstErr != nil {
				return nil, fmt.Errorf("所有颠影账号重新登录失败: %v", firstErr)
			}
			return nil, fmt.Errorf("所有颠影账号重新登录失败")
		}
		first := successes[0]
		userLabel := firstNonEmpty(first.me.User.Nickname, first.me.User.Username, fmt.Sprintf("UID %d", first.me.User.ID))
		if len(accounts) == 1 {
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: fmt.Sprintf("已重新登录颠影：%s（当前积分 %d）", userLabel, first.me.User.Points),
				Data: map[string]any{
					"user_id":   first.me.User.ID,
					"username":  first.me.User.Username,
					"nickname":  first.me.User.Nickname,
					"points":    first.me.User.Points,
					"auth_mode": first.acc.Client.authModeLabel(),
				},
			}, nil
		}
		totalPoints := 0
		accountData := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			item := map[string]any{
				"account_key":   entry.acc.Key,
				"account_label": entry.acc.Label,
				"email":         entry.acc.Email,
			}
			if entry.err != nil || entry.me == nil {
				item["ok"] = false
				if entry.err != nil {
					item["error"] = entry.err.Error()
				}
				accountData = append(accountData, item)
				continue
			}
			totalPoints += entry.me.User.Points
			item["ok"] = true
			item["user_id"] = entry.me.User.ID
			item["username"] = entry.me.User.Username
			item["nickname"] = entry.me.User.Nickname
			item["points"] = entry.me.User.Points
			item["auth_mode"] = entry.acc.Client.authModeLabel()
			accountData = append(accountData, item)
		}
		reloginMsg := fmt.Sprintf("已重新登录 %d/%d 个颠影账号：%s 等（总积分 %d）", len(successes), len(accounts), firstNonEmpty(first.acc.Label, userLabel), totalPoints)
		if failed := len(entries) - len(successes); failed > 0 {
			reloginMsg = fmt.Sprintf("已重新登录 %d/%d 个颠影账号（失败 %d 个）：%s 等（总积分 %d）", len(successes), len(accounts), failed, firstNonEmpty(first.acc.Label, userLabel), totalPoints)
		}
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: reloginMsg,
			Data: map[string]any{
				"user_id":       first.me.User.ID,
				"username":      first.me.User.Username,
				"nickname":      first.me.User.Nickname,
				"points":        totalPoints,
				"auth_mode":     first.acc.Client.authModeLabel(),
				"account_count": len(accounts),
				"accounts":      accountData,
			},
		}, nil

	case "test_turnstile":
		start := time.Now()
		pol, err := i.client.getPolicyCached(ctx)
		if err != nil {
			return nil, err
		}
		if !pol.TurnstileEnabled {
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "当前站点未开启 Turnstile，无需自动求解",
				Data: map[string]any{
					"turnstile_enabled": false,
				},
			}, nil
		}
		token, err := i.client.acquireTurnstileToken(ctx, "portal_login")
		if err != nil {
			return nil, err
		}
		elapsed := time.Since(start).Milliseconds()
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: fmt.Sprintf("Turnstile 求解成功（耗时 %d ms，token 长度 %d）", elapsed, len(token)),
			Data: map[string]any{
				"turnstile_enabled": true,
				"site_key":          pol.TurnstileSiteKey,
				"token_length":      len(token),
				"elapsed_ms":        elapsed,
			},
		}, nil

	case "clear_unlock_cache":
		cleared := i.store.ClearUnlocked()
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: fmt.Sprintf("已清理 %d 条本地解锁缓存", cleared),
			Data:    map[string]any{"cleared": cleared},
		}, nil

	default:
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "不支持的颠影动作: %s", actionID)
	}
}

func extraString(m map[string]any, key string) string {
	if len(m) == 0 {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func extraInt(m map[string]any, key string) int {
	return extraIntDefault(m, key, 0)
}

func extraInt64(m map[string]any, key string) int64 {
	if len(m) == 0 {
		return 0
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	default:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(v)), 10, 64); err == nil {
			return parsed
		}
		return 0
	}
}

func extraIntDefault(m map[string]any, key string, def int) int {
	if len(m) == 0 {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		if parsed, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(v))); err == nil {
			return parsed
		}
		return def
	}
}

func extraFloatDefault(m map[string]any, key string, def float64) float64 {
	if len(m) == 0 {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(v)), 64); err == nil {
			return parsed
		}
		return def
	}
}

func extraBoolDefault(m map[string]any, key string, def bool) bool {
	if len(m) == 0 {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		default:
			return def
		}
	case int:
		return b != 0
	case float64:
		return b != 0
	default:
		return def
	}
}

func main() {
	vfsplugin.ServeCLI(&Dian115Plugin{})
}
