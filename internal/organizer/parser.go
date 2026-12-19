package organizer

import (
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	yearRe                     = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	seasonEpisodeRe            = regexp.MustCompile(`(?i)(?:s|season[\s._-]*)(\d{1,4})[\s._-]*(?:e|ep|episode[\s._-]*)(\d{1,3})`)
	seasonEpisodeNoERe         = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(?:s|season[\s._-]*)(\d{1,4})[\s._-]+(\d{1,3})(?:v\d)?(?:[\s._\-\]\)）】]|$)`)
	seasonXEpisodeRe           = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(\d{1,2})x(\d{2,3})(?:[\s._\-\[\]\(\)（）【】x]|$)`)
	multiEpisodeTailRe         = regexp.MustCompile(`(?i)^(?:\s*[-~～&+]\s*)?(?:e|ep)(\d{1,3})(?:[\s._\-\[\]\(\)（）【】&+]|$)`)
	multiEpisodeBareTailRe     = regexp.MustCompile(`^(?:\s*[-~～]\s*)(\d{2,3})(?:[\s._\-\[\]\(\)（）【】]|$)`)
	multiEpisodeXTailRe        = regexp.MustCompile(`(?i)^x(\d{2,3})(?:[\s._\-\[\]\(\)（）【】x]|$)`)
	bareNumericEpisodeRe       = regexp.MustCompile(`(?i)^(\d{1,3})(?:v\d)?$`)
	leadingNumericBeforeTechRe = regexp.MustCompile(`(?i)^(\d{1,3})(?:v\d)?[\s._-]+(.+)$`)
	hyphenNumericTitleRe       = regexp.MustCompile(`^\d+(?:-\d+)+$`)
	versionedEpisodeRe         = regexp.MustCompile(`(?i)^(\d{1,4})(?:v\d+)?$`)
	halfEpisodeTokenRe         = regexp.MustCompile(`(?i)^(?:e|ep)?(\d{1,3})\.5(?:v\d)?$`)
	singleLetterHyphenRe       = regexp.MustCompile(`(?i)(?:^|[\s._])([a-z])-([a-z]{2,})|([a-z]{2,})-([a-z])(?:$|[\s._!！?？])`)
	dottedAcronymRe            = regexp.MustCompile(`(?i)(?:^|[\s._-])(?:[a-z]\.){2,}[a-z](?:\.|$|[\s_-])`)
	miniseriesPartRe           = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(?:part|pt)[\s._-]*(\d{1,2}|[ivx]{1,4})(?:$|[\s._\-\]\)）】])`)
	seasonOnlyRe               = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(?:s|season[\s._-]*)(\d{1,4})(?:[\s._\-\]\)）】]|$)`)
	ordinalSeasonRe            = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(\d{1,2})(?:st|nd|rd|th)[\s._-]+season(?:[\s._\-\]\)）】]|$)`)
	explicitEpisodeRe          = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(?:e|ep|episode)[\s._-]*(\d{1,3})(?:v\d)?(?:[\s._\-\[\]\(\)（）【】]|$)`)
	cjkEpisodeRe               = regexp.MustCompile(`第\s*(\d{1,4})\s*[集话話]`)
	cjkNumEpisodeRe            = regexp.MustCompile(`第\s*([一二三四五六七八九十两兩]{1,3})\s*[集话話回]`)
	cjkSeasonEpisodeRe         = regexp.MustCompile(`第\s*(\d{1,4})\s*[季期].*?第\s*(\d{1,4})\s*[集话話]`)
	cjkSeasonEpisodeReRev      = regexp.MustCompile(`(\d{1,4})\s*[集话話].*?(\d{1,4})\s*[季期]`)
	cjkSeasonOnlyRe            = regexp.MustCompile(`第\s*(\d{1,4})\s*[季期]`)
	cjkNumSeasonRe             = regexp.MustCompile(`第\s*([一二三四五六七八九十两兩]{1,3})\s*[季期]`)
	cjkEpisodeRangeRe          = regexp.MustCompile(`第\s*(\d{1,4})\s*[-~～至]\s*(\d{1,4})\s*[集话話]`)
	trailingTVEpisodeRe        = regexp.MustCompile(`(?i)[\s._-]+(0\d|[1-9]\d{1,2})(?:v\d)?$`)
	cjkTotalOrRangeEpRe        = regexp.MustCompile(`(?:全|共|更至|更新至|至|[-~～])\s*\d{1,4}\s*[集话話]`)
	cjkBareEpisodeRe           = regexp.MustCompile(`(\d{1,3})\s*[集话話]`)
	bracketEpisodeTokenRe      = regexp.MustCompile(`(?i)^(\d{2,3})(?:v\d|[\s._-]*(?:end|fin|final|完|完结))?$`)
	numericRangeRe             = regexp.MustCompile(`(?i)(?:^|[\s._\[\(（【|])(\d{1,4})\s*[-~～至]\s*(\d{1,4})(?:fin|end|完)?(?:$|[\s._\]\)）】|])`)
	episodeSuffixRe            = regexp.MustCompile(`(?i)^[\s._-]*(part|extra|special|bonus)[\s._-]*(\d{1,3}|[ivxlcdm]+)\b`)
	qualityTokenRe             = regexp.MustCompile(`(?i)\b(\d{3,4}x\d{3,4}|bd|2160p|1080p|720p|480p|4k|8k|ultra\s?hd|uhd|blu\s?ray|bdrip|web\s?dl|webrip|hdtv|hdr10?|dv|dovi|x264|x265|h\s?264|h\s?265|hevc|aac|dts(?:\s?hd)?|ddp?5?\s?1|truehd|atmos|remux|proper|repack|rarbg|yts)\b`)
	bracketRe                  = regexp.MustCompile(`[\[\(（【].*?[\]\)）】]`)
	angleBracketRe             = regexp.MustCompile(`《[^《》]*》|『[^『』]*』|「[^「」]*」`)
	leadingPromoBannerRe       = regexp.MustCompile(`^[★☆✦✧◆◇●○※]+[^★☆✦✧◆◇●○※\s._-]*[★☆✦✧◆◇●○※]*[\s._-]*`)
	equalsRe                   = regexp.MustCompile(`=+`)
	websiteRe                  = regexp.MustCompile(`\[www\.[^\]]+\]`)
	multiSpaceRe               = regexp.MustCompile(`\s+`)
	dateRe                     = regexp.MustCompile(`\b(\d{2})[\.-](\d{2})[\.-](\d{4})\b`)
	resolutionTokenRe          = regexp.MustCompile(`^\d{3,4}x\d{3,4}$`)
	chineseTypeRe              = regexp.MustCompile(`(国产剧|港剧|台剧|韩剧|日剧|美剧|英剧|动画|电影)`)
	episodeNumberOnlyRe        = regexp.MustCompile(`\b(\d{1,3})\s*[集话話]\b`)
	moviePartRe                = regexp.MustCompile(`(?i)(?:^|[\s._-])(part|cd|disc|disk)[\s._-]*(\d{1,2})(?:\b|$)`)
	tmdbTagRe                  = regexp.MustCompile(`(?i)(?:\{tmdb-\d+\}|\[tmdb=\d+\])`)
	leadingNoiseTokenRe        = regexp.MustCompile(`^[!！=+\s._-]*[\p{Han}A-Za-z0-9]+[!！=+\s._-]+`)
	leadingSitePrefixRe        = regexp.MustCompile(`^(?i)(?:www\.[^\s]+|复制|(?:更多|最新|高清)?(?:资源|电影|剧集|影视)?(?:请?关注|加|搜|联系)?(?:公众号|vx|wx|qq|tg)[^\s._\-\[\(（【]*|更多资源[^\s._\-\[\(（【]*)[\s._-]*`)
)

var (
	seasonDirectoryNameRe           = regexp.MustCompile(`(?i)^(?:s|season|saison|staffel|temporada|stagione|시즌|シーズン)[\s._-]*(\d{1,4})$`)
	chineseSeasonDirectoryNameRe    = regexp.MustCompile(`^第\s*(\d{1,4})\s*[季期]$`)
	chineseNumSeasonDirectoryNameRe = regexp.MustCompile(`^第\s*([一二三四五六七八九十两兩]{1,3})\s*[季期]$`)
)

// 以下正则原先在函数体内用 regexp.MustCompile 现编译，而它们都被 ParseMediaName
// 逐文件调用，整理上万文件会产生数万次不必要的正则编译。统一提到包级只编译一次。
var (
	audioChannelRe        = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(?:ddp|dd|dts(?:[\s._:-]?x)?(?:[\s._-]?hd)?(?:[\s._-]?ma)?|aac|ac3|eac3|truehd)?\s*([257])[\s._-]*[.][\s._-]*([01])(?:\s|[._\-\]\)）】]|$|[^a-zA-Z0-9.])`)
	audioChannelCompactRe = regexp.MustCompile(`(?i)\b(?:ddp|dd|dts|aac|ac3|eac3|truehd)([257])([01])\b`)
	colorBit12Re          = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])12[\s._-]?bit(?:$|[\s._\-\]\)）】])`)
	colorBit10Re          = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])10[\s._-]?bit(?:$|[\s._\-\]\)）】])`)
	colorBit8Re           = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])8[\s._-]?bit(?:$|[\s._\-\]\)）】])`)
	frameRateRe           = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(120|60|30|25|24)[\s._-]?fps(?:$|[\s._\-\]\)）】])`)
	multiAudioRe          = regexp.MustCompile(`(?i)(\d{1,2})\s*audios?`)
)

func isSeasonDirectoryName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if seasonDirectoryNameRe.MatchString(name) || chineseSeasonDirectoryNameRe.MatchString(name) || chineseNumSeasonDirectoryNameRe.MatchString(name) {
		return true
	}

	// Permit harmless suffixes such as a year, but do not accept a full show
	// directory whose release name merely contains a season marker.
	parsed := ParseMediaName(name)
	return parsed.Season > 0 && parsed.Episode == 0 && strings.TrimSpace(parsed.Title) == ""
}

type ParsedName struct {
	Title           string
	AlternateTitle  string
	Year            int
	Season          int
	SeasonExplicit  bool
	Episode         int
	EpisodeEnd      int
	EpisodeSuffix   string
	EpisodePart     string
	EpisodePartNum  int
	AirDate         string
	ContentKind     string
	VariantLabel    string
	KeepEpisodePart bool
	ArchiveToExtras bool
	MoviePart       string
	Quality         string
	Source          string
	ReleaseType     string
	VideoCodec      string
	HDRFormats      []string
	AudioCodec      string
	AudioCodecs     []string
	AudioChannels   string
	AudioLanguages  []string
	Subtitles       []string
	ReleaseGroup    string
	ColorDepth      string
	FrameRate       string
	CustomAttrs     []string
}

var knownMediaExtensions = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".ts": true, ".m2ts": true,
	".mov": true, ".wmv": true, ".flv": true, ".rmvb": true, ".rm": true,
	".webm": true, ".m4v": true, ".mpg": true, ".mpeg": true, ".vob": true,
	".iso": true, ".strm": true, ".bdmv": true, ".ogm": true, ".divx": true,
	".srt": true, ".ass": true, ".ssa": true, ".sup": true, ".sub": true,
	".vtt": true, ".idx": true, ".nfo": true, ".torrent": true,
}

// LooksLikeMediaPath reports whether name appears to be a filesystem path or media filename
// (as opposed to an RSS/PT release title that happens to contain "/" such as "动作/动画/奇幻").
func LooksLikeMediaPath(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "\\") {
		return true
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "./") || strings.HasPrefix(trimmed, "../") {
		return true
	}
	// Windows drive letter path with forward slash, e.g. C:/Media/...
	if len(trimmed) >= 3 &&
		((trimmed[0] >= 'a' && trimmed[0] <= 'z') || (trimmed[0] >= 'A' && trimmed[0] <= 'Z')) &&
		trimmed[1] == ':' && trimmed[2] == '/' {
		return true
	}
	if ext := strings.ToLower(filepath.Ext(trimmed)); ext != "" && knownMediaExtensions[ext] {
		return true
	}
	return false
}

func stripKnownMediaExtension(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	if !LooksLikeMediaPath(trimmed) {
		// 非文件系统路径的 RSS / PT 标题常包含 "/"（如 "中文名 / English"、"动作/动画/奇幻"、"演员A/演员B"），
		// 不能交给 filepath.Base 截断导致前面的剧名、季号和集号全部丢失。
		return strings.ReplaceAll(trimmed, "/", " ")
	}
	// 兼容带扩展名的双语标题中的 "中文名 / English Title"（两侧带空格的斜杠不是目录分隔符）
	if strings.Contains(trimmed, " / ") {
		trimmed = strings.ReplaceAll(trimmed, " / ", " ")
	}
	base := filepath.Base(trimmed)
	ext := strings.ToLower(filepath.Ext(base))
	if ext != "" && knownMediaExtensions[ext] {
		return strings.TrimSuffix(base, filepath.Ext(base))
	}
	return base
}

func normalizeFullWidthDigits(s string) string {
	var b strings.Builder
	changed := false
	for i, r := range s {
		if r >= '０' && r <= '９' {
			if !changed {
				b.Grow(len(s))
				b.WriteString(s[:i])
				changed = true
			}
			b.WriteByte(byte('0' + (r - '０')))
			continue
		}
		if changed {
			b.WriteRune(r)
		}
	}
	if !changed {
		return s
	}
	return b.String()
}

func ParseMediaName(name string) ParsedName {
	base := normalizeFullWidthDigits(stripKnownMediaExtension(name))
	base = strings.TrimSpace(tmdbTagRe.ReplaceAllString(base, " "))
	clean := normalizeSeparators(base)
	technical := strings.ToLower(strings.ReplaceAll(base, "_", " "))

	parsed := ParsedName{}
	parsed.Quality = parseQuality(technical)
	parsed.Source = parseSource(technical)
	parsed.ReleaseType = parseReleaseType(technical)
	parsed.VideoCodec = parseVideoCodec(technical)
	parsed.HDRFormats = parseHDRFormats(technical)
	parsed.AudioCodecs = parseAudioCodecs(technical)
	if len(parsed.AudioCodecs) > 0 {
		parsed.AudioCodec = parsed.AudioCodecs[0]
	}
	parsed.AudioChannels = parseAudioChannels(technical)
	parsed.AudioLanguages = parseAudioLanguages(base)
	parsed.Subtitles = parseSubtitles(base, technical)
	parsed.ReleaseGroup = parseReleaseGroup(base)
	parsed.ColorDepth = parseColorDepth(technical)
	parsed.FrameRate = parseFrameRate(technical)
	parsed.CustomAttrs = parseCustomAttributes(base, technical)

	parsed.Year = extractYear(base, clean)

	parsed.Season, parsed.Episode, parsed.SeasonExplicit = extractSeasonEpisode(base)
	parsed.EpisodeEnd = extractMultiEpisodeEnd(base, parsed.Episode)
	hasEpHint := parsed.Season > 0 || parsed.Episode > 0 || hasExplicitEpisodeMarker(base)
	airDate, airDateYear, airDateLoc := extractAirDate(base, hasEpHint)
	if airDate != "" {
		parsed.AirDate = airDate
		if parsed.Year == 0 && airDateYear > 0 {
			parsed.Year = airDateYear
		}
	}
	extractVarietyMarkers(base, &parsed, airDateLoc)

	parsed.Title = extractTitle(base, clean, parsed.Season, parsed.Episode, parsed.Year)
	if match := moviePartRe.FindStringSubmatch(base); len(match) > 2 {
		parsed.MoviePart = normalizeEpisodeSuffix(match[1], match[2])
	}
	if hasCJKChar(parsed.Title) {
		prefix := titlePrefix(base, parsed.Year)
		if part := moviePartRe.FindStringIndex(prefix); len(part) > 0 {
			prefix = prefix[:part[0]]
		}
		parsed.AlternateTitle = strings.Join(extractLatinParts(prefix), " ")
	}

	return parsed
}

func NormalizeEpisodeSequence(episodes []ParsedName) []ParsedName {
	normalized := make([]ParsedName, len(episodes))
	copy(normalized, episodes)
	if len(normalized) == 0 {
		return normalized
	}

	indexes := make([]int, len(normalized))
	for i := range indexes {
		indexes[i] = i
	}
	sort.SliceStable(indexes, func(i, j int) bool {
		left := normalized[indexes[i]]
		right := normalized[indexes[j]]
		if left.Title != right.Title {
			return left.Title < right.Title
		}
		if left.Year != right.Year {
			return left.Year < right.Year
		}
		if left.Season != right.Season {
			return left.Season < right.Season
		}
		if left.Episode != right.Episode {
			return left.Episode < right.Episode
		}
		return episodeSegmentPosition(left, 0) < episodeSegmentPosition(right, 0)
	})

	offsetBySeries := map[string]int{}
	for i := 0; i < len(indexes); {
		first := normalized[indexes[i]]
		key := episodeSequenceKey(first)
		episode := first.Episode
		j := i + 1
		for j < len(indexes) {
			next := normalized[indexes[j]]
			if episodeSequenceKey(next) != key || next.Episode != episode {
				break
			}
			j++
		}

		// 仅对正片（非衍生）分段计算密集位次，避免“上(1)+下(3)”中间空出集号
		mainGroup := make([]int, 0, j-i)
		for _, idx := range indexes[i:j] {
			if ShouldSkipEpisode(normalized[idx]) {
				continue
			}
			mainGroup = append(mainGroup, idx)
		}

		maxPosition := 0
		if len(mainGroup) > 1 {
			sort.SliceStable(mainGroup, func(a, b int) bool {
				return normalized[mainGroup[a]].EpisodePartNum < normalized[mainGroup[b]].EpisodePartNum
			})
			for rank, idx := range mainGroup {
				normalized[idx].Episode = episode + offsetBySeries[key] + rank
				normalized[idx].EpisodeSuffix = ""
				if rank > maxPosition {
					maxPosition = rank
				}
			}
		} else if len(mainGroup) == 1 {
			idx := mainGroup[0]
			normalized[idx].Episode = episode + offsetBySeries[key]
			normalized[idx].EpisodeSuffix = ""
		}
		offsetBySeries[key] += maxPosition
		i = j
	}

	return normalized
}

// NormalizeEpisodeSequenceForMatch applies source naming conventions and 4-tier variety alignment
// to the season/episode numbering exposed by TMDB.
func NormalizeEpisodeSequenceForMatch(episodes []ParsedName, match *TMDBMatch) []ParsedName {
	if len(episodes) == 0 {
		return make([]ParsedName, 0)
	}
	if match == nil || len(match.Seasons) == 0 {
		return NormalizeEpisodeSequence(episodes)
	}

	normalized := alignEpisodesWithMatch(episodes, match)

	regularSeasons := tmdbRegularSeasons(match.Seasons)
	if len(regularSeasons) != 1 {
		return normalized
	}
	target := regularSeasons[0]
	if target.EpisodeCount <= 0 {
		return normalized
	}

	groups := make(map[string][]int)
	for i, parsed := range normalized {
		if parsed.Season <= 0 || parsed.Episode <= 0 || ShouldSkipEpisode(parsed) {
			continue
		}
		groups[episodeSequenceKey(parsed)] = append(groups[episodeSequenceKey(parsed)], i)
	}
	for _, indexes := range groups {
		if len(indexes) == 0 {
			continue
		}
		sourceSeason := normalized[indexes[0]].Season
		if sourceSeason == target.Number || sourceSeason < target.Number {
			continue
		}

		maxEpisode := 0
		seenEpisodes := make(map[int]bool, len(indexes))
		for _, index := range indexes {
			episode := normalized[index].Episode
			seenEpisodes[episode] = true
			if episode > maxEpisode {
				maxEpisode = episode
			}
		}
		if !isCompleteEpisodeBatch(seenEpisodes, maxEpisode, target.EpisodeCount) {
			continue
		}

		offset := target.EpisodeCount - maxEpisode
		for _, index := range indexes {
			normalized[index].Season = target.Number
			shiftEpisodeNumber(&normalized[index], normalized[index].Episode+offset)
		}
	}

	return normalized
}

func tmdbSeasonForYear(seasons []TMDBSeasonSummary, year int) (TMDBSeasonSummary, bool) {
	for _, season := range seasons {
		if season.Number > 0 && strings.TrimSpace(season.Name) == strconv.Itoa(year) {
			return season, true
		}
	}
	for _, season := range seasons {
		if season.Number > 0 && season.AirDateYear == year {
			return season, true
		}
	}
	return TMDBSeasonSummary{}, false
}

func tmdbRegularSeasons(seasons []TMDBSeasonSummary) []TMDBSeasonSummary {
	regular := make([]TMDBSeasonSummary, 0, len(seasons))
	for _, season := range seasons {
		if season.Number > 0 && season.EpisodeCount > 0 {
			regular = append(regular, season)
		}
	}
	return regular
}

func isCompleteEpisodeBatch(seen map[int]bool, maxEpisode, targetEpisodeCount int) bool {
	if maxEpisode < 10 || maxEpisode >= targetEpisodeCount || len(seen) != maxEpisode {
		return false
	}
	for episode := 1; episode <= maxEpisode; episode++ {
		if !seen[episode] {
			return false
		}
	}
	return true
}

func episodeSequenceKey(parsed ParsedName) string {
	return strings.ToLower(parsed.Title) + "\x00" + strconv.Itoa(parsed.Year) + "\x00" + strconv.Itoa(parsed.Season)
}

func episodeSegmentPosition(parsed ParsedName, maxPartPosition int) int {
	if parsed.EpisodePartNum <= 0 {
		return 0
	}
	switch parsed.EpisodePart {
	case "part":
		if parsed.EpisodePartNum > 1 {
			return parsed.EpisodePartNum - 1
		}
	}
	return 0
}

func ShouldSkipEpisode(parsed ParsedName) bool {
	if parsed.ContentKind == ContentKindExtra || parsed.ContentKind == ContentKindSample {
		return true
	}
	switch parsed.EpisodePart {
	case "extra", "special", "bonus", "sample":
		return true
	default:
		return false
	}
}

func extractYear(base, clean string) int {
	maxYear := time.Now().Year() + 2
	matches := yearRe.FindAllStringSubmatch(clean, -1)
	// 从后往前取首个合理年份，防止把 《Blade Runner 2049》 这类未来年份片名当发行年份切掉。
	for i := len(matches) - 1; i >= 0; i-- {
		year, _ := strconv.Atoi(matches[i][1])
		if year >= 1900 && year <= maxYear {
			return year
		}
	}
	return 0
}

func chineseNumeralDigit(r rune) int {
	switch r {
	case '一':
		return 1
	case '二', '两', '兩':
		return 2
	case '三':
		return 3
	case '四':
		return 4
	case '五':
		return 5
	case '六':
		return 6
	case '七':
		return 7
	case '八':
		return 8
	case '九':
		return 9
	default:
		return 0
	}
}

func parseChineseNumeralSeason(raw string) int {
	runes := []rune(strings.TrimSpace(raw))
	if len(runes) == 0 {
		return 0
	}
	if len(runes) == 1 {
		if runes[0] == '十' {
			return 10
		}
		return chineseNumeralDigit(runes[0])
	}
	if runes[0] == '十' && len(runes) == 2 {
		if d := chineseNumeralDigit(runes[1]); d > 0 {
			return 10 + d
		}
		return 0
	}
	if len(runes) == 2 && runes[1] == '十' {
		if d := chineseNumeralDigit(runes[0]); d > 0 {
			return d * 10
		}
		return 0
	}
	if len(runes) == 3 && runes[1] == '十' {
		hi := chineseNumeralDigit(runes[0])
		lo := chineseNumeralDigit(runes[2])
		if hi > 0 && lo > 0 {
			return hi*10 + lo
		}
	}
	return 0
}

func extractExplicitSeason(base string) (int, bool) {
	if m := cjkStrictSeasonOnlyRe.FindStringSubmatch(base); len(m) > 1 {
		season, err := strconv.Atoi(m[1])
		if err == nil {
			return season, true
		}
	}
	if m := cjkStrictNumSeasonRe.FindStringSubmatch(base); len(m) > 1 {
		if season := parseChineseNumeralSeason(m[1]); season > 0 {
			return season, true
		}
	}
	if m := ordinalSeasonRe.FindStringSubmatch(base); len(m) > 1 {
		season, err := strconv.Atoi(m[1])
		if err == nil && season > 0 {
			return season, true
		}
	}
	if m := seasonOnlyRe.FindStringSubmatch(base); len(m) > 1 {
		season, err := strconv.Atoi(m[1])
		if err == nil {
			return season, true
		}
	}
	return 0, false
}

func extractSeasonEpisode(base string) (int, int, bool) {
	if m := seasonEpisodeRe.FindStringSubmatch(base); len(m) > 2 {
		season, _ := strconv.Atoi(m[1])
		episode, _ := strconv.Atoi(m[2])
		return season, episode, true
	}

	if m := seasonEpisodeNoERe.FindStringSubmatch(base); len(m) > 2 {
		season, _ := strconv.Atoi(m[1])
		episode, _ := strconv.Atoi(m[2])
		return season, episode, true
	}

	if m := seasonXEpisodeRe.FindStringSubmatch(base); len(m) > 2 {
		season, _ := strconv.Atoi(m[1])
		episode, _ := strconv.Atoi(m[2])
		return season, episode, true
	}

	if m := cjkSeasonEpisodeRe.FindStringSubmatch(base); len(m) > 2 {
		season, _ := strconv.Atoi(m[1])
		episode, _ := strconv.Atoi(m[2])
		return season, episode, true
	}

	if m := cjkSeasonEpisodeReRev.FindStringSubmatch(base); len(m) > 2 {
		episode, _ := strconv.Atoi(m[1])
		season, _ := strconv.Atoi(m[2])
		return season, episode, true
	}

	explicitSeason, hasSeason := extractExplicitSeason(base)

	episode, hasEpisode := 0, false
	if m := explicitEpisodeRe.FindStringSubmatch(base); len(m) > 1 {
		episode, _ = strconv.Atoi(m[1])
		hasEpisode = true
	} else if m := cjkEpisodeRangeRe.FindStringSubmatch(base); len(m) > 2 {
		startEp, _ := strconv.Atoi(m[1])
		endEp, _ := strconv.Atoi(m[2])
		if startEp > 0 && endEp > startEp && endEp-startEp <= 3 {
			episode = startEp
			hasEpisode = true
		}
	} else if m := cjkEpisodeRe.FindStringSubmatch(base); len(m) > 1 {
		episode, _ = strconv.Atoi(m[1])
		hasEpisode = true
	} else if m := cjkNumEpisodeRe.FindStringSubmatch(base); len(m) > 1 {
		if ep := parseChineseNumeralSeason(m[1]); ep > 0 {
			episode = ep
			hasEpisode = true
		}
	} else if ep, ok := extractStandaloneCJKEpisode(base); ok {
		episode, hasEpisode = ep, true
	} else {
		// 先剥离完整播出日期（如 2024.11.07 / 2024-11-07 / 2024年11月07日 / 20241107），避免日期末尾的日份被误当成散装集号 E07
		noDateBase := airDateSepRe.ReplaceAllString(base, " ")
		noDateBase = airDateCJKRe.ReplaceAllString(noDateBase, " ")
		noDateBase = airDate8Re.ReplaceAllString(noDateBase, " ")
		if ep, ok := extractLooseEpisodeBeforeTechnicalTags(noDateBase); ok {
			episode, hasEpisode = ep, true
		}
	}

	// 处理“第X期”：
	// - 若没有显式季号但已有其它集号（如日漫 “[某某番 第三期][08]”），则“第X期”作为季号；
	// - 否则（如综艺 “再见爱人.第4季.第03期上” 或 “种地吧.第1期上”），“第X期”作为集号。
	if periodNum, _ := extractCJKPeriodNumber(base); periodNum > 0 {
		if !hasSeason && hasEpisode {
			explicitSeason = periodNum
			hasSeason = true
		} else if !hasEpisode {
			episode = periodNum
			hasEpisode = true
		}
	}

	if hasEpisode {
		if hasSeason {
			return explicitSeason, episode, true
		}
		return 1, episode, false
	}
	if hasSeason {
		return explicitSeason, 0, true
	}
	return 0, 0, false
}

func extractStandaloneCJKEpisode(base string) (int, bool) {
	if !strings.ContainsAny(base, "集话話") {
		return 0, false
	}
	// Avoid misreading pack/range indicators like "全14集", "共12话", "第1-8集", "更至14集".
	cleaned := cjkEpisodeRangeRe.ReplaceAllString(base, " ")
	cleaned = cjkTotalOrRangeEpRe.ReplaceAllString(cleaned, " ")
	if m := cjkBareEpisodeRe.FindStringSubmatch(cleaned); len(m) > 1 {
		episode, _ := strconv.Atoi(m[1])
		if episode > 1 {
			return episode, true
		}
	}
	return 0, false
}

// seasonDirectoryNumber 解析季目录名里的季号（Season 0 / S0 / Saison 4 / 第0季 / 第三季 等）。
// 显式的季 0 是特典季，需要原样保留，不能当成「没写季号」。
func seasonDirectoryNumber(name string) (int, bool) {
	name = strings.TrimSpace(name)
	if m := seasonDirectoryNameRe.FindStringSubmatch(name); len(m) > 1 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	if m := chineseSeasonDirectoryNameRe.FindStringSubmatch(name); len(m) > 1 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	if m := chineseNumSeasonDirectoryNameRe.FindStringSubmatch(name); len(m) > 1 {
		if n := parseChineseNumeralSeason(m[1]); n > 0 {
			return n, true
		}
	}
	return 0, false
}

func extractMultiEpisodeEnd(base string, startEp int) int {
	if startEp <= 0 {
		return 0
	}
	isXFormat := false
	loc := seasonEpisodeRe.FindStringIndex(base)
	if len(loc) == 0 {
		loc = seasonXEpisodeRe.FindStringIndex(base)
		isXFormat = len(loc) > 0
	}
	if len(loc) == 0 {
		loc = explicitEpisodeRe.FindStringIndex(base)
	}
	if len(loc) == 0 {
		if m := cjkEpisodeRangeRe.FindStringSubmatch(base); len(m) > 2 {
			s, _ := strconv.Atoi(m[1])
			e, _ := strconv.Atoi(m[2])
			if s == startEp && e > s && e-s <= 3 {
				return e
			}
		}
		return 0
	}
	pos := loc[1]
	// explicitEpisodeRe / seasonXEpisodeRe may include a single trailing delimiter; step back so tail markers match.
	if pos > 0 && pos <= len(base) {
		switch base[pos-1] {
		case '-', '~', '&', '+', 'x', 'X':
			pos--
		}
	}
	endEp := startEp
	for pos < len(base) {
		sub := multiEpisodeTailRe.FindStringSubmatchIndex(base[pos:])
		if len(sub) < 4 {
			if isXFormat {
				sub = multiEpisodeXTailRe.FindStringSubmatchIndex(base[pos:])
			} else {
				sub = multiEpisodeBareTailRe.FindStringSubmatchIndex(base[pos:])
			}
		}
		if len(sub) < 4 {
			break
		}
		nextEp, err := strconv.Atoi(base[pos+sub[2] : pos+sub[3]])
		if err != nil || nextEp <= endEp || nextEp > startEp+4 {
			break
		}
		endEp = nextEp
		pos += sub[3]
	}
	if endEp > startEp {
		return endEp
	}
	return 0
}

// parseBareNumericEpisode parses bare numeric filenames such as "01.mp4", "12.mkv", "005.mp4", "14v2.mkv",
// or leading numeric filenames followed immediately by technical tags such as "03.1080p.NF.WEB-DL.mkv"
// when the caller already knows the file lives in a TV/season directory context.
func parseBareNumericEpisode(fileName string) (int, bool) {
	stem := strings.TrimSpace(stripKnownMediaExtension(fileName))
	if m := bareNumericEpisodeRe.FindStringSubmatch(stem); len(m) >= 2 {
		ep, err := strconv.Atoi(m[1])
		if err != nil || ep <= 0 || ep > 999 || ep == 480 || ep == 720 {
			return 0, false
		}
		return ep, true
	}
	if m := leadingNumericBeforeTechRe.FindStringSubmatch(stem); len(m) >= 3 {
		ep, err := strconv.Atoi(m[1])
		if err != nil || ep <= 0 || ep > 999 || ep == 264 || ep == 265 || ep == 480 || ep == 720 {
			return 0, false
		}
		restFields := strings.Fields(normalizeLooseSeparators(m[2]))
		if len(restFields) > 0 && (isTechnicalStartToken(restFields[0]) || isQualityOrCodecToken(restFields[0])) {
			return ep, true
		}
	}
	return 0, false
}

// applyBareNumericEpisode sets Episode (and fallback Season) when fileName is a bare numeric
// episode like "01.mp4" or "14v2.mkv", and clears Title if it was just that bare episode number.
func applyBareNumericEpisode(parsed *ParsedName, fileName string, fallbackSeason int, markSeasonExplicit bool) {
	if parsed.Episode != 0 || ShouldSkipEpisode(*parsed) || parsed.AirDate != "" || parsed.ContentKind == ContentKindPilot {
		return
	}
	ep, ok := parseBareNumericEpisode(fileName)
	if !ok {
		return
	}
	parsed.Episode = ep
	if parsed.Season <= 0 {
		if fallbackSeason > 0 {
			parsed.Season = fallbackSeason
			if markSeasonExplicit {
				parsed.SeasonExplicit = true
			}
		} else {
			parsed.Season = 1
		}
	}
	if parsed.ContentKind == "" {
		parsed.ContentKind = ContentKindMain
	}
	if parsed.Title != "" {
		if m := versionedEpisodeRe.FindStringSubmatch(strings.TrimSpace(parsed.Title)); len(m) > 1 {
			if n, err := strconv.Atoi(m[1]); err == nil && n == ep {
				parsed.Title = ""
			}
		}
	}
}

// applyTVMiniseriesPart handles TV miniseries files whose episode is only labeled as
// "Part 03" or "Pt.IV" (without SxxExx), mapping Part N -> S01E0N.
func applyTVMiniseriesPart(parsed *ParsedName, fileName string) {
	if parsed.Episode != 0 || ShouldSkipEpisode(*parsed) || parsed.AirDate != "" || parsed.ContentKind == ContentKindPilot {
		return
	}
	stem := strings.TrimSpace(stripKnownMediaExtension(fileName))
	loc := miniseriesPartRe.FindStringSubmatchIndex(stem)
	if len(loc) < 4 {
		return
	}
	num := parseEpisodePartNumber(stem[loc[2]:loc[3]])
	if num <= 0 || num > 30 {
		return
	}
	parsed.Episode = num
	if parsed.Season <= 0 {
		parsed.Season = 1
	}
	if parsed.ContentKind == "" {
		parsed.ContentKind = ContentKindMain
	}
	parsed.MoviePart = ""
	if loc[0] > 0 {
		if cleanTitle := extractPrimaryTitle(stem[:loc[0]], parsed.Year); cleanTitle != "" {
			parsed.Title = cleanTitle
		}
	}
}

// applyTrailingTVEpisode handles TV filenames that place technical tags at the front
// and end with a bare 2-3 digit episode number (e.g. "【4K高码】三体 01.mp4").
func applyTrailingTVEpisode(parsed *ParsedName, fileName string) {
	if parsed.Episode != 0 || ShouldSkipEpisode(*parsed) || parsed.AirDate != "" || parsed.ContentKind == ContentKindPilot {
		return
	}
	stem := strings.TrimSpace(stripKnownMediaExtension(fileName))
	if cjkTotalOrRangeEpRe.MatchString(stem) || cjkEpisodeRangeRe.MatchString(stem) || numericRangeRe.MatchString(stem) || completeSeasonPackRe.MatchString(stem) {
		return
	}
	loc := trailingTVEpisodeRe.FindStringSubmatchIndex(stem)
	if len(loc) < 4 {
		return
	}
	ep, err := strconv.Atoi(stem[loc[2]:loc[3]])
	if err != nil || ep <= 0 || ep > 300 || ep == 264 || ep == 265 {
		return
	}
	prefix := strings.TrimSpace(stem[:loc[0]])
	if prefix == "" || (!containsCJK(prefix) && countLatinTitleWords(prefix) < 1) {
		return
	}
	prefixFields := strings.Fields(normalizeLooseSeparators(prefix))
	if len(prefixFields) > 0 && isTechnicalNumberPrefix(prefixFields[len(prefixFields)-1]) {
		return
	}
	parsed.Episode = ep
	if parsed.Season <= 0 {
		parsed.Season = 1
	}
	if parsed.ContentKind == "" {
		parsed.ContentKind = ContentKindMain
	}
	if parsed.Title != "" {
		parsed.Title = stripParsedEpisodeFromTitle(parsed.Title, parsed.Season, parsed.Episode)
	}
}

// ApplyTVPathContext enriches a parsed TV episode with parent directory season fallback
// (when Season is not explicitly marked in the filename) and bare numeric episode filenames
// (e.g. "漫长的季节/Season 1/01.mp4").
func ApplyTVPathContext(parsed ParsedName, filePath string) ParsedName {
	cleanPath := strings.TrimSpace(strings.ReplaceAll(filePath, "\\", "/"))
	if strings.Contains(cleanPath, " / ") {
		cleanPath = strings.ReplaceAll(cleanPath, " / ", " ")
	}
	fileName := filepath.Base(cleanPath)
	dirSeason := 0
	if !parsed.SeasonExplicit && !hasExplicitSeasonMarker(fileName) {
		if dirSeason = parseSeasonFromPathDirs(cleanPath); dirSeason > 0 {
			parsed.Season = dirSeason
			parsed.SeasonExplicit = true
		}
	}
	applyBareNumericEpisode(&parsed, fileName, dirSeason, dirSeason > 0)
	applyTVMiniseriesPart(&parsed, fileName)
	applyTrailingTVEpisode(&parsed, fileName)
	if strings.TrimSpace(parsed.Title) == "" {
		if dirTitle := extractShowTitleFromPathDirs(cleanPath); dirTitle != "" {
			parsed.Title = dirTitle
		}
	}
	return parsed
}

// extractShowTitleFromPathDirs backfills a missing TV title from the nearest meaningful
// non-season ancestor directory (e.g. "오징어 게임/시즌 2/07.2160p.NF.WEB-DL.mkv" -> "오징어 게임").
func extractShowTitleFromPathDirs(cleanPath string) string {
	dir := filepath.Dir(cleanPath)
	for i := 0; i < 4 && dir != "" && dir != "." && dir != "/"; i++ {
		base := strings.TrimSpace(filepath.Base(dir))
		parent := filepath.Dir(dir)
		if base == "" || base == "." || base == "/" {
			break
		}
		if !isSeasonDirectoryName(base) && !isGenericMediaContainerDir(base) {
			if parsedDir := ParseMediaName(base); strings.TrimSpace(parsedDir.Title) != "" {
				return strings.TrimSpace(parsedDir.Title)
			}
			cleaned := strings.TrimSpace(normalizeSeparators(removeDecorativeBrackets(stripLeadingNoise(base))))
			if cleaned != "" && !isAllDigits(cleaned) {
				return cleaned
			}
		}
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func isGenericMediaContainerDir(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "specials", "extras", "extra", "bonus", "featurettes", "sp", "ova",
		"tv", "tv shows", "shows", "series", "drama", "anime", "variety", "video", "videos", "media", "downloads", "download",
		"剧集", "电视剧", "综艺", "动漫", "番剧", "电影", "纪录片", "下载", "待整理":
		return true
	default:
		return false
	}
}

func hasExplicitSeasonMarker(name string) bool {
	return seasonEpisodeRe.MatchString(name) ||
		seasonEpisodeNoERe.MatchString(name) ||
		seasonXEpisodeRe.MatchString(name) ||
		seasonOnlyRe.MatchString(name) ||
		ordinalSeasonRe.MatchString(name) ||
		cjkSeasonEpisodeRe.MatchString(name) ||
		cjkSeasonEpisodeReRev.MatchString(name) ||
		cjkStrictSeasonOnlyRe.MatchString(name) ||
		cjkStrictNumSeasonRe.MatchString(name)
}

// hasExplicitEpisodeMarker 判断文件名里是否显式写了集号（E01 / EP01 / 第1集 / 第1期，含 E00）。
// 与 hasExplicitSeasonMarker 分开，是因为 S03 这类只有季号的名称不是单集文件。
func hasExplicitEpisodeMarker(name string) bool {
	if m := cjkEpisodeRangeRe.FindStringSubmatch(name); len(m) > 2 {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		if s > 0 && e > s && e-s <= 3 {
			return true
		}
	}
	return seasonEpisodeRe.MatchString(name) ||
		seasonEpisodeNoERe.MatchString(name) ||
		seasonXEpisodeRe.MatchString(name) ||
		cjkSeasonEpisodeRe.MatchString(name) ||
		cjkSeasonEpisodeReRev.MatchString(name) ||
		explicitEpisodeRe.MatchString(name) ||
		cjkEpisodeRe.MatchString(name) ||
		cjkNumEpisodeRe.MatchString(name) ||
		cjkPeriodNumRe.MatchString(name) ||
		cjkPeriodChineseRe.MatchString(name)
}

// isEpisodeName 判断文件名能否按剧集处理。
// 除常规 S01E01 之外，季 0（S00 特典）与集 0（E00 先导/预告）以及纯日期综艺也算剧集：
// 若把它们当电影，整理器会拿综艺/剧集的名称去查 TMDB 电影，查不到后
// 报「tmdb no movie match」，整批记录为失败。
func isEpisodeName(name string) bool {
	return isParsedEpisode(ParseMediaName(name), name)
}

// isParsedEpisode 判断已解析结果是否算剧集；name 只用于区分「S03 这种只有季号」
// 与「S03E00 这种显式集号」，避免调用方重复解析文件名。
func isParsedEpisode(parsed ParsedName, name string) bool {
	if parsed.Episode > 0 {
		return true
	}
	if parsed.AirDate != "" {
		return true
	}
	if parsed.ContentKind == ContentKindPilot {
		return true
	}
	return parsed.Season > 0 && hasExplicitEpisodeMarker(name)
}

func extractEpisodeSuffix(base string) (string, string, int) {
	loc := seasonEpisodeRe.FindStringIndex(base)
	if len(loc) == 0 {
		loc = seasonEpisodeNoERe.FindStringIndex(base)
	}
	if len(loc) > 0 {
		tail := base[loc[1]:]
		if m := episodeSuffixRe.FindStringSubmatch(tail); len(m) > 2 {
			num := parseEpisodePartNumber(m[2])
			if num <= 0 {
				return "", "", 0
			}
			return normalizeEpisodeSuffix(m[1], m[2]), strings.ToLower(m[1]), num
		}
	}
	return "", "", 0
}

func normalizeEpisodeSuffix(kind, number string) string {
	kind = strings.ToLower(kind)
	switch kind {
	case "part":
		kind = "Part"
	case "cd":
		kind = "CD"
	case "disc", "disk":
		kind = "Disc"
	case "extra":
		kind = "Extra"
	case "special":
		kind = "Special"
	case "bonus":
		kind = "Bonus"
	}
	return kind + strings.ToUpper(number)
}

func parseEpisodePartNumber(s string) int {
	if isAllDigits(s) {
		n, _ := strconv.Atoi(s)
		return n
	}
	total, prev := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		var v int
		switch s[i] {
		case 'i', 'I':
			v = 1
		case 'v', 'V':
			v = 5
		case 'x', 'X':
			v = 10
		case 'l', 'L':
			v = 50
		case 'c', 'C':
			v = 100
		case 'd', 'D':
			v = 500
		case 'm', 'M':
			v = 1000
		default:
			return 0
		}
		if v < prev {
			total -= v
		} else {
			total += v
			prev = v
		}
	}
	return total
}

func extractLooseEpisodeBeforeTechnicalTags(base string) (int, bool) {
	// Mask episode/year ranges like "01-24", "01~12", "2001-2023" before splitting hyphens
	// so range endpoints are never mistaken for a single episode number.
	masked := numericRangeRe.ReplaceAllString(base, " RANGE ")
	// First try standalone bracketed anime episode tags such as "[14][MP4]", "[14v2][1080p]", "[14END][WebRip]".
	if ep, ok := extractBracketedAnimeEpisode(masked); ok {
		return ep, true
	}

	fields := strings.Fields(normalizeLooseSeparators(masked))
	for i := 1; i < len(fields)-1; i++ {
		raw := strings.Trim(fields[i], "_.-[]()（）【】《》=+@!！")
		ep, isVariant, ok := parseLooseEpisodeToken(raw, false)
		if !ok {
			continue
		}
		if isTechnicalNumberPrefix(fields[i-1]) {
			continue
		}
		if isNumericUnitToken(fields[i+1]) {
			continue
		}
		prefix := strings.Join(fields[:i], " ")
		technicalIndex := i + 1
		for technicalIndex < len(fields) && isEpisodeEndToken(fields[technicalIndex]) {
			technicalIndex++
		}
		if technicalIndex >= len(fields) || !isTechnicalStartToken(fields[technicalIndex]) {
			continue
		}
		if !isVariant && !containsCJK(prefix) && countLatinTitleWords(prefix) < 2 {
			continue
		}
		if isVariant && !containsCJK(prefix) && countLatinTitleWords(prefix) < 1 {
			continue
		}
		return ep, true
	}
	return 0, false
}

func extractBracketedAnimeEpisode(base string) (int, bool) {
	matches := bracketRe.FindAllStringIndex(base, -1)
	for _, loc := range matches {
		prefix := strings.TrimSpace(base[:loc[0]])
		if prefix == "" {
			continue
		}
		content := strings.TrimSpace(strings.Trim(base[loc[0]:loc[1]], "[]()（）【】"))
		ep, _, ok := parseLooseEpisodeToken(content, true)
		if !ok {
			continue
		}
		// Require a non-empty title/group word before the episode bracket (not empty or pure quality tags like [1080p]).
		if !containsCJK(prefix) && countLatinTitleWords(prefix) < 1 {
			continue
		}
		rest := strings.TrimSpace(base[loc[1]:])
		if rest == "" {
			continue
		}
		restFields := strings.Fields(normalizeLooseSeparators(rest))
		if len(restFields) == 0 {
			continue
		}
		techIdx := 0
		for techIdx < len(restFields) && isEpisodeEndToken(restFields[techIdx]) {
			techIdx++
		}
		if techIdx >= len(restFields) {
			continue
		}
		nextBracketed := strings.HasPrefix(rest, "[") || strings.HasPrefix(rest, "【") || strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, "（")
		if isNumericUnitToken(restFields[techIdx]) && !(nextBracketed && strings.EqualFold(strings.Trim(restFields[techIdx], "_.-[]()（）【】《》=+@!！"), "gb")) {
			continue
		}
		if isTechnicalStartToken(restFields[techIdx]) || isFansubTailToken(restFields[techIdx]) ||
			(techIdx+1 < len(restFields) && (isTechnicalStartToken(restFields[techIdx+1]) || isFansubTailToken(restFields[techIdx+1]))) {
			return ep, true
		}
	}
	return 0, false
}

func parseLooseEpisodeToken(token string, bracketed bool) (episode int, hasSuffix bool, ok bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return 0, false, false
	}
	m := bracketEpisodeTokenRe.FindStringSubmatch(token)
	if len(m) < 2 {
		return 0, false, false
	}
	numStr := m[1]
	hasSuffix = len(token) > len(numStr)
	if !bracketed && len(numStr) == 3 && strings.HasPrefix(numStr, "0") {
		return 0, false, false
	}
	ep, err := strconv.Atoi(numStr)
	if err != nil || ep <= 0 {
		return 0, false, false
	}
	if !bracketed && ep > 200 {
		return 0, false, false
	}
	if bracketed {
		if ep > 999 || ep == 264 || ep == 265 || ep == 480 || ep == 720 {
			return 0, false, false
		}
	}
	return ep, hasSuffix, true
}

func isTechnicalNumberPrefix(prev string) bool {
	lower := strings.ToLower(strings.Trim(prev, "_.-[]()（）【】《》=+@!！"))
	switch lower {
	case "h", "x", "aac", "ac", "dd", "ddp", "dts", "opus", "flac", "mp", "mpeg", "av", "vp", "hdr", "dv", "dovi", "profile", "p", "part", "vol", "disc", "cd":
		return true
	default:
		return false
	}
}

func isNumericUnitToken(next string) bool {
	lower := strings.ToLower(strings.Trim(next, "_.-[]()（）【】《》=+@!！"))
	switch lower {
	case "bit", "bits", "fps", "kbps", "mbps", "khz", "hz", "gb", "mb", "kb", "ch", "audio", "audios", "channel", "channels":
		return true
	default:
		return false
	}
}

func isFansubTailToken(token string) bool {
	token = strings.Trim(token, "_.-[]()（）【】《》=+@!！")
	if token == "" {
		return false
	}
	if isSubtitleOrLanguageToken(token) {
		return true
	}
	lower := strings.ToLower(token)
	switch lower {
	case "mp4", "mkv", "avi", "ts", "baha", "bilibili", "bglobal", "cr", "crunchyroll", "nf", "netflix", "amzn", "abema", "at-x", "sentai", "hidive", "vrv",
		"avc", "av1", "flac", "opus", "10bit", "8bit", "12bit", "gb", "big5", "jp", "jpn", "sc", "tc", "chs", "cht", "简", "繁", "简日", "繁日", "简繁", "简中", "繁中", "中日", "生肉", "内嵌", "内封":
		return true
	default:
		return false
	}
}

var (
	looseSeparatorReplacer = strings.NewReplacer(
		"_", " ",
		".", " ",
		"-", " ",
		"[", " ",
		"]", " ",
		"(", " ",
		")", " ",
		"【", " ",
		"】", " ",
		"（", " ",
		"）", " ",
	)
	basicSeparatorReplacer = strings.NewReplacer(
		"_", " ",
		".", " ",
		"-", " ",
	)
	safe115NameReplacer = strings.NewReplacer(
		"/", " ",
		"\\", " ",
		":", " -",
		"*", " ",
		"?", " ",
		"\"", "'",
		"<", " ",
		">", " ",
		"|", " ",
	)
)

func normalizeLooseSeparators(s string) string {
	return strings.TrimSpace(multiSpaceRe.ReplaceAllString(looseSeparatorReplacer.Replace(s), " "))
}

func countLatinTitleWords(s string) int {
	count := 0
	for _, token := range strings.Fields(s) {
		token = strings.Trim(token, "_.-[]()（）【】《》=+@!！")
		if token != "" && hasASCIILetter(token) && !isAllDigits(token) && !isQualityOrCodecToken(strings.ToLower(token)) {
			count++
		}
	}
	return count
}

func isEpisodeEndToken(token string) bool {
	token = strings.ToLower(strings.Trim(token, "_.-[]()（）【】《》=+@!！"))
	switch token {
	case "end", "fin", "final", "完", "完结":
		return true
	default:
		return false
	}
}

func isTechnicalStartToken(token string) bool {
	token = strings.Trim(token, "_.-[]()（）【】《》=+@!！")
	if token == "" {
		return false
	}
	lower := strings.ToLower(token)
	if resolutionTokenRe.MatchString(lower) {
		return true
	}
	switch lower {
	case "bd", "4k", "8k", "uhd", "2160p", "1080p", "720p", "480p",
		"web", "webdl", "webrip", "hdtv", "bluray", "bdrip", "bdremux", "tvrip", "dvdrip",
		"hevc", "avc", "av1", "x264", "x265", "h264", "h265",
		"ma10p", "hi10p", "ma444p", "hi444p", "hi444pp",
		"mp4", "mkv", "avi", "ts", "10bit", "8bit", "12bit",
		"baha", "bilibili", "bglobal", "crunchyroll", "cr", "nf", "netflix", "amzn", "abema", "sentai", "hidive":
		return true
	}
	return isQualityOrCodecToken(lower)
}

func extractTitle(base, clean string, season, episode, year int) string {
	if primary := extractPrimaryTitle(base, year); primary != "" {
		return stripParsedEpisodeFromTitle(primary, season, episode)
	}

	title := clean

	cjkParts := extractCJKParts(base)

	latinParts := extractLatinParts(base)

	title = websiteRe.ReplaceAllString(title, " ")
	title = equalsRe.ReplaceAllString(title, " ")
	title = bracketRe.ReplaceAllStringFunc(title, func(match string) string {
		if containsCJK(match) {
			return " " + strings.Trim(match, "[]()（）【】") + " "
		}
		return " "
	})

	title = angleBracketRe.ReplaceAllStringFunc(title, func(match string) string {
		return " " + strings.Trim(match, "《》") + " "
	})

	title = qualityTokenRe.ReplaceAllString(title, " ")
	title = seasonEpisodeRe.ReplaceAllString(title, " ")
	title = seasonEpisodeNoERe.ReplaceAllString(title, " ")
	title = seasonXEpisodeRe.ReplaceAllString(title, " ")
	title = seasonOnlyRe.ReplaceAllString(title, " ")
	title = ordinalSeasonRe.ReplaceAllString(title, " ")
	title = explicitEpisodeRe.ReplaceAllString(title, " ")
	title = cjkEpisodeRe.ReplaceAllString(title, " ")
	title = cjkNumEpisodeRe.ReplaceAllString(title, " ")
	title = cjkSeasonEpisodeRe.ReplaceAllString(title, " ")
	title = cjkSeasonEpisodeReRev.ReplaceAllString(title, " ")
	title = cjkSeasonOnlyRe.ReplaceAllString(title, " ")
	title = cjkNumSeasonRe.ReplaceAllString(title, " ")
	title = cjkEpisodeRangeRe.ReplaceAllString(title, " ")
	title = dateRe.ReplaceAllString(title, " ")
	title = chineseTypeRe.ReplaceAllString(title, " ")
	title = episodeNumberOnlyRe.ReplaceAllString(title, " ")

	if year > 0 {
		title = strings.ReplaceAll(title, strconv.Itoa(year), " ")
	}

	for _, word := range noiseWords() {
		title = strings.ReplaceAll(title, word, " ")
	}

	title = strings.TrimSpace(multiSpaceRe.ReplaceAllString(title, " "))

	title = cleanNumberOnlyTokens(title)

	title = filterNoiseTokens(title)

	if len(cjkParts) > 0 {
		cjkTitle := strings.Join(cjkParts, " ")
		if cjkTitle != "" && !isOnlyNoise(cjkTitle) {
			title = cjkTitle
		}
	} else if title == "" || isOnlyNoise(title) {
		if len(latinParts) > 0 {
			title = strings.Join(latinParts, " ")
		}
	}

	if title == "" {
		title = extractCJKFromBrackets(base)
	}

	if title == "" {
		title = cleanCJKTitle(base)
	}

	if title == "" && len(latinParts) > 0 {
		title = strings.Join(latinParts, " ")
	}

	if len(cjkParts) == 0 && len(latinParts) > 0 && !hasCJKChar(title) {
		title = strings.Join(latinParts, " ")
	}

	return stripParsedEpisodeFromTitle(title, season, episode)
}

func stripParsedEpisodeFromTitle(title string, season, episode int) string {
	if episode <= 0 {
		return title
	}
	words := strings.Fields(title)
	if len(words) == 0 {
		return title
	}
	last := strings.Trim(words[len(words)-1], "_.-[]()（）【】《》=+@!！")
	m := versionedEpisodeRe.FindStringSubmatch(last)
	if len(m) < 2 {
		return title
	}
	n, _ := strconv.Atoi(m[1])
	if n != episode {
		return title
	}
	return strings.Join(words[:len(words)-1], " ")
}

func extractPrimaryTitle(base string, year int) string {
	prefix := titlePrefix(base, year)
	prefix = stripLeadingNoise(prefix)
	if title := extractLeadingBookTitle(prefix); title != "" {
		return title
	}

	prefix = removeDecorativeBrackets(prefix)
	if raw := strings.Trim(strings.TrimSpace(prefix), "._ "); hyphenNumericTitleRe.MatchString(raw) {
		return raw
	}
	// 保留 "K-ON!" / "X-Men" / "WALL-E" / "S.H.I.E.L.D." 这类单字母连字符或点分缩写英文片名，防止拆开后被当成噪声丢弃
	preservedSingleHyphen := singleLetterHyphenRe.MatchString(prefix) || dottedAcronymRe.MatchString(prefix)
	prefix = normalizeSeparators(prefix)
	if preservedSingleHyphen && !containsCJK(prefix) {
		if title := leadingLatinTitleKeepLeadingSingle(prefix); title != "" {
			return title
		}
	}
	prefix = stripLeadingNoise(prefix)
	prefix = removeNoiseWordsFromTitle(prefix)
	prefix = stripLeadingTitleLabels(prefix)

	if title := leadingNumericTitle(prefix, year); title != "" {
		return title
	}
	if title := leadingCJKTitle(prefix); title != "" {
		return title
	}
	if title := leadingLatinTitle(prefix); title != "" {
		return title
	}
	if title := leadingUnicodeTitle(prefix); title != "" {
		return title
	}
	return ""
}

func hasNonASCIILetter(s string) bool {
	for _, r := range s {
		if r > 127 && unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

func leadingUnicodeTitle(s string) string {
	var tokens []string
	for _, raw := range strings.Fields(s) {
		token := strings.Trim(raw, "_.-[]()（）【】《》=+@!！")
		if token == "" || isTitleNoiseToken(token) || isSubtitleOrLanguageToken(token) || isQualityOrCodecToken(token) {
			if len(tokens) > 0 {
				break
			}
			continue
		}
		if hasNonASCIILetter(token) {
			tokens = append(tokens, token)
			continue
		}
		if len(tokens) > 0 {
			break
		}
	}
	return strings.Join(tokens, " ")
}

func leadingLatinTitleKeepLeadingSingle(s string) string {
	fields := strings.Fields(s)
	var tokens []string
	for i, raw := range fields {
		w := strings.Trim(raw, "_.-[]()（）【】《》=+@!！")
		if w == "" || isQualityOrCodecToken(w) || isSubtitleOrLanguageToken(w) {
			if len(tokens) > 0 {
				break
			}
			continue
		}
		if len([]rune(w)) == 1 && hasASCIILetter(w) &&
			((i+1 < len(fields) && hasASCIILetter(fields[i+1])) || (len(tokens) > 0 && hasASCIILetter(tokens[len(tokens)-1]))) {
			tokens = append(tokens, w)
			continue
		}
		if isTitleNoiseToken(w) {
			if len(tokens) > 0 {
				break
			}
			continue
		}
		if hasASCIILetter(w) || isAllDigits(w) {
			tokens = append(tokens, w)
			continue
		}
		if len(tokens) > 0 {
			break
		}
	}
	return strings.Join(tokens, " ")
}

func leadingNumericTitle(s string, year int) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	token := strings.Trim(fields[0], "_.-[]()（）【】《》=+@!！")
	if token == "" || !isAllDigits(token) || token == strconv.Itoa(year) {
		return ""
	}
	for _, field := range fields[1:] {
		if containsCJK(field) {
			return ""
		}
	}
	if len(fields) == 1 {
		return token
	}
	// 如 "2001 A Space Odyssey" / "86 Eighty Six"：保留数字开头的完整英文片名，防止把片名截成 "2001"
	tokens := []string{token}
	for i := 1; i < len(fields); i++ {
		w := strings.Trim(fields[i], "_.-[]()（）【】《》=+@!！")
		if w == "" || isQualityOrCodecToken(w) || isSubtitleOrLanguageToken(w) {
			break
		}
		lower := strings.ToLower(w)
		if isTitleNoiseToken(w) {
			if (lower == "a" || lower == "i") && i+1 < len(fields) && hasASCIILetter(fields[i+1]) && !isTitleNoiseToken(fields[i+1]) {
				tokens = append(tokens, w)
				continue
			}
			if isLatinTitleContinuationAfter(w, tokens[len(tokens)-1]) {
				tokens = append(tokens, w)
				continue
			}
			break
		}
		if hasASCIILetter(w) || isAllDigits(w) {
			tokens = append(tokens, w)
			continue
		}
		break
	}
	return strings.Join(tokens, " ")
}

func titlePrefix(base string, year int) string {
	base = stripLeadingPrefixTags(base)
	cut := len(base)
	for _, re := range []*regexp.Regexp{
		seasonEpisodeRe, seasonEpisodeNoERe, seasonXEpisodeRe, ordinalSeasonRe, seasonOnlyRe,
		cjkSeasonEpisodeRe, cjkSeasonEpisodeReRev, cjkSeasonOnlyRe, cjkStrictNumSeasonRe, cjkEpisodeRangeRe, cjkEpisodeRe, cjkNumEpisodeRe,
		cjkPeriodNumRe, cjkPeriodChineseRe,
		explicitEpisodeRe, airDateSepRe, airDateCJKRe, airDate8Re, qualityTokenRe,
	} {
		if loc := re.FindStringIndex(base); len(loc) > 0 && loc[0] < cut {
			cut = loc[0]
		}
	}
	for _, re := range []*regexp.Regexp{pilotKeywordRe, cjkVariantRe, ovaOadRe} {
		if loc := re.FindStringIndex(base); len(loc) > 0 && loc[0] > 0 && loc[0] < cut {
			cut = loc[0]
		}
	}
	if year > 0 {
		for _, loc := range yearRe.FindAllStringIndex(base, -1) {
			if loc[0] < cut && base[loc[0]:loc[1]] == strconv.Itoa(year) {
				cut = loc[0]
			}
		}
	}
	return strings.TrimSpace(base[:cut])
}

func stripLeadingPrefixTags(s string) string {
	for {
		trimmed := stripLeadingNoise(s)
		content, end, ok := leadingBracket(trimmed)
		if !ok {
			return trimmed
		}
		if isYearToken(content) || isDecorativeBracketContent(content) || cjkEpisodeRe.MatchString(content) || cjkSeasonEpisodeRe.MatchString(content) {
			s = strings.TrimSpace(trimmed[end:])
			continue
		}
		return trimmed
	}
}

func stripLeadingNoise(s string) string {
	for {
		before := s
		s = strings.TrimSpace(s)
		s = leadingNoiseTokenRe.ReplaceAllStringFunc(s, func(match string) string {
			token := strings.Trim(match, "!！=+_ .-")
			if isLeadingTitleLabel(token) || isTitleNoiseToken(token) {
				return ""
			}
			return match
		})
		s = strings.TrimLeft(s, "!！=+_ .-")
		s = strings.TrimSpace(s)
		if m := leadingSitePrefixRe.FindString(s); m != "" {
			s = strings.TrimSpace(s[len(m):])
		}
		if m := leadingPromoBannerRe.FindString(s); m != "" {
			s = strings.TrimSpace(s[len(m):])
		}
		if before == s {
			return s
		}
	}
}

func extractLeadingBookTitle(s string) string {
	s = strings.TrimSpace(s)
	for _, pair := range [][2]string{{"《", "》"}, {"『", "』"}, {"「", "」"}} {
		if !strings.HasPrefix(s, pair[0]) {
			continue
		}
		end := strings.Index(s, pair[1])
		if end <= len(pair[0]) {
			continue
		}
		title := strings.TrimSpace(s[len(pair[0]):end])
		if containsCJK(title) && !isNoiseWord(title) {
			return title
		}
	}
	return ""
}

func removeDecorativeBrackets(s string) string {
	for {
		trimmed := strings.TrimSpace(s)
		content, end, ok := leadingBracket(trimmed)
		if !ok {
			break
		}
		rest := strings.TrimSpace(trimmed[end:])
		if isYearToken(content) || isDecorativeBracketContent(content) || containsCJK(rest) {
			s = rest
			continue
		}
		if containsCJK(content) {
			return content + " " + rest
		}
		s = rest
	}

	s = bracketRe.ReplaceAllStringFunc(s, func(match string) string {
		content := strings.Trim(match, "[]()（）【】")
		if isYearToken(content) || isDecorativeBracketContent(content) {
			return " "
		}
		if containsCJK(content) {
			return " " + content + " "
		}
		return " "
	})
	return angleBracketRe.ReplaceAllStringFunc(s, func(match string) string {
		return " " + strings.Trim(match, "《》『』「」") + " "
	})
}

func leadingBracket(s string) (string, int, bool) {
	if s == "" {
		return "", 0, false
	}
	openRune, openSize := utf8.DecodeRuneInString(s)
	var closeRune rune
	switch openRune {
	case '[':
		closeRune = ']'
	case '(':
		closeRune = ')'
	case '（':
		closeRune = '）'
	case '【':
		closeRune = '】'
	default:
		return "", 0, false
	}
	rest := s[openSize:]
	for i, r := range rest {
		if r == closeRune {
			return strings.TrimSpace(rest[:i]), openSize + i + utf8.RuneLen(closeRune), true
		}
	}
	return "", 0, false
}

func isYearToken(s string) bool {
	s = strings.TrimSpace(s)
	return yearRe.MatchString(s) && len([]rune(s)) == 4
}

var (
	decorativeBracketTokenSet = map[string]struct{}{
		"测试": {}, "新片": {}, "新番": {}, "港片": {}, "美剧": {}, "新剧": {}, "修正": {}, "重制": {}, "导演剪辑": {}, "典藏": {}, "收藏版": {},
		"sp": {}, "ova": {}, "bdmv": {}, "imax": {}, "4k": {}, "3d": {}, "remux": {},
		"无广告": {}, "无水印": {}, "无台标": {}, "纯净版": {}, "纯净": {}, "极速": {}, "独家": {}, "抢先": {}, "全网首发": {}, "全网最快": {},
		"完整版": {}, "高码率": {}, "无删减": {}, "未删减": {}, "高清版": {}, "超清版": {}, "蓝光": {}, "首发": {}, "热播推荐": {}, "强烈推荐": {},
		"精校中字": {}, "官中": {}, "生肉": {}, "熟肉": {}, "中字": {}, "双语": {}, "国语": {}, "粤语": {}, "韩语": {}, "日语": {},
	}
	leadingTitleLabelSet = map[string]struct{}{
		"测试": {}, "新片": {}, "新番": {}, "港片": {}, "美剧": {}, "新剧": {}, "修正": {}, "重制": {},
		"导演剪辑": {}, "典藏": {}, "收藏版": {}, "推荐": {}, "人人影视": {}, "人人": {},
		"sp": {}, "ova": {}, "bdmv": {}, "imax": {}, "4k": {}, "3d": {}, "remux": {},
		"必看": {}, "修正版": {}, "最新高清": {}, "修正音轨": {},
	}
	titleNoiseExactSet = map[string]struct{}{
		"国产剧": {}, "港剧": {}, "台剧": {}, "韩剧": {}, "日剧": {}, "美剧": {}, "英剧": {}, "动画": {}, "电影": {}, "全集": {}, "高清": {},
		"最新": {}, "复制": {}, "请删除": {}, "待校对": {}, "中文标题": {}, "未删减": {}, "网首发": {}, "首发": {}, "组": {},
		"热血推荐": {}, "神作": {}, "催泪弹": {}, "燃爆": {}, "催泪": {}, "搞笑": {}, "神作预定": {}, "新番": {}, "网飞": {},
		"bd": {}, "end": {}, "final": {}, "完": {}, "完结": {}, "hd": {}, "uhd": {}, "remux": {}, "repack": {}, "proper": {},
		"hdtv": {}, "bluray": {}, "webrip": {}, "web": {}, "dl": {}, "hevc": {}, "aac": {}, "ddp": {}, "dd": {},
		"ac3": {}, "eac3": {}, "opus": {}, "flac": {}, "dts": {}, "ma": {}, "atmos": {}, "truehd": {},
		"web-dl": {}, "web.dl": {}, "10bit": {}, "mkv": {}, "mp4": {}, "avi": {}, "ts": {},
		"h264": {}, "h265": {}, "x264": {}, "x265": {}, "avc": {}, "hdr": {}, "hdr10": {}, "imax": {}, "amzn": {}, "nf": {}, "hmax": {},
	}
	qualityOrCodecTokenSet = map[string]struct{}{
		"bd": {}, "p": {}, "bluray": {}, "hd": {}, "web": {}, "dl": {}, "hdtv": {}, "dvd": {}, "remux": {}, "proper": {}, "repack": {},
		"amzn": {}, "imax": {}, "hevc": {}, "aac": {}, "dts": {}, "ddp": {}, "truehd": {}, "atmos": {},
		"x264": {}, "x265": {}, "h264": {}, "h265": {}, "ac3": {}, "eac3": {}, "eng": {}, "chs": {}, "cht": {}, "sub": {},
	}
	noiseExactTokenSet = map[string]struct{}{
		"国产剧": {}, "港剧": {}, "台剧": {}, "韩剧": {}, "日剧": {}, "美剧": {}, "英剧": {}, "动画": {}, "电影": {}, "全集": {}, "高清": {},
		"第": {}, "季": {}, "集": {}, "话": {}, "全": {},
		"最新": {}, "复制": {}, "请删除": {}, "待校对": {}, "中文标题": {}, "未删减": {}, "网首发": {}, "首发": {}, "组": {}, "发烧友": {},
		"yeah": {}, "sbr": {}, "cmct": {}, "asmo": {}, "ntb": {}, "hd": {}, "uhd": {}, "remux": {}, "repack": {}, "proper": {},
		"dsnp": {}, "dvdrip": {}, "xvid": {}, "hdtv": {}, "bluray": {}, "webrip": {}, "web": {}, "dl": {}, "2hd": {}, "k4u": {},
		"合并": {}, "全网首发": {}, "ep": {}, "r": {}, "dts": {}, "ma": {}, "atmos": {}, "aac": {}, "truehd": {}, "hevc": {},
		"web-dl": {}, "web.dl": {}, "hdctv": {}, "10bit": {}, "mkv": {}, "mp4": {}, "avi": {}, "ts": {}, "m2ts": {}, "mov": {},
		"4k4u": {}, "yyds": {}, "avc": {}, "remastered": {},
		"hdr": {}, "imax": {}, "amzn": {}, "netflix": {}, "disney": {}, "amazon": {}, "prime": {},
	}
	noiseSubstringTokens = []string{
		"国产剧", "港剧", "台剧", "韩剧", "日剧", "美剧", "英剧", "动画", "电影", "全集", "高清", "第", "季", "集", "话", "全",
		"最新", "复制", "请删除", "待校对", "中文标题", "未删减", "网首发", "首发", "组", "发烧友",
		"yeah", "sbr", "cmct", "asmo", "ntb", "hd", "uhd", "remux", "repack", "proper",
		"dsnp", "dvdrip", "xvid", "hdtv", "bluray", "webrip", "web", "dl", "2hd", "k4u",
		"合并", "全网首发", "ep", "r", "dts", "ma", "atmos", "aac", "truehd", "hevc",
		"web-dl", "web.dl", "hdctv", "10bit", "mkv", "mp4", "avi", "ts", "m2ts", "mov",
		"4k4u", "yyds", "avc", "remastered",
		"hdr", "imax", "amzn", "netflix", "disney", "amazon", "prime",
	}
	subtitleOrLanguageTokens = []string{
		"字幕", "中字", "英字", "双语", "国语", "粤语", "英语", "韩语", "日语", "内嵌", "外挂", "硬字幕", "软字幕", "chs", "cht", "eng", "sub", "subbed",
	}
	onlyNoisePrefixes = []string{
		"hdtv", "web", "bluray", "bdrip", "dvd", "remux", "proper", "repack", "amzn", "imax", "ngb", "abc", "x264", "x265", "h264", "h265",
	}
	defaultNoiseWords = []string{
		"中英双字", "中英字幕", "内嵌中字", "英语中字", "简繁英字幕", "简繁字幕", "简繁英", "简繁",
		"中字", "英字", "字幕", "全", "全集", "高清", "完整版", "未删减", "剧场版",
		"电影版", "加长版", "导演剪辑版", "BD", "HD", "HDTV", "WEB", "WEB-DL",
		"BluRay", "Blu-Ray", "DVD", "DVDRip", "BDRip", "REMUX", "PROPER", "REPACK",
		"国英双语", "双语", "原声", "配音版", "台配", "大陆版", "港版", "台版",
		"韩语硬字幕", "软字幕", "硬字幕", "内嵌字幕", "外挂字幕", "无字幕",
		"IMAX", "AMZN", "NGB", "ABC", "H264", "H265", "x264", "x265", "HEVC",
		"猴王初问世", "话", "集", "季", "第01", "第02", "第03", "第04", "第05", "第06", "第07", "第08", "第09",
		"第", "季", "国语", "粤语", "英语", "韩语", "硬",
	}
)

func isDecorativeBracketContent(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	if isNoiseWord(s) || isSubtitleOrLanguageToken(s) {
		return true
	}
	if qualityTokenRe.MatchString(s) {
		return true
	}
	if yearRe.MatchString(s) {
		withoutYear := strings.TrimSpace(yearRe.ReplaceAllString(s, ""))
		if withoutYear != "" && isDecorativeBracketContent(withoutYear) {
			return true
		}
	}
	lower := strings.ToLower(s)
	if _, ok := decorativeBracketTokenSet[lower]; ok {
		return true
	}
	if strings.Contains(lower, "www.") || strings.Contains(lower, ".com") || strings.Contains(lower, ".org") || strings.Contains(lower, ".net") || strings.Contains(lower, "公众号") || strings.HasSuffix(s, "字幕组") || strings.HasSuffix(s, "压制组") {
		return true
	}
	return false
}

func removeNoiseWordsFromTitle(s string) string {
	words := strings.Fields(s)
	out := make([]string, 0, len(words))
	for i, word := range words {
		if isLeadingTitleLabel(word) || isTitleNoiseToken(word) || isSubtitleOrLanguageToken(word) {
			lower := strings.ToLower(strings.Trim(word, "_.-[]()（）【】《》=+@!！"))
			if (lower == "a" || lower == "i") && i+1 < len(words) && hasASCIILetter(words[i+1]) && !isTitleNoiseToken(words[i+1]) {
				out = append(out, word)
				continue
			}
			if len(out) > 0 && isLatinTitleContinuationAfter(word, out[len(out)-1]) {
				out = append(out, word)
			}
			continue
		}
		out = append(out, word)
	}
	return strings.Join(out, " ")
}

func leadingCJKTitle(s string) string {
	fields := strings.Fields(s)
	for i, token := range fields {
		token = strings.Trim(token, "_.-[]()（）【】《》=+@!！")
		if token == "" || isTitleNoiseToken(token) || isSubtitleOrLanguageToken(token) {
			continue
		}
		if !containsCJK(token) {
			continue
		}
		title := token
		for j := i + 1; j < len(fields); j++ {
			next := strings.Trim(fields[j], "_.-[]()（）【】《》=+@!！")
			if next == "" || isTitleNoiseToken(next) || isSubtitleOrLanguageToken(next) {
				continue
			}
			if containsCJK(next) && !hasASCIILetter(next) {
				title += " " + next
				continue
			}
			break
		}
		return title
	}
	return ""
}

func leadingLatinTitle(s string) string {
	var tokens []string
	fields := strings.Fields(s)
	for i, raw := range fields {
		token := strings.Trim(raw, "_.-[]()（）【】《》=+@!！")
		if token == "" || isTitleNoiseToken(token) || isSubtitleOrLanguageToken(token) || isAllDigits(token) || isQualityOrCodecToken(token) {
			lower := strings.ToLower(token)
			if (lower == "a" || lower == "i") && i+1 < len(fields) && hasASCIILetter(fields[i+1]) && !isTitleNoiseToken(fields[i+1]) {
				tokens = append(tokens, token)
				continue
			}
			if len(tokens) > 0 && isLatinTitleContinuationAfter(token, tokens[len(tokens)-1]) {
				tokens = append(tokens, token)
				continue
			}
			if len(tokens) > 0 {
				break
			}
			continue
		}
		if hasASCIILetter(token) {
			tokens = append(tokens, token)
			continue
		}
		if len(tokens) > 0 {
			break
		}
	}
	return strings.Join(tokens, " ")
}

func isLatinTitleContinuationAfter(token, previous string) bool {
	if token == "" || isQualityOrCodecToken(token) {
		return false
	}
	lower := strings.ToLower(token)
	if isAllDigits(token) || lower == "x" {
		return true
	}
	return lower == "a" && strings.EqualFold(previous, "upon")
}

func stripLeadingTitleLabels(s string) string {
	words := strings.Fields(s)
	for len(words) > 0 && isLeadingTitleLabel(words[0]) {
		words = words[1:]
	}
	return strings.Join(words, " ")
}

func isLeadingTitleLabel(token string) bool {
	token = strings.Trim(token, "_.-[]()（）【】《》=+@!！")
	_, ok := leadingTitleLabelSet[strings.ToLower(token)]
	return ok
}

func isTitleNoiseToken(token string) bool {
	token = strings.Trim(token, "_.-[]()（）【】《》=+@!！")
	if token == "" {
		return true
	}
	lower := strings.ToLower(token)
	if isQualityOrCodecToken(lower) || strings.HasSuffix(lower, "audio") || strings.HasSuffix(lower, "audios") {
		return true
	}
	if isAllDigits(token) || lower == "x" {
		return false
	}
	if utf8.RuneCountInString(token) == 1 && !containsCJK(token) {
		return true
	}
	if _, ok := leadingTitleLabelSet[lower]; ok {
		return true
	}
	_, ok := titleNoiseExactSet[lower]
	return ok
}

func filterNoiseTokens(title string) string {
	words := strings.Fields(title)
	result := make([]string, 0, len(words))
	for _, word := range words {
		if !isNoiseWord(word) && !isSubtitleOrLanguageToken(word) {
			result = append(result, word)
		}
	}
	return strings.Join(result, " ")
}

func hasCJKChar(s string) bool {
	for _, r := range s {
		if isCJK(r) {
			return true
		}
	}
	return false
}

func extractLatinParts(base string) []string {
	var parts []string
	for _, token := range strings.FieldsFunc(base, func(r rune) bool {
		return r == '_' || r == '.' || r == '-' || r == '[' || r == ']' || r == '(' || r == ')' || r == '（' || r == '）' || r == '【' || r == '】' || unicode.IsDigit(r)
	}) {
		token = strings.TrimSpace(token)
		if token != "" && len(token) > 1 && !containsCJK(token) && hasASCIILetter(token) && !isQualityOrCodecToken(token) {
			parts = append(parts, token)
		}
	}
	return parts
}

func isQualityOrCodecToken(token string) bool {
	_, ok := qualityOrCodecTokenSet[strings.ToLower(token)]
	return ok
}

func extractCJKParts(base string) []string {
	var parts []string
	seen := make(map[string]bool)
	for _, token := range strings.Fields(base) {
		token = strings.TrimSpace(token)
		token = strings.Trim(token, "_.-[]()（）【】《》=+@")
		if token != "" && len(token) > 1 && containsCJK(token) && !isSubtitleOrLanguageToken(token) && !isNoiseWord(token) && !seen[token] {
			seen[token] = true
			parts = append(parts, token)
		}
	}
	return parts
}

func isNoiseWord(token string) bool {
	if len(token) == 1 {
		return true
	}
	if len(token) == 2 && !containsCJK(token) {
		return true
	}
	lower := strings.ToLower(token)
	if len(token) == 3 && (strings.HasPrefix(lower, "s0") || strings.HasPrefix(lower, "s1") || strings.HasPrefix(lower, "e0") || strings.HasPrefix(lower, "e1")) {
		return true
	}
	if len(token) == 4 && (strings.HasPrefix(lower, "e0") || strings.HasPrefix(lower, "e1")) {
		return true
	}
	if len(token) >= 4 && !containsCJK(token) {
		if strings.HasPrefix(lower, "hd") || strings.HasPrefix(lower, "web") || strings.HasPrefix(lower, "blu") ||
			strings.HasPrefix(lower, "dvd") || strings.HasPrefix(lower, "rem") || strings.HasPrefix(lower, "rep") ||
			strings.HasPrefix(lower, "x26") || strings.HasPrefix(lower, "h26") || strings.HasPrefix(lower, "hevc") ||
			strings.HasPrefix(lower, "dts") || strings.HasPrefix(lower, "aac") || strings.HasPrefix(lower, "true") ||
			strings.HasPrefix(lower, "hdr") || strings.HasPrefix(lower, "ima") || strings.HasPrefix(lower, "amz") {
			return true
		}
	}
	if _, ok := noiseExactTokenSet[lower]; ok {
		return true
	}
	for _, t := range noiseSubstringTokens {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

func isSubtitleOrLanguageToken(token string) bool {
	lower := strings.ToLower(token)
	for _, t := range subtitleOrLanguageTokens {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

func cleanNumberOnlyTokens(title string) string {
	words := strings.Fields(title)
	result := make([]string, 0, len(words))
	for _, word := range words {
		if !isAllDigits(word) {
			result = append(result, word)
		}
	}
	return strings.Join(result, " ")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isOnlyNoise(title string) bool {
	if title == "" {
		return true
	}
	titleLower := strings.ToLower(title)
	words := strings.Fields(titleLower)
	for _, word := range words {
		isNoise := false
		for _, prefix := range onlyNoisePrefixes {
			if word == prefix || strings.HasSuffix(word, prefix) {
				isNoise = true
				break
			}
		}
		if !isNoise && containsCJK(word) {
			return false
		}
	}
	return true
}

func containsCJK(s string) bool {
	for _, r := range s {
		if isCJK(r) {
			return true
		}
	}
	return false
}

func extractCJKFromBrackets(base string) string {
	var titles []string
	matches := bracketRe.FindAllString(base, -1)
	for _, match := range matches {
		content := strings.Trim(match, "[]()（）【】")
		if containsCJK(content) {
			titles = append(titles, content)
		}
	}
	return strings.Join(titles, " ")
}

func cleanCJKTitle(base string) string {
	var b strings.Builder
	lastWasSpace := false
	for _, r := range base {
		if isCJK(r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			if r == '_' || r == '.' || r == '-' {
				if !lastWasSpace && b.Len() > 0 {
					b.WriteRune(' ')
					lastWasSpace = true
				}
			} else {
				b.WriteRune(r)
				lastWasSpace = false
			}
		} else if !lastWasSpace && b.Len() > 0 {
			b.WriteRune(' ')
			lastWasSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func noiseWords() []string {
	return defaultNoiseWords
}

func parseQuality(lower string) string {
	switch {
	case strings.Contains(lower, "4320p") || containsWordLower(lower, "8k"):
		return "4320p"
	case strings.Contains(lower, "2160p") || containsWordLower(lower, "4k") || strings.Contains(lower, "ultra hd") || containsWordLower(lower, "uhd"):
		return "2160p"
	case strings.Contains(lower, "1080p"):
		return "1080p"
	case strings.Contains(lower, "720p"):
		return "720p"
	case strings.Contains(lower, "480p"):
		return "480p"
	default:
		return ""
	}
}

func parseSource(lower string) string {
	switch {
	case strings.Contains(lower, "ultra hd blu ray") || strings.Contains(lower, "uhd blu ray") || strings.Contains(lower, "ultra hd bluray") || strings.Contains(lower, "uhd bluray") || strings.Contains(lower, "uhd.bluray") || strings.Contains(lower, "uhd blu-ray"):
		return "UHD BluRay"
	case strings.Contains(lower, "blu-ray") || strings.Contains(lower, "bdmv"):
		return "BluRay"
	case strings.Contains(lower, "blu ray") || strings.Contains(lower, "bluray"):
		return "BluRay"
	case containsWordLower(lower, "bd"):
		return "BluRay"
	case strings.Contains(lower, "bd720p") || strings.Contains(lower, "bd1080p") || strings.Contains(lower, "bdrip"):
		return "BDRip"
	case containsWordLower(lower, "uhd"):
		return "UHD"
	case strings.Contains(lower, "web dl") || strings.Contains(lower, "web-dl") || strings.Contains(lower, "web.dl"):
		return "WEB-DL"
	case strings.Contains(lower, "webrip"):
		return "WEBRip"
	case strings.Contains(lower, "hdtv"):
		return "HDTV"
	case strings.Contains(lower, "bdrip"):
		return "BDRip"
	default:
		return ""
	}
}

func parseReleaseType(lower string) string {
	switch {
	case containsWordLower(lower, "remux"):
		return "Remux"
	case containsWordLower(lower, "proper"):
		return "PROPER"
	case containsWordLower(lower, "repack"):
		return "REPACK"
	default:
		return ""
	}
}

func parseVideoCodec(lower string) string {
	switch {
	case containsWordLower(lower, "hevc") || containsWordLower(lower, "h265") || strings.Contains(lower, "h 265") || strings.Contains(lower, "h.265") || strings.Contains(lower, "x265"):
		return "HEVC"
	case containsWordLower(lower, "h264") || strings.Contains(lower, "h 264") || strings.Contains(lower, "h.264") || strings.Contains(lower, "x264") || containsWordLower(lower, "avc"):
		return "H.264"
	case containsWordLower(lower, "av1"):
		return "AV1"
	default:
		return ""
	}
}

func parseHDRFormats(lower string) []string {
	var formats []string
	if containsDolbyVisionProfile(lower, "7") {
		formats = append(formats, "Dolby Vision P7")
	} else if containsDolbyVisionProfile(lower, "5") {
		formats = append(formats, "Dolby Vision P5")
	} else if containsDolbyVisionProfile(lower, "8") {
		formats = append(formats, "Dolby Vision P8")
	}
	if containsWordLower(lower, "dovi") || containsWordLower(lower, "dv") || strings.Contains(lower, "dolby vision") {
		formats = append(formats, "Dolby Vision")
	}
	if containsWordLower(lower, "hdr10+") || strings.Contains(lower, "hdr10 plus") || containsWordLower(lower, "hdr10plus") {
		formats = append(formats, "HDR10+")
	} else if strings.Contains(lower, "hdr vivid") || strings.Contains(lower, "hdr.vivid") || strings.Contains(lower, "hdr-vivid") {
		formats = append(formats, "HDR Vivid")
	} else if containsWordLower(lower, "hdr10") {
		formats = append(formats, "HDR10")
	} else if containsWordLower(lower, "hlg") {
		formats = append(formats, "HLG")
	} else if containsWordLower(lower, "sdr") {
		formats = append(formats, "SDR")
	} else if containsWordLower(lower, "hdr") {
		formats = append(formats, "HDR")
	}
	return uniqueStrings(formats)
}

func parseAudioCodecs(lower string) []string {
	var codecs []string
	hasAtmos := containsWordLower(lower, "atmos") || strings.Contains(lower, "全景声")
	hasDTSX := strings.Contains(lower, "dts:x") || strings.Contains(lower, "dts-x") || strings.Contains(lower, "dts x")
	hasDTSHD := !hasDTSX && (strings.Contains(lower, "dts hd ma") || strings.Contains(lower, "dts-hd ma") || strings.Contains(lower, "dts.hd ma") || strings.Contains(lower, "dts-hd.ma") || strings.Contains(lower, "dts.hd.ma") || strings.Contains(lower, "dts hd") || strings.Contains(lower, "dts-hd") || strings.Contains(lower, "dts.hd"))
	hasTrueHD := containsWordLower(lower, "truehd")
	hasTrueHDAtmos := hasTrueHD && hasAtmos
	hasDDP := containsWordLower(lower, "ddp") || strings.Contains(lower, "ddp2") || strings.Contains(lower, "ddp5") || strings.Contains(lower, "ddp7") || strings.Contains(lower, "dd+")
	hasEAC3 := containsWordLower(lower, "eac3") || strings.Contains(lower, "e ac3") || strings.Contains(lower, "e-ac3")
	hasDDPAtmos := (hasDDP || hasEAC3) && hasAtmos
	if hasDTSX {
		codecs = append(codecs, "DTS:X")
	}
	if hasTrueHDAtmos {
		codecs = append(codecs, "TrueHD Atmos")
	}
	if hasDTSHD {
		codecs = append(codecs, "DTS-HD MA")
	} else if !hasDTSX && containsWordLower(lower, "dts") {
		codecs = append(codecs, "DTS")
	}
	if hasTrueHD && !hasTrueHDAtmos {
		codecs = append(codecs, "TrueHD")
	}
	if hasDDPAtmos {
		codecs = append(codecs, "DDP Atmos")
	}
	if !hasDDPAtmos && hasDDP {
		codecs = append(codecs, "DDP")
	} else if !hasDDP && (containsWordLower(lower, "dd") || strings.Contains(lower, "dd2") || strings.Contains(lower, "dd5") || strings.Contains(lower, "dd7")) {
		codecs = append(codecs, "DD")
	}
	if !hasDDPAtmos && !hasDDP && hasEAC3 {
		codecs = append(codecs, "E-AC3")
	}
	if containsWordLower(lower, "flac") {
		codecs = append(codecs, "FLAC")
	}
	if containsWordLower(lower, "aac") {
		codecs = append(codecs, "AAC")
	}
	if containsWordLower(lower, "ac3") && !hasEAC3 {
		codecs = append(codecs, "AC3")
	}
	if containsWordLower(lower, "opus") {
		codecs = append(codecs, "Opus")
	}
	if hasAtmos && !hasTrueHDAtmos && !hasDDPAtmos {
		codecs = append(codecs, "Atmos")
	}
	return uniqueStrings(codecs)
}

func parseAudioChannels(lower string) string {
	if m := audioChannelRe.FindStringSubmatch(lower); len(m) > 2 {
		return m[1] + "." + m[2]
	}
	if m := audioChannelCompactRe.FindStringSubmatch(lower); len(m) > 2 {
		return m[1] + "." + m[2]
	}
	return ""
}

func parseAudioLanguages(base string) []string {
	var langs []string
	if strings.Contains(base, "国英") || strings.Contains(base, "国粤") || strings.Contains(base, "国台") || strings.Contains(base, "国日") || strings.Contains(base, "国语") || strings.Contains(base, "普通话") || strings.Contains(base, "公映国语") {
		langs = append(langs, "国语")
	}
	if strings.Contains(base, "粤语") || strings.Contains(base, "粤") {
		langs = append(langs, "粤语")
	}
	if strings.Contains(base, "国英") || strings.Contains(base, "英语") || strings.Contains(base, "英文") {
		langs = append(langs, "英语")
	}
	return uniqueStrings(langs)
}

func parseSubtitles(base, lower string) []string {
	var subtitles []string
	if strings.Contains(base, "PGS") || strings.Contains(base, "pgs") {
		subtitles = append(subtitles, "PGS")
	}
	if strings.Contains(base, "ASS") || strings.Contains(base, "ass") {
		subtitles = append(subtitles, "ASS")
	}
	if strings.Contains(base, "SRT") || strings.Contains(base, "srt") {
		subtitles = append(subtitles, "SRT")
	}
	if strings.Contains(base, "中字") || strings.Contains(base, "中英") || strings.Contains(base, "简中") || strings.Contains(base, "简体") || strings.Contains(base, "简繁") || strings.Contains(base, "简日") || containsWordLower(lower, "chs") {
		subtitles = append(subtitles, "CHS")
	}
	if strings.Contains(base, "繁中") || strings.Contains(base, "繁体") || strings.Contains(base, "简繁") || strings.Contains(base, "繁日") || containsWordLower(lower, "cht") {
		subtitles = append(subtitles, "CHT")
	}
	if strings.Contains(base, "英字") || strings.Contains(base, "英文字幕") || strings.Contains(base, "中英") || strings.Contains(base, "简繁英") {
		subtitles = append(subtitles, "ENG")
	}
	if strings.Contains(base, "官中") {
		subtitles = append(subtitles, "官方中字")
	}
	if containsWordLower(lower, "subbed") || containsWordLower(lower, "sub") {
		subtitles = append(subtitles, "SUB")
	}
	return uniqueStrings(subtitles)
}

func parseColorDepth(lower string) string {
	switch {
	case colorBit12Re.MatchString(lower):
		return "12-bit"
	case colorBit10Re.MatchString(lower) || containsWordLower(lower, "ma10p") || containsWordLower(lower, "hi10p"):
		return "10-bit"
	case colorBit8Re.MatchString(lower):
		return "8-bit"
	default:
		return ""
	}
}

func parseFrameRate(lower string) string {
	if m := frameRateRe.FindStringSubmatch(lower); len(m) > 1 {
		return m[1] + "fps"
	}
	return ""
}

func parseCustomAttributes(base, lower string) []string {
	var attrs []string
	if m := multiAudioRe.FindStringSubmatch(lower); len(m) > 1 {
		attrs = append(attrs, m[1]+"Audios")
	}
	if strings.Contains(base, "多音轨") {
		attrs = append(attrs, "多音轨")
	}
	if strings.Contains(base, "特效") {
		attrs = append(attrs, "特效字幕")
	}
	return uniqueStrings(attrs)
}

func containsDolbyVisionProfile(lower, profile string) bool {
	switch profile {
	case "7":
		return strings.Contains(lower, "dolby vision p7") ||
			strings.Contains(lower, "dolby.vision.p7") ||
			strings.Contains(lower, "dv p7") ||
			strings.Contains(lower, "dv.p7") ||
			strings.Contains(lower, "dovi p7") ||
			strings.Contains(lower, "dovi.p7")
	case "5":
		return strings.Contains(lower, "dolby vision p5") ||
			strings.Contains(lower, "dolby.vision.p5") ||
			strings.Contains(lower, "dv p5") ||
			strings.Contains(lower, "dv.p5") ||
			strings.Contains(lower, "dovi p5") ||
			strings.Contains(lower, "dovi.p5")
	case "8":
		return strings.Contains(lower, "dolby vision p8") ||
			strings.Contains(lower, "dolby.vision.p8") ||
			strings.Contains(lower, "dv p8") ||
			strings.Contains(lower, "dv.p8") ||
			strings.Contains(lower, "dovi p8") ||
			strings.Contains(lower, "dovi.p8")
	default:
		return strings.Contains(lower, "dolby vision p"+profile) ||
			strings.Contains(lower, "dolby.vision.p"+profile) ||
			strings.Contains(lower, "dv p"+profile) ||
			strings.Contains(lower, "dv.p"+profile) ||
			strings.Contains(lower, "dovi p"+profile) ||
			strings.Contains(lower, "dovi.p"+profile)
	}
}

func parseReleaseGroup(base string) string {
	raw := strings.TrimSpace(tmdbTagRe.ReplaceAllString(base, ""))
	cleaned := bracketRe.ReplaceAllString(raw, "")
	if idx := strings.LastIndex(cleaned, "-"); idx >= 0 && idx < len(cleaned)-1 {
		group := strings.TrimSpace(cleaned[idx+1:])
		if dot := strings.Index(group, "."); dot > 0 {
			group = group[:dot]
		}
		if group != "" && !strings.Contains(group, " ") && !isAllDigits(group) {
			switch strings.ToLower(group) {
			case "dl", "hd", "web", "bluray", "bdrip", "dts", "hevc", "x264", "x265":
			default:
				return safe115Name(group)
			}
		}
	}
	// 番剧/字幕组前置方括号发布组（如 "[VCB-Studio] Frieren [01]..."）
	if content, end, ok := leadingBracket(raw); ok && end < len(raw) && strings.TrimSpace(raw[end:]) != "" {
		content = strings.TrimSpace(content)
		if content != "" && !strings.Contains(content, " ") && !isYearToken(content) && !isDecorativeBracketContent(content) && !isAllDigits(content) && !cjkEpisodeRe.MatchString(content) && !cjkSeasonEpisodeRe.MatchString(content) && !qualityTokenRe.MatchString(content) {
			return safe115Name(content)
		}
	}
	return ""
}

func isWordDelimiter(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '.', '_', '@', '+', '-', '/', '[', ']', '(', ')', '【', '】', '（', '）', ',', '&', '|', ':':
		return true
	default:
		return false
	}
}

func containsWord(s, word string) bool {
	if word == "" || len(s) < len(word) {
		return false
	}
	return containsWordLower(strings.ToLower(s), strings.ToLower(word))
}

func containsWordLower(ls, lw string) bool {
	if lw == "" || len(ls) < len(lw) {
		return false
	}
	for offset := 0; offset <= len(ls)-len(lw); {
		idx := strings.Index(ls[offset:], lw)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(lw)
		leftOK := start == 0
		if !leftOK {
			r, _ := utf8.DecodeLastRuneInString(ls[:start])
			leftOK = isWordDelimiter(r)
		}
		rightOK := end == len(ls)
		if !rightOK {
			r, _ := utf8.DecodeRuneInString(ls[end:])
			rightOK = isWordDelimiter(r)
		}
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	if len(values) == 1 {
		if values[0] == "" {
			return nil
		}
		return values
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func normalizeSeparators(s string) string {
	return strings.TrimSpace(multiSpaceRe.ReplaceAllString(basicSeparatorReplacer.Replace(s), " "))
}

func safe115Name(s string) string {
	return strings.TrimSpace(multiSpaceRe.ReplaceAllString(safe115NameReplacer.Replace(s), " "))
}

func isVideoFile(name string, extMap map[string]bool) bool {
	return extMap[strings.ToLower(filepath.Ext(name))]
}
