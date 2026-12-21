package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// dian115AccountSpec is one account definition parsed from config.
type dian115AccountSpec struct {
	Email    string
	Password string
	Token    string // raw portal_token or full Cookie header
	Primary  bool
}

// dian115Account wraps a client with a stable key, display label and runtime load stats.
type dian115Account struct {
	Key       string
	Label     string
	Email     string
	IsPrimary bool
	Client    *dian115Client

	mu              sync.Mutex
	reservedUnlocks int
	lastAttemptAt   time.Time
	lastUnlockAt    time.Time
	lastError       string
}

func (a *dian115Account) runtimeStats() (reserved int, lastAttempt time.Time, lastError string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reservedUnlocks, a.lastAttemptAt, a.lastError
}

func (a *dian115Account) markSelected(now time.Time) {
	a.mu.Lock()
	a.reservedUnlocks++
	a.lastAttemptAt = now
	a.mu.Unlock()
}

func (a *dian115Account) finishSelection(success bool, err error, now time.Time) {
	a.mu.Lock()
	if a.reservedUnlocks > 0 {
		a.reservedUnlocks--
	}
	if success {
		a.lastUnlockAt = now
		a.lastError = ""
	} else if err != nil {
		a.lastError = err.Error()
	}
	a.mu.Unlock()
}

// parseExtraAccountLines parses the multi-account textarea.
// Each non-empty, non-comment line is: email|password or email|password|portal_token.
func parseExtraAccountLines(raw string) ([]dian115AccountSpec, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.ReplaceAll(normalized, "｜", "|")
	if strings.TrimSpace(normalized) == "" {
		return nil, nil
	}
	var specs []dian115AccountSpec
	for idx, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var parts []string
		switch {
		case strings.Contains(line, "|"):
			parts = strings.Split(line, "|")
		case strings.Contains(line, "\t"):
			parts = strings.Split(line, "\t")
		default:
			parts = []string{line}
		}
		if len(parts) < 2 {
			return nil, fmt.Errorf("第 %d 行格式无效（应为 邮箱|密码 或 邮箱|密码|Cookie）：%s", idx+1, line)
		}
		email := strings.TrimSpace(parts[0])
		password := strings.TrimSpace(parts[1])
		token := ""
		if len(parts) >= 3 {
			token = strings.TrimSpace(strings.Join(parts[2:], "|"))
		}
		if email == "" && token == "" {
			return nil, fmt.Errorf("第 %d 行缺少邮箱：%s", idx+1, line)
		}
		if password == "" && token == "" {
			return nil, fmt.Errorf("第 %d 行缺少密码或 Cookie：%s", idx+1, line)
		}
		specs = append(specs, dian115AccountSpec{
			Email:    email,
			Password: password,
			Token:    token,
		})
	}
	return specs, nil
}

func accountDedupKey(email, token string) string {
	normEmail := strings.ToLower(strings.TrimSpace(email))
	if normEmail != "" {
		return "email:" + normEmail
	}
	normToken := strings.TrimSpace(token)
	if normToken != "" {
		sum := sha256.Sum256([]byte(normToken))
		return "token:" + hex.EncodeToString(sum[:8])
	}
	return "empty"
}

func buildAccountKey(spec dian115AccountSpec, isPrimary bool, index int) string {
	normEmail := strings.ToLower(strings.TrimSpace(spec.Email))
	if normEmail != "" {
		return normEmail
	}
	if isPrimary {
		return "primary"
	}
	normToken := strings.TrimSpace(spec.Token)
	if normToken != "" {
		sum := sha256.Sum256([]byte(normToken))
		return "cookie-" + hex.EncodeToString(sum[:4])
	}
	return fmt.Sprintf("account-%d", index+1)
}

func buildAccountLabel(spec dian115AccountSpec, isPrimary bool, index int) string {
	if email := strings.TrimSpace(spec.Email); email != "" {
		return email
	}
	if isPrimary {
		return "主账号"
	}
	return fmt.Sprintf("账号 %d", index+1)
}

type dian115AccountPool struct {
	mu       sync.Mutex
	accounts []*dian115Account
	readRR   int
	unlockRR int
}

func newDian115AccountPool(accounts []*dian115Account) *dian115AccountPool {
	return &dian115AccountPool{accounts: accounts}
}

func (p *dian115AccountPool) all() []*dian115Account {
	if p == nil {
		return nil
	}
	return p.accounts
}

func (p *dian115AccountPool) count() int {
	if p == nil {
		return 0
	}
	return len(p.accounts)
}

func (p *dian115AccountPool) primary() *dian115Account {
	if p == nil || len(p.accounts) == 0 {
		return nil
	}
	for _, acc := range p.accounts {
		if acc.IsPrimary {
			return acc
		}
	}
	return p.accounts[0]
}

func (p *dian115AccountPool) find(filter string) (*dian115Account, bool) {
	if p == nil {
		return nil, false
	}
	want := strings.ToLower(strings.TrimSpace(filter))
	if want == "" {
		return nil, false
	}
	for idx, acc := range p.accounts {
		switch {
		case strings.ToLower(acc.Key) == want,
			strings.ToLower(acc.Email) == want,
			strings.ToLower(acc.Label) == want,
			strconv.Itoa(idx+1) == want:
			return acc, true
		}
	}
	return nil, false
}

// readOrder returns accounts to try for read-only API calls: primary first (keeps detail cache warm),
// then other healthy accounts in rotation. Accounts in risk cooldown are placed last.
func (p *dian115AccountPool) readOrder(now time.Time) []*dian115Account {
	if p == nil || len(p.accounts) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.accounts)
	primary := p.primary()
	ordered := make([]*dian115Account, 0, n)
	seen := make(map[*dian115Account]bool, n)
	if primary != nil && !primary.Client.inRiskCooldown(now) {
		ordered = append(ordered, primary)
		seen[primary] = true
	}
	start := p.readRR % n
	for off := 0; off < n; off++ {
		acc := p.accounts[(start+off)%n]
		if seen[acc] {
			continue
		}
		if acc.Client.inRiskCooldown(now) {
			continue
		}
		ordered = append(ordered, acc)
		seen[acc] = true
	}
	// If every account is cooling down, still return all of them so callers surface a real error.
	for _, acc := range p.accounts {
		if !seen[acc] {
			ordered = append(ordered, acc)
			seen[acc] = true
		}
	}
	return ordered
}

func (p *dian115AccountPool) bumpReadRR() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if n := len(p.accounts); n > 0 {
		p.readRR = (p.readRR + 1) % n
	}
	p.mu.Unlock()
}

type unlockSelectOptions struct {
	Cost                int
	EnforceReserve      bool
	MinPointsReserve    int
	IsBigPackage        bool
	DailyUnlockReserve  int
	EnforceDailyReserve bool
	ExcludeKeys         map[string]bool
	PreferredAccount    string
}

// selectForUnlock picks the least-used eligible account for an unlock request.
// Enforces per-account auth/cooldown/unlock-rate and (when enforceReserve) points reserve.
func (p *dian115AccountPool) selectForUnlock(now time.Time, cost int, enforceReserve bool, minReserve int, store *stateStore) (*dian115Account, []string) {
	return p.selectForUnlockWithOptions(now, unlockSelectOptions{
		Cost:             cost,
		EnforceReserve:   enforceReserve,
		MinPointsReserve: minReserve,
	}, store)
}

func (p *dian115AccountPool) selectForUnlockWithOptions(now time.Time, opts unlockSelectOptions, store *stateStore) (*dian115Account, []string) {
	if p == nil || len(p.accounts) == 0 {
		return nil, []string{"未配置可用账号"}
	}
	var preferred *dian115Account
	if pref := strings.TrimSpace(opts.PreferredAccount); pref != "" {
		acc, ok := p.find(pref)
		if !ok {
			return nil, []string{fmt.Sprintf("未找到指定账号 %q", pref)}
		}
		preferred = acc
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.accounts)
	start := p.unlockRR % n
	type candidate struct {
		acc          *dian115Account
		count        int
		hasQuota     bool
		effRemaining int // < 0 means unlimited
		lastAt       time.Time
		points       int
		hasPoints    bool
		solvent      bool
		order        int
	}
	candidates := make([]candidate, 0, n)
	reasons := make([]string, 0)
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		acc := p.accounts[idx]
		if acc == nil || acc.Client == nil {
			continue
		}
		if preferred != nil && acc != preferred {
			continue
		}
		if len(opts.ExcludeKeys) > 0 && opts.ExcludeKeys[acc.Key] {
			continue
		}
		label := acc.Label
		if label == "" {
			label = acc.Key
		}
		cli := acc.Client
		if !cli.hasAuthMaterial() {
			reasons = append(reasons, fmt.Sprintf("%s 未配置认证信息", label))
			continue
		}
		if cli.inRiskCooldown(now) {
			reasons = append(reasons, fmt.Sprintf("%s 处于风控冷却中", label))
			continue
		}
		if !cli.unlockReady(now) {
			reasons = append(reasons, fmt.Sprintf("%s 已达每分钟解锁频率上限", label))
			continue
		}
		quotaOK, quotaReason, effRem, quotaUsed, hasQuota := cli.checkDailyUnlockQuota(now, opts.IsBigPackage, opts.DailyUnlockReserve, opts.EnforceDailyReserve)
		if !quotaOK {
			reasons = append(reasons, fmt.Sprintf("%s %s", label, quotaReason))
			continue
		}
		points, hasPoints := cli.getLastKnownPoints()
		if opts.EnforceReserve && opts.Cost > 0 && hasPoints {
			if opts.MinPointsReserve > 0 && points-opts.Cost < opts.MinPointsReserve {
				reasons = append(reasons, fmt.Sprintf("%s 剩余约 %d 积分，解锁 %d 积分后将低于保底保留积分 %d", label, points, opts.Cost, opts.MinPointsReserve))
				continue
			}
			if opts.MinPointsReserve <= 0 && points < opts.Cost {
				reasons = append(reasons, fmt.Sprintf("%s 剩余约 %d 积分不足以支付本次解锁 %d 积分", label, points, opts.Cost))
				continue
			}
		}
		reserved, lastAt, _ := acc.runtimeStats()
		storeCount := 0
		if store != nil {
			storeCount = store.AccountTodayUnlocks(acc.Key, now)
		}
		usedCount := storeCount
		if hasQuota {
			if opts.IsBigPackage {
				usedCount = quotaUsed
			} else if quotaUsed > usedCount {
				usedCount = quotaUsed
			}
		}
		solvent := true
		if opts.Cost > 0 && hasPoints && points < opts.Cost {
			solvent = false
		}
		candidates = append(candidates, candidate{
			acc:          acc,
			count:        reserved + usedCount,
			hasQuota:     hasQuota,
			effRemaining: effRem,
			lastAt:       lastAt,
			points:       points,
			hasPoints:    hasPoints,
			solvent:      solvent,
			order:        off,
		})
	}
	if len(candidates) == 0 {
		return nil, reasons
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.solvent != b.solvent {
			return a.solvent
		}
		if a.count != b.count {
			return a.count < b.count
		}
		// Tie-breaker: prefer accounts with more remaining quota (unlimited < 0 ranks highest).
		if a.hasQuota && b.hasQuota && a.effRemaining != b.effRemaining {
			if a.effRemaining < 0 {
				return true
			}
			if b.effRemaining < 0 {
				return false
			}
			return a.effRemaining > b.effRemaining
		}
		if !a.lastAt.Equal(b.lastAt) {
			return a.lastAt.Before(b.lastAt)
		}
		// Prefer accounts with known/higher balance as a tie-breaker.
		if a.hasPoints != b.hasPoints {
			return a.hasPoints
		}
		if a.hasPoints && a.points != b.points {
			return a.points > b.points
		}
		return a.order < b.order
	})
	chosen := candidates[0]
	chosen.acc.markSelected(now)
	for idx, acc := range p.accounts {
		if acc == chosen.acc {
			p.unlockRR = (idx + 1) % n
			break
		}
	}
	return chosen.acc, nil
}

// describeUnavailable builds a compact human-readable reason list for UI/errors.
func describeUnavailable(reasons []string, maxItems int) string {
	if len(reasons) == 0 {
		return "没有可用账号"
	}
	if maxItems <= 0 {
		maxItems = 3
	}
	if len(reasons) > maxItems {
		return strings.Join(reasons[:maxItems], "；") + fmt.Sprintf(" 等 %d 项", len(reasons))
	}
	return strings.Join(reasons, "；")
}

func (i *dian115Instance) selectAccounts(params map[string]any) ([]*dian115Account, error) {
	all := i.pool.all()
	if len(all) == 0 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "未配置颠影账号")
	}
	filter := strings.TrimSpace(extraString(params, "account"))
	if filter == "" || strings.EqualFold(filter, "all") {
		return all, nil
	}
	if acc, ok := i.pool.find(filter); ok {
		return []*dian115Account{acc}, nil
	}
	keys := make([]string, 0, len(all))
	for _, acc := range all {
		keys = append(keys, firstNonEmpty(acc.Email, acc.Label, acc.Key))
	}
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "未找到指定账号 %q（可用账号：%s）", filter, strings.Join(keys, ", "))
}

func (i *dian115Instance) readClients(now time.Time) []*dian115Account {
	return i.pool.readOrder(now)
}
