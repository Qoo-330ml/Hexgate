package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/cookiesync"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

const (
	ptKeepaliveStateVersion       = 1
	ptKeepaliveErrorAlertCooldown = 24 * time.Hour
	ptKeepaliveDueAlertCooldown   = 72 * time.Hour
	ptKeepaliveOverdueCooldown    = 24 * time.Hour
)

type ptKeepaliveStateFile struct {
	Version   int                              `json:"version"`
	UpdatedAt string                           `json:"updated_at"`
	Sites     map[string]*ptKeepaliveSiteState `json:"sites"`
}

type ptKeepaliveSiteState struct {
	InstanceID           string `json:"instance_id"`
	SiteID               string `json:"site_id,omitempty"`
	FirstSeenAt          string `json:"first_seen_at,omitempty"`
	LastKeepaliveAt      string `json:"last_keepalive_at,omitempty"`
	LastKeepaliveStatus  string `json:"last_keepalive_status,omitempty"`
	LastKeepaliveMessage string `json:"last_keepalive_message,omitempty"`
	NextKeepaliveAt      string `json:"next_keepalive_at,omitempty"`

	LastCheckinAt      string `json:"last_checkin_at,omitempty"`
	LastCheckinDate    string `json:"last_checkin_date,omitempty"`
	LastCheckinStatus  string `json:"last_checkin_status,omitempty"`
	LastCheckinMessage string `json:"last_checkin_message,omitempty"`
	CheckinStreak      int    `json:"checkin_streak,omitempty"`
	LastPointsDelta    int    `json:"last_points_delta,omitempty"`
	NextCheckinAt      string `json:"next_checkin_at,omitempty"`

	LastManualLoginAt   string `json:"last_manual_login_at,omitempty"`
	LastCookieUpdatedAt string `json:"last_cookie_updated_at,omitempty"`
	LastAlertAt         string `json:"last_alert_at,omitempty"`
	LastAlertKind       string `json:"last_alert_kind,omitempty"`
}

type ptKeepalivePolicy struct {
	Preset                *ptcatalog.SitePreset
	SiteID                string
	SiteName              string
	KeepaliveMode         string // "web_visit" | "manual_only"
	KeepalivePath         string
	KeepaliveEnabled      bool
	KeepaliveIntervalDays int
	AutoCheckin           bool
	CheckinSupported      bool
	CheckinRiskNote       string
	InactivityDays        int
	ManualLoginRemindDays int
}

type ptKeepaliveSiteView struct {
	InstanceID            string `json:"instance_id"`
	InstanceName          string `json:"instance_name"`
	SiteID                string `json:"site_id"`
	SiteName              string `json:"site_name"`
	BaseURL               string `json:"base_url"`
	Enabled               bool   `json:"enabled"`
	HasCookie             bool   `json:"has_cookie"`
	KeepaliveMode         string `json:"keepalive_mode"`
	KeepalivePath         string `json:"keepalive_path,omitempty"`
	KeepaliveEnabled      bool   `json:"keepalive_enabled"`
	KeepaliveIntervalDays int    `json:"keepalive_interval_days"`
	AutoCheckin           bool   `json:"auto_checkin"`
	CheckinSupported      bool   `json:"checkin_supported"`
	CheckinRiskNote       string `json:"checkin_risk_note,omitempty"`
	InactivityDays        int    `json:"inactivity_days"`
	ManualLoginRemindDays int    `json:"manual_login_remind_days"`

	Health               string `json:"health"` // ok | manual_due | overdue | cookie_expired | challenge | no_cookie | unrecorded | warning | disabled
	HealthReason         string `json:"health_reason,omitempty"`
	DaysSinceActive      *int   `json:"days_since_active,omitempty"`
	DaysUntilInactivity  *int   `json:"days_until_inactivity,omitempty"`
	DaysSinceManualLogin *int   `json:"days_since_manual_login,omitempty"`

	LastKeepaliveAt      string `json:"last_keepalive_at,omitempty"`
	LastKeepaliveStatus  string `json:"last_keepalive_status,omitempty"`
	LastKeepaliveMessage string `json:"last_keepalive_message,omitempty"`
	NextKeepaliveAt      string `json:"next_keepalive_at,omitempty"`

	LastCheckinAt      string `json:"last_checkin_at,omitempty"`
	LastCheckinDate    string `json:"last_checkin_date,omitempty"`
	LastCheckinStatus  string `json:"last_checkin_status,omitempty"`
	LastCheckinMessage string `json:"last_checkin_message,omitempty"`
	CheckinStreak      int    `json:"checkin_streak,omitempty"`
	LastPointsDelta    int    `json:"last_points_delta,omitempty"`
	NextCheckinAt      string `json:"next_checkin_at,omitempty"`

	LastManualLoginAt   string `json:"last_manual_login_at,omitempty"`
	LastCookieUpdatedAt string `json:"last_cookie_updated_at,omitempty"`
}

type ptKeepaliveSummary struct {
	Total              int `json:"total"`
	Enabled            int `json:"enabled"`
	OK                 int `json:"ok"`
	NeedAttention      int `json:"need_attention"`
	ExpiredOrChallenge int `json:"expired_or_challenge"`
	ManualOnly         int `json:"manual_only"`
	AutoCheckinEnabled int `json:"auto_checkin_enabled"`
}

type ptKeepaliveStatusPayload struct {
	Summary ptKeepaliveSummary    `json:"summary"`
	Items   []ptKeepaliveSiteView `json:"items"`
}

type ptKeepaliveRunResult struct {
	OK               bool                `json:"ok"`
	Message          string              `json:"message"`
	KeepaliveRan     bool                `json:"keepalive_ran,omitempty"`
	KeepaliveStatus  string              `json:"keepalive_status,omitempty"`
	KeepaliveMessage string              `json:"keepalive_message,omitempty"`
	CheckinRan       bool                `json:"checkin_ran,omitempty"`
	CheckinStatus    string              `json:"checkin_status,omitempty"`
	CheckinMessage   string              `json:"checkin_message,omitempty"`
	Item             ptKeepaliveSiteView `json:"item"`
}

var (
	ptKeepaliveStateMu  sync.Mutex
	ptKeepaliveRunMu    sync.Mutex
	ptKeepaliveNowFn    = time.Now
	ptKeepaliveNotifyFn = sendNotificationForEvent
)

func ptKeepaliveStatePath() string {
	return filepath.Join(ptDataDir(), "pt_keepalive_state.json")
}

func loadPTKeepaliveStateLocked() *ptKeepaliveStateFile {
	path := ptKeepaliveStatePath()
	state := &ptKeepaliveStateFile{
		Version: ptKeepaliveStateVersion,
		Sites:   map[string]*ptKeepaliveSiteState{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	if err := json.Unmarshal(raw, state); err != nil {
		return &ptKeepaliveStateFile{
			Version: ptKeepaliveStateVersion,
			Sites:   map[string]*ptKeepaliveSiteState{},
		}
	}
	if state.Sites == nil {
		state.Sites = map[string]*ptKeepaliveSiteState{}
	}
	if state.Version == 0 {
		state.Version = ptKeepaliveStateVersion
	}
	return state
}

func savePTKeepaliveStateLocked(state *ptKeepaliveStateFile) error {
	if state == nil {
		return nil
	}
	state.Version = ptKeepaliveStateVersion
	state.UpdatedAt = ptKeepaliveNowFn().UTC().Format(time.RFC3339)
	if state.Sites == nil {
		state.Sites = map[string]*ptKeepaliveSiteState{}
	}
	path := ptKeepaliveStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func ensureSiteStateLocked(state *ptKeepaliveStateFile, instanceID, siteID string, now time.Time) *ptKeepaliveSiteState {
	rec, ok := state.Sites[instanceID]
	if !ok || rec == nil {
		rec = &ptKeepaliveSiteState{
			InstanceID:  instanceID,
			SiteID:      siteID,
			FirstSeenAt: now.UTC().Format(time.RFC3339),
		}
		state.Sites[instanceID] = rec
	}
	if rec.InstanceID == "" {
		rec.InstanceID = instanceID
	}
	if siteID != "" {
		rec.SiteID = siteID
	}
	if rec.FirstSeenAt == "" {
		rec.FirstSeenAt = now.UTC().Format(time.RFC3339)
	}
	return rec
}

func ptKeepaliveRandInt(maxExclusive int) int {
	if maxExclusive <= 1 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(maxExclusive)))
	if err != nil {
		return maxExclusive / 2
	}
	return int(n.Int64())
}

// scheduleNextKeepaliveAt computes the next randomized daytime keepalive run
// to avoid fixed-second automated traffic patterns.
func scheduleNextKeepaliveAt(now time.Time, intervalDays int) time.Time {
	if intervalDays < 1 {
		intervalDays = 1
	}
	if intervalDays > 30 {
		intervalDays = 30
	}
	loc := shanghaiLocation()
	localNow := now.In(loc)
	// Base interval plus +/- 180 minutes random jitter.
	jitterMin := ptKeepaliveRandInt(361) - 180
	candidate := localNow.Add(time.Duration(intervalDays)*24*time.Hour + time.Duration(jitterMin)*time.Minute)
	// Keep within natural daytime hours (08:30 - 22:30 Asia/Shanghai).
	minuteOfDay := candidate.Hour()*60 + candidate.Minute()
	if minuteOfDay < 8*60+30 || minuteOfDay > 22*60+30 {
		targetHour := 9 + ptKeepaliveRandInt(12) // 09:00 - 20:59
		targetMin := ptKeepaliveRandInt(60)
		targetSec := ptKeepaliveRandInt(60)
		adjusted := time.Date(candidate.Year(), candidate.Month(), candidate.Day(), targetHour, targetMin, targetSec, 0, loc)
		if !adjusted.After(localNow.Add(6 * time.Hour)) {
			adjusted = adjusted.Add(24 * time.Hour)
		}
		candidate = adjusted
	}
	minNext := localNow.Add(6 * time.Hour)
	if candidate.Before(minNext) {
		candidate = minNext.Add(time.Duration(ptKeepaliveRandInt(120)) * time.Minute)
	}
	return candidate.UTC()
}

// scheduleNextCheckinAt computes a randomized morning check-in time (08:30 - 11:45 Asia/Shanghai)
// on the next calendar day (or today if currently before 08:30 and sameDayIfEarly is true).
func scheduleNextCheckinAt(now time.Time, sameDayIfEarly bool) time.Time {
	loc := shanghaiLocation()
	localNow := now.In(loc)
	targetDay := localNow
	if !sameDayIfEarly || localNow.Hour()*60+localNow.Minute() >= 8*60+30 {
		targetDay = localNow.AddDate(0, 0, 1)
	}
	offsetMin := ptKeepaliveRandInt(196) // 0..195 min from 08:30 -> 08:30..11:45
	sec := ptKeepaliveRandInt(60)
	base := time.Date(targetDay.Year(), targetDay.Month(), targetDay.Day(), 8, 30, sec, 0, loc)
	return base.Add(time.Duration(offsetMin) * time.Minute).UTC()
}

func extraBoolDefault(extra map[string]any, key string, def bool) bool {
	if len(extra) == 0 {
		return def
	}
	raw, exists := extra[key]
	if !exists || raw == nil {
		return def
	}
	return pluginExtraBool(extra, key)
}

func extraIntDefault(extra map[string]any, key string, def int) int {
	if len(extra) == 0 {
		return def
	}
	raw, exists := extra[key]
	if !exists || raw == nil {
		return def
	}
	switch v := raw.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" {
			return def
		}
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
		return def
	}
}

func resolvePTKeepalivePolicy(inst gcfg.PluginInstance, catalog []ptcatalog.SitePreset) ptKeepalivePolicy {
	sid := instanceSiteID(inst)
	var matched *ptcatalog.SitePreset
	for i := range catalog {
		p := &catalog[i]
		if sid != "" && (p.ID == sid || (p.ID == "mteam" && sid == "m-team")) {
			matched = p
			break
		}
	}
	if matched == nil {
		if host := ptcatalog.NormalizeHost(inst.BaseURL); host != "" {
			if p, ok := ptcatalog.MatchPresetByHost(catalog, host); ok {
				cp := p
				matched = &cp
			}
		}
	}

	policy := ptKeepalivePolicy{
		Preset:           matched,
		SiteID:           sid,
		SiteName:         strings.TrimSpace(inst.Name),
		KeepaliveMode:    ptcatalog.KeepaliveModeWebVisit,
		KeepalivePath:    "/index.php",
		InactivityDays:   60,
		CheckinSupported: false,
	}

	if matched != nil {
		if policy.SiteID == "" {
			policy.SiteID = matched.ID
		}
		if policy.SiteName == "" {
			policy.SiteName = matched.Name
		}
		policy.KeepaliveMode = matched.EffectiveKeepaliveMode()
		policy.KeepalivePath = matched.EffectiveKeepalivePath()
		policy.InactivityDays = matched.EffectiveInactivityDays()
		policy.CheckinSupported = matched.SupportsCheckin()
		if matched.Checkin != nil {
			policy.CheckinRiskNote = strings.TrimSpace(matched.Checkin.RiskNote)
		}
	} else {
		if instanceDriver(inst) == ptcatalog.DriverMTeamAPI || policy.SiteID == "mteam" || policy.SiteID == "m-team" {
			policy.KeepaliveMode = ptcatalog.KeepaliveModeManualOnly
			policy.InactivityDays = 40
			policy.CheckinRiskNote = "M-Team 使用 API-Key 且严禁脚本保活，仅建议浏览器定期手动登录"
		} else {
			policy.CheckinRiskNote = "自定义 PT 站点默认仅启用低频网页保活，未内置自动签到规则"
		}
	}

	// Strict safety invariant: API-key / mteam_api instances are always manual_only.
	if instanceDriver(inst) == ptcatalog.DriverMTeamAPI {
		policy.KeepaliveMode = ptcatalog.KeepaliveModeManualOnly
		policy.CheckinSupported = false
	}

	if customInactivity := extraIntDefault(inst.Extra, "inactivity_days", 0); customInactivity > 0 {
		if customInactivity < 7 {
			customInactivity = 7
		}
		if customInactivity > 365 {
			customInactivity = 365
		}
		policy.InactivityDays = customInactivity
	}

	intervalDays := extraIntDefault(inst.Extra, "keepalive_interval_days", 2)
	if intervalDays < 1 {
		intervalDays = 1
	}
	if intervalDays > 30 {
		intervalDays = 30
	}
	policy.KeepaliveIntervalDays = intervalDays

	defaultRemind := 25
	if policy.InactivityDays <= 30 {
		defaultRemind = policy.InactivityDays - 7
		if defaultRemind < 5 {
			defaultRemind = 5
		}
	}
	remindDays := extraIntDefault(inst.Extra, "manual_login_remind_days", defaultRemind)
	if remindDays < 5 {
		remindDays = 5
	}
	maxRemind := policy.InactivityDays - 3
	if maxRemind < 5 {
		maxRemind = 5
	}
	if remindDays > maxRemind {
		remindDays = maxRemind
	}
	policy.ManualLoginRemindDays = remindDays

	if policy.KeepaliveMode == ptcatalog.KeepaliveModeManualOnly {
		policy.KeepaliveEnabled = false
		policy.AutoCheckin = false
		policy.KeepalivePath = ""
		if policy.CheckinRiskNote == "" {
			policy.CheckinRiskNote = "该站点仅支持人工登录提醒，不执行脚本保活或签到"
		}
	} else {
		policy.KeepaliveEnabled = extraBoolDefault(inst.Extra, "keepalive_enabled", true)
		policy.AutoCheckin = policy.CheckinSupported && extraBoolDefault(inst.Extra, "auto_checkin", false)
		if !policy.CheckinSupported && policy.CheckinRiskNote == "" {
			policy.CheckinRiskNote = "该站点不支持标准无验证码签到，仅建议使用网页保活"
		}
	}

	if policy.SiteName == "" {
		policy.SiteName = inst.ID
	}
	return policy
}

func parseRFC3339Time(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func daysSinceTime(now, ts time.Time) *int {
	if ts.IsZero() {
		return nil
	}
	d := int(now.Sub(ts).Hours() / 24)
	if d < 0 {
		d = 0
	}
	return &d
}

func buildPTKeepaliveSiteView(inst gcfg.PluginInstance, policy ptKeepalivePolicy, rec *ptKeepaliveSiteState, now time.Time) ptKeepaliveSiteView {
	name := strings.TrimSpace(inst.Name)
	if name == "" {
		name = policy.SiteName
	}
	view := ptKeepaliveSiteView{
		InstanceID:            inst.ID,
		InstanceName:          name,
		SiteID:                policy.SiteID,
		SiteName:              policy.SiteName,
		BaseURL:               strings.TrimSpace(inst.BaseURL),
		Enabled:               inst.Enabled,
		HasCookie:             strings.TrimSpace(inst.Token) != "",
		KeepaliveMode:         policy.KeepaliveMode,
		KeepalivePath:         policy.KeepalivePath,
		KeepaliveEnabled:      policy.KeepaliveEnabled,
		KeepaliveIntervalDays: policy.KeepaliveIntervalDays,
		AutoCheckin:           policy.AutoCheckin,
		CheckinSupported:      policy.CheckinSupported,
		CheckinRiskNote:       policy.CheckinRiskNote,
		InactivityDays:        policy.InactivityDays,
		ManualLoginRemindDays: policy.ManualLoginRemindDays,
	}

	if rec != nil {
		view.LastKeepaliveAt = rec.LastKeepaliveAt
		view.LastKeepaliveStatus = rec.LastKeepaliveStatus
		view.LastKeepaliveMessage = rec.LastKeepaliveMessage
		view.NextKeepaliveAt = rec.NextKeepaliveAt
		view.LastCheckinAt = rec.LastCheckinAt
		view.LastCheckinDate = rec.LastCheckinDate
		view.LastCheckinStatus = rec.LastCheckinStatus
		view.LastCheckinMessage = rec.LastCheckinMessage
		view.CheckinStreak = rec.CheckinStreak
		view.LastPointsDelta = rec.LastPointsDelta
		view.NextCheckinAt = rec.NextCheckinAt
		view.LastManualLoginAt = rec.LastManualLoginAt
		view.LastCookieUpdatedAt = rec.LastCookieUpdatedAt
	}

	manualTS := parseRFC3339Time(view.LastManualLoginAt)
	view.DaysSinceManualLogin = daysSinceTime(now, manualTS)

	var activeTS time.Time
	if policy.KeepaliveMode == ptcatalog.KeepaliveModeManualOnly {
		activeTS = manualTS
	} else {
		candidates := []time.Time{manualTS, parseRFC3339Time(view.LastCookieUpdatedAt)}
		if view.LastKeepaliveStatus == "ok" {
			candidates = append(candidates, parseRFC3339Time(view.LastKeepaliveAt))
		}
		if view.LastCheckinStatus == "ok" || view.LastCheckinStatus == "already_signed" {
			candidates = append(candidates, parseRFC3339Time(view.LastCheckinAt))
		}
		for _, ts := range candidates {
			if ts.After(activeTS) {
				activeTS = ts
			}
		}
	}

	if !activeTS.IsZero() {
		days := daysSinceTime(now, activeTS)
		view.DaysSinceActive = days
		until := policy.InactivityDays - *days
		view.DaysUntilInactivity = &until
	}

	// Determine health status and human-readable reason.
	if !inst.Enabled {
		view.Health = "disabled"
		view.HealthReason = "该 PT 实例已禁用"
		return view
	}

	if view.LastKeepaliveStatus == "cookie_expired" || view.LastCheckinStatus == "cookie_expired" {
		view.Health = "cookie_expired"
		view.HealthReason = "Cookie 已失效，需重新在浏览器登录并同步 Cookie"
		return view
	}

	if view.LastKeepaliveStatus == "challenge" || view.LastCheckinStatus == "challenge" {
		view.Health = "challenge"
		view.HealthReason = "触发验证码或 Cloudflare 防护，需手动打开浏览器处理"
		return view
	}

	if policy.KeepaliveMode == ptcatalog.KeepaliveModeWebVisit && !view.HasCookie {
		view.Health = "no_cookie"
		view.HealthReason = "未配置 Cookie，无法执行网页保活"
		return view
	}

	if policy.KeepaliveMode == ptcatalog.KeepaliveModeManualOnly {
		if manualTS.IsZero() {
			view.Health = "unrecorded"
			view.HealthReason = fmt.Sprintf("尚未记录浏览器手动登录时间（建议每 %d 天登录一次并打卡）", policy.ManualLoginRemindDays)
			return view
		}
		days := *view.DaysSinceManualLogin
		overdueThreshold := policy.InactivityDays - 5
		if overdueThreshold < policy.ManualLoginRemindDays {
			overdueThreshold = policy.ManualLoginRemindDays
		}
		if days >= overdueThreshold {
			view.Health = "overdue"
			view.HealthReason = fmt.Sprintf("距上次手动登录已 %d 天，临近 %d 天不活跃删号红线", days, policy.InactivityDays)
			return view
		}
		if days >= policy.ManualLoginRemindDays {
			view.Health = "manual_due"
			view.HealthReason = fmt.Sprintf("距上次手动登录已 %d 天，建议近期使用浏览器登录一次", days)
			return view
		}
		view.Health = "ok"
		view.HealthReason = fmt.Sprintf("距上次手动登录 %d 天，距 %d 天红线还剩 %d 天", days, policy.InactivityDays, policy.InactivityDays-days)
		return view
	}

	// web_visit mode
	if view.DaysSinceActive != nil {
		days := *view.DaysSinceActive
		overdueThreshold := policy.InactivityDays - 5
		if overdueThreshold < policy.ManualLoginRemindDays {
			overdueThreshold = policy.ManualLoginRemindDays
		}
		if days >= overdueThreshold {
			view.Health = "overdue"
			view.HealthReason = fmt.Sprintf("已 %d 天未检测到有效保活或登录，临近 %d 天不活跃红线", days, policy.InactivityDays)
			return view
		}
		if !policy.KeepaliveEnabled && days >= policy.ManualLoginRemindDays {
			view.Health = "manual_due"
			view.HealthReason = fmt.Sprintf("已关闭自动保活且 %d 天未登录，建议手动打开站点", days)
			return view
		}
	}

	if view.LastKeepaliveStatus == "announcement_pending" || view.LastKeepaliveStatus == "error" || view.LastKeepaliveStatus == "rate_limited" {
		view.Health = "warning"
		view.HealthReason = firstNonEmpty(view.LastKeepaliveMessage, "最近一次网页保活未成功")
		return view
	}

	if !policy.KeepaliveEnabled {
		if view.DaysSinceActive == nil {
			view.Health = "unrecorded"
			view.HealthReason = "已关闭自动保活，且尚未记录手动登录时间"
			return view
		}
		view.Health = "ok"
		view.HealthReason = "已关闭自动保活，按手动登录倒计时追踪"
		return view
	}

	view.Health = "ok"
	if view.LastKeepaliveAt == "" {
		view.HealthReason = fmt.Sprintf("已开启网页保活（每 %d 天随机访问），等待首次巡检", policy.KeepaliveIntervalDays)
	} else {
		view.HealthReason = "网页保活正常"
	}
	return view
}

func buildPTKeepaliveStatusPayload(cfg *gcfg.Config, now time.Time) ptKeepaliveStatusPayload {
	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	ptKeepaliveStateMu.Lock()
	state := loadPTKeepaliveStateLocked()
	dirty := false
	items := make([]ptKeepaliveSiteView, 0)
	if cfg != nil {
		for _, inst := range cfg.Plugins.Instances {
			if gcfg.NormalizePluginStorageType(inst.Type) != "pt" {
				continue
			}
			policy := resolvePTKeepalivePolicy(inst, catalog)
			rec, exists := state.Sites[inst.ID]
			if !exists {
				rec = ensureSiteStateLocked(state, inst.ID, policy.SiteID, now)
				dirty = true
			}
			view := buildPTKeepaliveSiteView(inst, policy, rec, now)
			items = append(items, view)
		}
	}
	if dirty {
		_ = savePTKeepaliveStateLocked(state)
	}
	ptKeepaliveStateMu.Unlock()

	sort.SliceStable(items, func(i, j int) bool {
		pi := keepaliveHealthSortPriority(items[i].Health)
		pj := keepaliveHealthSortPriority(items[j].Health)
		if pi != pj {
			return pi < pj
		}
		return strings.ToLower(items[i].InstanceName) < strings.ToLower(items[j].InstanceName)
	})

	summary := ptKeepaliveSummary{Total: len(items)}
	for _, it := range items {
		if it.Enabled {
			summary.Enabled++
		}
		if it.KeepaliveMode == ptcatalog.KeepaliveModeManualOnly {
			summary.ManualOnly++
		}
		if it.AutoCheckin {
			summary.AutoCheckinEnabled++
		}
		switch it.Health {
		case "ok":
			summary.OK++
		case "cookie_expired", "challenge":
			summary.ExpiredOrChallenge++
			summary.NeedAttention++
		case "overdue", "manual_due", "no_cookie", "unrecorded", "warning":
			summary.NeedAttention++
		}
	}
	return ptKeepaliveStatusPayload{
		Summary: summary,
		Items:   items,
	}
}

func keepaliveHealthSortPriority(health string) int {
	switch health {
	case "cookie_expired":
		return 0
	case "challenge":
		return 1
	case "overdue":
		return 2
	case "manual_due":
		return 3
	case "no_cookie", "warning":
		return 4
	case "unrecorded":
		return 5
	case "ok":
		return 6
	default:
		return 7
	}
}

func maybeEmitPTKeepaliveAlert(rec *ptKeepaliveSiteState, view ptKeepaliveSiteView, now time.Time) {
	if rec == nil || !view.Enabled {
		return
	}
	var alertKind, title, content string
	var cooldown time.Duration

	switch view.Health {
	case "cookie_expired":
		alertKind = "cookie_expired"
		cooldown = ptKeepaliveErrorAlertCooldown
		title = fmt.Sprintf("⚠️ PT 站点 Cookie 失效 · %s", view.InstanceName)
		content = fmt.Sprintf("站点 %s 网页保活检测到登录态已失效，请在浏览器重新登录并同步 Cookie（CookieCloud 或浏览器插件）。", view.InstanceName)
	case "challenge":
		alertKind = "challenge"
		cooldown = ptKeepaliveErrorAlertCooldown
		title = fmt.Sprintf("🛡️ PT 站点触发人机验证 · %s", view.InstanceName)
		content = fmt.Sprintf("站点 %s 遇到验证码或 Cloudflare 防护，Hexgate 已自动中止脚本访问，请手动在浏览器打开站点完成验证。", view.InstanceName)
	case "overdue":
		alertKind = "overdue"
		cooldown = ptKeepaliveOverdueCooldown
		title = fmt.Sprintf("🚨 PT 账号临近不活跃红线 · %s", view.InstanceName)
		content = fmt.Sprintf("站点 %s %s。请尽快使用浏览器打开站点登录，并在 Hexgate 点击「已登录打卡」。", view.InstanceName, view.HealthReason)
	case "manual_due":
		alertKind = "manual_due"
		cooldown = ptKeepaliveDueAlertCooldown
		title = fmt.Sprintf("⏰ PT 账号手动登录提醒 · %s", view.InstanceName)
		content = fmt.Sprintf("站点 %s %s。请使用浏览器打开站点登录，并在 Hexgate 点击「已登录打卡」重置倒计时。", view.InstanceName, view.HealthReason)
	default:
		return
	}

	if rec.LastAlertKind == alertKind {
		if prev := parseRFC3339Time(rec.LastAlertAt); !prev.IsZero() && now.Sub(prev) < cooldown {
			return
		}
	}

	rec.LastAlertKind = alertKind
	rec.LastAlertAt = now.UTC().Format(time.RFC3339)

	if store != nil {
		hexlog.New("warn", "subscription", "pt.keepalive_alert").
			Narrative("%s：%s", title, content).
			Group("PT 保活", hexlog.F("站点", view.InstanceName), hexlog.F("状态", alertKind)).
			Emit(store)
	}
	if ptKeepaliveNotifyFn != nil {
		ptKeepaliveNotifyFn("subscription", notification.Message{
			Title:   title,
			Content: content,
			Link:    view.BaseURL,
		})
	}
}

func applyKeepaliveRespToState(rec *ptKeepaliveSiteState, policy ptKeepalivePolicy, resp *vfsplugin.ActionResponse, err error, now time.Time) (status, message string, ok bool) {
	rec.LastKeepaliveAt = now.UTC().Format(time.RFC3339)
	if err != nil {
		rec.LastKeepaliveStatus = "error"
		rec.LastKeepaliveMessage = err.Error()
		rec.NextKeepaliveAt = now.Add(6 * time.Hour).UTC().Format(time.RFC3339)
		return "error", err.Error(), false
	}
	if resp == nil {
		rec.LastKeepaliveStatus = "error"
		rec.LastKeepaliveMessage = "插件未返回保活结果"
		rec.NextKeepaliveAt = now.Add(6 * time.Hour).UTC().Format(time.RFC3339)
		return "error", rec.LastKeepaliveMessage, false
	}
	status = pluginExtraString(resp.Data, "status")
	if status == "" {
		if resp.OK {
			status = "ok"
		} else {
			status = "error"
		}
	}
	message = strings.TrimSpace(resp.Message)
	rec.LastKeepaliveStatus = status
	rec.LastKeepaliveMessage = message
	if status == "ok" {
		rec.NextKeepaliveAt = scheduleNextKeepaliveAt(now, policy.KeepaliveIntervalDays).Format(time.RFC3339)
		if rec.LastAlertKind == "cookie_expired" || rec.LastAlertKind == "challenge" || rec.LastAlertKind == "overdue" || rec.LastAlertKind == "manual_due" {
			rec.LastAlertKind = ""
			rec.LastAlertAt = ""
		}
		return status, message, true
	}
	if status == "manual_only" {
		rec.NextKeepaliveAt = ""
		return status, message, true
	}
	// On error/challenge/cookie_expired, back off for at least 12h so we never hammer the site.
	rec.NextKeepaliveAt = now.Add(12 * time.Hour).UTC().Format(time.RFC3339)
	return status, message, false
}

func applyCheckinRespToState(rec *ptKeepaliveSiteState, resp *vfsplugin.ActionResponse, err error, now time.Time) (status, message string, ok bool) {
	today := now.In(shanghaiLocation()).Format("2006-01-02")
	rec.LastCheckinAt = now.UTC().Format(time.RFC3339)
	if err != nil {
		rec.LastCheckinStatus = "error"
		rec.LastCheckinMessage = err.Error()
		rec.NextCheckinAt = now.Add(6 * time.Hour).UTC().Format(time.RFC3339)
		return "error", err.Error(), false
	}
	if resp == nil {
		rec.LastCheckinStatus = "error"
		rec.LastCheckinMessage = "插件未返回签到结果"
		rec.NextCheckinAt = now.Add(6 * time.Hour).UTC().Format(time.RFC3339)
		return "error", rec.LastCheckinMessage, false
	}
	status = pluginExtraString(resp.Data, "status")
	if status == "" {
		if resp.OK {
			status = "ok"
		} else {
			status = "error"
		}
	}
	message = strings.TrimSpace(resp.Message)
	rec.LastCheckinStatus = status
	rec.LastCheckinMessage = message
	if pts := actionDataInt(resp.Data, "points_delta"); pts > 0 {
		rec.LastPointsDelta = pts
	}
	if streak := actionDataInt(resp.Data, "consecutive_signin"); streak > 0 {
		rec.CheckinStreak = streak
	}
	if status == "ok" || status == "already_signed" {
		rec.LastCheckinDate = today
		rec.NextCheckinAt = scheduleNextCheckinAt(now, false).Format(time.RFC3339)
		// Successful check-in proves cookie is valid.
		if rec.LastKeepaliveStatus == "cookie_expired" || rec.LastKeepaliveStatus == "challenge" {
			rec.LastKeepaliveStatus = "ok"
			rec.LastKeepaliveAt = now.UTC().Format(time.RFC3339)
			rec.LastKeepaliveMessage = "签到成功，登录态有效"
		}
		if rec.LastAlertKind == "cookie_expired" || rec.LastAlertKind == "challenge" {
			rec.LastAlertKind = ""
			rec.LastAlertAt = ""
		}
		return status, message, true
	}
	rec.NextCheckinAt = scheduleNextCheckinAt(now, false).Format(time.RFC3339)
	return status, message, false
}

func runPTKeepaliveForInstance(
	ctx context.Context,
	cfg *gcfg.Config,
	inst gcfg.PluginInstance,
	mode string, // "keepalive" | "checkin" | "auto"
	trigger string,
	execFn pluginScheduledActionExecutor,
) ptKeepaliveRunResult {
	if execFn == nil {
		execFn = executePluginScheduledActionViaRPC
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "auto"
	}

	now := ptKeepaliveNowFn()
	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	policy := resolvePTKeepalivePolicy(inst, catalog)
	sysProxy := ""
	if cfg != nil {
		sysProxy = cfg.System.Proxy
	}

	res := ptKeepaliveRunResult{OK: true}
	var messages []string

	doKeepalive := mode == "keepalive" || (mode == "auto" && policy.KeepaliveMode == ptcatalog.KeepaliveModeWebVisit && policy.KeepaliveEnabled)
	doCheckin := mode == "checkin" || (mode == "auto" && policy.AutoCheckin && policy.CheckinSupported)

	if mode == "keepalive" && policy.KeepaliveMode == ptcatalog.KeepaliveModeManualOnly {
		ptKeepaliveStateMu.Lock()
		state := loadPTKeepaliveStateLocked()
		rec := ensureSiteStateLocked(state, inst.ID, policy.SiteID, now)
		view := buildPTKeepaliveSiteView(inst, policy, rec, now)
		_ = savePTKeepaliveStateLocked(state)
		ptKeepaliveStateMu.Unlock()
		return ptKeepaliveRunResult{
			OK:               true,
			Message:          fmt.Sprintf("站点 %s 为仅人工登录模式，已跳过自动脚本保活；请在浏览器手动登录后点击「已登录打卡」", view.InstanceName),
			KeepaliveStatus:  "manual_only",
			KeepaliveMessage: view.HealthReason,
			Item:             view,
		}
	}

	if mode == "checkin" && !policy.CheckinSupported {
		ptKeepaliveStateMu.Lock()
		state := loadPTKeepaliveStateLocked()
		rec := ensureSiteStateLocked(state, inst.ID, policy.SiteID, now)
		view := buildPTKeepaliveSiteView(inst, policy, rec, now)
		_ = savePTKeepaliveStateLocked(state)
		ptKeepaliveStateMu.Unlock()
		return ptKeepaliveRunResult{
			OK:             false,
			Message:        fmt.Sprintf("站点 %s 不支持自动签到：%s", view.InstanceName, policy.CheckinRiskNote),
			CheckinStatus:  "unsupported",
			CheckinMessage: policy.CheckinRiskNote,
			Item:           view,
		}
	}

	var keepaliveResp *vfsplugin.ActionResponse
	var keepaliveErr error
	if doKeepalive {
		instCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		keepaliveResp, keepaliveErr = execFn(instCtx, "pt", inst, "keepalive", sysProxy, nil)
		cancel()
		res.KeepaliveRan = true
	}

	// If keepalive failed with cookie_expired or challenge, skip check-in to avoid redundant bad requests.
	if doCheckin && res.KeepaliveRan {
		st := ""
		if keepaliveResp != nil {
			st = pluginExtraString(keepaliveResp.Data, "status")
		}
		if keepaliveErr != nil || st == "cookie_expired" || st == "challenge" || st == "no_cookie" {
			doCheckin = false
		}
	}

	var checkinResp *vfsplugin.ActionResponse
	var checkinErr error
	if doCheckin {
		instCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		checkinResp, checkinErr = execFn(instCtx, "pt", inst, "checkin", sysProxy, nil)
		cancel()
		res.CheckinRan = true
	}

	ptKeepaliveStateMu.Lock()
	state := loadPTKeepaliveStateLocked()
	rec := ensureSiteStateLocked(state, inst.ID, policy.SiteID, now)

	if res.KeepaliveRan {
		st, msg, ok := applyKeepaliveRespToState(rec, policy, keepaliveResp, keepaliveErr, now)
		res.KeepaliveStatus = st
		res.KeepaliveMessage = msg
		if !ok {
			res.OK = false
		}
		if msg != "" {
			messages = append(messages, msg)
		}
	}
	if res.CheckinRan {
		st, msg, ok := applyCheckinRespToState(rec, checkinResp, checkinErr, now)
		res.CheckinStatus = st
		res.CheckinMessage = msg
		if !ok {
			res.OK = false
		}
		if msg != "" {
			messages = append(messages, msg)
		}
	}

	view := buildPTKeepaliveSiteView(inst, policy, rec, now)
	maybeEmitPTKeepaliveAlert(rec, view, now)
	_ = savePTKeepaliveStateLocked(state)
	ptKeepaliveStateMu.Unlock()

	res.Item = view
	if len(messages) > 0 {
		res.Message = strings.Join(messages, "；")
	} else {
		res.Message = firstNonEmpty(view.HealthReason, "已完成巡检")
	}

	if store != nil && (res.KeepaliveRan || res.CheckinRan) {
		level := "info"
		if !res.OK {
			level = "warn"
		}
		hexlog.New(level, "subscription", "pt.keepalive_run").
			Narrative("PT 站点「%s」%s：%s", view.InstanceName, trigger, res.Message).
			Group("PT 保活", hexlog.F("站点", view.InstanceName), hexlog.F("模式", mode), hexlog.F("结果", res.Message)).
			Emit(store)
	}
	return res
}

func runPTKeepaliveTick(ctx context.Context, forceAll bool, includeCheckinOnForce bool, execFn pluginScheduledActionExecutor) (ptKeepaliveStatusPayload, int) {
	ptKeepaliveRunMu.Lock()
	defer ptKeepaliveRunMu.Unlock()

	cfg, err := gcfg.Load(configPath)
	if err != nil || cfg == nil {
		return ptKeepaliveStatusPayload{}, 0
	}
	if execFn == nil {
		execFn = executePluginScheduledActionViaRPC
	}

	now := ptKeepaliveNowFn()
	today := now.In(shanghaiLocation()).Format("2006-01-02")
	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	executed := 0

	for _, inst := range cfg.Plugins.Instances {
		if gcfg.NormalizePluginStorageType(inst.Type) != "pt" || !inst.Enabled {
			continue
		}
		policy := resolvePTKeepalivePolicy(inst, catalog)

		ptKeepaliveStateMu.Lock()
		state := loadPTKeepaliveStateLocked()
		rec := ensureSiteStateLocked(state, inst.ID, policy.SiteID, now)

		keepaliveDue := false
		checkinDue := false

		if policy.KeepaliveMode == ptcatalog.KeepaliveModeWebVisit && policy.KeepaliveEnabled && strings.TrimSpace(inst.Token) != "" {
			if forceAll {
				keepaliveDue = true
			} else {
				nextKA := parseRFC3339Time(rec.NextKeepaliveAt)
				if nextKA.IsZero() || !now.Before(nextKA) {
					keepaliveDue = true
				}
			}
		}

		if policy.KeepaliveMode == ptcatalog.KeepaliveModeWebVisit && policy.AutoCheckin && policy.CheckinSupported && strings.TrimSpace(inst.Token) != "" {
			if forceAll && includeCheckinOnForce && rec.LastCheckinDate != today {
				checkinDue = true
			} else if !forceAll && rec.LastCheckinDate != today {
				nextCK := parseRFC3339Time(rec.NextCheckinAt)
				if nextCK.IsZero() {
					// First time auto_checkin is seen: schedule a randomized daytime slot.
					locNow := now.In(shanghaiLocation())
					if locNow.Hour()*60+locNow.Minute() >= 8*60+30 {
						checkinDue = true
					} else {
						rec.NextCheckinAt = scheduleNextCheckinAt(now, true).Format(time.RFC3339)
						_ = savePTKeepaliveStateLocked(state)
					}
				} else if !now.Before(nextCK) {
					checkinDue = true
				}
			}
		}

		// Always evaluate manual login reminder alerts even when no HTTP run is due.
		if !keepaliveDue && !checkinDue {
			view := buildPTKeepaliveSiteView(inst, policy, rec, now)
			maybeEmitPTKeepaliveAlert(rec, view, now)
			_ = savePTKeepaliveStateLocked(state)
			ptKeepaliveStateMu.Unlock()
			continue
		}
		ptKeepaliveStateMu.Unlock()

		var mode string
		switch {
		case keepaliveDue && checkinDue:
			mode = "auto"
		case keepaliveDue:
			mode = "keepalive"
		default:
			mode = "checkin"
		}

		trigger := "定时保活巡检"
		if forceAll {
			trigger = "手动全量巡检"
		}
		runPTKeepaliveForInstance(ctx, cfg, inst, mode, trigger, execFn)
		executed++
	}

	return buildPTKeepaliveStatusPayload(cfg, ptKeepaliveNowFn()), executed
}

// onPTCookiesSynced updates keepalive tracking whenever CookieCloud or the
// browser extension refreshes cookies for PT instances.
func onPTCookiesSynced(instanceIDs []string) {
	if len(instanceIDs) == 0 {
		return
	}
	now := ptKeepaliveNowFn()
	ptKeepaliveStateMu.Lock()
	defer ptKeepaliveStateMu.Unlock()
	state := loadPTKeepaliveStateLocked()
	changed := false
	for _, id := range instanceIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		rec := ensureSiteStateLocked(state, id, "", now)
		rec.LastCookieUpdatedAt = now.UTC().Format(time.RFC3339)
		if rec.LastKeepaliveStatus == "cookie_expired" || rec.LastKeepaliveStatus == "no_cookie" {
			rec.LastKeepaliveStatus = ""
			rec.LastKeepaliveMessage = "已同步新 Cookie，等待下次保活验证"
			rec.NextKeepaliveAt = now.UTC().Format(time.RFC3339)
		}
		if rec.LastCheckinStatus == "cookie_expired" || rec.LastCheckinStatus == "no_cookie" {
			rec.LastCheckinStatus = ""
			rec.LastCheckinMessage = ""
		}
		if rec.LastAlertKind == "cookie_expired" {
			rec.LastAlertKind = ""
			rec.LastAlertAt = ""
		}
		changed = true
	}
	if changed {
		_ = savePTKeepaliveStateLocked(state)
	}
}

// recordPTDirectActionResult syncs keepalive/checkin state when triggered via
// the generic /api/plugins/pt/instances/:id/actions/:action endpoint.
func recordPTDirectActionResult(inst gcfg.PluginInstance, actionID string, resp *vfsplugin.ActionResponse, err error) {
	norm := strings.ToLower(strings.TrimSpace(actionID))
	if norm != "keepalive" && norm != "checkin" {
		return
	}
	now := ptKeepaliveNowFn()
	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	policy := resolvePTKeepalivePolicy(inst, catalog)

	ptKeepaliveStateMu.Lock()
	defer ptKeepaliveStateMu.Unlock()
	state := loadPTKeepaliveStateLocked()
	rec := ensureSiteStateLocked(state, inst.ID, policy.SiteID, now)
	if norm == "keepalive" {
		applyKeepaliveRespToState(rec, policy, resp, err, now)
	} else {
		applyCheckinRespToState(rec, resp, err, now)
	}
	view := buildPTKeepaliveSiteView(inst, policy, rec, now)
	maybeEmitPTKeepaliveAlert(rec, view, now)
	_ = savePTKeepaliveStateLocked(state)
}

func registerPTKeepaliveScheduler(cfg *gcfg.Config) {
	if cfg == nil || cronScheduler == nil {
		return
	}
	hasEnabledPT := false
	for _, inst := range cfg.Plugins.Instances {
		if gcfg.NormalizePluginStorageType(inst.Type) == "pt" && inst.Enabled {
			hasEnabledPT = true
			break
		}
	}
	if !hasEnabledPT {
		return
	}
	const spec = "@every 30m"
	id, err := cronScheduler.AddFunc(spec, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		_, executed := runPTKeepaliveTick(ctx, false, false, nil)
		if executed > 0 {
			logger.Infof("PT 保活定时巡检完成，本次执行 %d 个站点", executed)
		}
	})
	if err != nil {
		if store != nil {
			hexlog.New("error", "subscription", "cron.register_failed").
				Narrative("注册 PT 站点保活与提醒定时任务失败（计划：%s）", spec).
				Group("调度", hexlog.Mono("Cron", spec)).
				Error(err).
				Emit(store)
		}
		return
	}
	logger.Infof("已注册 PT 站点保活与提醒巡检任务，每 30 分钟检查到期站点（调度 #%d）", id)
	rememberScheduledTask(id, "PT 站点保活与提醒巡检")
}

func findPTInstanceByID(cfg *gcfg.Config, instanceID string) (gcfg.PluginInstance, bool) {
	if cfg == nil {
		return gcfg.PluginInstance{}, false
	}
	for _, inst := range cfg.Plugins.Instances {
		if gcfg.NormalizePluginStorageType(inst.Type) == "pt" && inst.ID == instanceID {
			return inst, true
		}
	}
	return gcfg.PluginInstance{}, false
}

// REST handlers under /api/pt/keepalive

func getPTKeepaliveStatusHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	payload := buildPTKeepaliveStatusPayload(cfg, ptKeepaliveNowFn())
	c.JSON(http.StatusOK, gin.H{"data": payload})
}

func runPTKeepaliveInstanceHandler(c *gin.Context) {
	instanceID := strings.TrimSpace(c.Param("instance_id"))
	if instanceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少站点实例 ID"})
		return
	}
	var req struct {
		Mode string `json:"mode"` // "keepalive" | "checkin" | "auto"
	}
	if err := bindOptionalJSON(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	inst, ok := findPTInstanceByID(cfg, instanceID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("未找到 PT 站点实例: %s", instanceID)})
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "keepalive"
	}
	if mode != "keepalive" && mode != "checkin" && mode != "auto" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mode 仅支持 keepalive / checkin / auto"})
		return
	}
	res := runPTKeepaliveForInstance(c.Request.Context(), cfg, inst, mode, "手动触发", nil)
	c.JSON(http.StatusOK, gin.H{"data": res})
}

func recordPTManualLoginHandler(c *gin.Context) {
	instanceID := strings.TrimSpace(c.Param("instance_id"))
	if instanceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少站点实例 ID"})
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	inst, ok := findPTInstanceByID(cfg, instanceID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("未找到 PT 站点实例: %s", instanceID)})
		return
	}
	now := ptKeepaliveNowFn()
	catalog := cookiesync.LoadSiteCatalog(ptDataDir())
	policy := resolvePTKeepalivePolicy(inst, catalog)

	ptKeepaliveStateMu.Lock()
	state := loadPTKeepaliveStateLocked()
	rec := ensureSiteStateLocked(state, inst.ID, policy.SiteID, now)
	rec.LastManualLoginAt = now.UTC().Format(time.RFC3339)
	if rec.LastAlertKind == "overdue" || rec.LastAlertKind == "manual_due" {
		rec.LastAlertKind = ""
		rec.LastAlertAt = ""
	}
	view := buildPTKeepaliveSiteView(inst, policy, rec, now)
	saveErr := savePTKeepaliveStateLocked(state)
	ptKeepaliveStateMu.Unlock()

	if saveErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": saveErr.Error()})
		return
	}
	msg := fmt.Sprintf("已记录站点「%s」手动登录时间，不活跃倒计时已重置（%d 天红线）", view.InstanceName, policy.InactivityDays)
	if store != nil {
		hexlog.New("info", "subscription", "pt.manual_login_recorded").
			Narrative("%s", msg).
			Group("PT 保活", hexlog.F("站点", view.InstanceName), hexlog.F("红线天数", fmt.Sprintf("%d 天", policy.InactivityDays))).
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"ok":      true,
			"message": msg,
			"item":    view,
		},
	})
}

func runPTKeepaliveAllHandler(c *gin.Context) {
	var req struct {
		IncludeCheckin bool `json:"include_checkin"`
	}
	if err := bindOptionalJSON(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	payload, executed := runPTKeepaliveTick(c.Request.Context(), true, req.IncludeCheckin, nil)
	msg := fmt.Sprintf("已完成 PT 站点巡检，本次执行 %d 个网页保活站点（正常 %d · 需关注 %d）", executed, payload.Summary.OK, payload.Summary.NeedAttention)
	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"ok":       true,
			"executed": executed,
			"message":  msg,
			"summary":  payload.Summary,
			"items":    payload.Items,
		},
	})
}
