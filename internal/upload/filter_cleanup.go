package upload

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/strmpath"
)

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
	return u.scanLocalFilesWithFilter(task.LocalPath, uploadExtSet(task.IncludeExts), uploadExtSet(task.ExcludeExts))
}

func (u *Uploader) scanLocalFilesWithFilter(localPath string, includeExts, excludeExts map[string]struct{}) ([]FileEntry, error) {
	var entries []FileEntry

	err := filepath.Walk(localPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if isIgnoredUploadFile(path) {
			return nil
		}
		if !matchesUploadExtFilter(path, includeExts, excludeExts) {
			return nil
		}

		relPath, err := filepath.Rel(localPath, path)
		if err != nil {
			return err
		}

		entries = append(entries, FileEntry{
			RelPath: relPath,
			AbsPath: path,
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
			_ = filepath.Walk(absPath, func(walkPath string, walkInfo os.FileInfo, walkErr error) error {
				if walkErr != nil || walkInfo == nil {
					return nil
				}
				if walkInfo.Mode()&os.ModeSymlink != 0 || walkInfo.IsDir() {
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
