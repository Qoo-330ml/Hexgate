package subscription

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

// ComputeMovieSearchPhase calculates the phased movie search state and next check time:
// pending_release -> release_window -> active -> completed.
func ComputeMovieSearchPhase(releaseDate string, fulfilled bool, graceDays int, now time.Time) (string, *time.Time) {
	if fulfilled {
		return database.MovieSearchPhaseCompleted, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if graceDays <= 0 {
		graceDays = defaultMovieGraceDays
	}
	releaseDate = strings.TrimSpace(releaseDate)
	if releaseDate == "" {
		next := now.Add(24 * time.Hour)
		return database.MovieSearchPhaseActive, &next
	}
	rd, err := time.Parse("2006-01-02", releaseDate)
	if err != nil {
		next := now.Add(24 * time.Hour)
		return database.MovieSearchPhaseActive, &next
	}

	windowStart := rd.AddDate(0, 0, -graceDays)
	windowEnd := rd.AddDate(0, 0, graceDays)

	if now.Before(windowStart) {
		next := windowStart
		maxStep := now.Add(7 * 24 * time.Hour)
		if next.After(maxStep) {
			next = maxStep
		}
		return database.MovieSearchPhasePendingRelease, &next
	}
	if !now.After(windowEnd) {
		next := now.Add(6 * time.Hour)
		return database.MovieSearchPhaseReleaseWindow, &next
	}
	next := now.Add(24 * time.Hour)
	return database.MovieSearchPhaseActive, &next
}

// SyncScheduleObligations synchronizes episode schedule obligations (with reschedule diff detection)
// and phased movie search schedules for a subscription.
func (s *Service) SyncScheduleObligations(
	sub *database.Subscription,
	media *database.MediaItem,
	seasons []database.MediaSeason,
	wanted []database.SubscriptionWantedItem,
) {
	if s == nil || s.store == nil || s.store.DB == nil || s.store.ScheduleObligations == nil || sub == nil || media == nil {
		return
	}

	now := s.now()
	todayStr := now.Format("2006-01-02")

	if media.Kind == "movie" {
		fulfilled := false
		for _, w := range wanted {
			if w.InScope && w.Status == database.WantedStatusFulfilled {
				fulfilled = true
				break
			}
		}
		phase, nextAt := ComputeMovieSearchPhase(media.ReleaseDate, fulfilled, defaultMovieGraceDays, now)
		saved, rescheduled, err := s.store.ScheduleObligations.UpsertMovieSchedule(s.store.DB, &database.MovieSearchSchedule{
			SubscriptionID: sub.ID,
			MediaItemID:    media.ID,
			ReleaseDate:    strings.TrimSpace(media.ReleaseDate),
			Phase:          phase,
			GraceDays:      defaultMovieGraceDays,
			NextSearchAt:   nextAt,
		}, now)
		if err == nil && rescheduled && saved != nil {
			_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
				SubscriptionID: sub.ID,
				EventType:      "schedule_rescheduled",
				DedupeKey:      fmt.Sprintf("movie_resched:%d:%s:%s", sub.ID, saved.PreviousReleaseDate, saved.ReleaseDate),
				Summary:        fmt.Sprintf("电影档期改期：%s → %s（当前阶段：%s）", saved.PreviousReleaseDate, saved.ReleaseDate, saved.Phase),
			})
		}
		return
	}

	epNames := buildEpisodeNameMap(seasons)
	platform := extractPrimaryPlatform(media.StudiosJSON)
	batch := make([]database.SubscriptionScheduleObligation, 0, len(wanted))
	wantedIDByKey := make(map[unitKey]uint, len(wanted))
	for _, w := range wanted {
		if !w.InScope {
			continue
		}
		airDate := strings.TrimSpace(w.AirDate)
		if airDate == "" {
			continue
		}
		var airAt *time.Time
		if parsed, err := time.Parse("2006-01-02", airDate); err == nil {
			t := parsed.UTC()
			airAt = &t
		}
		status := database.ScheduleObligationStatusScheduled
		if w.Status == database.WantedStatusFulfilled {
			status = database.ScheduleObligationStatusFulfilled
		} else if airDate <= todayStr {
			status = database.ScheduleObligationStatusAired
		}
		key := unitKey{Season: w.SeasonNumber, Episode: w.EpisodeNumber}
		wantedIDByKey[key] = w.ID
		batch = append(batch, database.SubscriptionScheduleObligation{
			SubscriptionID: sub.ID,
			MediaItemID:    media.ID,
			SeasonNumber:   w.SeasonNumber,
			EpisodeNumber:  w.EpisodeNumber,
			EpisodeName:    epNames[key],
			AirDate:        airDate,
			AirAt:          airAt,
			Platform:       platform,
			Confidence:     "tmdb",
			Status:         status,
		})
	}
	rescheduledRows, err := s.store.ScheduleObligations.UpsertObligationsBatch(s.store.DB, sub.ID, batch, now, "metadata_refresh")
	if err == nil {
		for _, saved := range rescheduledRows {
			key := unitKey{Season: saved.SeasonNumber, Episode: saved.EpisodeNumber}
			var wIDPtr *uint
			if id := wantedIDByKey[key]; id > 0 {
				wID := id
				wIDPtr = &wID
			}
			_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
				SubscriptionID: sub.ID,
				WantedItemID:   wIDPtr,
				EventType:      "schedule_rescheduled",
				DedupeKey:      fmt.Sprintf("ep_resched:%d:s%de%d:%s", sub.ID, saved.SeasonNumber, saved.EpisodeNumber, saved.AirDate),
				Summary:        fmt.Sprintf("排播改期 S%02dE%02d：%s → %s（累计改期 %d 次）", saved.SeasonNumber, saved.EpisodeNumber, saved.PreviousAirDate, saved.AirDate, saved.RescheduledCount),
			})
		}
	}
}

func extractPrimaryPlatform(studiosJSON string) string {
	studios := unmarshalStringSlice(studiosJSON)
	for _, st := range studios {
		if t := strings.TrimSpace(st); t != "" {
			return t
		}
	}
	return ""
}

func decodeRescheduleHistory(raw string) []database.ScheduleRescheduleEvent {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []database.ScheduleRescheduleEvent
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// ScheduleRescheduleItem enriches a rescheduled obligation with media title/poster metadata.
type ScheduleRescheduleItem struct {
	database.SubscriptionScheduleObligation
	Title      string                             `json:"title"`
	TMDBID     int                                `json:"tmdb_id"`
	PosterPath string                             `json:"poster_path,omitempty"`
	History    []database.ScheduleRescheduleEvent `json:"history,omitempty"`
}

// MovieScheduleItem enriches a MovieSearchSchedule with media metadata.
type MovieScheduleItem struct {
	database.MovieSearchSchedule
	Title      string `json:"title"`
	TMDBID     int    `json:"tmdb_id"`
	PosterPath string `json:"poster_path,omitempty"`
}

// ListScheduleReschedules returns recent rescheduled episode obligations and phased movie schedules.
func (s *Service) ListScheduleReschedules(limit int) ([]ScheduleRescheduleItem, []MovieScheduleItem, error) {
	if s.store.ScheduleObligations == nil {
		return []ScheduleRescheduleItem{}, []MovieScheduleItem{}, nil
	}
	obligations, err := s.store.ScheduleObligations.ListRescheduled(s.store.DB, limit)
	if err != nil {
		return nil, nil, err
	}
	movieScheds, err := s.store.ScheduleObligations.ListMovieSchedules(s.store.DB, nil)
	if err != nil {
		return nil, nil, err
	}

	mediaIDSet := make(map[uint]struct{}, len(obligations)+len(movieScheds))
	mediaIDs := make([]uint, 0, len(obligations)+len(movieScheds))
	for _, ob := range obligations {
		if _, seen := mediaIDSet[ob.MediaItemID]; !seen && ob.MediaItemID > 0 {
			mediaIDSet[ob.MediaItemID] = struct{}{}
			mediaIDs = append(mediaIDs, ob.MediaItemID)
		}
	}
	for _, ms := range movieScheds {
		if _, seen := mediaIDSet[ms.MediaItemID]; !seen && ms.MediaItemID > 0 {
			mediaIDSet[ms.MediaItemID] = struct{}{}
			mediaIDs = append(mediaIDs, ms.MediaItemID)
		}
	}
	mediaMap, _ := s.store.Subscriptions.ListMediaItemsByIDs(s.store.DB, mediaIDs)

	rescheduledItems := make([]ScheduleRescheduleItem, 0, len(obligations))
	for _, ob := range obligations {
		m := mediaMap[ob.MediaItemID]
		rescheduledItems = append(rescheduledItems, ScheduleRescheduleItem{
			SubscriptionScheduleObligation: ob,
			Title:                          m.Title,
			TMDBID:                         m.TMDBID,
			PosterPath:                     m.PosterPath,
			History:                        decodeRescheduleHistory(ob.RescheduleHistoryJSON),
		})
	}
	movieItems := make([]MovieScheduleItem, 0, len(movieScheds))
	for _, ms := range movieScheds {
		m := mediaMap[ms.MediaItemID]
		movieItems = append(movieItems, MovieScheduleItem{
			MovieSearchSchedule: ms,
			Title:               m.Title,
			TMDBID:              m.TMDBID,
			PosterPath:          m.PosterPath,
		})
	}
	return rescheduledItems, movieItems, nil
}
