package organizer

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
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
		s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.dryrun_plan").
			Narrative("【演练】计划将电影「%s」重命名为「%s」", file.Name, newName).
			FlowLabeled("演练命名", file.Name, newName))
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

var genericContainerDirNames = map[string]bool{
	// 英文常见媒体分类 / 下载容器 / 画质目录
	"movie":         true,
	"movies":        true,
	"film":          true,
	"films":         true,
	"cinema":        true,
	"tv":            true,
	"tvs":           true,
	"tvshow":        true,
	"tvshows":       true,
	"series":        true,
	"show":          true,
	"shows":         true,
	"drama":         true,
	"dramas":        true,
	"anime":         true,
	"animes":        true,
	"animation":     true,
	"cartoon":       true,
	"cartoons":      true,
	"donghua":       true,
	"variety":       true,
	"documentary":   true,
	"documentaries": true,
	"doc":           true,
	"docs":          true,
	"short":         true,
	"shorts":        true,
	"kids":          true,
	"children":      true,
	"video":         true,
	"videos":        true,
	"media":         true,
	"download":      true,
	"downloads":     true,
	"complete":      true,
	"completed":     true,
	"incoming":      true,
	"inbox":         true,
	"unsorted":      true,
	"temp":          true,
	"tmp":           true,
	"staging":       true,
	"transfer":      true,
	"share":         true,
	"public":        true,
	"all":           true,
	"other":         true,
	"others":        true,
	"misc":          true,
	"4k":            true,
	"uhd":           true,
	"hd":            true,
	"1080p":         true,
	"2160p":         true,
	"remux":         true,
	"bluray":        true,
	"webdl":         true,
	"hdr":           true,
	"dv":            true,
	// 中文常见媒体分类 / 下载容器目录
	"电影":   true,
	"影片":   true,
	"外语电影": true,
	"华语电影": true,
	"国产电影": true,
	"欧美电影": true,
	"日韩电影": true,
	"动画电影": true,
	"纪录电影": true,
	"院线电影": true,
	"剧集":   true,
	"电视剧":  true,
	"连续剧":  true,
	"国产剧":  true,
	"大陆剧":  true,
	"内地剧":  true,
	"港剧":   true,
	"台剧":   true,
	"港台剧":  true,
	"韩剧":   true,
	"日剧":   true,
	"日韩剧":  true,
	"美剧":   true,
	"英剧":   true,
	"欧美剧":  true,
	"泰剧":   true,
	"海外剧":  true,
	"外语剧":  true,
	"短剧":   true,
	"网剧":   true,
	"动画":   true,
	"动漫":   true,
	"番剧":   true,
	"日番":   true,
	"国番":   true,
	"国漫":   true,
	"日漫":   true,
	"新番":   true,
	"儿童":   true,
	"少儿":   true,
	"亲子":   true,
	"综艺":   true,
	"纪录片":  true,
	"记录片":  true,
	"纪实":   true,
	"体育":   true,
	"演唱会":  true,
	"音乐":   true,
	"其他":   true,
	"其它":   true,
	"未分类":  true,
	"待整理":  true,
	"网盘转存": true,
	"转存":   true,
	"下载":   true,
	"已完成":  true,
	"视频":   true,
	"影视":   true,
	"影音":   true,
	"资源":   true,
	"每日更新": true,
	"最新":   true,
	"高清":   true,
	"合集":   true,
}

// isGenericContainerDirName reports whether name is a generic category/bucket
// folder (such as "movie", "tv", "downloads", "国产剧") rather than a specific
// movie or TV show title. Such directories must be descended into instead of
// being queried against TMDB as a media title.
func isGenericContainerDirName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if genericContainerDirNames[lower] {
		return true
	}
	compact := strings.NewReplacer(" ", "", "_", "", "-", "", ".", "").Replace(lower)
	return genericContainerDirNames[compact]
}

// shouldIgnoreLocalEntryName skips hidden files/directories (e.g. .hexgate-staging,
// .DS_Store, qBittorrent .parts) and common NAS metadata directories during local scans.
func shouldIgnoreLocalEntryName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, ".") {
		return true
	}
	switch strings.ToLower(trimmed) {
	case "@eadir", "#recycle", "@recycle", "$recycle.bin", "system volume information", "thumbs.db":
		return true
	}
	return false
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
		s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.skip_empty_dir").
			Narrative("已跳过不含可整理视频的云端目录「%s」", folder.Name).
			Group("路径", hexlog.Mono("目录", folder.Name)))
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
		s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.dryrun_plan").
			Narrative("【演练】计划将电影目录「%s」整理为《%s》（主视频：%s）", folder.Name, baseName, videoName).
			FlowLabeled("演练目标", folder.Name, baseName))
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
		s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.dryrun_plan").
			Narrative("【演练】计划将剧集目录「%s」整理为《%s》", folder.Name, baseName).
			FlowLabeled("演练目标", folder.Name, baseName))
		return nil
	}
	videoItems := make([]vfs.File, 0, len(items))
	for _, item := range items {
		if item.IsDir() {
			if err := s.processSeasonDir(ctx, drv, tmdb, task, mediaExts, match, item); err != nil {
				s.emitEvent(ctx, hexlog.New("error", "organizer", "organizer.season_dir_failed").
					Narrative("处理剧集《%s》的季目录「%s」失败", baseName, item.Name).
					Group("路径", hexlog.Mono("目录", folder.Name+"/"+item.Name)).
					Error(err))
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
	tmdb.EnrichVarietySeasons(ctx, match, episodes)
	episodes = NormalizeEpisodeSequenceForMatch(episodes, match)
	for i, item := range videoItems {
		ep := episodes[i]
		if isHardSampleOrTrailer(item.Name) {
			s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.skip_extra").
				Narrative("已跳过样片/预告「%s」", item.Name).
				Group("文件", hexlog.Mono("名称", item.Name)))
			continue
		}
		archiveExtra := ShouldArchiveToExtras(ep, item.Name)
		if !archiveExtra && ShouldSkipEpisode(ep) {
			s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.skip_extra").
				Narrative("已跳过非正片附加内容「%s」", item.Name).
				Group("文件", hexlog.Mono("名称", item.Name)))
			continue
		}
		if !archiveExtra && !isParsedEpisode(ep, item.Name) {
			s.emitEvent(ctx, hexlog.New("warn", "organizer", "organizer.skip_unparsed_episode").
				Narrative("未能从文件名「%s」识别集数，已跳过", item.Name).
				Group("文件", hexlog.Mono("名称", item.Name)))
			continue
		}
		var newName string
		if archiveExtra {
			newName = FormatExtraFileNameWithFields(match, ep, filepath.Ext(item.Name), task.TVNamingFields)
		} else {
			newName = FormatEpisodeFileNameWithFields(match, ep, filepath.Ext(item.Name), task.TVNamingFields)
		}
		if item.Name != newName {
			if err := drv.Rename(ctx, item.ID, newName); err != nil {
				s.emitEvent(ctx, hexlog.New("error", "organizer", "organizer.rename_failed").
					Narrative("重命名剧集文件「%s」失败", item.Name).
					FlowLabeled("重命名", item.Name, newName).
					Error(err))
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
	tmdb.EnrichVarietySeasons(ctx, match, episodes)
	episodes = NormalizeEpisodeSequenceForMatch(episodes, match)
	for i, file := range videoFiles {
		ep := episodes[i]
		if isHardSampleOrTrailer(file.Name) {
			s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.skip_extra").
				Narrative("已跳过样片/预告「%s」", file.Name).
				Group("文件", hexlog.Mono("名称", file.Name)))
			continue
		}
		archiveExtra := ShouldArchiveToExtras(ep, file.Name)
		if !archiveExtra && ShouldSkipEpisode(ep) {
			s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.skip_extra").
				Narrative("已跳过非正片附加内容「%s」", file.Name).
				Group("文件", hexlog.Mono("名称", file.Name)))
			continue
		}
		if !archiveExtra && !isParsedEpisode(ep, file.Name) {
			s.emitEvent(ctx, hexlog.New("warn", "organizer", "organizer.skip_unparsed_episode").
				Narrative("未能从文件名「%s」识别集数，已跳过", file.Name).
				Group("文件", hexlog.Mono("名称", file.Name)))
			continue
		}
		var newName string
		if archiveExtra {
			newName = FormatExtraFileNameWithFields(match, ep, filepath.Ext(file.Name), task.TVNamingFields)
		} else {
			newName = FormatEpisodeFileNameWithFields(match, ep, filepath.Ext(file.Name), task.TVNamingFields)
		}
		if file.Name != newName {
			if err := drv.Rename(ctx, file.ID, newName); err != nil {
				s.emitEvent(ctx, hexlog.New("error", "organizer", "organizer.rename_failed").
					Narrative("重命名剧集文件「%s」失败", file.Name).
					FlowLabeled("重命名", file.Name, newName).
					Error(err))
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
