package organizer

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

var (
	splitPartCourRe = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【/])(?:part|cour)[\s._-]*([2-9])(?:$|[\s._\-\]\)）】/])|第[二三四2-4]部分|下半[季部]`)
	animeDashEpRe   = regexp.MustCompile(`(?i)[\s._]-\s*(\d{1,4})(?:v\d)?(?:[\s._\[\(（【]|$)`)
	episodePlanExts = map[string]bool{
		".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".wmv": true,
		".flv": true, ".m4v": true, ".ts": true, ".m2ts": true, ".rmvb": true,
		".webm": true, ".iso": true, ".strm": true,
	}
)

// EpisodePlanFileInput describes one candidate file inside a torrent, share, or directory.
type EpisodePlanFileInput struct {
	Index int    `json:"index"`
	Path  string `json:"path"`
	Size  int64  `json:"size"`
}

// EpisodePlanBuildInput configures 3-coordinate (source -> library -> canonical) plan generation.
type EpisodePlanBuildInput struct {
	PlanKey              string
	SubscriptionID       *uint
	AttemptID            *uint
	PipelineJobID        *uint
	TMDBID               int
	MediaType            string // "tv" | "movie"
	MediaTitle           string
	SeasonHint           int
	SeasonEpisodes       map[int]int // optional TMDB episode counts per season (1-based)
	LibrarySeasonOffset  int
	LibraryEpisodeOffset int
	Files                []EpisodePlanFileInput
}

// EpisodePlanBuildResult contains the computed per-file 3-coordinate plan and split-package diagnostics.
type EpisodePlanBuildResult struct {
	PlanKey              string                         `json:"plan_key"`
	MediaType            string                         `json:"media_type"`
	TMDBID               int                            `json:"tmdb_id"`
	MediaTitle           string                         `json:"media_title"`
	SplitPackageDetected bool                           `json:"split_package_detected"`
	SplitPackageReasons  []string                       `json:"split_package_reasons,omitempty"`
	SelectedCount        int                            `json:"selected_count"`
	TotalCount           int                            `json:"total_count"`
	Items                []database.DownloadEpisodePlan `json:"items"`
}

// BuildDownloadEpisodePlan parses a file list into a 3-coordinate (source -> library -> canonical)
// organizer plan and detects split packages, multi-season bundles, absolute numbering remaps,
// and duplicate-episode releases.
func BuildDownloadEpisodePlan(input EpisodePlanBuildInput) (*EpisodePlanBuildResult, error) {
	mediaType := strings.ToLower(strings.TrimSpace(input.MediaType))
	if mediaType != "movie" {
		mediaType = "tv"
	}
	res := &EpisodePlanBuildResult{
		PlanKey:    strings.TrimSpace(input.PlanKey),
		MediaType:  mediaType,
		TMDBID:     input.TMDBID,
		MediaTitle: strings.TrimSpace(input.MediaTitle),
		TotalCount: len(input.Files),
		Items:      make([]database.DownloadEpisodePlan, 0, len(input.Files)),
	}
	if len(input.Files) == 0 {
		return res, nil
	}

	reasonSet := make(map[string]struct{})
	addReason := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		if _, ok := reasonSet[r]; !ok {
			reasonSet[r] = struct{}{}
			res.SplitPackageReasons = append(res.SplitPackageReasons, r)
		}
	}

	sourceSeasons := make(map[int]struct{})
	canonicalSeasons := make(map[int]struct{})
	type coordKey struct{ s, e int }
	canonicalDupes := make(map[coordKey][]int) // canonical coord -> item indices

	// Sort seasons ascending if SeasonEpisodes provided, for absolute-episode mapping.
	orderedSeasons := make([]int, 0, len(input.SeasonEpisodes))
	for sNum, epCnt := range input.SeasonEpisodes {
		if sNum > 0 && epCnt > 0 {
			orderedSeasons = append(orderedSeasons, sNum)
		}
	}
	sort.Ints(orderedSeasons)

	for i, f := range input.Files {
		cleanPath := strings.TrimSpace(strings.ReplaceAll(f.Path, "\\", "/"))
		baseName := filepath.Base(cleanPath)
		ext := strings.ToLower(filepath.Ext(baseName))
		isVideo := episodePlanExts[ext]

		item := database.DownloadEpisodePlan{
			PlanKey:        res.PlanKey,
			SubscriptionID: input.SubscriptionID,
			AttemptID:      input.AttemptID,
			PipelineJobID:  input.PipelineJobID,
			TMDBID:         input.TMDBID,
			MediaType:      mediaType,
			MediaTitle:     res.MediaTitle,
			FileIndex:      f.Index,
			FilePath:       cleanPath,
			FileSize:       f.Size,
		}

		if !isVideo {
			item.Selected = false
			item.OrganizeStatus = database.EpisodePlanStatusSkipped
			item.Note = "非视频文件，默认跳过"
			res.Items = append(res.Items, item)
			continue
		}

		parsed := ParseMediaName(baseName)
		if mediaType == "movie" {
			item.Selected = !ShouldSkipEpisode(parsed)
			if item.Selected {
				item.OrganizeStatus = database.EpisodePlanStatusPlanned
			} else {
				item.OrganizeStatus = database.EpisodePlanStatusSkipped
				item.Note = "疑似花絮/预告，默认跳过"
			}
			res.Items = append(res.Items, item)
			continue
		}

		// TV coordinate derivation
		// Check parent directory for season hint when filename lacks explicit season marker.
		dirSeason := parseSeasonFromPathDirs(cleanPath)
		srcSeason := parsed.Season
		if srcSeason == 0 {
			if dirSeason > 0 {
				srcSeason = dirSeason
			} else if input.SeasonHint > 0 {
				srcSeason = input.SeasonHint
			} else if parsed.Episode > 0 {
				srcSeason = 1
			}
		}
		srcEpisode := parsed.Episode
		if srcEpisode <= 0 {
			if m := animeDashEpRe.FindStringSubmatch(strings.TrimSuffix(baseName, ext)); len(m) == 2 {
				if epNum := parsePositiveInt(m[1]); epNum > 0 && epNum < 1900 {
					srcEpisode = epNum
				}
			}
		}
		if srcSeason == 0 && srcEpisode > 0 {
			if dirSeason > 0 {
				srcSeason = dirSeason
			} else if input.SeasonHint > 0 {
				srcSeason = input.SeasonHint
			} else {
				srcSeason = 1
			}
		}

		item.SourceSeason = srcSeason
		item.SourceEpisode = srcEpisode

		if ShouldSkipEpisode(parsed) || srcEpisode <= 0 {
			item.Selected = false
			item.OrganizeStatus = database.EpisodePlanStatusSkipped
			if ShouldSkipEpisode(parsed) {
				item.Note = "非正片附加内容（花絮/SP/PV），默认跳过"
			} else {
				item.Note = "未解析出集数，请手动确认"
			}
			res.Items = append(res.Items, item)
			continue
		}

		// Canonical coordinate: map absolute episode numbers across TMDB seasons when applicable.
		canSeason, canEpisode := mapCanonicalCoordinate(srcSeason, srcEpisode, parsed.SeasonExplicit || dirSeason > 0, orderedSeasons, input.SeasonEpisodes)

		// Detect Part/Cour split marker in path (e.g., "Part 2", "Cour 2").
		partMatch := splitPartCourRe.FindStringSubmatch(cleanPath)
		if len(partMatch) > 0 {
			addReason("检测到拆季/Part 标记，请核对入库季集偏移")
			item.SplitPackageDetected = true
			item.SplitPackageReason = "检测到拆季/Part 标记"
		}

		if canSeason != srcSeason || canEpisode != srcEpisode {
			addReason(fmt.Sprintf("检测到绝对集号跨季重映射（S%02dE%02d → S%02dE%02d）", srcSeason, srcEpisode, canSeason, canEpisode))
			item.SplitPackageDetected = true
			if item.SplitPackageReason == "" {
				item.SplitPackageReason = fmt.Sprintf("绝对集号映射 S%02dE%02d → S%02dE%02d", srcSeason, srcEpisode, canSeason, canEpisode)
			}
		}

		libSeason := canSeason + input.LibrarySeasonOffset
		if libSeason < 0 {
			libSeason = 0
		}
		libEpisode := canEpisode + input.LibraryEpisodeOffset
		if libEpisode < 1 {
			libEpisode = canEpisode
		}

		item.CanonicalSeason = canSeason
		item.CanonicalEpisode = canEpisode
		item.LibrarySeason = libSeason
		item.LibraryEpisode = libEpisode
		item.Selected = true
		item.OrganizeStatus = database.EpisodePlanStatusPlanned

		if srcSeason > 0 {
			sourceSeasons[srcSeason] = struct{}{}
		}
		if canSeason > 0 {
			canonicalSeasons[canSeason] = struct{}{}
		}
		canonicalDupes[coordKey{s: canSeason, e: canEpisode}] = append(canonicalDupes[coordKey{s: canSeason, e: canEpisode}], i)
		res.Items = append(res.Items, item)
	}

	// Post-pass 1: Multi-season bundle detection
	if len(sourceSeasons) > 1 || len(canonicalSeasons) > 1 {
		addReason(fmt.Sprintf("检测到多季混合资源包（覆盖 %d 个季）", maxInt(len(sourceSeasons), len(canonicalSeasons))))
	}

	// Post-pass 2: Duplicate canonical episode deduplication (keep largest file selected)
	for coord, idxs := range canonicalDupes {
		if len(idxs) <= 1 {
			continue
		}
		addReason(fmt.Sprintf("检测到同集多版本重复文件（S%02dE%02d × %d），已默认保留最大体积文件", coord.s, coord.e, len(idxs)))
		bestIdx := idxs[0]
		for _, idx := range idxs[1:] {
			if res.Items[idx].FileSize > res.Items[bestIdx].FileSize {
				bestIdx = idx
			}
		}
		for _, idx := range idxs {
			res.Items[idx].SplitPackageDetected = true
			if idx != bestIdx {
				res.Items[idx].Selected = false
				res.Items[idx].OrganizeStatus = database.EpisodePlanStatusSkipped
				res.Items[idx].Note = fmt.Sprintf("与同集 S%02dE%02d 重复，已保留更大体积版本", coord.s, coord.e)
			}
		}
	}

	// Movie multi-file dedupe: if >1 selected movie videos, keep largest selected
	if mediaType == "movie" {
		selectedIdxs := make([]int, 0)
		for i := range res.Items {
			if res.Items[i].Selected {
				selectedIdxs = append(selectedIdxs, i)
			}
		}
		if len(selectedIdxs) > 1 {
			bestIdx := selectedIdxs[0]
			for _, idx := range selectedIdxs[1:] {
				if res.Items[idx].FileSize > res.Items[bestIdx].FileSize {
					bestIdx = idx
				}
			}
			for _, idx := range selectedIdxs {
				if idx != bestIdx {
					res.Items[idx].Selected = false
					res.Items[idx].OrganizeStatus = database.EpisodePlanStatusSkipped
					res.Items[idx].Note = "同电影多视频文件，已默认保留最大正片"
				}
			}
		}
	}

	res.SplitPackageDetected = len(res.SplitPackageReasons) > 0
	joinedReason := strings.Join(res.SplitPackageReasons, "；")
	for i := range res.Items {
		if res.SplitPackageDetected {
			res.Items[i].SplitPackageDetected = true
			if res.Items[i].SplitPackageReason == "" {
				res.Items[i].SplitPackageReason = joinedReason
			}
		}
		if res.Items[i].Selected {
			res.SelectedCount++
		}
	}
	return res, nil
}

func parseSeasonFromPathDirs(cleanPath string) int {
	dir := filepath.Dir(cleanPath)
	if dir == "." || dir == "/" || dir == "" {
		return 0
	}
	parts := strings.Split(dir, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(parts[i])
		if seg == "" {
			continue
		}
		if m := seasonDirectoryNameRe.FindStringSubmatch(seg); len(m) == 2 {
			if n := parsePositiveInt(m[1]); n > 0 {
				return n
			}
		}
		if m := chineseSeasonDirectoryNameRe.FindStringSubmatch(seg); len(m) == 2 {
			if n := parsePositiveInt(m[1]); n > 0 {
				return n
			}
		}
		p := ParseMediaName(seg)
		if p.Season > 0 && p.SeasonExplicit {
			return p.Season
		}
	}
	return 0
}

func mapCanonicalCoordinate(
	srcSeason, srcEpisode int,
	hasExplicitSeason bool,
	orderedSeasons []int,
	seasonEpisodes map[int]int,
) (int, int) {
	if srcEpisode <= 0 || len(orderedSeasons) == 0 {
		return srcSeason, srcEpisode
	}
	// If season is explicit and episode fits within that season's TMDB count, keep as-is.
	if hasExplicitSeason && srcSeason > 0 {
		if cnt, ok := seasonEpisodes[srcSeason]; ok && cnt > 0 && srcEpisode <= cnt {
			return srcSeason, srcEpisode
		}
	}
	// If episode exceeds season 1's episode count (absolute numbering), fold across TMDB seasons.
	firstSeason := orderedSeasons[0]
	firstCount := seasonEpisodes[firstSeason]
	if (srcSeason <= firstSeason || !hasExplicitSeason) && firstCount > 0 && srcEpisode > firstCount {
		rem := srcEpisode
		for _, sNum := range orderedSeasons {
			cnt := seasonEpisodes[sNum]
			if rem <= cnt {
				return sNum, rem
			}
			rem -= cnt
		}
	}
	return srcSeason, srcEpisode
}

func parsePositiveInt(s string) int {
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
