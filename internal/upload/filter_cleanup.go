package upload

import (
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/strmpath"
)

type uploadDirFilter struct {
	names       map[string]struct{}
	relPrefixes []string
}

func newUploadDirFilter(dirs []string) uploadDirFilter {
	normalized := gcfg.NormalizeDirRuleList(dirs)
	if len(normalized) == 0 {
		return uploadDirFilter{}
	}
	f := uploadDirFilter{}
	for _, rule := range normalized {
		lower := strings.ToLower(rule)
		if strings.Contains(lower, "/") {
			f.relPrefixes = append(f.relPrefixes, lower)
			continue
		}
		if f.names == nil {
			f.names = make(map[string]struct{}, len(normalized))
		}
		f.names[lower] = struct{}{}
	}
	return f
}

func (f uploadDirFilter) empty() bool {
	return len(f.names) == 0 && len(f.relPrefixes) == 0
}

func (f uploadDirFilter) matchesRel(relPath string, isDir bool) bool {
	if f.empty() {
		return false
	}
	cleaned := strings.Trim(filepath.ToSlash(strings.TrimSpace(relPath)), "/")
	if cleaned == "" || cleaned == "." {
		return false
	}
	dirRel := cleaned
	if !isDir {
		dirRel = path.Dir(cleaned)
		if dirRel == "." || dirRel == "/" || dirRel == "" {
			return false
		}
	}
	lowerDir := strings.ToLower(dirRel)
	if len(f.names) > 0 {
		for _, seg := range strings.Split(lowerDir, "/") {
			if _, excluded := f.names[seg]; excluded {
				return true
			}
		}
	}
	for _, prefix := range f.relPrefixes {
		if lowerDir == prefix || strings.HasPrefix(lowerDir, prefix+"/") {
			return true
		}
	}
	return false
}

func (f uploadDirFilter) matchesAbs(absRoot, absPath string, isDir bool) bool {
	if f.empty() {
		return false
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil || rel == "." || rel == "" || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return false
	}
	return f.matchesRel(rel, isDir)
}

func uploadExtSet(exts []string) map[string]struct{} {
	normalized := gcfg.NormalizeExtList(exts)
	if len(normalized) == 0 {
		return nil
	}
	res := make(map[string]struct{}, len(normalized))
	for _, ext := range normalized {
		res[ext] = struct{}{}
	}
	return res
}

func matchesUploadExtFilter(path string, includeExts, excludeExts map[string]struct{}) bool {
	ext := strings.ToLower(filepath.Ext(filepath.Base(path)))
	if len(excludeExts) > 0 {
		if _, excluded := excludeExts[ext]; excluded {
			return false
		}
	}
	if len(includeExts) > 0 {
		_, included := includeExts[ext]
		return included
	}
	return true
}

func shouldAbortUploadBatch(err error) bool {
	return vfs.ShouldAbortFallback(err)
}

func (u *Uploader) scanLocalFilesForTask(task gcfg.UploadTask) ([]FileEntry, error) {
	return u.scanLocalFilesWithFilter(task.LocalPath, uploadExtSet(task.IncludeExts), uploadExtSet(task.ExcludeExts), newUploadDirFilter(task.ExcludeDirs))
}

func (u *Uploader) scanLocalFilesWithFilter(localPath string, includeExts, excludeExts map[string]struct{}, excludeDirs uploadDirFilter) ([]FileEntry, error) {
	var entries []FileEntry

	err := filepath.Walk(localPath, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		relPath, err := filepath.Rel(localPath, p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if relPath != "." && excludeDirs.matchesRel(relPath, true) {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if excludeDirs.matchesRel(relPath, false) {
			return nil
		}
		if isIgnoredUploadFile(p) {
			return nil
		}
		if !matchesUploadExtFilter(p, includeExts, excludeExts) {
			return nil
		}

		entries = append(entries, FileEntry{
			RelPath: relPath,
			AbsPath: p,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Status:  StatusPending,
		})
		return nil
	})

	return entries, err
}

func (u *Uploader) scanLocalPathsForTask(task gcfg.UploadTask, targetPaths []string) ([]FileEntry, error) {
	absRoot, err := filepath.Abs(task.LocalPath)
	if err != nil {
		return nil, err
	}
	includeExts := uploadExtSet(task.IncludeExts)
	excludeExts := uploadExtSet(task.ExcludeExts)
	excludeDirs := newUploadDirFilter(task.ExcludeDirs)

	seen := make(map[string]struct{}, len(targetPaths))
	var entries []FileEntry

	addFile := func(absFile string, info os.FileInfo) {
		if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return
		}
		if isIgnoredUploadFile(absFile) {
			return
		}
		if !matchesUploadExtFilter(absFile, includeExts, excludeExts) {
			return
		}
		if _, exists := seen[absFile]; exists {
			return
		}
		relPath, relErr := filepath.Rel(absRoot, absFile)
		if relErr != nil || relPath == "." || strings.HasPrefix(relPath, "..") || filepath.IsAbs(relPath) {
			return
		}
		if excludeDirs.matchesRel(relPath, false) {
			return
		}
		seen[absFile] = struct{}{}
		entries = append(entries, FileEntry{
			RelPath: relPath,
			AbsPath: absFile,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Status:  StatusPending,
		})
	}

	for _, rawPath := range targetPaths {
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			continue
		}
		absPath, absErr := filepath.Abs(trimmed)
		if absErr != nil {
			continue
		}
		if absPath != absRoot && !isSubPath(absRoot, absPath) {
			continue
		}
		info, statErr := os.Lstat(absPath)
		if statErr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			if absPath != absRoot && excludeDirs.matchesAbs(absRoot, absPath, true) {
				continue
			}
			_ = filepath.Walk(absPath, func(walkPath string, walkInfo os.FileInfo, walkErr error) error {
				if walkErr != nil || walkInfo == nil {
					return nil
				}
				if walkInfo.Mode()&os.ModeSymlink != 0 {
					return nil
				}
				if walkInfo.IsDir() {
					if walkPath != absRoot && excludeDirs.matchesAbs(absRoot, walkPath, true) {
						return filepath.SkipDir
					}
					return nil
				}
				addFile(walkPath, walkInfo)
				return nil
			})
			continue
		}
		addFile(absPath, info)
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].RelPath < entries[j].RelPath
	})
	return entries, nil
}

func (u *Uploader) cleanupLocalFileAfterUpload(task gcfg.UploadTask, lf FileEntry) {
	if !task.DeleteAfterUpload || strings.TrimSpace(lf.AbsPath) == "" || strings.TrimSpace(task.LocalPath) == "" {
		return
	}
	absRoot, err := filepath.Abs(task.LocalPath)
	if err != nil {
		return
	}
	absFile, err := filepath.Abs(lf.AbsPath)
	if err != nil {
		return
	}
	if !isSubPath(absRoot, absFile) {
		return
	}

	if err := os.Remove(absFile); err != nil {
		if !os.IsNotExist(err) && u.logger != nil {
			u.logger.Warnf("[%s] 上传完成后清理本地文件失败 %s: %v", task.Name, lf.RelPath, err)
		}
		return
	}
	if u.logger != nil {
		u.logger.Infof("[%s] 上传完成后已清理本地文件: %s", task.Name, lf.RelPath)
	}

	for cur := filepath.Dir(absFile); isSubPath(absRoot, cur); cur = filepath.Dir(cur) {
		dirEntries, readErr := os.ReadDir(cur)
		if readErr != nil || len(dirEntries) > 0 {
			break
		}
		if rmErr := os.Remove(cur); rmErr != nil {
			break
		}
	}
}

func expectedStrmAlreadyExists(cfg *gcfg.Config, strmTask gcfg.StrmTask, remotePath string) bool {
	mode := strings.ToLower(strings.TrimSpace(strmTask.Mode))
	if mode != "" && mode != "skip" {
		return false
	}
	cleanRoot := normalizeRemotePath(strmTask.Path)
	if cleanRoot == "" {
		return false
	}
	outputDir := strmTask.OutputDir
	if outputDir == "" && cfg != nil {
		outputDir = cfg.Strm.OutputDir
	}
	if outputDir == "" {
		return false
	}
	relStrm, err := strmpath.ExpectedStrmRelPath(remotePath, cleanRoot, strmTask.StripPrefix)
	if err != nil || relStrm == "" {
		return false
	}
	_, err = os.Stat(filepath.Join(outputDir, filepath.FromSlash(relStrm)))
	return err == nil
}
