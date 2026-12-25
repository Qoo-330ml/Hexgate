package subscription

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
)

const (
	defaultImportLeadTime     = 10 * time.Minute
	minImportLeadTime         = 2 * time.Minute
	maxImportLeadTime         = 60 * time.Minute
	episodeBackfillSkipWindow = 7 * 24 * time.Hour
	movieBackfillSkipWindow   = 30 * 24 * time.Hour
	defaultEpisodeRawWaitHrs  = 4
	defaultMovieRawWaitHrs    = 12
)

// isBackfillRelease reports whether an episode/movie aired long enough ago that
// waiting for a higher-quality release to appear in the next few hours is pointless.
func isBackfillRelease(kind, airDate string, now time.Time) bool {
	airDate = strings.TrimSpace(airDate)
	if airDate == "" {
		return false
	}
	aired, err := time.Parse("2006-01-02", airDate)
	if err != nil {
		return false
	}
	airedEnd := aired.UTC().Add(24 * time.Hour)
	threshold := episodeBackfillSkipWindow
	if kind == "movie" {
		threshold = movieBackfillSkipWindow
	}
	return now.UTC().Sub(airedEnd) > threshold
}

func decodeSelectionState(raw string) *WantedSelectionState {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" || raw == "null" {
		return nil
	}
	var st WantedSelectionState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil
	}
	if st.Phase == "" && st.AnchorAt == nil && st.WaitUntil == nil && st.ExpectedImportAt == nil &&
		st.Reason == "" && st.Prediction == nil && !st.UpgradePending && st.PendingDeletionID == 0 &&
		len(st.FulfilledParts) == 0 && len(st.ActivePartNums) == 0 && !st.PartFollowupPending && st.PartWindowUntil == nil {
		return nil
	}
	return &st
}

func encodeSelectionState(st *WantedSelectionState) string {
	if st == nil {
		return ""
	}
	b, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(b)
}

// collectReleaseFacts extracts single-episode historical arrival facts for a show's season
// strictly separating PublishedAt and ObservedAt to prevent time-travel bias in PredictRelease.
func collectReleaseFacts(
	ident matcher.MediaIdentity,
	seasonNumber int,
	candidates []database.ResourceCandidate,
) []matcher.ReleaseFact {
	return collectReleaseFactsWithCtx(nil, matcher.PrepareMediaIdentity(ident), seasonNumber, candidates)
}

func collectReleaseFactsWithCtx(
	ctx context.Context,
	prepIdent matcher.PreparedMediaIdentity,
	seasonNumber int,
	candidates []database.ResourceCandidate,
) []matcher.ReleaseFact {
	if prepIdent.Media.Kind != "tv" || len(candidates) == 0 {
		return nil
	}
	facts := make([]matcher.ReleaseFact, 0, 16)
	for _, cand := range candidates {
		if cand.PublishedAt == nil || cand.PublishedAt.IsZero() {
			continue
		}
		candIn := matcher.CandidateInput{
			SourceKind:     cand.SourceKind,
			Provider:       cand.Provider,
			Category:       cand.Category,
			Title:          cand.Title,
			Subtitle:       cand.Subtitle,
			IMDbID:         cand.IMDbID,
			DoubanID:       cand.DoubanID,
			TMDBID:         cand.TMDBID,
			SizeBytes:      cand.SizeBytes,
			Seeders:        cand.Seeders,
			DownloadFactor: cand.DownloadFactor,
			HitAndRun:      cand.HitAndRun,
		}
		parsed := decodeOrParseCandidateWithCtx(ctx, cand, candIn)
		if parsed.IsSeasonPack || len(parsed.Episodes) != 1 {
			continue
		}
		candSeason := parsed.Season
		if !parsed.SeasonExplicit && candSeason <= 0 {
			candSeason = 1
		}
		if seasonNumber >= 0 && candSeason != seasonNumber {
			continue
		}
		idMatch := matcher.MatchPreparedIdentity(prepIdent, candIn, parsed)
		if !idMatch.Matched || idMatch.IDConflict {
			continue
		}
		r, s, ok := matcher.QualityVector(parsed.Resolution, parsed.SourceTier)
		if !ok {
			continue
		}
		obs := cand.ObservedAt
		if obs.IsZero() {
			obs = *cand.PublishedAt
		}
		facts = append(facts, matcher.ReleaseFact{
			Episode:     parsed.Episodes[0],
			SeriesKey:   matcher.SeriesKey(parsed),
			Quality:     [2]int{r, s},
			PublishedAt: cand.PublishedAt.UTC(),
			ObservedAt:  obs.UTC(),
		})
	}
	return facts
}

// estimateImportLeadTime derives median (FulfilledAt - GrabbedAt) from completed units
// of the same subscription, clamped to [2m, 60m], defaulting to 10m when no samples exist.
func estimateImportLeadTime(allWanted []database.SubscriptionWantedItem) time.Duration {
	samples := make([]time.Duration, 0, len(allWanted))
	for _, w := range allWanted {
		if w.GrabbedAt == nil || w.FulfilledAt == nil {
			continue
		}
		d := w.FulfilledAt.Sub(*w.GrabbedAt)
		if d <= 0 || d > 24*time.Hour {
			continue
		}
		samples = append(samples, d)
	}
	if len(samples) == 0 {
		return defaultImportLeadTime
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	med := samples[len(samples)/2]
	if med < minImportLeadTime {
		return minImportLeadTime
	}
	if med > maxImportLeadTime {
		return maxImportLeadTime
	}
	return med
}

// seasonLockedSeriesKey returns the most recently fulfilled/active unit's locked_series_key
// in the same season so subsequent episodes naturally stick to the same release group.
func seasonLockedSeriesKey(allWanted []database.SubscriptionWantedItem, seasonNumber int) string {
	var bestKey string
	var bestEp int
	for _, w := range allWanted {
		if w.SeasonNumber != seasonNumber || strings.TrimSpace(w.LockedSeriesKey) == "" {
			continue
		}
		if w.EpisodeNumber >= bestEp {
			bestEp = w.EpisodeNumber
			bestKey = strings.TrimSpace(w.LockedSeriesKey)
		}
	}
	return bestKey
}

type smartWaitDecision struct {
	Action string // "dispatch" | "waiting" | "awaiting_subtitles"
	State  *WantedSelectionState
}

// evaluateSmartWaitDecision decides whether a single wanted unit in smart mode should
// dispatch immediately, wait for watchable subtitles (raw foreign release guard),
// or wait for target quality / locked release group using MovieClaw-style PredictRelease.
func evaluateSmartWaitDecision(
	kind string,
	unit database.SubscriptionWantedItem,
	bestWatchable *scoredCandidate,
	bestRawTitle string,
	policy matcher.SmartPolicy,
	history []matcher.ReleaseFact,
	lockedSeries string,
	importLead time.Duration,
	now time.Time,
	forceImmediate bool,
) smartWaitDecision {
	prev := decodeSelectionState(unit.SelectionStateJSON)

	// Guard 1: Foreign raw release appeared, no watchable (subtitled/dubbed) candidate yet.
	if bestWatchable == nil {
		if bestRawTitle == "" {
			return smartWaitDecision{Action: "dispatch"}
		}
		anchor := now
		if prev != nil && prev.Phase == database.WantedStatusAwaitingSubtitles && prev.AnchorAt != nil && !prev.AnchorAt.IsZero() {
			anchor = prev.AnchorAt.UTC()
		}
		waitHrs := policy.EpisodeWaitHours
		if kind == "movie" {
			waitHrs = policy.MovieWaitHours
		}
		if waitHrs <= 0 {
			if kind == "movie" {
				waitHrs = defaultMovieRawWaitHrs
			} else {
				waitHrs = defaultEpisodeRawWaitHrs
			}
		}
		deadline := anchor.Add(time.Duration(waitHrs) * time.Hour)
		expImport := deadline.Add(importLead)
		return smartWaitDecision{
			Action: database.WantedStatusAwaitingSubtitles,
			State: &WantedSelectionState{
				Phase:              database.WantedStatusAwaitingSubtitles,
				AnchorAt:           &anchor,
				WaitUntil:          &deadline,
				ExpectedImportAt:   &expImport,
				Reason:             fmt.Sprintf("已出现外语生肉（%s），等待含目标字幕/配音版本", truncateLabel(bestRawTitle, 48)),
				BestCandidateTitle: bestRawTitle,
			},
		}
	}

	// Manual override always dispatches immediately.
	if forceImmediate {
		return smartWaitDecision{Action: "dispatch"}
	}

	// Target quality already met -> dispatch immediately.
	if matcher.TargetMet(bestWatchable.parsed.Resolution, bestWatchable.parsed.SourceTier, policy) {
		return smartWaitDecision{Action: "dispatch"}
	}

	// Same-season release group lock matched -> dispatch immediately to stay consistent.
	bestKey := matcher.SeriesKey(bestWatchable.parsed)
	if lockedSeries != "" && bestKey != "" && bestKey == lockedSeries {
		return smartWaitDecision{Action: "dispatch"}
	}

	// Already-aired backfill media (>7d for TV episodes, >30d for movies): skip quality wait
	// and grab the best available watchable release immediately (painless upgrade handles later 4K).
	if isBackfillRelease(kind, unit.AirDate, now) {
		return smartWaitDecision{Action: "dispatch"}
	}

	// Sub-target watchable release: compute effective wait window (default budget vs PredictRelease).
	waitHrs := policy.EpisodeWaitHours
	if kind == "movie" {
		waitHrs = policy.MovieWaitHours
	}
	if waitHrs <= 0 {
		return smartWaitDecision{Action: "dispatch"}
	}

	anchor := now
	if prev != nil && prev.Phase == database.WantedStatusWaiting && prev.AnchorAt != nil && !prev.AnchorAt.IsZero() {
		anchor = prev.AnchorAt.UTC()
	}
	defaultDeadline := anchor.Add(time.Duration(waitHrs) * time.Hour)
	effectiveDeadline := defaultDeadline

	r, s, _ := matcher.QualityVector(bestWatchable.parsed.Resolution, bestWatchable.parsed.SourceTier)
	var pred *matcher.ReleasePrediction
	if kind == "tv" && unit.EpisodeNumber > 0 && len(history) > 0 {
		pred = matcher.PredictRelease(history, policy, unit.EpisodeNumber, anchor, now, lockedSeries, [2]int{r, s})
		if pred != nil && pred.End.Before(effectiveDeadline) {
			// PredictRelease strictly shortens default wait budget, never extends beyond it.
			effectiveDeadline = pred.End.UTC()
		}
	}

	// Wait budget / predicted window has elapsed -> stop waiting and grab best available watchable candidate.
	if !now.Before(effectiveDeadline) {
		return smartWaitDecision{Action: "dispatch"}
	}

	expImport := effectiveDeadline.Add(importLead)
	bestQual := strings.TrimSpace(bestWatchable.parsed.Resolution + " " + strings.ToUpper(bestWatchable.parsed.SourceTier))
	reason := fmt.Sprintf("当前最优可看源为 %s，等待目标 %s %s（默认预算至 %s）",
		bestQual, policy.TargetResolution, strings.ToUpper(policy.TargetSource), effectiveDeadline.Local().Format("01-02 15:04"))
	if pred != nil {
		purposeLabel := "目标画质"
		if pred.Purpose == "following" {
			purposeLabel = "同季跟组"
		}
		reason = fmt.Sprintf("历史规律预测%s将于 %s–%s 发布（%d/%d 集准时），暂候最优源",
			purposeLabel, pred.Start.Local().Format("15:04"), pred.End.Local().Format("15:04"),
			pred.OnTimeSamples, pred.MatureSamples)
	}

	return smartWaitDecision{
		Action: database.WantedStatusWaiting,
		State: &WantedSelectionState{
			Phase:                database.WantedStatusWaiting,
			AnchorAt:             &anchor,
			WaitUntil:            &effectiveDeadline,
			ExpectedImportAt:     &expImport,
			Reason:               reason,
			BestCandidateTitle:   bestWatchable.cand.Title,
			BestCandidateQuality: bestQual,
			BestSeriesKey:        bestKey,
			Prediction:           pred,
		},
	}
}

func truncateLabel(s string, max int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max]) + "…"
}
