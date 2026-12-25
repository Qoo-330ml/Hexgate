package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115"
	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

type poolDriverEntry struct {
	instanceID             string
	name                   string
	configName             string
	uid                    string
	cookie                 string
	driver                 *p115.Driver115
	cdnClient              *http.Client
	downloadInfoWithUAFunc func(ctx context.Context, pickCode, userAgent string) (*models.DownloadInfo, error)
}

func (e *poolDriverEntry) accountKey() string {
	if e == nil {
		return ""
	}
	if uid := strings.TrimSpace(e.uid); uid != "" {
		return "uid:" + uid
	}
	return strings.TrimSpace(e.name)
}

type poolGuestEntry struct {
	instanceID     string
	name           string
	configName     string
	uid            string
	cookie         string
	driver         *p115.Driver115
	cdnClient      *http.Client
	vipStatus      p115.VipStatus
	targetDirID    string
	cleanupEnabled bool
	cleanupLow     int
	cleanupHigh    int
}

func (g *poolGuestEntry) isPlayableAt(now time.Time) bool {
	if g == nil {
		return false
	}
	if g.driver != nil {
		if st := g.driver.GetVipStatus(); st.Known {
			return st.IsPlayableAt(now)
		}
	}
	return g.vipStatus.IsPlayableAt(now)
}

func (g *poolGuestEntry) accountKey() string {
	if g == nil {
		return ""
	}
	if uid := strings.TrimSpace(g.uid); uid != "" {
		return "uid:" + uid
	}
	return strings.TrimSpace(g.name)
}

type Plugin115 struct {
	logger *zap.Logger
	state  *stateStore

	poolMu                 sync.RWMutex
	driverEntries          []*poolDriverEntry
	guestEntries           []*poolGuestEntry
	personalGuests         map[string][]*poolGuestEntry // P1: opaque UserKey -> personal bound VIP guest entries
	groupBoundGuests       map[string][]*poolGuestEntry // P2: opaque UserKey -> group-bound exclusive VIP guest entries
	groupPublicGuests      map[string][]*poolGuestEntry // P3a: opaque UserKey -> group-scoped public pool VIP guest entries
	directMainUserKeys     map[string]struct{}          // P0: opaque UserKey -> skip transfer, direct main
	transferFallbackPolicy string                       // P4 global fallback: "fallback_main" | "strict_no_main"
	userKeyFallbackPolicy  map[string]string            // P4 per-user override: opaque UserKey -> policy
	poolFingerprints       map[string]struct{}
	pendingDisabled        []string

	cacheTTL           int
	stickyTTL          int
	transferMode       string
	instantTransferDir string
	coPlayCopy         bool
	coPlayCopyDir      string
	coPlaySessionTTL   int

	stickyMu        sync.RWMutex
	stickyMap       map[string]*stickyEntry
	accountLeaseMap sync.Map
	guestUseMu      sync.Mutex
	guestLastUsed   map[string]time.Time

	downloadCache          sync.Map
	downloadCacheLastClean atomic.Int64
	downloadCacheWrites    atomic.Int32
	downloadCacheCleaning  atomic.Bool
	lastIssuedURL          sync.Map
	lastIssuedLastClean    atomic.Int64
	lastIssuedWrites       atomic.Int32
	lastIssuedCleaning     atomic.Bool
	pathFailureCache       sync.Map
	pathFailureLastClean   atomic.Int64
	pathFailureWrites      atomic.Int32
	pathFailureCleaning    atomic.Bool
	backgroundRefreshAt    sync.Map
	bgRefreshLastClean     atomic.Int64
	bgRefreshWrites        atomic.Int32
	bgRefreshCleaning      atomic.Bool
	coPlayDirCache         sync.Map
	guestDirCache          sync.Map
	instantRedirectCache   sync.Map
	instantSourceCache     sync.Map
	instantSourceDLCache   sync.Map

	downloadGroup        singleflight.Group
	instantTransferGroup singleflight.Group

	coPlayMu       sync.Mutex
	guestCleanupMu sync.Mutex
	coPlaySessions map[string]*coPlaySession
	coPlayCopies   map[string]*coPlayCopyExpiry

	authMu       sync.Mutex
	authSessions map[string]*authFlowSession

	bgMu     sync.Mutex
	bgCtx    context.Context
	bgCancel context.CancelFunc
}

func NewPlugin115(stateDir string, logger *zap.Logger) *Plugin115 {
	if logger == nil {
		logger = zap.NewNop()
	}
	p := &Plugin115{
		logger:                 logger,
		state:                  newStateStore(stateDir),
		personalGuests:         make(map[string][]*poolGuestEntry),
		groupBoundGuests:       make(map[string][]*poolGuestEntry),
		groupPublicGuests:      make(map[string][]*poolGuestEntry),
		directMainUserKeys:     make(map[string]struct{}),
		transferFallbackPolicy: "fallback_main",
		userKeyFallbackPolicy:  make(map[string]string),
		stickyMap:              make(map[string]*stickyEntry),
		guestLastUsed:          make(map[string]time.Time),
		coPlaySessions:         make(map[string]*coPlaySession),
		coPlayCopies:           make(map[string]*coPlayCopyExpiry),
		authSessions:           make(map[string]*authFlowSession),
		cacheTTL:               300,
		stickyTTL:              14400,
		transferMode:           "on",
		instantTransferDir:     "/Hexgate",
		coPlayCopyDir:          defaultCoPlayCopyDir,
	}
	p115.SetCookieFailureHandler(func(accountName, reason string) {
		p.disableRuntimeCookieByAccount(accountName, reason)
	})
	p.startBackgroundLoop()
	return p
}

func (p *Plugin115) clearStickyMap() {
	p.stickyMu.Lock()
	p.stickyMap = make(map[string]*stickyEntry)
	p.stickyMu.Unlock()
}

func (p *Plugin115) backgroundContext() context.Context {
	p.bgMu.Lock()
	ctx := p.bgCtx
	p.bgMu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (p *Plugin115) SetStateDir(dir string) {
	if p.state != nil {
		p.state.SetStateDir(dir)
	}
}

func (p *Plugin115) Close() error {
	p.bgMu.Lock()
	cancel := p.bgCancel
	p.bgCancel = nil
	p.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if p.state != nil {
		p.state.Flush()
	}
	return nil
}

func (p *Plugin115) startBackgroundLoop() {
	p.bgMu.Lock()
	if p.bgCancel != nil {
		p.bgMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.bgCtx = ctx
	p.bgCancel = cancel
	p.bgMu.Unlock()

	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				p.cleanExpiredSticky()
				p.cleanDownloadCache(now)
				p.cleanLastIssuedDownloadURLs(now)
				p.cleanPathFailureCache(now)
				p.cleanAuxiliaryCaches(now)
				p.cleanExpiredCoPlayCopies(ctx)
				p.cleanGuestPoolBySpace(ctx)
				if p.state != nil {
					p.state.Flush()
				}
			}
		}
	}()
}

func (p *Plugin115) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          string(vfsplugin.Kind115),
		Category:    vfsplugin.CategoryStorage,
		DisplayName: "115 网盘",
		Version:     "0.1.0",
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapVFSRead,
			vfsplugin.CapVFSWrite,
			vfsplugin.CapTreeExport,
			vfsplugin.CapSearch,
			vfsplugin.CapUploadStream,
			vfsplugin.CapSpaceInfo,
			vfsplugin.CapStreamResolve,
			vfsplugin.CapRapidUpload,
			vfsplugin.CapShareTransfer,
			vfsplugin.CapOfflineDownload,
			vfsplugin.CapPlaybackLease,
			vfsplugin.CapPickCodeLookup,
		},
		AuthFlows: []vfsplugin.AuthFlowSpec{
			{ID: "cookie_qrcode", Title: "115 App 扫码登录", Kind: "qrcode"},
			{ID: "open_qrcode", Title: "115 开放平台扫码登录", Kind: "qrcode"},
			{ID: "open_oauth", Title: "115 开放平台 OAuth 授权", Kind: "oauth"},
		},
		Actions: []vfsplugin.ActionSpec{
			{ID: "signin", Title: "每日签到", Description: "执行当前 115 Cookie 账号每日签到"},
			{ID: "account_info", Title: "查询账号信息", Description: "查询 115 账号 VIP 到期与容量信息"},
			{
				ID:          "share_list",
				Title:       "115 分享目录列表",
				Description: "递归读取 115 分享链接中的文件清单供精准选集转存",
				InputSchema: vfsplugin.SchemaForm{
					Fields: []vfsplugin.SchemaField{
						{Key: "link", Label: "分享链接", Type: "text", Required: true, Placeholder: "https://115.com/s/xxxx?password=yyyy"},
					},
				},
			},
			{
				ID:          "share_transfer",
				Title:       "115 分享链接转存",
				Description: "解析 115 分享链接并转存至指定网盘目录",
				InputSchema: vfsplugin.SchemaForm{
					Fields: []vfsplugin.SchemaField{
						{Key: "link", Label: "分享链接", Type: "text", Required: true, Placeholder: "https://115.com/s/xxxx?password=yyyy"},
						{Key: "save_path", Label: "保存路径", Type: "text", Required: true, Placeholder: "/待整理"},
					},
				},
			},
			{
				ID:          "offline_add",
				Title:       "添加离线下载",
				Description: "向当前 115 账号提交磁力或 HTTP 离线任务",
				InputSchema: vfsplugin.SchemaForm{
					Fields: []vfsplugin.SchemaField{
						{Key: "urls", Label: "下载链接", Type: "text", Required: true, Placeholder: "支持换行分隔多个链接"},
						{Key: "dir_id", Label: "目标目录 ID", Type: "text", Default: "0"},
					},
				},
			},
		},
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:        1,
			DownloadQPS:   1,
			MaxConcurrent: 3,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{
					Key:     "auth_mode",
					Label:   "认证方式",
					Type:    "select",
					Default: "cookie",
					Options: []string{"cookie", "open115"},
					Help:    "cookie=115 App Cookie，open115=115 开放平台 OAuth/扫码",
				},
				{
					Key:     "role",
					Label:   "账号角色",
					Type:    "select",
					Default: "main",
					Options: []string{"main", "guest", "personal"},
					Help:    "main=主号池, guest=公共游客秒传池, personal=个人专属小号",
				},
				{
					Key:         "cookie",
					Label:       "115 Cookie",
					Type:        "password",
					Placeholder: "UID=...; CID=...; SEID=...; KID=...",
				},
				{
					Key:         "refresh_token",
					Label:       "开放平台 Refresh Token（open115 模式）",
					Type:        "password",
					Placeholder: "开放平台 OAuth 授权后自动回填",
				},
				{
					Key:         "proxy",
					Label:       "网络代理（可选）",
					Type:        "text",
					Placeholder: "http://127.0.0.1:7890",
				},
			},
		},
	}
}

func (p *Plugin115) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	return newInstance115(p, cfg)
}

func poolAccountFingerprint(scope, name, cookie string) string {
	return strings.Join([]string{scope, strings.TrimSpace(name), strings.TrimSpace(cookie)}, "\x00")
}

func (p *Plugin115) SyncStreamPool(_ context.Context, cfg vfsplugin.StreamPoolConfig) error {
	var (
		newDrivers       []*poolDriverEntry
		newGuests        []*poolGuestEntry
		guestsByInst     = make(map[string]*poolGuestEntry)
		newPersonal      = make(map[string][]*poolGuestEntry)
		newGroupBound    = make(map[string][]*poolGuestEntry)
		newGroupPublic   = make(map[string][]*poolGuestEntry)
		newDirectMain    = make(map[string]struct{})
		newFallbackMap   = make(map[string]string)
		nextFingerprints = make(map[string]struct{})
		disabledDetected []string
		skipLoginCheck   = false
		now              = time.Now()
	)
	if cfg.Extra != nil {
		skipLoginCheck, _ = cfg.Extra["skip_login_check"].(bool)
	}
	poolDailyBudget := extraInt(cfg.Extra, "daily_budget")
	_, hasPoolDailyBudget := cfg.Extra["daily_budget"]

	if len(cfg.SeedPickCodes) > 0 && p.state != nil {
		p.state.SeedPickCodes(cfg.SeedPickCodes)
	}

	poolFallbackQPS := resolve115QPS(cfg.Extra, default115APIQPS, "download_qps", "api_qps", "qps")

	type poolInitJob struct {
		instCfg vfsplugin.InstanceConfig
		cookie  string
		role    string
		name    string
	}
	type poolInitResult struct {
		instCfg  vfsplugin.InstanceConfig
		cookie   string
		role     string
		name     string
		driver   *p115.Driver115
		disabled string
		ok       bool
	}

	jobs := make([]poolInitJob, 0, len(cfg.Instances))
	for _, instCfg := range cfg.Instances {
		if !instCfg.Enabled {
			continue
		}
		cookie := extractCookie(instCfg)
		if cookie == "" {
			continue
		}
		role := extractRole(instCfg)
		name := strings.TrimSpace(instCfg.Name)
		if name == "" {
			name = instCfg.ID
		}
		quotaKey := p115.QuotaKeyForCookie(cookie, name)
		if _, hasInstBudget := instCfg.Extra["daily_budget"]; hasInstBudget {
			p115.SetAccountDailyBudget(quotaKey, extraInt(instCfg.Extra, "daily_budget"))
		} else if hasPoolDailyBudget {
			p115.SetAccountDailyBudget(quotaKey, poolDailyBudget)
		}
		jobs = append(jobs, poolInitJob{
			instCfg: instCfg,
			cookie:  cookie,
			role:    role,
			name:    name,
		})
	}

	initOne := func(job poolInitJob) poolInitResult {
		res := poolInitResult{
			instCfg: job.instCfg,
			cookie:  job.cookie,
			role:    job.role,
			name:    job.name,
		}
		d := &p115.Driver115{}
		d.SetAccountName(job.name)
		if proxy := extraString(job.instCfg.Extra, "proxy"); proxy != "" {
			d.SetProxy(proxy)
		}
		raw, _ := json.Marshal(map[string]string{"cookie": job.cookie})
		if err := d.FromJSON(raw); err != nil {
			if is115SecurityBlockFailure(err) {
				res.disabled = firstNonEmptyString(job.instCfg.ID, job.name)
			}
			return res
		}
		d.SetQPS(resolve115QPS(job.instCfg.Extra, poolFallbackQPS, "download_qps", "qps", "api_qps"))
		if skipLoginCheck || extraBool(job.instCfg.Extra, "skip_login_check") {
			d.InitClients(job.cookie)
		} else {
			if err := d.LoginCheck(); err != nil {
				if errors.Is(err, p115.ErrRateLimitCooldown) {
					log.Printf("[115-plugin] 账号 %s 处于限流冷却期，跳过 LoginCheck 并保留播放池", job.name)
					d.InitClients(job.cookie)
				} else {
					if is115SecurityBlockFailure(err) {
						res.disabled = firstNonEmptyString(job.instCfg.ID, job.name)
					}
					return res
				}
			}
		}
		res.driver = d
		res.ok = true
		return res
	}

	results := make([]poolInitResult, len(jobs))
	if len(jobs) == 1 {
		results[0] = initOne(jobs[0])
	} else if len(jobs) > 1 {
		const maxPoolInitWorkers = 4
		workers := maxPoolInitWorkers
		if len(jobs) < workers {
			workers = len(jobs)
		}
		var (
			nextIdx atomic.Int64
			wg      sync.WaitGroup
		)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(jobs) {
						return
					}
					results[idx] = initOne(jobs[idx])
				}
			}()
		}
		wg.Wait()
	}

	for _, res := range results {
		if !res.ok {
			if res.disabled != "" {
				disabledDetected = append(disabledDetected, res.disabled)
			}
			continue
		}
		instCfg := res.instCfg
		cookie := res.cookie
		role := res.role
		name := res.name
		d := res.driver

		entryUID := p115.NormalizeCookieUID(cookie)
		if entryUID == "" {
			entryUID = p115.NormalizeCookieUID(d.GetUserID())
		}
		vipStatus := d.GetVipStatus()
		if (role == "guest" || role == "personal") && vipStatus.Known && !vipStatus.IsPlayableAt(now) {
			log.Printf("[115-plugin] 小号「%s」非有效 115 会员（%s），无法播放已拦截入转存播放池", name, firstNonEmptyString(vipStatus.LevelName, "普通用户/已过期"))
			_ = d.Close()
			continue
		}
		cdnCli := newCDNHTTPClient(cookie, extraString(instCfg.Extra, "proxy"))
		switch role {
		case "guest":
			fp := poolAccountFingerprint("guest", name, cookie)
			nextFingerprints[fp] = struct{}{}
			g := &poolGuestEntry{
				instanceID:     instCfg.ID,
				name:           name,
				configName:     instCfg.Name,
				uid:            entryUID,
				cookie:         cookie,
				driver:         d,
				cdnClient:      cdnCli,
				vipStatus:      vipStatus,
				targetDirID:    "0",
				cleanupEnabled: extraBool(instCfg.Extra, "guest_cleanup_enabled"),
				cleanupLow:     extraInt(instCfg.Extra, "guest_cleanup_low"),
				cleanupHigh:    extraInt(instCfg.Extra, "guest_cleanup_high"),
			}
			newGuests = append(newGuests, g)
			if instCfg.ID != "" {
				guestsByInst[instCfg.ID] = g
			}
			if name != "" {
				guestsByInst[name] = g
			}
		case "personal":
			fp := poolAccountFingerprint("personal", name, cookie)
			nextFingerprints[fp] = struct{}{}
			g := &poolGuestEntry{
				instanceID:     instCfg.ID,
				name:           "personal:" + name,
				configName:     instCfg.Name,
				uid:            entryUID,
				cookie:         cookie,
				driver:         d,
				cdnClient:      cdnCli,
				vipStatus:      vipStatus,
				targetDirID:    "0",
				cleanupEnabled: extraBool(instCfg.Extra, "guest_cleanup_enabled"),
				cleanupLow:     extraInt(instCfg.Extra, "guest_cleanup_low"),
				cleanupHigh:    extraInt(instCfg.Extra, "guest_cleanup_high"),
			}
			if instCfg.ID != "" {
				guestsByInst[instCfg.ID] = g
			}
			if name != "" {
				guestsByInst[name] = g
			}
		default:
			fp := poolAccountFingerprint("main", name, cookie)
			nextFingerprints[fp] = struct{}{}
			entryName := d.GetAccountName()
			if entryName == "" {
				entryName = name
			}
			newDrivers = append(newDrivers, &poolDriverEntry{
				instanceID: instCfg.ID,
				name:       entryName,
				configName: instCfg.Name,
				uid:        entryUID,
				cookie:     cookie,
				driver:     d,
				cdnClient:  cdnCli,
			})
		}
	}

	appendGuestTarget := func(dst map[string][]*poolGuestEntry, userKey, targetInst string) {
		userKey = strings.TrimSpace(userKey)
		targetInst = strings.TrimSpace(targetInst)
		if userKey == "" || targetInst == "" {
			return
		}
		g := guestsByInst[targetInst]
		if g == nil {
			return
		}
		for _, existing := range dst[userKey] {
			if existing == g {
				return
			}
		}
		dst[userKey] = append(dst[userKey], g)
	}
	for userKey, targets := range cfg.UserKeyGroups {
		for _, targetInst := range targets {
			appendGuestTarget(newPersonal, userKey, targetInst)
		}
	}
	for userKey, targetInst := range cfg.UserKeyMap {
		appendGuestTarget(newPersonal, userKey, targetInst)
	}
	for userKey, targets := range cfg.UserKeyGroupGuests {
		for _, targetInst := range targets {
			appendGuestTarget(newGroupBound, userKey, targetInst)
		}
	}
	for userKey, targets := range cfg.UserKeyPublicGuests {
		for _, targetInst := range targets {
			appendGuestTarget(newGroupPublic, userKey, targetInst)
		}
	}
	for _, uk := range cfg.DirectMainUserKeys {
		if uk = strings.TrimSpace(uk); uk != "" {
			newDirectMain[uk] = struct{}{}
		}
	}
	nextFallbackPolicy := normalizePoolFallbackPolicy(cfg.TransferFallbackPolicy)
	for uk, rawPolicy := range cfg.UserKeyFallbackPolicy {
		uk = strings.TrimSpace(uk)
		if uk == "" {
			continue
		}
		pVal := strings.ToLower(strings.TrimSpace(rawPolicy))
		if pVal == "fallback_main" || pVal == "strict_no_main" {
			newFallbackMap[uk] = pVal
		}
	}

	p.poolMu.Lock()
	oldDrivers := p.driverEntries
	oldGuests := p.guestEntries
	oldPersonal := p.personalGuests
	oldGroupBound := p.groupBoundGuests
	oldGroupPublic := p.groupPublicGuests
	oldFingerprints := p.poolFingerprints

	p.driverEntries = newDrivers
	p.guestEntries = newGuests
	p.personalGuests = newPersonal
	p.groupBoundGuests = newGroupBound
	p.groupPublicGuests = newGroupPublic
	p.directMainUserKeys = newDirectMain
	p.transferFallbackPolicy = nextFallbackPolicy
	p.userKeyFallbackPolicy = newFallbackMap
	p.poolFingerprints = nextFingerprints

	if cfg.CacheTTLSec > 0 {
		p.cacheTTL = cfg.CacheTTLSec
	} else if p.cacheTTL <= 0 {
		p.cacheTTL = 300
	}
	if cfg.StickyTTLSec > 0 {
		p.stickyTTL = cfg.StickyTTLSec
	} else if p.stickyTTL <= 0 {
		p.stickyTTL = 14400
	}
	if mode := strings.TrimSpace(cfg.TransferMode); mode != "" {
		p.transferMode = mode
	} else if p.transferMode == "" {
		p.transferMode = "on"
	}
	if dir := strings.TrimSpace(cfg.InstantTransferDir); dir != "" {
		p.instantTransferDir = dir
	} else if p.instantTransferDir == "" {
		p.instantTransferDir = "/Hexgate"
	}
	p.coPlayCopy = cfg.CoPlayCopy
	if dir := strings.TrimSpace(cfg.CoPlayCopyDir); dir != "" {
		p.coPlayCopyDir = dir
	} else if p.coPlayCopyDir == "" {
		p.coPlayCopyDir = defaultCoPlayCopyDir
	}
	if cfg.CoPlaySessionTTL > 0 {
		p.coPlaySessionTTL = cfg.CoPlaySessionTTL
	} else if p.coPlaySessionTTL <= 0 {
		p.coPlaySessionTTL = p.stickyTTL
	}
	for _, id := range disabledDetected {
		p.recordDisabledLocked(id)
	}
	p.poolMu.Unlock()

	p.guestUseMu.Lock()
	p.guestLastUsed = make(map[string]time.Time)
	p.guestUseMu.Unlock()
	p.clearStickyMap()

	if oldFingerprints != nil {
		for _, old := range oldDrivers {
			if old == nil {
				continue
			}
			fp := poolAccountFingerprint("main", firstNonEmptyString(old.configName, old.name), old.cookie)
			if _, ok := nextFingerprints[fp]; !ok {
				p.purgeDownloadCachesForAccount(old.name)
			}
		}
		for _, old := range oldGuests {
			if old == nil {
				continue
			}
			fp := poolAccountFingerprint("guest", firstNonEmptyString(old.configName, old.name), old.cookie)
			if _, ok := nextFingerprints[fp]; !ok {
				p.purgeDownloadCachesForAccount(old.name)
			}
		}
		seenOldPersonal := make(map[*poolGuestEntry]struct{}, len(oldPersonal)+len(oldGroupBound)+len(oldGroupPublic))
		purgeScopedOld := func(m map[string][]*poolGuestEntry) {
			for _, group := range m {
				for _, old := range group {
					if old == nil {
						continue
					}
					if _, dup := seenOldPersonal[old]; dup {
						continue
					}
					seenOldPersonal[old] = struct{}{}
					scope := "personal"
					if !strings.HasPrefix(old.name, "personal:") {
						scope = "guest"
					}
					fp := poolAccountFingerprint(scope, firstNonEmptyString(old.configName, old.name), old.cookie)
					if _, ok := nextFingerprints[fp]; !ok {
						p.purgeDownloadCachesForAccount(old.name)
					}
				}
			}
		}
		purgeScopedOld(oldPersonal)
		purgeScopedOld(oldGroupBound)
		purgeScopedOld(oldGroupPublic)
	}
	closePoolEntries(oldDrivers, oldGuests, oldPersonal, oldGroupBound, oldGroupPublic)
	return nil
}

func closeHTTPClientIdle(c *http.Client) {
	if c == nil {
		return
	}
	if tr, ok := c.Transport.(*http.Transport); ok && tr != nil {
		tr.CloseIdleConnections()
	}
}

func closePoolEntries(drivers []*poolDriverEntry, guests []*poolGuestEntry, scopedMaps ...map[string][]*poolGuestEntry) {
	for _, d := range drivers {
		if d == nil {
			continue
		}
		if d.driver != nil {
			_ = d.driver.Close()
		}
		closeHTTPClientIdle(d.cdnClient)
	}
	seen := make(map[*poolGuestEntry]struct{}, len(guests))
	closeGuest := func(g *poolGuestEntry) {
		if g == nil {
			return
		}
		if _, dup := seen[g]; dup {
			return
		}
		seen[g] = struct{}{}
		if g.driver != nil {
			_ = g.driver.Close()
		}
		closeHTTPClientIdle(g.cdnClient)
	}
	for _, g := range guests {
		closeGuest(g)
	}
	for _, m := range scopedMaps {
		for _, group := range m {
			for _, g := range group {
				closeGuest(g)
			}
		}
	}
}

func normalizePoolFallbackPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "strict_no_main":
		return "strict_no_main"
	default:
		return "fallback_main"
	}
}

func (p *Plugin115) ResolvePoolStream(ctx context.Context, req vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
	selected := p.findDriverEntry(req.InstanceID)
	if selected == nil {
		selected = p.pickDriverByIP(req.ClientIP)
	}
	userAgent := normalizeUserAgent(req.UserAgent)

	pickCode := strings.TrimSpace(req.PickCode)
	sourceRef := strings.TrimSpace(req.Ref)
	if pickCode == "" {
		if pc, ok := cutPickCodeRef(sourceRef); ok {
			pickCode = pc
		}
	}
	if pickCode != "" && sourceRef == "" {
		sourceRef = pickCodeRefPrefix + pickCode
	}

	// P0: 直连主号白名单直接跳过大号转小号，走主号直链
	if p.shouldUseInstantTransfer() && selected != nil && !p.isDirectMainUser(req.UserKey) {
		targetGuests := p.resolveTransferCandidateGuests(req.UserKey, time.Now())
		var transferErr error
		if len(targetGuests) > 0 {
			adapterSource := sourceRef
			filename := filepathBaseForTransfer(adapterSource)
			if pickCode != "" {
				adapterSource = pickCodeRefPrefix + pickCode
				filename = ""
			}
			res, itErr := p.getRedirectUrlByInstantTransfer(ctx, selected.name, targetGuests, adapterSource, filename, userAgent, req.ForceRefresh)
			if itErr == nil && res != nil && res.targetURL != "" {
				return &vfsplugin.StreamResolution{
					URL:               res.targetURL,
					FileName:          res.fileName,
					Ref:               firstNonEmptyString(pickCode, clean115Path(sourceRef)),
					Header:            res.header,
					Mode:              vfsplugin.StreamModeRedirect,
					Account:           res.accountName,
					DriverType:        "instant_transfer",
					CacheHit:          res.cacheHit,
					Trace:             res.trace,
					DisabledInstances: p.drainDisabledInstances(),
				}, nil
			}
			transferErr = itErr
		}
		// P4: 无可用 VIP 小号或全部转存失败，根据有效回退策略决定是否允许回退主号
		if p.effectiveFallbackPolicy(req.UserKey) == "strict_no_main" {
			disabled := p.drainDisabledInstances()
			msg := "当前无可用 115 会员小号且策略禁止回退主号"
			if transferErr != nil {
				msg = "VIP 小号转存失败且策略禁止回退主号: " + transferErr.Error()
			}
			pe := vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "%s", msg)
			pe.Details = map[string]any{"reason": "strict_no_main"}
			if len(disabled) > 0 {
				pe.Details["disabled_instances"] = disabled
			}
			return nil, pe
		}
		if transferErr != nil {
			log.Printf("[hexgate·115] 访客秒传至主池失败，改用主账号「%s」直链（来源 %s）：%v", selected.name, sourceRef, transferErr)
		}
	}

	var resolved *redirectResolveResult
	if pickCode != "" {
		resolved = p.redirectBy115PickCode(ctx, pickCode, selected, userAgent, req.ForceRefresh)
	} else {
		cleanPath := clean115Path(sourceRef)
		resolved = p.redirectBy115Path(ctx, cleanPath, selected, req.ClientIP, userAgent, req.ForceRefresh)
	}

	disabled := p.drainDisabledInstances()
	if resolved == nil || resolved.url == "" {
		trace := "not found in 115"
		if resolved != nil && resolved.trace != "" {
			trace = resolved.trace
		}
		if len(disabled) > 0 {
			pe := vfsplugin.NewError(vfsplugin.ErrCodeRiskBlocked, "115 resolve stream failed (%s)", trace)
			pe.Details = map[string]any{"disabled_instances": disabled}
			return nil, pe
		}
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "115 resolve stream failed (%s)", trace)
	}

	ttlSec := int(p.downloadCacheTTL(resolved.url, time.Now()).Seconds())
	return &vfsplugin.StreamResolution{
		URL:               resolved.url,
		FileName:          resolved.fileName,
		Ref:               firstNonEmptyString(pickCode, resolved.pickCode, clean115Path(sourceRef)),
		Header:            resolved.header,
		Mode:              vfsplugin.StreamModeRedirect,
		CacheTTLSec:       ttlSec,
		Account:           firstNonEmptyString(resolved.accountName, entryNameOf(resolved.entry), entryNameOf(selected)),
		DriverType:        firstNonEmptyString(resolved.driverType, "cookie"),
		CacheHit:          resolved.cacheHit,
		Trace:             resolved.trace,
		DisabledInstances: disabled,
	}, nil
}

func (p *Plugin115) InvalidateStreamCache(_ context.Context, req vfsplugin.StreamInvalidateRequest) (*vfsplugin.StreamInvalidateResponse, error) {
	removed := 0
	switch {
	case req.All:
		removed = p.purgeAllDownloadCaches()
	case strings.TrimSpace(req.AccountName) != "":
		removed = p.purgeDownloadCachesForAccount(req.AccountName)
	default:
		if pc := strings.TrimSpace(req.PickCode); pc != "" {
			removed += p.purgeDownloadCachesForPickCode(pc)
		}
		if ref := strings.TrimSpace(req.Ref); ref != "" {
			removed += p.purgeDownloadCachesForPath(ref)
		}
		if removed == 0 && strings.TrimSpace(req.PickCode) == "" && strings.TrimSpace(req.Ref) == "" {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "pickcode, ref, account_name or all is required")
		}
	}
	return &vfsplugin.StreamInvalidateResponse{
		Removed: removed,
		Status:  "ok",
	}, nil
}

func (p *Plugin115) TouchStreamLease(_ context.Context, req vfsplugin.StreamLeaseRequest) (*vfsplugin.StreamLeaseResponse, error) {
	ttl := time.Duration(req.TTLSec) * time.Second
	if ttl <= 0 {
		ttl = playbackLeaseTTL
	}
	exp := p.markPlaybackLease(req.Account, req.SourceKey, req.ClientIP, req.UserAgent, ttl)
	var expUnix int64
	if !exp.IsZero() {
		expUnix = exp.Unix()
	}
	return &vfsplugin.StreamLeaseResponse{
		OK:        true,
		ExpiresAt: expUnix,
		Account:   req.Account,
	}, nil
}

func filepathBaseForTransfer(source string) string {
	if _, ok := cutPickCodeRef(source); ok {
		return ""
	}
	idx := strings.LastIndex(source, "/")
	if idx >= 0 {
		return source[idx+1:]
	}
	return source
}

func entryNameOf(e *poolDriverEntry) string {
	if e == nil {
		return ""
	}
	return e.name
}

var (
	_ vfsplugin.Plugin               = (*Plugin115)(nil)
	_ vfsplugin.StreamPoolPlugin     = (*Plugin115)(nil)
	_ vfsplugin.AuthFlowProvider     = (*Plugin115)(nil)
	_ vfsplugin.PluginActionExecutor = (*Plugin115)(nil)
)
