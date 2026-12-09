package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

const (
	minStrmCleanupCoveragePercent = 80
	maxStrmCleanupOrphans         = 50
)

var errUnsafeStrmCleanup = errors.New("STRM 清理安全检查未通过")

func cleanupGeneratedStrm(outputRoot string, expectedPaths []string, excludedRoots ...string) (int, error) {
	expected := make(map[string]bool, len(expectedPaths))
	for _, path := range expectedPaths {
		expected[filepath.Clean(path)] = true
	}
	excluded := make(map[string]bool, len(excludedRoots))
	for _, root := range excludedRoots {
		excluded[filepath.Clean(root)] = true
	}

	var orphans []string
	existingCount := 0
	err := filepath.WalkDir(outputRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && excluded[filepath.Clean(path)] {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".strm") {
			return nil
		}
		existingCount++
		rel, relErr := filepath.Rel(outputRoot, path)
		if relErr != nil {
			return relErr
		}
		if !expected[filepath.Clean(rel)] {
			orphans = append(orphans, path)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if existingCount > 0 && len(expected)*100 < existingCount*minStrmCleanupCoveragePercent {
		return 0, fmt.Errorf(
			"%w: 远端存储返回 %d 个预期 STRM，但输出目录已有 %d 个（低于 %d%% 覆盖率）",
			errUnsafeStrmCleanup,
			len(expected),
			existingCount,
			minStrmCleanupCoveragePercent,
		)
	}
	if len(orphans) > maxStrmCleanupOrphans {
		return 0, fmt.Errorf(
			"%w: 单轮待清理孤儿 STRM 数量过多（%d > %d），已熔断拦截以防误删",
			errUnsafeStrmCleanup,
			len(orphans),
			maxStrmCleanupOrphans,
		)
	}
	deleted, failed := deleteOrphanStrm(orphans, []string{outputRoot})
	if len(failed) > 0 {
		return deleted, fmt.Errorf("删除 %d 个无效 STRM 失败", len(failed))
	}
	return deleted, nil
}

func nestedCleanupRoots(output string, outputs map[string][]string) []string {
	var nested []string
	for root := range outputs {
		if root == output {
			continue
		}
		rel, err := filepath.Rel(output, root)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			nested = append(nested, root)
		}
	}
	sort.Strings(nested)
	return nested
}

func strmOutputTaskCount(cfg *gcfg.Config, outputRoot string) int {
	count := 0
	for _, task := range cfg.Strm.Tasks {
		if !task.Enabled {
			continue
		}
		root, err := filepath.Abs(firstNonEmptyString(task.OutputDir, cfg.Strm.OutputDir))
		if err == nil && root == outputRoot {
			count++
		}
	}
	return count
}

func deleteOrphanStrm(paths, roots []string) (int, []string) {
	deleted, failed := 0, []string{}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".strm") || !cleanupPathAllowed(path, roots) {
			failed = append(failed, path)
			continue
		}
		if err := os.Remove(path); err != nil {
			failed = append(failed, path)
		} else {
			deleted++
		}
	}
	return deleted, failed
}

func cleanupPathAllowed(path string, roots []string) bool {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, root := range roots {
		rootReal, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(rootReal, target)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
