package organizer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

var errOrganizerDirNotFound = errors.New("directory not found")

type organizerPathCache struct {
	drv           organizerRemoteDriver
	filesByPath   map[string]*vfs.File
	childrenByDir map[string]map[string]*vfs.File
	dirIDs        map[string]string
	listedDirs    map[string]bool
	dirErrors     map[string]error
}

func newOrganizerPathCache(drv organizerRemoteDriver) *organizerPathCache {
	root := &vfs.File{ID: "0", IsDirFlag: 1, Name: "/"}
	cache := &organizerPathCache{
		drv:           drv,
		filesByPath:   make(map[string]*vfs.File),
		childrenByDir: make(map[string]map[string]*vfs.File),
		dirIDs:        make(map[string]string),
		listedDirs:    make(map[string]bool),
		dirErrors:     make(map[string]error),
	}
	cache.cacheFile("", root)
	return cache
}

func (c *organizerPathCache) getFile(path string) *vfs.File {
	if c == nil {
		return nil
	}
	return c.filesByPath[cleanRemotePath(path)]
}

func (c *organizerPathCache) cacheFile(path string, file *vfs.File) {
	if c == nil || file == nil {
		return
	}
	clean := cleanRemotePath(path)
	cp := *file
	cp.Path = clean
	c.filesByPath[clean] = &cp
	if clean != "" {
		parent := remoteDir(clean)
		bucket := c.childrenByDir[parent]
		if bucket == nil {
			bucket = make(map[string]*vfs.File)
			c.childrenByDir[parent] = bucket
		}
		bucket[clean] = &cp
	}
	if cp.IsDir() && cp.ID != "" {
		c.dirIDs[clean] = cp.ID
	}
}

func (c *organizerPathCache) resolveFile(ctx context.Context, path string) (*vfs.File, error) {
	clean := cleanRemotePath(path)
	if file := c.getFile(clean); file != nil && file.ID != "" {
		return file, nil
	}
	parent := remoteDir(clean)
	if err := c.ensureListed(ctx, parent); err != nil {
		return nil, err
	}
	file := c.getFile(clean)
	if file == nil || file.ID == "" {
		return nil, fmt.Errorf("file not found: %s", clean)
	}
	return file, nil
}

func (c *organizerPathCache) existingFile(ctx context.Context, path string) (*vfs.File, error) {
	clean := cleanRemotePath(path)
	if file := c.getFile(clean); file != nil && file.ID != "" {
		return file, nil
	}
	parent := remoteDir(clean)
	if err := c.ensureListed(ctx, parent); err != nil {
		if errors.Is(err, errOrganizerDirNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return c.getFile(clean), nil
}

type organizerDirResolver interface {
	GetDirByPath(ctx context.Context, path string) (*vfs.File, error)
}

type organizerPathResolver interface {
	GetFileByPath(ctx context.Context, path string) (*vfs.File, error)
}

func (c *organizerPathCache) resolveDirDirect(ctx context.Context, clean string) (*vfs.File, error) {
	if resolver, ok := c.drv.(organizerDirResolver); ok {
		return resolver.GetDirByPath(ctx, clean)
	}
	if resolver, ok := c.drv.(organizerPathResolver); ok {
		return resolver.GetFileByPath(ctx, clean)
	}
	return nil, nil
}

func (c *organizerPathCache) preloadTree(rootPath string, entries []vfs.File) {
	if c == nil {
		return
	}
	cleanRoot := cleanRemotePath(rootPath)
	if cleanRoot != "" {
		c.listedDirs[cleanRoot] = true
	}
	for i := range entries {
		entry := entries[i]
		p := cleanRemotePath(entry.Path)
		if p == "" {
			continue
		}
		c.cacheFile(p, &entry)
		if entry.IsDir() {
			c.listedDirs[p] = true
		}
	}
}

func (c *organizerPathCache) cachedDirectChildren(dirPath string) ([]vfs.File, bool) {
	clean := cleanRemotePath(dirPath)
	if !c.listedDirs[clean] {
		return nil, false
	}
	bucket := c.childrenByDir[clean]
	if len(bucket) == 0 {
		return nil, true
	}
	children := make([]vfs.File, 0, len(bucket))
	for _, f := range bucket {
		if f != nil {
			children = append(children, *f)
		}
	}
	return children, true
}

func (c *organizerPathCache) ensureDir(ctx context.Context, path string) (*vfs.File, error) {
	clean := cleanRemotePath(path)
	if clean == "" {
		if root := c.getFile(""); root != nil {
			return root, nil
		}
		return &vfs.File{ID: "0", IsDirFlag: 1, Name: "/"}, nil
	}
	if file := c.getFile(clean); file != nil && file.ID != "" {
		if !file.IsDir() {
			return nil, fmt.Errorf("路径已存在但不是目录: %s", clean)
		}
		return file, nil
	}

	// 若父目录尚未列举缓存，优先用 GetDirByPath（115 底层仅发 1 次 files/getid，避免未命中 4 连击）直达已存在深层目录。
	parentDir := remoteDir(clean)
	if !c.listedDirs[parentDir] {
		if existing, err := c.resolveDirDirect(ctx, clean); err == nil && existing != nil && existing.ID != "" {
			if !existing.IsDir() {
				return nil, fmt.Errorf("路径已存在但不是目录: %s", clean)
			}
			c.cacheFile(clean, existing)
			return c.getFile(clean), nil
		}
		// 目标目录不存在时，若父目录本身未缓存，尝试 1 次定位父目录避免从根逐级 ListFiles。
		if parentDir != "" && c.getFile(parentDir) == nil {
			if parentFile, err := c.resolveDirDirect(ctx, parentDir); err == nil && parentFile != nil && parentFile.ID != "" && parentFile.IsDir() {
				c.cacheFile(parentDir, parentFile)
			}
		}
	}

	parts := strings.Split(clean, "/")
	currentPath := ""
	parentID := "0"
	var current *vfs.File
	startIdx := 0
	for i := len(parts); i >= 1; i-- {
		prefix := strings.Join(parts[:i], "/")
		if existing := c.getFile(prefix); existing != nil && existing.ID != "" {
			if !existing.IsDir() {
				return nil, fmt.Errorf("路径已存在但不是目录: %s", prefix)
			}
			currentPath = prefix
			parentID = existing.ID
			current = existing
			startIdx = i
			break
		}
	}
	for _, part := range parts[startIdx:] {
		nextPath := joinRemotePath(currentPath, part)
		if existing := c.getFile(nextPath); existing != nil && existing.ID != "" {
			if !existing.IsDir() {
				return nil, fmt.Errorf("路径已存在但不是目录: %s", nextPath)
			}
			parentID = existing.ID
			current = existing
			currentPath = nextPath
			continue
		}

		if err := c.ensureListed(ctx, currentPath); err != nil {
			return nil, err
		}
		if existing := c.getFile(nextPath); existing != nil && existing.ID != "" {
			if !existing.IsDir() {
				return nil, fmt.Errorf("路径已存在但不是目录: %s", nextPath)
			}
			parentID = existing.ID
			current = existing
			currentPath = nextPath
			continue
		}

		created, err := c.drv.MakeDir(ctx, parentID, part)
		if err != nil {
			return nil, err
		}
		c.cacheFile(nextPath, created)
		parentID = created.ID
		current = c.getFile(nextPath)
		currentPath = nextPath
	}
	return current, nil
}

func (c *organizerPathCache) prepareTVRootMerge(ctx context.Context, sourceRoot, categoryPath string) (*vfs.File, []vfs.File, bool, error) {
	targetPath := sourcePath(categoryPath, filepath.Base(cleanRemotePath(sourceRoot)))
	if err := c.ensureListed(ctx, categoryPath); err != nil {
		return nil, nil, false, err
	}
	target := c.getFile(targetPath)
	if target == nil || target.ID == "" {
		return nil, nil, false, nil
	}
	if !target.IsDir() {
		return nil, nil, false, fmt.Errorf("目标路径已存在但不是目录: %s", targetPath)
	}
	source, err := c.resolveFile(ctx, sourceRoot)
	if err != nil {
		return nil, nil, false, err
	}
	if source.ID == target.ID {
		return nil, nil, false, nil
	}
	if cached, ok := c.cachedDirectChildren(sourceRoot); ok {
		if len(cached) == 0 {
			return nil, nil, false, nil
		}
		return target, cached, true, nil
	}
	children, err := c.drv.ListFiles(ctx, source.ID)
	if err != nil {
		return nil, nil, false, err
	}
	if len(children) == 0 {
		return nil, nil, false, nil
	}
	return target, children, true, nil
}

func (c *organizerPathCache) ensureListed(ctx context.Context, path string) error {
	clean := cleanRemotePath(path)
	if c.listedDirs[clean] {
		return nil
	}
	if err := c.dirErrors[clean]; err != nil {
		return err
	}
	dirID, err := c.ensureDirID(ctx, clean)
	if err != nil {
		c.dirErrors[clean] = err
		return err
	}
	files, err := c.drv.ListFiles(ctx, dirID)
	if err != nil {
		c.dirErrors[clean] = err
		return err
	}
	for _, file := range files {
		childPath := joinRemotePath(clean, file.Name)
		c.cacheFile(childPath, &file)
	}
	c.listedDirs[clean] = true
	return nil
}

func (c *organizerPathCache) ensureDirID(ctx context.Context, path string) (string, error) {
	clean := cleanRemotePath(path)
	if id, ok := c.dirIDs[clean]; ok && id != "" {
		return id, nil
	}
	if clean == "" {
		return "0", nil
	}
	if existing, err := c.resolveDirDirect(ctx, clean); err == nil && existing != nil && existing.ID != "" {
		if !existing.IsDir() {
			return "", fmt.Errorf("路径已存在但不是目录: %s", clean)
		}
		c.cacheFile(clean, existing)
		return existing.ID, nil
	}
	parent := remoteDir(clean)
	if err := c.ensureListed(ctx, parent); err != nil {
		return "", err
	}
	file := c.getFile(clean)
	if file == nil || file.ID == "" {
		return "", fmt.Errorf("%w: %s", errOrganizerDirNotFound, clean)
	}
	if !file.IsDir() {
		return "", fmt.Errorf("路径已存在但不是目录: %s", clean)
	}
	c.dirIDs[clean] = file.ID
	return file.ID, nil
}

func (c *organizerPathCache) moveCachedPath(oldPath, newPath string, file *vfs.File) {
	if c == nil || file == nil {
		return
	}
	oldClean := cleanRemotePath(oldPath)
	newClean := cleanRemotePath(newPath)
	delete(c.filesByPath, oldClean)
	delete(c.dirIDs, oldClean)
	delete(c.dirErrors, oldClean)
	delete(c.dirErrors, newClean)
	delete(c.dirErrors, remoteDir(newClean))
	if oldClean != "" {
		if parentBucket := c.childrenByDir[remoteDir(oldClean)]; parentBucket != nil {
			delete(parentBucket, oldClean)
		}
		prefix := oldClean + "/"
		for k := range c.dirErrors {
			if strings.HasPrefix(k, prefix) {
				delete(c.dirErrors, k)
			}
		}
	}
	if newClean != "" {
		newPrefix := newClean + "/"
		for k := range c.dirErrors {
			if strings.HasPrefix(k, newPrefix) {
				delete(c.dirErrors, k)
			}
		}
	}
	if strings.HasPrefix(file.ID, "/") {
		slashNew := "/" + newClean
		if newClean == "" {
			slashNew = "/"
		}
		file.ID = slashNew
		file.PickCode = slashNew
		parent := remoteDir(newClean)
		if parent == "" {
			file.CID = "/"
		} else {
			file.CID = "/" + parent
		}
		if oldClean != "" && oldClean != newClean {
			prefix := oldClean + "/"
			for k := range c.filesByPath {
				if strings.HasPrefix(k, prefix) {
					delete(c.filesByPath, k)
				}
			}
			for k := range c.dirIDs {
				if strings.HasPrefix(k, prefix) {
					delete(c.dirIDs, k)
				}
			}
			delete(c.childrenByDir, oldClean)
			for k := range c.childrenByDir {
				if strings.HasPrefix(k, prefix) {
					delete(c.childrenByDir, k)
				}
			}
			delete(c.listedDirs, oldClean)
			for k := range c.listedDirs {
				if strings.HasPrefix(k, prefix) {
					delete(c.listedDirs, k)
				}
			}
		}
	} else if file.IsDir() && oldClean != "" && oldClean != newClean {
		// For ID-based drivers (e.g. 115), child IDs remain valid when a directory moves;
		// relocate cached descendants and listedDirs from oldClean/... to newClean/... to avoid extra ListFiles RPCs.
		prefix := oldClean + "/"
		var movedFiles []*vfs.File
		var movedPaths []string
		for k, f := range c.filesByPath {
			if strings.HasPrefix(k, prefix) {
				movedPaths = append(movedPaths, newClean+"/"+strings.TrimPrefix(k, prefix))
				movedFiles = append(movedFiles, f)
				delete(c.filesByPath, k)
			}
		}
		for k := range c.dirIDs {
			if strings.HasPrefix(k, prefix) {
				delete(c.dirIDs, k)
			}
		}
		delete(c.childrenByDir, oldClean)
		for k := range c.childrenByDir {
			if strings.HasPrefix(k, prefix) {
				delete(c.childrenByDir, k)
			}
		}
		wasListed := c.listedDirs[oldClean]
		delete(c.listedDirs, oldClean)
		var movedListed []string
		for k := range c.listedDirs {
			if strings.HasPrefix(k, prefix) {
				movedListed = append(movedListed, newClean+"/"+strings.TrimPrefix(k, prefix))
				delete(c.listedDirs, k)
			}
		}
		if wasListed {
			c.listedDirs[newClean] = true
		}
		for _, k := range movedListed {
			c.listedDirs[k] = true
		}
		for i, f := range movedFiles {
			c.cacheFile(movedPaths[i], f)
		}
	}
	c.cacheFile(newClean, file)
}

func (c *organizerPathCache) deletePath(path string) {
	if c == nil {
		return
	}
	clean := cleanRemotePath(path)
	delete(c.filesByPath, clean)
	delete(c.dirIDs, clean)
	delete(c.listedDirs, clean)
	delete(c.dirErrors, clean)
	if clean != "" {
		if parentBucket := c.childrenByDir[remoteDir(clean)]; parentBucket != nil {
			delete(parentBucket, clean)
		}
		delete(c.childrenByDir, clean)
		prefix := clean + "/"
		for k := range c.filesByPath {
			if strings.HasPrefix(k, prefix) {
				delete(c.filesByPath, k)
			}
		}
		for k := range c.dirIDs {
			if strings.HasPrefix(k, prefix) {
				delete(c.dirIDs, k)
			}
		}
		for k := range c.childrenByDir {
			if strings.HasPrefix(k, prefix) {
				delete(c.childrenByDir, k)
			}
		}
		for k := range c.listedDirs {
			if strings.HasPrefix(k, prefix) {
				delete(c.listedDirs, k)
			}
		}
		for k := range c.dirErrors {
			if strings.HasPrefix(k, prefix) {
				delete(c.dirErrors, k)
			}
		}
	}
}
