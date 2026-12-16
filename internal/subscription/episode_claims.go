package subscription

import (
	"fmt"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

const (
	defaultCloudClaimTTL = 2 * time.Hour
	defaultPTClaimTTL    = 12 * time.Hour
)

// EpisodeClaimScopeKey constructs the canonical UNIQUE scope key for a subscription season.
func EpisodeClaimScopeKey(subscriptionID uint, seasonNumber int) string {
	return fmt.Sprintf("sub:%d:s%d", subscriptionID, seasonNumber)
}

func (s *Service) acquireEpisodeClaimsForUnits(
	sub *database.Subscription,
	units []database.SubscriptionWantedItem,
	sourceType string,
	ttl time.Duration,
) ([]database.SubscriptionWantedItem, []uint, []database.EpisodeClaimConflict, error) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.EpisodeClaims == nil || sub == nil || len(units) == 0 {
		return units, nil, nil, nil
	}
	if ttl <= 0 {
		ttl = defaultCloudClaimTTL
	}
	now := s.now()
	exp := now.Add(ttl)

	reqClaims := make([]database.DownloadEpisodeClaim, 0, len(units))
	unitByKey := make(map[string]database.SubscriptionWantedItem, len(units))
	for _, u := range units {
		scopeKey := EpisodeClaimScopeKey(sub.ID, u.SeasonNumber)
		wID := u.ID
		reqClaims = append(reqClaims, database.DownloadEpisodeClaim{
			ScopeKey:       scopeKey,
			Episode:        u.EpisodeNumber,
			SubscriptionID: sub.ID,
			WantedItemID:   &wID,
			SourceType:     sourceType,
			Owner:          fmt.Sprintf("sub-%d/%s", sub.ID, sourceType),
			Status:         database.EpisodeClaimStatusActive,
			ExpiresAt:      &exp,
		})
		unitByKey[fmt.Sprintf("%s#%d", scopeKey, u.EpisodeNumber)] = u
	}

	acquired, conflicts, err := s.store.EpisodeClaims.AcquireBatch(s.store.DB, reqClaims, now, false)
	if err != nil {
		return nil, nil, nil, err
	}

	if len(conflicts) > 0 {
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: sub.ID,
			EventType:      "episode_claim_conflict",
			DedupeKey:      fmt.Sprintf("claim_conflict:%d:%s:%d", sub.ID, sourceType, len(conflicts)),
			Summary:        fmt.Sprintf("单集抢占锁拦截 %d 集并发重复下载（通道：%s）", len(conflicts), sourceType),
		})
	}

	claimedUnits := make([]database.SubscriptionWantedItem, 0, len(acquired))
	claimIDs := make([]uint, 0, len(acquired))
	for _, acq := range acquired {
		claimIDs = append(claimIDs, acq.ID)
		if u, ok := unitByKey[fmt.Sprintf("%s#%d", acq.ScopeKey, acq.Episode)]; ok {
			claimedUnits = append(claimedUnits, u)
		}
	}
	return claimedUnits, claimIDs, conflicts, nil
}

func (s *Service) bindEpisodeClaims(claimIDs []uint, attemptID uint, taskID string) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.EpisodeClaims == nil || len(claimIDs) == 0 {
		return
	}
	_ = s.store.EpisodeClaims.BindAttempt(s.store.DB, claimIDs, attemptID, taskID)
}

func (s *Service) releaseEpisodeClaimsByIDs(claimIDs []uint) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.EpisodeClaims == nil || len(claimIDs) == 0 {
		return
	}
	_ = s.store.EpisodeClaims.ReleaseByIDs(s.store.DB, claimIDs)
}

func (s *Service) releaseEpisodeClaimsByAttempt(attemptID uint) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.EpisodeClaims == nil || attemptID == 0 {
		return
	}
	_ = s.store.EpisodeClaims.ReleaseByAttempt(s.store.DB, attemptID)
}

func (s *Service) releaseEpisodeClaimsByWantedIDs(wantedIDs []uint) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.EpisodeClaims == nil || len(wantedIDs) == 0 {
		return
	}
	_ = s.store.EpisodeClaims.ReleaseByWantedIDs(s.store.DB, wantedIDs)
}
