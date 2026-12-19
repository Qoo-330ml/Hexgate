package hexpool

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"gorm.io/gorm"
)

var (
	sampleDirNames = map[string]struct{}{
		"sample":            {},
		"samples":           {},
		"trailer":           {},
		"trailers":          {},
		"featurettes":       {},
		"behind the scenes": {},
		"deleted scenes":    {},
		"interviews":        {},
		"bdmv":              {},
		"certificate":       {},
		"extras":            {},
		"extra":             {},
		"bonus":             {},
		"menus":             {},
		"theme-music":       {},
		"backdrops":         {},
	}

	reSampleSuffixToken = regexp.MustCompile(`(?i)[\s._\-](?:sample|trailer|teaser|preview)\d*$`)
	reSampleWordToken   = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])(?:sample|trailer|teaser|preview)(?:$|[\s._\-\]\)])`)

	rePersonalMediaPrefix = regexp.MustCompile(`(?i)^(?:img|vid|mov|mvi|dsc|dscn|dji|pxl|gopr|gx0|gh0|wx_|mmexport|lv_0_|rpreplay|screen[\s._-]*recording|录屏|屏幕录制|微信视频|拍摄|录像)[_\-\s0-9]`)
	reCourseKeyword       = regexp.MustCompile(`(?i)(?:第\s*\d+\s*[讲講课課节節章]|课时\s*\d*|公开课|网课|教程|培训|课件|讲座|实战课|零基础|入门到精通|\b(?:lecture|lesson|tutorial|course|chapter)\s*\d*\b)`)
	reParenYear           = regexp.MustCompile(`[\(\[（]((?:19|20)\d{2})[\)\]）]`)
	reMediaIDTag          = regexp.MustCompile(`(?i)(?:tmdb(?:id)?[\s._:=\-]?\d+|imdb[\s._:=\-]?tt\d{6,9}|\btt\d{7,9}\b)`)
)

const (
	sampleMaxSizeBytes  int64 = 300 * 1024 * 1024  // 300 MB for inline sample/trailer token check
	sampleSuffixMaxSize int64 = 2048 * 1024 * 1024 // 2 GB safety cap for trailing -sample/-trailer
)

type organizerTMDBHint struct {
	TMDBID    int
	TMDBTitle string
	TMDBYear  int
	MediaType string
	Season    int
	Episode   int
}

// PublishFilter evaluates whether a directory or video file is eligible to be published to HexPool.
type PublishFilter struct {
	excludeDirNames     map[string]struct{}
	excludeDirPrefixes  []string
	minFileSizeBytes    int64
	excludeSamples      bool
	onlyRecognizedMedia bool
	db                  *gorm.DB
	hintsOnce           sync.Once
	organizerBySHA1     map[string]organizerTMDBHint
	organizerByPath     map[string]organizerTMDBHint
}

// NormalizeExcludeDirs trims, normalizes slashes, and deduplicates exclude_dirs entries.
func NormalizeExcludeDirs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		s := strings.TrimSpace(strings.ReplaceAll(entry, "\\", "/"))
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			s = normalizeDirPath(s)
		} else {
			s = strings.Trim(s, "/")
		}
		if s == "" {
			continue
		}
		key := strings.ToLower(s)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FilterFingerprint returns a deterministic key for all publish filter settings so config changes
// invalidate incremental cursors and trigger automatic reconciliation.
func FilterFingerprint(cfg gcfg.HexPoolConfig) string {
	dirs := NormalizeExcludeDirs(cfg.ExcludeDirs)
	lowerDirs := make([]string, len(dirs))
	for i, d := range dirs {
		lowerDirs[i] = strings.ToLower(d)
	}
	sort.Strings(lowerDirs)
	minMB := cfg.MinFileSizeMB
	if minMB < 0 {
		minMB = 0
	}
	return fmt.Sprintf("ex=%s|min=%d|samp=%t|rec=%t",
		strings.Join(lowerDirs, ","),
		minMB,
		cfg.ExcludeSamples,
		cfg.OnlyRecognizedMedia,
	)
}

func newPublishFilter(cfg gcfg.HexPoolConfig, db *gorm.DB) *PublishFilter {
	f := &PublishFilter{
		minFileSizeBytes:    cfg.EffectiveMinFileSizeBytes(),
		excludeSamples:      cfg.ExcludeSamples,
		onlyRecognizedMedia: cfg.OnlyRecognizedMedia,
		db:                  db,
	}
	for _, entry := range NormalizeExcludeDirs(cfg.ExcludeDirs) {
		lower := strings.ToLower(entry)
		if strings.Contains(lower, "/") {
			f.excludeDirPrefixes = append(f.excludeDirPrefixes, lower)
		} else {
			if f.excludeDirNames == nil {
				f.excludeDirNames = make(map[string]struct{})
			}
			f.excludeDirNames[lower] = struct{}{}
		}
	}
	return f
}

func (f *PublishFilter) ensureOrganizerHints() {
	if f == nil || f.db == nil {
		return
	}
	f.hintsOnce.Do(func() {
		if f.db.Migrator().HasTable(&database.OrganizerRecord{}) {
			f.loadOrganizerHints(f.db)
		}
	})
}

func (f *PublishFilter) loadOrganizerHints(db *gorm.DB) {
	type orgRow struct {
		SHA1        string
		TargetPath  string
		CurrentPath string
		TMDBID      int
		TMDBTitle   string
		TMDBYear    int
		MediaType   string
		Season      int
		Episode     int
	}
	var rows []orgRow
	err := db.Model(&database.OrganizerRecord{}).
		Select("sha1, target_path, current_path, tmdb_id, tmdb_title, tmdb_year, media_type, season, episode").
		Where("tmdb_id > 0").
		Order("id DESC").
		Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return
	}
	f.organizerBySHA1 = make(map[string]organizerTMDBHint, len(rows))
	f.organizerByPath = make(map[string]organizerTMDBHint, len(rows))
	for _, r := range rows {
		hint := organizerTMDBHint{
			TMDBID:    r.TMDBID,
			TMDBTitle: strings.TrimSpace(r.TMDBTitle),
			TMDBYear:  r.TMDBYear,
			MediaType: strings.ToLower(strings.TrimSpace(r.MediaType)),
			Season:    r.Season,
			Episode:   r.Episode,
		}
		if sha := strings.ToUpper(strings.TrimSpace(r.SHA1)); len(sha) == 40 {
			if _, exists := f.organizerBySHA1[sha]; !exists {
				f.organizerBySHA1[sha] = hint
			}
		}
		for _, p := range []string{r.TargetPath, r.CurrentPath} {
			if np := strings.ToLower(normalizeDirPath(p)); np != "" && np != "/" {
				if _, exists := f.organizerByPath[np]; !exists {
					f.organizerByPath[np] = hint
				}
			}
		}
	}
}

func (f *PublishFilter) LookupOrganizerHint(shaNorm, fullPath string) (organizerTMDBHint, bool) {
	if f == nil {
		return organizerTMDBHint{}, false
	}
	f.ensureOrganizerHints()
	if sha := strings.ToUpper(strings.TrimSpace(shaNorm)); sha != "" && len(f.organizerBySHA1) > 0 {
		if hint, ok := f.organizerBySHA1[sha]; ok && hint.TMDBID > 0 {
			return hint, true
		}
	}
	if np := strings.ToLower(normalizeDirPath(fullPath)); np != "" && len(f.organizerByPath) > 0 {
		if hint, ok := f.organizerByPath[np]; ok && hint.TMDBID > 0 {
			return hint, true
		}
	}
	return organizerTMDBHint{}, false
}

// EnrichItem fills missing TMDB metadata from organizer records when available.
func (f *PublishFilter) EnrichItem(item *database.HexPoolPublishedFile) {
	if f == nil || item == nil || item.TMDBID > 0 {
		return
	}
	hint, ok := f.LookupOrganizerHint(item.SHA1, item.FilePath)
	if !ok || hint.TMDBID <= 0 {
		return
	}
	item.TMDBID = hint.TMDBID
	if hint.TMDBTitle != "" {
		item.TMDBTitle = hint.TMDBTitle
	}
	if hint.TMDBYear > 0 {
		item.TMDBYear = hint.TMDBYear
	}
	if hint.MediaType == "movie" || hint.MediaType == "tv" {
		item.MediaType = hint.MediaType
	}
	if hint.Season > 0 && item.Season == 0 {
		item.Season = hint.Season
	}
	if hint.Episode > 0 && item.Episode == 0 {
		item.Episode = hint.Episode
	}
}

// ShouldExcludeDir reports whether a directory path should be pruned/skipped.
func (f *PublishFilter) ShouldExcludeDir(dirPath string) bool {
	if f == nil {
		return false
	}
	clean := strings.ToLower(normalizeDirPath(dirPath))
	if clean == "" {
		return false
	}
	for _, prefix := range f.excludeDirPrefixes {
		if prefix == "/" || clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return true
		}
	}
	if len(f.excludeDirNames) > 0 || f.excludeSamples {
		for _, seg := range strings.Split(clean, "/") {
			if seg == "" {
				continue
			}
			if len(f.excludeDirNames) > 0 {
				if _, hit := f.excludeDirNames[seg]; hit {
					return true
				}
			}
			if f.excludeSamples {
				if _, hit := sampleDirNames[seg]; hit {
					return true
				}
			}
		}
	}
	return false
}

// IsSampleOrClutterFile reports whether a video file looks like a sample, trailer, or Blu-ray/extras clutter.
func IsSampleOrClutterFile(filePath, fileName string, fileSize int64) bool {
	cleanPath := strings.ToLower(normalizeDirPath(filePath))
	if cleanPath != "" {
		parentDir := path.Dir(cleanPath)
		for _, seg := range strings.Split(parentDir, "/") {
			if seg == "" {
				continue
			}
			if _, hit := sampleDirNames[seg]; hit {
				return true
			}
		}
	}
	name := strings.TrimSpace(fileName)
	if name == "" && cleanPath != "" {
		name = path.Base(cleanPath)
	}
	base := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
	if base == "" {
		return false
	}
	if reSampleSuffixToken.MatchString(base) && (fileSize <= 0 || fileSize < sampleSuffixMaxSize) {
		return true
	}
	if reSampleWordToken.MatchString(base) && (fileSize <= 0 || fileSize < sampleMaxSizeBytes) {
		return true
	}
	return false
}

// IsRecognizedMediaFile evaluates whether a video file looks like recognizable movie/TV content
// rather than personal recordings, screen captures, courses, or untitled miscellaneous clips.
func IsRecognizedMediaFile(filePath, fileName string, meta inferredVideoMeta, tmdbID int) bool {
	if tmdbID > 0 {
		return true
	}
	cleanPath := normalizeDirPath(filePath)
	name := strings.TrimSpace(fileName)
	if name == "" && cleanPath != "" {
		name = path.Base(cleanPath)
	}
	base := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
	if base == "" {
		return false
	}

	parentDir := path.Dir(cleanPath)
	parentName := path.Base(parentDir)
	grandParentName := path.Base(path.Dir(parentDir))

	// Explicit TMDB / IMDb ID tag in filename or parent directory.
	if reMediaIDTag.MatchString(base) || reMediaIDTag.MatchString(parentName) {
		return true
	}

	// Reject obvious camera / phone / screen-recording / course patterns.
	if rePersonalMediaPrefix.MatchString(base) {
		return false
	}
	if reCourseKeyword.MatchString(base) || reCourseKeyword.MatchString(parentName) {
		return false
	}

	// TV episodes with explicit episode/season numbering.
	if meta.MediaType == "tv" && meta.Episode > 0 {
		return true
	}

	// Movie with valid release year plus structural or release metadata signal.
	if meta.Year >= 1900 && meta.Year <= 2099 {
		if meta.Quality != "" || meta.Source != "" || meta.VideoCodec != "" {
			return true
		}
		if len([]rune(strings.TrimSpace(meta.Title))) >= 1 {
			if reParenYear.MatchString(base) || reParenYear.MatchString(parentName) || reParenYear.MatchString(grandParentName) {
				return true
			}
		}
	}

	return false
}

// AllowFile reports whether a candidate file passes all configured exclude and purity gates.
func (f *PublishFilter) AllowFile(filePath, fileName string, fileSize int64, meta inferredVideoMeta, tmdbID int) bool {
	if f == nil {
		return true
	}
	cleanPath := normalizeDirPath(filePath)
	if cleanPath != "" && f.ShouldExcludeDir(path.Dir(cleanPath)) {
		return false
	}
	if f.minFileSizeBytes > 0 && fileSize < f.minFileSizeBytes {
		return false
	}
	if f.excludeSamples && IsSampleOrClutterFile(cleanPath, fileName, fileSize) {
		return false
	}
	if f.onlyRecognizedMedia && !IsRecognizedMediaFile(cleanPath, fileName, meta, tmdbID) {
		return false
	}
	return true
}

// AllowPublishedRow checks an existing database row against the current filter.
func (f *PublishFilter) AllowPublishedRow(row database.HexPoolPublishedFile) bool {
	if row.UserDisabled {
		return false
	}
	if f == nil {
		return true
	}
	meta := inferredVideoMeta{
		MediaType:  row.MediaType,
		Title:      row.TMDBTitle,
		Year:       row.TMDBYear,
		Season:     row.Season,
		Episode:    row.Episode,
		Quality:    row.Quality,
		Source:     row.Source,
		VideoCodec: row.VideoCodec,
	}
	if meta.MediaType == "" || (meta.Year == 0 && meta.Episode == 0 && meta.Quality == "") {
		inferred := inferVideoMetaFromPath(row.FilePath, row.FileName)
		if meta.MediaType == "" {
			meta.MediaType = inferred.MediaType
		}
		if meta.Title == "" {
			meta.Title = inferred.Title
		}
		if meta.Year == 0 {
			meta.Year = inferred.Year
		}
		if meta.Season == 0 {
			meta.Season = inferred.Season
		}
		if meta.Episode == 0 {
			meta.Episode = inferred.Episode
		}
		if meta.Quality == "" {
			meta.Quality = inferred.Quality
		}
		if meta.Source == "" {
			meta.Source = inferred.Source
		}
		if meta.VideoCodec == "" {
			meta.VideoCodec = inferred.VideoCodec
		}
	}
	tmdbID := row.TMDBID
	if tmdbID <= 0 {
		if hint, ok := f.LookupOrganizerHint(row.SHA1, row.FilePath); ok {
			tmdbID = hint.TMDBID
		}
	}
	return f.AllowFile(row.FilePath, row.FileName, row.FileSize, meta, tmdbID)
}
