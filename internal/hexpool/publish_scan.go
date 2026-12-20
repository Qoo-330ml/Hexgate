package hexpool

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

const (
	maxScanDepth      = 12
	upsertTxBatchSize = 500
)

var (
	videoExtensions = map[string]struct{}{
		".mkv":  {},
		".mp4":  {},
		".ts":   {},
		".m2ts": {},
		".avi":  {},
		".mov":  {},
		".iso":  {},
		".rmvb": {},
		".flv":  {},
		".wmv":  {},
		".webm": {},
		".m4v":  {},
		".mpg":  {},
		".mpeg": {},
	}
	shareableVideoExtensions = []string{
		".avi", ".flv", ".iso", ".m2ts", ".m4v", ".mkv", ".mov",
		".mp4", ".mpeg", ".mpg", ".rmvb", ".ts", ".webm", ".wmv",
	}
	reSeasonEpisode    = regexp.MustCompile(`(?i)\bS(\d{1,2})\s*[.\-_ ]?E(\d{1,4})\b`)
	reEpisodeOnly      = regexp.MustCompile(`(?i)(?:\bEP?(\d{1,3})\b|第\s*(\d{1,3})\s*[集话話])`)
	reSeasonDir        = regexp.MustCompile(`(?i)(?:\bSeason\s*(\d{1,2})\b|\bS(\d{1,2})\b|第\s*(\d{1,2})\s*季)`)
	reYear             = regexp.MustCompile(`(?:^|[\s.(\[_-])((?:19|20)\d{2})(?:$|[\s.)\]_-])`)
	reQuality          = regexp.MustCompile(`(?i)\b(2160p|4k|uhd|1080p|1080i|720p|480p)\b`)
	reSource           = regexp.MustCompile(`(?i)\b(remux|blu-?ray|bdrip|web-?dl|webrip|hdtv|dvdrip)\b`)
	reCodec            = regexp.MustCompile(`(?i)\b(hevc|h\.?265|x265|h\.?264|avc|x264|av1)\b`)
	reCleanSuffix      = regexp.MustCompile(`(?i)(?:\bS\d{1,2}E\d{1,4}\b|\bEP?\d{1,3}\b|\b(?:2160p|4k|uhd|1080p|720p|remux|blu-?ray|web-?dl|webrip|hevc|x265|h\.?265|x264|h\.?264|avc|hdr\d*|dv|ddp[\d.]*|aac|dts|atmos)\b).*$`)
	titleTokenReplacer = strings.NewReplacer(".", " ", "_", " ", "[", " ", "]", " ", "(", " ", ")", " ")
)

func normalizeDirPath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return ""
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	s = path.Clean(s)
	return s
}

func isShareableVideoFile(name string) bool {
	ext := strings.ToLower(strings.TrimSpace(filepath.Ext(name)))
	_, ok := videoExtensions[ext]
	return ok
}

type inferredVideoMeta struct {
	MediaType  string
	Title      string
	Year       int
	Season     int
	Episode    int
	Quality    string
	Source     string
	VideoCodec string
}

func inferVideoMetaFromPath(filePath, fileName string) inferredVideoMeta {
	base := strings.TrimSuffix(strings.TrimSpace(fileName), filepath.Ext(fileName))
	meta := inferredVideoMeta{
		MediaType: "movie",
	}

	episodeOnly := false
	if m := reSeasonEpisode.FindStringSubmatch(base); len(m) == 3 {
		meta.MediaType = "tv"
		meta.Season, _ = strconv.Atoi(m[1])
		meta.Episode, _ = strconv.Atoi(m[2])
	} else if m := reEpisodeOnly.FindStringSubmatch(base); len(m) == 3 {
		meta.MediaType = "tv"
		epStr := firstNonEmpty(m[1], m[2])
		meta.Episode, _ = strconv.Atoi(epStr)
		episodeOnly = true
	}

	// Infer season from parent folder before falling back to Season 1 for EPxx-only names.
	cleanDir := path.Dir(normalizeDirPath(filePath))
	parentName := path.Base(cleanDir)
	grandParentName := path.Base(path.Dir(cleanDir))
	if m := reSeasonDir.FindStringSubmatch(parentName); len(m) == 4 {
		meta.MediaType = "tv"
		if meta.Season == 0 {
			sStr := firstNonEmpty(m[1], m[2], m[3])
			meta.Season, _ = strconv.Atoi(sStr)
		}
	}
	if episodeOnly && meta.Season == 0 {
		meta.Season = 1
	}

	if m := reQuality.FindStringSubmatch(base); len(m) == 2 {
		q := strings.ToUpper(m[1])
		if q == "UHD" {
			q = "4K"
		}
		meta.Quality = q
	}
	if m := reSource.FindStringSubmatch(base); len(m) == 2 {
		meta.Source = strings.ToUpper(m[1])
	}
	if m := reCodec.FindStringSubmatch(base); len(m) == 2 {
		c := strings.ToUpper(strings.ReplaceAll(m[1], ".", ""))
		switch c {
		case "H265", "X265":
			c = "HEVC"
		case "H264", "X264", "AVC":
			c = "H264"
		}
		meta.VideoCodec = c
	}

	// Pick year from filename, fallback to parent/grandparent directory
	for _, cand := range []string{base, parentName, grandParentName} {
		if m := reYear.FindStringSubmatch(cand); len(m) == 2 {
			y, _ := strconv.Atoi(m[1])
			if y >= 1900 && y <= 2099 {
				meta.Year = y
				break
			}
		}
	}

	// Clean title from filename; fallback to parent/grandparent dir when filename is e.g. "S01E01"
	titleCand := cleanTitleToken(base)
	if len([]rune(titleCand)) < 2 {
		if reSeasonDir.MatchString(parentName) && grandParentName != "" && grandParentName != "." && grandParentName != "/" {
			titleCand = cleanTitleToken(grandParentName)
		} else if parentName != "" && parentName != "." && parentName != "/" {
			titleCand = cleanTitleToken(parentName)
		}
	}
	if titleCand == "" {
		titleCand = base
	}
	meta.Title = titleCand
	return meta
}

func cleanTitleToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reCleanSuffix.ReplaceAllString(s, "")
	if idx := reYear.FindStringIndex(s); idx != nil && idx[0] > 0 {
		s = s[:idx[0]]
	}
	s = titleTokenReplacer.Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, "- ")
}

// FlatDirScanner is an optional low-request capability implemented by 115 drivers
// (show_dir=0 flat listing + downfolders path reconstruction).
type FlatDirScanner interface {
	ListFlatFilesWithPaths(ctx context.Context, dirID, rootPath string, maxFiles int, extensions []string) ([]vfs.File, bool, error)
}

// FlatDirTypedScanner extends FlatDirScanner with 115 server-side file type filtering (e.g., 4 = video)
// to skip NFO/poster/subtitle files before pagination.
type FlatDirTypedScanner interface {
	ListFlatFilesWithPathsWithType(ctx context.Context, dirID, rootPath string, maxFiles int, fileType int, extensions []string) ([]vfs.File, bool, error)
}

const fileType115Video = 4

type scanQueueItem struct {
	cid   string
	path  string
	depth int
}

// scan115PathRecursive scans a single 115 file or directory (recursively up to maxScanDepth)
// using BackgroundPriority and upserts discovered video files into local HexPoolPublishedFile allowlist.
// It passes maxFiles=0 (no artificial cap) to flat scanners and propagates driver-reported truncation if any.
func (m *Manager) scan115PathRecursive(
	ctx context.Context,
	drv RapidDriver,
	resolvedDriverName string,
	targetPath string,
	publishOrigin string,
	now time.Time,
	filter *PublishFilter,
	summary *PublishSyncSummary,
	seenSHA1s map[string]struct{},
	knownDirs map[string]string,
	collectedItems ...*[]database.HexPoolPublishedFile,
) (bool, error) {
	cleanPath := normalizeDirPath(targetPath)
	if cleanPath == "" {
		return false, fmt.Errorf("共享路径不能为空")
	}
	if filter != nil && filter.ShouldExcludeDir(cleanPath) {
		return false, nil
	}
	bgCtx := vfs.WithBackgroundPriority(ctx)

	var entry *vfs.File
	var err error
	if dirResolver, ok := drv.(dirOnlyResolver); ok {
		entry, err = dirResolver.GetDirByPath(bgCtx, cleanPath)
	}
	if entry == nil {
		entry, err = drv.GetFileByPathFresh(bgCtx, cleanPath)
		if err != nil {
			// Retry without leading slash in case driver expects relative path
			trimmed := strings.TrimPrefix(cleanPath, "/")
			if trimmed != "" && trimmed != cleanPath {
				if e2, err2 := drv.GetFileByPathFresh(bgCtx, trimmed); err2 == nil {
					entry = e2
					err = nil
				}
			}
		}
	}
	if err != nil {
		return false, fmt.Errorf("定位 115 路径 %s 失败: %w", cleanPath, err)
	}
	if entry == nil {
		return false, fmt.Errorf("115 路径 %s 不存在", cleanPath)
	}

	var collectedOut *[]database.HexPoolPublishedFile
	if len(collectedItems) > 0 {
		collectedOut = collectedItems[0]
	}

	flushBatch := func(batch []database.HexPoolPublishedFile) error {
		if len(batch) == 0 {
			return nil
		}
		persisted, uerr := m.store.HexPool.UpsertPublishedBatch(m.store.DB, batch)
		if uerr != nil {
			return uerr
		}
		for _, item := range persisted {
			if !item.Enabled {
				summary.Skipped++
				continue
			}
			summary.Scanned++
			isNewSeen := true
			if seenSHA1s != nil {
				if _, dup := seenSHA1s[item.SHA1]; dup {
					isNewSeen = false
				} else {
					seenSHA1s[item.SHA1] = struct{}{}
				}
			}
			if collectedOut != nil && isNewSeen {
				*collectedOut = append(*collectedOut, item)
			}
		}
		return nil
	}

	prepareScanFile := func(f vfs.File, fullPath string) (database.HexPoolPublishedFile, bool) {
		if f.IsDir() {
			summary.Skipped++
			return database.HexPoolPublishedFile{}, false
		}
		return prepareObservedVideo(resolvedDriverName, fullPath, f.Name, f.Size, f.PickCode, f.Sha1, publishOrigin, now, filter, summary)
	}

	if !entry.IsDir() {
		if item, ok := prepareScanFile(*entry, cleanPath); ok {
			if ferr := flushBatch([]database.HexPoolPublishedFile{item}); ferr != nil {
				summary.Skipped++
			}
		}
		return false, nil
	}

	rootCID := strings.TrimSpace(entry.ID)
	if rootCID == "" {
		rootCID = strings.TrimSpace(entry.CID)
	}
	if rootCID == "" {
		return false, fmt.Errorf("目录 %s 缺少有效目录 ID", cleanPath)
	}
	if knownDirs != nil {
		knownDirs[rootCID] = cleanPath
	}

	recordChildDir := func(child vfs.File, fullPath string) {
		if knownDirs == nil {
			return
		}
		if cid := strings.TrimSpace(child.CID); cid != "" {
			if parentDir := normalizeDirPath(path.Dir(fullPath)); parentDir != "" {
				knownDirs[cid] = parentDir
			}
		}
	}

	ingestFlatBatch := func(flatFiles []vfs.File) error {
		batchBuf := make([]database.HexPoolPublishedFile, 0, upsertTxBatchSize)
		for start := 0; start < len(flatFiles); start += upsertTxBatchSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := start + upsertTxBatchSize
			if end > len(flatFiles) {
				end = len(flatFiles)
			}
			batchBuf = batchBuf[:0]
			for _, child := range flatFiles[start:end] {
				fullPath := normalizeDirPath(child.Path)
				if fullPath == "" || fullPath == "/" {
					fullPath = path.Join(cleanPath, child.Name)
				}
				recordChildDir(child, fullPath)
				if item, ok := prepareScanFile(child, fullPath); ok {
					batchBuf = append(batchBuf, item)
				}
			}
			if err := flushBatch(batchBuf); err != nil {
				return err
			}
		}
		return nil
	}

	// Prefer low-request flat scanning (115 show_dir=0 + downfolders path map).
	// When supported, pass type=4 (video) so 115 skips NFO/posters/subtitles server-side.
	// Pass maxFiles=0 so large libraries are scanned completely without an artificial cap.
	// Do not fall back to per-directory BFS when flat scanning fails, as that amplifies API/rate-limit pressure.
	if typedScanner, ok := drv.(FlatDirTypedScanner); ok {
		flatFiles, flatTruncated, flatErr := typedScanner.ListFlatFilesWithPathsWithType(
			bgCtx,
			rootCID,
			cleanPath,
			0,
			fileType115Video,
			shareableVideoExtensions,
		)
		if flatErr != nil {
			return false, fmt.Errorf("扁平扫描目录 %s 失败: %w", cleanPath, flatErr)
		}
		if err := ingestFlatBatch(flatFiles); err != nil {
			return false, err
		}
		return flatTruncated, nil
	}
	if flatScanner, ok := drv.(FlatDirScanner); ok {
		flatFiles, flatTruncated, flatErr := flatScanner.ListFlatFilesWithPaths(
			bgCtx,
			rootCID,
			cleanPath,
			0,
			shareableVideoExtensions,
		)
		if flatErr != nil {
			return false, fmt.Errorf("扁平扫描目录 %s 失败: %w", cleanPath, flatErr)
		}
		if err := ingestFlatBatch(flatFiles); err != nil {
			return false, err
		}
		return flatTruncated, nil
	}

	visited := map[string]struct{}{rootCID: {}}
	queue := []scanQueueItem{{cid: rootCID, path: cleanPath, depth: 0}}
	bfsBatch := make([]database.HexPoolPublishedFile, 0, upsertTxBatchSize)

	for len(queue) > 0 {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		default:
		}
		cur := queue[0]
		queue = queue[1:]

		list, lerr := drv.ListFiles(bgCtx, cur.cid)
		if lerr != nil {
			return false, fmt.Errorf("列举 115 目录 %s 失败: %w", cur.path, lerr)
		}
		for _, child := range list {
			childPath := path.Join(cur.path, child.Name)
			if child.IsDir() {
				if filter != nil && filter.ShouldExcludeDir(childPath) {
					continue
				}
				if cur.depth < maxScanDepth {
					childCID := strings.TrimSpace(child.ID)
					if childCID != "" {
						if knownDirs != nil {
							knownDirs[childCID] = normalizeDirPath(childPath)
						}
						if _, seen := visited[childCID]; !seen {
							visited[childCID] = struct{}{}
							queue = append(queue, scanQueueItem{
								cid:   childCID,
								path:  childPath,
								depth: cur.depth + 1,
							})
						}
					}
				}
				continue
			}
			if item, ok := prepareScanFile(child, childPath); ok {
				bfsBatch = append(bfsBatch, item)
				if len(bfsBatch) >= upsertTxBatchSize {
					if err := flushBatch(bfsBatch); err != nil {
						return false, err
					}
					bfsBatch = bfsBatch[:0]
				}
			}
		}
	}
	if err := flushBatch(bfsBatch); err != nil {
		return false, err
	}
	return false, nil
}
