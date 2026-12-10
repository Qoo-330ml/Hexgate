package organizer

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

func renamedFileRef(oldID, newName string) string {
	if isPathBasedFileID(oldID) {
		return vfs.JoinPath(vfs.ParentPath(oldID), newName)
	}
	return oldID
}

func (s *Service) processMovieFile(ctx context.Context, drv *dualdriver.DualDriver, tmdb *TMDBClient, task gcfg.OrganizerTask, file vfs.File, destID string) error {
	parsed := ParseMediaName(file.Name)
	match, err := tmdb.SearchParsedMovie(ctx, parsed)
	if err != nil {
		return err
	}
	newName := FormatMovieFileNameWithFields(match, parsed, filepath.Ext(file.Name), task.MovieNamingFields)
	if task.DryRun {
		s.log("info", "[演练] 计划整理电影文件 | 来源=%s | 新名称=%s", file.Name, newName)
		return nil
	}
	moveRef := file.ID
	if file.Name != newName {
		if err := drv.Rename(ctx, file.ID, newName); err != nil {
			return fmt.Errorf("重命名失败: %w", err)
		}
		moveRef = renamedFileRef(file.ID, newName)
	}
	return drv.Move(ctx, destID, moveRef)
}

func seasonDirName(season int) string {
	// 季 0 是特典季（S00），必须保留 0，折叠成 Season 1 会把特典混进正片。
	if season < 0 {
		season = 1
	}
	return fmt.Sprintf("Season %d", season)
}

func isEpisodeFile(name string) bool {
	return isEpisodeName(name)
}

func collectVideoNodes(node *treeNode, mediaExts map[string]bool) []*treeNode {
	if node == nil {
		return nil
	}
	if !node.IsDir {
		if isVideoFile(node.Name, mediaExts) {
			return []*treeNode{node}
		}
		return nil
	}
	var videos []*treeNode
	for _, child := range node.Children {
		videos = append(videos, collectVideoNodes(child, mediaExts)...)
	}
	return videos
}

func directVideoNodes(node *treeNode, mediaExts map[string]bool) []*treeNode {
	if node == nil || !node.IsDir {
		return nil
	}
	var videos []*treeNode
	for _, child := range node.Children {
		if child != nil && !child.IsDir && isVideoFile(child.Name, mediaExts) {
			videos = append(videos, child)
		}
	}
	return videos
}

func allEpisodeNodes(nodes []*treeNode) bool {
	if len(nodes) == 0 {
		return false
	}
	for _, node := range nodes {
		if node == nil || !isEpisodeFile(node.Name) {
			return false
		}
	}
	return true
}

func shouldPlanTVDirectoryResource(dir *treeNode, videos []*treeNode, mediaExts map[string]bool) bool {
	if !allEpisodeNodes(videos) {
		return false
	}
	if len(directVideoNodes(dir, mediaExts)) > 0 {
		return true
	}
	return hasSeasonDirectoryChildren(dir, mediaExts) || hasOpaqueEpisodeDirectoryChild(dir, videos, mediaExts)
}

// hasOpaqueEpisodeDirectoryChild accepts a show directory with one arbitrary
// child directory containing its episode files. Some transfer sources insert
// a non-semantic directory between the show and episodes; that directory must
// not become the inferred show title when the walker recurses into it.
func hasOpaqueEpisodeDirectoryChild(dir *treeNode, videos []*treeNode, mediaExts map[string]bool) bool {
	if dir == nil || len(videos) == 0 || len(directVideoNodes(dir, mediaExts)) > 0 {
		return false
	}
	show := ParseMediaName(dir.Name)
	if show.Title == "" || show.Year <= 0 {
		return false
	}

	var nested *treeNode
	for _, child := range dir.Children {
		if child == nil || !child.IsDir || len(collectVideoNodes(child, mediaExts)) == 0 {
			continue
		}
		if nested != nil {
			return false
		}
		nested = child
	}
	if nested == nil {
		return false
	}
	nestedVideos := collectVideoNodes(nested, mediaExts)
	if len(nestedVideos) != len(videos) {
		return false
	}

	episode := ParseMediaName(nestedVideos[0].Name)
	return episode.Title != "" && normalizeForMatch(show.Title) == normalizeForMatch(episode.Title)
}

func hasSeasonDirectoryChildren(dir *treeNode, mediaExts map[string]bool) bool {
	if dir == nil {
		return false
	}
	found := false
	for _, child := range dir.Children {
		if child == nil || !child.IsDir {
			continue
		}
		if len(collectVideoNodes(child, mediaExts)) == 0 {
			continue
		}
		if !looksLikeSeasonDir(child.Name) {
			return false
		}
		found = true
	}
	return found
}

func looksLikeSeasonDir(name string) bool {
	return isSeasonDirectoryName(name)
}

func (s *Service) processFolder(ctx context.Context, drv *dualdriver.DualDriver, tmdb *TMDBClient, task gcfg.OrganizerTask, mediaExts map[string]bool, rootPath string, folder vfs.File, movieDestID, tvDestID string) error {
	items, err := drv.ListFiles(ctx, folder.ID)
	if err != nil {
		return fmt.Errorf("列出目录失败 [%s]: %w", folder.Name, err)
	}
	if isSeriesFolder(items) {
		return s.processTVFolder(ctx, drv, tmdb, task, mediaExts, folder, items, tvDestID)
	}
	var videos []vfs.File
	for _, item := range items {
		if item.IsDir() || !isVideoFile(item.Name, mediaExts) || tooSmall(item.Size, task.MinVideoSizeMB) {
			continue
		}
		videos = append(videos, item)
	}
	if len(videos) == 0 {
		s.log("info", "跳过无视频目录 | 目录=%s", folder.Name)
		return nil
	}
	return s.processMovieFolder(ctx, drv, tmdb, task, folder, videos, movieDestID)
}

func (s *Service) processMovieFolder(ctx context.Context, drv *dualdriver.DualDriver, tmdb *TMDBClient, task gcfg.OrganizerTask, folder vfs.File, videos []vfs.File, destID string) error {
	parsed := ParseMediaName(folder.Name)
	match, err := tmdb.SearchParsedMovie(ctx, parsed)
	if err != nil {
		return err
	}
	baseName := movieBaseName(match)
	sort.Slice(videos, func(i, j int) bool { return videos[i].Size > videos[j].Size })
	mainVideo := videos[0]
	mainParsed := ParseMediaName(mainVideo.Name)
	videoName := FormatMovieFileNameWithFields(match, mainParsed, filepath.Ext(mainVideo.Name), task.MovieNamingFields)
	if task.DryRun {
		s.log("info", "[演练] 计划整理电影目录 | 来源=%s | 新目录=%s | 主视频=%s", folder.Name, baseName, videoName)
		return nil
	}
	if mainVideo.Name != videoName {
		if err := drv.Rename(ctx, mainVideo.ID, videoName); err != nil {
			return fmt.Errorf("重命名主视频失败: %w", err)
		}
	}
	folderRef := folder.ID
	if folder.Name != baseName {
		if err := drv.Rename(ctx, folder.ID, baseName); err != nil {
			return fmt.Errorf("重命名目录失败: %w", err)
		}
		folderRef = renamedFileRef(folder.ID, baseName)
	}
	return drv.Move(ctx, destID, folderRef)
}

func (s *Service) processTVFolder(ctx context.Context, drv *dualdriver.DualDriver, tmdb *TMDBClient, task gcfg.OrganizerTask, mediaExts map[string]bool, folder vfs.File, items []vfs.File, destID string) error {
	parsed := ParseMediaName(folder.Name)
	match, err := tmdb.SearchTV(ctx, parsed.Title, 0)
	if err != nil {
		return err
	}
	baseName := movieBaseName(match)
	if task.DryRun {
		s.log("info", "[演练] 计划整理剧集目录 | 来源=%s | 新目录=%s", folder.Name, baseName)
		return nil
	}
	videoItems := make([]vfs.File, 0, len(items))
	for _, item := range items {
		if item.IsDir() {
			if err := s.processSeasonDir(ctx, drv, tmdb, task, mediaExts, match, item); err != nil {
				s.log("error", "处理季目录失败 | 目录=%s/%s | 错误=%v", folder.Name, item.Name, err)
			}
			continue
		}
		if !isVideoFile(item.Name, mediaExts) || tooSmall(item.Size, task.MinVideoSizeMB) {
			continue
		}
		videoItems = append(videoItems, item)
	}
	episodes := make([]ParsedName, 0, len(videoItems))
	for _, item := range videoItems {
		episodes = append(episodes, ParseMediaName(item.Name))
	}
	episodes = NormalizeEpisodeSequenceForMatch(episodes, match)
	for i, item := range videoItems {
		ep := episodes[i]
		if ShouldSkipEpisode(ep) {
			s.log("info", "跳过非正片附加内容 | 文件=%s", item.Name)
			continue
		}
		if !isParsedEpisode(ep, item.Name) {
			s.log("warn", "跳过无法识别集数的文件 | 文件=%s", item.Name)
			continue
		}
		newName := FormatEpisodeFileNameWithFields(match, ep, filepath.Ext(item.Name), task.TVNamingFields)
		if item.Name != newName {
			if err := drv.Rename(ctx, item.ID, newName); err != nil {
				s.log("error", "重命名剧集文件失败 | 文件=%s | 目标名=%s | 错误=%v", item.Name, newName, err)
			}
		}
	}
	folderRef := folder.ID
	if folder.Name != baseName {
		if err := drv.Rename(ctx, folder.ID, baseName); err != nil {
			return fmt.Errorf("重命名目录失败: %w", err)
		}
		folderRef = renamedFileRef(folder.ID, baseName)
	}
	return drv.Move(ctx, destID, folderRef)
}

func (s *Service) processSeasonDir(ctx context.Context, drv *dualdriver.DualDriver, tmdb *TMDBClient, task gcfg.OrganizerTask, mediaExts map[string]bool, match *TMDBMatch, seasonFolder vfs.File) error {
	season := extractSeasonNumber(seasonFolder.Name)
	offset := 0
	pageSize := 20
	videoFiles := make([]vfs.File, 0)
	for {
		files, err := drv.ListPage(ctx, seasonFolder.ID, offset, pageSize)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			break
		}
		for _, file := range files {
			if file.IsDir() || !isVideoFile(file.Name, mediaExts) || tooSmall(file.Size, task.MinVideoSizeMB) {
				continue
			}
			videoFiles = append(videoFiles, file)
		}
		offset += pageSize
	}
	episodes := make([]ParsedName, 0, len(videoFiles))
	for _, file := range videoFiles {
		parsed := ParseMediaName(file.Name)
		if season > 1 && parsed.Season == 1 && parsed.Episode > 0 && !hasExplicitSeasonMarker(file.Name) {
			parsed.Season = season
		}
		episodes = append(episodes, parsed)
	}
	episodes = NormalizeEpisodeSequenceForMatch(episodes, match)
	for i, file := range videoFiles {
		ep := episodes[i]
		if ShouldSkipEpisode(ep) {
			s.log("info", "跳过非正片附加内容 | 文件=%s", file.Name)
			continue
		}
		if !isParsedEpisode(ep, file.Name) {
			s.log("warn", "跳过无法识别集数的文件 | 文件=%s", file.Name)
			continue
		}
		newName := FormatEpisodeFileNameWithFields(match, ep, filepath.Ext(file.Name), task.TVNamingFields)
		if file.Name != newName {
			if err := drv.Rename(ctx, file.ID, newName); err != nil {
				s.log("error", "重命名剧集文件失败 | 文件=%s | 目标名=%s | 错误=%v", file.Name, newName, err)
			}
		}
	}
	return nil
}

func isSeriesFolder(items []vfs.File) bool {
	for _, item := range items {
		if item.IsDir() {
			if looksLikeSeasonDir(item.Name) {
				return true
			}
			continue
		}
		if isEpisodeName(item.Name) {
			return true
		}
	}
	seasonPrefixes := []string{"season", "saison", "staffel", "第"}
	for _, item := range items {
		if !item.IsDir() {
			continue
		}
		low := strings.ToLower(item.Name)
		for _, p := range seasonPrefixes {
			if strings.Contains(low, p) {
				return true
			}
		}
	}
	return false
}
