package dualdriver

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

// ResolveOptions configures how ResolveConfiguredDriver selects and validates a storage driver.
type ResolveOptions struct {
	// AllowDefault permits resolving a default driver when requestedName is empty.
	AllowDefault bool
	// SkipPluginLoginCheck skips dd.LoginCheck() on non-115 plugin drivers (used by callers that check lazily).
	SkipPluginLoginCheck bool
	// SkipLoginCheck skips dd.LoginCheck() on both non-115 plugin drivers and 115 Cookie drivers
	// (used by background pollers and lazy callers where the 115 instance already initializes its SDK client).
	SkipLoginCheck bool
	// PreferIdle prefers non-busy 115 accounts using IsBusyAccount when selecting a 115 Cookie driver.
	IsBusyAccount func(string) bool
	// Fallback115Name is used when a matched CookieEntry has an empty Name.
	Fallback115Name string
}

// ResolvedIdentity identifies a configured cloud storage driver purely from config without RPC or network checks.
type ResolvedIdentity struct {
	Name        string
	StorageType string
	CacheKey    string
}

// ResolvedDriver is the single canonical result of resolving a configured cloud storage driver.
type ResolvedDriver struct {
	Driver      *DualDriver
	Name        string
	StorageType string
	CacheKey    string
}

type resolvedSelection struct {
	isPlugin bool
	inst     gcfg.PluginInstance
	cName    string
	cVal     string
	cIndex   int
}

func selectConfiguredDriver(cfg *gcfg.Config, requestedName string, opts ResolveOptions) (resolvedSelection, error) {
	if cfg == nil {
		return resolvedSelection{}, fmt.Errorf("配置不能为空")
	}
	raw := strings.TrimSpace(requestedName)

	findCookieByIndexOrName := func(key string) (string, string, int, bool) {
		k := strings.TrimSpace(key)
		if idx, err := strconv.Atoi(k); err == nil && idx >= 0 && idx < len(cfg.Cookies.MainCookies) {
			entry := cfg.Cookies.MainCookies[idx]
			if entry.Enabled && strings.TrimSpace(entry.Cookie) != "" && !strings.Contains(entry.Cookie, "请填写") {
				return entry.Name, entry.Cookie, idx, true
			}
			// If the indexed cookie was disabled, try falling back to an active sibling of the same UID.
			if uid := gcfg.Extract115CookieUID(entry.Cookie); uid != "" {
				if acc := cfg.FindLogicalMain115Account("uid:" + uid); acc != nil {
					for i := range cfg.Cookies.MainCookies {
						if cfg.Cookies.MainCookies[i].Cookie == acc.Entry.Cookie {
							return acc.Entry.Name, acc.Entry.Cookie, i, true
						}
					}
					return acc.Entry.Name, acc.Entry.Cookie, -1, true
				}
			}
			return "", "", -1, false
		}
		for i := range cfg.Cookies.MainCookies {
			entry := cfg.Cookies.MainCookies[i]
			if !entry.Enabled || strings.TrimSpace(entry.Cookie) == "" || strings.Contains(entry.Cookie, "请填写") {
				continue
			}
			if k != "" && strings.EqualFold(strings.TrimSpace(entry.Name), k) {
				return entry.Name, entry.Cookie, i, true
			}
		}
		if k != "" {
			if acc := cfg.FindLogicalMain115Account(k); acc != nil {
				for i := range cfg.Cookies.MainCookies {
					if cfg.Cookies.MainCookies[i].Cookie == acc.Entry.Cookie {
						return acc.Entry.Name, acc.Entry.Cookie, i, true
					}
				}
				return acc.Entry.Name, acc.Entry.Cookie, -1, true
			}
		}
		return "", "", -1, false
	}

	findCookieRef := func(name string) (string, string, int, bool) {
		var ref *gcfg.DualDriverRef
		if opts.IsBusyAccount != nil {
			ref = cfg.FindIdleDualDriverByName(name, opts.IsBusyAccount)
		} else {
			ref = cfg.FindDualDriverByName(name)
		}
		if ref == nil || ref.Cookie == nil || strings.TrimSpace(ref.Cookie.Cookie) == "" {
			return "", "", -1, false
		}
		idx := -1
		for i := range cfg.Cookies.MainCookies {
			if cfg.Cookies.MainCookies[i].Cookie == ref.Cookie.Cookie &&
				strings.EqualFold(strings.TrimSpace(cfg.Cookies.MainCookies[i].Name), strings.TrimSpace(ref.Cookie.Name)) {
				idx = i
				break
			}
		}
		return ref.Cookie.Name, ref.Cookie.Cookie, idx, true
	}

	// 1. Explicit plugin/storage prefix
	if strings.HasPrefix(raw, "storage:") || strings.HasPrefix(raw, "plugin:") {
		key := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(raw, "storage:"), "plugin:"))
		if inst := cfg.FindPluginInstance(key); inst != nil && gcfg.NormalizePluginStorageType(inst.Type) != string(vfs.Kind115) {
			return resolvedSelection{isPlugin: true, inst: *inst}, nil
		}
		return resolvedSelection{}, fmt.Errorf("指定的网盘存储不可用: %s", key)
	}

	// 2. Explicit cookie prefix
	if strings.HasPrefix(raw, "cookie:") {
		key := strings.TrimSpace(strings.TrimPrefix(raw, "cookie:"))
		if cName, cVal, idx, ok := findCookieByIndexOrName(key); ok {
			return resolvedSelection{cName: cName, cVal: cVal, cIndex: idx}, nil
		}
		return resolvedSelection{}, fmt.Errorf("没有可用的 115 Cookie 账号: %s", raw)
	}

	// 3. Explicit unprefixed name/ID
	if raw != "" {
		if inst := cfg.FindPluginInstance(raw); inst != nil && gcfg.NormalizePluginStorageType(inst.Type) != string(vfs.Kind115) {
			return resolvedSelection{isPlugin: true, inst: *inst}, nil
		}
		if cName, cVal, idx, ok := findCookieRef(raw); ok {
			return resolvedSelection{cName: cName, cVal: cVal, cIndex: idx}, nil
		}
		return resolvedSelection{}, fmt.Errorf("指定的网盘存储不可用: %s", raw)
	}

	// 4. Empty name: only resolve default when explicitly allowed
	if !opts.AllowDefault {
		return resolvedSelection{}, fmt.Errorf("未指定网盘存储驱动")
	}
	if cName, cVal, idx, ok := findCookieRef(""); ok {
		return resolvedSelection{cName: cName, cVal: cVal, cIndex: idx}, nil
	}
	if inst := cfg.FirstActiveStoragePlugin(); inst != nil {
		return resolvedSelection{isPlugin: true, inst: *inst}, nil
	}
	return resolvedSelection{}, fmt.Errorf("没有可用的 115 Cookie 账号或 WebDAV/OpenList 网盘存储")
}

func identityFromSelection(sel resolvedSelection, opts ResolveOptions) (*ResolvedIdentity, error) {
	if sel.isPlugin {
		displayName := strings.TrimSpace(sel.inst.Name)
		if displayName == "" {
			displayName = strings.TrimSpace(sel.inst.ID)
		}
		return &ResolvedIdentity{
			Name:        displayName,
			StorageType: gcfg.NormalizePluginStorageType(sel.inst.Type),
			CacheKey:    "storage:" + displayName,
		}, nil
	}
	if strings.TrimSpace(sel.cVal) == "" {
		return nil, fmt.Errorf("没有可用的 115 Cookie 账号")
	}
	name := strings.TrimSpace(sel.cName)
	if name == "" {
		if opts.Fallback115Name != "" {
			name = opts.Fallback115Name
		} else if sel.cIndex >= 0 {
			name = fmt.Sprintf("主账号 #%d", sel.cIndex+1)
		} else {
			name = "115"
		}
	}
	cacheKey := fmt.Sprintf("cookie:%d", sel.cIndex)
	if sel.cIndex < 0 {
		cacheKey = "cookie:" + name
	}
	return &ResolvedIdentity{
		Name:        name,
		StorageType: string(vfs.Kind115),
		CacheKey:    cacheKey,
	}, nil
}

// ResolveConfiguredIdentity resolves storage name, type, and cache key purely from config (0 RPCs, 0 network calls).
func ResolveConfiguredIdentity(cfg *gcfg.Config, requestedName string, opts ResolveOptions) (*ResolvedIdentity, error) {
	sel, err := selectConfiguredDriver(cfg, requestedName, opts)
	if err != nil {
		return nil, err
	}
	return identityFromSelection(sel, opts)
}

// ResolveConfiguredDriver resolves a storage driver from unified Plugins.Instances (non-115) or 115 MainCookies.
// Supported requestedName formats:
//   - "storage:<id|name>" or "plugin:<id|name>": strictly resolves a non-115 storage plugin instance.
//   - "cookie:<index|name>": strictly resolves a 115 Cookie account.
//   - "<id|name>": checks non-115 storage plugin instance first, then 115 Cookie account.
//   - "": when AllowDefault is true, picks an active 115 Cookie account or else the first enabled storage plugin.
func ResolveConfiguredDriver(cfg *gcfg.Config, requestedName string, opts ResolveOptions) (*ResolvedDriver, error) {
	sel, err := selectConfiguredDriver(cfg, requestedName, opts)
	if err != nil {
		return nil, err
	}
	ident, err := identityFromSelection(sel, opts)
	if err != nil {
		return nil, err
	}
	if sel.isPlugin {
		dd, err := NewPluginInstanceDualDriver(sel.inst)
		if err != nil {
			return nil, fmt.Errorf("初始化存储驱动失败 [%s]: %w", sel.inst.Name, err)
		}
		if !opts.SkipPluginLoginCheck && !opts.SkipLoginCheck {
			if err := dd.LoginCheck(); err != nil {
				return nil, fmt.Errorf("网盘连接检查失败 [%s]: %w", sel.inst.Name, err)
			}
		}
		return &ResolvedDriver{
			Driver:      dd,
			Name:        ident.Name,
			StorageType: ident.StorageType,
			CacheKey:    ident.CacheKey,
		}, nil
	}
	dd, err := NewCookie115DualDriver(ident.Name, sel.cVal, cfg.Cookies.QPS, "")
	if err != nil {
		return nil, err
	}
	if !opts.SkipLoginCheck {
		if err := dd.LoginCheck(); err != nil {
			return nil, fmt.Errorf("115 Cookie 登录失败 [%s]: %w", ident.Name, err)
		}
	}
	return &ResolvedDriver{
		Driver:      dd,
		Name:        ident.Name,
		StorageType: ident.StorageType,
		CacheKey:    ident.CacheKey,
	}, nil
}
