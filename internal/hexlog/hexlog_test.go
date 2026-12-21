package hexlog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type memorySink struct {
	level    string
	category string
	message  string
	metadata any
}

func (m *memorySink) LogSystem(level, category, message string, metadata ...any) {
	m.level = level
	m.category = category
	m.message = message
	if len(metadata) > 0 {
		m.metadata = metadata[0]
	}
}

func TestEventBuildAndNarrativeExport(t *testing.T) {
	sink := &memorySink{}
	kind, title := ParseMediaResource("tv:无职转生～到了异世界就拿出真本事～ (2021)")
	if kind != "剧集" || title != "无职转生～到了异世界就拿出真本事～ (2021)" {
		t.Fatalf("unexpected ParseMediaResource: kind=%q title=%q", kind, title)
	}

	New("info", "organizer", "organizer.move").
		Narrative("已将%s《%s》的 1 个文件（%s）移入 Season 3，耗时 %s", kind, title, FormatBytes(1975684956), FormatDuration(312*time.Millisecond)).
		Flow("未整理/无职转生 S03E01.mkv", "video/每日更新/tv/日番/无职转生～到了异世界就拿出真本事～ (2021)/Season 3").
		Duration(312*time.Millisecond).
		Metric("文件", "1 个").
		Metric("大小", FormatBytes(1975684956)).
		Group("归属",
			F("任务", "每日整理 (#0)"),
			F("媒体", "TMDB 94664"),
			F("空字段应忽略", ""),
		).
		Group("凭据",
			Mono("FileID", "298314881"),
			Mono("PickCode", "fa82x9k1"),
		).
		Files(FileDetail{
			Name:      "无职转生 - S03E01.mkv",
			From:      "未整理/无职转生 S03E01.mkv",
			To:        "video/每日更新/tv/日番/无职转生～到了异世界就拿出真本事～ (2021)/Season 3/无职转生 - S03E01.mkv",
			SizeBytes: 1975684956,
			FileID:    "298314881",
			PickCode:  "fa82x9k1",
		}).
		Emit(sink)

	if sink.level != "info" || sink.category != "organizer" {
		t.Fatalf("unexpected sink level/category: %q/%q", sink.level, sink.category)
	}
	rawMeta, err := json.Marshal(sink.metadata)
	if err != nil {
		t.Fatalf("marshal metadata failed: %v", err)
	}

	ts := time.Date(2026, 12, 11, 1, 17, 58, 0, time.Local)
	rendered := FormatNarrativeEntry(ts, sink.level, sink.category, sink.message, string(rawMeta))

	for _, want := range []string{
		"◈ Hexgate · 2026-12-11 01:17:58 · 整理 [INFO]",
		"已将剧集《无职转生～到了异世界就拿出真本事～ (2021)》的 1 个文件（1.84 GB）移入 Season 3，耗时 312ms",
		"· 文件：无职转生 - S03E01.mkv（1.84 GB）",
		"· 路径：未整理/无职转生 S03E01.mkv ➔ video/每日更新/tv/日番/无职转生～到了异世界就拿出真本事～ (2021)/Season 3",
		"· 归属：任务 每日整理 (#0) · 媒体 TMDB 94664",
		"· 凭据：FileID 298314881 · PickCode fa82x9k1",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered output missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "空字段应忽略") {
		t.Fatalf("empty fact should be omitted:\n%s", rendered)
	}
}

func TestFormatNarrativeEntryLegacyPipeFallback(t *testing.T) {
	ts := time.Date(2026, 12, 11, 1, 17, 58, 0, time.Local)
	rendered := FormatNarrativeEntry(ts, "warning", "115", "签到失败 | 账号=主号 | 原因=Cookie 过期", "")
	if !strings.Contains(rendered, "◈ Hexgate · 2026-12-11 01:17:58 · 115 [WARN]") {
		t.Fatalf("unexpected header:\n%s", rendered)
	}
	if !strings.Contains(rendered, "签到失败\n  · 明细：账号 主号 · 原因 Cookie 过期") {
		t.Fatalf("unexpected legacy fallback:\n%s", rendered)
	}
}

func TestSummarizeCounts(t *testing.T) {
	got := SummarizeCounts(
		CountPart{Label: "新增", Count: 12, Unit: "项"},
		CountPart{Label: "覆盖", Count: 0, Unit: "项"},
		CountPart{Label: "失败", Count: 2},
	)
	if got != "新增 12 项、失败 2" {
		t.Fatalf("SummarizeCounts = %q, want %q", got, "新增 12 项、失败 2")
	}
	if empty := SummarizeCounts(CountPart{Label: "新增", Count: 0}); empty != "" {
		t.Fatalf("all-zero SummarizeCounts = %q, want empty", empty)
	}
}

func TestMediaPathLabel(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "/media/strm/video/tv/国产剧/狂飙 (2023)/Season 1", want: "狂飙 (2023) / Season 1"},
		{in: "/media/strm/video/tv/狂飙 (2023)/第1季", want: "狂飙 (2023) / 第1季"},
		{in: "/media/strm/video/tv/Specials", want: "Specials"},
		{in: "/media/strm/video/每日更新", want: "每日更新"},
		{in: "", want: ""},
	}
	for _, tc := range cases {
		if got := MediaPathLabel(tc.in); got != tc.want {
			t.Fatalf("MediaPathLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
