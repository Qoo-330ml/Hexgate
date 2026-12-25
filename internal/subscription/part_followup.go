package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
)

const (
	// defaultPartFollowupWindow keeps passive RSS & follow-up checks alive for 7 days after
	// a partial episode (e.g. S09E01.Part1) lands, so delayed Part2/Part3 releases are caught
	// automatically without keeping completed subscriptions awake indefinitely.
	defaultPartFollowupWindow = 7 * 24 * time.Hour
	maxTrackedEpisodeParts    = 3
)

func mergeUniqueParts(existing, incoming []int) []int {
	seen := make(map[int]bool, len(existing)+len(incoming))
	out := make([]int, 0, len(existing)+len(incoming))
	for _, p := range existing {
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range incoming {
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Ints(out)
	return out
}

func hasPartNum(parts []int, target int) bool {
	if target <= 0 {
		return false
	}
	for _, p := range parts {
		if p == target {
			return true
		}
	}
	return false
}

func hasActivePartFollowupWindow(w database.SubscriptionWantedItem, now time.Time) bool {
	if w.Status != database.WantedStatusFulfilled {
		return false
	}
	sel := decodeSelectionState(w.SelectionStateJSON)
	if sel == nil || len(sel.FulfilledParts) == 0 || sel.PartWindowUntil == nil {
		return false
	}
	return sel.PartWindowUntil.After(now)
}

func (s *Service) subscriptionHasActivePartFollowup(subID uint) bool {
	if s == nil || s.store == nil || s.store.Subscriptions == nil {
		return false
	}
	items, err := s.store.Subscriptions.ListWantedBySubscription(s.store.DB, subID, true)
	if err != nil {
		return false
	}
	now := s.now()
	for _, w := range items {
		if hasActivePartFollowupWindow(w, now) {
			return true
		}
	}
	return false
}

// resolveActivePartsByUnit determines which episode part number(s) a delivery brings for each claimed unit.
// Returning nil for a unit means a full/non-part episode (or season pack) was delivered.
func resolveActivePartsByUnit(
	sc scoredCandidate,
	selectedFileNames []string,
	units []database.SubscriptionWantedItem,
) map[uint][]int {
	out := make(map[uint][]int, len(units))
	if len(units) == 0 {
		return out
	}

	if len(selectedFileNames) > 0 {
		byKey := make(map[[2]int]uint, len(units))
		singleSeason := 0
		seasonsSeen := map[int]struct{}{}
		for _, u := range units {
			byKey[[2]int{u.SeasonNumber, u.EpisodeNumber}] = u.ID
			seasonsSeen[u.SeasonNumber] = struct{}{}
			singleSeason = u.SeasonNumber
		}
		if len(seasonsSeen) != 1 {
			singleSeason = 0
		}

		sawFull := map[uint]bool{}
		partsByUnit := map[uint][]int{}
		for _, name := range selectedFileNames {
			pf := matcher.ParseCandidate(matcher.CandidateInput{Title: name})
			if pf.IsVarietyExtra {
				continue
			}
			sn := pf.Season
			if !pf.SeasonExplicit && sn <= 0 {
				if sc.parsed.Season > 0 {
					sn = sc.parsed.Season
				} else if singleSeason > 0 {
					sn = singleSeason
				} else {
					sn = 1
				}
			}
			for _, ep := range pf.Episodes {
				uid, ok := byKey[[2]int{sn, ep}]
				if !ok {
					continue
				}
				if pf.EpisodePartNum > 0 {
					partsByUnit[uid] = append(partsByUnit[uid], pf.EpisodePartNum)
				} else {
					sawFull[uid] = true
				}
			}
		}
		for _, u := range units {
			if sawFull[u.ID] {
				continue
			}
			if pts := mergeUniqueParts(nil, partsByUnit[u.ID]); len(pts) > 0 {
				out[u.ID] = pts
			}
		}
		if len(out) > 0 || len(sawFull) > 0 {
			return out
		}
	}

	if !sc.parsed.IsSeasonPack && sc.parsed.EpisodePartNum > 0 {
		for _, u := range units {
			out[u.ID] = []int{sc.parsed.EpisodePartNum}
		}
	}
	return out
}

// stampActivePartsOnWanted records the in-flight part number(s) into SelectionStateJSON
// while preserving any existing FulfilledParts / PartFollowupPending / UpgradePending metadata.
func (s *Service) stampActivePartsOnWanted(
	claimedIDs []uint,
	sc scoredCandidate,
	selectedFileNames []string,
	units []database.SubscriptionWantedItem,
) {
	if s == nil || s.store == nil || s.store.DB == nil || len(claimedIDs) == 0 {
		return
	}
	activeByUnit := resolveActivePartsByUnit(sc, selectedFileNames, units)
	if len(activeByUnit) == 0 {
		return
	}
	var items []database.SubscriptionWantedItem
	if err := s.store.DB.Where("id IN ?", claimedIDs).Find(&items).Error; err != nil {
		return
	}
	now := s.now()
	for _, it := range items {
		pts := activeByUnit[it.ID]
		if len(pts) == 0 {
			continue
		}
		sel := decodeSelectionState(it.SelectionStateJSON)
		if sel == nil {
			sel = &WantedSelectionState{}
		}
		sel.ActivePartNums = mergeUniqueParts(sel.ActivePartNums, pts)
		_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", it.ID).Updates(map[string]any{
			"selection_state_json": encodeSelectionState(sel),
			"updated_at":           now,
		}).Error
	}
}

// commitPartStateOnFulfilled merges ActivePartNums into FulfilledParts when a unit reaches fulfilled,
// or clears stale part tracking when a full non-part episode lands.
func commitPartStateOnFulfilled(sel *WantedSelectionState, organizedPath string, now time.Time) *WantedSelectionState {
	var extraParts []int
	if strings.TrimSpace(organizedPath) != "" {
		pf := matcher.ParseCandidate(matcher.CandidateInput{Title: organizedPath})
		if !pf.IsVarietyExtra && pf.EpisodePartNum > 0 {
			extraParts = []int{pf.EpisodePartNum}
		}
	}

	var incoming []int
	if sel != nil {
		incoming = mergeUniqueParts(sel.ActivePartNums, extraParts)
	} else {
		incoming = extraParts
	}

	if len(incoming) > 0 {
		next := &WantedSelectionState{}
		if sel != nil {
			*next = *sel
		}
		next.FulfilledParts = mergeUniqueParts(next.FulfilledParts, incoming)
		next.ActivePartNums = nil
		next.PartFollowupPending = false
		next.Phase = ""
		next.AnchorAt = nil
		next.WaitUntil = nil
		next.ExpectedImportAt = nil
		next.BestCandidateTitle = ""
		next.BestCandidateQuality = ""
		next.BestSeriesKey = ""
		next.Prediction = nil
		if !next.UpgradePending && next.PendingDeletionID == 0 {
			next.Reason = fmt.Sprintf("已收齐分片 %s，等待同集其余分片", formatPartListLabel(next.FulfilledParts))
		}
		if len(next.FulfilledParts) < maxTrackedEpisodeParts {
			until := now.UTC().Add(defaultPartFollowupWindow)
			next.PartWindowUntil = &until
		} else {
			next.PartWindowUntil = nil
			if !next.UpgradePending && next.PendingDeletionID == 0 {
				next.Reason = fmt.Sprintf("已收齐分片 %s", formatPartListLabel(next.FulfilledParts))
			}
		}
		return next
	}

	// Delivered a full/non-part episode: preserve only upgrade/pending-deletion metadata if present.
	if sel != nil && (sel.UpgradePending || sel.PendingDeletionID > 0) {
		next := *sel
		next.FulfilledParts = nil
		next.ActivePartNums = nil
		next.PartFollowupPending = false
		next.PartWindowUntil = nil
		return &next
	}
	return nil
}

func formatPartListLabel(parts []int) string {
	if len(parts) == 0 {
		return ""
	}
	labels := make([]string, 0, len(parts))
	for _, p := range parts {
		labels = append(labels, fmt.Sprintf("Part%d", p))
	}
	return strings.Join(labels, "/")
}

// revertPartFollowupUnit restores a unit that failed while fetching a follow-up part
// back to fulfilled with its earlier FulfilledParts and window intact.
func (s *Service) revertPartFollowupUnit(w database.SubscriptionWantedItem, now time.Time) bool {
	sel := decodeSelectionState(w.SelectionStateJSON)
	if sel == nil || !sel.PartFollowupPending {
		return false
	}
	restored := &WantedSelectionState{
		FulfilledParts:  mergeUniqueParts(nil, sel.FulfilledParts),
		PartWindowUntil: sel.PartWindowUntil,
	}
	if len(restored.FulfilledParts) > 0 {
		restored.Reason = fmt.Sprintf("已收齐分片 %s，等待同集其余分片", formatPartListLabel(restored.FulfilledParts))
	} else {
		restored = nil
	}
	_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", w.ID).Updates(map[string]any{
		"status":               database.WantedStatusFulfilled,
		"selection_state_json": encodeSelectionState(restored),
		"active_attempt_id":    nil,
		"pipeline_job_id":      nil,
		"updated_at":           now,
	}).Error
	return true
}

func (s *Service) hasDeliveredCandidateForSubscription(subID uint, fingerprint, infoHash string) bool {
	if s == nil || s.store == nil || s.store.DB == nil {
		return false
	}
	fp := strings.TrimSpace(fingerprint)
	ih := strings.ToLower(strings.TrimSpace(infoHash))
	if fp == "" && ih == "" {
		return false
	}
	statuses := []string{
		database.AttemptStatusSubmitting,
		database.AttemptStatusActive,
		database.AttemptStatusUploading,
		database.AttemptStatusImported,
		database.AttemptStatusCompleted,
		database.AttemptStatusCleanupPending,
		database.AttemptStatusRetained,
	}
	q := s.store.DB.Model(&database.SubscriptionAttempt{}).
		Where("subscription_id = ? AND status IN ?", subID, statuses)
	switch {
	case fp != "" && ih != "":
		q = q.Where("(candidate_fingerprint = ? OR (info_hash != '' AND LOWER(info_hash) = ?))", fp, ih)
	case fp != "":
		q = q.Where("candidate_fingerprint = ?", fp)
	default:
		q = q.Where("info_hash != '' AND LOWER(info_hash) = ?", ih)
	}
	var count int64
	if err := q.Count(&count).Error; err != nil {
		return false
	}
	return count > 0
}

// evaluateEpisodePartFollowup scans already-fulfilled TV units that only have partial episode parts
// (e.g. Part1) and automatically dispatches missing sibling parts (e.g. Part2/Part3) without ever
// triggering upgrade deletion of earlier parts.
func (s *Service) evaluateEpisodePartFollowup(
	ctx context.Context,
	sub *database.Subscription,
	media *database.MediaItem,
	seasons []database.MediaSeason,
	candidates []database.ResourceCandidate,
) (dispatched int, usedMethods []string, warnings []string) {
	return s.evaluateEpisodePartFollowupWithOrder(ctx, sub, media, seasons, candidates, s.effectiveDeliveryOrder(sub), true, -1)
}

func (s *Service) evaluateEpisodePartFollowupWithOrder(
	ctx context.Context,
	sub *database.Subscription,
	media *database.MediaItem,
	seasons []database.MediaSeason,
	candidates []database.ResourceCandidate,
	deliveryOrder []string,
	allowPaidLazyUnlock bool,
	maxSourceRank int,
) (dispatched int, usedMethods []string, warnings []string) {
	if media == nil || media.Kind != "tv" || len(candidates) == 0 || len(deliveryOrder) == 0 {
		return 0, nil, nil
	}
	candidates = s.filterCandidatesForSubscription(sub, candidates)
	if len(candidates) == 0 {
		return 0, nil, nil
	}
	sourceRankMap, _, customSourceOrder := s.subscriptionSourcePriorityMap(sub)

	allWanted, err := s.store.Subscriptions.ListWantedBySubscription(s.store.DB, sub.ID, true)
	if err != nil || len(allWanted) == 0 {
		return 0, nil, nil
	}

	var partUnits []database.SubscriptionWantedItem
	fulfilledPartsByUnit := map[uint][]int{}
	stateByUnit := map[uint]*WantedSelectionState{}
	for _, w := range allWanted {
		if w.Status != database.WantedStatusFulfilled {
			continue
		}
		sel := decodeSelectionState(w.SelectionStateJSON)
		if sel == nil || len(sel.FulfilledParts) == 0 {
			continue
		}
		partUnits = append(partUnits, w)
		fulfilledPartsByUnit[w.ID] = mergeUniqueParts(nil, sel.FulfilledParts)
		stateByUnit[w.ID] = sel
	}
	if len(partUnits) == 0 {
		return 0, nil, nil
	}

	ident := mediaIdentityFromDB(media, seasons)
	prepIdent := matcher.PrepareMediaIdentity(ident)
	storageID := s.resolveTargetStorageID(sub)
	storageProvider := ""
	if s.delivery != nil && storageID != "" {
		storageProvider = s.delivery.StorageProvider(storageID)
	}
	hasDownloader := s.downloaders != nil && s.resolveDownloaderID(sub) != ""
	resolveSourceType := s.newSourcePluginTypeResolver()
	ptVerifyMeta := s.ptVerifyRSSMetadata()
	blacklistedFPs, _ := s.store.Subscriptions.ListBlacklistedFingerprints(s.store.DB, sub.ID)
	deliveredFPs, deliveredHashes, _ := s.store.Subscriptions.ListDeliveredKeysForSubscription(s.store.DB, sub.ID)
	lockedBySeason := map[int]string{}
	for _, w := range partUnits {
		if _, ok := lockedBySeason[w.SeasonNumber]; !ok {
			lockedBySeason[w.SeasonNumber] = seasonLockedSeriesKey(allWanted, w.SeasonNumber)
		}
	}

	var spec *matcher.RuleSetSpec
	if sub.SelectionMode == database.SelectionModeRule {
		if sub.RuleSetID == nil || *sub.RuleSetID == 0 {
			return 0, nil, []string{"订阅为规则模式但未绑定规则组，跳过同集分片追更以避免绕过规则护栏"}
		}
		rs, rErr := s.store.Subscriptions.GetRuleSetByID(s.store.DB, *sub.RuleSetID)
		if rErr != nil || rs == nil {
			return 0, nil, []string{fmt.Sprintf("加载绑定规则组 #%d 失败，跳过同集分片追更: %v", *sub.RuleSetID, rErr)}
		}
		v, dErr := decodeRuleSetStrict(*rs)
		if dErr != nil {
			return 0, nil, []string{fmt.Sprintf("规则组 #%d 配置 JSON 损坏，跳过同集分片追更: %v", rs.ID, dErr)}
		}
		spec = &v.Spec
	}
	smartPolicy := matcher.DefaultSmartPolicy()
	if mem, mErr := s.GetSmartMemory(); mErr == nil {
		smartPolicy = mem.Defaults
	}
	if strings.TrimSpace(sub.SmartPolicyJSON) != "" && sub.SmartPolicyJSON != "{}" {
		_ = json.Unmarshal([]byte(sub.SmartPolicyJSON), &smartPolicy)
	}

	scored := make([]scoredCandidate, 0, 8)
	detailHydrations := 0
	const maxPartDetailHydrations = 3
	for idx := range candidates {
		cand := candidates[idx]
		if _, bl := blacklistedFPs[cand.Fingerprint]; bl {
			continue
		}
		if cand.Fingerprint != "" {
			if _, ok := deliveredFPs[cand.Fingerprint]; ok {
				continue
			}
		}
		if cand.InfoHash != "" {
			if _, ok := deliveredHashes[strings.ToLower(strings.TrimSpace(cand.InfoHash))]; ok {
				continue
			}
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
		if parsed.IsSeasonPack || parsed.EpisodePartNum <= 0 {
			continue
		}
		idMatch := matcher.MatchPreparedIdentity(prepIdent, candIn, parsed)
		if !idMatch.Matched || idMatch.IDConflict {
			continue
		}
		matchedAll := matchCandidateToPendingUnits(media.Kind, cand, parsed, idMatch, seasons, partUnits)
		if len(matchedAll) == 0 {
			continue
		}

		missingUnits := make([]database.SubscriptionWantedItem, 0, len(matchedAll))
		for _, u := range matchedAll {
			if !hasPartNum(fulfilledPartsByUnit[u.ID], parsed.EpisodePartNum) {
				missingUnits = append(missingUnits, u)
			}
		}
		if len(missingUnits) == 0 {
			continue
		}

		var verdict matcher.RuleVerdict
		if spec != nil {
			verdict = matcher.EvaluateRuleSet(candIn, parsed, *spec)
			if needsRuleDetailHydration(cand, *spec, verdict) && detailHydrations < maxPartDetailHydrations && ptVerifyMeta {
				detailHydrations++
				if hydrated, hErr := s.hydrateTorrentCandidateMetadata(ctx, &cand); hErr == nil && hydrated {
					candidates[idx] = cand
					candIn.DownloadFactor = cand.DownloadFactor
					candIn.HitAndRun = cand.HitAndRun
					candIn.Seeders = cand.Seeders
					candIn.IMDbID = cand.IMDbID
					candIn.DoubanID = cand.DoubanID
					verdict = matcher.EvaluateRuleSet(candIn, parsed, *spec)
				}
			}
			if !verdict.Accepted {
				continue
			}
		} else {
			ok, _ := matcher.SmartEligible(candIn, parsed, smartPolicy)
			if !ok || !matcher.Watchable(ident, parsed, smartPolicy.WatchableLanguages) {
				continue
			}
			if cand.SourceKind == "torrent" && (cand.Seeders == nil || cand.HitAndRun == nil) && detailHydrations < maxPartDetailHydrations && ptVerifyMeta {
				detailHydrations++
				if hydrated, hErr := s.hydrateTorrentCandidateMetadata(ctx, &cand); hErr == nil && hydrated {
					candidates[idx] = cand
					candIn.DownloadFactor = cand.DownloadFactor
					candIn.HitAndRun = cand.HitAndRun
					candIn.Seeders = cand.Seeders
					if ok2, _ := matcher.SmartEligible(candIn, parsed, smartPolicy); !ok2 {
						continue
					}
				}
			}
			r, sRank, _ := matcher.QualityVector(parsed.Resolution, parsed.SourceTier)
			score := float64(r*100 + sRank*10)
			if locked := lockedBySeason[missingUnits[0].SeasonNumber]; locked != "" && matcher.SeriesKey(parsed) == locked {
				score += 12
			}
			verdict = matcher.RuleVerdict{Accepted: true, Score: score}
		}

		srcRank := 0
		if customSourceOrder {
			var matchedSrc bool
			srcRank, matchedSrc = resolveCandidateSourceRank(cand, sourceRankMap)
			if !matchedSrc {
				continue
			}
			if maxSourceRank >= 0 && srcRank > maxSourceRank {
				continue
			}
		}
		method, tierRank := resolveDeliveryMethodForCandidate(cand, deliveryOrder, storageProvider, s.delivery, storageID, hasDownloader, allowPaidLazyUnlock, resolveSourceType(cand.SourceInstanceID))
		if method == "" {
			continue
		}
		scored = append(scored, scoredCandidate{
			cand:         cand,
			parsed:       parsed,
			identity:     idMatch,
			verdict:      verdict,
			matchedUnits: missingUnits,
			method:       method,
			tierRank:     tierRank,
			sourceRank:   srcRank,
		})
	}

	if len(scored) == 0 {
		return 0, nil, nil
	}

	sort.Slice(scored, func(i, j int) bool {
		if customSourceOrder && scored[i].sourceRank != scored[j].sourceRank {
			return scored[i].sourceRank < scored[j].sourceRank
		}
		if scored[i].tierRank != scored[j].tierRank {
			return scored[i].tierRank < scored[j].tierRank
		}
		// Prefer earlier missing part first (e.g. Part2 before Part3) when quality is comparable,
		// and higher quality first for the same part.
		if scored[i].parsed.EpisodePartNum == scored[j].parsed.EpisodePartNum && scored[i].verdict.Score != scored[j].verdict.Score {
			return scored[i].verdict.Score > scored[j].verdict.Score
		}
		if scored[i].parsed.EpisodePartNum != scored[j].parsed.EpisodePartNum {
			return scored[i].parsed.EpisodePartNum < scored[j].parsed.EpisodePartNum
		}
		if scored[i].verdict.Score != scored[j].verdict.Score {
			return scored[i].verdict.Score > scored[j].verdict.Score
		}
		ci, cj := candidateEffectiveUnlockCost(scored[i].cand), candidateEffectiveUnlockCost(scored[j].cand)
		if ci != cj {
			return ci < cj
		}
		return scored[i].cand.ID > scored[j].cand.ID
	})

	// Track live unit state so synchronous deliveries (e.g. cloud_share / hexpool_rapid)
	// can chain Part2 -> Part3 in the same round, while async deliveries (e.g. pt_upload)
	// lock the unit until the current part finishes and transitions back to fulfilled.
	unitByID := make(map[uint]database.SubscriptionWantedItem, len(partUnits))
	for _, u := range partUnits {
		unitByID[u.ID] = u
	}
	rateGuard := newCloudRateLimitGuard(ctx)

	for _, sc := range scored {
		if ctx.Err() != nil {
			break
		}
		partNum := sc.parsed.EpisodePartNum
		activeUnits := make([]database.SubscriptionWantedItem, 0, len(sc.matchedUnits))
		for _, u := range sc.matchedUnits {
			cur, ok := unitByID[u.ID]
			if !ok || cur.Status != database.WantedStatusFulfilled {
				continue
			}
			if hasPartNum(fulfilledPartsByUnit[u.ID], partNum) {
				continue
			}
			activeUnits = append(activeUnits, cur)
		}
		if len(activeUnits) == 0 {
			continue
		}
		if sc.method == "pt_upload" {
			activeUnits = rateGuard.filterForPT(activeUnits)
			if len(activeUnits) == 0 {
				continue
			}
		}

		stagedIDs := make([]uint, 0, len(activeUnits))
		prevStates := make(map[uint]string, len(activeUnits))
		now := s.now()
		for i := range activeUnits {
			u := activeUnits[i]
			prevStates[u.ID] = u.SelectionStateJSON
			prevSel := stateByUnit[u.ID]
			existingParts := mergeUniqueParts(nil, fulfilledPartsByUnit[u.ID])
			var windowUntil *time.Time
			if prevSel != nil && prevSel.PartWindowUntil != nil {
				t := prevSel.PartWindowUntil.UTC()
				windowUntil = &t
			}
			st := &WantedSelectionState{
				Phase:               "part_followup",
				Reason:              fmt.Sprintf("同集分片追更：补抓 Part%d（已有 %s）", partNum, formatPartListLabel(existingParts)),
				FulfilledParts:      existingParts,
				ActivePartNums:      []int{partNum},
				PartFollowupPending: true,
				PartWindowUntil:     windowUntil,
			}
			res := s.store.DB.Model(&database.SubscriptionWantedItem{}).
				Where("id = ? AND status = ?", u.ID, database.WantedStatusFulfilled).
				Updates(map[string]any{
					"status":               database.WantedStatusWanted,
					"selection_state_json": encodeSelectionState(st),
					"updated_at":           now,
				})
			if res.Error == nil && res.RowsAffected == 1 {
				u.Status = database.WantedStatusWanted
				u.SelectionStateJSON = encodeSelectionState(st)
				activeUnits[i] = u
				stagedIDs = append(stagedIDs, u.ID)
			}
		}
		if len(stagedIDs) == 0 {
			continue
		}

		nDispatched, dErr := s.executeCloudDelivery(ctx, sub, media, seasons, storageID, sc, activeUnits)
		if dErr != nil || nDispatched == 0 {
			for _, id := range stagedIDs {
				_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", id).Updates(map[string]any{
					"status":               database.WantedStatusFulfilled,
					"selection_state_json": prevStates[id],
					"updated_at":           s.now(),
				}).Error
			}
			if dErr != nil {
				if ctx.Err() != nil || errors.Is(dErr, context.Canceled) {
					break
				}
				if sc.method != "pt_upload" && isCloudChannelRateLimitError(dErr) {
					rateGuard.record(activeUnits, dErr.Error())
				}
				warnings = append(warnings, fmt.Sprintf("同集分片追更投递失败(%s): %v", sc.cand.Title, dErr))
			}
			continue
		}

		// Refresh DB state for staged units: rollback any unclaimed unit to fulfilled,
		// and update unitByID / fulfilledPartsByUnit for sync-completed units so Part3 can chain immediately.
		var refreshed []database.SubscriptionWantedItem
		if qErr := s.store.DB.Where("id IN ?", stagedIDs).Find(&refreshed).Error; qErr == nil {
			for _, rw := range refreshed {
				if rw.Status == database.WantedStatusWanted {
					_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).
						Where("id = ? AND status = ?", rw.ID, database.WantedStatusWanted).
						Updates(map[string]any{
							"status":               database.WantedStatusFulfilled,
							"selection_state_json": prevStates[rw.ID],
							"updated_at":           s.now(),
						}).Error
					rw.Status = database.WantedStatusFulfilled
					rw.SelectionStateJSON = prevStates[rw.ID]
				}
				unitByID[rw.ID] = rw
				sel := decodeSelectionState(rw.SelectionStateJSON)
				stateByUnit[rw.ID] = sel
				if sel != nil {
					fulfilledPartsByUnit[rw.ID] = mergeUniqueParts(nil, sel.FulfilledParts)
				}
			}
		}

		dispatched += nDispatched
		usedMethods = appendUniqueString(usedMethods, sc.method)
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: sub.ID,
			EventType:      "episode_part_followup_dispatched",
			Summary:        fmt.Sprintf("发现同集缺失分片（Part%d），已自动启动分片追更（%s，%d 单元）: %s", partNum, sc.method, nDispatched, sc.cand.Title),
		})
	}
	return dispatched, usedMethods, warnings
}
