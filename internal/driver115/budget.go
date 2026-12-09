package driver115

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultDailyBudget 是单账号默认的每日 115 API 请求预算（借鉴 MovieClaw cloud-storage.md §8）。
	DefaultDailyBudget = 8000
	// BackgroundBudgetCutoffRatio 表示后台任务消耗到每日预算的 70% 时自动让路，余量留给播放取链。
	BackgroundBudgetCutoffRatio = 0.70
)

var (
	// ErrDailyBudgetExceeded 表示账号当日后台请求预算已耗尽（保留余量给播放取链）。
	ErrDailyBudgetExceeded = errors.New("115 账号今日后台请求预算已达上限，已自动留给播放取链")
	// ErrRateLimitCooldown 表示账号近期触发 405/限流，后台请求处于冷却保护期。
	ErrRateLimitCooldown = errors.New("115 账号触发风控限流冷却期，后台请求已暂停")
)

var cooldownDurations = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
}

// BudgetSnapshot 描述单账号当前的请求预算与风控冷却状态。
type BudgetSnapshot struct {
	AccountName       string    `json:"account_name"`
	Date              string    `json:"date"`
	Used              int       `json:"used"`
	DailyBudget       int       `json:"daily_budget"`
	BackgroundLimit   int       `json:"background_limit"`
	CooldownUntil     time.Time `json:"cooldown_until,omitempty"`
	RateLimitStrikes  int       `json:"rate_limit_strikes"`
	BackgroundBlocked bool      `json:"background_blocked"`
}

type accountBudgetState struct {
	mu               sync.Mutex
	accountName      string
	dateKey          string
	used             int
	dailyBudget      int
	cooldownUntil    time.Time
	lastRateLimitAt  time.Time
	rateLimitStrikes int
	now              func() time.Time
}

var sharedAccountBudgets = struct {
	sync.Mutex
	items map[string]*accountBudgetState
}{
	items: make(map[string]*accountBudgetState),
}

func getOrCreateAccountBudget(accountName string) *accountBudgetState {
	accountName = strings.TrimSpace(accountName)
	if accountName == "" {
		accountName = "_default"
	}
	sharedAccountBudgets.Lock()
	defer sharedAccountBudgets.Unlock()
	if state := sharedAccountBudgets.items[accountName]; state != nil {
		return state
	}
	state := &accountBudgetState{
		accountName: accountName,
		dailyBudget: DefaultDailyBudget,
		now:         time.Now,
	}
	sharedAccountBudgets.items[accountName] = state
	return state
}

// SetAccountDailyBudget 配置指定 115 账号的每日请求预算（<=0 时恢复默认 8000）。
func SetAccountDailyBudget(accountName string, budget int) {
	state := getOrCreateAccountBudget(accountName)
	state.mu.Lock()
	defer state.mu.Unlock()
	if budget <= 0 {
		state.dailyBudget = DefaultDailyBudget
	} else {
		state.dailyBudget = budget
	}
}

// RecordAccountRateLimited 在收到 HTTP 405 / 429 或 115 频率风控错误时触发指数冷却。
func RecordAccountRateLimited(accountName string) time.Duration {
	if strings.TrimSpace(accountName) == "" {
		return 0
	}
	return getOrCreateAccountBudget(accountName).recordRateLimit()
}

// GetAccountBudgetSnapshot 返回指定账号当前的预算与冷却快照。
func GetAccountBudgetSnapshot(accountName string) BudgetSnapshot {
	return getOrCreateAccountBudget(accountName).snapshot()
}

// ListAccountBudgetSnapshots 返回所有已记录账号的预算快照。
func ListAccountBudgetSnapshots() []BudgetSnapshot {
	sharedAccountBudgets.Lock()
	states := make([]*accountBudgetState, 0, len(sharedAccountBudgets.items))
	for _, st := range sharedAccountBudgets.items {
		states = append(states, st)
	}
	sharedAccountBudgets.Unlock()

	out := make([]BudgetSnapshot, 0, len(states))
	for _, st := range states {
		out = append(out, st.snapshot())
	}
	return out
}

func (s *accountBudgetState) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *accountBudgetState) rolloverLocked(now time.Time) {
	today := now.Format("2006-01-02")
	if s.dateKey != today {
		s.dateKey = today
		s.used = 0
		if !s.cooldownUntil.IsZero() && !now.Before(s.cooldownUntil) {
			s.rateLimitStrikes = 0
			s.cooldownUntil = time.Time{}
		}
	}
	// 如果距离上次限流已过去 2 小时以上且不在冷却期，重置连续惩罚计数。
	if s.rateLimitStrikes > 0 && !s.lastRateLimitAt.IsZero() && now.Sub(s.lastRateLimitAt) > 2*time.Hour && !now.Before(s.cooldownUntil) {
		s.rateLimitStrikes = 0
		s.cooldownUntil = time.Time{}
	}
}

func (s *accountBudgetState) backgroundLimitLocked() int {
	budget := s.dailyBudget
	if budget <= 0 {
		budget = DefaultDailyBudget
	}
	limit := int(float64(budget) * BackgroundBudgetCutoffRatio)
	if limit < 1 {
		limit = 1
	}
	return limit
}

// acquire 检查并扣减一次 115 API 调用配额。
// priority=true（播放取链）不受 70% 后台水位和冷却期阻断，确保用户看片不受影响。
func (s *accountBudgetState) acquire(priority bool) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.currentTime()
	s.rolloverLocked(now)

	if !priority {
		if !s.cooldownUntil.IsZero() && now.Before(s.cooldownUntil) {
			remaining := s.cooldownUntil.Sub(now).Round(time.Second)
			return fmt.Errorf("%w（约 %s 后恢复）", ErrRateLimitCooldown, remaining)
		}
		bgLimit := s.backgroundLimitLocked()
		if s.used >= bgLimit {
			return fmt.Errorf("%w（%d/%d）", ErrDailyBudgetExceeded, s.used, s.dailyBudget)
		}
	}
	s.used++
	return nil
}

func (s *accountBudgetState) recordRateLimit() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.currentTime()
	s.rolloverLocked(now)

	idx := s.rateLimitStrikes
	if idx >= len(cooldownDurations) {
		idx = len(cooldownDurations) - 1
	}
	d := cooldownDurations[idx]
	s.rateLimitStrikes++
	s.lastRateLimitAt = now
	s.cooldownUntil = now.Add(d)
	return d
}

func (s *accountBudgetState) snapshot() BudgetSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.currentTime()
	s.rolloverLocked(now)
	bgLimit := s.backgroundLimitLocked()
	inCooldown := !s.cooldownUntil.IsZero() && now.Before(s.cooldownUntil)
	return BudgetSnapshot{
		AccountName:       s.accountName,
		Date:              s.dateKey,
		Used:              s.used,
		DailyBudget:       s.dailyBudget,
		BackgroundLimit:   bgLimit,
		CooldownUntil:     s.cooldownUntil,
		RateLimitStrikes:  s.rateLimitStrikes,
		BackgroundBlocked: inCooldown || s.used >= bgLimit,
	}
}
