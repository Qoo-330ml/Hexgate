package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	defaultEntitlementsCacheTTL = 60 * time.Second
	entitlementsErrorBackoffTTL = 2 * time.Minute
)

var errEntitlementsUnsupported = errors.New("entitlements endpoint unsupported")

type portalEntitlementsGrowth struct {
	SigninDays       int    `json:"signin_days"`
	ContributionXP   int    `json:"contribution_xp"`
	ShareCount       int    `json:"share_count"`
	BountyCount      int    `json:"bounty_count"`
	ContributionDays int    `json:"contribution_days"`
	AgeDays          int    `json:"age_days"`
	XP               int    `json:"xp"`
	Elder            bool   `json:"elder"`
	Level            int    `json:"level"`
	Name             string `json:"name"`
}

// portalEntitlementsQuota mirrors benefits / remaining from /api/portal/me/entitlements.
// Note: negative values (< 0) indicate unlimited quota on m.dian115.com.
type portalEntitlementsQuota struct {
	APIDaily        int `json:"api_daily"`
	APIMinute       int `json:"api_minute"`
	UnlockDaily     int `json:"unlock_daily"`
	BigPackageDaily int `json:"big_package_daily"`
}

type portalEntitlementsUsage struct {
	Date              string `json:"date"`
	APICalls          int    `json:"api_calls"`
	Unlocks           int    `json:"unlocks"`
	BigPackageUnlocks int    `json:"big_package_unlocks"`
}

type portalEntitlements struct {
	Growth              portalEntitlementsGrowth `json:"growth"`
	Membership          string                   `json:"membership"`
	Benefits            portalEntitlementsQuota  `json:"benefits"`
	Usage               portalEntitlementsUsage  `json:"usage"`
	Remaining           portalEntitlementsQuota  `json:"remaining"`
	Permissions         []string                 `json:"permissions"`
	CanApplySDK         bool                     `json:"can_apply_sdk"`
	SDKApplyBlockReason string                   `json:"sdk_apply_block_reason"`
	PolicyVersion       int                      `json:"policy_version"`
	ResetsAt            string                   `json:"resets_at"`
}

type portalEntitlementsResponse struct {
	Code         string              `json:"code"`
	Msg          string              `json:"msg"`
	Entitlements *portalEntitlements `json:"entitlements"`
}

// unlockRejectedError wraps a server-side unlock rejection that definitely did not charge points,
// so the account pool may safely fail over to another eligible account.
type unlockRejectedError struct {
	Err                error
	Code               string
	FailoverSafe       bool
	DailyLimitHit      bool
	BigPackageLimitHit bool
	CooldownHit        bool
	PointsInsufficient bool
}

func (e *unlockRejectedError) Error() string {
	if e == nil || e.Err == nil {
		return "颠影解锁被拒绝"
	}
	return e.Err.Error()
}

func (e *unlockRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func cloneEntitlements(src *portalEntitlements) *portalEntitlements {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.Permissions) > 0 {
		cp.Permissions = append([]string(nil), src.Permissions...)
	}
	return &cp
}

func (e *portalEntitlements) toMap() map[string]any {
	if e == nil {
		return nil
	}
	return map[string]any{
		"membership":                  e.Membership,
		"membership_label":            membershipLabel(e.Membership),
		"level":                       e.Growth.Level,
		"level_name":                  e.Growth.Name,
		"xp":                          e.Growth.XP,
		"elder":                       e.Growth.Elder,
		"signin_days":                 e.Growth.SigninDays,
		"age_days":                    e.Growth.AgeDays,
		"date":                        e.Usage.Date,
		"resets_at":                   e.ResetsAt,
		"unlock_daily_limit":          e.Benefits.UnlockDaily,
		"unlock_daily_used":           e.Usage.Unlocks,
		"unlock_daily_remaining":      e.Remaining.UnlockDaily,
		"big_package_daily_limit":     e.Benefits.BigPackageDaily,
		"big_package_daily_used":      e.Usage.BigPackageUnlocks,
		"big_package_daily_remaining": e.Remaining.BigPackageDaily,
		"api_daily_limit":             e.Benefits.APIDaily,
		"api_daily_used":              e.Usage.APICalls,
		"api_daily_remaining":         e.Remaining.APIDaily,
		"api_minute_limit":            e.Benefits.APIMinute,
	}
}

func membershipLabel(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "permanent":
		return "永久会员"
	case "member":
		return "限期会员"
	default:
		return "成长等级"
	}
}

func formatQuotaVal(v int) string {
	if v < 0 {
		return "不限"
	}
	return fmt.Sprintf("%d", v)
}

func (c *dian115Client) GetEntitlements(ctx context.Context, force bool) (*portalEntitlements, error) {
	now := c.now()
	today := shanghaiDateKey(now)
	ttl := c.entitlementsCacheTTL
	if ttl <= 0 {
		ttl = defaultEntitlementsCacheTTL
	}
	if !force {
		c.entitlementsMu.Lock()
		if c.entitlementsCache != nil && now.Sub(c.entitlementsCachedAt) < ttl && (c.entitlementsCache.Usage.Date == "" || c.entitlementsCache.Usage.Date == today) {
			cp := cloneEntitlements(c.entitlementsCache)
			c.entitlementsMu.Unlock()
			return cp, nil
		}
		c.entitlementsMu.Unlock()
	}

	status, body, _, err := c.signedRequestRaw(ctx, http.MethodGet, "/api/portal/me/entitlements", "/me", nil, true)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		return nil, errEntitlementsUnsupported
	}
	var out portalEntitlementsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 /api/portal/me/entitlements 失败: %v", err)
	}
	if status < 200 || status >= 300 || (out.Code != "" && out.Code != "ok") || out.Entitlements == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "获取颠影每日额度失败 (HTTP %d): %s", status, firstNonEmpty(out.Msg, out.Code))
	}

	ent := cloneEntitlements(out.Entitlements)
	if ent.Usage.Date == "" {
		ent.Usage.Date = today
	}
	c.setCachedEntitlements(ent, c.now())
	return cloneEntitlements(ent), nil
}

// maybeSyncEntitlements refreshes entitlements when stale/missing, swallowing unsupported or transient
// errors with backoff so unlock execution never hard-fails on an auxiliary quota query.
func (c *dian115Client) maybeSyncEntitlements(ctx context.Context) *portalEntitlements {
	now := c.now()
	today := shanghaiDateKey(now)
	ttl := c.entitlementsCacheTTL
	if ttl <= 0 {
		ttl = defaultEntitlementsCacheTTL
	}

	c.entitlementsMu.Lock()
	if c.entitlementsCache != nil && now.Sub(c.entitlementsCachedAt) < ttl && (c.entitlementsCache.Usage.Date == "" || c.entitlementsCache.Usage.Date == today) {
		cp := cloneEntitlements(c.entitlementsCache)
		c.entitlementsMu.Unlock()
		return cp
	}
	if !c.entitlementsErrUntil.IsZero() && now.Before(c.entitlementsErrUntil) {
		cp := cloneEntitlements(c.entitlementsCache)
		c.entitlementsMu.Unlock()
		return cp
	}
	c.entitlementsMu.Unlock()

	if !c.hasAuthMaterial() || c.inRiskCooldown(now) {
		return nil
	}
	ent, err := c.GetEntitlements(ctx, true)
	if err != nil {
		c.entitlementsMu.Lock()
		c.entitlementsErrUntil = c.now().Add(entitlementsErrorBackoffTTL)
		c.entitlementsMu.Unlock()
		return nil
	}
	return ent
}

func (c *dian115Client) setCachedEntitlements(ent *portalEntitlements, now time.Time) {
	if ent == nil {
		return
	}
	today := shanghaiDateKey(now)
	c.entitlementsMu.Lock()
	c.entitlementsCache = cloneEntitlements(ent)
	c.entitlementsCachedAt = now
	c.entitlementsErrUntil = time.Time{}
	if ent.Usage.Date == "" || ent.Usage.Date == today {
		if ent.Benefits.UnlockDaily >= 0 && ent.Remaining.UnlockDaily <= 0 {
			c.dailyUnlockExhaustedDate = today
		} else if c.dailyUnlockExhaustedDate == today && (ent.Benefits.UnlockDaily < 0 || ent.Remaining.UnlockDaily > 0) {
			c.dailyUnlockExhaustedDate = ""
		}
		if ent.Benefits.BigPackageDaily >= 0 && ent.Remaining.BigPackageDaily <= 0 {
			c.bigPackageExhaustedDate = today
		} else if c.bigPackageExhaustedDate == today && (ent.Benefits.BigPackageDaily < 0 || ent.Remaining.BigPackageDaily > 0) {
			c.bigPackageExhaustedDate = ""
		}
	}
	c.entitlementsMu.Unlock()
}

func (c *dian115Client) getCachedEntitlements(now time.Time) (*portalEntitlements, bool) {
	today := shanghaiDateKey(now)
	c.entitlementsMu.Lock()
	defer c.entitlementsMu.Unlock()
	if c.entitlementsCache == nil {
		return nil, false
	}
	if c.entitlementsCache.Usage.Date != "" && c.entitlementsCache.Usage.Date != today {
		return nil, false
	}
	return cloneEntitlements(c.entitlementsCache), true
}

func (c *dian115Client) recordUnlockUsage(now time.Time, isBigPackage bool, already bool) {
	if already {
		return
	}
	today := shanghaiDateKey(now)
	c.entitlementsMu.Lock()
	defer c.entitlementsMu.Unlock()
	if c.entitlementsCache == nil {
		return
	}
	if c.entitlementsCache.Usage.Date != "" && c.entitlementsCache.Usage.Date != today {
		c.entitlementsCache = nil
		return
	}
	c.entitlementsCache.Usage.Unlocks++
	if c.entitlementsCache.Benefits.UnlockDaily >= 0 && c.entitlementsCache.Remaining.UnlockDaily > 0 {
		c.entitlementsCache.Remaining.UnlockDaily--
		if c.entitlementsCache.Remaining.UnlockDaily <= 0 {
			c.entitlementsCache.Remaining.UnlockDaily = 0
			c.dailyUnlockExhaustedDate = today
		}
	}
	if isBigPackage {
		c.entitlementsCache.Usage.BigPackageUnlocks++
		if c.entitlementsCache.Benefits.BigPackageDaily >= 0 && c.entitlementsCache.Remaining.BigPackageDaily > 0 {
			c.entitlementsCache.Remaining.BigPackageDaily--
			if c.entitlementsCache.Remaining.BigPackageDaily <= 0 {
				c.entitlementsCache.Remaining.BigPackageDaily = 0
				c.bigPackageExhaustedDate = today
			}
		}
	}
}

func (c *dian115Client) markDailyUnlockExhausted(now time.Time, isBigPackage bool) {
	today := shanghaiDateKey(now)
	c.entitlementsMu.Lock()
	defer c.entitlementsMu.Unlock()
	if isBigPackage {
		c.bigPackageExhaustedDate = today
		if c.entitlementsCache != nil && (c.entitlementsCache.Usage.Date == "" || c.entitlementsCache.Usage.Date == today) {
			if c.entitlementsCache.Benefits.BigPackageDaily >= 0 {
				c.entitlementsCache.Remaining.BigPackageDaily = 0
			}
		}
		return
	}
	c.dailyUnlockExhaustedDate = today
	if c.entitlementsCache != nil && (c.entitlementsCache.Usage.Date == "" || c.entitlementsCache.Usage.Date == today) {
		if c.entitlementsCache.Benefits.UnlockDaily >= 0 {
			c.entitlementsCache.Remaining.UnlockDaily = 0
		}
	}
}

// checkDailyUnlockQuota inspects cached quota & exhaustion markers for an unlock candidate.
// Returns (allowed, reason, effectiveRemaining, usedCount, hasQuota).
// effectiveRemaining < 0 means unlimited.
func (c *dian115Client) checkDailyUnlockQuota(now time.Time, isBigPackage bool, reserve int, enforceReserve bool) (allowed bool, reason string, effectiveRemaining int, usedCount int, hasQuota bool) {
	today := shanghaiDateKey(now)
	c.entitlementsMu.Lock()
	defer c.entitlementsMu.Unlock()

	if c.dailyUnlockExhaustedDate == today {
		return false, "今日解锁次数已达上限", 0, 0, true
	}
	if isBigPackage && c.bigPackageExhaustedDate == today {
		return false, "今日大包解锁次数已达上限", 0, 0, true
	}
	ent := c.entitlementsCache
	if ent == nil || (ent.Usage.Date != "" && ent.Usage.Date != today) {
		return true, "", 0, 0, false
	}

	unlockLimit := ent.Benefits.UnlockDaily
	unlockRem := ent.Remaining.UnlockDaily
	if unlockLimit >= 0 && unlockRem <= 0 {
		return false, fmt.Sprintf("今日解锁已达上限（%d/%d）", ent.Usage.Unlocks, unlockLimit), 0, ent.Usage.Unlocks, true
	}
	if enforceReserve && reserve > 0 && unlockLimit >= 0 && unlockRem <= reserve {
		return false, fmt.Sprintf("今日剩余解锁 %d 次，已触发每日预留保护（保留 %d 次）", unlockRem, reserve), unlockRem, ent.Usage.Unlocks, true
	}

	if isBigPackage {
		bpLimit := ent.Benefits.BigPackageDaily
		bpRem := ent.Remaining.BigPackageDaily
		if bpLimit >= 0 && bpRem <= 0 {
			return false, fmt.Sprintf("今日大包额度已耗尽（%d/%d）", ent.Usage.BigPackageUnlocks, bpLimit), 0, ent.Usage.BigPackageUnlocks, true
		}
		effRem := bpRem
		if bpLimit < 0 {
			effRem = unlockRem
		} else if unlockLimit >= 0 && unlockRem < effRem {
			effRem = unlockRem
		}
		return true, "", effRem, ent.Usage.BigPackageUnlocks, true
	}

	effRem := unlockRem
	if unlockLimit < 0 {
		effRem = -1
	}
	return true, "", effRem, ent.Usage.Unlocks, true
}
