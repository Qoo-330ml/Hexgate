package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// UnlockedShareRecord caches a resolved share link locally so the same share_id
// is never charged points twice across restarts or repeated searches.
type UnlockedShareRecord struct {
	ShareID         int64  `json:"share_id"`
	ResourceID      int64  `json:"resource_id,omitempty"`
	Account         string `json:"account,omitempty"`
	ShareKind       string `json:"share_kind,omitempty"`   // "115" | "offline"
	OfflineType     string `json:"offline_type,omitempty"` // "magnet" | "ed2k"
	URL             string `json:"url"`
	ReceiveCode     string `json:"receive_code,omitempty"`
	CostPoints      int    `json:"cost_points,omitempty"`
	AlreadyUnlocked bool   `json:"already_unlocked,omitempty"`
	UnlockedAt      int64  `json:"unlocked_at"`
}

type accountCheckinState struct {
	Date   string `json:"date,omitempty"`
	Result string `json:"result,omitempty"`
}

type persistedState struct {
	Unlocked            map[string]UnlockedShareRecord `json:"unlocked,omitempty"`
	DailySpent          map[string]int                 `json:"daily_spent,omitempty"`
	AccountDailyUnlocks map[string]map[string]int      `json:"account_daily_unlocks,omitempty"`
	AccountCheckins     map[string]accountCheckinState `json:"account_checkins,omitempty"`
	LastCheckinDate     string                         `json:"last_checkin_date,omitempty"`
	LastCheckinResult   string                         `json:"last_checkin_result,omitempty"`
	AuthEmail           string                         `json:"auth_email,omitempty"`
	AuthToken           string                         `json:"auth_token,omitempty"`
	AuthTokens          map[string]string              `json:"auth_tokens,omitempty"`
}

type stateStore struct {
	mu           sync.RWMutex
	path         string
	data         persistedState
	unlockedByID map[int64]UnlockedShareRecord
}

var (
	shanghaiLocOnce sync.Once
	shanghaiLoc     *time.Location
)

func shanghaiLocation() *time.Location {
	shanghaiLocOnce.Do(func() {
		loc, err := time.LoadLocation("Asia/Shanghai")
		if err != nil {
			loc = time.FixedZone("CST", 8*3600)
		}
		shanghaiLoc = loc
	})
	return shanghaiLoc
}

func newStateStore(stateDir, instanceID string) *stateStore {
	s := &stateStore{
		data: persistedState{
			Unlocked:            make(map[string]UnlockedShareRecord),
			DailySpent:          make(map[string]int),
			AccountDailyUnlocks: make(map[string]map[string]int),
			AccountCheckins:     make(map[string]accountCheckinState),
			AuthTokens:          make(map[string]string),
		},
		unlockedByID: make(map[int64]UnlockedShareRecord),
	}
	cleanDir := strings.TrimSpace(stateDir)
	if cleanDir != "" {
		safeID := sanitizeFileComponent(instanceID)
		if safeID == "" {
			safeID = "default"
		}
		s.path = filepath.Join(cleanDir, "dian115", safeID+".json")
		s.loadLocked()
	}
	return s
}

func sanitizeFileComponent(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (s *stateStore) loadLocked() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil || len(raw) == 0 {
		return
	}
	var parsed persistedState
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return
	}
	if parsed.Unlocked == nil {
		parsed.Unlocked = make(map[string]UnlockedShareRecord)
	}
	if parsed.DailySpent == nil {
		parsed.DailySpent = make(map[string]int)
	}
	if parsed.AccountDailyUnlocks == nil {
		parsed.AccountDailyUnlocks = make(map[string]map[string]int)
	}
	if parsed.AccountCheckins == nil {
		parsed.AccountCheckins = make(map[string]accountCheckinState)
	}
	if parsed.AuthTokens == nil {
		parsed.AuthTokens = make(map[string]string)
	}
	if legacyEmail := strings.ToLower(strings.TrimSpace(parsed.AuthEmail)); legacyEmail != "" && strings.TrimSpace(parsed.AuthToken) != "" {
		if _, exists := parsed.AuthTokens[legacyEmail]; !exists {
			parsed.AuthTokens[legacyEmail] = strings.TrimSpace(parsed.AuthToken)
		}
	}
	byID := make(map[int64]UnlockedShareRecord, len(parsed.Unlocked))
	for k, rec := range parsed.Unlocked {
		id := rec.ShareID
		if id <= 0 {
			if parsedID, parseErr := strconv.ParseInt(strings.TrimSpace(k), 10, 64); parseErr == nil {
				id = parsedID
			}
		}
		if id > 0 && strings.TrimSpace(rec.URL) != "" {
			byID[id] = rec
		}
	}
	s.data = parsed
	s.unlockedByID = byID
}

func (s *stateStore) saveLocked() {
	if s.path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
	raw, err := json.Marshal(s.data)
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func shanghaiDateKey(now time.Time) string {
	return now.In(shanghaiLocation()).Format("2006-01-02")
}

func (s *stateStore) GetUnlocked(shareID int64) (UnlockedShareRecord, bool) {
	if shareID <= 0 {
		return UnlockedShareRecord{}, false
	}
	s.mu.RLock()
	rec, ok := s.unlockedByID[shareID]
	s.mu.RUnlock()
	if !ok || strings.TrimSpace(rec.URL) == "" {
		return UnlockedShareRecord{}, false
	}
	return rec, true
}

func (s *stateStore) SaveUnlocked(rec UnlockedShareRecord, now time.Time) {
	if rec.ShareID <= 0 || strings.TrimSpace(rec.URL) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Unlocked == nil {
		s.data.Unlocked = make(map[string]UnlockedShareRecord)
	}
	if s.unlockedByID == nil {
		s.unlockedByID = make(map[int64]UnlockedShareRecord)
	}
	if rec.UnlockedAt == 0 {
		rec.UnlockedAt = now.Unix()
	}
	s.data.Unlocked[strconv.FormatInt(rec.ShareID, 10)] = rec
	s.unlockedByID[rec.ShareID] = rec
	if rec.CostPoints > 0 {
		if s.data.DailySpent == nil {
			s.data.DailySpent = make(map[string]int)
		}
		today := shanghaiDateKey(now)
		s.data.DailySpent[today] += rec.CostPoints
		s.pruneDailySpentLocked(now)
	}
	if accountKey := strings.ToLower(strings.TrimSpace(rec.Account)); accountKey != "" && !rec.AlreadyUnlocked {
		if s.data.AccountDailyUnlocks == nil {
			s.data.AccountDailyUnlocks = make(map[string]map[string]int)
		}
		perDay := s.data.AccountDailyUnlocks[accountKey]
		if perDay == nil {
			perDay = make(map[string]int)
			s.data.AccountDailyUnlocks[accountKey] = perDay
		}
		today := shanghaiDateKey(now)
		perDay[today]++
		cutoff := shanghaiDateKey(now.AddDate(0, 0, -30))
		for day := range perDay {
			if day < cutoff {
				delete(perDay, day)
			}
		}
	}
	s.saveLocked()
}

func (s *stateStore) pruneDailySpentLocked(now time.Time) {
	cutoff := shanghaiDateKey(now.AddDate(0, 0, -30))
	for k := range s.data.DailySpent {
		if k < cutoff {
			delete(s.data.DailySpent, k)
		}
	}
}

func (s *stateStore) TodaySpent(now time.Time) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.DailySpent[shanghaiDateKey(now)]
}

// AccountTodayUnlocks returns how many shares were unlocked by the given account today.
// It is used by the account pool to balance unlock traffic across accounts.
func (s *stateStore) AccountTodayUnlocks(accountKey string, now time.Time) int {
	key := strings.ToLower(strings.TrimSpace(accountKey))
	if key == "" {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	perDay := s.data.AccountDailyUnlocks[key]
	if perDay == nil {
		return 0
	}
	return perDay[shanghaiDateKey(now)]
}

func (s *stateStore) UnlockedCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.data.Unlocked)
}

func (s *stateStore) ClearUnlocked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.data.Unlocked)
	s.data.Unlocked = make(map[string]UnlockedShareRecord)
	s.unlockedByID = make(map[int64]UnlockedShareRecord)
	s.saveLocked()
	return n
}

func (s *stateStore) GetCheckinState() (lastDate, lastResult string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.LastCheckinDate, s.data.LastCheckinResult
}

func (s *stateStore) GetCheckinStateFor(accountKey string) (lastDate, lastResult string) {
	key := strings.ToLower(strings.TrimSpace(accountKey))
	s.mu.RLock()
	defer s.mu.RUnlock()
	if state, ok := s.data.AccountCheckins[key]; ok && strings.TrimSpace(state.Date) != "" {
		return state.Date, state.Result
	}
	if key == "primary" {
		return s.data.LastCheckinDate, s.data.LastCheckinResult
	}
	return "", ""
}

func (s *stateStore) SaveCheckinResult(dateKey, result string) {
	s.SaveCheckinResultFor("primary", dateKey, result)
}

func (s *stateStore) SaveCheckinResultFor(accountKey, dateKey, result string) {
	key := strings.ToLower(strings.TrimSpace(accountKey))
	s.mu.Lock()
	defer s.mu.Unlock()
	if key != "" {
		if s.data.AccountCheckins == nil {
			s.data.AccountCheckins = make(map[string]accountCheckinState)
		}
		s.data.AccountCheckins[key] = accountCheckinState{Date: dateKey, Result: result}
	}
	s.data.LastCheckinDate = dateKey
	s.data.LastCheckinResult = result
	s.saveLocked()
}

func (s *stateStore) GetSavedAuthToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return strings.TrimSpace(s.data.AuthToken)
}

func (s *stateStore) GetSavedAuthTokenFor(email string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	normEmail := strings.ToLower(strings.TrimSpace(email))
	if normEmail != "" {
		if tok := strings.TrimSpace(s.data.AuthTokens[normEmail]); tok != "" {
			return tok
		}
	}
	tok := strings.TrimSpace(s.data.AuthToken)
	if tok == "" {
		return ""
	}
	want := normEmail
	saved := strings.ToLower(strings.TrimSpace(s.data.AuthEmail))
	if want != "" && saved != "" && saved != want {
		return ""
	}
	return tok
}

func (s *stateStore) SaveAuthToken(tok string) {
	s.SaveAuthTokenFor("", tok)
}

func (s *stateStore) SaveAuthTokenFor(email, tok string) {
	tok = strings.TrimSpace(tok)
	normEmail := strings.ToLower(strings.TrimSpace(email))
	if tok == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if normEmail != "" {
		if s.data.AuthTokens == nil {
			s.data.AuthTokens = make(map[string]string)
		}
		if s.data.AuthTokens[normEmail] == tok && s.data.AuthToken == tok && s.data.AuthEmail == normEmail {
			return
		}
		s.data.AuthTokens[normEmail] = tok
	} else if s.data.AuthToken == tok {
		return
	}
	s.data.AuthToken = tok
	if normEmail != "" {
		s.data.AuthEmail = normEmail
	}
	s.saveLocked()
}

func (s *stateStore) ClearAuthToken() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.AuthToken == "" && s.data.AuthEmail == "" && len(s.data.AuthTokens) == 0 {
		return
	}
	s.data.AuthToken = ""
	s.data.AuthEmail = ""
	s.data.AuthTokens = make(map[string]string)
	s.saveLocked()
}

func (s *stateStore) ClearAuthTokenFor(email string) {
	normEmail := strings.ToLower(strings.TrimSpace(email))
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	if normEmail != "" {
		if s.data.AuthTokens != nil {
			if _, ok := s.data.AuthTokens[normEmail]; ok {
				delete(s.data.AuthTokens, normEmail)
				changed = true
			}
		}
		if strings.ToLower(strings.TrimSpace(s.data.AuthEmail)) == normEmail && (s.data.AuthToken != "" || s.data.AuthEmail != "") {
			s.data.AuthToken = ""
			s.data.AuthEmail = ""
			changed = true
		}
	} else if s.data.AuthToken != "" || s.data.AuthEmail != "" {
		s.data.AuthToken = ""
		s.data.AuthEmail = ""
		changed = true
	}
	if !changed {
		return
	}
	s.saveLocked()
}
