package organizer

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	tmdbTitleSplitPartRe = regexp.MustCompile(`(?i)(?:[(（\[【]\s*(?:上|中|下)(?:集|篇|部)?\s*[)）\]】])|(?:第\s*\d{1,4}\s*[期集话]\s*(?:上|中|下))|(?:^|[\s._\-/])(?:上|中|下)(?:集|篇|部)?(?:$|[\s._\-/])|(?:^|[\s._\-(（\[])(?:part|pt)[\s._-]*(\d{1,2}|[ivxlcdm]+)(?:$|[\s._\-)）\]])`)
	tmdbTitlePeriodRe    = regexp.MustCompile(`第\s*(\d{1,4})\s*[期集话]`)
	tmdbTitleCJKPartRe   = regexp.MustCompile(`(?:[(（\[【]\s*(上|中|下)(?:集|篇|部)?\s*[)）\]】])|(?:第\s*\d{1,4}\s*[期集话]\s*(上|中|下))|(?:^|[\s._\-:：/])(上|中|下)(?:集|篇|部)?(?:$|[\s._\-:：/])`)
	tmdbTitleLatinPartRe = regexp.MustCompile(`(?i)(?:^|[\s._\-(（\[])(?:part|pt)[\s._-]*(\d{1,2}|[ivxlcdm]+)(?:$|[\s._\-)）\]])`)
	tmdbTitleExplicitSP  = regexp.MustCompile(`(?i)(?:sp\b|special|特别篇|特別篇|特番|スペシャル)`)
	trailingSeasonNumRe  = regexp.MustCompile(`(?:[\p{Han}\p{Hiragana}\p{Katakana}\p{Hangul}]|\s)(\d{1,2})$`)
)

// isVarietyMatch reports whether a TMDB match has variety/reality/talk/news genres.
func isVarietyMatch(match *TMDBMatch) bool {
	if match == nil {
		return false
	}
	for _, g := range match.GenreIDs {
		if g == 10764 || g == 10767 || g == 10763 {
			return true
		}
	}
	return false
}

// needsVarietyTMDBProfile determines whether a batch benefits from lazy-loading TMDB per-season episodes.
func needsVarietyTMDBProfile(match *TMDBMatch, episodes []ParsedName) bool {
	if match == nil || match.ID <= 0 || match.Type == "movie" {
		return false
	}
	if isVarietyMatch(match) {
		for _, ep := range episodes {
			if ep.EpisodePart != "" || ep.AirDate != "" || ep.ContentKind == ContentKindPilot || ep.ContentKind == ContentKindExtra || ep.Episode == 0 {
				return true
			}
		}
	}
	for _, ep := range episodes {
		if ep.EpisodePart == "part" || ep.AirDate != "" || ep.ContentKind == ContentKindPilot || ep.ContentKind == ContentKindExtra {
			return true
		}
	}
	return false
}

// GetSeasonEpisodes fetches and caches TMDB episode summaries for a single season.
func (c *TMDBClient) GetSeasonEpisodes(ctx context.Context, tmdbID, seasonNumber int) ([]TMDBEpisodeSummary, error) {
	if c == nil || c.apiKey == "" || tmdbID <= 0 || seasonNumber < 0 {
		return nil, fmt.Errorf("invalid tmdb season request")
	}
	cacheKey := fmt.Sprintf("%d:%d:%s", tmdbID, seasonNumber, c.language)
	now := c.nowTime()
	c.cacheMu.RLock()
	if cached, ok := c.seasonEpisodesCache[cacheKey]; ok && now.Before(cached.expiresAt) {
		out := append([]TMDBEpisodeSummary(nil), cached.episodes...)
		c.cacheMu.RUnlock()
		return out, nil
	}
	c.cacheMu.RUnlock()

	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("language", c.language)
	var raw struct {
		Episodes []struct {
			EpisodeNumber int    `json:"episode_number"`
			Name          string `json:"name"`
			AirDate       string `json:"air_date"`
		} `json:"episodes"`
	}
	path := fmt.Sprintf("/3/tv/%d/season/%d?%s", tmdbID, seasonNumber, q.Encode())
	if err := c.doRequest(ctx, path, &raw); err != nil {
		return nil, err
	}
	out := make([]TMDBEpisodeSummary, 0, len(raw.Episodes))
	for _, e := range raw.Episodes {
		if e.EpisodeNumber <= 0 {
			continue
		}
		out = append(out, TMDBEpisodeSummary{
			Number:  e.EpisodeNumber,
			Name:    strings.TrimSpace(e.Name),
			AirDate: strings.TrimSpace(e.AirDate),
		})
	}
	nowAfter := c.nowTime()
	c.cacheMu.Lock()
	if c.seasonEpisodesCache == nil {
		c.seasonEpisodesCache = make(map[string]tmdbSeasonEpisodesCacheEntry)
	}
	if len(c.seasonEpisodesCache) >= tmdbMaxCacheEntries {
		for k, v := range c.seasonEpisodesCache {
			if !nowAfter.Before(v.expiresAt) {
				delete(c.seasonEpisodesCache, k)
			}
		}
		if len(c.seasonEpisodesCache) >= tmdbMaxCacheEntries {
			clear(c.seasonEpisodesCache)
		}
	}
	c.seasonEpisodesCache[cacheKey] = tmdbSeasonEpisodesCacheEntry{
		episodes:  append([]TMDBEpisodeSummary(nil), out...),
		expiresAt: nowAfter.Add(tmdbSeasonEpisodesCacheTTL),
	}
	c.cacheMu.Unlock()
	return out, nil
}

// EnrichVarietySeasons lazily fetches TMDB episode lists for seasons needed to align variety episodes.
// Failures degrade silently so callers never break when offline or rate-limited.
func (c *TMDBClient) EnrichVarietySeasons(ctx context.Context, match *TMDBMatch, episodes []ParsedName) {
	if c == nil || c.apiKey == "" || match == nil || len(match.Seasons) == 0 || !needsVarietyTMDBProfile(match, episodes) {
		return
	}
	wantSeasons := map[int]bool{}
	hasPilot := false
	for _, ep := range episodes {
		if ep.ContentKind == ContentKindPilot || (ep.Episode == 0 && ep.Season > 0) {
			hasPilot = true
		}
		season := ep.Season
		if season >= 1900 && season <= 2200 {
			if target, ok := tmdbSeasonForYear(match.Seasons, season); ok {
				season = target.Number
			}
		}
		if season <= 0 && ep.AirDate != "" {
			if y := parseYear(ep.AirDate); y > 0 {
				if target, ok := tmdbSeasonForYear(match.Seasons, y); ok {
					season = target.Number
				}
			}
		}
		if season > 0 {
			wantSeasons[season] = true
		}
	}
	if hasPilot {
		wantSeasons[0] = true
	}
	// 纯日期综艺且尚未命中特定季时，补充最近 2 个常规季以便按播出日期反查
	if len(wantSeasons) == 0 {
		for i := len(match.Seasons) - 1; i >= 0 && len(wantSeasons) < 2; i-- {
			if match.Seasons[i].Number > 0 {
				wantSeasons[match.Seasons[i].Number] = true
			}
		}
	}

	seasonIdx := map[int]int{}
	for i := range match.Seasons {
		seasonIdx[match.Seasons[i].Number] = i
	}
	for sNum := range wantSeasons {
		idx, ok := seasonIdx[sNum]
		if !ok || len(match.Seasons[idx].Episodes) > 0 {
			continue
		}
		eps, err := c.GetSeasonEpisodes(ctx, match.ID, sNum)
		if err == nil && len(eps) > 0 {
			match.Seasons[idx].Episodes = eps
			if match.Seasons[idx].EpisodeCount == 0 {
				match.Seasons[idx].EpisodeCount = len(eps)
			}
		}
	}
}

type seasonAirDateIndex struct {
	seasonNumber int
	episodes     []TMDBEpisodeSummary
	byDate       map[string][]TMDBEpisodeSummary
}

func buildSeasonAirDateIndex(seasonNumber int, episodes []TMDBEpisodeSummary) seasonAirDateIndex {
	byDate := make(map[string][]TMDBEpisodeSummary, len(episodes))
	for _, ep := range episodes {
		if ep.AirDate != "" {
			byDate[ep.AirDate] = append(byDate[ep.AirDate], ep)
		}
	}
	return seasonAirDateIndex{
		seasonNumber: seasonNumber,
		episodes:     episodes,
		byDate:       byDate,
	}
}

func (idx seasonAirDateIndex) match(airDate string) []TMDBEpisodeSummary {
	if len(idx.byDate) == 0 || airDate == "" {
		return nil
	}
	if exact := idx.byDate[airDate]; len(exact) > 0 {
		return exact
	}
	target, err := time.Parse("2006-01-02", airDate)
	if err != nil {
		return nil
	}
	prev := target.AddDate(0, 0, -1).Format("2006-01-02")
	next := target.AddDate(0, 0, 1).Format("2006-01-02")
	prevEps := idx.byDate[prev]
	nextEps := idx.byDate[next]
	switch {
	case len(prevEps) == 0 && len(nextEps) == 0:
		return nil
	case len(prevEps) > 0 && len(nextEps) == 0:
		return prevEps
	case len(prevEps) == 0 && len(nextEps) > 0:
		return nextEps
	default:
		near := make([]TMDBEpisodeSummary, 0, len(prevEps)+len(nextEps))
		for _, ep := range idx.episodes {
			if ep.AirDate == prev || ep.AirDate == next {
				near = append(near, ep)
			}
		}
		return near
	}
}

type showAirDateIndex struct {
	seasons  []seasonAirDateIndex
	bySeason map[int]seasonAirDateIndex
}

func buildShowAirDateIndex(seasons []TMDBSeasonSummary) *showAirDateIndex {
	if len(seasons) == 0 {
		return nil
	}
	out := &showAirDateIndex{
		seasons:  make([]seasonAirDateIndex, 0, len(seasons)),
		bySeason: make(map[int]seasonAirDateIndex, len(seasons)),
	}
	for _, s := range seasons {
		if len(s.Episodes) == 0 {
			continue
		}
		idx := buildSeasonAirDateIndex(s.Number, s.Episodes)
		out.seasons = append(out.seasons, idx)
		out.bySeason[s.Number] = idx
	}
	return out
}

func (s *showAirDateIndex) findSeasonByAirDate(airDate string) (int, bool) {
	if s == nil {
		return 0, false
	}
	for _, season := range s.seasons {
		if season.seasonNumber <= 0 {
			continue
		}
		if len(season.match(airDate)) > 0 {
			return season.seasonNumber, true
		}
	}
	return 0, false
}

func (s *showAirDateIndex) findSingleEpisodeByAirDate(preferredSeason int, airDate string) (int, int, bool) {
	if s == nil {
		return 0, 0, false
	}
	if preferredSeason > 0 {
		if season, ok := s.bySeason[preferredSeason]; ok {
			if matched := season.match(airDate); len(matched) > 0 {
				return season.seasonNumber, matched[0].Number, true
			}
		}
	} else {
		for _, season := range s.seasons {
			if matched := season.match(airDate); len(matched) > 0 {
				return season.seasonNumber, matched[0].Number, true
			}
		}
	}
	for _, season := range s.seasons {
		if season.seasonNumber <= 0 {
			continue
		}
		if matched := season.match(airDate); len(matched) > 0 {
			return season.seasonNumber, matched[0].Number, true
		}
	}
	return 0, 0, false
}

func (s *showAirDateIndex) findExplicitSPEpisodeByAirDate(preferredSeason int, airDate string) (int, int, bool) {
	if s == nil {
		return 0, 0, false
	}
	checkSeason := func(season seasonAirDateIndex) (int, int, bool) {
		if season.seasonNumber <= 0 {
			return 0, 0, false
		}
		matched := season.match(airDate)
		if len(matched) == 1 && tmdbTitleExplicitSP.MatchString(matched[0].Name) {
			return season.seasonNumber, matched[0].Number, true
		}
		return 0, 0, false
	}
	if preferredSeason > 0 {
		if season, ok := s.bySeason[preferredSeason]; ok {
			if sn, en, ok := checkSeason(season); ok {
				return sn, en, true
			}
		}
	} else {
		for _, season := range s.seasons {
			if sn, en, ok := checkSeason(season); ok {
				return sn, en, true
			}
		}
	}
	for _, season := range s.seasons {
		if sn, en, ok := checkSeason(season); ok {
			return sn, en, true
		}
	}
	return 0, 0, false
}

type varietySeasonProfile struct {
	hasEpisodes     bool
	episodeCount    int
	tmdbSplitsParts bool
	isWeeklyWholeEp bool
	tmdbPilotIsE01  bool
	specialPilotEp  int
	episodes        []TMDBEpisodeSummary
	airDateIdx      seasonAirDateIndex
}

func analyzeSeasonProfile(match *TMDBMatch, seasonNum int) varietySeasonProfile {
	if match == nil {
		return varietySeasonProfile{}
	}
	var target *TMDBSeasonSummary
	var specials *TMDBSeasonSummary
	for i := range match.Seasons {
		if match.Seasons[i].Number == seasonNum {
			target = &match.Seasons[i]
		} else if match.Seasons[i].Number == 0 {
			specials = &match.Seasons[i]
		}
	}
	if target == nil && specials == nil {
		return varietySeasonProfile{}
	}

	prof := varietySeasonProfile{}
	if target != nil {
		prof.hasEpisodes = len(target.Episodes) > 0
		prof.episodeCount = target.EpisodeCount
		prof.episodes = target.Episodes
		if prof.episodeCount == 0 {
			prof.episodeCount = len(target.Episodes)
		}
	}

	// 查找 Season 0 中匹配本季的先导片（即使当前常规季未拉取单集列表，只要 Season 0 有先导片明细即可对齐）
	if specials != nil && len(specials.Episodes) > 0 {
		seasonYear := 0
		if target != nil {
			seasonYear = target.AirDateYear
			if seasonYear == 0 && len(target.Episodes) > 0 {
				seasonYear = parseYear(target.Episodes[0].AirDate)
			}
		}
		for _, sp := range specials.Episodes {
			if !pilotKeywordRe.MatchString(sp.Name) {
				continue
			}
			spYear := parseYear(sp.AirDate)
			if seasonYear == 0 || spYear == 0 || absInt(spYear-seasonYear) <= 1 {
				prof.specialPilotEp = sp.Number
				break
			}
		}
	}

	if !prof.hasEpisodes {
		return prof
	}

	splitTitleCount := 0
	airDateCounts := map[string]int{}
	var parsedDates []time.Time
	for i, ep := range target.Episodes {
		if i == 0 && ep.Number == 1 && pilotKeywordRe.MatchString(ep.Name) {
			prof.tmdbPilotIsE01 = true
		}
		if tmdbTitleSplitPartRe.MatchString(ep.Name) {
			splitTitleCount++
		}
		if ep.AirDate != "" {
			airDateCounts[ep.AirDate]++
			if t, err := time.Parse("2006-01-02", ep.AirDate); err == nil {
				parsedDates = append(parsedDates, t)
			}
		}
	}
	multiSameDayGroups := 0
	for _, cnt := range airDateCounts {
		if cnt >= 2 {
			multiSameDayGroups++
		}
	}
	if splitTitleCount >= 2 || multiSameDayGroups >= 2 || (len(target.Episodes) <= 4 && (splitTitleCount >= 1 || multiSameDayGroups >= 1)) {
		prof.tmdbSplitsParts = true
	}

	// 检查周播整期特征（不拆集、且相邻集平均间隔 >= 5 天）
	if !prof.tmdbSplitsParts && len(parsedDates) >= 2 {
		sort.Slice(parsedDates, func(i, j int) bool { return parsedDates[i].Before(parsedDates[j]) })
		totalDays := 0.0
		gaps := 0
		for i := 1; i < len(parsedDates); i++ {
			diff := parsedDates[i].Sub(parsedDates[i-1]).Hours() / 24.0
			if diff >= 0 && diff <= 30 {
				totalDays += diff
				gaps++
			}
		}
		if gaps > 0 && totalDays/float64(gaps) >= 5.0 {
			prof.isWeeklyWholeEp = true
		}
	}

	return prof
}

// alignEpisodesWithMatch implements the 4-tier variety & TV episode alignment engine:
// P1: Broadcast AirDate direct match
// P2: Period + TMDB Episode Title anchor match
// P3: Batch cardinality & TMDB season profile (Multi-Part stacking vs Flatten sequential)
// P4: Fallback / legacy compatibility (e.g. Become a Farmer without TMDB episode list)
func alignEpisodesWithMatch(episodes []ParsedName, match *TMDBMatch) []ParsedName {
	normalized := make([]ParsedName, len(episodes))
	copy(normalized, episodes)
	if len(normalized) == 0 {
		return normalized
	}

	var dateIdx *showAirDateIndex
	if match != nil && len(match.Seasons) > 0 {
		dateIdx = buildShowAirDateIndex(match.Seasons)
	}

	// 1. 预处理：年份季映射、纯日期季号反查、衍生变体标记 ArchiveToExtras（样片/预告不归入 extras）
	for i := range normalized {
		ep := &normalized[i]
		if ep.ContentKind == ContentKindSample {
			ep.ArchiveToExtras = false
		} else if ep.ContentKind == ContentKindExtra || ShouldSkipEpisode(*ep) {
			ep.ArchiveToExtras = true
		}
		if match != nil && len(match.Seasons) > 0 {
			if ep.Season >= 1900 && ep.Season <= 2200 {
				if target, ok := tmdbSeasonForYear(match.Seasons, ep.Season); ok {
					ep.Season = target.Number
				}
			} else if !ep.SeasonExplicit && ep.Year >= 1900 && ep.Year <= 2200 && (ep.Episode > 0 || ep.ContentKind == ContentKindExtra || ep.ContentKind == ContentKindPilot) {
				// 如 "Run.for.Time.2024.E09.VIP.Plus"：无显式 Sxx，用年份 2024 反查 TMDB 对应播出年份的季号
				if target, ok := tmdbSeasonForYear(match.Seasons, ep.Year); ok && target.Number > 0 {
					ep.Season = target.Number
					ep.SeasonExplicit = true
				}
			}
			// 若只有 AirDate 而无显式季号，先按 AirDate 在已加载季里反查，再按年份反查
			if ep.AirDate != "" && (!ep.SeasonExplicit || ep.Season <= 0) {
				if foundSeason, ok := dateIdx.findSeasonByAirDate(ep.AirDate); ok {
					ep.Season = foundSeason
					ep.SeasonExplicit = true
				} else if y := parseYear(ep.AirDate); y > 0 {
					if target, ok := tmdbSeasonForYear(match.Seasons, y); ok {
						ep.Season = target.Number
						ep.SeasonExplicit = true
					}
				}
			}
			// 日综/特别篇扶正：若带 AirDate 的 SP 在 TMDB 常规季当日有精确收录且剧集标题本身含 SP/特番/特别篇，视为 TMDB 正规剧集
			if ep.ContentKind == ContentKindExtra && ep.EpisodePart == "special" && ep.AirDate != "" && ep.Episode == 0 {
				if sNum, eNum, ok := dateIdx.findExplicitSPEpisodeByAirDate(ep.Season, ep.AirDate); ok {
					ep.Season = sNum
					ep.SeasonExplicit = true
					ep.Episode = eNum
					ep.ContentKind = ContentKindMain
					ep.EpisodePart = ""
					ep.EpisodeSuffix = ""
					ep.VariantLabel = ""
					ep.ArchiveToExtras = false
				}
			}
			// 续作剧名尾部数字表季号（如 "庆余年2.EP18" / "[换乘恋爱3][E15]"）：仅在未显式标季、TMDB 正式标题不以该数字结尾且存在对应季时启用
			if !ep.SeasonExplicit && (ep.Episode > 0 || ep.ContentKind == ContentKindExtra || ep.ContentKind == ContentKindPilot) {
				if inferredSeason, ok := inferSequelSeasonFromTitle(ep.Title, ep.Episode, match); ok {
					ep.Season = inferredSeason
					ep.SeasonExplicit = true
				}
			}
			// 绝对集号跨季折算（如 "咒术回战 - 25" 在 TMDB S1=24, S2=23 时折算为 S02E01）
			if !ep.SeasonExplicit && ep.Episode > 0 && ep.AirDate == "" && ep.EpisodePart == "" {
				if foldedS, foldedE, ok := foldAbsoluteEpisodeForMatch(ep.Season, ep.Episode, match.Seasons); ok {
					delta := foldedE - ep.Episode
					ep.Season = foldedS
					ep.Episode = foldedE
					if ep.EpisodeEnd > 0 {
						ep.EpisodeEnd += delta
					}
				}
			}
		}
	}

	// 按季分组处理正片与先导片（衍生变体不参与正片序号推进）
	seasonGroups := map[int][]int{}
	seasonOrder := make([]int, 0)
	for i := range normalized {
		ep := &normalized[i]
		if ep.ContentKind == ContentKindExtra || ShouldSkipEpisode(*ep) {
			// 顺手为带 AirDate 却无 Episode 的衍生变体补全归属集号（仅用于 extras 文件名可读性）
			if ep.Episode <= 0 && ep.AirDate != "" && dateIdx != nil {
				if sNum, eNum, ok := dateIdx.findSingleEpisodeByAirDate(ep.Season, ep.AirDate); ok {
					if ep.Season <= 0 {
						ep.Season = sNum
					}
					ep.Episode = eNum
				}
			}
			continue
		}
		s := ep.Season
		if _, exists := seasonGroups[s]; !exists {
			seasonOrder = append(seasonOrder, s)
		}
		seasonGroups[s] = append(seasonGroups[s], i)
	}
	sort.Ints(seasonOrder)

	for _, sNum := range seasonOrder {
		idxs := seasonGroups[sNum]
		prof := analyzeSeasonProfile(match, sNum)
		if dateIdx != nil {
			if idx, ok := dateIdx.bySeason[sNum]; ok {
				prof.airDateIdx = idx
			}
		}
		alignSeasonGroup(normalized, idxs, sNum, prof)
	}

	return normalized
}

func alignSeasonGroup(normalized []ParsedName, idxs []int, seasonNum int, prof varietySeasonProfile) {
	if len(idxs) == 0 {
		return
	}

	// 先分离先导片（pilot / E00）与正片
	pilotIdxs := make([]int, 0)
	mainIdxs := make([]int, 0, len(idxs))
	for _, idx := range idxs {
		ep := normalized[idx]
		if ep.ContentKind == ContentKindPilot || (ep.Episode == 0 && ep.AirDate == "") {
			pilotIdxs = append(pilotIdxs, idx)
		} else {
			mainIdxs = append(mainIdxs, idx)
		}
	}

	// 记录哪些正片已经被 P1(日期) 或 P2(标题) 精确锚定到最终 TMDB 集号
	anchored := make(map[int]bool, len(mainIdxs))

	// === P1: 播出日期直连 ===
	if prof.hasEpisodes {
		byDate := map[string][]int{}
		dateKeys := make([]string, 0)
		for _, idx := range mainIdxs {
			d := normalized[idx].AirDate
			if d == "" {
				continue
			}
			if _, ok := byDate[d]; !ok {
				dateKeys = append(dateKeys, d)
			}
			byDate[d] = append(byDate[d], idx)
		}
		for _, d := range dateKeys {
			group := byDate[d]
			var dayEps []TMDBEpisodeSummary
			if len(prof.airDateIdx.byDate) > 0 {
				dayEps = prof.airDateIdx.match(d)
			} else {
				dayEps = matchTMDBEpisodesByAirDate(prof.episodes, d)
			}
			if len(dayEps) == 0 {
				continue
			}
			sortPartIndices(normalized, group)
			if len(dayEps) >= 2 && len(group) <= len(dayEps) {
				// TMDB 同日录了多集（按半期拆录）→ 一对一展平映射
				for rank, idx := range group {
					targetEp := dayEps[rank].Number
					if len(group) == 1 && normalized[idx].EpisodePart == "part" && normalized[idx].EpisodePartNum >= 1 {
						// 单文件追更：优先按标题分段词或 PartNum 对齐
						if matchedEp, ok := matchPartInTMDBSlice(dayEps, normalized[idx].EpisodePartNum); ok {
							targetEp = matchedEp
						}
					}
					normalized[idx].Episode = targetEp
					normalized[idx].EpisodeSuffix = ""
					normalized[idx].KeepEpisodePart = false
					anchored[idx] = true
				}
			} else if len(dayEps) == 1 {
				// TMDB 当日仅 1 集 → 锁定该集，若存在分段则走 Multi-Part 堆叠
				isMulti := len(group) > 1
				for rank, idx := range group {
					shiftEpisodeNumber(&normalized[idx], dayEps[0].Number)
					if isMulti {
						normalized[idx].KeepEpisodePart = true
						normalized[idx].EpisodePart = "part"
						normalized[idx].EpisodePartNum = rank + 1
						normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", rank+1)
					} else if normalized[idx].EpisodePart == "part" && normalized[idx].EpisodePartNum > 0 {
						normalized[idx].KeepEpisodePart = true
						normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", normalized[idx].EpisodePartNum)
					}
					anchored[idx] = true
				}
			}
		}
	}

	// === P2: 期号 + TMDB 标题精确锚定（解决单集追更缺上下文） ===
	if prof.hasEpisodes {
		bySrcEp := map[int][]int{}
		for _, idx := range mainIdxs {
			if anchored[idx] || normalized[idx].Episode <= 0 {
				continue
			}
			bySrcEp[normalized[idx].Episode] = append(bySrcEp[normalized[idx].Episode], idx)
		}
		for srcEp, group := range bySrcEp {
			matched := matchTMDBEpisodesByPeriodTitle(prof.episodes, srcEp)
			if len(matched) == 0 {
				continue
			}
			sortPartIndices(normalized, group)
			if len(matched) >= 2 {
				// TMDB 标题明确把这一期拆成了多集（如“第3期上”“第3期下”）
				allMatched := true
				targets := make([]int, len(group))
				for rank, idx := range group {
					partNum := normalized[idx].EpisodePartNum
					if epNum, ok := matchPartInTMDBSlice(matched, partNum); ok {
						targets[rank] = epNum
					} else if len(group) == len(matched) {
						targets[rank] = matched[rank].Number
					} else {
						allMatched = false
						break
					}
				}
				if allMatched {
					for rank, idx := range group {
						normalized[idx].Episode = targets[rank]
						normalized[idx].EpisodeSuffix = ""
						normalized[idx].KeepEpisodePart = false
						anchored[idx] = true
					}
				}
			} else if len(matched) == 1 && !prof.tmdbSplitsParts {
				// TMDB 标题明确这一期只对应 1 集 → 锁定并启用 Multi-Part 堆叠
				isMulti := len(group) > 1
				for rank, idx := range group {
					shiftEpisodeNumber(&normalized[idx], matched[0].Number)
					if isMulti {
						normalized[idx].KeepEpisodePart = true
						normalized[idx].EpisodePart = "part"
						normalized[idx].EpisodePartNum = rank + 1
						normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", rank+1)
					} else if normalized[idx].EpisodePart == "part" && normalized[idx].EpisodePartNum > 0 {
						normalized[idx].KeepEpisodePart = true
						normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", normalized[idx].EpisodePartNum)
					}
					anchored[idx] = true
				}
			}
		}
	}

	// === P3 & P4: 未锚定的剩余正片 → 判断 Multi-Part 堆叠 vs Flatten 顺延展平 ===
	remaining := make([]int, 0, len(mainIdxs))
	for _, idx := range mainIdxs {
		if !anchored[idx] {
			remaining = append(remaining, idx)
		}
	}

	if len(remaining) > 0 {
		hasParts := false
		uniquePeriods := map[int]bool{}
		for _, idx := range remaining {
			if normalized[idx].Episode > 0 {
				uniquePeriods[normalized[idx].Episode] = true
			}
			if normalized[idx].EpisodePart == "part" && normalized[idx].EpisodePartNum > 0 {
				hasParts = true
			}
		}

		// 若同一期存在多个文件（哪怕只有一个带 part），也视为存在分段
		epCounts := map[int]int{}
		for _, idx := range remaining {
			if normalized[idx].Episode > 0 {
				epCounts[normalized[idx].Episode]++
				if epCounts[normalized[idx].Episode] > 1 {
					hasParts = true
				}
			}
		}

		if hasParts {
			useMultiPart := decideMultiPartMode(len(uniquePeriods), len(remaining), prof)
			if useMultiPart {
				applyMultiPartStacking(normalized, remaining)
			} else {
				applyFlattenSequential(normalized, remaining)
			}
		}
	}

	// === 先导片（pilot / E00）对齐 ===
	if len(pilotIdxs) > 0 {
		sortPartIndices(normalized, pilotIdxs)
		if prof.tmdbPilotIsE01 {
			// TMDB 把先导片算作本季 E01 → 先导片落 E01，未锚定正片若从 E01 起则整体 +1
			minUnanchored := 0
			for _, idx := range remaining {
				if normalized[idx].Episode > 0 && (minUnanchored == 0 || normalized[idx].Episode < minUnanchored) {
					minUnanchored = normalized[idx].Episode
				}
			}
			if minUnanchored == 1 {
				for _, idx := range remaining {
					if normalized[idx].Episode > 0 {
						shiftEpisodeNumber(&normalized[idx], normalized[idx].Episode+1)
					}
				}
			}
			for rank, idx := range pilotIdxs {
				normalized[idx].Season = seasonNum
				normalized[idx].Episode = 1
				if len(pilotIdxs) > 1 {
					normalized[idx].KeepEpisodePart = true
					normalized[idx].EpisodePart = "part"
					normalized[idx].EpisodePartNum = rank + 1
					normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", rank+1)
				} else if normalized[idx].EpisodePart == "part" && normalized[idx].EpisodePartNum > 0 {
					normalized[idx].KeepEpisodePart = true
					normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", normalized[idx].EpisodePartNum)
				} else {
					normalized[idx].EpisodeSuffix = ""
					normalized[idx].KeepEpisodePart = false
				}
			}
		} else if prof.specialPilotEp > 0 {
			// TMDB Season 0 收录了先导片 → 归入 S00Exx
			for rank, idx := range pilotIdxs {
				normalized[idx].Season = 0
				normalized[idx].SeasonExplicit = true
				normalized[idx].Episode = prof.specialPilotEp
				if len(pilotIdxs) > 1 {
					normalized[idx].KeepEpisodePart = true
					normalized[idx].EpisodePart = "part"
					normalized[idx].EpisodePartNum = rank + 1
					normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", rank+1)
				} else if normalized[idx].EpisodePart == "part" && normalized[idx].EpisodePartNum > 0 {
					normalized[idx].KeepEpisodePart = true
					normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", normalized[idx].EpisodePartNum)
				} else {
					normalized[idx].EpisodeSuffix = ""
					normalized[idx].KeepEpisodePart = false
				}
			}
		} else if prof.hasEpisodes {
			// 已拉取 TMDB 季明细，确认 TMDB 未收录该先导片 → 方案 B：归入 extras 保留
			for rank, idx := range pilotIdxs {
				normalized[idx].ArchiveToExtras = true
				if len(pilotIdxs) > 1 {
					normalized[idx].EpisodePartNum = rank + 1
				}
			}
		}
		// 若 prof.hasEpisodes == false（离线或普通剧集 S03E00）：保持原样 S03E00，向后兼容既有行为。
	}
}

func decideMultiPartMode(uniquePeriods, totalParts int, prof varietySeasonProfile) bool {
	if prof.tmdbSplitsParts {
		return false
	}
	// 单文件孤立追更（如单独整理 S09E01.Part2 且未确认 TMDB 拆集）时保留 partN 堆叠，避免抹成 S09E01 与 Part1 撞名
	if totalParts == 1 {
		return true
	}
	if prof.hasEpisodes {
		if prof.episodeCount > 0 && totalParts > prof.episodeCount {
			return true
		}
		if prof.episodeCount > 0 && uniquePeriods > 0 && absInt(uniquePeriods-prof.episodeCount) < absInt(totalParts-prof.episodeCount) {
			return true
		}
		if prof.isWeeklyWholeEp {
			return true
		}
	} else if prof.episodeCount > 0 && uniquePeriods > 0 {
		// 即使未拉取单季 Episodes，若已知 TMDB 总集数 N 且展平后总段数明显超过 N、去重期数贴近 N，也走 Multi-Part
		if totalParts > prof.episodeCount && absInt(uniquePeriods-prof.episodeCount) < absInt(totalParts-prof.episodeCount) {
			return true
		}
	}
	return false
}

func applyMultiPartStacking(normalized []ParsedName, idxs []int) {
	byEp := map[int][]int{}
	for _, idx := range idxs {
		ep := normalized[idx].Episode
		if ep <= 0 {
			continue
		}
		byEp[ep] = append(byEp[ep], idx)
	}
	for _, group := range byEp {
		if len(group) == 1 {
			idx := group[0]
			if normalized[idx].EpisodePart == "part" && normalized[idx].EpisodePartNum > 0 {
				normalized[idx].KeepEpisodePart = true
				normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", normalized[idx].EpisodePartNum)
			}
			continue
		}
		sortPartIndices(normalized, group)
		for rank, idx := range group {
			normalized[idx].KeepEpisodePart = true
			normalized[idx].EpisodePart = "part"
			normalized[idx].EpisodePartNum = rank + 1
			normalized[idx].EpisodeSuffix = fmt.Sprintf("Part%d", rank+1)
		}
	}
}

func applyFlattenSequential(normalized []ParsedName, idxs []int) {
	sorted := append([]int(nil), idxs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := normalized[sorted[i]], normalized[sorted[j]]
		if a.Episode != b.Episode {
			return a.Episode < b.Episode
		}
		return a.EpisodePartNum < b.EpisodePartNum
	})

	offset := 0
	for i := 0; i < len(sorted); {
		epNum := normalized[sorted[i]].Episode
		if epNum <= 0 {
			i++
			continue
		}
		j := i + 1
		for j < len(sorted) && normalized[sorted[j]].Episode == epNum {
			j++
		}
		group := sorted[i:j]
		if len(group) > 1 {
			// 使用密集位次 0..len(group)-1，避免“上(1)+下(3)”中间跳号！
			for rank, idx := range group {
				normalized[idx].Episode = epNum + offset + rank
				normalized[idx].EpisodeSuffix = ""
				normalized[idx].KeepEpisodePart = false
			}
			offset += len(group) - 1
		} else {
			idx := group[0]
			shiftEpisodeNumber(&normalized[idx], epNum+offset)
			normalized[idx].EpisodeSuffix = ""
			normalized[idx].KeepEpisodePart = false
		}
		i = j
	}
}

func shiftEpisodeNumber(ep *ParsedName, newEp int) {
	if ep.EpisodeEnd > ep.Episode && ep.Episode > 0 {
		ep.EpisodeEnd = newEp + (ep.EpisodeEnd - ep.Episode)
	}
	ep.Episode = newEp
}

func sortPartIndices(normalized []ParsedName, group []int) {
	sort.SliceStable(group, func(i, j int) bool {
		return normalized[group[i]].EpisodePartNum < normalized[group[j]].EpisodePartNum
	})
}

func findSeasonByAirDate(seasons []TMDBSeasonSummary, airDate string) (int, bool) {
	for _, s := range seasons {
		if s.Number <= 0 || len(s.Episodes) == 0 {
			continue
		}
		if len(matchTMDBEpisodesByAirDate(s.Episodes, airDate)) > 0 {
			return s.Number, true
		}
	}
	return 0, false
}

func findSingleEpisodeByAirDate(seasons []TMDBSeasonSummary, preferredSeason int, airDate string) (int, int, bool) {
	for _, s := range seasons {
		if preferredSeason > 0 && s.Number != preferredSeason {
			continue
		}
		if matched := matchTMDBEpisodesByAirDate(s.Episodes, airDate); len(matched) > 0 {
			return s.Number, matched[0].Number, true
		}
	}
	for _, s := range seasons {
		if s.Number <= 0 {
			continue
		}
		if matched := matchTMDBEpisodesByAirDate(s.Episodes, airDate); len(matched) > 0 {
			return s.Number, matched[0].Number, true
		}
	}
	return 0, 0, false
}

func findExplicitSPEpisodeByAirDate(seasons []TMDBSeasonSummary, preferredSeason int, airDate string) (int, int, bool) {
	checkSeason := func(s TMDBSeasonSummary) (int, int, bool) {
		if s.Number <= 0 || len(s.Episodes) == 0 {
			return 0, 0, false
		}
		matched := matchTMDBEpisodesByAirDate(s.Episodes, airDate)
		if len(matched) == 1 && tmdbTitleExplicitSP.MatchString(matched[0].Name) {
			return s.Number, matched[0].Number, true
		}
		return 0, 0, false
	}
	for _, s := range seasons {
		if preferredSeason > 0 && s.Number != preferredSeason {
			continue
		}
		if sn, en, ok := checkSeason(s); ok {
			return sn, en, true
		}
	}
	for _, s := range seasons {
		if sn, en, ok := checkSeason(s); ok {
			return sn, en, true
		}
	}
	return 0, 0, false
}

func matchTMDBEpisodesByAirDate(episodes []TMDBEpisodeSummary, airDate string) []TMDBEpisodeSummary {
	if len(episodes) == 0 || airDate == "" {
		return nil
	}
	var exact []TMDBEpisodeSummary
	for _, ep := range episodes {
		if ep.AirDate == airDate {
			exact = append(exact, ep)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	target, err := time.Parse("2006-01-02", airDate)
	if err != nil {
		return nil
	}
	prev := target.AddDate(0, 0, -1).Format("2006-01-02")
	next := target.AddDate(0, 0, 1).Format("2006-01-02")
	var near []TMDBEpisodeSummary
	for _, ep := range episodes {
		if ep.AirDate == prev || ep.AirDate == next {
			near = append(near, ep)
		}
	}
	return near
}

func matchTMDBEpisodesByPeriodTitle(episodes []TMDBEpisodeSummary, period int) []TMDBEpisodeSummary {
	if period <= 0 {
		return nil
	}
	var matched []TMDBEpisodeSummary
	for _, ep := range episodes {
		m := tmdbTitlePeriodRe.FindStringSubmatch(ep.Name)
		if len(m) > 1 {
			n, err := strconv.Atoi(m[1])
			if err == nil && n == period {
				matched = append(matched, ep)
			}
		}
	}
	return matched
}

func extractTMDBTitlePartNum(name string) int {
	if m := tmdbTitleCJKPartRe.FindStringSubmatch(name); len(m) > 3 {
		for _, g := range m[1:4] {
			if n := cjkPartToNum(g); n > 0 {
				return n
			}
		}
	}
	if m := tmdbTitleLatinPartRe.FindStringSubmatch(name); len(m) > 1 {
		if n := parseEpisodePartNumber(m[1]); n > 0 {
			return n
		}
	}
	return 0
}

func matchPartInTMDBSlice(matched []TMDBEpisodeSummary, partNum int) (int, bool) {
	if len(matched) == 0 {
		return 0, false
	}
	if partNum > 0 {
		for _, ep := range matched {
			if extractTMDBTitlePartNum(ep.Name) == partNum {
				return ep.Number, true
			}
		}
		// 常见情况：只有上(1)和下(3)但 TMDB 标了 Part1/Part2（或 2 条记录）
		if partNum == 3 && len(matched) == 2 {
			return matched[1].Number, true
		}
		if partNum >= 1 && partNum <= len(matched) {
			return matched[partNum-1].Number, true
		}
	}
	return 0, false
}

func inferSequelSeasonFromTitle(parsedTitle string, episode int, match *TMDBMatch) (int, bool) {
	if match == nil || len(match.Seasons) == 0 {
		return 0, false
	}
	title := strings.TrimSpace(parsedTitle)
	m := trailingSeasonNumRe.FindStringSubmatch(title)
	if len(m) < 2 {
		return 0, false
	}
	numStr := m[1]
	n, err := strconv.Atoi(numStr)
	if err != nil || n < 2 || n > 30 {
		return 0, false
	}
	// 如果 TMDB 正式剧名本身就以该数字结尾（如《沙丘2》），不做季号推断
	if strings.HasSuffix(strings.TrimSpace(match.Title), numStr) {
		return 0, false
	}
	for _, s := range match.Seasons {
		if s.Number == n {
			if s.EpisodeCount > 0 && episode > s.EpisodeCount {
				return 0, false
			}
			return n, true
		}
	}
	return 0, false
}

func foldAbsoluteEpisodeForMatch(srcSeason, srcEpisode int, seasons []TMDBSeasonSummary) (int, int, bool) {
	if srcEpisode <= 0 || srcSeason > 1 {
		return 0, 0, false
	}
	regular := tmdbRegularSeasons(seasons)
	if len(regular) < 2 {
		return 0, 0, false
	}
	sort.Slice(regular, func(i, j int) bool { return regular[i].Number < regular[j].Number })
	if regular[0].Number != 1 || srcEpisode <= regular[0].EpisodeCount {
		return 0, 0, false
	}
	rem := srcEpisode
	for _, s := range regular {
		if rem <= s.EpisodeCount {
			return s.Number, rem, true
		}
		rem -= s.EpisodeCount
	}
	return 0, 0, false
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
