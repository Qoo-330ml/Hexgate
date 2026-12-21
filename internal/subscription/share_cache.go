package subscription

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

const (
	staticShareListPersistentTTL    = 7 * 24 * time.Hour
	staticShareListPersistentNegTTL = 24 * time.Hour
	staticShareSkipTTL              = 7 * 24 * time.Hour
	shareCachePruneInterval         = 6 * time.Hour
)

var re115ShareCodeURL = regexp.MustCompile(`(?i)(?:115(?:cdn)?\.com|anxia\.com)/s/([a-z0-9_-]+)(?:[/?#]|$)`)

// Extract115ShareCode extracts a canonical lowercase 115 share_code from
// 115.com / 115cdn.com / anxia.com share URLs. Returns "" for non-115 URLs.
func Extract115ShareCode(rawURL string) string {
	m := re115ShareCodeURL.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(m) < 2 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(m[1]))
}

func (s *Service) loadPersistentShareListCache(shareCode string, now time.Time) ([]ShareFileEntry, string, error, time.Time, bool) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.Subscriptions == nil || shareCode == "" {
		return nil, "", nil, time.Time{}, false
	}
	row, err := s.store.Subscriptions.GetShareListCache(s.store.DB, shareCode, now)
	if err != nil || row == nil {
		return nil, "", nil, time.Time{}, false
	}
	switch strings.ToLower(strings.TrimSpace(row.Status)) {
	case database.ShareListCacheStatusExpired:
		return nil, "", ErrShareExpired, row.ExpiresAt, true
	case database.ShareListCacheStatusBanned:
		return nil, "", ErrShareBanned, row.ExpiresAt, true
	case database.ShareListCacheStatusOK:
		var entries []ShareFileEntry
		if len(row.EntriesGzip) > 0 {
			if dErr := database.DecodeShareCacheJSON(row.EntriesGzip, &entries); dErr != nil {
				return nil, "", nil, time.Time{}, false
			}
		}
		return entries, row.ShareTitle, nil, row.ExpiresAt, true
	default:
		return nil, "", nil, time.Time{}, false
	}
}

func (s *Service) savePersistentShareListCache(shareCode, provider, shareTitle string, entries []ShareFileEntry, fetchErr error, now time.Time) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.Subscriptions == nil || shareCode == "" {
		return
	}
	row := &database.SubscriptionShareListCache{
		ShareCode: shareCode,
		Provider:  strings.ToLower(strings.TrimSpace(provider)),
		UpdatedAt: now,
	}
	if row.Provider == "" {
		row.Provider = "115"
	}
	switch {
	case errors.Is(fetchErr, ErrShareExpired):
		row.Status = database.ShareListCacheStatusExpired
		row.ExpiresAt = now.Add(staticShareListPersistentNegTTL)
	case errors.Is(fetchErr, ErrShareBanned):
		row.Status = database.ShareListCacheStatusBanned
		row.ExpiresAt = now.Add(staticShareListPersistentNegTTL)
	case fetchErr == nil:
		gz, err := database.EncodeShareCacheJSON(entries)
		if err != nil {
			return
		}
		row.Status = database.ShareListCacheStatusOK
		row.ShareTitle = shareTitle
		row.EntriesGzip = gz
		row.ExpiresAt = now.Add(staticShareListPersistentTTL)
	default:
		return
	}
	_ = s.store.Subscriptions.UpsertShareListCache(s.store.DB, row)
	s.maybePruneExpiredShareCaches(now)
}

func (s *Service) maybePruneExpiredShareCaches(now time.Time) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.Subscriptions == nil {
		return
	}
	s.shareListCacheMu.Lock()
	shouldPrune := s.lastShareCachePruneAt.IsZero() || now.Sub(s.lastShareCachePruneAt) >= shareCachePruneInterval
	if shouldPrune {
		s.lastShareCachePruneAt = now
	}
	s.shareListCacheMu.Unlock()
	if !shouldPrune {
		return
	}
	_, _ = s.store.Subscriptions.PruneExpiredShareListCache(s.store.DB, now)
	_, _ = s.store.Subscriptions.PruneExpiredShareSkips(s.store.DB, now)
}

func wantedUnitKeys(media *database.MediaItem, units []database.SubscriptionWantedItem) []string {
	if len(units) == 0 {
		return nil
	}
	if media != nil && strings.EqualFold(strings.TrimSpace(media.Kind), "movie") {
		return []string{"movie"}
	}
	seen := make(map[string]struct{}, len(units))
	out := make([]string, 0, len(units))
	for _, u := range units {
		var key string
		if u.SeasonNumber > 0 || u.EpisodeNumber > 0 {
			key = fmt.Sprintf("s%de%d", u.SeasonNumber, u.EpisodeNumber)
		} else {
			key = fmt.Sprintf("unit:%d", u.ID)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}

func (s *Service) isStaticShareSkippedForUnits(subscriptionID uint, shareCode string, unitKeys []string, now time.Time) bool {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.Subscriptions == nil {
		return false
	}
	if subscriptionID == 0 || shareCode == "" || len(unitKeys) == 0 {
		return false
	}
	row, err := s.store.Subscriptions.GetShareSkip(s.store.DB, subscriptionID, shareCode, now)
	if err != nil || row == nil {
		return false
	}
	checked := database.DecodeShareSkipUnits(row.CheckedUnitsJSON)
	if len(checked) == 0 {
		return false
	}
	checkedSet := make(map[string]struct{}, len(checked))
	for _, k := range checked {
		checkedSet[k] = struct{}{}
	}
	for _, k := range unitKeys {
		if _, ok := checkedSet[strings.ToLower(strings.TrimSpace(k))]; !ok {
			return false
		}
	}
	return true
}

func (s *Service) recordStaticShareNoMatchSkip(subscriptionID uint, shareCode string, unitKeys []string, now time.Time) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.Subscriptions == nil {
		return
	}
	if subscriptionID == 0 || shareCode == "" || len(unitKeys) == 0 {
		return
	}
	_ = s.store.Subscriptions.MergeShareSkipUnits(s.store.DB, subscriptionID, shareCode, unitKeys, now.Add(staticShareSkipTTL), now)
}
