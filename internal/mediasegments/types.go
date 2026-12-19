package mediasegments

import (
	"fmt"
	"strings"
)

const (
	TypeIntro   = "intro"
	TypeRecap   = "recap"
	TypeCredits = "credits"
	TypePreview = "preview"

	SourceManual   = "manual"
	SourceIntroDB  = "introdb"
	SourceTODB     = "todb"
	SourceUpstream = "upstream"

	StatusOK      = "ok"
	StatusMissing = "missing"
	StatusAnomaly = "anomaly"

	TicksPerMillisecond int64 = 10_000
)

// ItemMeta 描述单个 Emby 剧集/影片条目用于片头片尾匹配与回填的元数据。
type ItemMeta struct {
	ItemID        string
	ItemType      string // Episode | Movie | ...
	SeriesID      string
	SeriesKey     string
	SeriesName    string
	EpisodeName   string
	IMDBID        string
	TMDBID        int
	TVDBID        int
	SeasonNumber  int
	EpisodeNumber int
	RunTimeMs     int64
}

// CanonicalSeriesKey 生成稳定的剧集标识，优先 tmdb -> imdb -> tvdb -> emby series_id。
func (m ItemMeta) CanonicalSeriesKey() string {
	if strings.TrimSpace(m.SeriesKey) != "" {
		return strings.TrimSpace(m.SeriesKey)
	}
	if m.TMDBID > 0 {
		return fmt.Sprintf("tmdb:%d", m.TMDBID)
	}
	if imdb := NormalizeIMDBID(m.IMDBID); imdb != "" {
		return "imdb:" + imdb
	}
	if m.TVDBID > 0 {
		return fmt.Sprintf("tvdb:%d", m.TVDBID)
	}
	if sid := strings.TrimSpace(m.SeriesID); sid != "" {
		return "emby:" + sid
	}
	return ""
}

// CandidateSeriesKeys 返回该条目可能命中的全部 series_key（用于匹配手工季标）。
func (m ItemMeta) CandidateSeriesKeys() []string {
	seen := make(map[string]struct{}, 5)
	out := make([]string, 0, 5)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	add(m.SeriesKey)
	if m.TMDBID > 0 {
		add(fmt.Sprintf("tmdb:%d", m.TMDBID))
	}
	if imdb := NormalizeIMDBID(m.IMDBID); imdb != "" {
		add("imdb:" + imdb)
	}
	if m.TVDBID > 0 {
		add(fmt.Sprintf("tvdb:%d", m.TVDBID))
	}
	if sid := strings.TrimSpace(m.SeriesID); sid != "" {
		add("emby:" + sid)
	}
	return out
}

func (m ItemMeta) CanFetchExternal() bool {
	if m.SeasonNumber <= 0 || m.EpisodeNumber <= 0 {
		return false
	}
	return NormalizeIMDBID(m.IMDBID) != "" || m.TMDBID > 0 || m.TVDBID > 0
}

// NormalizeIMDBID 规范化 IMDB ID（小写，保证 tt 前缀）。
func NormalizeIMDBID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "tt") && len(s) > 2 {
		return s
	}
	return ""
}

// NormalizeSegmentType 将外部/Emby 类型名归一化为 intro / recap / credits / preview。
func NormalizeSegmentType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "intro", "opening", "introstart":
		return TypeIntro
	case "recap", "previously":
		return TypeRecap
	case "credits", "outro", "ending", "creditsstart":
		return TypeCredits
	case "preview", "next_episode_preview":
		return TypePreview
	default:
		return ""
	}
}

// ToEmbySegmentType 将内部类型映射为 Emby / Jellyfin MediaSegments 协议标准类型名。
func ToEmbySegmentType(segType string) string {
	switch NormalizeSegmentType(segType) {
	case TypeIntro:
		return "Intro"
	case TypeRecap:
		return "Recap"
	case TypeCredits:
		return "Outro"
	case TypePreview:
		return "Preview"
	default:
		return "Intro"
	}
}

// EmbySegmentItem 是 Emby /MediaSegments/{item_id} 返回的单个分段对象。
type EmbySegmentItem struct {
	ID         string `json:"Id"`
	ItemID     string `json:"ItemId"`
	Type       string `json:"Type"`
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

// EmbySegmentsResponse 是 Emby /MediaSegments/{item_id} 的标准 JSON 响应。
type EmbySegmentsResponse struct {
	Items            []EmbySegmentItem `json:"Items"`
	TotalRecordCount int               `json:"TotalRecordCount"`
}

// ResolvedSegment 表示合并后的单条分段结果。
type ResolvedSegment struct {
	ItemID        string  `json:"item_id"`
	SegmentType   string  `json:"segment_type"`
	StartMs       int64   `json:"start_ms"`
	EndMs         int64   `json:"end_ms"`
	Source        string  `json:"source"`
	Confidence    float64 `json:"confidence"`
	Status        string  `json:"status"`
	AnomalyReason string  `json:"anomaly_reason,omitempty"`
}

// ValidateSegment 检查片头片尾时间段是否合理，防止脏数据导致播放器错误跳过整集。
func ValidateSegment(segType string, startMs, endMs int64) (bool, string) {
	norm := NormalizeSegmentType(segType)
	if norm == "" {
		return false, "unsupported segment type"
	}
	if startMs < 0 {
		return false, "negative start_ms"
	}
	if endMs <= startMs {
		return false, "end_ms <= start_ms"
	}
	durationMs := endMs - startMs
	if durationMs < 2000 {
		return false, "segment shorter than 2s"
	}
	if durationMs > 30*60*1000 {
		return false, "segment longer than 30m"
	}
	if norm == TypeIntro {
		if durationMs > 12*60*1000 {
			return false, "intro duration exceeds 12m"
		}
		if startMs > 20*60*1000 {
			return false, "intro starts after 20m"
		}
	}
	return true, ""
}
