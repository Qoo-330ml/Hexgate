package organizer

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

const moveSleep = 2 * time.Second

func (s *Service) executePlan(ctx context.Context, drv *dualdriver.DualDriver, plan organizerPlan, stats *runStats, pathCache *organizerPathCache) ([]strm.MediaEntry, error) {
	if pathCache == nil {
		pathCache = newOrganizerPathCache(drv)
	}
	renamedPaths := make(map[string]string)
	var strmEntries []strm.MediaEntry

	for _, group := range plan.groupedActions() {
		select {
		case <-ctx.Done():
			return strmEntries, ctx.Err()
		default:
		}

		entries, err := s.executeActionGroup(ctx, drv, group, stats, pathCache, renamedPaths)
		strmEntries = append(strmEntries, entries...)
		if err != nil {
			return strmEntries, err
		}
	}
	return uniqueCleanStrmEntries(strmEntries), nil
}

func (s *Service) executeActionGroup(ctx context.Context, drv *dualdriver.DualDriver, group organizerActionGroup, stats *runStats, pathCache *organizerPathCache, renamedPaths map[string]string) ([]strm.MediaEntry, error) {
	var strmEntries []strm.MediaEntry
	renameFiles := make(map[string]string)
	renameActions := make([]organizerAction, 0)
	for _, action := range group.Actions {
		if action.Kind != "rename" {
			continue
		}
		currentPath := applyRenamedPath(action.Path, renamedPaths)
		file := pathCache.getFile(currentPath)
		if file == nil || file.ID == "" {
			found, err := pathCache.resolveFile(ctx, currentPath)
			if err != nil {
				stats.failed++
				s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("定位失败: %v", err)})
				s.log("error", "定位云端文件失败 | 路径=%s | 错误=%v", currentPath, err)
				continue
			}
			file = found
		}
		s.updateOrganizerRecordIdentity(action.RecordID, file)
		if file.Name == action.NewName {
			continue
		}
		renameFiles[file.ID] = action.NewName
		renameActions = append(renameActions, action)
	}
	if len(renameFiles) > 0 {
		if err := drv.BatchRename(ctx, renameFiles); err != nil {
			stats.failed += len(renameActions)
			for _, action := range renameActions {
				s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("重命名失败: %v", err)})
			}
			s.log("error", "批量重命名失败 | 资源=%s | 错误=%v", group.Resource, err)
			return strmEntries, nil
		}
		// Update pathCache from deepest paths to shallowest (children before parent dirs)
		// so renaming a parent directory never evicts child entries before they are updated.
		sort.SliceStable(renameActions, func(i, j int) bool {
			di := strings.Count(strings.Trim(vfs.CleanPath(renameActions[i].Path), "/"), "/")
			dj := strings.Count(strings.Trim(vfs.CleanPath(renameActions[j].Path), "/"), "/")
			if di != dj {
				return di > dj
			}
			return len(renameActions[i].Path) > len(renameActions[j].Path)
		})
		for _, action := range renameActions {
			currentPath := applyRenamedPath(action.Path, renamedPaths)
			file := pathCache.getFile(currentPath)
			if file == nil || file.ID == "" {
				found, err := pathCache.resolveFile(ctx, currentPath)
				if err != nil {
					stats.failed++
					s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("重命名后更新缓存失败: %v", err)})
					s.log("error", "重命名后刷新目录缓存失败 | 路径=%s | 错误=%v", currentPath, err)
					continue
				}
				file = found
			}
			newPath := sourcePath(strings.TrimRight(filepath.Dir(currentPath), "/"), action.NewName)
			if filepath.Dir(currentPath) == "." || filepath.Dir(currentPath) == "/" {
				newPath = action.NewName
			}
			file.Name = action.NewName
			if isPathBasedFileID(file.ID) {
				file.ID = vfs.CleanPath(newPath)
				if isPathBasedFileID(file.PickCode) {
					file.PickCode = file.ID
				}
			}
			pathCache.moveCachedPath(currentPath, newPath, file)
			renamedPaths[action.Path] = newPath
			if action.MoveRoot {
				renamedPaths[currentPath] = newPath
			}
			stats.renamed++
			s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "renamed", "current_path": newPath, "message": ""})
			s.log("info", "已重命名 | 原路径=%s | 新路径=%s", currentPath, newPath)
		}
	}

	movesByDest := make(map[string][]organizerAction)
	destOrder := make([]string, 0)
	for _, action := range group.Actions {
		if action.Kind != "move" {
			if action.Kind != "rename" {
				stats.failed++
				s.log("error", "忽略未知整理动作 | 文件=%s | 动作=%s", action.Label, action.Kind)
			}
			continue
		}
		key := action.DestID
		if key == "" {
			key = action.DestPath
		}
		if _, ok := movesByDest[key]; !ok {
			destOrder = append(destOrder, key)
		}
		movesByDest[key] = append(movesByDest[key], action)
	}
	for _, key := range destOrder {
		actions := movesByDest[key]
		if len(actions) == 0 {
			continue
		}
		destID := actions[0].DestID
		if destID == "" {
			dest, err := pathCache.ensureDir(ctx, actions[0].DestPath)
			if err != nil {
				stats.failed += len(actions)
				for _, action := range actions {
					s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("准备目标目录失败: %v", err)})
				}
				s.log("error", "准备目标目录失败 | 目标=%s | 错误=%v", actions[0].DestPath, err)
				continue
			}
			destID = dest.ID
		}
		fileIDs := make([]string, 0, len(actions))
		resolved := make([]struct {
			path   string
			action organizerAction
			file   *vfs.File
		}, 0, len(actions))
		mergedTVRoot := false
		if len(actions) == 1 && actions[0].MoveRoot && strings.HasPrefix(group.Resource, "tv:") {
			currentPath := applyRenamedPath(actions[0].Path, renamedPaths)
			mergeDest, children, merge, err := pathCache.prepareTVRootMerge(ctx, currentPath, actions[0].DestPath)
			if err != nil {
				stats.failed++
				s.updateOrganizerRecord(actions[0].RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("检查已有剧集目录失败: %v", err)})
				s.log("error", "检查已有剧集目录失败 | 路径=%s | 错误=%v", currentPath, err)
				continue
			}
			if merge {
				mergedTVRoot = true
				destID = mergeDest.ID
				for _, child := range children {
					fileIDs = append(fileIDs, child.ID)
				}
				resolved = append(resolved, struct {
					path   string
					action organizerAction
					file   *vfs.File
				}{path: currentPath, action: actions[0], file: nil})
				s.log("info", "复用已有剧集目录 | 来源=%s | 目标=%s", currentPath, sourcePath(actions[0].DestPath, filepath.Base(currentPath)))
			}
		}
		type dupDeleteItem struct {
			path   string
			action organizerAction
			file   *vfs.File
		}
		var dupDeletes []dupDeleteItem
		for _, action := range actions {
			if mergedTVRoot {
				break
			}
			currentPath := applyRenamedPath(action.Path, renamedPaths)
			file := pathCache.getFile(currentPath)
			if file == nil || file.ID == "" {
				found, err := pathCache.resolveFile(ctx, currentPath)
				if err != nil {
					stats.failed++
					s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("定位失败: %v", err)})
					s.log("error", "定位云端文件失败 | 路径=%s | 错误=%v", currentPath, err)
					continue
				}
				file = found
			}
			s.updateOrganizerRecordIdentity(action.RecordID, file)
			if action.TargetPath != "" {
				existing, err := pathCache.existingFile(ctx, action.TargetPath)
				if err != nil {
					stats.failed++
					s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("检查目标文件失败: %v", err)})
					s.log("error", "检查目标文件是否存在失败 | 目标=%s | 错误=%v", action.TargetPath, err)
					continue
				}
				if existing != nil && existing.ID != "" {
					if existing.ID != file.ID {
						sameContent := existing.Sha1 != "" && file.Sha1 != "" && strings.EqualFold(existing.Sha1, file.Sha1)
						if !sameContent {
							stats.failed++
							s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": "目标路径已存在不同文件，已保留源文件避免误删"})
							s.log("warn", "目标路径已存在不同文件，已保留源文件防误删 | 源文件=%s | 目标文件=%s", currentPath, action.TargetPath)
							continue
						}
						dupDeletes = append(dupDeletes, dupDeleteItem{path: currentPath, action: action, file: file})
						continue
					}
					stats.skipped++
					s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "skipped", "current_path": action.TargetPath, "message": "目标剧集已存在"})
					s.log("info", "目标剧集已存在，跳过重复文件 | 目标=%s", action.TargetPath)
					continue
				}
			}
			fileIDs = append(fileIDs, file.ID)
			resolved = append(resolved, struct {
				path   string
				action organizerAction
				file   *vfs.File
			}{path: currentPath, action: action, file: file})
		}
		if len(dupDeletes) > 0 {
			dupIDs := make([]string, 0, len(dupDeletes))
			for _, item := range dupDeletes {
				dupIDs = append(dupIDs, item.file.ID)
			}
			if err := drv.Delete(ctx, dupIDs...); err == nil {
				for _, item := range dupDeletes {
					pathCache.deletePath(item.path)
					stats.skipped++
					s.updateOrganizerRecord(item.action.RecordID, map[string]any{"status": "skipped", "current_path": item.action.TargetPath, "message": "目标剧集已存在"})
					s.log("info", "目标剧集已存在，已批量清理重复源文件 | 目标=%s", item.action.TargetPath)
				}
			} else {
				// 批量删除失败时降级逐条删除，确保单条错误状态准确记录。
				for _, item := range dupDeletes {
					if derr := drv.Delete(ctx, item.file.ID); derr != nil {
						stats.failed++
						s.updateOrganizerRecord(item.action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("删除重复来源文件失败: %v", derr)})
						s.log("error", "删除重复源文件失败 | 路径=%s | 错误=%v", item.path, derr)
						continue
					}
					pathCache.deletePath(item.path)
					stats.skipped++
					s.updateOrganizerRecord(item.action.RecordID, map[string]any{"status": "skipped", "current_path": item.action.TargetPath, "message": "目标剧集已存在"})
					s.log("info", "目标剧集已存在，已清理重复源文件 | 目标=%s", item.action.TargetPath)
				}
			}
		}
		if len(fileIDs) == 0 {
			continue
		}
		if err := drv.Move(ctx, destID, fileIDs...); err != nil {
			stats.failed += len(fileIDs)
			for _, action := range actions {
				s.updateOrganizerRecord(action.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("移动失败: %v", err)})
				for _, sub := range action.MoveRecords {
					s.updateOrganizerRecord(sub.RecordID, map[string]any{"status": "failed", "message": fmt.Sprintf("移动失败: %v", err)})
				}
			}
			s.log("error", "批量移动失败 | 资源=%s | 目标=%s | 错误=%v", group.Resource, actions[0].DestPath, err)
			continue
		}
		stats.moved += len(fileIDs)
		s.log("info", "已批量移动资源 | 资源=%s | 数量=%d | 目标=%s", group.Resource, len(fileIDs), actions[0].DestPath)
		for _, item := range resolved {
			pathCache.deletePath(item.path)
			values := map[string]any{"status": "success", "message": ""}
			if item.action.NewName != "" {
				values["current_path"] = sourcePath(actions[0].DestPath, item.action.NewName)
			} else if item.action.TargetPath != "" {
				values["current_path"] = item.action.TargetPath
			}
			if currentPath, ok := values["current_path"].(string); ok && currentPath != "" {
				strmEntries = append(strmEntries, movedStrmEntry(currentPath, item.file))
			}
			s.updateOrganizerRecord(item.action.RecordID, values)
		}
		// 更新目录级移动下的子记录（例如剧集目录批量移动后，更新每集的记录状态和路径）
		for _, action := range actions {
			if len(action.MoveRecords) > 0 {
				for _, sub := range action.MoveRecords {
					subValues := map[string]any{"status": "success", "message": ""}
					if currentPath := movedSubRecordCurrentPath(actions[0].DestPath, sub); currentPath != "" {
						subValues["current_path"] = currentPath
					}
					if cp, ok := subValues["current_path"].(string); ok && cp != "" {
						strmEntries = append(strmEntries, movedStrmEntry(cp, nil))
					}
					s.updateOrganizerRecord(sub.RecordID, subValues)
				}
			}
		}
		if err := sleepWithContext(ctx, moveSleep); err != nil {
			return strmEntries, err
		}
	}
	return strmEntries, nil
}

func uniqueCleanPaths(paths []string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(paths))
	for _, p := range paths {
		p = cleanRemotePath(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		result = append(result, p)
	}
	return result
}

func movedStrmEntry(path string, file *vfs.File) strm.MediaEntry {
	entry := strm.MediaEntry{Path: path}
	if file != nil && !file.IsDir() {
		entry.PickCode = file.PickCode
	}
	return entry
}

func uniqueCleanStrmEntries(entries []strm.MediaEntry) []strm.MediaEntry {
	seen := make(map[string]int)
	result := make([]strm.MediaEntry, 0, len(entries))
	for _, entry := range entries {
		entry.Path = cleanRemotePath(entry.Path)
		if entry.Path == "" {
			continue
		}
		if index, ok := seen[entry.Path]; ok {
			if result[index].PickCode == "" && entry.PickCode != "" {
				result[index].PickCode = entry.PickCode
			}
			continue
		}
		seen[entry.Path] = len(result)
		result = append(result, entry)
	}
	return result
}

func strmPathsFromEntries(entries []strm.MediaEntry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Path != "" {
			paths = append(paths, entry.Path)
		}
	}
	return uniqueCleanPaths(paths)
}

func cleanRemotePath(path string) string {
	clean := strings.Trim(filepath.Clean(path), "/")
	if clean == "." {
		return ""
	}
	return clean
}

func remoteDir(path string) string {
	clean := cleanRemotePath(path)
	if clean == "" {
		return ""
	}
	dir := filepath.Dir(clean)
	if dir == "." || dir == "/" {
		return ""
	}
	return strings.Trim(dir, "/")
}

func joinRemotePath(root, name string) string {
	root = cleanRemotePath(root)
	name = strings.Trim(name, "/")
	if root == "" {
		return name
	}
	if name == "" {
		return root
	}
	return root + "/" + name
}

func applyRenamedPath(path string, renamed map[string]string) string {
	if next, ok := renamed[path]; ok {
		return next
	}
	bestOld := ""
	bestNew := ""
	for oldPath, newPath := range renamed {
		prefix := strings.TrimRight(oldPath, "/") + "/"
		if strings.HasPrefix(path, prefix) && len(oldPath) > len(bestOld) {
			bestOld = oldPath
			bestNew = newPath
		}
	}
	if bestOld == "" {
		return path
	}
	return strings.TrimRight(bestNew, "/") + strings.TrimPrefix(path, strings.TrimRight(bestOld, "/"))
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func ensureDir(ctx context.Context, drv *dualdriver.DualDriver, path string) (*vfs.File, error) {
	clean := strings.Trim(filepath.Clean(path), "/")
	if clean == "" || clean == "." {
		return &vfs.File{ID: "0", IsDirFlag: 1, Name: "/"}, nil
	}
	parts := strings.Split(clean, "/")
	parentID := "0"
	currentPath := ""
	var current *vfs.File
	for _, part := range parts {
		currentPath = sourcePath(currentPath, part)
		existing, err := drv.GetFileByPath(ctx, currentPath)
		if err == nil {
			if !existing.IsDir() {
				return nil, fmt.Errorf("路径已存在但不是目录: %s", currentPath)
			}
			parentID = existing.ID
			current = existing
			continue
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		created, err := drv.MakeDir(ctx, parentID, part)
		if err != nil {
			return nil, err
		}
		parentID = created.ID
		current = created
	}
	return current, nil
}
