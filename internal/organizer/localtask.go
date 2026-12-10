package organizer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type localFileEntry struct {
	Name  string
	Path  string
	IsDir bool
	Size  int64
}

type localOpFunc func(src, dst string) error

func localOpMove(src, dst string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建目标目录失败: %w", err)
	}
	return os.Rename(src, dst)
}

func localOpHardlink(src, dst string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建目标目录失败: %w", err)
	}
	if err := os.Link(src, dst); err == nil {
		return nil
	} else if !os.IsExist(err) {
		return err
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("读取源文件失败: %w", err)
	}
	dstInfo, err := os.Stat(dst)
	if err != nil {
		return fmt.Errorf("读取目标文件失败: %w", err)
	}
	if os.SameFile(srcInfo, dstInfo) {
		return nil
	}
	if dstInfo.IsDir() {
		return fmt.Errorf("目标路径已存在且是目录: %s", dst)
	}
	if err := os.Remove(dst); err != nil {
		return fmt.Errorf("删除已有目标文件失败: %w", err)
	}
	return os.Link(src, dst)
}

func localOpCopy(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("读取源文件信息失败: %w", err)
	}
	if dstInfo, statErr := os.Stat(dst); statErr == nil {
		if os.SameFile(srcInfo, dstInfo) {
			return nil
		}
		if dstInfo.IsDir() {
			return fmt.Errorf("目标路径已存在且是目录: %s", dst)
		}
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建目标目录失败: %w", err)
	}
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("打开源文件失败: %w", err)
	}
	defer srcFile.Close()
	tmpFile, err := os.CreateTemp(dir, ".hexgate-copy-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时目标文件失败: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := io.Copy(tmpFile, srcFile); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("复制文件失败: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return fmt.Errorf("关闭目标文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		cleanup()
		return fmt.Errorf("落盘目标文件失败: %w", err)
	}
	return nil
}

func localOpName(mode string) string {
	switch mode {
	case "move":
		return "移动"
	case "hardlink":
		return "硬链接"
	case "copy":
		return "复制"
	default:
		return mode
	}
}

func localOpForMode(mode string) (localOpFunc, error) {
	switch mode {
	case "move":
		return localOpMove, nil
	case "hardlink":
		return localOpHardlink, nil
	case "copy":
		return localOpCopy, nil
	default:
		return nil, fmt.Errorf("不支持的本地整理方式: %s（支持 move / hardlink / copy）", mode)
	}
}

func localRecordPath(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return cleanRemotePath(path)
}

type localRunStats struct {
	processed  int
	success    int
	skipped    int
	failed     int
	movieCount int
	tvCount    int
}

type localSkipIndex struct {
	records         map[string]string
	targetDirs      map[string]map[string]os.FileMode
	targetDirErrors map[string]error
}

func (s *Service) loadLocalSkipIndex(taskIndex int) (*localSkipIndex, error) {
	index := &localSkipIndex{
		records:         make(map[string]string),
		targetDirs:      make(map[string]map[string]os.FileMode),
		targetDirErrors: make(map[string]error),
	}
	if s.store == nil {
		return index, nil
	}
	records, err := s.store.ListSuccessfulOrganizerRecordsByTask(taskIndex)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		for _, path := range localRecordPathCandidates(record.OriginalPath) {
			if _, exists := index.records[path]; !exists {
				index.records[path] = record.TargetPath
			}
		}
	}
	return index, nil
}

func localRecordPathCandidates(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	return []string{localRecordPath(path)}
}

func (i *localSkipIndex) targetPath(path string) string {
	if i == nil {
		return ""
	}
	for _, candidate := range localRecordPathCandidates(path) {
		if target := i.records[candidate]; target != "" {
			return target
		}
	}
	return ""
}

func (i *localSkipIndex) shouldSkip(entry localFileEntry) bool {
	targetPath := i.targetPath(entry.Path)
	if targetPath == "" {
		return false
	}
	for _, candidate := range localTargetPathCandidates(targetPath) {
		if i.pathExists(candidate) {
			return true
		}
	}
	return false
}

func (i *localSkipIndex) pathExists(path string) bool {
	if i.targetDirs == nil {
		i.targetDirs = make(map[string]map[string]os.FileMode)
	}
	if i.targetDirErrors == nil {
		i.targetDirErrors = make(map[string]error)
	}
	dir := filepath.Dir(path)
	entries, loaded := i.targetDirs[dir]
	if !loaded {
		entries = make(map[string]os.FileMode)
		dirEntries, err := os.ReadDir(dir)
		if err != nil {
			i.targetDirErrors[dir] = err
		} else {
			for _, entry := range dirEntries {
				entries[entry.Name()] = entry.Type()
			}
		}
		i.targetDirs[dir] = entries
	}
	if _, failed := i.targetDirErrors[dir]; failed {
		_, statErr := os.Stat(path)
		return statErr == nil
	}
	mode, ok := entries[filepath.Base(path)]
	if !ok {
		return false
	}
	if mode&os.ModeSymlink != 0 {
		_, err := os.Stat(path)
		return err == nil
	}
	return true
}

func (s *Service) RunLocalTask(ctx context.Context, index int) error {
	return s.RunLocalTaskAndHint(ctx, index, nil)
}

func (s *Service) RunLocalTaskAndHint(ctx context.Context, index int, hint *MediaHint) error {
	startTime := time.Now()
	cfg, err := gcfg.Load(s.configPath)
	if err != nil {
		return err
	}
	if index < 0 || index >= len(cfg.Organizer.Tasks) {
		return fmt.Errorf("无效的任务索引: %d", index)
	}
	task := cfg.Organizer.Tasks[index]
	if !task.Enabled {
		return fmt.Errorf("任务未启用: %s", task.Name)
	}
	if task.TaskType != "local" {
		return fmt.Errorf("任务类型不是本地整理: %s", task.Name)
	}
	if task.SourcePath == "" {
		return fmt.Errorf("任务 %s 缺少来源目录", task.Name)
	}
	if task.MovieDestPath == "" && task.TVDestPath == "" {
		return fmt.Errorf("任务 %s 至少需要配置一个目标目录", task.Name)
	}

	var fileOp localOpFunc
	switch task.LocalMode {
	case "move":
		fileOp = localOpMove
	case "hardlink":
		fileOp = localOpHardlink
	case "copy":
		fileOp = localOpCopy
	default:
		return fmt.Errorf("不支持的本地整理方式: %s（支持 move / hardlink / copy）", task.LocalMode)
	}

	srcInfo, err := os.Stat(task.SourcePath)
	if err != nil {
		return fmt.Errorf("访问来源目录失败: %w", err)
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("来源路径不是目录: %s", task.SourcePath)
	}

	tmdb := NewTMDBClient(cfg.Organizer.TMDBAPIKey, cfg.Organizer.Language, cfg.Organizer.Region)
	if err := tmdb.SetProxy(cfg.System.Proxy); err != nil {
		s.log("warn", "TMDB 代理配置无效，已忽略 | 代理=%s | 错误=%v", cfg.System.Proxy, err)
	}
	mediaExts := cfg.Strm.MediaExtMap()

	entries, err := readLocalDir(task.SourcePath)
	if err != nil {
		return fmt.Errorf("读取来源目录失败: %w", err)
	}

	var skipIndex *localSkipIndex
	if loaded, loadErr := s.loadLocalSkipIndex(index); loadErr != nil {
		s.log("warn", "加载本地整理记录缓存失败，将改为逐文件查询 | 错误=%v", loadErr)
	} else {
		skipIndex = loaded
	}

	s.log("info", "开始本地整理任务 | 任务=#%d (%s) | 来源=%s | 方式=%s", index, task.Name, task.SourcePath, localOpName(task.LocalMode))

	stats := &localRunStats{}

	for _, entry := range entries {
		select {
		case <-ctx.Done():
			s.log("info", "本地整理任务已取消 | 任务=#%d (%s)", index, task.Name)
			return ctx.Err()
		default:
		}

		if entry.IsDir {
			s.processLocalDir(ctx, tmdb, &task, mediaExts, fileOp, entry, index, stats, cfg.Movie, cfg.TV, skipIndex)
		} else if isVideoFile(entry.Name, mediaExts) {
			s.processLocalStandaloneVideo(ctx, tmdb, &task, fileOp, entry, index, stats, cfg.Movie, cfg.TV, skipIndex)
		}
	}

	elapsed := time.Since(startTime).Round(time.Millisecond)
	s.log("success", "本地整理任务 #%d (%s) 完成 | 来源=%s | 方式=%s | 电影=%d | 剧集=%d | 成功=%d | 跳过=%d | 失败=%d | 耗时=%s",
		index, task.Name, task.SourcePath, localOpName(task.LocalMode),
		stats.movieCount, stats.tvCount, stats.success, stats.skipped, stats.failed, elapsed)
	return nil
}

func (s *Service) runManualLocalTask(ctx context.Context, cfg *gcfg.Config, index int, task gcfg.OrganizerTask, files []ManualFile, startTime time.Time) (RunResult, error) {
	if task.TaskType != "local" {
		return RunResult{}, fmt.Errorf("任务类型不是本地整理: %s", task.Name)
	}
	var fileOp localOpFunc
	switch task.LocalMode {
	case "move":
		fileOp = localOpMove
	case "hardlink":
		fileOp = localOpHardlink
	case "copy":
		fileOp = localOpCopy
	default:
		return RunResult{}, fmt.Errorf("不支持的本地整理方式: %s（支持 move / hardlink / copy）", task.LocalMode)
	}

	tmdb := NewTMDBClient(cfg.Organizer.TMDBAPIKey, cfg.Organizer.Language, cfg.Organizer.Region)
	if err := tmdb.SetProxy(cfg.System.Proxy); err != nil {
		s.log("warn", "TMDB 代理配置无效，已忽略 | 代理=%s | 错误=%v", cfg.System.Proxy, err)
	}
	mediaExts := cfg.Strm.MediaExtMap()
	var skipIndex *localSkipIndex
	if loaded, loadErr := s.loadLocalSkipIndex(index); loadErr != nil {
		s.log("warn", "加载本地整理记录缓存失败，将改为逐文件查询 | 错误=%v", loadErr)
	} else {
		skipIndex = loaded
	}
	stats := &localRunStats{}

	s.log("info", "开始手动本地整理任务 | 任务=#%d (%s) | 选择项目=%d | 方式=%s", index, task.Name, len(files), localOpName(task.LocalMode))
	for _, item := range files {
		select {
		case <-ctx.Done():
			s.log("info", "手动本地整理任务已取消 | 任务=#%d (%s)", index, task.Name)
			return RunResult{}, ctx.Err()
		default:
		}
		entry, err := manualLocalEntry(item)
		if err != nil {
			stats.failed++
			s.log("error", "读取手动选择项失败 | 路径=%s | 错误=%v", item.Path, err)
			s.recordOrganizerFailure("failed", item.Name, item.Path, err.Error())
			continue
		}
		if entry.IsDir {
			s.processLocalDir(ctx, tmdb, &task, mediaExts, fileOp, entry, index, stats, cfg.Movie, cfg.TV, skipIndex)
			continue
		}
		if !isVideoFile(entry.Name, mediaExts) {
			stats.skipped++
			continue
		}
		s.processLocalStandaloneVideo(ctx, tmdb, &task, fileOp, entry, index, stats, cfg.Movie, cfg.TV, skipIndex)
	}

	elapsed := time.Since(startTime).Round(time.Millisecond)
	s.log("success", "手动本地整理任务 #%d (%s) 完成 | 方式=%s | 电影=%d | 剧集=%d | 成功=%d | 跳过=%d | 失败=%d | 耗时=%s",
		index, task.Name, localOpName(task.LocalMode), stats.movieCount, stats.tvCount, stats.success, stats.skipped, stats.failed, elapsed)
	return RunResult{}, nil
}

func manualLocalEntry(item ManualFile) (localFileEntry, error) {
	path := filepath.Clean(item.Path)
	info, err := os.Stat(path)
	if err != nil {
		return localFileEntry{}, err
	}
	name := item.Name
	if name == "" {
		name = info.Name()
	}
	return localFileEntry{
		Name:  name,
		Path:  path,
		IsDir: info.IsDir(),
		Size:  info.Size(),
	}, nil
}

func (s *Service) shouldSkipLocalEntry(taskIndex int, entry localFileEntry, skipIndexes ...*localSkipIndex) bool {
	if len(skipIndexes) > 0 && skipIndexes[0] != nil {
		return skipIndexes[0].shouldSkip(entry)
	}
	if s.store == nil {
		return false
	}
	paths := []string{localRecordPath(entry.Path)}
	record, err := s.store.LatestSuccessOrganizerRecordByOriginalPaths(taskIndex, paths)
	if err != nil || record == nil || record.TargetPath == "" {
		return false
	}
	if _, err := os.Stat(strings.TrimSpace(record.TargetPath)); err == nil {
		return true
	}
	return false
}

func localTargetPathCandidates(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	return []string{path}
}

func readLocalDir(path string) ([]localFileEntry, error) {
	dirEntries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	entries := make([]localFileEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		if shouldIgnoreLocalEntryName(de.Name()) {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		entries = append(entries, localFileEntry{
			Name:  de.Name(),
			Path:  filepath.Join(path, de.Name()),
			IsDir: de.IsDir(),
			Size:  info.Size(),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

func (s *Service) processLocalDir(ctx context.Context, tmdb *TMDBClient, task *gcfg.OrganizerTask, mediaExts map[string]bool, fileOp localOpFunc, dir localFileEntry, taskIndex int, stats *localRunStats, moviePolicy, tvPolicy gcfg.CategoryPolicy, skipIndexes ...*localSkipIndex) {
	var skipIndex *localSkipIndex
	if len(skipIndexes) > 0 {
		skipIndex = skipIndexes[0]
	}
	children, err := readLocalDir(dir.Path)
	if err != nil {
		stats.failed++
		s.log("error", "读取本地目录失败 | 目录=%s | 错误=%v", dir.Name, err)
		s.recordOrganizerFailure("failed", dir.Name, dir.Path, err.Error())
		return
	}

	var videos []localFileEntry
	var subDirs []localFileEntry
	for _, child := range children {
		if child.IsDir {
			subDirs = append(subDirs, child)
		} else if isVideoFile(child.Name, mediaExts) && !tooSmall(child.Size, task.MinVideoSizeMB) {
			videos = append(videos, child)
		}
	}

	if len(videos) == 0 && len(subDirs) == 0 {
		stats.skipped++
		s.log("info", "跳过无视频目录 | 目录=%s", dir.Name)
		return
	}

	if isGenericContainerDirName(dir.Name) {
		for _, subDir := range subDirs {
			s.processLocalDir(ctx, tmdb, task, mediaExts, fileOp, subDir, taskIndex, stats, moviePolicy, tvPolicy, skipIndex)
		}
		for _, video := range videos {
			s.processLocalStandaloneVideo(ctx, tmdb, task, fileOp, video, taskIndex, stats, moviePolicy, tvPolicy, skipIndex)
		}
		return
	}

	if isLocalSeriesDir(subDirs, videos) {
		if task.TVDestPath == "" {
			stats.skipped += len(videos)
			s.log("info", "跳过剧集目录 | 目录=%s | 原因=未配置剧集目标目录", dir.Name)
			return
		}
		s.processLocalTVDir(ctx, tmdb, task, mediaExts, fileOp, dir, subDirs, videos, taskIndex, stats, tvPolicy, skipIndex)
	} else if len(videos) == 0 {
		for _, subDir := range subDirs {
			s.processLocalDir(ctx, tmdb, task, mediaExts, fileOp, subDir, taskIndex, stats, moviePolicy, tvPolicy, skipIndex)
		}
	} else {
		if task.MovieDestPath == "" {
			stats.skipped += len(videos)
			s.log("info", "跳过电影目录 | 目录=%s | 原因=未配置电影目标目录", dir.Name)
			return
		}
		s.processLocalMovieDir(ctx, tmdb, task, fileOp, dir, videos, taskIndex, stats, moviePolicy, skipIndex)
	}
}

func isLocalSeriesDir(subDirs []localFileEntry, videos []localFileEntry) bool {
	for _, v := range videos {
		if isEpisodeName(v.Name) {
			return true
		}
	}
	for _, d := range subDirs {
		if isSeasonDirectoryName(d.Name) {
			return true
		}
	}
	return false
}

func (s *Service) processLocalStandaloneVideo(ctx context.Context, tmdb *TMDBClient, task *gcfg.OrganizerTask, fileOp localOpFunc, file localFileEntry, taskIndex int, stats *localRunStats, moviePolicy, tvPolicy gcfg.CategoryPolicy, skipIndexes ...*localSkipIndex) {
	if tooSmall(file.Size, task.MinVideoSizeMB) {
		stats.skipped++
		s.log("info", "跳过过小视频文件 | 文件=%s | 原因=体积 %dMB 小于阈值 %dMB", file.Name, file.Size/1024/1024, task.MinVideoSizeMB)
		return
	}
	if isEpisodeName(file.Name) {
		if strings.TrimSpace(task.TVDestPath) == "" {
			stats.skipped++
			s.log("info", "跳过散落剧集文件 | 文件=%s | 原因=未配置剧集目标目录", file.Name)
			return
		}
		s.processLocalTVFile(ctx, tmdb, task, fileOp, file, taskIndex, stats, tvPolicy, skipIndexes...)
		return
	}
	if strings.TrimSpace(task.MovieDestPath) == "" {
		stats.skipped++
		s.log("info", "跳过散落电影文件 | 文件=%s | 原因=未配置电影目标目录", file.Name)
		return
	}
	s.processLocalMovieFile(ctx, tmdb, task, fileOp, file, taskIndex, stats, moviePolicy, skipIndexes...)
}

func (s *Service) processLocalTVFile(ctx context.Context, tmdb *TMDBClient, task *gcfg.OrganizerTask, fileOp localOpFunc, file localFileEntry, taskIndex int, stats *localRunStats, tvPolicy gcfg.CategoryPolicy, skipIndexes ...*localSkipIndex) {
	if s.shouldSkipLocalEntry(taskIndex, file, skipIndexes...) {
		stats.skipped++
		return
	}
	parsed := ParseMediaName(file.Name)
	if ShouldSkipEpisode(parsed) {
		stats.skipped++
		s.log("info", "跳过非正片附加内容 | 文件=%s", file.Name)
		return
	}
	stats.processed++
	match, err := s.resolveMediaMatch(ctx, tmdb, "tv", parsed.Title, parsed.Year, file.Name, nil)
	if err != nil {
		stats.failed++
		s.log("error", "TMDB 搜索剧集失败 | 文件=%s | 错误=%v", file.Name, err)
		s.createOrganizerRecord(taskIndex, *task, "tv", file.Name, file.Path, parsed, nil, "", "", "failed", err.Error())
		return
	}
	season := parsed.Season
	if season <= 0 && !hasExplicitSeasonMarker(file.Name) {
		season = 1
	}
	showDir := filepath.Join(categoryDestPath(task.TVDestPath, match, tvPolicy), movieBaseName(match))
	s.processLocalSeasonVideos(ctx, tmdb, task, fileOp, match, showDir, season, []localFileEntry{file}, taskIndex, stats, "tv")
	stats.tvCount++
}

func (s *Service) processLocalMovieFile(ctx context.Context, tmdb *TMDBClient, task *gcfg.OrganizerTask, fileOp localOpFunc, file localFileEntry, taskIndex int, stats *localRunStats, moviePolicy gcfg.CategoryPolicy, skipIndexes ...*localSkipIndex) {
	if s.shouldSkipLocalEntry(taskIndex, file, skipIndexes...) {
		stats.skipped++
		return
	}
	stats.processed++
	parsed := ParseMediaName(file.Name)
	match, err := s.resolveMediaMatch(ctx, tmdb, "movie", parsed.Title, parsed.Year, file.Name, nil, parsed.AlternateTitle)
	if err != nil {
		stats.failed++
		s.log("error", "TMDB 搜索电影失败 | 文件=%s | 错误=%v", file.Name, err)
		s.createOrganizerRecord(taskIndex, *task, "movie", file.Name, file.Path, parsed, nil, "", "", "failed", err.Error())
		return
	}
	ext := filepath.Ext(file.Name)
	newName := FormatMovieFileNameWithFields(match, parsed, ext, task.MovieNamingFields)
	baseName := movieBaseName(match)
	catPath := categoryDestPath(task.MovieDestPath, match, moviePolicy)
	destDir := filepath.Join(catPath, baseName)
	destPath := filepath.Join(destDir, newName)

	if task.DryRun {
		stats.success++
		stats.movieCount++
		s.log("info", "[演练] 计划整理电影文件 | 来源=%s | 目标=%s", file.Path, destPath)
		s.createOrganizerRecord(taskIndex, *task, "movie", file.Name, file.Path, parsed, match, newName, destPath, "success", "dry-run")
		return
	}

	if err := fileOp(file.Path, destPath); err != nil {
		stats.failed++
		s.log("error", "本地%s电影文件失败 | 来源=%s | 目标=%s | 错误=%v", localOpName(task.LocalMode), file.Path, destPath, err)
		s.createOrganizerRecord(taskIndex, *task, "movie", file.Name, file.Path, parsed, match, newName, destPath, "failed", err.Error())
		return
	}

	stats.success++
	stats.movieCount++
	s.log("info", "已整理电影 | 方式=%s | 来源=%s | 目标=%s", localOpName(task.LocalMode), file.Path, destPath)
	s.createOrganizerRecord(taskIndex, *task, "movie", file.Name, file.Path, parsed, match, newName, destPath, "success", localOpName(task.LocalMode))
	s.scrapeLocalMetadata(ctx, tmdb, *task, match, destPath, parsed)
}

func (s *Service) processLocalMovieDir(ctx context.Context, tmdb *TMDBClient, task *gcfg.OrganizerTask, fileOp localOpFunc, dir localFileEntry, videos []localFileEntry, taskIndex int, stats *localRunStats, moviePolicy gcfg.CategoryPolicy, skipIndexes ...*localSkipIndex) {
	videos = s.filterPendingLocalEntries(taskIndex, videos, stats, skipIndexes...)
	if len(videos) == 0 {
		return
	}
	stats.processed++
	parsed := ParseMediaName(dir.Name)
	rawName := dir.Name
	if parsed.Title == "" && len(videos) > 0 {
		parsed = ParseMediaName(videos[0].Name)
		rawName = videos[0].Name
	}
	match, err := s.resolveMediaMatch(ctx, tmdb, "movie", parsed.Title, parsed.Year, rawName, nil, parsed.AlternateTitle)
	if err != nil {
		stats.failed++
		s.log("error", "TMDB 搜索电影失败 | 目录=%s | 错误=%v", dir.Name, err)
		for _, v := range videos {
			vParsed := ParseMediaName(v.Name)
			s.createOrganizerRecord(taskIndex, *task, "movie", v.Name, v.Path, vParsed, nil, "", "", "failed", err.Error())
		}
		return
	}
	baseName := movieBaseName(match)
	catPath := categoryDestPath(task.MovieDestPath, match, moviePolicy)
	destDir := filepath.Join(catPath, baseName)

	sort.Slice(videos, func(i, j int) bool { return videos[i].Size > videos[j].Size })

	for _, video := range videos {
		vParsed := ParseMediaName(video.Name)
		ext := filepath.Ext(video.Name)
		newName := FormatMovieFileNameWithFields(match, vParsed, ext, task.MovieNamingFields)
		destPath := filepath.Join(destDir, newName)

		if task.DryRun {
			s.log("info", "[演练] 计划整理电影文件 | 来源=%s | 目标=%s", video.Path, destPath)
			s.createOrganizerRecord(taskIndex, *task, "movie", video.Name, video.Path, vParsed, match, newName, destPath, "success", "dry-run")
			continue
		}

		if err := fileOp(video.Path, destPath); err != nil {
			stats.failed++
			s.log("error", "本地%s电影文件失败 | 来源=%s | 目标=%s | 错误=%v", localOpName(task.LocalMode), video.Path, destPath, err)
			s.createOrganizerRecord(taskIndex, *task, "movie", video.Name, video.Path, vParsed, match, newName, destPath, "failed", err.Error())
			continue
		}

		stats.success++
		s.log("info", "已整理电影 | 方式=%s | 来源=%s | 目标=%s", localOpName(task.LocalMode), video.Path, destPath)
		s.createOrganizerRecord(taskIndex, *task, "movie", video.Name, video.Path, vParsed, match, newName, destPath, "success", localOpName(task.LocalMode))
		s.scrapeLocalMetadata(ctx, tmdb, *task, match, destPath, vParsed)
	}
	stats.movieCount++
}

func (s *Service) processLocalTVDir(ctx context.Context, tmdb *TMDBClient, task *gcfg.OrganizerTask, mediaExts map[string]bool, fileOp localOpFunc, dir localFileEntry, subDirs []localFileEntry, videos []localFileEntry, taskIndex int, stats *localRunStats, tvPolicy gcfg.CategoryPolicy, skipIndexes ...*localSkipIndex) {
	var skipIndex *localSkipIndex
	if len(skipIndexes) > 0 {
		skipIndex = skipIndexes[0]
	}
	videos = s.filterPendingLocalEntries(taskIndex, videos, stats, skipIndex)
	stats.processed++
	parsed := ParseMediaName(dir.Name)
	rawName := dir.Name
	if (parsed.Title == "" || looksLikeSeasonDir(dir.Name)) && len(videos) > 0 {
		parsed = ParseMediaName(videos[0].Name)
		rawName = videos[0].Name
	}
	match, err := s.resolveMediaMatch(ctx, tmdb, "tv", parsed.Title, parsed.Year, rawName, nil)
	if err != nil {
		stats.failed++
		s.log("error", "TMDB 搜索剧集失败 | 目录=%s | 错误=%v", dir.Name, err)
		for _, v := range videos {
			vParsed := ParseMediaName(v.Name)
			s.createOrganizerRecord(taskIndex, *task, "tv", v.Name, v.Path, vParsed, nil, "", "", "failed", err.Error())
		}
		return
	}
	baseName := movieBaseName(match)
	catPath := categoryDestPath(task.TVDestPath, match, tvPolicy)
	showDir := filepath.Join(catPath, baseName)

	seasonVideoMap := make(map[int][]localFileEntry)
	for _, v := range videos {
		vParsed := ParseMediaName(v.Name)
		season := vParsed.Season
		// 只有完全没有季标记时才回退到第 1 季；显式 S00 属于特典季，要保留 0。
		if season <= 0 && !hasExplicitSeasonMarker(v.Name) {
			season = 1
		}
		seasonVideoMap[season] = append(seasonVideoMap[season], v)
	}

	processedSeasons := make(map[int]bool)

	for _, sd := range subDirs {
		if !looksLikeSeasonDir(sd.Name) {
			continue
		}
		season := extractSeasonNumber(sd.Name)
		children, err := readLocalDir(sd.Path)
		if err != nil {
			stats.failed++
			s.log("error", "读取季目录失败 | 目录=%s | 错误=%v", sd.Name, err)
			s.recordOrganizerFailure("failed", sd.Name, sd.Path, err.Error())
			continue
		}
		var seasonVideos []localFileEntry
		for _, child := range children {
			if !child.IsDir && isVideoFile(child.Name, mediaExts) && !tooSmall(child.Size, task.MinVideoSizeMB) {
				seasonVideos = append(seasonVideos, child)
			}
		}
		seasonVideos = s.filterPendingLocalEntries(taskIndex, seasonVideos, stats, skipIndex)
		if len(seasonVideos) == 0 {
			continue
		}
		s.processLocalSeasonVideos(ctx, tmdb, task, fileOp, match, showDir, season, seasonVideos, taskIndex, stats, "tv")
		processedSeasons[season] = true
	}

	for season, sv := range seasonVideoMap {
		if processedSeasons[season] {
			continue
		}
		s.processLocalSeasonVideos(ctx, tmdb, task, fileOp, match, showDir, season, sv, taskIndex, stats, "tv")
	}

	stats.tvCount++
}

func (s *Service) filterPendingLocalEntries(taskIndex int, videos []localFileEntry, stats *localRunStats, skipIndexes ...*localSkipIndex) []localFileEntry {
	pending := videos[:0]
	for _, video := range videos {
		if s.shouldSkipLocalEntry(taskIndex, video, skipIndexes...) {
			stats.skipped++
			continue
		}
		pending = append(pending, video)
	}
	return pending
}

func (s *Service) processLocalSeasonVideos(ctx context.Context, tmdb *TMDBClient, task *gcfg.OrganizerTask, fileOp localOpFunc, match *TMDBMatch, showDir string, season int, videos []localFileEntry, taskIndex int, stats *localRunStats, mediaType string) {
	episodes := make([]ParsedName, 0, len(videos))
	sort.Slice(videos, func(i, j int) bool { return videos[i].Name < videos[j].Name })
	for _, v := range videos {
		parsed := ParseMediaName(v.Name)
		if season > 1 && parsed.Season == 1 && parsed.Episode > 0 && !hasExplicitSeasonMarker(v.Name) {
			parsed.Season = season
		}
		episodes = append(episodes, parsed)
	}
	sourceEpisodes := append([]ParsedName(nil), episodes...)
	episodes = NormalizeEpisodeSequenceForMatch(episodes, match)

	destinationSeason := season
	for i, episode := range episodes {
		if episode.Season > 0 && episode.Season != sourceEpisodes[i].Season {
			destinationSeason = episode.Season
			break
		}
	}
	destDir := filepath.Join(showDir, seasonDirName(destinationSeason))

	for i, video := range videos {
		ep := episodes[i]
		if ShouldSkipEpisode(ep) {
			stats.skipped++
			s.log("info", "跳过非正片附加内容 | 文件=%s", video.Name)
			continue
		}
		if ep.Season <= 0 && !hasExplicitSeasonMarker(video.Name) {
			ep.Season = season
		}
		if !isParsedEpisode(ep, video.Name) {
			stats.skipped++
			s.log("warn", "跳过无法识别集数的文件 | 文件=%s", video.Name)
			continue
		}

		ext := filepath.Ext(video.Name)
		newName := FormatEpisodeFileNameWithFields(match, ep, ext, task.TVNamingFields)
		destPath := filepath.Join(destDir, newName)

		if task.DryRun {
			stats.success++
			s.log("info", "[演练] 计划整理剧集文件 | 来源=%s | 目标=%s", video.Path, destPath)
			s.createOrganizerRecord(taskIndex, *task, mediaType, video.Name, video.Path, ep, match, newName, destPath, "success", "dry-run")
			continue
		}

		if err := fileOp(video.Path, destPath); err != nil {
			stats.failed++
			s.log("error", "本地%s剧集文件失败 | 来源=%s | 目标=%s | 错误=%v", localOpName(task.LocalMode), video.Path, destPath, err)
			s.createOrganizerRecord(taskIndex, *task, mediaType, video.Name, video.Path, ep, match, newName, destPath, "failed", err.Error())
			continue
		}

		stats.success++
		s.log("info", "已整理剧集 | 方式=%s | 来源=%s | 目标=%s", localOpName(task.LocalMode), video.Path, destPath)
		s.createOrganizerRecord(taskIndex, *task, mediaType, video.Name, video.Path, ep, match, newName, destPath, "success", localOpName(task.LocalMode))
		s.scrapeLocalMetadata(ctx, tmdb, *task, match, destPath, ep)
	}
}

func extractSeasonNumber(name string) int {
	name = strings.TrimSpace(name)
	if n, ok := seasonDirectoryNumber(name); ok {
		return n
	}
	if parsed := ParseMediaName(name); parsed.Season > 0 {
		return parsed.Season
	}
	return 1
}
