package playbackstate

import (
	"strings"
	"sync"
	"time"
)

type leaseKey struct {
	accountName string
	sourceKey   string
	clientIP    string
	userAgent   string
}

type sourceLeaseKey struct {
	sourceKey string
	clientIP  string
	userAgent string
}

type sourceBucket struct {
	maxExp   time.Time
	accounts map[string]time.Time
}

type accountBucket struct {
	maxExp  time.Time
	sources map[sourceLeaseKey]time.Time
}

const (
	sweepEveryMarks    = 256
	sweepMinInterval   = 30 * time.Second
	sweepSizeThreshold = 1024
)

type leaseStore struct {
	mu        sync.RWMutex
	byKey     map[leaseKey]time.Time
	bySource  map[sourceLeaseKey]*sourceBucket
	byAccount map[string]*accountBucket
	markOps   uint64
	lastSweep time.Time
}

var store = leaseStore{
	byKey:     make(map[leaseKey]time.Time),
	bySource:  make(map[sourceLeaseKey]*sourceBucket),
	byAccount: make(map[string]*accountBucket),
}

func Mark(accountName, sourceKey, clientIP, userAgent string, ttl time.Duration) {
	accountName = strings.TrimSpace(accountName)
	sourceKey = strings.TrimSpace(sourceKey)
	if accountName == "" || sourceKey == "" || ttl <= 0 {
		return
	}
	clientIP = strings.TrimSpace(clientIP)
	userAgent = strings.TrimSpace(userAgent)

	now := time.Now()
	exp := now.Add(ttl)
	k := leaseKey{
		accountName: accountName,
		sourceKey:   sourceKey,
		clientIP:    clientIP,
		userAgent:   userAgent,
	}
	sk := sourceLeaseKey{
		sourceKey: sourceKey,
		clientIP:  clientIP,
		userAgent: userAgent,
	}

	store.mu.Lock()
	store.byKey[k] = exp

	sb := store.bySource[sk]
	if sb == nil {
		sb = &sourceBucket{
			maxExp:   exp,
			accounts: map[string]time.Time{accountName: exp},
		}
		store.bySource[sk] = sb
	} else {
		oldExp, existed := sb.accounts[accountName]
		sb.accounts[accountName] = exp
		if exp.After(sb.maxExp) {
			sb.maxExp = exp
		} else if existed && oldExp.Equal(sb.maxExp) && exp.Before(oldExp) {
			recomputeSourceMax(sb)
		}
	}

	ab := store.byAccount[accountName]
	if ab == nil {
		ab = &accountBucket{
			maxExp:  exp,
			sources: map[sourceLeaseKey]time.Time{sk: exp},
		}
		store.byAccount[accountName] = ab
	} else {
		oldExp, existed := ab.sources[sk]
		ab.sources[sk] = exp
		if exp.After(ab.maxExp) {
			ab.maxExp = exp
		} else if existed && oldExp.Equal(ab.maxExp) && exp.Before(oldExp) {
			recomputeAccountMax(ab)
		}
	}

	store.markOps++
	if (store.markOps%sweepEveryMarks == 0 && now.Sub(store.lastSweep) >= sweepMinInterval) ||
		(len(store.byKey) > sweepSizeThreshold && now.Sub(store.lastSweep) >= sweepMinInterval) {
		store.sweepExpiredLocked(now)
	}
	store.mu.Unlock()
}

func HasLease(accountName, sourceKey, clientIP, userAgent string) bool {
	k := leaseKey{
		accountName: strings.TrimSpace(accountName),
		sourceKey:   strings.TrimSpace(sourceKey),
		clientIP:    strings.TrimSpace(clientIP),
		userAgent:   strings.TrimSpace(userAgent),
	}
	if k.accountName == "" || k.sourceKey == "" {
		return false
	}
	now := time.Now()
	store.mu.RLock()
	exp, ok := store.byKey[k]
	store.mu.RUnlock()
	return ok && now.Before(exp)
}

func HasLeaseForSource(sourceKey, clientIP, userAgent string) bool {
	sk := sourceLeaseKey{
		sourceKey: strings.TrimSpace(sourceKey),
		clientIP:  strings.TrimSpace(clientIP),
		userAgent: strings.TrimSpace(userAgent),
	}
	if sk.sourceKey == "" {
		return false
	}
	now := time.Now()
	store.mu.RLock()
	sb := store.bySource[sk]
	active := sb != nil && now.Before(sb.maxExp)
	store.mu.RUnlock()
	return active
}

func HasActiveAccount(accountName string) bool {
	accountName = strings.TrimSpace(accountName)
	if accountName == "" {
		return false
	}
	now := time.Now()
	store.mu.RLock()
	ab := store.byAccount[accountName]
	active := ab != nil && now.Before(ab.maxExp)
	store.mu.RUnlock()
	return active
}

func ResetForTest() {
	store.mu.Lock()
	store.byKey = make(map[leaseKey]time.Time)
	store.bySource = make(map[sourceLeaseKey]*sourceBucket)
	store.byAccount = make(map[string]*accountBucket)
	store.markOps = 0
	store.lastSweep = time.Time{}
	store.mu.Unlock()
}

func (s *leaseStore) sweepExpiredLocked(now time.Time) {
	s.lastSweep = now
	for k, exp := range s.byKey {
		if !now.Before(exp) {
			delete(s.byKey, k)
		}
	}
	for sk, sb := range s.bySource {
		if !now.Before(sb.maxExp) {
			delete(s.bySource, sk)
			continue
		}
		for acc, exp := range sb.accounts {
			if !now.Before(exp) {
				delete(sb.accounts, acc)
			}
		}
		if len(sb.accounts) == 0 {
			delete(s.bySource, sk)
		}
	}
	for acc, ab := range s.byAccount {
		if !now.Before(ab.maxExp) {
			delete(s.byAccount, acc)
			continue
		}
		for sk, exp := range ab.sources {
			if !now.Before(exp) {
				delete(ab.sources, sk)
			}
		}
		if len(ab.sources) == 0 {
			delete(s.byAccount, acc)
		}
	}
}

func recomputeSourceMax(sb *sourceBucket) {
	var maxExp time.Time
	for _, exp := range sb.accounts {
		if exp.After(maxExp) {
			maxExp = exp
		}
	}
	sb.maxExp = maxExp
}

func recomputeAccountMax(ab *accountBucket) {
	var maxExp time.Time
	for _, exp := range ab.sources {
		if exp.After(maxExp) {
			maxExp = exp
		}
	}
	ab.maxExp = maxExp
}
