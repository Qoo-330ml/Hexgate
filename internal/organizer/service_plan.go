package organizer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type runStats struct {
	processed int
	renamed   int
	moved     int
	skipped   int
	failed    int
}

type treeNode struct {
	Name     string
	Path     string
	Parent   *treeNode
	Children []*treeNode
	IsDir    bool
}

type organizerPlan struct {
	Actions         []organizerAction
	ValidationError error
}

type moveSubRecord struct {
	RecordID   uint
	TargetPath string
	NewName    string
}

type organizerAction struct {
	Kind       string
	Resource   string
	RecordID   uint
	Path       string
	NewName    string
	DestID     string
	DestPath   string
	TargetPath string
	Label      string
	MoveRoot   bool
	// 移动目录时，同时更新该目录下多个子记录的 ID（例如剧集目录中的多集记录）
	MoveRecords []moveSubRecord
}

func movedSubRecordCurrentPath(destPath string, sub moveSubRecord) string {
	if sub.TargetPath != "" {
		return sub.TargetPath
	}
	if sub.NewName != "" {
		return sourcePath(destPath, sub.NewName)
	}
	return ""
}

func (s runStats) unprocessed() int {
	return s.skipped + s.failed
}

func (p organizerPlan) ActionCounts() (renames, moves int) {
	renameResources := make(map[string]bool)
	moveResources := make(map[string]bool)
	for i, action := range p.Actions {
		resource := action.Resource
		if resource == "" {
			resource = fmt.Sprintf("%s:%d:%s", action.Kind, i, action.Path)
		}
		switch action.Kind {
		case "rename":
			renameResources[resource] = true
		case "move":
			dest := action.DestID
			if dest == "" {
				dest = action.DestPath
			}
			moveResources[resource+"->"+dest] = true
		}
	}
	return len(renameResources), len(moveResources)
}

func (p organizerPlan) groupedActions() []organizerActionGroup {
	groups := make([]organizerActionGroup, 0)
	groupByResource := make(map[string]int)
	for i, action := range p.Actions {
		resource := action.Resource
		if resource == "" {
			resource = fmt.Sprintf("%s:%d:%s", action.Kind, i, action.Path)
		}
		idx, ok := groupByResource[resource]
		if !ok {
			groupByResource[resource] = len(groups)
			groups = append(groups, organizerActionGroup{Resource: resource})
			idx = len(groups) - 1
		}
		groups[idx].Actions = append(groups[idx].Actions, action)
	}
	return groups
}

type organizerActionGroup struct {
	Resource string
	Actions  []organizerAction
}

func buildTreeFromPaths(sourceRoot string, paths []string, mediaExts map[string]bool) *treeNode {
	rootName := filepath.Base(strings.Trim(filepath.Clean(sourceRoot), "/"))
	root := &treeNode{Name: rootName, Path: strings.Trim(filepath.Clean(sourceRoot), "/"), IsDir: true}
	nodeByPath := map[string]*treeNode{"": root}

	for _, rawPath := range paths {
		clean := normalizeTreePath(sourceRoot, rawPath)
		if clean == "" || clean == "." {
			continue
		}
		parts := strings.Split(clean, "/")
		if len(parts) > 0 && parts[0] == rootName {
			parts = parts[1:]
		}
		if len(parts) == 0 {
			continue
		}
		parent := root
		currentRel := ""
		for i, part := range parts {
			if part == "" || part == "." {
				continue
			}
			if currentRel == "" {
				currentRel = part
			} else {
				currentRel += "/" + part
			}
			node := nodeByPath[currentRel]
			if node == nil {
				nodePath := sourcePath(root.Path, currentRel)
				node = &treeNode{Name: part, Path: nodePath, Parent: parent}
				parent.Children = append(parent.Children, node)
				nodeByPath[currentRel] = node
			}
			if i < len(parts)-1 {
				node.IsDir = true
			}
			parent = node
		}
		if parent != nil && parent != root {
			parent.IsDir = len(parent.Children) > 0 || !isVideoFile(parent.Name, mediaExts)
		}
	}

	for _, node := range nodeByPath {
		if len(node.Children) > 0 {
			node.IsDir = true
		}
	}
	return root
}

func normalizeTreePath(sourceRoot, rawPath string) string {
	clean := strings.Trim(filepath.Clean(rawPath), "/")
	source := strings.Trim(filepath.Clean(sourceRoot), "/")
	if clean == "" || clean == "." {
		return ""
	}
	if clean == source {
		return ""
	}
	if source != "" && strings.HasPrefix(clean, source+"/") {
		return strings.TrimPrefix(clean, source+"/")
	}
	return clean
}

func pruneTreePaths(root *treeNode, skip map[string]bool) int {
	if root == nil || len(skip) == 0 {
		return 0
	}
	_, skipped := pruneTreeNode(root, skip)
	return skipped
}

func pruneTreeNode(node *treeNode, skip map[string]bool) (bool, int) {
	if node == nil {
		return true, 0
	}
	if !node.IsDir {
		if skip[cleanRemotePath(node.Path)] {
			return true, 1
		}
		return false, 0
	}
	children := node.Children[:0]
	skipped := 0
	for _, child := range node.Children {
		remove, childSkipped := pruneTreeNode(child, skip)
		skipped += childSkipped
		if !remove {
			children = append(children, child)
		}
	}
	node.Children = children
	return node.Parent != nil && len(node.Children) == 0, skipped
}

func (s *Service) planFromTree(ctx context.Context, tmdb *TMDBClient, taskIndex int, task gcfg.OrganizerTask, mediaExts map[string]bool, root *treeNode, movieDestPath, tvDestPath string, moviePolicy, tvPolicy gcfg.CategoryPolicy, hint *MediaHint) (organizerPlan, runStats) {
	plan := organizerPlan{}
	stats := runStats{}
	mediaContext := hint.effectiveContext()
	if err := validateLockedPlanTree(root, mediaExts, mediaContext); err != nil {
		stats.failed++
		plan.ValidationError = err
		s.log("error", "订阅媒体身份校验失败，整批未生成整理动作 | 错误=%v", err)
		return plan, stats
	}
	s.walkPlanTree(ctx, tmdb, taskIndex, task, mediaExts, root, movieDestPath, tvDestPath, moviePolicy, tvPolicy, &plan, &stats, hint)
	return plan, stats
}

func (s *Service) walkPlanTree(ctx context.Context, tmdb *TMDBClient, taskIndex int, task gcfg.OrganizerTask, mediaExts map[string]bool, node *treeNode, movieDestPath, tvDestPath string, moviePolicy, tvPolicy gcfg.CategoryPolicy, plan *organizerPlan, stats *runStats, hint *MediaHint) {
	for _, child := range node.Children {
		if plan.ValidationError != nil {
			return
		}
		select {
		case <-ctx.Done():
			stats.failed++
			return
		default:
		}
		if child.IsDir {
			if len(child.Children) > 0 {
				planned, err := s.planDirectoryResource(ctx, tmdb, taskIndex, task, mediaExts, child, movieDestPath, tvDestPath, moviePolicy, tvPolicy, plan, stats, hint)
				if err != nil {
					stats.failed++
					s.log("error", "生成目录整理计划失败 | 目录=%s | 错误=%v", child.Name, err)
					if setPlanFatalError(plan, err, hint.effectiveContext().IsLocked()) {
						return
					}
					continue
				}
				if planned {
					continue
				}
				s.walkPlanTree(ctx, tmdb, taskIndex, task, mediaExts, child, movieDestPath, tvDestPath, moviePolicy, tvPolicy, plan, stats, hint)
				if plan.ValidationError != nil {
					return
				}
				continue
			}
			continue
		}
		if !isVideoFile(child.Name, mediaExts) {
			stats.skipped++
			s.log("info", "跳过非视频文件 | 文件=%s", child.Name)
			continue
		}
		stats.processed++
		if isEpisodeFile(child.Name) {
			if tvDestPath == "" {
				stats.skipped++
				s.log("info", "跳过剧集文件 | 文件=%s | 原因=未配置剧集目标目录", child.Name)
				continue
			}
			if err := s.planTVFile(ctx, tmdb, taskIndex, task, child, tvDestPath, tvPolicy, plan, hint); err != nil {
				stats.failed++
				s.log("error", "生成剧集整理计划失败 | 文件=%s | 错误=%v", child.Name, err)
				if setPlanFatalError(plan, err, hint.effectiveContext().IsLocked()) {
					return
				}
			}
			continue
		}
		if movieDestPath == "" {
			stats.skipped++
			s.log("info", "跳过电影文件 | 文件=%s | 原因=未配置电影目标目录", child.Name)
			continue
		}
		if err := s.planMovieFile(ctx, tmdb, taskIndex, task, child, movieDestPath, moviePolicy, plan, hint); err != nil {
			stats.failed++
			s.log("error", "生成电影整理计划失败 | 文件=%s | 错误=%v", child.Name, err)
			if setPlanFatalError(plan, err, hint.effectiveContext().IsLocked()) {
				return
			}
		}
	}
}

func setPlanFatalError(plan *organizerPlan, err error, locked bool) bool {
	if plan == nil || err == nil {
		return false
	}
	var contextErr *MediaContextError
	if !errors.As(err, &contextErr) && !locked {
		return false
	}
	plan.Actions = nil
	plan.ValidationError = err
	return true
}

func (s *Service) planDirectoryResource(ctx context.Context, tmdb *TMDBClient, taskIndex int, task gcfg.OrganizerTask, mediaExts map[string]bool, dir *treeNode, movieDestPath, tvDestPath string, moviePolicy, tvPolicy gcfg.CategoryPolicy, plan *organizerPlan, stats *runStats, hint *MediaHint) (bool, error) {
	videos := collectVideoNodes(dir, mediaExts)
	if len(videos) == 0 {
		return false, nil
	}
	mediaContext := hint.effectiveContext()
	if mediaContext.IsLocked() {
		if err := mediaContext.Validate(); err != nil {
			return true, err
		}
		switch mediaContext.MediaType {
		case "tv":
			if !shouldPlanTVDirectoryResource(dir, videos, mediaExts) {
				return true, newMediaContextError(MediaErrorTypeConflict, "订阅媒体类型为剧集，但目录 %q 不包含可识别的剧集结构", dir.Name)
			}
			if tvDestPath == "" {
				stats.skipped += len(videos)
				return true, nil
			}
			return true, s.planTVDirectoryResource(ctx, tmdb, taskIndex, task, dir, videos, tvDestPath, tvPolicy, plan, stats, hint)
		case "movie":
			if shouldPlanTVDirectoryResource(dir, videos, mediaExts) || len(videos) != 1 {
				return true, newMediaContextError(MediaErrorTypeConflict, "订阅媒体类型为电影，但目录 %q 包含剧集或多视频结构", dir.Name)
			}
			if movieDestPath == "" {
				stats.skipped++
				return true, nil
			}
			return true, s.planMovieDirectoryResource(ctx, tmdb, taskIndex, task, dir, videos[0], movieDestPath, moviePolicy, plan, stats, hint)
		}
	}
	if !mediaContext.IsLocked() && isGenericContainerDirName(dir.Name) {
		return false, nil
	}
	if shouldPlanTVDirectoryResource(dir, videos, mediaExts) {
		if tvDestPath == "" {
			stats.skipped += len(videos)
			s.log("info", "跳过剧集目录 | 目录=%s | 原因=未配置剧集目标目录", dir.Name)
			return true, nil
		}
		return true, s.planTVDirectoryResource(ctx, tmdb, taskIndex, task, dir, videos, tvDestPath, tvPolicy, plan, stats, hint)
	}
	if len(videos) == 1 {
		if movieDestPath == "" {
			stats.skipped++
			s.log("info", "跳过电影目录 | 目录=%s | 原因=未配置电影目标目录", dir.Name)
			return true, nil
		}
		return true, s.planMovieDirectoryResource(ctx, tmdb, taskIndex, task, dir, videos[0], movieDestPath, moviePolicy, plan, stats, hint)
	}
	return false, nil
}

func (s *Service) planMovieDirectoryResource(ctx context.Context, tmdb *TMDBClient, taskIndex int, task gcfg.OrganizerTask, dir, video *treeNode, movieDestPath string, policy gcfg.CategoryPolicy, plan *organizerPlan, stats *runStats, hint *MediaHint) error {
	parsed := ParseMediaName(dir.Name)
	rawName := dir.Name
	if parsed.Title == "" && video != nil {
		parsed = ParseMediaName(video.Name)
		rawName = video.Name
	}
	match, err := s.resolveMediaMatch(ctx, tmdb, "movie", parsed.Title, parsed.Year, rawName, hint, parsed.AlternateTitle)
	if err != nil {
		s.createPipelineOrganizerRecord(taskIndex, task, "movie", video.Name, video.Path, parsed, nil, "", "", "failed", err.Error(), hint.pipelineJobID())
		return err
	}
	baseName := movieBaseName(match)
	categoryPath := categoryDestPath(movieDestPath, match, policy)
	resource := "movie:" + baseName
	videoParsed := ParseMediaName(video.Name)
	videoName := FormatMovieFileNameWithFields(match, videoParsed, filepath.Ext(video.Name), task.MovieNamingFields)
	recordID := s.createPipelineOrganizerRecord(taskIndex, task, "movie", video.Name, video.Path, videoParsed, match, videoName, sourcePath(sourcePath(categoryPath, baseName), videoName), "planned", "", hint.pipelineJobID())
	if video.Name != videoName {
		plan.Actions = append(plan.Actions, organizerAction{Kind: "rename", Resource: resource, RecordID: recordID, Path: video.Path, NewName: videoName, Label: video.Name, TargetPath: sourcePath(sourcePath(categoryPath, baseName), videoName)})
	}
	if dir.Name != baseName {
		plan.Actions = append(plan.Actions, organizerAction{Kind: "rename", Resource: resource, Path: dir.Path, NewName: baseName, Label: dir.Name, MoveRoot: true})
	}
	plan.Actions = append(plan.Actions, organizerAction{Kind: "move", Resource: resource, RecordID: recordID, Path: dir.Path, DestPath: categoryPath, Label: dir.Name, MoveRoot: true, TargetPath: sourcePath(sourcePath(categoryPath, baseName), videoName)})
	stats.processed++
	if task.DryRun {
		s.log("info", "[演练] 计划整理电影目录 | 来源=%s | 目标=%s/%s", dir.Name, categoryPath, baseName)
	}
	return nil
}

func (s *Service) planTVDirectoryResource(ctx context.Context, tmdb *TMDBClient, taskIndex int, task gcfg.OrganizerTask, dir *treeNode, videos []*treeNode, tvDestPath string, policy gcfg.CategoryPolicy, plan *organizerPlan, stats *runStats, hint *MediaHint) error {
	parsed := ParseMediaName(dir.Name)
	if (parsed.Title == "" || looksLikeSeasonDir(dir.Name)) && len(videos) > 0 {
		parsed = ParseMediaName(videos[0].Name)
	}
	match, err := s.resolveMediaMatch(ctx, tmdb, "tv", parsed.Title, parsed.Year, dir.Name, hint)
	if err != nil {
		for _, video := range videos {
			s.createPipelineOrganizerRecord(taskIndex, task, "tv", video.Name, video.Path, ParseMediaName(video.Name), nil, "", "", "failed", err.Error(), hint.pipelineJobID())
		}
		return err
	}
	baseName := movieBaseName(match)
	categoryPath := categoryDestPath(tvDestPath, match, policy)
	resource := "tv:" + baseName
	episodes := make([]ParsedName, 0, len(videos))
	for _, video := range videos {
		episodes = append(episodes, ParseMediaName(video.Name))
	}
	episodes = NormalizeEpisodeSequenceForMatch(episodes, match)
	for i, video := range videos {
		ep := episodes[i]
		if ShouldSkipEpisode(ep) {
			stats.skipped++
			s.createPipelineOrganizerRecord(taskIndex, task, "tv", video.Name, video.Path, ep, match, "", "", "skipped", "非正片附加内容", hint.pipelineJobID())
			s.log("info", "跳过非正片附加内容 | 文件=%s", video.Name)
			continue
		}
		if !isParsedEpisode(ep, video.Name) {
			stats.skipped++
			s.log("warn", "跳过无法识别集数的文件 | 文件=%s", video.Name)
			continue
		}
		newName := FormatEpisodeFileNameWithFields(match, ep, filepath.Ext(video.Name), task.TVNamingFields)
		targetPath := sourcePath(sourcePath(sourcePath(categoryPath, baseName), seasonDirName(ep.Season)), newName)
		recordID := s.createPipelineOrganizerRecord(taskIndex, task, "tv", video.Name, video.Path, ep, match, newName, targetPath, "planned", "", hint.pipelineJobID())
		if video.Name != newName {
			plan.Actions = append(plan.Actions, organizerAction{Kind: "rename", Resource: resource, RecordID: recordID, Path: video.Path, NewName: newName, Label: video.Name, TargetPath: targetPath})
		}
		plan.Actions = append(plan.Actions, organizerAction{
			Kind:       "move",
			Resource:   resource,
			RecordID:   recordID,
			Path:       video.Path,
			DestPath:   sourcePath(sourcePath(categoryPath, baseName), seasonDirName(ep.Season)),
			TargetPath: targetPath,
			Label:      video.Name,
		})
		stats.processed++
	}
	if task.DryRun {
		s.log("info", "[演练] 计划整理剧集目录 | 来源=%s | 目标=%s/%s | 说明=按集归入已有季目录", dir.Name, categoryPath, baseName)
	}
	return nil
}

func (s *Service) planMovieFile(ctx context.Context, tmdb *TMDBClient, taskIndex int, task gcfg.OrganizerTask, file *treeNode, movieDestPath string, policy gcfg.CategoryPolicy, plan *organizerPlan, hint *MediaHint) error {
	parsed := ParseMediaName(file.Name)
	match, err := s.resolveMediaMatch(ctx, tmdb, "movie", parsed.Title, parsed.Year, file.Name, hint, parsed.AlternateTitle)
	if err != nil {
		s.createPipelineOrganizerRecord(taskIndex, task, "movie", file.Name, file.Path, parsed, nil, "", "", "failed", err.Error(), hint.pipelineJobID())
		return err
	}
	baseName := movieBaseName(match)
	categoryPath := categoryDestPath(movieDestPath, match, policy)
	resource := "movie:" + baseName
	newName := FormatMovieFileNameWithFields(match, parsed, filepath.Ext(file.Name), task.MovieNamingFields)
	targetPath := sourcePath(sourcePath(categoryPath, baseName), newName)
	recordID := s.createPipelineOrganizerRecord(taskIndex, task, "movie", file.Name, file.Path, parsed, match, newName, targetPath, "planned", "", hint.pipelineJobID())
	if file.Name != newName {
		plan.Actions = append(plan.Actions, organizerAction{Kind: "rename", Resource: resource, RecordID: recordID, Path: file.Path, NewName: newName, Label: file.Name, TargetPath: targetPath})
	}
	plan.Actions = append(plan.Actions, organizerAction{Kind: "move", Resource: resource, RecordID: recordID, Path: file.Path, DestPath: sourcePath(categoryPath, baseName), Label: file.Name, TargetPath: targetPath})
	if task.DryRun {
		s.log("info", "[演练] 计划整理电影文件 | 来源=%s | 目标=%s/%s/%s", file.Name, categoryPath, baseName, newName)
	}
	return nil
}

func (s *Service) planTVFile(ctx context.Context, tmdb *TMDBClient, taskIndex int, task gcfg.OrganizerTask, file *treeNode, tvDestPath string, policy gcfg.CategoryPolicy, plan *organizerPlan, hint *MediaHint) error {
	parsed := ParseMediaName(file.Name)
	if ShouldSkipEpisode(parsed) {
		s.createPipelineOrganizerRecord(taskIndex, task, "tv", file.Name, file.Path, parsed, nil, "", "", "skipped", "非正片附加内容", hint.pipelineJobID())
		return nil
	}
	match, err := s.resolveMediaMatch(ctx, tmdb, "tv", parsed.Title, parsed.Year, file.Name, hint)
	if err != nil {
		s.createPipelineOrganizerRecord(taskIndex, task, "tv", file.Name, file.Path, parsed, nil, "", "", "failed", err.Error(), hint.pipelineJobID())
		return err
	}
	parsed = NormalizeEpisodeSequenceForMatch([]ParsedName{parsed}, match)[0]
	// 季 0 表示特典（S00），保留原值；只有完全没解析出季号的才会走到这里，
	// 而那种情况在进入本函数前已被 isEpisodeName 排除。
	baseName := movieBaseName(match)
	categoryPath := categoryDestPath(tvDestPath, match, policy)
	resource := "tv:" + baseName
	newName := FormatEpisodeFileNameWithFields(match, parsed, filepath.Ext(file.Name), task.TVNamingFields)
	seasonPath := sourcePath(sourcePath(categoryPath, baseName), seasonDirName(parsed.Season))
	recordID := s.createPipelineOrganizerRecord(taskIndex, task, "tv", file.Name, file.Path, parsed, match, newName, sourcePath(seasonPath, newName), "planned", "", hint.pipelineJobID())
	if file.Name != newName {
		plan.Actions = append(plan.Actions, organizerAction{Kind: "rename", Resource: resource, RecordID: recordID, Path: file.Path, NewName: newName, Label: file.Name, TargetPath: sourcePath(seasonPath, newName)})
	}
	plan.Actions = append(plan.Actions, organizerAction{Kind: "move", Resource: resource, RecordID: recordID, Path: file.Path, DestPath: seasonPath, Label: file.Name, TargetPath: sourcePath(seasonPath, newName)})
	if task.DryRun {
		s.log("info", "[演练] 计划整理剧集文件 | 来源=%s | 目标=%s/%s", file.Name, seasonPath, newName)
	}
	return nil
}
