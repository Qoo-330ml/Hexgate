package organizer

import (
	"context"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

const (
	defaultInboxScanTTL        = 90 * time.Second
	maxTargetedSubtreeDirCount = 3
)

type inboxTreeDriver interface {
	ListFiles(ctx context.Context, dirID string) ([]vfs.File, error)
	ExportDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]vfs.File, error)
	ExportDirTree(ctx context.Context, dirID string, timeout time.Duration) ([]string, error)
}

type inboxScanSnapshot struct {
	sourceID  string
	rootPath  string
	entries   []vfs.File
	fetchedAt time.Time
}

func inboxScanCacheKey(driverName, sourcePath string) string {
	return strings.TrimSpace(driverName) + "|" + cleanRemotePath(sourcePath)
}

func isUnhintedOrganizerRun(hint *MediaHint) bool {
	if hint == nil {
		return true
	}
	return hint.PipelineJobID == 0 && hint.SnapshotID == 0
}

func isOrganizerSourceDirNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "directory not found") ||
		strings.Contains(lower, "no such file or directory") ||
		strings.Contains(lower, "file not found") ||
		strings.Contains(lower, "folder not found") ||
		strings.Contains(lower, "not found") ||
		strings.Contains(err.Error(), "不存在")
}

func (s *Service) effectiveInboxScanTTL() time.Duration {
	if s != nil && s.inboxScanTTL > 0 {
		return s.inboxScanTTL
	}
	return defaultInboxScanTTL
}

func (s *Service) storeInboxScan(cacheKey, sourceID, rootPath string, entries []vfs.File) {
	if s == nil || cacheKey == "" || sourceID == "" {
		return
	}
	cp := make([]vfs.File, len(entries))
	copy(cp, entries)
	s.inboxCacheMu.Lock()
	if s.inboxScans == nil {
		s.inboxScans = make(map[string]*inboxScanSnapshot)
	}
	s.inboxScans[cacheKey] = &inboxScanSnapshot{
		sourceID:  sourceID,
		rootPath:  cleanRemotePath(rootPath),
		entries:   cp,
		fetchedAt: time.Now(),
	}
	s.inboxCacheMu.Unlock()
}

func (s *Service) mergeInboxScanEntries(cacheKey, sourceID, rootPath string, additions []vfs.File) {
	if s == nil || cacheKey == "" || sourceID == "" || len(additions) == 0 {
		return
	}
	ttl := s.effectiveInboxScanTTL()
	s.inboxCacheMu.Lock()
	defer s.inboxCacheMu.Unlock()
	snap := s.inboxScans[cacheKey]
	if snap == nil || snap.sourceID != sourceID || time.Since(snap.fetchedAt) > ttl {
		return
	}
	indexByPath := make(map[string]int, len(snap.entries))
	for i := range snap.entries {
		if p := cleanRemotePath(snap.entries[i].Path); p != "" {
			indexByPath[p] = i
		}
	}
	for _, add := range additions {
		p := cleanRemotePath(add.Path)
		if p == "" {
			continue
		}
		if idx, exists := indexByPath[p]; exists {
			snap.entries[idx] = add
		} else {
			indexByPath[p] = len(snap.entries)
			snap.entries = append(snap.entries, add)
		}
	}
}

func (s *Service) evictInboxScanPaths(cacheKey string, paths ...string) {
	if s == nil || cacheKey == "" || len(paths) == 0 {
		return
	}
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if cp := cleanRemotePath(p); cp != "" {
			cleaned = append(cleaned, cp)
		}
	}
	if len(cleaned) == 0 {
		return
	}
	s.inboxCacheMu.Lock()
	defer s.inboxCacheMu.Unlock()
	snap := s.inboxScans[cacheKey]
	if snap == nil || len(snap.entries) == 0 {
		return
	}
	kept := snap.entries[:0]
	for _, entry := range snap.entries {
		ep := cleanRemotePath(entry.Path)
		evicted := false
		for _, target := range cleaned {
			if ep == target || strings.HasPrefix(ep, target+"/") {
				evicted = true
				break
			}
		}
		if !evicted {
			kept = append(kept, entry)
		}
	}
	snap.entries = kept
}

func (s *Service) lookupInboxScanForTopLevel(cacheKey, sourceID, rootPath string, topLevel []string) ([]vfs.File, bool) {
	if s == nil || cacheKey == "" || sourceID == "" || len(topLevel) == 0 {
		return nil, false
	}
	ttl := s.effectiveInboxScanTTL()
	cleanRoot := cleanRemotePath(rootPath)
	s.inboxCacheMu.Lock()
	snap := s.inboxScans[cacheKey]
	if snap == nil || snap.sourceID != sourceID || time.Since(snap.fetchedAt) > ttl {
		s.inboxCacheMu.Unlock()
		return nil, false
	}
	entries := make([]vfs.File, len(snap.entries))
	copy(entries, snap.entries)
	s.inboxCacheMu.Unlock()

	if !entriesContainAllTopLevel(cleanRoot, entries, topLevel) {
		return nil, false
	}
	return entries, true
}

func entriesContainAllTopLevel(cleanRoot string, entries []vfs.File, topLevel []string) bool {
	if len(topLevel) == 0 || len(entries) == 0 {
		return false
	}
	for _, rawName := range topLevel {
		name := strings.Trim(strings.TrimSpace(rawName), "/")
		if name == "" {
			continue
		}
		target := name
		if cleanRoot != "" {
			target = cleanRoot + "/" + name
		}
		prefix := target + "/"
		found := false
		for i := range entries {
			ep := cleanRemotePath(entries[i].Path)
			if ep == target || strings.HasPrefix(ep, prefix) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func normalizeDirectTopLevelNames(topLevel []string) ([]string, bool) {
	if len(topLevel) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(topLevel))
	seen := make(map[string]struct{}, len(topLevel))
	for _, raw := range topLevel {
		name := strings.Trim(strings.TrimSpace(raw), "/")
		if name == "" || strings.Contains(name, "/") {
			return nil, false
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, len(out) > 0
}

func extractTreePathsFromEntries(entries []vfs.File) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if p := strings.TrimSpace(entry.Path); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func (s *Service) scanOrganizerSourceTree(
	ctx context.Context,
	drv inboxTreeDriver,
	driverName string,
	source *vfs.File,
	taskIndex int,
	task gcfg.OrganizerTask,
	hint *MediaHint,
) ([]vfs.File, []string, string, error) {
	cacheKey := inboxScanCacheKey(driverName, task.SourcePath)
	cleanRoot := cleanRemotePath(task.SourcePath)

	// 1. 带有 SnapshotID 的定向整理（分享转存 / HexPool 流水线）：
	//    a) 优先命中 90s 短窗口收件箱快照缓存（0 额外 115 请求）；
	//    b) 缓存未命中时，先用 1 次轻量 ListFiles 定位目标顶层项：
	//       - 若全部为直属单文件（HexPool 单集高频场景），直接返回，省去整个收件箱全量导出；
	//       - 若为 1~3 个子目录，仅对目标子目录做定点 ExportDirTreeEntries，不扫描收件箱其余积压文件。
	if hint != nil && hint.SnapshotID != 0 && s != nil && s.store != nil {
		if pending, pErr := s.store.FindPendingShareTransferSnapshot(hint.SnapshotID, cleanRoot, taskIndex); pErr == nil && pending != nil {
			if rawTop, dErr := decodeStringList(pending.TopLevelJSON); dErr == nil && len(rawTop) > 0 {
				if cachedEntries, ok := s.lookupInboxScanForTopLevel(cacheKey, source.ID, task.SourcePath, rawTop); ok {
					return cachedEntries, extractTreePathsFromEntries(cachedEntries), "cache_hit", nil
				}
				if directNames, ok := normalizeDirectTopLevelNames(rawTop); ok {
					if children, lErr := drv.ListFiles(ctx, source.ID); lErr == nil {
						byName := make(map[string]vfs.File, len(children))
						for _, child := range children {
							if child.Name != "" {
								byName[child.Name] = child
							}
						}
						allFound := true
						matchedFiles := make([]vfs.File, 0, len(directNames))
						matchedDirs := make([]vfs.File, 0)
						for _, name := range directNames {
							child, exists := byName[name]
							if !exists {
								allFound = false
								break
							}
							childPath := name
							if cleanRoot != "" {
								childPath = cleanRoot + "/" + name
							}
							child.Path = childPath
							if child.IsDir() {
								matchedDirs = append(matchedDirs, child)
							} else {
								matchedFiles = append(matchedFiles, child)
							}
						}
						if allFound && len(matchedDirs) == 0 && len(matchedFiles) > 0 {
							s.mergeInboxScanEntries(cacheKey, source.ID, task.SourcePath, matchedFiles)
							return matchedFiles, extractTreePathsFromEntries(matchedFiles), "targeted_list", nil
						}
						if allFound && len(matchedDirs) > 0 && len(matchedDirs) <= maxTargetedSubtreeDirCount {
							targetedEntries := make([]vfs.File, 0, len(matchedFiles)+len(matchedDirs))
							targetedEntries = append(targetedEntries, matchedFiles...)
							subtreeOK := true
							for _, dir := range matchedDirs {
								targetedEntries = append(targetedEntries, dir)
								subEntries, subErr := drv.ExportDirTreeEntries(ctx, dir.ID, dir.Path, 5*time.Minute)
								if subErr != nil {
									if ctx.Err() != nil {
										return nil, nil, "", subErr
									}
									subtreeOK = false
									break
								}
								targetedEntries = append(targetedEntries, subEntries...)
							}
							if subtreeOK {
								s.mergeInboxScanEntries(cacheKey, source.ID, task.SourcePath, targetedEntries)
								return targetedEntries, extractTreePathsFromEntries(targetedEntries), "targeted_subtree", nil
							}
						}
					}
				}
			}
		}
	}

	// 2. 标准全量扫描（定时巡检、手动整理或上述定向快路径未覆盖场景），成功后刷新短窗口收件箱缓存。
	if entries, entryErr := drv.ExportDirTreeEntries(ctx, source.ID, task.SourcePath, 5*time.Minute); entryErr == nil {
		s.storeInboxScan(cacheKey, source.ID, task.SourcePath, entries)
		return entries, extractTreePathsFromEntries(entries), "full_export", nil
	} else {
		if ctx.Err() != nil {
			return nil, nil, "", entryErr
		}
		if s != nil && s.logger != nil {
			s.logger.Warnf("[organizer] 扁平目录树扫描失败，改用标准目录树导出（%s）：%v", task.SourcePath, entryErr)
		}
		treePaths, err := drv.ExportDirTree(ctx, source.ID, 5*time.Minute)
		if err != nil {
			return nil, nil, "", err
		}
		return nil, treePaths, "legacy_export", nil
	}
}
