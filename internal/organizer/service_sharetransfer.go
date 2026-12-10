package organizer

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type shareTransferOriginalFile struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	ShareCode string `json:"share_code,omitempty"`
}

type shareTransferRunContext struct {
	snapshotID  uint
	snapshotIDs []uint
	shareCode   string
	savePath    string
	files       []shareTransferOriginalFile
	deleted     int
	pending     int
}

func (s *Service) applyShareTransferOriginalNameFilter(ctx context.Context, drv *dualdriver.DualDriver, pathCache *organizerPathCache, taskIndex int, task gcfg.OrganizerTask, mediaExts map[string]bool, root *treeNode, hint *MediaHint) (*shareTransferRunContext, error) {
	if s.store == nil || root == nil {
		return nil, nil
	}
	var pendingSnapshots []database.ShareTransferSnapshot
	if hint != nil && hint.SnapshotID != 0 {
		pending, err := s.store.FindPendingShareTransferSnapshot(hint.SnapshotID, cleanRemotePath(task.SourcePath), taskIndex)
		if err != nil {
			return nil, err
		}
		if hint.PipelineJobID != 0 && pending.PipelineJobID != hint.PipelineJobID {
			return nil, newMediaContextError(MediaErrorIdentity, "快照 %d 未绑定到媒体流水线任务 %d", pending.ID, hint.PipelineJobID)
		}
		pendingSnapshots = []database.ShareTransferSnapshot{*pending}
	} else {
		var err error
		pendingSnapshots, err = s.store.ListPendingShareTransferSnapshots(cleanRemotePath(task.SourcePath), taskIndex)
		if err != nil {
			return nil, err
		}
	}
	if len(pendingSnapshots) == 0 {
		return nil, nil
	}
	if hint != nil && hint.SnapshotID != 0 {
		topLevel, err := decodeStringList(pendingSnapshots[0].TopLevelJSON)
		if err != nil {
			return nil, err
		}
		if retainShareTransferTopLevel(root, topLevel) == 0 {
			return nil, fmt.Errorf("快照 %d 的文件不在待整理目录中", hint.SnapshotID)
		}
	}
	if err := validateLockedPlanTree(root, mediaExts, hint.effectiveContext()); err != nil {
		return nil, err
	}

	currentFiles := make([]shareTransferOriginalFile, 0)
	for _, pending := range pendingSnapshots {
		topLevel, err := decodeStringList(pending.TopLevelJSON)
		if err != nil || len(topLevel) == 0 {
			s.log("warn", "分享转存目录快照解析失败，跳过差分去重 | 快照=#%d | 错误=%v", pending.ID, err)
			continue
		}
		files := extractShareTransferFiles(root, topLevel, mediaExts)
		for i := range files {
			files[i].ShareCode = pending.ShareCode
		}
		currentFiles = append(currentFiles, files...)
	}
	if len(currentFiles) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(currentFiles))
	for _, file := range currentFiles {
		names = append(names, file.Name)
	}
	existingNames, err := s.store.ExistingShareTransferOriginalNames(names)
	if err != nil {
		s.log("warn", "读取历史分享转存原始名失败，跳过本次去重 | 错误=%v", err)
		existingNames = map[string]bool{}
	}

	deletePaths := map[string]bool{}
	keepFiles := make([]shareTransferOriginalFile, 0, len(currentFiles))
	for _, file := range currentFiles {
		if isDistinctShareTransferOriginalName(file.Name) && existingNames[database.NormalizeShareTransferOriginalName(file.Name)] {
			deletePaths[cleanRemotePath(file.Path)] = true
			continue
		}
		keepFiles = append(keepFiles, file)
	}
	snapshotIDs := make([]uint, 0, len(pendingSnapshots))
	for _, pending := range pendingSnapshots {
		snapshotIDs = append(snapshotIDs, pending.ID)
	}
	if task.DryRun {
		pruned := pruneTreePaths(root, deletePaths)
		if len(currentFiles) > 0 {
			s.log("info", "[演练] 分享转存目录已解析 | 快照=%d | 媒体文件=%d | 计划去重跳过=%d（演练不删云盘） | 待整理=%d", len(pendingSnapshots), len(currentFiles), pruned, len(keepFiles))
		}
		return &shareTransferRunContext{snapshotID: pendingSnapshots[0].ID, snapshotIDs: snapshotIDs, shareCode: pendingSnapshots[0].ShareCode, savePath: pendingSnapshots[0].SavePath, files: keepFiles, deleted: 0, pending: len(keepFiles)}, nil
	}
	filesPayload, err := json.Marshal(currentFiles)
	if err != nil {
		return nil, fmt.Errorf("序列化分享转存结构失败: %w", err)
	}
	for _, pending := range pendingSnapshots {
		if err := s.store.PrepareShareTransferSnapshot(pending.ID, string(filesPayload), len(deletePaths), len(keepFiles)); err != nil {
			return nil, fmt.Errorf("保存分享转存结构失败: %w", err)
		}
	}
	deletedPaths := s.deleteShareTransferDuplicateFilesReturningPaths(ctx, drv, pathCache, deletePaths)
	deleted := len(deletedPaths)
	if deleted > 0 {
		pruneTreePaths(root, deletedPaths)
	}
	if len(currentFiles) > 0 {
		s.log("info", "分享转存目录已解析 | 快照=%d | 媒体文件=%d | 去重删除=%d | 待整理=%d", len(pendingSnapshots), len(currentFiles), deleted, len(keepFiles))
	}
	return &shareTransferRunContext{snapshotID: pendingSnapshots[0].ID, snapshotIDs: snapshotIDs, shareCode: pendingSnapshots[0].ShareCode, savePath: pendingSnapshots[0].SavePath, files: keepFiles, deleted: deleted, pending: len(keepFiles)}, nil
}

func isDistinctShareTransferOriginalName(name string) bool {
	stem := strings.TrimSpace(strings.TrimSuffix(filepath.Base(name), filepath.Ext(name)))
	if len([]rune(stem)) < 6 {
		return false
	}
	// Avoid matching generic episode-only names like "S01E01", "EP01", "01", "第01集" across unrelated shows.
	parsed := ParseMediaName(name)
	if strings.TrimSpace(parsed.Title) == "" {
		return false
	}
	return true
}

func decodeStringList(payload string) ([]string, error) {
	var values []string
	if strings.TrimSpace(payload) == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(payload), &values); err != nil {
		return nil, err
	}
	cleaned := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = cleanRemotePath(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		cleaned = append(cleaned, value)
	}
	sort.Strings(cleaned)
	return cleaned, nil
}

func extractShareTransferFiles(root *treeNode, topLevel []string, mediaExts map[string]bool) []shareTransferOriginalFile {
	if root == nil || len(topLevel) == 0 {
		return nil
	}
	topNames := make(map[string]bool, len(topLevel))
	for _, name := range topLevel {
		name = strings.Trim(name, "/")
		if name != "" {
			topNames[name] = true
		}
	}
	var files []shareTransferOriginalFile
	for _, child := range root.Children {
		if child == nil || !topNames[child.Name] {
			continue
		}
		files = append(files, collectShareTransferFiles(child, mediaExts)...)
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

func retainShareTransferTopLevel(root *treeNode, topLevel []string) int {
	if root == nil {
		return 0
	}
	names := make(map[string]bool, len(topLevel))
	for _, name := range topLevel {
		if name = strings.Trim(name, "/"); name != "" {
			names[name] = true
		}
	}
	children := root.Children[:0]
	for _, child := range root.Children {
		if child != nil && names[child.Name] {
			children = append(children, child)
		}
	}
	root.Children = children
	return len(children)
}

func collectShareTransferFiles(node *treeNode, mediaExts map[string]bool) []shareTransferOriginalFile {
	if node == nil {
		return nil
	}
	if !node.IsDir {
		if isVideoFile(node.Name, mediaExts) {
			return []shareTransferOriginalFile{{Path: cleanRemotePath(node.Path), Name: node.Name}}
		}
		return nil
	}
	var files []shareTransferOriginalFile
	for _, child := range node.Children {
		files = append(files, collectShareTransferFiles(child, mediaExts)...)
	}
	return files
}

func (s *Service) deleteShareTransferDuplicateFiles(ctx context.Context, drv *dualdriver.DualDriver, pathCache *organizerPathCache, deletePaths map[string]bool) int {
	return len(s.deleteShareTransferDuplicateFilesReturningPaths(ctx, drv, pathCache, deletePaths))
}

func (s *Service) deleteShareTransferDuplicateFilesReturningPaths(ctx context.Context, drv *dualdriver.DualDriver, pathCache *organizerPathCache, deletePaths map[string]bool) map[string]bool {
	deleted := make(map[string]bool)
	if len(deletePaths) == 0 {
		return deleted
	}
	fileIDs := make([]string, 0, len(deletePaths))
	paths := make([]string, 0, len(deletePaths))
	for path := range deletePaths {
		file, err := pathCache.resolveFile(ctx, path)
		if err != nil {
			s.log("error", "定位分享转存重复文件失败 | 路径=%s | 错误=%v", path, err)
			continue
		}
		if file == nil || file.ID == "" {
			continue
		}
		fileIDs = append(fileIDs, file.ID)
		paths = append(paths, path)
	}
	if len(fileIDs) == 0 {
		return deleted
	}
	if err := drv.Delete(ctx, fileIDs...); err != nil {
		s.log("error", "批量删除分享转存重复文件失败 | 数量=%d | 错误=%v", len(fileIDs), err)
		return deleted
	}
	for _, path := range paths {
		pathCache.deletePath(path)
		deleted[path] = true
	}
	s.log("info", "已清理分享转存重复文件 | 数量=%d", len(fileIDs))
	return deleted
}

func (s *Service) recordShareTransferOriginalNames(shareCtx *shareTransferRunContext) {
	if s.store == nil || shareCtx == nil || len(shareCtx.files) == 0 {
		return
	}
	records := make([]database.ShareTransferOriginalName, 0, len(shareCtx.files))
	for _, file := range shareCtx.files {
		records = append(records, database.ShareTransferOriginalName{
			OriginalName: file.Name,
			OriginalPath: file.Path,
			ShareCode:    firstNonEmptyPath(file.ShareCode, shareCtx.shareCode),
			SavePath:     shareCtx.savePath,
		})
	}
	if err := s.store.BatchRecordShareTransferOriginalNames(records); err != nil {
		s.log("warn", "记录分享转存原始文件名失败 | 数量=%d | 错误=%v", len(records), err)
		return
	}
	s.log("info", "已记录分享转存原始文件名 | 数量=%d", len(records))
}
