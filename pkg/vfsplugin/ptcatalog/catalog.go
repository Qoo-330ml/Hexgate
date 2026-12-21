package ptcatalog

import (
	"net/url"
	"sort"
	"strings"
)

// AuthMode describes how a PT site authenticates requests.
const (
	AuthCookie = "cookie"
	AuthAPIKey = "apikey"
)

// Driver names supported by sources/pt.
const (
	DriverNexusPHP = "nexusphp"
	DriverMTeamAPI = "mteam_api"
)

// KeepaliveMode controls how Hexgate maintains account activity for a PT site.
const (
	KeepaliveModeWebVisit   = "web_visit"
	KeepaliveModeManualOnly = "manual_only"
)

// CheckinConfig declaratively describes a site's optional daily attendance/check-in support.
type CheckinConfig struct {
	Supported bool              `yaml:"supported" json:"supported"`
	Method    string            `yaml:"method,omitempty" json:"method,omitempty"`       // default: GET
	Path      string            `yaml:"path,omitempty" json:"path,omitempty"`           // default: /attendance.php
	Body      map[string]string `yaml:"body,omitempty" json:"body,omitempty"`           // optional POST form params
	RiskNote  string            `yaml:"risk_note,omitempty" json:"risk_note,omitempty"` // human-readable risk or unsupported explanation
}

// Selectors describes HTML heuristics for NexusPHP-family sites.
type Selectors struct {
	TableClass    string   `yaml:"table_class,omitempty" json:"table_class,omitempty"`
	TitleLinkHint string   `yaml:"title_link_hint,omitempty" json:"title_link_hint,omitempty"`
	DownloadHint  string   `yaml:"download_hint,omitempty" json:"download_hint,omitempty"`
	FreeClasses   []string `yaml:"free_classes,omitempty" json:"free_classes,omitempty"`
	HalfClasses   []string `yaml:"half_classes,omitempty" json:"half_classes,omitempty"`
	HRClasses     []string `yaml:"hr_classes,omitempty" json:"hr_classes,omitempty"`
	HRTextHints   []string `yaml:"hr_text_hints,omitempty" json:"hr_text_hints,omitempty"`
}

// AnnouncementConfirm describes an optional site-specific HTTP request used to
// acknowledge mandatory site-wide announcements when a NexusPHP site redirects
// authenticated pages back to index.php until confirmed.
type AnnouncementConfirm struct {
	Method string            `yaml:"method,omitempty" json:"method,omitempty"` // default: POST
	Path   string            `yaml:"path,omitempty" json:"path,omitempty"`     // e.g. "/index.php"
	Body   map[string]string `yaml:"body,omitempty" json:"body,omitempty"`     // form-urlencoded params
}

// SitePreset declaratively describes a PT site's protocol, domains, auth mode,
// rate-limit defaults, H&R seed policy, category mapping, and HTML selectors.
type SitePreset struct {
	ID                  string               `yaml:"id" json:"id"`
	Name                string               `yaml:"name" json:"name"`
	Driver              string               `yaml:"driver" json:"driver"` // "nexusphp" | "mteam_api"
	AuthType            string               `yaml:"auth_type,omitempty" json:"auth_type,omitempty"`
	BaseURL             string               `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIURL              string               `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	Domains             []string             `yaml:"domains,omitempty" json:"domains,omitempty"`
	Timezone            string               `yaml:"timezone,omitempty" json:"timezone,omitempty"`
	MinIntervalSec      float64              `yaml:"min_interval_sec,omitempty" json:"min_interval_sec,omitempty"`
	HRSeedHours         int                  `yaml:"hr_seed_hours,omitempty" json:"hr_seed_hours,omitempty"`
	SearchPath          string               `yaml:"search_path,omitempty" json:"search_path,omitempty"`
	SearchParam         string               `yaml:"search_param,omitempty" json:"search_param,omitempty"`
	SearchAreaKey       string               `yaml:"search_area_key,omitempty" json:"search_area_key,omitempty"`
	IMDbAreaVal         string               `yaml:"imdb_area_val,omitempty" json:"imdb_area_val,omitempty"`
	DoubanAreaVal       string               `yaml:"douban_area_val,omitempty" json:"douban_area_val,omitempty"`
	TitleAreaVal        string               `yaml:"title_area_val,omitempty" json:"title_area_val,omitempty"`
	ExtraQuery          map[string]string    `yaml:"extra_query,omitempty" json:"extra_query,omitempty"`
	Headers             map[string]string    `yaml:"headers,omitempty" json:"headers,omitempty"`
	DownloadPath        string               `yaml:"download_path,omitempty" json:"download_path,omitempty"`
	RSSPath             string               `yaml:"rss_path,omitempty" json:"rss_path,omitempty"`
	RSSQuery            map[string]string    `yaml:"rss_query,omitempty" json:"rss_query,omitempty"`
	AutoRSSDisabled     bool                 `yaml:"auto_rss_disabled,omitempty" json:"auto_rss_disabled,omitempty"`
	AnnouncementConfirm *AnnouncementConfirm `yaml:"announcement_confirm,omitempty" json:"announcement_confirm,omitempty"`
	InactivityDays      int                  `yaml:"inactivity_days,omitempty" json:"inactivity_days,omitempty"`
	KeepaliveMode       string               `yaml:"keepalive_mode,omitempty" json:"keepalive_mode,omitempty"`
	KeepalivePath       string               `yaml:"keepalive_path,omitempty" json:"keepalive_path,omitempty"`
	Checkin             *CheckinConfig       `yaml:"checkin,omitempty" json:"checkin,omitempty"`
	Categories          map[string][]int     `yaml:"categories,omitempty" json:"categories,omitempty"`
	Selectors           Selectors            `yaml:"selectors,omitempty" json:"selectors,omitempty"`
	AuthHints           []string             `yaml:"auth_hints,omitempty" json:"auth_hints,omitempty"`
	Notes               string               `yaml:"notes,omitempty" json:"notes,omitempty"`
	Source              string               `yaml:"-" json:"source,omitempty"` // "builtin" | "custom"
}

// DefaultNexusPHPSelectors returns generic NexusPHP table matching heuristics.
func DefaultNexusPHPSelectors() Selectors {
	return Selectors{
		TableClass:    "torrents",
		TitleLinkHint: "details.php",
		DownloadHint:  "download.php",
		FreeClasses:   []string{"pro_free", "pro_free2up", "free", "2xfree"},
		HalfClasses:   []string{"pro_50pctdown", "pro_50pctdown2up", "50%", "halfdown"},
		HRClasses:     []string{"hitandrun", "hit_run", "hr", "h_r"},
		HRTextHints:   []string{"h&r", "hit and run", "hit&run"},
	}
}

// DefaultNexusPHPAuthHints returns common login redirect/page hints.
func DefaultNexusPHPAuthHints() []string {
	return []string{"login.php", "takelogin.php", "请先登录", "not logged in"}
}

// DefaultNexusPHPPreset builds a standard NexusPHP site preset.
func DefaultNexusPHPPreset(id string) SitePreset {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" {
		id = DriverNexusPHP
	}
	return SitePreset{
		ID:             id,
		Name:           id,
		Driver:         DriverNexusPHP,
		AuthType:       AuthCookie,
		Timezone:       "Asia/Shanghai",
		MinIntervalSec: 3.0,
		SearchPath:     "/torrents.php",
		SearchParam:    "search",
		SearchAreaKey:  "search_area",
		TitleAreaVal:   "0",
		IMDbAreaVal:    "4",
		DoubanAreaVal:  "5",
		DownloadPath:   "/download.php?id=%s",
		RSSPath:        "/torrentrss.php",
		InactivityDays: 60,
		KeepaliveMode:  KeepaliveModeWebVisit,
		KeepalivePath:  "/index.php",
		Checkin: &CheckinConfig{
			Supported: true,
			Method:    "GET",
			Path:      "/attendance.php",
			RiskNote:  "标准 NexusPHP 签到默认关闭；开启后每日最多请求一次，遇验证码或风控立即中止不重试",
		},
		Selectors:      DefaultNexusPHPSelectors(),
		AuthHints:      DefaultNexusPHPAuthHints(),
		Source:         "custom",
	}
}

// EffectiveAuthType returns the canonical auth mode for the site preset.
func (s SitePreset) EffectiveAuthType() string {
	switch strings.ToLower(strings.TrimSpace(s.AuthType)) {
	case AuthAPIKey:
		return AuthAPIKey
	case AuthCookie:
		return AuthCookie
	}
	if strings.EqualFold(strings.TrimSpace(s.Driver), DriverMTeamAPI) {
		return AuthAPIKey
	}
	return AuthCookie
}

// SupportsCookie reports whether the site uses browser cookies for authentication.
func (s SitePreset) SupportsCookie() bool {
	return s.EffectiveAuthType() == AuthCookie
}

// EffectiveKeepaliveMode returns the normalized keepalive policy.
// API-Key / M-Team sites are strictly forced to manual_only to avoid triggering anti-bot bans.
func (s SitePreset) EffectiveKeepaliveMode() string {
	if !s.SupportsCookie() || strings.EqualFold(strings.TrimSpace(s.Driver), DriverMTeamAPI) {
		return KeepaliveModeManualOnly
	}
	switch strings.ToLower(strings.TrimSpace(s.KeepaliveMode)) {
	case KeepaliveModeManualOnly:
		return KeepaliveModeManualOnly
	case KeepaliveModeWebVisit:
		return KeepaliveModeWebVisit
	default:
		return KeepaliveModeWebVisit
	}
}

// EffectiveKeepalivePath returns the authenticated web page path used for low-frequency keepalive visits.
func (s SitePreset) EffectiveKeepalivePath() string {
	p := strings.TrimSpace(s.KeepalivePath)
	if p == "" {
		return "/index.php"
	}
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

// EffectiveInactivityDays returns the site's typical unparked inactivity deletion threshold in days.
func (s SitePreset) EffectiveInactivityDays() int {
	if s.InactivityDays > 0 {
		return s.InactivityDays
	}
	if strings.EqualFold(strings.TrimSpace(s.Driver), DriverMTeamAPI) || strings.EqualFold(strings.TrimSpace(s.ID), "mteam") {
		return 40
	}
	return 60
}

// SupportsCheckin reports whether this site declares safe, captcha-free automatic check-in support.
func (s SitePreset) SupportsCheckin() bool {
	if s.EffectiveKeepaliveMode() == KeepaliveModeManualOnly {
		return false
	}
	return s.Checkin != nil && s.Checkin.Supported
}

// EffectiveDomains returns all deduplicated lowercase hostnames associated with this site.
func (s SitePreset) EffectiveDomains() []string {
	seen := make(map[string]struct{}, len(s.Domains)+2)
	out := make([]string, 0, len(s.Domains)+2)
	add := func(raw string) {
		h := NormalizeHost(raw)
		if h == "" {
			return
		}
		if _, ok := seen[h]; ok {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	add(s.BaseURL)
	for _, d := range s.Domains {
		add(d)
	}
	return out
}

// NormalizeHost extracts a clean lowercase hostname (without port or leading dot) from a URL or host string.
func NormalizeHost(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			s = strings.ToLower(strings.TrimSpace(u.Hostname()))
		}
	} else {
		// Strip path if any
		if idx := strings.IndexByte(s, '/'); idx >= 0 {
			s = s[:idx]
		}
		// Strip port if any
		if idx := strings.LastIndexByte(s, ':'); idx >= 0 {
			s = s[:idx]
		}
	}
	s = strings.TrimPrefix(s, ".")
	s = strings.TrimSuffix(s, ".")
	return s
}

// HostMatches checks whether candidateHost (e.g. cookie domain ".hdsky.me" or tab host "kp.m-team.cc")
// matches siteHost (e.g. "hdsky.me" or "www.hdhome.org").
func HostMatches(siteHost, candidateHost string) bool {
	sh := NormalizeHost(siteHost)
	ch := NormalizeHost(candidateHost)
	if sh == "" || ch == "" {
		return false
	}
	if sh == ch {
		return true
	}
	// Subdomain match in either direction (e.g. site=www.hdhome.org, cookie=.hdhome.org -> match;
	// or site=hdsky.me, cookie=tracker.hdsky.me -> skip tracker subdomain only if cookie is more specific?
	// Wait: in HTTP Cookie semantics, a cookie for ".hdhome.org" applies to "www.hdhome.org" (sh has suffix "."+ch).
	// And a cookie for "www.hdhome.org" applies to "hdhome.org" if user stored base domain without www.)
	if strings.HasSuffix(sh, "."+ch) {
		return true
	}
	if strings.TrimPrefix(ch, "www.") == strings.TrimPrefix(sh, "www.") {
		return true
	}
	return false
}

// CookieDomainMatchesSite checks HTTP Cookie domain applicability for a site host:
// exact match, or cookie domain is a parent domain of siteHost (e.g. cookie ".hdhome.org" for "www.hdhome.org"),
// or only differs by leading "www.".
func CookieDomainMatchesSite(siteHost, cookieDomain string) bool {
	return HostMatches(siteHost, cookieDomain)
}

// Clone returns a deep copy of the SitePreset so callers can safely mutate it.
func (s SitePreset) Clone() SitePreset {
	cp := s
	if len(s.Domains) > 0 {
		cp.Domains = append([]string(nil), s.Domains...)
	}
	if len(s.ExtraQuery) > 0 {
		cp.ExtraQuery = make(map[string]string, len(s.ExtraQuery))
		for k, v := range s.ExtraQuery {
			cp.ExtraQuery[k] = v
		}
	}
	if len(s.RSSQuery) > 0 {
		cp.RSSQuery = make(map[string]string, len(s.RSSQuery))
		for k, v := range s.RSSQuery {
			cp.RSSQuery[k] = v
		}
	}
	if len(s.Headers) > 0 {
		cp.Headers = make(map[string]string, len(s.Headers))
		for k, v := range s.Headers {
			cp.Headers[k] = v
		}
	}
	if len(s.Categories) > 0 {
		cp.Categories = make(map[string][]int, len(s.Categories))
		for k, vals := range s.Categories {
			cp.Categories[k] = append([]int(nil), vals...)
		}
	}
	if len(s.Selectors.FreeClasses) > 0 {
		cp.Selectors.FreeClasses = append([]string(nil), s.Selectors.FreeClasses...)
	}
	if len(s.Selectors.HalfClasses) > 0 {
		cp.Selectors.HalfClasses = append([]string(nil), s.Selectors.HalfClasses...)
	}
	if len(s.Selectors.HRClasses) > 0 {
		cp.Selectors.HRClasses = append([]string(nil), s.Selectors.HRClasses...)
	}
	if len(s.Selectors.HRTextHints) > 0 {
		cp.Selectors.HRTextHints = append([]string(nil), s.Selectors.HRTextHints...)
	}
	if len(s.AuthHints) > 0 {
		cp.AuthHints = append([]string(nil), s.AuthHints...)
	}
	if s.AnnouncementConfirm != nil {
		ac := *s.AnnouncementConfirm
		if len(s.AnnouncementConfirm.Body) > 0 {
			ac.Body = make(map[string]string, len(s.AnnouncementConfirm.Body))
			for k, v := range s.AnnouncementConfirm.Body {
				ac.Body[k] = v
			}
		}
		cp.AnnouncementConfirm = &ac
	}
	if s.Checkin != nil {
		ck := *s.Checkin
		if len(s.Checkin.Body) > 0 {
			ck.Body = make(map[string]string, len(s.Checkin.Body))
			for k, v := range s.Checkin.Body {
				ck.Body[k] = v
			}
		}
		cp.Checkin = &ck
	}
	return cp
}

// Normalize fills default NexusPHP / M-Team fields when omitted.
func (s *SitePreset) Normalize() {
	s.ID = strings.ToLower(strings.TrimSpace(s.ID))
	s.Driver = strings.ToLower(strings.TrimSpace(s.Driver))
	if s.Driver == "" {
		if s.ID == "mteam" || s.ID == "m-team" {
			s.Driver = DriverMTeamAPI
		} else {
			s.Driver = DriverNexusPHP
		}
	}
	if s.Name == "" {
		s.Name = s.ID
	}
	if s.AuthType == "" {
		s.AuthType = s.EffectiveAuthType()
	}
	if s.Timezone == "" {
		s.Timezone = "Asia/Shanghai"
	}
	if s.MinIntervalSec <= 0 {
		if s.Driver == DriverMTeamAPI {
			s.MinIntervalSec = 1.5
		} else {
			s.MinIntervalSec = 3.0
		}
	}
	s.BaseURL = strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	s.APIURL = strings.TrimRight(strings.TrimSpace(s.APIURL), "/")
	s.Domains = s.EffectiveDomains()
	s.KeepaliveMode = s.EffectiveKeepaliveMode()
	if s.InactivityDays <= 0 {
		s.InactivityDays = s.EffectiveInactivityDays()
	}
	if s.KeepaliveMode == KeepaliveModeWebVisit {
		s.KeepalivePath = s.EffectiveKeepalivePath()
	}
	if s.Checkin != nil {
		if s.KeepaliveMode == KeepaliveModeManualOnly {
			s.Checkin.Supported = false
		}
		if s.Checkin.Supported {
			if strings.TrimSpace(s.Checkin.Method) == "" {
				s.Checkin.Method = "GET"
			} else {
				s.Checkin.Method = strings.ToUpper(strings.TrimSpace(s.Checkin.Method))
			}
			if strings.TrimSpace(s.Checkin.Path) == "" {
				s.Checkin.Path = "/attendance.php"
			} else if !strings.HasPrefix(strings.TrimSpace(s.Checkin.Path), "/") {
				s.Checkin.Path = "/" + strings.TrimSpace(s.Checkin.Path)
			}
		}
	}

	if s.Driver == DriverNexusPHP {
		def := DefaultNexusPHPPreset(s.ID)
		if s.SearchPath == "" {
			s.SearchPath = def.SearchPath
		}
		if s.SearchParam == "" {
			s.SearchParam = def.SearchParam
		}
		if s.SearchAreaKey == "" {
			s.SearchAreaKey = def.SearchAreaKey
		}
		if s.TitleAreaVal == "" {
			s.TitleAreaVal = def.TitleAreaVal
		}
		if s.IMDbAreaVal == "" {
			s.IMDbAreaVal = def.IMDbAreaVal
		}
		if s.DoubanAreaVal == "" {
			s.DoubanAreaVal = def.DoubanAreaVal
		}
		if s.DownloadPath == "" {
			s.DownloadPath = def.DownloadPath
		}
		if s.RSSPath == "" {
			s.RSSPath = def.RSSPath
		}
		if s.Selectors.TableClass == "" {
			s.Selectors.TableClass = def.Selectors.TableClass
		}
		if s.Selectors.TitleLinkHint == "" {
			s.Selectors.TitleLinkHint = def.Selectors.TitleLinkHint
		}
		if s.Selectors.DownloadHint == "" {
			s.Selectors.DownloadHint = def.Selectors.DownloadHint
		}
		if len(s.Selectors.FreeClasses) == 0 {
			s.Selectors.FreeClasses = def.Selectors.FreeClasses
		}
		if len(s.Selectors.HalfClasses) == 0 {
			s.Selectors.HalfClasses = def.Selectors.HalfClasses
		}
		if len(s.Selectors.HRClasses) == 0 {
			s.Selectors.HRClasses = def.Selectors.HRClasses
		}
		if len(s.Selectors.HRTextHints) == 0 {
			s.Selectors.HRTextHints = def.Selectors.HRTextHints
		}
		if len(s.AuthHints) == 0 {
			s.AuthHints = def.AuthHints
		}
	}
}

func nexusSite(id, name, baseURL string, domains []string, hrHours int, notes string) SitePreset {
	p := DefaultNexusPHPPreset(id)
	p.Name = name
	p.BaseURL = baseURL
	p.Domains = domains
	p.HRSeedHours = hrHours
	p.Notes = notes
	p.Source = "builtin"
	p.Categories = map[string][]int{
		"movie":       {401},
		"tv":          {402, 403},
		"documentary": {404},
		"anime":       {405},
	}
	p.Normalize()
	return p
}

var builtinCatalog = buildBuiltinCatalog()

func buildBuiltinCatalog() []SitePreset {
	mteam := SitePreset{
		ID:             "mteam",
		Name:           "M-Team (馒头)",
		Driver:         DriverMTeamAPI,
		AuthType:       AuthAPIKey,
		BaseURL:        "https://kp.m-team.cc",
		APIURL:         "https://api.m-team.cc",
		Domains:        []string{"kp.m-team.cc", "tp.m-team.cc", "zp.m-team.cc", "xp.m-team.cc", "m-team.cc"},
		Timezone:       "Asia/Shanghai",
		MinIntervalSec: 1.5,
		InactivityDays: 40,
		KeepaliveMode:  KeepaliveModeManualOnly,
		Checkin: &CheckinConfig{
			Supported: false,
			RiskNote:  "M-Team 使用官方 x-api-key 且严禁第三方脚本调用保活/签到接口（未封存连续 40 天不登录删号），请按倒计时提醒定期使用浏览器手动登录网页",
		},
		Notes:  "使用官方 API，请在站点控制台 → 实验室申请 x-api-key",
		Source: "builtin",
		Categories: map[string][]int{
			"movie":       {401, 419, 420, 421, 439},
			"tv":          {402, 403, 435, 438, 407},
			"documentary": {404},
			"anime":       {405},
		},
	}
	mteam.Normalize()

	hdsky := nexusSite("hdsky", "HDSky (天空)", "https://hdsky.me", []string{"hdsky.me"}, 0, "NexusPHP 标准站，支持 Cookie / Passkey")
	hdsky.InactivityDays = 45
	hdsky.Checkin = &CheckinConfig{
		Supported: false,
		RiskNote:  "HDSky 签到含图形验证码且对自动签到脚本严格管控，建议仅开启低频网页保活并定期手动登录",
	}
	hdsky.Categories = map[string][]int{
		"movie":       {401, 410},
		"tv":          {402, 403, 407, 411, 412, 413, 414, 415, 416},
		"documentary": {404},
		"anime":       {405},
	}

	chdbits := nexusSite("chdbits", "CHDBits (彩虹岛)", "https://ptchdbits.co", []string{"ptchdbits.co", "chdbits.co", "chdbits.xyz"}, 0, "NexusPHP 站，支持常见备用域名匹配")
	chdbits.Checkin = &CheckinConfig{
		Supported: false,
		RiskNote:  "CHDBits 无标准免验证码 attendance.php 签到，建议仅开启低频网页保活与定期人工浏览",
	}
	audiences := nexusSite("audiences", "Audiences (观众)", "https://audiences.me", []string{"audiences.me"}, 72, "NexusPHP 站，含 H&R 考核规则")
	audiences.Checkin = &CheckinConfig{
		Supported: false,
		RiskNote:  "Audiences 官方已取消签到功能且强调真实网页活跃，建议仅开启低频网页保活并定期手动登录",
	}
	ourbits := nexusSite("ourbits", "OurBits (我堡)", "https://ourbits.club", []string{"ourbits.club"}, 0, "NexusPHP 站")
	hdhome := nexusSite("hdhome", "HDHome (家园)", "https://hdhome.org", []string{"hdhome.org", "www.hdhome.org"}, 0, "NexusPHP 站")
	ssd := nexusSite("ssd", "SpringSunday (不可说)", "https://springsunday.net", []string{"springsunday.net"}, 0, "CMCT / SpringSunday，NexusPHP 架构")
	ssd.Checkin = &CheckinConfig{
		Supported: false,
		RiskNote:  "SpringSunday 为答题式签到，不支持标准自动签到，建议仅开启低频网页保活",
	}
	pter := nexusSite("pter", "PTerClub (猫站)", "https://pterclub.net", []string{"pterclub.net", "pterclub.com"}, 0, "NexusPHP 站")
	pter.AnnouncementConfirm = &AnnouncementConfirm{
		Method: "POST",
		Path:   "/index.php",
		Body: map[string]string{
			"do": "confirm-news",
		},
	}
	pter.Checkin = &CheckinConfig{
		Supported: true,
		Method:    "GET",
		Path:      "/attendance-ajax.php",
		RiskNote:  "猫站支持 AJAX 签到（默认关闭）；若遇验证码或风控拦截将自动中止并提醒",
	}
	keepfrds := nexusSite("keepfrds", "KEEPFRDS (朋友)", "https://pt.keepfrds.com", []string{"pt.keepfrds.com"}, 0, "NexusPHP 站")
	keepfrds.Checkin = &CheckinConfig{
		Supported: false,
		RiskNote:  "KEEPFRDS 无标准 attendance.php 签到，建议仅开启低频网页保活与定期人工登录",
	}
	hhanclub := nexusSite("hhanclub", "HHanClub (憨憨)", "https://hhanclub.net", []string{"hhanclub.net", "hhanclub.top"}, 72, "NexusPHP 站，部分种子含 H&R")
	ubits := nexusSite("ubits", "UBits (你堡)", "https://ubits.club", []string{"ubits.club"}, 0, "NexusPHP 站")
	hddolby := nexusSite("hddolby", "HDDolby (杜比)", "https://www.hddolby.com", []string{"www.hddolby.com", "hddolby.com"}, 0, "NexusPHP 站")
	hdfans := nexusSite("hdfans", "HDFans (红豆饭)", "https://hdfans.org", []string{"hdfans.org"}, 0, "NexusPHP 站")
	hdtime := nexusSite("hdtime", "HDTime", "https://hdtime.org", []string{"hdtime.org"}, 0, "NexusPHP 站")
	hdarea := nexusSite("hdarea", "HDArea (好大)", "https://hdarea.club", []string{"hdarea.club", "www.hdarea.co"}, 0, "NexusPHP 站")
	hdvideo := nexusSite("hdvideo", "HDVideo", "https://hdvideo.one", []string{"hdvideo.one"}, 0, "NexusPHP 站")
	pthome := nexusSite("pthome", "PTHome (铂金家)", "https://pthome.net", []string{"pthome.net", "www.pthome.net"}, 0, "NexusPHP 站")
	pttime := nexusSite("pttime", "PTTime (时间)", "https://www.pttime.org", []string{"www.pttime.org", "pttime.org"}, 0, "NexusPHP 站")
	piggo := nexusSite("piggo", "PigGo (猪猪)", "https://piggo.me", []string{"piggo.me"}, 0, "NexusPHP 站")
	agsvpt := nexusSite("agsvpt", "AGSVPT (末日)", "https://www.agsvpt.com", []string{"www.agsvpt.com", "agsvpt.com", "pt.agsvpt.cn"}, 0, "NexusPHP 站")
	soulvoice := nexusSite("soulvoice", "SoulVoice (聆音)", "https://pt.soulvoice.club", []string{"pt.soulvoice.club"}, 0, "NexusPHP 站")
	nicept := nexusSite("nicept", "NicePT (老师)", "https://www.nicept.net", []string{"www.nicept.net", "nicept.net"}, 0, "NexusPHP 站")
	tjupt := nexusSite("tjupt", "TJUPT (北洋园)", "https://tjupt.org", []string{"tjupt.org", "www.tjupt.org"}, 0, "高校 NexusPHP 站")
	hares := nexusSite("hares", "HaresClub (白兔)", "https://club.hares.top", []string{"club.hares.top"}, 0, "NexusPHP 站")
	zmpt := nexusSite("zmpt", "ZMPt (织梦)", "https://zmpt.cc", []string{"zmpt.cc"}, 0, "NexusPHP 站")
	carpt := nexusSite("carpt", "CarPT (车库)", "https://carpt.net", []string{"carpt.net"}, 0, "NexusPHP 站")
	redleaves := nexusSite("redleaves", "RedLeaves (红叶)", "https://leaves.red", []string{"leaves.red"}, 0, "NexusPHP 站")
	ttg := nexusSite("ttg", "TTG (听听歌)", "https://totheglory.im", []string{"totheglory.im"}, 72, "类 NexusPHP 站，使用 browse.php")
	ttg.SearchPath = "/browse.php"
	ttg.SearchParam = "search_field"
	ttg.SearchAreaKey = ""
	ttg.Selectors.TableClass = "torrent_table"
	ttg.Selectors.TitleLinkHint = "/t/"
	ttg.Selectors.DownloadHint = "/dl/"
	ttg.AutoRSSDisabled = true
	ttg.KeepalivePath = "/my.php"
	ttg.Checkin = &CheckinConfig{
		Supported: false,
		RiskNote:  "TTG 采用动态令牌签名签到，不支持标准 attendance.php，建议仅开启低频网页保活与定期人工登录",
	}

	list := []SitePreset{
		mteam,
		hdsky,
		chdbits,
		audiences,
		ourbits,
		hdhome,
		ssd,
		pter,
		keepfrds,
		hhanclub,
		ubits,
		hddolby,
		hdfans,
		hdtime,
		hdarea,
		hdvideo,
		pthome,
		pttime,
		piggo,
		agsvpt,
		soulvoice,
		nicept,
		tjupt,
		hares,
		zmpt,
		carpt,
		redleaves,
		ttg,
	}
	return list
}

// BuiltinPresets returns deep copies of all built-in PT site presets.
func BuiltinPresets() []SitePreset {
	out := make([]SitePreset, len(builtinCatalog))
	for i := range builtinCatalog {
		out[i] = builtinCatalog[i].Clone()
	}
	return out
}

// FindBuiltinByID looks up a built-in site preset by ID (case-insensitive, supports "m-team" alias).
func FindBuiltinByID(id string) (SitePreset, bool) {
	norm := strings.ToLower(strings.TrimSpace(id))
	if norm == "m-team" {
		norm = "mteam"
	}
	for _, p := range builtinCatalog {
		if p.ID == norm {
			return p.Clone(), true
		}
	}
	return SitePreset{}, false
}

// MatchPresetByHost finds the first preset in list whose BaseURL or Domains matches hostOrURL.
func MatchPresetByHost(list []SitePreset, hostOrURL string) (SitePreset, bool) {
	target := NormalizeHost(hostOrURL)
	if target == "" {
		return SitePreset{}, false
	}
	for _, p := range list {
		for _, dom := range p.EffectiveDomains() {
			if HostMatches(dom, target) {
				return p.Clone(), true
			}
		}
	}
	return SitePreset{}, false
}

// SortPresets orders presets with built-in popular sites first and custom sites alphabetically.
func SortPresets(list []SitePreset) {
	builtinRank := make(map[string]int, len(builtinCatalog))
	for i, p := range builtinCatalog {
		builtinRank[p.ID] = i
	}
	sort.SliceStable(list, func(i, j int) bool {
		ri, oki := builtinRank[list[i].ID]
		rj, okj := builtinRank[list[j].ID]
		if oki && okj {
			return ri < rj
		}
		if oki != okj {
			return oki
		}
		return list[i].ID < list[j].ID
	})
}

// TemplateYAML returns a documented starter template seeded into data/site-configs/_template.yaml.
func TemplateYAML() string {
	return `# Hexgate 自定义 PT 站点配置模板
# 复制本文件并重命名为 <site_id>.yaml 放在 data/site-configs/ 目录下即可生效。
# 若 site_id 与内置预设相同，则会热覆盖内置配置；若为新 site_id，会自动出现在前端站点目录中。

id: example_pt
name: Example PT
driver: nexusphp              # 可选: nexusphp | mteam_api
auth_type: cookie             # 可选: cookie | apikey
base_url: https://example-pt.org
domains:
  - example-pt.org
  - www.example-pt.org
timezone: Asia/Shanghai
min_interval_sec: 3.0
hr_seed_hours: 0              # 站点 H&R 考核做种小时数（0 表示未知/无全局固定值）
inactivity_days: 60           # 站点未封存连续不登录清理红线天数（用于保活提醒倒计时）
keepalive_mode: web_visit     # 可选: web_visit（低频带 Cookie 访问网页） | manual_only（仅人工登录提醒）
keepalive_path: /index.php    # 低频网页保活访问路径
# checkin:                    # 可选：标准无验证码签到配置（需在实例中显式开启自动签到才会生效）
#   supported: true
#   method: GET
#   path: /attendance.php
#   risk_note: "标准 NexusPHP 签到"

# NexusPHP 搜索与下载路径（多数站保持默认即可）
search_path: /torrents.php
search_param: search
search_area_key: search_area
title_area_val: "0"
imdb_area_val: "4"
douban_area_val: "5"
download_path: /download.php?id=%s
rss_path: /torrentrss.php
# auto_rss_disabled: false    # 少数需要专属签名 RSS 的站点可设为 true，改用手动填写 rss_url
# announcement_confirm:       # 可选：自定义魔改站点的强制公告确认接口（默认会自动识别常见无验证码表单与 AJAX）
#   method: POST
#   path: /index.php
#   body:
#     do: confirm-news

# 分类 ID 映射（可选，用于辅助识别电影/剧集/纪录片/动漫）
categories:
  movie: [401]
  tv: [402, 403]
  documentary: [404]
  anime: [405]

# HTML 解析启发式选择器（按需覆盖）
selectors:
  table_class: torrents
  title_link_hint: details.php
  download_hint: download.php
  free_classes: [pro_free, pro_free2up, free, 2xfree]
  half_classes: [pro_50pctdown, pro_50pctdown2up, 50%, halfdown]
  hr_classes: [hitandrun, hit_run, hr, h_r]
  hr_text_hints: ["h&r", "hit and run", "hit&run"]
`
}
