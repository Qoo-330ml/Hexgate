package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func (r *Redir302) loadConfigFromFile(force bool) (*gcfg.Config, error) {
	if r.ConfigFile == "" {
		return nil, nil
	}

	stat, err := os.Stat(r.ConfigFile)
	if err != nil {
		return nil, err
	}

	r.configMu.Lock()
	if !force && !r.configModTime.IsZero() && !stat.ModTime().After(r.configModTime) {
		r.configMu.Unlock()
		return nil, nil
	}
	r.configMu.Unlock()

	cfg, err := gcfg.Load(r.ConfigFile)
	if err != nil {
		return nil, err
	}

	r.configMu.Lock()
	r.configModTime = stat.ModTime()
	previousDrivers := append([]*driverEntry(nil), r.driverEntries...)
	previousGuests := append([]*guestEntry(nil), r.guestEntries...)
	r.applyConfigValues(cfg)
	disabled := r.rebuildDriversFromConfig(cfg)
	if purged := r.purgeCachesForConfigCookieChanges(cfg, previousDrivers, previousGuests); purged > 0 && r.logger != nil {
		r.logger.Info("purged stale download caches after config reload", zap.Int("entries", purged))
	}
	r.configMu.Unlock()
	if disabled {
		if err := persistDisabledCookieEntries(r.ConfigFile, cfg); err != nil {
			r.logger.Warn("failed to save config after disabling invalid 115 cookie", zap.Error(err))
		} else if nextStat, err := os.Stat(r.ConfigFile); err == nil {
			r.configMu.Lock()
			r.configModTime = nextStat.ModTime()
			r.configMu.Unlock()
		}
	}

	return cfg, nil
}

func persistDisabledCookieEntries(path string, assessed *gcfg.Config) error {
	return gcfg.Update(path, func(current *gcfg.Config) error {
		for _, entry := range assessed.Cookies.MainCookies {
			if !entry.Enabled {
				disableCookieEntryInConfig(current.Cookies.MainCookies, entry.Name, entry.Cookie)
			}
		}
		for _, entry := range assessed.Cookies.GuestCookies {
			if !entry.Enabled {
				disableCookieEntryInConfig(current.Cookies.GuestCookies, entry.Name, entry.Cookie)
			}
		}
		return nil
	})
}

func (r *Redir302) applyConfigValues(cfg *gcfg.Config) {
	if cfg == nil {
		return
	}
	if !r.LockEmbyConfig {
		r.EmbyURL = strings.TrimSpace(cfg.Emby.URL)
		r.EmbyAPIKey = strings.TrimSpace(cfg.Emby.APIKey)
	}
	r.PlaybackPreheat = cfg.Emby.IsPlaybackPreheatEnabled()
	if !r.LockStandardSTRMHost {
		r.StandardSTRMHost = standardSTRMHost(cfg.System.Host)
	}
	if r.CacheTTL <= 0 {
		r.CacheTTL = cfg.Cookies.CacheTTL
	}
	if r.StickyTTL <= 0 {
		r.StickyTTL = cfg.Cookies.StickyTTL
	}
	r.CoPlayCopy = cfg.Cookies.CoPlayCopyEnabled
	if strings.TrimSpace(cfg.Cookies.CoPlayCopyDir) != "" {
		r.CoPlayCopyDir = cfg.Cookies.CoPlayCopyDir
	} else if r.CoPlayCopyDir == "" {
		r.CoPlayCopyDir = defaultCoPlayCopyDir
	}
	if cfg.Cookies.CoPlaySessionTTL > 0 {
		r.CoPlaySessionTTL = cfg.Cookies.CoPlaySessionTTL
	} else if r.CoPlaySessionTTL <= 0 {
		r.CoPlaySessionTTL = r.StickyTTL
	}
	r.TransferMode = strings.TrimSpace(cfg.Cookies.TransferMode)
	if r.TransferMode == "" {
		r.TransferMode = "on"
	}
	r.ensureReadSlotGuard().SetMaxSlots(cfg.Cookies.MaxReadSlots)
	r.InstantTransferDir = strings.TrimSpace(cfg.Cookies.InstantTransferDir)
	if r.InstantTransferDir == "" {
		r.InstantTransferDir = "/Hexgate"
	}
}

func (r *Redir302) rebuildDriversFromConfig(cfg *gcfg.Config) bool {
	if cfg == nil {
		return false
	}

	driverMgr := driver115.NewDriver115Mgr()
	var driverEntries []*driverEntry
	var guestEntries []*guestEntry
	embyUserGuests := make(map[string]*guestEntry)
	disabled := false
	qps := cfg.Cookies.QPS
	downloadQPS := cfg.Cookies.DownloadQPS
	activeCookies := cfg.ActiveCookies()
	activeGuestCookies := cfg.ActiveGuestCookies()
	activePersonalGuestCookies := cfg.ActivePersonalGuestCookies()

	for i, ce := range activeCookies {
		name := cookieEntryDisplayName(ce.Name, "admin", i)
		d := &driver115.Driver115{}
		d.SetAccountName(name)
		cookieJSON, _ := json.Marshal(map[string]string{"cookie": ce.Cookie})
		if err := d.FromJSON(cookieJSON); err != nil {
			r.logger.Error("parse cookie failed", zap.String("name", name), zap.Error(err))
			r.log115CookieIssue("管理员", name, "Cookie 解析失败", err)
			disabled = disableCookieEntryFor115SecurityBlock(cfg.Cookies.MainCookies, ce.Name, ce.Cookie, err) || disabled
			continue
		}
		if err := d.LoginCheck(); err != nil {
			r.logger.Warn("115 login check failed", zap.String("name", name), zap.Error(err))
			r.log115CookieIssue("管理员", name, "登录校验异常，可能已失效或遇到风控", err)
			disabled = disableCookieEntryFor115SecurityBlock(cfg.Cookies.MainCookies, ce.Name, ce.Cookie, err) || disabled
			continue
		}
		dd := dualdriver.NewDualDriver(d)
		dd.SetCookieCDNClient(newCDNHTTPClient(ce.Cookie, ""))
		dd.SetQPS(qps)
		entryName := d.GetAccountName()
		if entryName == "" {
			entryName = name
		}
		driverEntries = append(driverEntries, &driverEntry{
			dualDriver:      dd,
			name:            entryName,
			configName:      ce.Name,
			cookie:          ce.Cookie,
			downloadLimiter: rate.NewLimiter(rate.Limit(downloadQPS), 1),
		})
		driverMgr.AddDriver(d)
		r.logger.Info("115 cookie loaded for dual driver", zap.String("name", entryName))
	}

	for i, ge := range activeGuestCookies {
		name := cookieEntryDisplayName(ge.Name, "guest", i)
		d := &driver115.Driver115{}
		d.SetAccountName(name)
		cookieJSON, _ := json.Marshal(map[string]string{"cookie": ge.Cookie})
		if err := d.FromJSON(cookieJSON); err != nil {
			r.logger.Error("parse guest cookie failed", zap.String("name", name), zap.Error(err))
			r.log115CookieIssue("小号", name, "Cookie 解析失败", err)
			disabled = disableCookieEntryFor115SecurityBlock(cfg.Cookies.GuestCookies, ge.Name, ge.Cookie, err) || disabled
			continue
		}
		if err := d.LoginCheck(); err != nil {
			r.logger.Warn("115 guest login check failed", zap.String("name", name), zap.Error(err))
			r.log115CookieIssue("小号", name, "登录校验异常，可能已失效或遇到风控", err)
			disabled = disableCookieEntryFor115SecurityBlock(cfg.Cookies.GuestCookies, ge.Name, ge.Cookie, err) || disabled
			continue
		}
		guestEntries = append(guestEntries, &guestEntry{
			driver:          d,
			name:            name,
			configName:      ge.Name,
			cookie:          ge.Cookie,
			cdnClient:       newCDNHTTPClient(ge.Cookie, ""),
			downloadLimiter: rate.NewLimiter(rate.Limit(downloadQPS), 1),
			targetDirID:     "0",
			cleanupEnabled:  ge.GuestCleanupEnabled,
			cleanupLow:      ge.GuestCleanupLow,
			cleanupHigh:     ge.GuestCleanupHigh,
		})
		r.logger.Info("115 guest cookie loaded", zap.String("name", name), zap.Bool("api_qps_limited", false))
	}

	for i, ge := range activePersonalGuestCookies {
		userIDs := ge.PersonalTransferUserIDs()
		if len(userIDs) == 0 {
			continue
		}
		name := cookieEntryDisplayName(ge.Name, "personal", i)
		d := &driver115.Driver115{}
		d.SetAccountName(name)
		cookieJSON, _ := json.Marshal(map[string]string{"cookie": ge.Cookie})
		if err := d.FromJSON(cookieJSON); err != nil {
			r.logger.Error("parse personal guest cookie failed", zap.String("name", name), zap.Error(err))
			r.log115CookieIssue("个人小号", name, "Cookie 解析失败", err)
			disabled = disableCookieEntryFor115SecurityBlock(cfg.Cookies.GuestCookies, ge.Name, ge.Cookie, err) || disabled
			continue
		}
		if err := d.LoginCheck(); err != nil {
			r.logger.Warn("personal guest login check failed", zap.String("name", name), zap.Error(err))
			r.log115CookieIssue("个人小号", name, "登录校验异常，可能已失效或遇到风控", err)
			disabled = disableCookieEntryFor115SecurityBlock(cfg.Cookies.GuestCookies, ge.Name, ge.Cookie, err) || disabled
			continue
		}
		entry := &guestEntry{
			driver:          d,
			name:            "personal:" + name,
			configName:      ge.Name,
			cookie:          ge.Cookie,
			cdnClient:       newCDNHTTPClient(ge.Cookie, ""),
			downloadLimiter: rate.NewLimiter(rate.Limit(downloadQPS), 1),
			targetDirID:     "0",
		}
		for _, userID := range userIDs {
			embyUserGuests[userID] = entry
		}
		r.logger.Info("personal guest cookie loaded", zap.Strings("emby_user_ids", userIDs), zap.String("name", name), zap.Bool("api_qps_limited", false))
	}

	var storageEntries []*driverEntry
	for _, se := range cfg.ActiveStorages() {
		dd, err := dualdriver.NewStorageDualDriver(se)
		if err != nil {
			if r.logger != nil {
				r.logger.Warn("init custom storage driver failed", zap.String("name", se.Name), zap.String("type", se.Type), zap.Error(err))
			}
			continue
		}
		storageEntries = append(storageEntries, &driverEntry{
			dualDriver:      dd,
			name:            strings.TrimSpace(se.Name),
			configName:      strings.TrimSpace(se.Name),
			downloadLimiter: rate.NewLimiter(rate.Limit(downloadQPS), 1),
		})
		if r.logger != nil {
			r.logger.Info("custom cloud storage loaded", zap.String("name", se.Name), zap.String("type", se.Type))
		}
	}

	r.driverMgr = driverMgr
	r.driverEntries = driverEntries
	r.storageEntries = storageEntries
	r.guestEntries = guestEntries
	r.embyUserGuests = embyUserGuests
	r.guestLastUsed = make(map[string]time.Time)
	r.userAccountsLoadedAt = time.Now()
	if len(driverEntries) > 0 {
		r.cdnClient = driverEntries[0].dualDriver.CDNClient()
	} else if len(storageEntries) > 0 {
		r.cdnClient = storageEntries[0].dualDriver.CDNClient()
	} else {
		r.cdnClient = nil
	}
	r.stickyMap = sync.Map{}
	return disabled
}

// cookieAccount 是配置重载前后用于比较 Cookie 集合的账号快照。
// fingerprint 由“作用域 + 配置里的 name + cookie 值”组成，accountName 是运行时账号名。
type cookieAccount struct {
	fingerprint string
	accountName string
}

const (
	cookieScopeMain  = "main"
	cookieScopeGuest = "guest"
)

func cookieAccountFingerprint(scope, name, cookie string) string {
	return strings.Join([]string{scope, strings.TrimSpace(name), strings.TrimSpace(cookie)}, "\x00")
}

func driverCookieAccounts(entries []*driverEntry) []cookieAccount {
	out := make([]cookieAccount, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		out = append(out, cookieAccount{
			fingerprint: cookieAccountFingerprint(cookieScopeMain, entry.configName, entry.cookie),
			accountName: firstNonEmptyString(entry.name, entry.configName),
		})
	}
	return out
}

func guestCookieAccounts(entries []*guestEntry) []cookieAccount {
	out := make([]cookieAccount, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		out = append(out, cookieAccount{
			fingerprint: cookieAccountFingerprint(cookieScopeGuest, entry.configName, entry.cookie),
			accountName: firstNonEmptyString(entry.name, entry.configName),
		})
	}
	return out
}

func cookieAccountFingerprints(accounts []cookieAccount) map[string]struct{} {
	out := make(map[string]struct{}, len(accounts))
	for _, account := range accounts {
		out[account.fingerprint] = struct{}{}
	}
	return out
}

// runtimeCookieFingerprints 从当前运行时账号推导 Cookie 集合快照，
// 用于进程内第一次配置重载（尚无上一份配置快照）时做比较。
func runtimeCookieFingerprints(drivers []*driverEntry, guests []*guestEntry) map[string]struct{} {
	out := cookieAccountFingerprints(driverCookieAccounts(drivers))
	for fingerprint := range cookieAccountFingerprints(guestCookieAccounts(guests)) {
		out[fingerprint] = struct{}{}
	}
	return out
}

// configCookieFingerprints 提取配置中“生效”的管理员/访客 Cookie 集合
// （name+cookie），用于判断重载前后 Cookie 集合是否真的发生变化。
func configCookieFingerprints(cfg *gcfg.Config) map[string]struct{} {
	out := make(map[string]struct{})
	if cfg == nil {
		return out
	}
	for _, entry := range cfg.ActiveCookies() {
		out[cookieAccountFingerprint(cookieScopeMain, entry.Name, entry.Cookie)] = struct{}{}
	}
	for _, entry := range cfg.ActiveGuestCookies() {
		out[cookieAccountFingerprint(cookieScopeGuest, entry.Name, entry.Cookie)] = struct{}{}
	}
	for _, entry := range cfg.ActivePersonalGuestCookies() {
		out[cookieAccountFingerprint(cookieScopeGuest, entry.Name, entry.Cookie)] = struct{}{}
	}
	return out
}

func cookieFingerprintSetsEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for fingerprint := range a {
		if _, ok := b[fingerprint]; !ok {
			return false
		}
	}
	return true
}

// purgeCachesForConfigCookieChanges 在配置重载后调用：只有管理员/访客 Cookie
// 集合（name+cookie）发生变化时，才清理“被移除 / 被替换”账号的直链缓存。
// 集合一致时不做任何清理，避免无关配置保存（或登录校验瞬时失败）也导致
// 缓存全部失效并增加 115 请求。
func (r *Redir302) purgeCachesForConfigCookieChanges(cfg *gcfg.Config, previousDrivers []*driverEntry, previousGuests []*guestEntry) int {
	previousFingerprints := r.configCookieFingerprints
	if previousFingerprints == nil {
		previousFingerprints = runtimeCookieFingerprints(previousDrivers, previousGuests)
	}
	currentFingerprints := configCookieFingerprints(cfg)
	r.configCookieFingerprints = currentFingerprints
	if cookieFingerprintSetsEqual(previousFingerprints, currentFingerprints) {
		return 0
	}

	removed := r.purgeAccountsMissingFrom(driverCookieAccounts(previousDrivers), currentFingerprints)
	removed += r.purgeAccountsMissingFrom(guestCookieAccounts(previousGuests), currentFingerprints)
	return removed
}

func (r *Redir302) purgeAccountsMissingFrom(oldAccounts []cookieAccount, currentFingerprints map[string]struct{}) int {
	removed := 0
	purged := make(map[string]struct{})
	for _, old := range oldAccounts {
		if _, ok := currentFingerprints[old.fingerprint]; ok {
			continue
		}
		accountName := strings.TrimSpace(old.accountName)
		if accountName == "" {
			continue
		}
		if _, done := purged[accountName]; done {
			continue
		}
		purged[accountName] = struct{}{}
		removed += r.purgeDownloadCachesForAccount(accountName)
	}
	return removed
}

func disableCookieEntryInConfig(entries []gcfg.CookieEntry, name, cookie string) bool {
	name = strings.TrimSpace(name)
	cookie = strings.TrimSpace(cookie)
	for i := range entries {
		entryName := strings.TrimSpace(entries[i].Name)
		entryCookie := strings.TrimSpace(entries[i].Cookie)
		if cookie != "" {
			if entryCookie != cookie {
				continue
			}
		} else if name == "" || entryName != name {
			continue
		}
		if !entries[i].Enabled {
			return false
		}
		entries[i].Enabled = false
		return true
	}
	return false
}

func disableCookieEntryFor115SecurityBlock(entries []gcfg.CookieEntry, name, cookie string, cause error) bool {
	if !is115SecurityBlockFailure(cause) {
		return false
	}
	return disableCookieEntryInConfig(entries, name, cookie)
}

func sameCookieEntry(entryName, entryCookie, name, cookie string) bool {
	entryName = strings.TrimSpace(entryName)
	entryCookie = strings.TrimSpace(entryCookie)
	name = strings.TrimSpace(name)
	cookie = strings.TrimSpace(cookie)
	if cookie != "" {
		return entryCookie == cookie
	}
	return name != "" && entryName == name
}

func (r *Redir302) disableRuntimeCookie(entry *driverEntry, reason string, cause error) {
	if entry == nil {
		return
	}
	if !is115SecurityBlockFailure(cause) {
		r.logger.Warn("115 cookie disable skipped for non-security-block failure", zap.String("driver", entry.name), zap.String("reason", reason), zap.Error(cause))
		return
	}
	r.configMu.Lock()
	defer r.configMu.Unlock()

	changed := false
	if r.ConfigFile != "" {
		err := gcfg.Update(r.ConfigFile, func(cfg *gcfg.Config) error {
			changed = disableCookieEntryInConfig(cfg.Cookies.MainCookies, entry.configName, entry.cookie)
			return nil
		})
		if err != nil {
			r.logger.Warn("failed to save config while disabling 115 cookie", zap.String("driver", entry.name), zap.Error(err))
		} else if changed {
			if stat, err := os.Stat(r.ConfigFile); err == nil {
				r.configModTime = stat.ModTime()
			}
		}
	}

	removed := r.removeRuntimeCookieLocked(entry.configName, entry.cookie)
	if changed || removed {
		detail := reason
		if cause != nil {
			detail += ": " + cause.Error()
		}
		r.logger.Warn("115 cookie disabled", zap.String("driver", entry.name), zap.String("reason", detail))
		if r.store != nil {
			r.store.LogSystem("warn", "115", fmt.Sprintf("管理员 Cookie [%s] 已自动禁用: %s", firstNonEmptyString(entry.name, entry.configName, "未命名"), detail))
		}
	}
}

func is115SecurityBlockFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "访问的URL可能对网站造成安全威胁") || strings.Contains(msg, "访问被阻断")
}

func cookieIssueMessage(action string, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return action + "超时，已停止尝试其他 Cookie"
	case errors.Is(err, context.Canceled):
		return action + "已取消，已停止尝试其他 Cookie"
	case is115SecurityBlockFailure(err):
		return action + "失败，Cookie 可能遇到风控"
	default:
		return action + "失败"
	}
}

func (r *Redir302) removeRuntimeCookieLocked(name, cookie string) bool {
	removed := false
	removedAccounts := make([]string, 0, 1)
	nextEntries := r.driverEntries[:0]
	for _, current := range r.driverEntries {
		if sameCookieEntry(current.configName, current.cookie, name, cookie) {
			removed = true
			if accountName := firstNonEmptyString(current.name, current.configName); accountName != "" {
				removedAccounts = append(removedAccounts, accountName)
			}
			continue
		}
		nextEntries = append(nextEntries, current)
	}
	r.driverEntries = nextEntries
	if !removed {
		return false
	}

	driverMgr := driver115.NewDriver115Mgr()
	for _, current := range r.driverEntries {
		if current.dualDriver == nil {
			continue
		}
		if d := current.dualDriver.CookieDriver(); d != nil {
			driverMgr.AddDriver(d)
		}
	}
	r.driverMgr = driverMgr
	if len(r.driverEntries) > 0 {
		r.cdnClient = r.driverEntries[0].dualDriver.CDNClient()
	} else {
		r.cdnClient = nil
	}
	r.stickyMap = sync.Map{}
	for _, accountName := range removedAccounts {
		if purged := r.purgeDownloadCachesForAccount(accountName); purged > 0 && r.logger != nil {
			r.logger.Info("purged download caches for removed account",
				zap.String("account", accountName),
				zap.Int("entries", purged))
		}
	}
	return true
}

func (r *Redir302) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		for nesting := d.Nesting(); d.NextBlock(nesting); {
			switch d.Val() {
			case "config_file":
				if !d.NextArg() {
					return d.Err("missing config file path")
				}
				r.ConfigFile = d.Val()
			case "config_version":
				if !d.NextArg() {
					return d.Err("missing config version")
				}
				r.ConfigVersion = d.Val()
			case "cache_ttl":
				if !d.NextArg() {
					return d.Err("missing cache expire time")
				}
				ttl, err := strconv.Atoi(d.Val())
				if err != nil {
					return err
				}
				r.CacheTTL = ttl
			case "coplay_copy":
				r.CoPlayCopy = true
			case "coplay_copy_allowed":
				// 兼容旧 Caddyfile 中的历史指令，忽略参数
				_ = d.NextArg()
			case "coplay_copy_dir":
				if !d.NextArg() {
					return d.Err("missing coplay copy dir")
				}
				r.CoPlayCopyDir = d.Val()
			case "coplay_session_ttl":
				if !d.NextArg() {
					return d.Err("missing coplay session ttl")
				}
				ttl, err := strconv.Atoi(d.Val())
				if err != nil {
					return err
				}
				r.CoPlaySessionTTL = ttl
			case "emby_url":
				if !d.NextArg() {
					return d.Err("missing emby url")
				}
				r.EmbyURL = d.Val()
			case "emby_api_key":
				if !d.NextArg() {
					return d.Err("missing emby api key")
				}
				r.EmbyAPIKey = d.Val()
			case "lock_emby_config":
				r.LockEmbyConfig = true
			case "standard_strm_host":
				if !d.NextArg() {
					return d.Err("missing standard strm host")
				}
				r.StandardSTRMHost = strings.TrimSpace(d.Val())
				r.LockStandardSTRMHost = true
			case "no_redirect_policy":
				r.NoRedirectPolicy = true
			case "allowed_referer":
				r.AllowedReferer = d.RemainingArgs()
			}
		}
	}
	return nil
}

func save115OpenTokenToConfigWithExpiry(cfgPath, accountName, accessToken, refreshToken string, expiresIn, tokenObtainedAt int64) {
	_ = gcfg.Update(cfgPath, func(cfg *gcfg.Config) error {
		for i := range cfg.Open115.Accounts {
			if cfg.Open115.Accounts[i].Name == accountName {
				cfg.Open115.Accounts[i].AccessToken = accessToken
				if refreshToken != "" {
					cfg.Open115.Accounts[i].RefreshToken = refreshToken
				}
				if expiresIn > 0 {
					cfg.Open115.Accounts[i].ExpiresIn = expiresIn
				}
				if tokenObtainedAt > 0 {
					cfg.Open115.Accounts[i].TokenObtainedAt = tokenObtainedAt
				}
				break
			}
		}
		return nil
	})
}

func parseCaddyfile(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	r := &Redir302{CacheTTL: 300}
	return r, r.UnmarshalCaddyfile(h.Dispenser)
}

func (r *Redir302) handleCacheDump(w http.ResponseWriter, _ *http.Request) error {
	type cacheEntry struct {
		Path     string `json:"path"`
		PickCode string `json:"pc"`
	}
	var entries []cacheEntry
	r.pathPickCodeCache.Range(func(key, value any) bool {
		entries = append(entries, cacheEntry{
			Path:     key.(string),
			PickCode: value.(string),
		})
		return true
	})

	if r.store != nil {
		dbEntries, err := r.store.PathPickCodes.ListAll(r.store.DB)
		if err == nil {
			memSet := make(map[string]bool, len(entries))
			for _, e := range entries {
				memSet[e.Path] = true
			}
			for _, e := range dbEntries {
				if !memSet[e.Path] {
					entries = append(entries, cacheEntry{Path: e.Path, PickCode: e.PickCode})
				}
			}
		}
	}

	resp := map[string]any{
		"count": len(entries),
		"files": entries,
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	return json.NewEncoder(w).Encode(resp)
}

func (r *Redir302) handleCacheLoad(w http.ResponseWriter, req *http.Request) error {
	body, err := readLimitedBody(req.Body, maxAdminCacheLoadBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return nil
		}
		http.Error(w, "read body error", http.StatusBadRequest)
		return nil
	}
	defer req.Body.Close()

	var data struct {
		Files []struct {
			Path     string `json:"path"`
			PickCode string `json:"pc"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return nil
	}

	loaded := 0
	for _, f := range data.Files {
		if f.Path != "" && f.PickCode != "" {
			r.pathPickCodeCache.Store(f.Path, f.PickCode)
			loaded++
		}
	}

	if r.store != nil && loaded > 0 {
		var dbEntries []database.PathPickCode
		for _, f := range data.Files {
			if f.Path != "" && f.PickCode != "" {
				dbEntries = append(dbEntries, database.PathPickCode{Path: f.Path, PickCode: f.PickCode})
			}
		}
		if len(dbEntries) > 0 {
			if err := r.store.BatchLoadPathPickCodes(dbEntries); err != nil {
				r.logger.Warn("failed to persist pick_code cache to DB", zap.Error(err))
			}
		}
	}

	resp := map[string]any{
		"loaded": loaded,
		"status": "ok",
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return json.NewEncoder(w).Encode(resp)
}

// handleCacheInvalidate 处理直链缓存失效请求：
//
//	POST /admin/cache/invalidate
//	{"pickcode":"...","path":"...","all":false}
//
// pickcode / path 会清除该源下所有 UA（以及 CoPlay 的 ip 变体）的
// downloadCache 与 lastIssuedURL 条目；all=true 清除全部直链相关缓存。
// 路由与鉴权方式与 /admin/strm-cache* 保持一致，不额外放宽。
func (r *Redir302) handleCacheInvalidate(w http.ResponseWriter, req *http.Request) error {
	if req == nil || req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil
	}
	body, err := readLimitedBody(req.Body, maxAdminCacheInvalidateBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return nil
		}
		http.Error(w, "read body error", http.StatusBadRequest)
		return nil
	}
	defer req.Body.Close()

	var data struct {
		PickCode string `json:"pickcode"`
		Path     string `json:"path"`
		All      bool   `json:"all"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return nil
	}

	removed := 0
	if data.All {
		removed = r.purgeAllDownloadCaches()
	} else {
		pickCode := strings.TrimSpace(data.PickCode)
		path := strings.TrimSpace(data.Path)
		if pickCode == "" && path == "" {
			http.Error(w, "pickcode or path or all is required", http.StatusBadRequest)
			return nil
		}
		if pickCode != "" {
			removed += r.purgeDownloadCachesForPickCode(pickCode)
		}
		if path != "" {
			removed += r.purgeDownloadCachesForPath(path)
		}
	}

	resp := map[string]any{
		"removed": removed,
		"status":  "ok",
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return json.NewEncoder(w).Encode(resp)
}

func (r *Redir302) loadCachesFromDB() {
	if r.store == nil {
		return
	}

	cache, err := r.store.LoadPathPickCodeCache()
	if err != nil {
		r.logger.Warn("failed to load pick_code cache from DB", zap.Error(err))
	} else {
		count := 0
		for path, pc := range cache {
			r.pathPickCodeCache.Store(path, pc)
			count++
		}
		r.logger.Info("restored pick_code cache from DB", zap.Int("count", count))
	}
}

func (r *Redir302) saveFileToDB(f *models.File) {
	if r.store == nil || f == nil {
		return
	}
	dbFile := &database.File{
		ID:         f.ID,
		CID:        f.CID,
		Name:       f.Name,
		Path:       f.Path,
		Size:       f.Size,
		PickCode:   f.PickCode,
		Sha1:       f.Sha1,
		IsDir:      f.IsDirFlag,
		ModTime:    f.ModTime,
		CreateTime: f.CreateTime,
		ThumbURL:   f.ThumbURL,
	}
	if err := r.store.SaveFile(dbFile); err != nil {
		r.logger.Warn("failed to save file to DB", zap.String("fid", f.ID), zap.Error(err))
	}
}
