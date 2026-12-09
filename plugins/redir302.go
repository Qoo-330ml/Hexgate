package plugins

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
)

type FileDriver interface {
	GetFileByPath(ctx context.Context, path string) (*models.File, error)
	DownloadInfo(ctx context.Context, pickCode string) (*models.DownloadInfo, error)
}

func init() {
	caddy.RegisterModule(&Redir302{})
	httpcaddyfile.RegisterHandlerDirective("redir302", parseCaddyfile)
}

type driverEntry struct {
	dualDriver      *dualdriver.DualDriver
	name            string
	configName      string
	cookie          string
	downloadLimiter *rate.Limiter

	// downloadInfoWithUAFunc 仅用于测试注入假取链实现；生产路径保持 nil，
	// 由 downloadInfoWithUA 回落到 115 cookie 驱动。
	downloadInfoWithUAFunc func(ctx context.Context, pickCode, userAgent string) (*models.DownloadInfo, error)
}

type guestEntry struct {
	driver          *driver115.Driver115
	name            string
	configName      string
	cookie          string
	cdnClient       *http.Client
	downloadLimiter *rate.Limiter
	targetDirID     string
	cleanupEnabled  bool
	cleanupLow      int
	cleanupHigh     int
}

type stickyEntry struct {
	entryIdx  int
	expiresAt time.Time
}

const (
	defaultCoPlayCopyDir      = "同播复制缓存"
	expiredNoticeDir          = "Hexgate"
	expiredNoticeFileName     = "账号过期提示.mp4"
	expiredNoticePath         = "/hexgate/expired-notice.mp4"
	coPlayCopyTTL             = 24 * time.Hour
	embyPickCodeCachePrefix   = "pickcode:"
	playbackLogDedupeTTL      = 30 * time.Second
	playbackCDNRefreshTTL     = 5 * time.Second
	playbackCDNRefreshRepeats = 3
	// playbackReopenRefreshWindow / playbackReopenRefreshCount 定义“重新打开播放”的
	// 自动强刷阈值：同一客户端（IP+UA）对同一 source 在窗口内新开播放达到次数后触发一次。
	playbackReopenRefreshWindow = 30 * time.Second
	playbackReopenRefreshCount  = 3
	// playbackReopenRefreshCooldown 是同一 (source, UA) 两次自动强刷之间的最小间隔，
	// 避免播放器反复重开时形成刷新风暴、拖垮账号。
	playbackReopenRefreshCooldown = 60 * time.Second
	playbackLeaseTTL              = 8 * time.Second
	// redirectResolveTimeout 是共享取链（singleflight）一次执行的最长耗时。
	// 取链与调用者取消解耦后需要一个上限，避免播放器断开后仍无限占用连接。
	// 多账号串行重试还包含 115 侧限速等待，留足余量。
	redirectResolveTimeout = 60 * time.Second
	// redirectRefreshUnchangedTTL 是“强制刷新后链接未变”结果的缓存时长。
	// 此时旧链接可能已经失效，只做短缓存，避免后续请求长时间命中坏链接。
	redirectRefreshUnchangedTTL = 5 * time.Second
	// redirectRefreshStaleWindow 是“链接已确认刷新未变”标记的保留时长：
	// 窗口内即使是非强制取链，拿到同一 URL 也只写短 TTL。
	redirectRefreshStaleWindow = 60 * time.Second
	// downloadURLSafetyMargin 是直链安全余量的「上限」：实际余量取剩余有效期的
	// 1/downloadURLSafetyMarginDivisor，并夹在 [minDownloadURLSafetyMargin, downloadURLSafetyMargin] 之间，
	// 缓存时长取「剩余有效期 - 余量」，避免把临近过期的链接继续下发给播放器。
	//
	// 之所以做成相对值：115 直链 t= 的跨度极大（实测小文件/非视频约 15 分钟、1.3GB 约 18 小时、
	// 2.8GB 约 39 小时），固定 1 小时余量会把 15 分钟档的链接全部推进「只缓存 60s」的分支，
	// 等于每个 (文件,UA) 每分钟取一次链，白白消耗账号 QPS 与风控额度。
	downloadURLSafetyMargin = time.Hour
	// minDownloadURLSafetyMargin 是安全余量的下限，保证短有效期链接也至少扣掉半分钟。
	minDownloadURLSafetyMargin = 30 * time.Second
	// downloadURLSafetyMarginDivisor 是安全余量占剩余有效期的比例分母（1/5，即 20%）。
	downloadURLSafetyMarginDivisor = 5
	// shortDownloadCacheTTL 是「链接已过期」时使用的短缓存上限，避免对必然失败的链接反复取链。
	shortDownloadCacheTTL = 60 * time.Second
	// maxDownloadCacheTTL 是单条 downloadCache 条目的最长缓存时长。
	// 115 直链实测有效期最长约 39 小时（2.8GB 文件），封顶 24h 既减少重复取链，
	// 又保留「配置变更/异常 t= 不会导致长时间不刷新」的保护。
	maxDownloadCacheTTL = 24 * time.Hour
	// minDownloadCacheTTL 是缓存时长的下限，避免算出过短（或负数）的 TTL。
	minDownloadCacheTTL = 10 * time.Second
	// downloadURLExpiryMaxFuture / downloadURLExpiryMaxPast 限定 t= 的合理区间：
	// 115 直链的有效期量级约为数天，明显超出该量级的取值视为解析失败，回落到 cache_ttl。
	downloadURLExpiryMaxFuture = 30 * 24 * time.Hour
	downloadURLExpiryMaxPast   = 24 * time.Hour
	maxDownloadCacheEntries    = 4096
	// downloadCacheCleanInterval / downloadCacheCleanWriteBurst：写路径触发清理的节流参数。
	downloadCacheCleanInterval   = 30 * time.Second
	downloadCacheCleanWriteBurst = 256
	maxShortCacheEntries         = 4096
	maxAdminCacheLoadBytes       = 8 << 20
	maxAdminCacheInvalidateBytes = 64 << 10
	maxEmbyAPIResponseBytes      = 16 << 20
	timedUserCacheTTL            = 6 * time.Hour
)

type Redir302 struct {
	ConfigFile           string   `json:"config_file,omitempty"`
	ConfigVersion        string   `json:"config_version,omitempty"`
	CacheTTL             int      `json:"cache_ttl,omitempty"`
	StickyTTL            int      `json:"sticky_ttl,omitempty"`
	CoPlayCopy           bool     `json:"coplay_copy,omitempty"`
	CoPlayCopyDir        string   `json:"coplay_copy_dir,omitempty"`
	CoPlaySessionTTL     int      `json:"coplay_session_ttl,omitempty"`
	TransferMode         string   `json:"transfer_mode,omitempty"`
	InstantTransferDir   string   `json:"instant_transfer_dir,omitempty"`
	AllowedReferer       []string `json:"allowed_referer,omitempty"`
	NoRedirectPolicy     bool     `json:"no_redirect_policy,omitempty"`
	PlaybackPreheat      bool     `json:"playback_preheat,omitempty"`
	EmbyURL              string   `json:"emby_url,omitempty"`
	EmbyAPIKey           string   `json:"emby_api_key,omitempty"`
	LockEmbyConfig       bool     `json:"lock_emby_config,omitempty"`
	EmbyUserID           string   `json:"emby_user_id,omitempty"`
	StandardSTRMHost     string   `json:"standard_strm_host,omitempty"`
	LockStandardSTRMHost bool     `json:"lock_standard_strm_host,omitempty"`

	logger           *zap.Logger
	driverMgr        *driver115.Driver115Mgr
	driverEntries    []*driverEntry
	storageEntries   []*driverEntry
	guestEntries     []*guestEntry
	embyUserGuests   map[string]*guestEntry
	stickyMap        sync.Map
	guestUseMu       sync.Mutex
	guestLastUsed    map[string]time.Time
	cdnClient        *http.Client
	cancelClean      context.CancelFunc
	store            *database.Store
	configMu         sync.Mutex
	proxyTransportMu sync.Mutex
	proxyTransport   *http.Transport
	configModTime    time.Time
	// configCookieFingerprints 是上一次配置重载时的 Cookie 集合快照
	// （管理员/访客分域，name+cookie），由 configMu 保护。
	configCookieFingerprints map[string]struct{}
	userAccountsLoadedAt     time.Time

	downloadCache sync.Map
	// downloadCache 清理节流状态：上次清理时间(UnixNano)、其后的写入次数、清理互斥。
	downloadCacheLastClean atomic.Int64
	downloadCacheWrites    atomic.Int32
	downloadCacheCleaning  atomic.Bool
	lastIssuedURL          sync.Map
	embyPathCache          sync.Map
	pathPickCodeCache      sync.Map
	pathFailureCache       sync.Map
	embyCDNCache           sync.Map
	coPlayDirCache         sync.Map
	guestDirCache          sync.Map
	instantRedirectCache   sync.Map
	instantSourceCache     sync.Map
	instantSourceDLCache   sync.Map
	instantLogCache        sync.Map
	downloadRefreshCache   sync.Map
	downloadRefreshMu      sync.Mutex
	downloadGroup          singleflight.Group
	instantTransferGroup   singleflight.Group
	// cdnGuard 是 CDN 反代的上游整流器（全局 QPS + 单链接并发槽），懒初始化。
	cdnGuard          *cdnOutboundGuard
	cdnGuardOnce      sync.Once
	readSlotGuard     *deviceReadSlotGuard
	readSlotGuardOnce sync.Once
	// backgroundRefreshAt 记录每个 cacheKey 上次后台刷新的时间（stale-while-revalidate 节流）。
	backgroundRefreshAt sync.Map
	// embySourceCache 是「Emby item → 115 源」的短时缓存，避免每个 Range 请求都回源 Emby。
	embySourceCache sync.Map
	// userExpiryCache 缓存「Emby 用户是否过期」，避免每个 302 都查库 + 解析 config.yaml。
	userExpiryCache       sync.Map
	embyItemUserCache     sync.Map
	sourceUserCache       sync.Map
	playbackLogCache      sync.Map
	coPlayMu              sync.Mutex
	guestCleanupMu        sync.Mutex
	expiredNoticeMu       sync.Mutex
	expiredNoticePickCode string
	coPlaySessions        map[string]*coPlaySession
	coPlayCopies          map[string]*coPlayCopyExpiry
}

//go:embed expired_notice.mp4
var expiredNoticeVideo []byte

const standardSTRMPath = "/strm/api/302"

func (*Redir302) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.redir302",
		New: func() caddy.Module { return &Redir302{CacheTTL: 300} },
	}
}

func (r *Redir302) Provision(ctx caddy.Context) error {
	r.logger = ctx.Logger(r)
	r.driverMgr = driver115.NewDriver115Mgr()
	if r.coPlaySessions == nil {
		r.coPlaySessions = make(map[string]*coPlaySession)
	}
	if r.coPlayCopies == nil {
		r.coPlayCopies = make(map[string]*coPlayCopyExpiry)
	}

	store := database.GetStore()
	if store == nil && r.ConfigFile != "" {
		var initErr error
		store, initErr = database.InitStore(database.Config{DBPath: filepath.Join(filepath.Dir(r.ConfigFile), "hexgate.db")}, zap.NewNop().Sugar())
		if initErr != nil {
			r.logger.Warn("failed to initialize database store in Caddy process", zap.Error(initErr))
		}
	}
	if store != nil {
		r.store = store
		r.loadCachesFromDB()
		r.logger.Info("database store loaded, caches restored")
	} else {
		r.logger.Warn("database store not initialized, using in-memory caches only")
	}

	if r.ConfigFile != "" {
		_, err := r.loadConfigFromFile(true)
		if err != nil {
			r.logger.Error("failed to load config file", zap.String("file", r.ConfigFile), zap.Error(err))
		} else {
			r.logger.Info("config loaded from file",
				zap.String("file", r.ConfigFile),
				zap.String("config_version", r.ConfigVersion),
				zap.String("emby_url", r.EmbyURL),
				zap.Int("driver_entries", len(r.driverEntries)),
				zap.Int("guest_entries", len(r.guestEntries)))
		}
	}

	if len(r.driverEntries) > 0 {
		r.cdnClient = r.driverEntries[0].dualDriver.CDNClient()
	} else {
		r.logger.Warn("no cookie configured, redir302 will not work")
	}

	if r.StickyTTL <= 0 {
		r.StickyTTL = 14400
	}
	if r.CoPlayCopyDir == "" {
		r.CoPlayCopyDir = defaultCoPlayCopyDir
	}
	if r.CoPlaySessionTTL <= 0 {
		r.CoPlaySessionTTL = r.StickyTTL
	}
	if r.TransferMode == "" {
		r.TransferMode = "on"
	}
	if r.InstantTransferDir == "" {
		r.InstantTransferDir = "/Hexgate"
	}

	cleanCtx, cancel := context.WithCancel(context.Background())
	r.cancelClean = cancel
	go r.stickyCleanupLoop(cleanCtx)

	if r.EmbyURL != "" && r.EmbyAPIKey != "" {
		r.fetchEmbyAdminUserID()
	}
	return nil
}

func (r *Redir302) Cleanup() error {
	if r.cancelClean != nil {
		r.cancelClean()
	}
	r.proxyTransportMu.Lock()
	proxyTransport := r.proxyTransport
	r.proxyTransport = nil
	r.proxyTransportMu.Unlock()
	if proxyTransport != nil {
		proxyTransport.CloseIdleConnections()
	}
	return nil
}

func (r *Redir302) ServeHTTP(w http.ResponseWriter, req *http.Request, next caddyhttp.Handler) error {
	if req.URL.Path == expiredNoticePath {
		http.ServeContent(w, req, expiredNoticeFileName, time.Time{}, bytes.NewReader(expiredNoticeVideo))
		return nil
	}
	if r.ConfigFile != "" {
		if _, err := r.loadConfigFromFile(false); err != nil {
			r.logger.Error("failed to refresh config file", zap.String("file", r.ConfigFile), zap.Error(err))
		}
		if r.store != nil && time.Since(r.userAccountsLoadedAt) > time.Minute && shouldRefreshUserAccountsSynchronously(req) {
			if _, err := r.loadConfigFromFile(true); err != nil {
				r.logger.Warn("failed to refresh Emby user 115 accounts", zap.Error(err))
			}
		}
	}

	clientIP := r.requestClientIP(req)
	userAgent := normalizeUserAgent(req.UserAgent())

	if req.URL.Path == "/admin/strm-cache" {
		return r.handleCacheDump(w, req)
	}
	if req.URL.Path == "/admin/strm-cache-load" && req.Method == "POST" {
		return r.handleCacheLoad(w, req)
	}
	// 直链缓存失效接口：与现有 /admin/strm-cache* 使用相同的路由与鉴权方式
	// （不额外放宽），方法校验交给 handler。
	if req.URL.Path == "/admin/cache/invalidate" {
		return r.handleCacheInvalidate(w, req)
	}

	selected := r.pickDriverByIP(clientIP)
	stickyInfo := "none"
	if selected != nil {
		stickyInfo = selected.name
	}

	debugLogf("[redir302] %s %s %s | client=%s | drivers=%d | sticky=%s | noRedirect=%v\n",
		time.Now().Format("15:04:05"), req.Method, req.URL.String(), clientIP,
		len(r.driverEntries), stickyInfo, r.NoRedirectPolicy)

	r.logger.Info("request",
		zap.String("method", req.Method),
		zap.String("url", req.URL.String()),
		zap.String("client_ip", clientIP),
		zap.String("sticky_account", stickyInfo),
		zap.Any("query", req.URL.Query()),
	)

	if r.NoRedirectPolicy {
		debugLogf("[redir302] %s no_redirect_policy enabled, passing through\n", time.Now().Format("15:04:05"))
		return r.proxyEmbyOrNext(w, req, next)
	}

	if isEmbyDanmuRequest(req.URL.Path) {
		r.respondEmptyDanmu(w, req)
		return nil
	}

	if r.isAsyncPlaybackProgressRequest(req) {
		if r.forwardPlaybackProgressAsync(w, req) {
			return nil
		}
	}

	if r.PlaybackPreheat {
		if itemID, userID, ok := matchEmbyItemDetailRequest(req.URL.Path); ok {
			if userID != "" {
				storeTimedString(&r.embyItemUserCache, itemID, userID, timedUserCacheTTL)
			}
			return r.proxyEmbyOrNext(w, req, next)
		}
	}

	if matches := embyItemRe.FindStringSubmatch(req.URL.Path); matches != nil {
		if userID := embyUserIDFromRequest(req); userID != "" {
			storeTimedString(&r.embyItemUserCache, matches[1], userID, timedUserCacheTTL)
		}
		if handled, err := r.rewriteEmbyPlaybackInfo(w, req, matches[1], selected, clientIP); handled || err != nil {
			return err
		}
	}

	if itemID, ok := matchEmbyVideoRequest(req.URL.Path); ok {
		debugLogf("[redir302] %s Emby stream intercepted: itemID=%s\n", time.Now().Format("15:04:05"), itemID)
		embyUserID := embyUserIDFromRequest(req)
		if embyUserID == "" {
			if cachedUserID, ok := loadTimedString(&r.embyItemUserCache, itemID); ok {
				embyUserID = cachedUserID
			}
		}
		if r.isEmbyUserExpired(embyUserID) {
			if targetURL, fileName, trace := r.resolveExpiredNoticeURL(req, selected); targetURL != "" {
				r.logPlaybackEvent("Emby expired", itemID, clientIP, entryName(selected), trace, "")
				r.redirectCDN(w, req, targetURL, fileName, nil)
				return nil
			}
			r.logger.Warn("expired user notice redirect unavailable, continuing original playback flow",
				zap.String("user_id", embyUserID),
				zap.String("item_id", itemID))
		}
		personalGuest := r.pickGuestForEmbyUser(embyUserID)

		// 起播热路径：先吃「Emby item → 115 源」的短时缓存，避免每个 Range 请求都回源 Emby。
		// 只有请求显式带了 MediaSourceId（多版本选择）或缓存缺失时才回源，保证版本切换仍然准确。
		mediaSourceID := requestedEmbyMediaSourceID(req)
		source115 := ""
		if mediaSourceID == "" {
			source115 = r.lookupFreshEmbySource(itemID)
		}
		embyQueried := false
		if source115 == "" && r.canQueryEmbyItemSource() {
			embyQueried = true
			source115 = r.fetchEmbyItem115Source(req.Context(), itemID, mediaSourceID, true)
			if source115 != "" {
				r.storeEmbySource(itemID, source115)
			}
		}
		if source115 == "" && !embyQueried {
			// 未配置 Emby 时才退回本地内存/DB 映射。
			// Emby 明确回答「当前 MediaSource 不是标准 Hexgate STRM」时必须 pass through，
			// 否则会用旧缓存把用户切走的版本又拽回来。
			source115 = r.lookupEmbyItem115Path(req.Context(), itemID)
		}
		if source115 == "" {
			debugLogf("[redir302] %s Emby item %s current source is not standard Hexgate STRM, passing through\n", time.Now().Format("15:04:05"), itemID)
			return r.proxyEmbyOrNext(w, req, next)
		}
		if storageName, storagePath, ok := embyStorageFromCacheValue(source115); ok {
			return r.serveStorageStream(w, req, next, storageName, storagePath, clientIP, userAgent)
		}
		sourceKey := playbackSourceKey(source115)
		forceRefresh := !r.hasPlaybackLeaseForSource(sourceKey, clientIP, userAgent) && r.shouldForceRefreshPlayback(clientIP, source115, userAgent, req.Method, req.Header.Get("Range"))

		driverName := ""
		if selected != nil {
			driverName = selected.name
		}
		if r.shouldUseInstantTransfer() {
			targetGuests := r.instantTransferTargetGuests(personalGuest)
			if len(targetGuests) == 0 {
				goto legacyEmbyRedirect
			}
			r.logInstantTransferStep("源账号命中路径映射", source115, driverName, "", fmt.Sprintf("item=%s mode=%s", itemID, r.TransferMode))
			if result, err := r.getRedirectUrlByInstantTransfer(req.Context(), driverName, targetGuests, source115, instantTransferFilename(source115), userAgent, forceRefresh); err == nil && result != nil && result.targetURL != "" {
				r.markPlaybackLease(result.accountName, sourceKey, clientIP, userAgent)
				r.logPlaybackEvent("Emby direct", source115, clientIP, driverName, "instant_transfer", result.accountName)
				r.logger.Info("emby instant transfer redirect", zap.String("item_id", itemID), zap.String("source", source115), zap.String("trace", result.trace), zap.String("target_account", result.accountName))
				r.redirectCDN(w, req, result.targetURL, result.fileName, nil)
				return nil
			} else if err != nil {
				r.logInstantTransferStep("所有小号失败，执行fallback", source115, driverName, "", err.Error())
			}
		}

	legacyEmbyRedirect:
		var usedEntry *driverEntry
		var targetURL, trace, fileName, resolvedDriverType, accountName string
		if pickCode, ok := embyPickCodeFromCacheValue(source115); ok {
			usedEntry, targetURL, _, trace, fileName, resolvedDriverType, accountName = r.redirectBy115PickCode(req.Context(), pickCode, selected, userAgent, forceRefresh)
		} else {
			usedEntry, targetURL, _, trace, fileName, resolvedDriverType, accountName = r.redirectBy115Path(req.Context(), source115, selected, clientIP, userAgent, forceRefresh)
		}
		if targetURL != "" {
			dlEntry := usedEntry
			if dlEntry == nil {
				dlEntry = selected
			}
			if dlEntry != nil && !r.acquireReadSlot(dlEntry.name, sourceKey, clientIP, userAgent) {
				http.Error(w, "115 账号并发播放路数已达上限，请稍后再试", http.StatusServiceUnavailable)
				return nil
			}
			if dlEntry != nil && shouldThrottlePlaybackRedirect(r, dlEntry, trace, sourceKey, clientIP, userAgent) {
				if err := dlEntry.downloadLimiter.Wait(req.Context()); err != nil {
					return err
				}
			}
			driverName := ""
			if dlEntry != nil {
				driverName = dlEntry.name
				r.markPlaybackLease(dlEntry.name, sourceKey, clientIP, userAgent)
			}
			r.logPlaybackEvent("Emby direct", source115, clientIP, driverName, resolvedDriverType, accountName)
			debugLogf("[redir302] %s EMBY DIRECT CDN | item=%s source=%s trace=%s -> %s\n",
				time.Now().Format("15:04:05"), itemID, source115, trace, safeCDNURLForLog(targetURL))
			r.logger.Info("emby direct CDN", zap.String("item_id", itemID), zap.String("source", source115), zap.String("trace", trace))
			r.redirectCDN(w, req, targetURL, fileName, nil)
			return nil
		}

		r.logger.Warn("emby direct resolve failed, passing through", zap.String("item_id", itemID), zap.String("source", source115), zap.String("reason", trace))
		return r.proxyEmbyOrNext(w, req, next)
	}

	if req.URL.Path == "/strm/api/resolve" {
		return r.proxyEmbyOrNext(w, req, next)
	}

	if !r.isStandardSTRMRequest(req) {
		if req.URL.Query().Get("pickcode") != "" || req.URL.Query().Get("path") != "" {
			debugLogf("[redir302] %s non-standard STRM URL, passing through | host=%s path=%s expected_host=%s expected_path=%s\n",
				time.Now().Format("15:04:05"), req.Host, req.URL.Path, r.StandardSTRMHost, standardSTRMPath)
		}
		return r.proxyEmbyOrNext(w, req, next)
	}

	if storageName := strings.TrimSpace(req.URL.Query().Get("storage")); storageName != "" {
		filePath := strings.TrimSpace(req.URL.Query().Get("path"))
		if filePath != "" {
			return r.serveStorageStream(w, req, next, storageName, filePath, clientIP, userAgent)
		}
	}

	pickCode := req.URL.Query().Get("pickcode")
	if pickCode != "" {
		source := embyPickCodeCacheValue(pickCode)
		if userID := r.expiredUserIDForSource(req, source); userID != "" {
			if targetURL, fileName, trace := r.resolveExpiredNoticeURL(req, selected); targetURL != "" {
				r.logPlaybackEvent("STRM expired", "PickCode="+pickCode, clientIP, entryName(selected), trace, "")
				r.redirectCDN(w, req, targetURL, fileName, nil)
				return nil
			}
			r.logger.Warn("expired user notice redirect unavailable, continuing original STRM flow",
				zap.String("user_id", userID),
				zap.String("pick_code", pickCode))
		}
		pickCodeCacheKey := pickCodeDownloadCacheKey(pickCode, userAgent)
		sourceKey := embyPickCodeCacheValue(pickCode)
		forceRefresh := !r.hasPlaybackLeaseForSource(sourceKey, clientIP, userAgent) && r.shouldForceRefreshPlayback(clientIP, sourceKey, userAgent, req.Method, req.Header.Get("Range"))
		if !forceRefresh {
			if _, ok := r.getDownloadCacheEntry(pickCodeCacheKey); ok {
				goto legacyStrmPickCode
			}
		} else {
			r.downloadCache.Delete(pickCodeCacheKey)
		}
		if _, ok := r.getDownloadCacheEntry(pickCodeCacheKey); ok {
			goto legacyStrmPickCode
		}
		if req.Method != http.MethodHead && r.shouldUseInstantTransfer() && selected != nil {
			source115 := embyPickCodeCacheValue(pickCode)
			targetGuests := r.instantTransferAllTargetGuests(r.pickGuestForRequest(req, clientIP))
			if len(targetGuests) == 0 {
				goto legacyStrmPickCode
			}
			logCtx := dedupeInstantTransferLog(summaryInstantTransferLog(req.Context()))
			r.logInstantTransferStepContext(logCtx, "开始预先准备播放链接", source115, selected.name, "", "")
			if result, err := r.getRedirectUrlByInstantTransfer(logCtx, selected.name, targetGuests, source115, "", userAgent, forceRefresh); err == nil && result != nil && result.targetURL != "" {
				r.logInstantTransferStepContext(logCtx, "预先准备完成", source115, selected.name, result.accountName, "")
				r.logPlaybackEvent("STRM", "PickCode="+pickCode, clientIP, selected.name, "instant_transfer", result.accountName)
				r.markPlaybackLease(result.accountName, sourceKey, clientIP, userAgent)
				prepNow := time.Now()
				r.storeDownloadCacheEntry(pickCodeCacheKey, &downloadURLCacheEntry{
					url:         result.targetURL,
					expiresAt:   prepNow.Add(r.downloadCacheTTL(result.targetURL, prepNow)),
					header:      result.header,
					fileName:    result.fileName,
					driverName:  selected.name,
					driverType:  "instant_transfer",
					accountName: result.accountName,
				})
				r.redirectCDN(w, req, result.targetURL, result.fileName, nil)
				return nil
			} else if err != nil {
				r.logInstantTransferStepContext(logCtx, "预先准备失败，播放时再重试", source115, selected.name, "", err.Error())
			}
		}
	legacyStrmPickCode:
		usedEntry, targetURL, dlHeader, trace, fileName, resolvedDriverType, accountName := r.redirectBy115PickCode(req.Context(), pickCode, selected, userAgent, forceRefresh)
		if targetURL == "" {
			debugLogf("[redir302] %s NO REDIRECT | pickcode=%s | reason=%s\n",
				time.Now().Format("15:04:05"), pickCode, trace)
			r.logger.Warn("no redirect generated", zap.String("pick_code", pickCode), zap.String("reason", trace))
			return r.proxyEmbyOrNext(w, req, next)
		}
		debugLogf("[redir302] %s REDIRECT CDN | pickcode=%s -> %s\n",
			time.Now().Format("15:04:05"), pickCode, safeCDNURLForLog(targetURL))
		r.logger.Info("redirect CDN", zap.String("pick_code", pickCode))
		dlEntry := usedEntry
		if dlEntry == nil {
			dlEntry = selected
		}
		if dlEntry != nil && !r.acquireReadSlot(dlEntry.name, sourceKey, clientIP, userAgent) {
			http.Error(w, "115 账号并发播放路数已达上限，请稍后再试", http.StatusServiceUnavailable)
			return nil
		}
		if dlEntry != nil && shouldThrottlePlaybackRedirect(r, dlEntry, trace, sourceKey, clientIP, userAgent) {
			if err := dlEntry.downloadLimiter.Wait(req.Context()); err != nil {
				return err
			}
		}
		driverName := ""
		if dlEntry != nil {
			driverName = dlEntry.name
			r.markPlaybackLease(dlEntry.name, sourceKey, clientIP, userAgent)
		}
		r.logPlaybackEvent("STRM", "PickCode="+pickCode, clientIP, driverName, resolvedDriverType, accountName)
		r.redirectCDN(w, req, targetURL, fileName, dlHeader)
		return nil
	}

	filePath := req.URL.Query().Get("path")
	if filePath != "" {
		if userID := r.expiredUserIDForSource(req, filePath); userID != "" {
			if targetURL, fileName, trace := r.resolveExpiredNoticeURL(req, selected); targetURL != "" {
				r.logPlaybackEvent("STRM expired", "路径="+filePath, clientIP, entryName(selected), trace, "")
				r.redirectCDN(w, req, targetURL, fileName, nil)
				return nil
			}
			r.logger.Warn("expired user notice redirect unavailable, continuing original STRM flow",
				zap.String("user_id", userID),
				zap.String("path", filePath))
		}
		sourceKey := playbackSourceKey(filePath)
		forceRefresh := !r.hasPlaybackLeaseForSource(sourceKey, clientIP, userAgent) && r.shouldForceRefreshPlayback(clientIP, filePath, userAgent, req.Method, req.Header.Get("Range"))
		if r.shouldUseInstantTransfer() && selected != nil {
			targetGuests := r.instantTransferAllTargetGuests(r.pickGuestForRequest(req, clientIP))
			if len(targetGuests) == 0 {
				goto legacyStrmPath
			}
			logCtx := dedupeInstantTransferLog(summaryInstantTransferLog(req.Context()))
			r.logInstantTransferStepContext(logCtx, "开始预先准备播放链接", filePath, selected.name, "", "")
			if result, err := r.getRedirectUrlByInstantTransfer(logCtx, selected.name, targetGuests, filePath, instantTransferFilename(filePath), userAgent, forceRefresh); err == nil && result != nil && result.targetURL != "" {
				r.logInstantTransferStepContext(logCtx, "预先准备完成", filePath, selected.name, result.accountName, "")
				r.logPlaybackEvent("STRM", "路径="+filePath, clientIP, selected.name, "instant_transfer", result.accountName)
				r.markPlaybackLease(result.accountName, sourceKey, clientIP, userAgent)
				r.redirectCDN(w, req, result.targetURL, result.fileName, nil)
				return nil
			} else if err != nil {
				r.logInstantTransferStepContext(logCtx, "预先准备失败，播放时再重试", filePath, selected.name, "", err.Error())
			}
		}
	legacyStrmPath:
		usedEntry, targetURL, dlHeader, trace, fileName, resolvedDriverType, accountName := r.redirectBy115Path(req.Context(), filePath, selected, clientIP, userAgent, forceRefresh)
		if targetURL == "" {
			debugLogf("[redir302] %s NO REDIRECT | path=%s | reason=%s\n",
				time.Now().Format("15:04:05"), req.URL.Path, trace)
			r.logger.Warn("no redirect generated", zap.String("path", req.URL.Path), zap.String("reason", trace))
			return r.proxyEmbyOrNext(w, req, next)
		}
		debugLogf("[redir302] %s REDIRECT CDN | path=%s -> %s\n",
			time.Now().Format("15:04:05"), req.URL.Path, safeCDNURLForLog(targetURL))
		r.logger.Info("redirect CDN", zap.String("path", req.URL.Path))
		dlEntry := usedEntry
		if dlEntry == nil {
			dlEntry = selected
		}
		if dlEntry != nil && !r.acquireReadSlot(dlEntry.name, sourceKey, clientIP, userAgent) {
			http.Error(w, "115 账号并发播放路数已达上限，请稍后再试", http.StatusServiceUnavailable)
			return nil
		}
		if dlEntry != nil && shouldThrottlePlaybackRedirect(r, dlEntry, trace, sourceKey, clientIP, userAgent) {
			if err := dlEntry.downloadLimiter.Wait(req.Context()); err != nil {
				return err
			}
		}
		driverName := ""
		if dlEntry != nil {
			driverName = dlEntry.name
			r.markPlaybackLease(dlEntry.name, sourceKey, clientIP, userAgent)
		}
		r.logPlaybackEvent("STRM", "路径="+filePath, clientIP, driverName, resolvedDriverType, accountName)
		r.redirectCDN(w, req, targetURL, fileName, dlHeader)
		return nil
	}

	return r.proxyEmbyOrNext(w, req, next)
}

var _ caddy.Module = (*Redir302)(nil)
var _ caddyhttp.MiddlewareHandler = (*Redir302)(nil)
var _ caddyfile.Unmarshaler = (*Redir302)(nil)
var _ caddy.Provisioner = (*Redir302)(nil)
var _ caddy.CleanerUpper = (*Redir302)(nil)
