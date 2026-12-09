package matcher

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// QualityVector returns [resolutionRank, sourceTierRank] or (-1,-1) if unknown.
func QualityVector(res, srcTier string) (int, int, bool) {
	r, okR := ResolutionRank[strings.ToLower(strings.TrimSpace(res))]
	s, okS := SourceTierRank[strings.ToLower(strings.TrimSpace(srcTier))]
	if !okR || !okS {
		return 0, 0, false
	}
	return r, s, true
}

// TargetMet reports whether a snapshot/parsed quality has reached the SmartPolicy target.
func TargetMet(res, srcTier string, policy SmartPolicy) bool {
	r, s, ok := QualityVector(res, srcTier)
	if !ok {
		return false
	}
	tr, ts, okT := QualityVector(policy.TargetResolution, policy.TargetSource)
	if !okT {
		return false
	}
	return r >= tr && s >= ts
}

// Watchable reports whether a candidate is watchable for the user's languages:
// if the media's original language is already watchable, no subtitle is required;
// otherwise the candidate MUST declare a readable subtitle or audio language.
func Watchable(media MediaIdentity, parsed ParsedCandidate, watchableLangs []string) bool {
	if len(watchableLangs) == 0 {
		return true
	}
	if media.OriginalLanguage != "" && containsFold(watchableLangs, normalizeLangBase(media.OriginalLanguage)) {
		return true
	}
	return intersectsFold(watchableLangs, parsed.SubtitleLanguages) || intersectsFold(watchableLangs, parsed.AudioLanguages)
}

func normalizeLangBase(code string) string {
	c := strings.ToLower(strings.TrimSpace(code))
	if idx := strings.IndexAny(c, "-_"); idx > 0 {
		c = c[:idx]
	}
	switch c {
	case "cmn", "yue", "zho", "chi":
		return "zh"
	case "eng":
		return "en"
	case "jpn":
		return "ja"
	case "kor":
		return "ko"
	default:
		return c
	}
}

// SeriesKey identifies a release series for same-season release-group tracking.
func SeriesKey(parsed ParsedCandidate) string {
	r, s, ok := QualityVector(parsed.Resolution, parsed.SourceTier)
	if !ok || strings.TrimSpace(parsed.ReleaseGroup) == "" {
		return ""
	}
	_ = r
	base := fmt.Sprintf("%s|%s|%d", strings.ToLower(strings.TrimSpace(parsed.ReleaseGroup)), strings.ToLower(parsed.Resolution), s)
	codec := strings.ToLower(strings.TrimSpace(parsed.VideoCodec))
	platforms := append([]string{}, parsed.Platforms...)
	sort.Strings(platforms)
	if codec != "" || len(platforms) > 0 {
		return base + "|" + codec + "|" + strings.Join(platforms, ",")
	}
	return base
}

// SmartEligible checks baseline smart-mode admission (at least 1080p & rip+, not > target res, not DV P5 if excluded).
func SmartEligible(cand CandidateInput, parsed ParsedCandidate, policy SmartPolicy) (bool, string) {
	if policy.ExcludeDVP5 && parsed.IsDVP5 {
		return false, "excluded:dv_p5"
	}
	r, s, ok := QualityVector(parsed.Resolution, parsed.SourceTier)
	if !ok || r < ResolutionRank["1080p"] || s < SourceTierRank["rip"] {
		return false, "below_smart_baseline"
	}
	tr := ResolutionRank[strings.ToLower(policy.TargetResolution)]
	if tr > 0 && r > tr {
		return false, "above_target_resolution"
	}
	if policy.StrictResolution && !strings.EqualFold(parsed.Resolution, policy.TargetResolution) {
		return false, "strict_resolution_mismatch"
	}
	if cand.SourceKind == "torrent" && cand.Seeders != nil && *cand.Seeders <= 0 {
		return false, "zero_seeders"
	}
	return true, ""
}

// IsSmartUpgrade checks whether incoming strictly upgrades current without ever downgrading a watchable release to raw.
func IsSmartUpgrade(media MediaIdentity, incoming, current QualitySnapshot, policy SmartPolicy) bool {
	if !policy.AllowUpgrade || TargetMet(current.Resolution, current.SourceTier, policy) {
		return false
	}
	curParsed := ParsedCandidate{SubtitleLanguages: current.SubtitleLanguages, AudioLanguages: current.AudioLanguages}
	incParsed := ParsedCandidate{SubtitleLanguages: incoming.SubtitleLanguages, AudioLanguages: incoming.AudioLanguages}
	// Never replace a watchable release with raw unsubtitled foreign media.
	if Watchable(media, curParsed, policy.WatchableLanguages) && !Watchable(media, incParsed, policy.WatchableLanguages) {
		return false
	}
	nr, ns, okN := QualityVector(incoming.Resolution, incoming.SourceTier)
	cr, cs, okC := QualityVector(current.Resolution, current.SourceTier)
	if !okN || !okC {
		return false
	}
	return nr >= cr && ns >= cs && (nr > cr || ns > cs)
}

// PredictRelease ports MovieClaw smart_waiting.py:
// Uses earlier single-episode publication lags of the same show (recent 8 eps, >=3 samples,
// weighted median + error radius in [1800s, 10800s], mature hit rate >= 80%, not missing last 2 mature eps).
func PredictRelease(
	history []ReleaseFact,
	policy SmartPolicy,
	episode int,
	anchor time.Time,
	now time.Time,
	followingSeries string,
	bestQuality [2]int,
) *ReleasePrediction {
	minValid := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	first := map[int]time.Time{}
	arrivals := map[string]map[int]time.Time{}
	qualities := map[string][2]int{}

	for _, f := range history {
		at := f.PublishedAt.UTC()
		obs := f.ObservedAt.UTC()
		if f.Episode >= episode || obs.After(now) || at.Before(minValid) || at.After(now) {
			continue
		}
		if prev, ok := first[f.Episode]; !ok || at.Before(prev) {
			first[f.Episode] = at
		}
		if f.SeriesKey != "" {
			if arrivals[f.SeriesKey] == nil {
				arrivals[f.SeriesKey] = map[int]time.Time{}
			}
			if prev, ok := arrivals[f.SeriesKey][f.Episode]; !ok || at.Before(prev) {
				arrivals[f.SeriesKey][f.Episode] = at
			}
			qualities[f.SeriesKey] = f.Quality
		}
	}

	if len(first) == 0 {
		return nil
	}
	allEps := make([]int, 0, len(first))
	for ep := range first {
		allEps = append(allEps, ep)
	}
	sort.Ints(allEps)
	recent := allEps
	if len(recent) > 8 {
		recent = recent[len(recent)-8:]
	}

	targetRes := ResolutionRank[strings.ToLower(policy.TargetResolution)]
	targetSrc := SourceTierRank[strings.ToLower(policy.TargetSource)]

	var preds []ReleasePrediction
	for key, rels := range arrivals {
		q := qualities[key]
		isTarget := q[0] >= targetRes && q[1] >= targetSrc
		if !isTarget && (key != followingSeries || q[0] < bestQuality[0] || (q[0] == bestQuality[0] && q[1] < bestQuality[1])) {
			continue
		}
		var samples []int
		for _, ep := range recent {
			if _, ok := rels[ep]; ok {
				samples = append(samples, ep)
			}
		}
		if len(samples) < 3 {
			continue
		}
		lags := make([]float64, len(samples))
		for i, ep := range samples {
			lags[i] = rels[ep].Sub(first[ep]).Seconds()
		}
		center := WeightedMedian(lags)
		maxErr := 0.0
		for i := 2; i < len(lags); i++ {
			e := math.Abs(lags[i] - WeightedMedian(lags[:i]))
			if e > maxErr {
				maxErr = e
			}
		}
		radius := math.Max(1800, maxErr)
		if radius > 10800 {
			continue
		}
		upper := center + radius
		var mature []int
		for _, ep := range recent {
			if now.Sub(first[ep]).Seconds() >= upper {
				mature = append(mature, ep)
			}
		}
		if len(mature) == 0 {
			continue
		}
		hitSet := map[int]bool{}
		hits := 0
		for _, ep := range mature {
			if t, ok := rels[ep]; ok && t.Sub(first[ep]).Seconds() <= upper {
				hitSet[ep] = true
				hits++
			}
		}
		if float64(hits)/float64(len(mature)) < 0.8 {
			continue
		}
		if len(mature) >= 2 && !hitSet[mature[len(mature)-1]] && !hitSet[mature[len(mature)-2]] {
			continue
		}
		purpose := "following"
		if isTarget {
			purpose = "target_quality"
		}
		startOffset := math.Max(0, center-radius)
		preds = append(preds, ReleasePrediction{
			Start:         anchor.UTC().Add(time.Duration(startOffset * float64(time.Second))),
			End:           anchor.UTC().Add(time.Duration(upper * float64(time.Second))),
			Episodes:      samples,
			LagSeconds:    center,
			SeriesKey:     key,
			Purpose:       purpose,
			MatureSamples: len(mature),
			OnTimeSamples: hits,
		})
	}
	if len(preds) == 0 {
		return nil
	}
	sort.Slice(preds, func(i, j int) bool {
		a, b := preds[i], preds[j]
		if (a.Purpose == "target_quality") != (b.Purpose == "target_quality") {
			return a.Purpose == "target_quality"
		}
		if len(a.Episodes) != len(b.Episodes) {
			return len(a.Episodes) > len(b.Episodes)
		}
		if !a.End.Equal(b.End) {
			return a.End.Before(b.End)
		}
		return a.SeriesKey < b.SeriesKey
	})
	best := preds[0]
	return &best
}

// WeightedMedian gives linearly increasing weights (1, 2, ..., n) so newer episodes weigh more.
func WeightedMedian(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	type pair struct {
		val float64
		w   float64
	}
	pairs := make([]pair, len(values))
	total := 0.0
	for i, v := range values {
		w := float64(i + 1)
		pairs[i] = pair{val: v, w: w}
		total += w
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].val < pairs[j].val })
	acc := 0.0
	half := total / 2.0
	for _, p := range pairs {
		acc += p.w
		if acc >= half {
			return p.val
		}
	}
	return pairs[len(pairs)-1].val
}
