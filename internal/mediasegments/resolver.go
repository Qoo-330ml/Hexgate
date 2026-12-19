package mediasegments

import (
	"bytes"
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

// EmbyItemHead 仅提取 Emby BaseItemDto 中用于解析片头片尾的轻量元数据字段，
// 避免在剧集详情与列表热路径中把庞大的 MediaSources/People/Overview 全量反序列化为 map[string]any。
type EmbyItemHead struct {
	ID                string            `json:"Id"`
	Type              string            `json:"Type"`
	Name              string            `json:"Name"`
	SeriesID          string            `json:"SeriesId"`
	SeriesName        string            `json:"SeriesName"`
	ParentIndexNumber int               `json:"ParentIndexNumber"`
	IndexNumber       int               `json:"IndexNumber"`
	RunTimeTicks      int64             `json:"RunTimeTicks"`
	ProviderIds       map[string]string `json:"ProviderIds"`
}

// ParseEmbyItemHead 从单条 Emby BaseItemDto JSON 中提取轻量元数据头。
func ParseEmbyItemHead(raw []byte) (EmbyItemHead, bool) {
	if len(raw) == 0 {
		return EmbyItemHead{}, false
	}
	return parseEmbyItemHeadFast(raw)
}

func hasInjectableSegments(segments []ResolvedSegment) bool {
	for _, seg := range segments {
		if seg.Status != StatusOK || seg.EndMs <= seg.StartMs {
			continue
		}
		if seg.SegmentType == TypeIntro || seg.SegmentType == TypeCredits {
			return true
		}
	}
	return false
}

// MergeChaptersJSON 在 Emby 单条目 JSON 的 Chapters 数组中注入 IntroStart / IntroEnd / CreditsStart 跳过标记。
// 通过线性字节扫描直接定位顶层 "Chapters" 值区间，仅反序列化/序列化 Chapters 数组并原位拼接，
// 避免反序列化或重编码庞大的 MediaSources / People / Overview 字段。
func MergeChaptersJSON(body []byte, segments []ResolvedSegment) ([]byte, bool) {
	if len(body) == 0 || !hasInjectableSegments(segments) {
		return body, false
	}
	valStart, valEnd, closeBrace, hasAnyField, found, ok := findTopLevelJSONField(body, "Chapters")
	if !ok {
		return body, false
	}
	var chapters []map[string]any
	if found {
		rawChapters := bytes.TrimSpace(body[valStart:valEnd])
		if len(rawChapters) > 0 && rawChapters[0] == '[' {
			if err := json.Unmarshal(rawChapters, &chapters); err != nil {
				return body, false
			}
		} else if !bytes.Equal(rawChapters, []byte("null")) {
			return body, false
		}
	}
	merged, changed := mergeChaptersSlice(chapters, segments)
	if !changed {
		return body, false
	}
	chaptersRaw, err := json.Marshal(merged)
	if err != nil {
		return body, false
	}

	if found {
		out := make([]byte, 0, len(body)-(valEnd-valStart)+len(chaptersRaw))
		out = append(out, body[:valStart]...)
		out = append(out, chaptersRaw...)
		out = append(out, body[valEnd:]...)
		return out, true
	}

	prefix := `,"Chapters":`
	if !hasAnyField {
		prefix = `"Chapters":`
	}
	out := make([]byte, 0, len(body)+len(prefix)+len(chaptersRaw))
	out = append(out, body[:closeBrace]...)
	out = append(out, prefix...)
	out = append(out, chaptersRaw...)
	out = append(out, body[closeBrace:]...)
	return out, true
}

// MergeChaptersIntoItemsListRaw 为 Emby 剧集列表 / NextUp / Resume 等 {"Items": [...]} 响应批量注入 Chapters 标记。
// 单遍扫描定位 Items 元素字节切片并提取轻量 EmbyItemHead，仅对真正需要修改 Chapters 的元素做局部字节拼接，
// 未命中的电影/剧集与外层字段按原始字节直拷（零反序列化、零 compact 重扫描）。
func MergeChaptersIntoItemsListRaw(body []byte, resolveBatch func(heads []EmbyItemHead) [][]ResolvedSegment) ([]byte, bool) {
	if len(body) == 0 || resolveBatch == nil {
		return body, false
	}
	itemsStart, itemsEnd, _, _, found, ok := findTopLevelJSONField(body, "Items")
	if !ok || !found {
		return body, false
	}
	itemsSlice := body[itemsStart:itemsEnd]
	spans, ok := scanJSONArrayElementSpans(itemsSlice)
	if !ok || len(spans) == 0 {
		return body, false
	}

	heads := make([]EmbyItemHead, len(spans))
	for i, sp := range spans {
		if h, ok := parseEmbyItemHeadFast(itemsSlice[sp[0]:sp[1]]); ok {
			heads[i] = h
		}
	}

	segsByIdx := resolveBatch(heads)
	if len(segsByIdx) == 0 {
		return body, false
	}

	var replaced [][]byte
	anyChanged := false
	deltaBytes := 0
	limit := len(spans)
	if len(segsByIdx) < limit {
		limit = len(segsByIdx)
	}
	for i := 0; i < limit; i++ {
		if !hasInjectableSegments(segsByIdx[i]) {
			continue
		}
		rawItem := itemsSlice[spans[i][0]:spans[i][1]]
		if mergedItem, changed := MergeChaptersJSON(rawItem, segsByIdx[i]); changed {
			if replaced == nil {
				replaced = make([][]byte, len(spans))
			}
			replaced[i] = mergedItem
			deltaBytes += len(mergedItem) - len(rawItem)
			anyChanged = true
		}
	}
	if !anyChanged {
		return body, false
	}

	outSize := len(body) + deltaBytes
	if outSize < len(body) {
		outSize = len(body)
	}
	out := make([]byte, 0, outSize)
	cursor := 0
	for i, sp := range spans {
		if replaced[i] == nil {
			continue
		}
		absStart := itemsStart + sp[0]
		absEnd := itemsStart + sp[1]
		out = append(out, body[cursor:absStart]...)
		out = append(out, replaced[i]...)
		cursor = absEnd
	}
	out = append(out, body[cursor:]...)
	return out, true
}

// MergeChaptersIntoItemsListJSON 为 Emby 剧集列表 / NextUp / Resume 等 {"Items": [...]} 响应批量注入 Chapters 标记。
func MergeChaptersIntoItemsListJSON(body []byte, resolveFn func(item map[string]any) []ResolvedSegment) ([]byte, bool) {
	if len(body) == 0 || resolveFn == nil {
		return body, false
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return body, false
	}
	itemsRaw, ok := envelope["Items"]
	if !ok || len(itemsRaw) == 0 || string(itemsRaw) == "null" {
		return body, false
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(itemsRaw, &rawItems); err != nil || len(rawItems) == 0 {
		return body, false
	}

	anyChanged := false
	for i, raw := range rawItems {
		var itemMap map[string]any
		if err := json.Unmarshal(raw, &itemMap); err != nil || itemMap == nil {
			continue
		}
		segs := resolveFn(itemMap)
		if !hasInjectableSegments(segs) {
			continue
		}
		if MergeChaptersIntoMap(itemMap, segs) {
			if encoded, err := json.Marshal(itemMap); err == nil {
				rawItems[i] = encoded
				anyChanged = true
			}
		}
	}
	if !anyChanged {
		return body, false
	}
	newItemsRaw, err := json.Marshal(rawItems)
	if err != nil {
		return body, false
	}
	envelope["Items"] = newItemsRaw
	out, err := json.Marshal(envelope)
	if err != nil {
		return body, false
	}
	return out, true
}

// MergeChaptersIntoMap 原地将片头片尾分段合并入单条 Emby BaseItemDto 的 Chapters 字段。
// 手工季标（source=manual）会覆盖已有的 IntroStart/IntroEnd；自动源仅在缺少对应 MarkerType 时补齐。
func MergeChaptersIntoMap(payload map[string]any, segments []ResolvedSegment) bool {
	if payload == nil || !hasInjectableSegments(segments) {
		return false
	}
	var chapters []map[string]any
	if existing, ok := payload["Chapters"].([]any); ok {
		chapters = make([]map[string]any, 0, len(existing)+3)
		for _, elem := range existing {
			if m, ok := elem.(map[string]any); ok {
				chapters = append(chapters, m)
			}
		}
	}
	merged, changed := mergeChaptersSlice(chapters, segments)
	if !changed {
		return false
	}
	payload["Chapters"] = merged
	return true
}

func mergeChaptersSlice(chapters []map[string]any, segments []ResolvedSegment) ([]map[string]any, bool) {
	// 过滤掉上游可能包含的 null 章节元素，防止后续写 ChapterIndex 触发 nil map panic。
	if len(chapters) > 0 {
		clean := chapters[:0]
		for _, ch := range chapters {
			if ch != nil {
				clean = append(clean, ch)
			}
		}
		chapters = clean
	}

	hasMarker := func(markerType string) bool {
		for _, ch := range chapters {
			if mt, _ := ch["MarkerType"].(string); strings.EqualFold(mt, markerType) {
				return true
			}
		}
		return false
	}
	removeMarker := func(markerType string) bool {
		filtered := chapters[:0]
		removed := false
		for _, ch := range chapters {
			if mt, _ := ch["MarkerType"].(string); strings.EqualFold(mt, markerType) {
				removed = true
				continue
			}
			filtered = append(filtered, ch)
		}
		chapters = filtered
		return removed
	}

	changed := false
	for _, seg := range segments {
		if seg.Status != StatusOK || seg.EndMs <= seg.StartMs {
			continue
		}
		isManual := seg.Source == SourceManual
		switch seg.SegmentType {
		case TypeIntro:
			if isManual {
				removeMarker("IntroStart")
				removeMarker("IntroEnd")
			}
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
			if isManual {
				removeMarker("CreditsStart")
			}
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
		return chapters, false
	}

	sort.SliceStable(chapters, func(i, j int) bool {
		ti, _ := numberField(chapters[i], "StartPositionTicks")
		tj, _ := numberField(chapters[j], "StartPositionTicks")
		return ti < tj
	})
	for i := range chapters {
		chapters[i]["ChapterIndex"] = i
	}
	return chapters, true
}
