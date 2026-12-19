package mediasegments

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

func newBenchStore(b *testing.B) *database.Store {
	b.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		b.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.MediaSegment{},
		&database.MediaSeasonIntroMark{},
		&database.SegmentSourceCircuitState{},
		&database.SegmentBackfillQueue{},
	); err != nil {
		b.Fatalf("automigrate: %v", err)
	}
	return &database.Store{
		DB:            db,
		MediaSegments: database.NewMediaSegmentStore(),
	}
}

func TestCircuitBreakerHealthySuccessThrottlesSQLiteWrites(t *testing.T) {
	st := newTestStore(t)
	var writeCount atomic.Int64
	_ = st.DB.Callback().Create().After("gorm:create").Register("wave5:cb_writes", func(tx *gorm.DB) {
		writeCount.Add(1)
	})
	_ = st.DB.Callback().Update().After("gorm:update").Register("wave5:cb_updates", func(tx *gorm.DB) {
		writeCount.Add(1)
	})

	cb := NewCircuitBreaker(st)
	base := time.Now()

	// 1st healthy success persists once
	cb.RecordSuccess(SourceIntroDB, base)
	if got := writeCount.Load(); got != 1 {
		t.Fatalf("expected 1 SQLite write on first healthy success, got %d", got)
	}

	// 50 consecutive healthy successes within 30s must NOT hit SQLite
	for i := 1; i <= 50; i++ {
		cb.RecordSuccess(SourceIntroDB, base.Add(time.Duration(i)*200*time.Millisecond))
	}
	if got := writeCount.Load(); got != 1 {
		t.Fatalf("expected consecutive healthy successes within 30s to throttle DB writes, got %d", got)
	}

	// Failure -> success recovery MUST write through immediately
	cb.RecordFailure(SourceIntroDB, 503, "unavailable", 0, base.Add(15*time.Second))
	beforeRecovery := writeCount.Load()
	cb.RecordSuccess(SourceIntroDB, base.Add(16*time.Second))
	if writeCount.Load() <= beforeRecovery {
		t.Fatalf("expected recovery RecordSuccess to persist immediately")
	}
	stAfter, err := st.MediaSegments.GetCircuitState(st.DB, SourceIntroDB)
	if err != nil || stAfter == nil || stAfter.ConsecutiveFailures != 0 {
		t.Fatalf("expected recovered circuit state in store, got %+v err=%v", stAfter, err)
	}
}

func TestMergeChaptersIntoItemsListRawPreservesUntouchedItems(t *testing.T) {
	rawList := []byte(`{"TotalRecordCount":2,"Items":[{"Id":"ep-1","Type":"Episode","Name":"Pilot","SeriesId":"s1","ParentIndexNumber":1,"IndexNumber":1,"Chapters":[{"StartPositionTicks":0,"Name":"Ch 1"}],"Overview":"Keep me verbatim"},{"Id":"mv-1","Type":"Movie","Name":"Inception","Overview":"Untouched movie","Chapters":[]}]}`)

	merged, changed := MergeChaptersIntoItemsListRaw(rawList, func(heads []EmbyItemHead) [][]ResolvedSegment {
		out := make([][]ResolvedSegment, len(heads))
		for i, h := range heads {
			if h.ID == "ep-1" {
				out[i] = []ResolvedSegment{
					{SegmentType: TypeIntro, StartMs: 5000, EndMs: 90000, Source: SourceIntroDB, Status: StatusOK},
				}
			}
		}
		return out
	})
	if !changed {
		t.Fatalf("expected list raw merge to report changed")
	}

	var decoded struct {
		TotalRecordCount int `json:"TotalRecordCount"`
		Items            []struct {
			ID       string           `json:"Id"`
			Overview string           `json:"Overview"`
			Chapters []map[string]any `json:"Chapters"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(merged, &decoded); err != nil {
		t.Fatalf("unmarshal merged list: %v", err)
	}
	if decoded.TotalRecordCount != 2 || len(decoded.Items) != 2 {
		t.Fatalf("unexpected envelope: %+v", decoded)
	}
	if len(decoded.Items[0].Chapters) != 3 || decoded.Items[0].Overview != "Keep me verbatim" {
		t.Fatalf("unexpected ep-1 result: %+v", decoded.Items[0])
	}
	if len(decoded.Items[1].Chapters) != 0 || decoded.Items[1].Overview != "Untouched movie" {
		t.Fatalf("unexpected mv-1 result: %+v", decoded.Items[1])
	}

	// No-op merge returns changed=false
	_, changedNoop := MergeChaptersIntoItemsListRaw(rawList, func(heads []EmbyItemHead) [][]ResolvedSegment {
		return make([][]ResolvedSegment, len(heads))
	})
	if changedNoop {
		t.Fatalf("expected changed=false when no segments returned")
	}
}

func TestMergeChaptersJSONSpliceEdgeCases(t *testing.T) {
	segs := []ResolvedSegment{
		{SegmentType: TypeIntro, StartMs: 5000, EndMs: 85000, Source: SourceIntroDB, Status: StatusOK},
	}

	// 1) Missing Chapters field + escaped quotes/backslashes inside strings
	noChapters := []byte(`{"Id":"ep-esc","Type":"Episode","Name":"Pilot \"A\" \\ B","Overview":"{\"fake\":\"Chapters\"}"}`)
	head, ok := ParseEmbyItemHead(noChapters)
	if !ok || head.ID != "ep-esc" || head.Name != `Pilot "A" \ B` {
		t.Fatalf("unexpected head parse on escaped string: ok=%v head=%+v", ok, head)
	}
	merged, changed := MergeChaptersJSON(noChapters, segs)
	if !changed {
		t.Fatalf("expected chapters appended when missing")
	}
	var obj map[string]any
	if err := json.Unmarshal(merged, &obj); err != nil {
		t.Fatalf("invalid json after splice append: %v, body=%s", err, string(merged))
	}
	if obj["Overview"] != `{"fake":"Chapters"}` {
		t.Fatalf("overview corrupted: %v", obj["Overview"])
	}
	chs, _ := obj["Chapters"].([]any)
	if len(chs) != 2 {
		t.Fatalf("expected 2 chapters appended, got %d", len(chs))
	}

	// 2) Chapters: null
	nullChapters := []byte(`{"Id":"ep-null","Chapters":null}`)
	mergedNull, changedNull := MergeChaptersJSON(nullChapters, segs)
	if !changedNull {
		t.Fatalf("expected null chapters replaced")
	}
	var objNull map[string]any
	if err := json.Unmarshal(mergedNull, &objNull); err != nil {
		t.Fatalf("invalid json after null replace: %v", err)
	}
	if chsNull, _ := objNull["Chapters"].([]any); len(chsNull) != 2 {
		t.Fatalf("expected 2 chapters replacing null, got %d", len(chsNull))
	}

	// 3) Empty object {}
	mergedEmpty, changedEmpty := MergeChaptersJSON([]byte(`{}`), segs)
	if !changedEmpty {
		t.Fatalf("expected chapters inserted into empty object")
	}
	var objEmpty map[string]any
	if err := json.Unmarshal(mergedEmpty, &objEmpty); err != nil {
		t.Fatalf("invalid json for empty object splice: %v", err)
	}
	if chsEmpty, _ := objEmpty["Chapters"].([]any); len(chsEmpty) != 2 {
		t.Fatalf("expected 2 chapters on empty object, got %d", len(chsEmpty))
	}
}

func makeRealisticEmbyItemJSON(id, itemType string, idx int) []byte {
	people := make([]map[string]any, 25)
	for i := range people {
		people[i] = map[string]any{
			"Name":            fmt.Sprintf("Actor Name %d", i),
			"Id":              fmt.Sprintf("person-%d", i),
			"Role":            fmt.Sprintf("Character Role %d", i),
			"Type":            "Actor",
			"PrimaryImageTag": "abcdef1234567890abcdef1234567890",
		}
	}
	streams := make([]map[string]any, 10)
	for i := range streams {
		streams[i] = map[string]any{
			"Codec":        "hevc",
			"Language":     "eng",
			"DisplayTitle": fmt.Sprintf("4K HDR10 Stream %d", i),
			"Index":        i,
			"BitRate":      25000000,
			"Width":        3840,
			"Height":       2160,
			"IsDefault":    i == 0,
		}
	}
	item := map[string]any{
		"Id":                id,
		"Type":              itemType,
		"Name":              fmt.Sprintf("Episode Title %d", idx),
		"SeriesId":          "series-1399",
		"SeriesName":        "Game of Thrones",
		"ParentIndexNumber": 1,
		"IndexNumber":       idx,
		"RunTimeTicks":      int64(3600000) * TicksPerMillisecond,
		"Overview":          strings.Repeat("Long episode overview synopsis text for benchmarking JSON parsing overhead. ", 8),
		"ProviderIds":       map[string]string{"Imdb": "tt0944947", "Tmdb": "1399"},
		"People":            people,
		"MediaSources": []map[string]any{
			{
				"Id":           "ms-1",
				"Path":         "/media/tv/show/S01E01.mkv",
				"Container":    "mkv",
				"Size":         8589934592,
				"MediaStreams": streams,
			},
		},
		"ImageTags": map[string]string{"Primary": "img1234567890", "Thumb": "thumb1234567890"},
		"UserData":  map[string]any{"PlaybackPositionTicks": 0, "PlayCount": 1, "IsFavorite": false, "Played": true},
		"Chapters": []map[string]any{
			{"StartPositionTicks": 0, "Name": "Chapter 1"},
			{"StartPositionTicks": int64(600000) * TicksPerMillisecond, "Name": "Chapter 2"},
		},
	}
	raw, _ := json.Marshal(item)
	return raw
}

func legacyMergeChaptersJSON(body []byte, segments []ResolvedSegment) ([]byte, bool) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil || payload == nil {
		return body, false
	}
	if !MergeChaptersIntoMap(payload, segments) {
		return body, false
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return out, true
}

func legacyMergeChaptersIntoItemsListJSON(body []byte, resolveFn func(item map[string]any) []ResolvedSegment) ([]byte, bool) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil || payload == nil {
		return body, false
	}
	items, ok := payload["Items"].([]any)
	if !ok || len(items) == 0 {
		return body, false
	}
	anyChanged := false
	for _, elem := range items {
		itemMap, ok := elem.(map[string]any)
		if !ok || itemMap == nil {
			continue
		}
		segs := resolveFn(itemMap)
		if len(segs) == 0 {
			continue
		}
		if MergeChaptersIntoMap(itemMap, segs) {
			anyChanged = true
		}
	}
	if !anyChanged {
		return body, false
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return out, true
}

func BenchmarkResolveForItem_Cached(b *testing.B) {
	st := newBenchStore(b)
	now := time.Now()
	_ = st.MediaSegments.UpsertSegment(st.DB, &database.MediaSegment{
		ItemID: "ep-1", SegmentType: TypeIntro, StartMs: 5000, EndMs: 90000, Source: SourceIntroDB, Status: StatusOK, CheckedAt: now,
	})
	meta := ItemMeta{ItemID: "ep-1", TMDBID: 1399, SeasonNumber: 1, EpisodeNumber: 1}
	_ = ResolveForItem(st, meta, nil, now) // warm
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := ResolveForItem(st, meta, nil, now)
		if len(res.Segments) != 1 {
			b.Fatalf("unexpected segments: %d", len(res.Segments))
		}
	}
}

func BenchmarkResolveForItem_Uncached(b *testing.B) {
	st := newBenchStore(b)
	now := time.Now()
	_ = st.MediaSegments.UpsertSegment(st.DB, &database.MediaSegment{
		ItemID: "ep-1", SegmentType: TypeIntro, StartMs: 5000, EndMs: 90000, Source: SourceIntroDB, Status: StatusOK, CheckedAt: now,
	})
	meta := ItemMeta{ItemID: "ep-1", TMDBID: 1399, SeasonNumber: 1, EpisodeNumber: 1}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st.MediaSegments.InvalidateItemCache("ep-1")
		st.MediaSegments.InvalidateSeasonMarksCache()
		res := ResolveForItem(st, meta, nil, now)
		if len(res.Segments) != 1 {
			b.Fatalf("unexpected segments: %d", len(res.Segments))
		}
	}
}

func BenchmarkCircuitBreaker_AllowAndRecordSuccess_Cached(b *testing.B) {
	st := newBenchStore(b)
	cb := NewCircuitBreaker(st)
	now := time.Now()
	cb.RecordSuccess(SourceIntroDB, now) // warm
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if ok, _ := cb.Allow(SourceIntroDB, now); !ok {
			b.Fatalf("expected allow")
		}
		cb.RecordSuccess(SourceIntroDB, now)
	}
}

func BenchmarkMergeChaptersJSON_RawMessage(b *testing.B) {
	raw := makeRealisticEmbyItemJSON("ep-1", "Episode", 1)
	segs := []ResolvedSegment{
		{SegmentType: TypeIntro, StartMs: 10000, EndMs: 95000, Source: SourceIntroDB, Status: StatusOK},
		{SegmentType: TypeCredits, StartMs: 3400000, EndMs: 3550000, Source: SourceTODB, Status: StatusOK},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, changed := MergeChaptersJSON(raw, segs)
		if !changed {
			b.Fatalf("expected changed")
		}
	}
}

func BenchmarkMergeChaptersJSON_LegacyFullMap(b *testing.B) {
	raw := makeRealisticEmbyItemJSON("ep-1", "Episode", 1)
	segs := []ResolvedSegment{
		{SegmentType: TypeIntro, StartMs: 10000, EndMs: 95000, Source: SourceIntroDB, Status: StatusOK},
		{SegmentType: TypeCredits, StartMs: 3400000, EndMs: 3550000, Source: SourceTODB, Status: StatusOK},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, changed := legacyMergeChaptersJSON(raw, segs)
		if !changed {
			b.Fatalf("expected changed")
		}
	}
}

func makeRealisticEmbyListJSON(n int) []byte {
	items := make([]json.RawMessage, n)
	for i := 0; i < n; i++ {
		itemType := "Episode"
		if i%5 == 0 {
			itemType = "Movie"
		}
		items[i] = makeRealisticEmbyItemJSON(fmt.Sprintf("item-%d", i), itemType, i+1)
	}
	raw, _ := json.Marshal(map[string]any{
		"TotalRecordCount": n,
		"Items":            items,
	})
	return raw
}

func BenchmarkMergeChaptersIntoItemsList_Raw50(b *testing.B) {
	rawList := makeRealisticEmbyListJSON(50)
	segs := []ResolvedSegment{
		{SegmentType: TypeIntro, StartMs: 10000, EndMs: 95000, Source: SourceIntroDB, Status: StatusOK},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, changed := MergeChaptersIntoItemsListRaw(rawList, func(heads []EmbyItemHead) [][]ResolvedSegment {
			out := make([][]ResolvedSegment, len(heads))
			for idx, h := range heads {
				if h.Type == "Episode" && idx < 10 {
					out[idx] = segs
				}
			}
			return out
		})
		if !changed {
			b.Fatalf("expected changed")
		}
	}
}

func BenchmarkMergeChaptersIntoItemsList_LegacyMap50(b *testing.B) {
	rawList := makeRealisticEmbyListJSON(50)
	segs := []ResolvedSegment{
		{SegmentType: TypeIntro, StartMs: 10000, EndMs: 95000, Source: SourceIntroDB, Status: StatusOK},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, changed := legacyMergeChaptersIntoItemsListJSON(rawList, func(item map[string]any) []ResolvedSegment {
			if item["Type"] == "Episode" {
				if idx, ok := item["IndexNumber"].(float64); ok && idx <= 10 {
					return segs
				}
			}
			return nil
		})
		if !changed {
			b.Fatalf("expected changed")
		}
	}
}
