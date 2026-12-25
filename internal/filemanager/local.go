package filemanager

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
)

type Root struct {
	Name string `json:"name"`
	Path string `json:"-"`
}

type Entry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	IsDir      bool   `json:"is_dir"`
	Size       int64  `json:"size"`
	ModifiedAt int64  `json:"modified_at"`
}

type LocalService struct {
	roots map[string]string
}

func NewLocalService(roots []Root) (*LocalService, error) {
	service := &LocalService{roots: make(map[string]string, len(roots))}
	for _, root := range roots {
		name := strings.TrimSpace(root.Name)
		if name == "" {
			return nil, fmt.Errorf("本地目录名称不能为空")
		}
		abs, err := filepath.Abs(root.Path)
		if err != nil {
			return nil, fmt.Errorf("解析本地目录 %s 失败: %w", name, err)
		}
		service.roots[name] = filepath.Clean(abs)
	}
	return service, nil
}

func (s *LocalService) Roots() []Root {
	roots := make([]Root, 0, len(s.roots))
	for name, path := range s.roots {
		roots = append(roots, Root{Name: name, Path: path})
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].Name < roots[j].Name })
	return roots
}

func (s *LocalService) List(rootName, relativePath, query string) ([]Entry, error) {
	dir, root, err := s.resolve(rootName, relativePath, false)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("当前路径不是目录")
	}
	children, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	entries := make([]Entry, 0, len(children))
	for _, child := range children {
		if query != "" && !strings.Contains(strings.ToLower(child.Name()), query) {
			continue
		}
		childInfo, err := child.Info()
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(root, filepath.Join(dir, child.Name()))
		if err != nil {
			continue
		}
		entries = append(entries, Entry{
			Name:       child.Name(),
			Path:       filepath.ToSlash(rel),
			IsDir:      child.IsDir(),
			Size:       childInfo.Size(),
			ModifiedAt: childInfo.ModTime().Unix(),
		})
	}
	sortEntries(entries)
	return entries, nil
}

func (s *LocalService) MakeDir(rootName, relativePath, name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	parent, _, err := s.resolve(rootName, relativePath, false)
	if err != nil {
		return err
	}
	return os.Mkdir(filepath.Join(parent, name), 0o755)
}

func (s *LocalService) Rename(rootName, relativePath, newName string) error {
	if err := validateName(newName); err != nil {
		return err
	}
	src, _, err := s.resolveItem(rootName, relativePath)
	if err != nil {
		return err
	}
	dst := filepath.Join(filepath.Dir(src), newName)
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("目标已存在")
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(src, dst)
}

func (s *LocalService) Delete(rootName string, paths []string) error {
	for _, path := range paths {
		target, _, err := s.resolveItem(rootName, path)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(target); err != nil {
			return err
		}
	}
	return nil
}

func (s *LocalService) Copy(rootName string, paths []string, destination string) error {
	dst, _, err := s.resolve(rootName, destination, false)
	if err != nil {
		return err
	}
	if err := requireDir(dst); err != nil {
		return err
	}
	for _, path := range paths {
		src, _, err := s.resolveItem(rootName, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.Base(src))
		if err := validateTransferTarget(src, target); err != nil {
			return err
		}
		if err := copyPath(src, target); err != nil {
			return err
		}
	}
	return nil
}

func (s *LocalService) Move(rootName string, paths []string, destination string) error {
	dst, _, err := s.resolve(rootName, destination, false)
	if err != nil {
		return err
	}
	if err := requireDir(dst); err != nil {
		return err
	}
	for _, path := range paths {
		src, _, err := s.resolveItem(rootName, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.Base(src))
		if err := validateTransferTarget(src, target); err != nil {
			return err
		}
		if err := os.Rename(src, target); err != nil {
			if !errors.Is(err, syscall.EXDEV) {
				return err
			}
			if err := copyPath(src, target); err != nil {
				return err
			}
			if err := os.RemoveAll(src); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *LocalService) ResolveDir(rootName, relativePath string) (string, error) {
	dir, _, err := s.resolve(rootName, relativePath, false)
	if err != nil {
		return "", err
	}
	if err := requireDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func (s *LocalService) ResolveItemPath(rootName, relativePath string) (string, error) {
	path, _, err := s.resolveItem(rootName, relativePath)
	return path, err
}

func (s *LocalService) resolveItem(rootName, relativePath string) (string, string, error) {
	if strings.TrimSpace(relativePath) == "" || relativePath == "." {
		return "", "", fmt.Errorf("不能操作根目录")
	}
	return s.resolve(rootName, relativePath, false)
}

func (s *LocalService) resolve(rootName, relativePath string, allowMissing bool) (string, string, error) {
	root, ok := s.roots[rootName]
	if !ok {
		return "", "", fmt.Errorf("未知的本地目录: %s", rootName)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", err
	}
	clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(relativePath)))
	if clean == "." {
		clean = ""
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("路径超出允许范围")
	}
	target := filepath.Join(root, clean)
	check := target
	if allowMissing {
		check = filepath.Dir(target)
	}
	resolved, err := filepath.EvalSymlinks(check)
	if err != nil {
		return "", "", err
	}
	inside, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("路径超出允许范围")
	}
	return target, root, nil
}

func validateName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("名称无效")
	}
	return nil
}

func requireDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("目标路径不是目录")
	}
	return nil
}

func validateTransferTarget(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("目标已存在")
	} else if !os.IsNotExist(err) {
		return err
	}
	rel, err := filepath.Rel(src, dst)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("不能移动或复制到自身内部")
	}
	return nil
}

func sortEntries(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

func copyPath(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("不支持复制软链接")
	}
	if info.IsDir() {
		if err := os.Mkdir(dst, info.Mode().Perm()); err != nil {
			return err
		}
		return filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if path == src {
				return nil
			}
			rel, _ := filepath.Rel(src, path)
			target := filepath.Join(dst, rel)
			entryInfo, err := entry.Info()
			if err != nil {
				return err
			}
			if entryInfo.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("不支持复制软链接")
			}
			if entry.IsDir() {
				return os.Mkdir(target, entryInfo.Mode().Perm())
			}
			return copyFile(path, target, entryInfo.Mode().Perm(), false)
		})
	}
	return copyFile(src, dst, info.Mode().Perm(), true)
}

var fileCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 512*1024)
		return &buf
	},
}

func copyFile(src, dst string, mode fs.FileMode, syncFile bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	bufPtr := fileCopyBufPool.Get().(*[]byte)
	_, copyErr := io.CopyBuffer(out, in, *bufPtr)
	fileCopyBufPool.Put(bufPtr)
	if copyErr != nil {
		return copyErr
	}
	if syncFile {
		return out.Sync()
	}
	return nil
}
