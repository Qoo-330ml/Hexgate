package mediasegments

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

const missingRecheckTTL = 7 * 24 * time.Hour

// ResolveResult 描述最终返回给 Emby 客户端的分段集合及其来源标记。
type ResolveResult struct {
	Segments      []ResolvedSegment
	EmbyItems     []EmbySegmentItem
	SourceTag     string // manual | local | merged | upstream | empty
	NeedsBackfill bool
}

// ResolveForItem 按优先级合并分段：
// 1. 手工按季覆盖（media_season_intro_marks，from_episode <= episode 最大命中）覆盖 intro；
// 2. 本地缓存有效分段（media_segments，status == "ok"）；
// 3. 上游 Emby 返回分段（补齐未覆盖的 segment_type）。
func ResolveForItem(store *database.Store, meta ItemMeta, upstream []EmbySegmentItem, now time.Time) ResolveResult {
	byType := make(map[string]ResolvedSegment, 4)
	hasManual := false
	hasLocal := false
	hasLocalAnyRow := false
	hasFreshMissing := false

	// 1. 手工季标覆盖（最高优先级）
	if store != nil && store.DB != nil && store.MediaSegments != nil {
		if mark, err := store.MediaSegments.MatchSeasonIntroMark(
			store.DB,
			meta.CandidateSeriesKeys(),
			meta.TMDBID,
			meta.SeasonNumber,
			meta.EpisodeNumber,
		); err == nil && mark != nil && mark.IntroEndMs > mark.IntroStartMs {
			byType[TypeIntro] = ResolvedSegment{
				ItemID:      meta.ItemID,
				SegmentType: TypeIntro,
				StartMs:     mark.IntroStartMs,
				EndMs:       mark.IntroEndMs,
				Source:      SourceManual,
				Confidence:  1.0,
				Status:      StatusOK,
			}
			hasManual = true
		}

		// 2. 本地缓存分段
		if rows, err := store.MediaSegments.ListByItemID(store.DB, meta.ItemID); err == nil && len(rows) > 0 {
			hasLocalAnyRow = true
			for _, row := range rows {
				if row.Status == StatusMissing && now.Sub(row.CheckedAt) < missingRecheckTTL {
					hasFreshMissing = true
				}
				if row.Status != StatusOK {
					continue
				}
				norm := NormalizeSegmentType(row.SegmentType)
				if norm == "" {
					continue
				}
				if _, exists := byType[norm]; exists {
					continue // 手工季标优先于本地缓存 intro
				}
				byType[norm] = ResolvedSegment{
					ItemID:      meta.ItemID,
					SegmentType: norm,
					StartMs:     row.StartMs,
					EndMs:       row.EndMs,
					Source:      row.Source,
					Confidence:  row.Confidence,
					Status:      StatusOK,
				}
				hasLocal = true
			}
		}
	}

	// 3. 透传合并上游 Emby 分段
	hasUpstream := false
	for _, up := range upstream {
		norm := NormalizeSegmentType(up.Type)
		if norm == "" {
			continue
		}
		if _, exists := byType[norm]; exists {
			continue
		}
		startMs := up.StartTicks / TicksPerMillisecond
		endMs := up.EndTicks / TicksPerMillisecond
		if endMs <= startMs {
			continue
		}
		byType[norm] = ResolvedSegment{
			ItemID:      firstNonEmptyStr(up.ItemID, meta.ItemID),
			SegmentType: norm,
			StartMs:     startMs,
			EndMs:       endMs,
			Source:      SourceUpstream,
			Confidence:  1.0,
			Status:      StatusOK,
		}
		hasUpstream = true
	}

	segments := make([]ResolvedSegment, 0, len(byType))
	for _, seg := range byType {
		segments = append(segments, seg)
	}
	sort.Slice(segments, func(i, j int) bool {
		if segments[i].StartMs != segments[j].StartMs {
			return segments[i].StartMs < segments[j].StartMs
		}
		return segments[i].SegmentType < segments[j].SegmentType
	})

	items := make([]EmbySegmentItem, 0, len(segments))
	for _, seg := range segments {
		items = append(items, EmbySegmentItem{
			ID:         fmt.Sprintf("hg-%s-%s", seg.ItemID, seg.SegmentType),
			ItemID:     seg.ItemID,
			Type:       ToEmbySegmentType(seg.SegmentType),
			StartTicks: seg.StartMs * TicksPerMillisecond,
			EndTicks:   seg.EndMs * TicksPerMillisecond,
		})
	}

	sourceTag := "empty"
	switch {
	case (hasManual || hasLocal) && hasUpstream:
		sourceTag = "merged"
	case hasManual:
		sourceTag = "manual"
	case hasLocal:
		sourceTag = "local"
	case hasUpstream:
		sourceTag = "upstream"
	}

	needsBackfill := meta.CanFetchExternal() && !hasLocal && !hasFreshMissing && !hasLocalAnyRow
	return ResolveResult{
		Segments:      segments,
		EmbyItems:     items,
		SourceTag:     sourceTag,
		NeedsBackfill: needsBackfill,
	}
}

// MergeChaptersJSON 为不原生支持 /MediaSegments 的兼容客户端，按需在 Emby 条目 JSON 的 Chapters 数组中注入跳过标记。
func MergeChaptersJSON(body []byte, segments []ResolvedSegment) ([]byte, bool) {
	if len(body) == 0 || len(segments) == 0 {
		return body, false
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil || payload == nil {
		return body, false
	}

	var chapters []map[string]any
	if existing, ok := payload["Chapters"].([]any); ok {
		for _, elem := range existing {
			if m, ok := elem.(map[string]any); ok {
				chapters = append(chapters, m)
			}
		}
	}

	hasMarker := func(markerType string) bool {
		for _, ch := range chapters {
			if mt, _ := ch["MarkerType"].(string); strings.EqualFold(mt, markerType) {
				return true
			}
		}
		return false
	}

	changed := false
	for _, seg := range segments {
		if seg.Status != StatusOK || seg.EndMs <= seg.StartMs {
			continue
		}
		switch seg.SegmentType {
		case TypeIntro:
			if !hasMarker("IntroStart") {
				chapters = append(chapters, map[string]any{
					"StartPositionTicks": seg.StartMs * TicksPerMillisecond,
					"Name":               "Intro",
					"MarkerType":         "IntroStart",
				})
				changed = true
			}
			if !hasMarker("IntroEnd") {
				chapters = append(chapters, map[string]any{
					"StartPositionTicks": seg.EndMs * TicksPerMillisecond,
					"Name":               "Intro End",
					"MarkerType":         "IntroEnd",
				})
				changed = true
			}
		case TypeCredits:
			if !hasMarker("CreditsStart") {
				chapters = append(chapters, map[string]any{
					"StartPositionTicks": seg.StartMs * TicksPerMillisecond,
					"Name":               "Credits",
					"MarkerType":         "CreditsStart",
				})
				changed = true
			}
		}
	}
	if !changed {
		return body, false
	}

	sort.SliceStable(chapters, func(i, j int) bool {
		ti, _ := numberField(chapters[i], "StartPositionTicks")
		tj, _ := numberField(chapters[j], "StartPositionTicks")
		return ti < tj
	})
	payload["Chapters"] = chapters
	out, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return out, true
}
