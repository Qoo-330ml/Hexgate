package upload

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/ed2k"
	"github.com/Qoo-330ml/Hexgate/pkg/strmpath"
)

type UploadDriver interface {
	ListFiles(ctx context.Context, dirID string) ([]vfs.File, error)
	MakeDir(ctx context.Context, parentID, dirName string) (*vfs.File, error)
	UploadFile(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, error)
	TryRapidUpload(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, bool, error)
	Delete(ctx context.Context, fileIDs ...string) error
	LoginCheck() error
}

type uploadWithoutPickCodeDriver interface {
	UploadFileWithoutPickCode(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, error)
}

type rapidUploadWithHashDriver interface {
	TryRapidUploadWithHash(ctx context.Context, dirID, localPath, sha1Hex string) (*vfs.UploadResult, bool, error)
}

type uploadWithHashDriver interface {
	UploadFileWithHash(ctx context.Context, dirID, localPath, sha1Hex string, resolvePickCode bool) (*vfs.UploadResult, error)
}

type uploadStrmGenerateDriver interface {
	UploadDriver
	GetFileByPath(ctx context.Context, path string) (*vfs.File, error)
	ExportDirTree(ctx context.Context, dirID string, timeout time.Duration) ([]string, error)
	ExportDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]vfs.File, error)
}

type rapidUploadCapability interface {
	SupportsRapidUpload() bool
}

type uploadDriverStorageMeta interface {
	Kind() vfs.Kind
	GetAccountName() string
}

type FileStatus string

const (
	StatusPending   FileStatus = "pending"
	StatusUploading FileStatus = "uploading"
	StatusSkipped   FileStatus = "skipped"
	StatusUploaded  FileStatus = "uploaded"
	StatusFailed    FileStatus = "failed"
	StatusCanceled  FileStatus = "canceled"
)

var rapidUploadCooldowns = []time.Duration{
	30 * time.Minute,
	90 * time.Minute,
}

const uploadFileInterval = time.Second
const normalUploadStrmFullGenerationThreshold = 2
const uploadManifestFileName = ".hexgate-upload-cache.json"
const maxUploadLogFileDetails = 50
const (
	manifestFlushBatchSize = 20
	manifestFlushInterval  = 15 * time.Second
	hashCopyBufferSize     = 256 * 1024
)

func shouldPaceUploadDriver(d UploadDriver) bool {
	if meta, ok := d.(uploadDriverStorageMeta); ok && meta != nil {
		kind := meta.Kind()
		if kind != "" && kind != vfs.Kind115 {
			return false
		}
	}
	return true
}

var hashCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, hashCopyBufferSize)
		return &buf
	},
}

type FileEntry struct {
	RelPath    string     `json:"rel_path"`
	AbsPath    string     `json:"abs_path"`
	Size       int64      `json:"size"`
	ModTime    time.Time  `json:"mod_time"`
	LocalSHA1  string     `json:"local_sha1"`
	RemoteSHA1 string     `json:"remote_sha1"`
	Status     FileStatus `json:"status"`
	Message    string     `json:"message"`
}

type indexedFile struct {
	Index int
	File  FileEntry
}

type uploadStrmCandidate struct {
	RelPath     string
	RemotePath  string
	TargetDirID string
	FileName    string
	PickCode    string
}

type deferredRapidUpload struct {
	FileIndex   int
	File        FileEntry
	TargetDirID string
	LocalSHA1   string
	LocalED2K   string
	NextRound   int
	RetryAt     time.Time
}

type uploadManifest struct {
	Version     int                            `json:"version"`
	Entries     map[string]uploadManifestEntry `json:"entries"`
	dirty       bool                           `json:"-"`
	dirtyCount  int                            `json:"-"`
	lastSavedAt time.Time                      `json:"-"`
}

type uploadManifestEntry struct {
	TaskName        string `json:"task_name"`
	DriverName      string `json:"driver_name,omitempty"`
	RemotePath      string `json:"remote_path"`
	RelPath         string `json:"rel_path"`
	FileSize        int64  `json:"file_size"`
	ModTimeUnixNano int64  `json:"mod_time_unix_nano"`
	SHA1            string `json:"sha1"`
	ED2K            string `json:"ed2k,omitempty"`
	PickCode        string `json:"pick_code,omitempty"`
	Status          string `json:"status"`
	UpdatedAt       string `json:"updated_at"`
}

type TaskProgress struct {
	TaskName  string      `json:"task_name"`
	Running   bool        `json:"running"`
	Total     int         `json:"total"`
	Completed int         `json:"completed"`
	Skipped   int         `json:"skipped"`
	Failed    int         `json:"failed"`
	Files     []FileEntry `json:"files"`
	StartTime *time.Time  `json:"start_time"`
	EndTime   *time.Time  `json:"end_time"`
}

type runningTaskInbox struct {
	paths   []string
	pathSet map[string]struct{}
	notify  chan struct{}
	closed  bool
}

func newRunningTaskInbox() *runningTaskInbox {
	return &runningTaskInbox{
		pathSet: make(map[string]struct{}),
		notify:  make(chan struct{}, 1),
	}
}

type Uploader struct {
	configPath string
	logger     *zap.SugaredLogger
	store      *database.Store

	mu                  sync.Mutex
	manifestMu          sync.Mutex
	running             map[int]context.CancelFunc
	inboxes             map[int]*runningTaskInbox
	progress            map[int]*TaskProgress
	strmRunner          func(ctx context.Context, taskIndex int, remotePaths []string) error
	onUploadDirComplete func(ctx context.Context, driverName, remoteDir string)
}

func (u *Uploader) SetPostUploadHooks(
	strmRunner func(ctx context.Context, taskIndex int, remotePaths []string) error,
	onUploadDirComplete func(ctx context.Context, driverName, remoteDir string),
) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.strmRunner = strmRunner
	u.onUploadDirComplete = onUploadDirComplete
}

type remotePathIndex struct {
	dirIDCache    map[string]string
	childrenCache map[string]map[string]*vfs.File
	checkedDirs   map[string]bool
}

func newRemotePathIndex(rootPath, rootDirID string) *remotePathIndex {
	idx := &remotePathIndex{
		dirIDCache:    make(map[string]string),
		childrenCache: make(map[string]map[string]*vfs.File),
		checkedDirs:   make(map[string]bool),
	}
	idx.cacheDirID(rootPath, rootDirID)
	return idx
}

func normalizeRemotePath(path string) string {
	clean := strings.Trim(filepath.Clean(strings.TrimSpace(path)), "/")
	if clean == "." {
		return ""
	}
	return clean
}

func (i *remotePathIndex) cacheDirID(path, dirID string) {
	path = normalizeRemotePath(path)
	i.dirIDCache[path] = dirID
}

func (i *remotePathIndex) getDirID(path string) (string, bool) {
	path = normalizeRemotePath(path)
	dirID, ok := i.dirIDCache[path]
	return dirID, ok
}

func (i *remotePathIndex) markChecked(path string) {
	i.checkedDirs[normalizeRemotePath(path)] = true
}

func (i *remotePathIndex) isChecked(path string) bool {
	return i.checkedDirs[normalizeRemotePath(path)]
}

func NewUploader(configPath string, logger *zap.SugaredLogger) *Uploader {
	return &Uploader{
		configPath: configPath,
		logger:     logger,
		running:    make(map[int]context.CancelFunc),
		inboxes:    make(map[int]*runningTaskInbox),
		progress:   make(map[int]*TaskProgress),
	}
}

func (u *Uploader) enqueueRunningTaskPathsLocked(taskIndex int, paths []string) bool {
	if len(paths) == 0 || u.inboxes == nil {
		return false
	}
	inbox := u.inboxes[taskIndex]
	if inbox == nil || inbox.closed {
		return false
	}
	added := false
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if _, exists := inbox.pathSet[p]; exists {
			continue
		}
		inbox.pathSet[p] = struct{}{}
		inbox.paths = append(inbox.paths, p)
		added = true
	}
	if added {
		select {
		case inbox.notify <- struct{}{}:
		default:
		}
	}
	return true
}

func (u *Uploader) drainRunningTaskInbox(inbox *runningTaskInbox) []string {
	if inbox == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(inbox.paths) == 0 {
		return nil
	}
	out := inbox.paths
	inbox.paths = nil
	clear(inbox.pathSet)
	return out
}

func (u *Uploader) tryFinalizeTaskInbox(taskIndex int, inbox *runningTaskInbox) []string {
	if inbox == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(inbox.paths) > 0 {
		out := inbox.paths
		inbox.paths = nil
		clear(inbox.pathSet)
		return out
	}
	inbox.closed = true
	if u.inboxes != nil && u.inboxes[taskIndex] == inbox {
		delete(u.inboxes, taskIndex)
	}
	return nil
}

func (u *Uploader) SetStore(store *database.Store) {
	u.store = store
}

func (u *Uploader) reloadConfig() (*gcfg.Config, error) {
	return gcfg.Load(u.configPath)
}

func (u *Uploader) getDriverForTask(taskIndex int) (UploadDriver, error) {
	cfg, err := u.reloadConfig()
	if err != nil {
		return nil, fmt.Errorf("加载配置失败: %w", err)
	}

	var requested string
	if taskIndex >= 0 && taskIndex < len(cfg.Upload.Tasks) {
		task := cfg.Upload.Tasks[taskIndex]
		requested = strings.TrimSpace(task.DriverName)
		if requested == "" {
			requested = strings.TrimSpace(task.CookieName)
		}
	}

	activeCookies := cfg.ActiveCookies()
	activeOpenAccounts := cfg.ActiveOpen115Accounts()

	buildCookieDriver := func(active gcfg.CookieEntry) (UploadDriver, error) {
		dd, err := dualdriver.NewCookie115DualDriver(active.Name, active.Cookie, cfg.Cookies.QPS, "")
		if err != nil {
			return nil, err
		}
		if err := dd.LoginCheck(); err != nil {
			return nil, fmt.Errorf("115 登录失败: %w", err)
		}
		return dd, nil
	}

	buildStorageDriver := func(storage gcfg.PluginInstance) (UploadDriver, error) {
		dd, err := dualdriver.NewPluginInstanceDualDriver(storage)
		if err != nil {
			return nil, fmt.Errorf("初始化网盘存储失败 [%s]: %w", storage.Name, err)
		}
		if err := dd.LoginCheck(); err != nil {
			return nil, fmt.Errorf("网盘存储连接检查失败 [%s]: %w", storage.Name, err)
		}
		return dd, nil
	}

	if requested != "" {
		if storage := cfg.FindStoragePluginByName(requested); storage != nil && strings.EqualFold(strings.TrimSpace(storage.Name), requested) {
			return buildStorageDriver(*storage)
		}
		for _, active := range activeCookies {
			if strings.EqualFold(strings.TrimSpace(active.Name), requested) {
				return buildCookieDriver(active)
			}
		}
		if acc := cfg.FindLogicalMain115Account(requested); acc != nil {
			return buildCookieDriver(acc.Entry)
		}
		for _, openAcc := range activeOpenAccounts {
			if strings.EqualFold(strings.TrimSpace(openAcc.Name), requested) {
				return nil, fmt.Errorf("115 开放平台账号「%s」暂不支持文件上传，请改用 115 Cookie 账号或 WebDAV/OpenList 网盘存储", openAcc.Name)
			}
		}
		return nil, fmt.Errorf("上传任务指定的网盘驱动不可用: %s", requested)
	}

	// 当前 Open115 插件实例尚未实现 VFS 写/上传接口（CapUploadStream/CapVFSWrite），
	// 不将其混入自动轮询上传池，避免随机抽中后在深层报 ErrCodeUnsupported。
	if len(activeCookies) == 0 {
		if storage := cfg.FirstActiveStoragePlugin(); storage != nil {
			return buildStorageDriver(*storage)
		}
		if len(activeOpenAccounts) > 0 {
			return nil, fmt.Errorf("当前仅配置了 115 开放平台（Open115）账号，暂不支持文件上传，请配置 115 Cookie 账号或 WebDAV/OpenList 网盘存储")
		}
		return nil, fmt.Errorf("没有可用的 115 账号或 WebDAV/OpenList 网盘存储")
	}
	driverIndex := taskIndex
	if driverIndex < 0 {
		driverIndex = 0
	}
	driverIndex %= len(activeCookies)

	return buildCookieDriver(activeCookies[driverIndex])
}

type uploadDirResolver interface {
	GetDirByPath(ctx context.Context, path string) (*vfs.File, error)
}

type uploadPathResolver interface {
	GetFileByPath(ctx context.Context, path string) (*vfs.File, error)
}

func resolveUploadDirDirect(ctx context.Context, d UploadDriver, normalized string) (*vfs.File, error) {
	if resolver, ok := d.(uploadDirResolver); ok {
		return resolver.GetDirByPath(ctx, normalized)
	}
	if resolver, ok := d.(uploadPathResolver); ok {
		return resolver.GetFileByPath(ctx, normalized)
	}
	return nil, nil
}

func (u *Uploader) ensureRemoteDir(ctx context.Context, d UploadDriver, idx *remotePathIndex, remotePath string) (string, error) {
	normalized := normalizeRemotePath(remotePath)
	if normalized == "" {
		return "0", nil
	}

	parts := strings.Split(normalized, "/")
	currentPath := ""
	currentDirID := "0"
	startIdx := 0

	if idx != nil {
		if cachedID, ok := idx.getDirID(""); ok {
			currentDirID = cachedID
		}
		for i := len(parts); i >= 1; i-- {
			prefix := strings.Join(parts[:i], "/")
			if cachedID, ok := idx.getDirID(prefix); ok {
				currentPath = prefix
				currentDirID = cachedID
				startIdx = i
				break
			}
		}
	}

	// 若目标目录尚未命中本地索引，优先用 GetDirByPath（115 底层仅发 1 次 files/getid，避免未命中 4 连击）直达。
	// 若当前父目录的子项列表已缓存，直接走本地缓存判断，无需再发 GetDirByPath。
	parentChildrenCached := idx != nil && idx.childrenCache[currentDirID] != nil
	if startIdx < len(parts) && !parentChildrenCached {
		if existing, err := resolveUploadDirDirect(ctx, d, normalized); err == nil && existing != nil && existing.ID != "" && existing.IsDir() {
			if idx != nil {
				idx.cacheDirID(normalized, existing.ID)
			}
			return existing.ID, nil
		} else if err != nil && shouldAbortUploadBatch(err) {
			return "", err
		}
		if startIdx == 0 && len(parts) > 1 {
			parentPath := strings.Join(parts[:len(parts)-1], "/")
			if parentFile, err := resolveUploadDirDirect(ctx, d, parentPath); err == nil && parentFile != nil && parentFile.ID != "" && parentFile.IsDir() {
				currentPath = parentPath
				currentDirID = parentFile.ID
				startIdx = len(parts) - 1
				if idx != nil {
					idx.cacheDirID(parentPath, parentFile.ID)
				}
			} else if err != nil && shouldAbortUploadBatch(err) {
				return "", err
			}
		}
	}

	for _, part := range parts[startIdx:] {
		if part == "" {
			continue
		}

		parentPath := currentPath
		parentDirID := currentDirID
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath += "/" + part
		}

		if idx != nil {
			if cachedID, ok := idx.getDirID(currentPath); ok {
				currentDirID = cachedID
				continue
			}
		}

		found := false
		var foundDirID string
		if idx != nil {
			children, err := u.listRemoteChildren(ctx, d, parentDirID, idx, parentPath)
			if err != nil {
				return "", fmt.Errorf("列出目录失败 (dirID=%s): %w", parentDirID, err)
			}
			if existing, ok := children[part]; ok && existing != nil && existing.IsDir() {
				foundDirID = existing.ID
				found = true
			}
		} else {
			files, err := d.ListFiles(ctx, parentDirID)
			if err != nil {
				return "", fmt.Errorf("列出目录失败 (dirID=%s): %w", parentDirID, err)
			}
			for _, f := range files {
				if f.Name == part && f.IsDir() {
					foundDirID = f.ID
					found = true
					break
				}
			}
		}

		if found {
			currentDirID = foundDirID
			if idx != nil {
				idx.cacheDirID(currentPath, currentDirID)
			}
			continue
		}

		createdFresh := false
		newDir, err := d.MakeDir(ctx, parentDirID, part)
		if err == nil && newDir != nil {
			createdFresh = true
		} else if err != nil {
			if shouldAbortUploadBatch(err) {
				return "", fmt.Errorf("创建目录失败 (%s/%s): %w", parentDirID, part, err)
			}
			// Concurrent creator may have created the directory; re-list to recover.
			if retryFiles, listErr := d.ListFiles(ctx, parentDirID); listErr == nil {
				for _, rf := range retryFiles {
					if rf.Name == part && rf.IsDir() {
						rfCopy := rf
						newDir = &rfCopy
						err = nil
						break
					}
				}
			}
		}
		if err != nil {
			return "", fmt.Errorf("创建目录失败 (%s/%s): %w", parentDirID, part, err)
		}
		currentDirID = newDir.ID
		if idx != nil {
			idx.cacheDirID(currentPath, currentDirID)
			if parentChildren, ok := idx.childrenCache[parentDirID]; ok && parentChildren != nil {
				parentChildren[part] = newDir
			}
			if createdFresh {
				// 新建目录必然为空，预置空子项缓存，避免后续 listRemoteChildren 再发一次 ListFiles。
				idx.childrenCache[currentDirID] = make(map[string]*vfs.File)
			}
		}
		if u.logger != nil {
			u.logger.Infof("创建远程目录: %s (ID=%s)", part, currentDirID)
		}
	}

	return currentDirID, nil
}

func (u *Uploader) resolveRemoteDir(ctx context.Context, d UploadDriver, remotePath string) (string, error) {
	normalized := normalizeRemotePath(remotePath)
	if normalized == "" {
		return "0", nil
	}

	if existing, err := resolveUploadDirDirect(ctx, d, normalized); err == nil && existing != nil && existing.ID != "" {
		if !existing.IsDir() {
			return "", fmt.Errorf("远程路径不是目录: %s", normalized)
		}
		return existing.ID, nil
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || shouldAbortUploadBatch(err) {
		return "", err
	}

	parts := strings.Split(normalized, "/")
	currentDirID := "0"
	currentPath := ""

	for _, part := range parts {
		if part == "" {
			continue
		}
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath += "/" + part
		}

		files, err := d.ListFiles(ctx, currentDirID)
		if err != nil {
			return "", fmt.Errorf("列出远程目录失败 (%s): %w", currentPath, err)
		}

		found := false
		for _, f := range files {
			if f.Name == part {
				if !f.IsDir() {
					return "", fmt.Errorf("远程路径不是目录: %s", currentPath)
				}
				currentDirID = f.ID
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("远程目录不存在: %s", currentPath)
		}
	}

	return currentDirID, nil
}

func (u *Uploader) listRemoteChildren(ctx context.Context, d UploadDriver, dirID string, idx *remotePathIndex, remotePath string) (map[string]*vfs.File, error) {
	if idx != nil {
		if cached, ok := idx.childrenCache[dirID]; ok {
			return cached, nil
		}
	}

	files, err := d.ListFiles(ctx, dirID)
	if err != nil {
		return nil, err
	}
	result := make(map[string]*vfs.File, len(files))
	for i := range files {
		f := &files[i]
		result[f.Name] = f
		if f.IsDir() && idx != nil {
			childPath := remotePath
			if childPath != "" {
				childPath += "/"
			}
			childPath += f.Name
			idx.cacheDirID(childPath, f.ID)
		}
	}
	if idx != nil {
		idx.childrenCache[dirID] = result
	}
	return result, nil
}

func (u *Uploader) buildRemotePathIndex(_ context.Context, _ UploadDriver, rootRemotePath, rootDirID string) (*remotePathIndex, error) {
	// 目标目录与子目录在上传阶段按需通过 ensureRemoteDir / listRemoteChildren 懒加载并缓存，
	// 不再每次上传或单文件重试都触发重型 115 ExportDirTree 全库导出。
	return newRemotePathIndex(rootRemotePath, rootDirID), nil
}

func groupIndexedFilesByDir(files []indexedFile, remoteRoot string) map[string][]indexedFile {
	result := make(map[string][]indexedFile)
	root := normalizeRemotePath(remoteRoot)
	for _, item := range files {
		relDir := normalizeRemotePath(filepath.ToSlash(filepath.Dir(item.File.RelPath)))
		remoteDir := root
		if relDir != "" && relDir != "." {
			if remoteDir != "" {
				remoteDir += "/"
			}
			remoteDir += relDir
		}
		result[remoteDir] = append(result[remoteDir], item)
	}
	return result
}

func sortedRemoteDirs(groups map[string][]indexedFile) []string {
	dirs := make([]string, 0, len(groups))
	for dir := range groups {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs
}

// calcFileSHA1 仅流式计算文件 SHA1，避免在不需要 eD2k 链接的路径上额外执行 MD4 分块哈希。
func (u *Uploader) calcFileSHA1(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	hSHA1 := sha1.New()
	bufPtr := hashCopyBufPool.Get().(*[]byte)
	defer hashCopyBufPool.Put(bufPtr)
	if _, err := io.CopyBuffer(hSHA1, f, *bufPtr); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(hSHA1.Sum(nil))), nil
}

// calcFileHashes computes SHA1 and full eD2k link in a single sequential read pass.
func (u *Uploader) calcFileHashes(path string) (string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	hSHA1 := sha1.New()
	hED2K := ed2k.New()
	bufPtr := hashCopyBufPool.Get().(*[]byte)
	defer hashCopyBufPool.Put(bufPtr)
	if _, err := io.CopyBuffer(io.MultiWriter(hSHA1, hED2K), f, *bufPtr); err != nil {
		return "", "", err
	}
	sha1Hex := strings.ToUpper(hex.EncodeToString(hSHA1.Sum(nil)))
	ed2kLink := ed2k.FormatLink(filepath.Base(path), hED2K.TotalSize(), hED2K.SumHex())
	return sha1Hex, ed2kLink, nil
}

func (u *Uploader) fallbackUploadManifestPath(localPath string) string {
	if strings.TrimSpace(u.configPath) == "" {
		return ""
	}
	absLocal, err := filepath.Abs(localPath)
	if err != nil {
		absLocal = filepath.Clean(localPath)
	}
	sum := sha1.Sum([]byte(absLocal))
	return filepath.Join(filepath.Dir(u.configPath), "cache", "upload-manifests", hex.EncodeToString(sum[:])+".json")
}

func (u *Uploader) readUploadManifestFile(path string) (*uploadManifest, bool) {
	if strings.TrimSpace(path) == "" {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			u.logger.Warnf("读取上传缓存失败 (%s): %v", path, err)
		}
		return nil, false
	}
	m := &uploadManifest{Version: 1, Entries: make(map[string]uploadManifestEntry)}
	if err := json.Unmarshal(data, m); err != nil {
		u.logger.Warnf("解析上传缓存失败 (%s)，将忽略旧缓存: %v", path, err)
		return nil, false
	}
	if m.Entries == nil {
		m.Entries = make(map[string]uploadManifestEntry)
	}
	return m, true
}

func mergeUploadManifestEntries(dst, src *uploadManifest) {
	if dst == nil || src == nil {
		return
	}
	for k, entry := range src.Entries {
		existing, ok := dst.Entries[k]
		if !ok || entry.UpdatedAt > existing.UpdatedAt {
			dst.Entries[k] = entry
		}
	}
}

func (u *Uploader) loadUploadManifest(localPath string) *uploadManifest {
	u.manifestMu.Lock()
	defer u.manifestMu.Unlock()
	return u.loadUploadManifestLocked(localPath)
}

func (u *Uploader) loadUploadManifestLocked(localPath string) *uploadManifest {
	m := &uploadManifest{Version: 1, Entries: make(map[string]uploadManifestEntry)}
	if strings.TrimSpace(localPath) == "" {
		return m
	}
	if localM, ok := u.readUploadManifestFile(filepath.Join(localPath, uploadManifestFileName)); ok {
		mergeUploadManifestEntries(m, localM)
	}
	if fallbackPath := u.fallbackUploadManifestPath(localPath); fallbackPath != "" {
		if fallbackM, ok := u.readUploadManifestFile(fallbackPath); ok {
			mergeUploadManifestEntries(m, fallbackM)
		}
	}
	m.dirty = false
	m.dirtyCount = 0
	m.lastSavedAt = time.Now()
	return m
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	cleanup := func() {
		_ = os.Remove(tmp)
	}
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func (u *Uploader) saveUploadManifest(localPath string, m *uploadManifest) {
	if m == nil || !m.dirty || strings.TrimSpace(localPath) == "" {
		return
	}
	u.manifestMu.Lock()
	defer u.manifestMu.Unlock()

	merged := u.loadUploadManifestLocked(localPath)
	for k, entry := range m.Entries {
		existing, ok := merged.Entries[k]
		if !ok || entry.UpdatedAt >= existing.UpdatedAt {
			merged.Entries[k] = entry
		}
	}
	merged.Version = 1
	data, err := json.Marshal(merged)
	if err != nil {
		u.logger.Warnf("序列化上传缓存失败: %v", err)
		return
	}
	primaryPath := filepath.Join(localPath, uploadManifestFileName)
	if err := writeFileAtomic(primaryPath, data, 0600); err == nil {
		m.Entries = merged.Entries
		m.dirty = false
		m.dirtyCount = 0
		m.lastSavedAt = time.Now()
		return
	} else {
		fallbackPath := u.fallbackUploadManifestPath(localPath)
		if fallbackPath != "" {
			if fbErr := writeFileAtomic(fallbackPath, data, 0600); fbErr == nil {
				m.Entries = merged.Entries
				m.dirty = false
				m.dirtyCount = 0
				m.lastSavedAt = time.Now()
				return
			} else {
				u.logger.Warnf("写入上传缓存失败 (本地=%v, 备用=%v)", err, fbErr)
				return
			}
		}
		u.logger.Warnf("保存上传缓存失败: %v", err)
	}
}

// maybeFlushUploadManifest 在批量处理中按条目数或时间间隔节流落盘，避免每文件一次 O(N²) 读写；
// 任务退出时的 defer saveUploadManifest 会确保剩余变更全部持久化。
func (u *Uploader) maybeFlushUploadManifest(localPath string, m *uploadManifest) {
	if m == nil || !m.dirty || strings.TrimSpace(localPath) == "" {
		return
	}
	if m.dirtyCount >= manifestFlushBatchSize || m.lastSavedAt.IsZero() || time.Since(m.lastSavedAt) >= manifestFlushInterval {
		u.saveUploadManifest(localPath, m)
	}
}

func uploadTaskDriverKey(task gcfg.UploadTask) string {
	driverKey := strings.TrimSpace(task.DriverName)
	if driverKey == "" {
		driverKey = strings.TrimSpace(task.CookieName)
	}
	return driverKey
}

func normalizeUploadConflictMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "overwrite":
		return "overwrite"
	default:
		return "skip"
	}
}

func uploadManifestKey(task gcfg.UploadTask, relPath string) string {
	return strings.Join([]string{uploadTaskDriverKey(task), normalizeRemotePath(task.RemotePath), filepath.ToSlash(relPath)}, "|")
}

func manifestEntryReusableForTask(entry uploadManifestEntry, task gcfg.UploadTask) bool {
	status := strings.ToLower(strings.TrimSpace(entry.Status))
	if entry.SHA1 == "" {
		// 非 115 / 非秒传驱动跳过全盘哈希后，仍可凭大小+修改时间复用已上传缓存记录。
		return status == "uploaded" && entry.ModTimeUnixNano != 0
	}
	if status == "uploaded" {
		return true
	}
	if status == "skipped" {
		return normalizeUploadConflictMode(task.ConflictMode) == "skip"
	}
	return false
}

func uploadManifestEntryMatches(entry uploadManifestEntry, lf FileEntry) bool {
	return entry.FileSize == lf.Size && entry.ModTimeUnixNano == lf.ModTime.UnixNano() && (entry.SHA1 != "" || strings.EqualFold(strings.TrimSpace(entry.Status), "uploaded"))
}

func (u *Uploader) findManifestEntry(m *uploadManifest, task gcfg.UploadTask, relPath string) (uploadManifestEntry, bool) {
	if m == nil {
		return uploadManifestEntry{}, false
	}
	entry, ok := m.Entries[uploadManifestKey(task, relPath)]
	return entry, ok
}

func (u *Uploader) cachedFileSHA1(m *uploadManifest, task gcfg.UploadTask, lf FileEntry) (string, bool) {
	entry, ok := u.findManifestEntry(m, task, lf.RelPath)
	if !ok || entry.SHA1 == "" || !manifestEntryReusableForTask(entry, task) || !uploadManifestEntryMatches(entry, lf) {
		return "", false
	}
	return strings.ToUpper(entry.SHA1), true
}

func (u *Uploader) cachedFileHashes(m *uploadManifest, task gcfg.UploadTask, lf FileEntry) (string, string, bool) {
	entry, ok := u.findManifestEntry(m, task, lf.RelPath)
	if !ok || entry.SHA1 == "" || !uploadManifestEntryMatches(entry, lf) {
		return "", "", false
	}
	return strings.ToUpper(entry.SHA1), strings.TrimSpace(entry.ED2K), true
}

func (u *Uploader) calcFileSHA1Cached(m *uploadManifest, task gcfg.UploadTask, lf FileEntry) (string, error) {
	if sha1Value, ok := u.cachedFileSHA1(m, task, lf); ok {
		return sha1Value, nil
	}
	return u.calcFileSHA1(lf.AbsPath)
}

func (u *Uploader) calcFileHashesCached(m *uploadManifest, task gcfg.UploadTask, lf FileEntry) (string, string, error) {
	if sha1Value, ed2kLink, ok := u.cachedFileHashes(m, task, lf); ok && ed2kLink != "" {
		return sha1Value, ed2kLink, nil
	}
	return u.calcFileHashes(lf.AbsPath)
}

func (u *Uploader) rememberUploadedFile(m *uploadManifest, task gcfg.UploadTask, lf FileEntry, sha1Value, status string, extras ...string) {
	if m == nil || (sha1Value == "" && !strings.EqualFold(strings.TrimSpace(status), "uploaded")) {
		return
	}
	ed2kVal := ""
	if len(extras) > 0 {
		ed2kVal = strings.TrimSpace(extras[0])
	}
	pickCodeVal := ""
	if len(extras) > 1 {
		pickCodeVal = strings.TrimSpace(extras[1])
	}
	key := uploadManifestKey(task, lf.RelPath)
	next := uploadManifestEntry{
		TaskName:        task.Name,
		DriverName:      uploadTaskDriverKey(task),
		RemotePath:      normalizeRemotePath(task.RemotePath),
		RelPath:         filepath.ToSlash(lf.RelPath),
		FileSize:        lf.Size,
		ModTimeUnixNano: lf.ModTime.UnixNano(),
		SHA1:            strings.ToUpper(sha1Value),
		ED2K:            ed2kVal,
		PickCode:        pickCodeVal,
		Status:          status,
		UpdatedAt:       time.Now().Format(time.RFC3339Nano),
	}
	if existing, ok := m.Entries[key]; ok {
		if next.PickCode == "" && existing.PickCode != "" {
			next.PickCode = existing.PickCode
		}
		if existing.TaskName == next.TaskName &&
			existing.DriverName == next.DriverName &&
			existing.RemotePath == next.RemotePath &&
			existing.RelPath == next.RelPath &&
			existing.FileSize == next.FileSize &&
			existing.ModTimeUnixNano == next.ModTimeUnixNano &&
			existing.SHA1 == next.SHA1 &&
			existing.ED2K == next.ED2K &&
			existing.PickCode == next.PickCode &&
			existing.Status == next.Status {
			return
		}
	}
	m.Entries[key] = next
	m.dirty = true
	m.dirtyCount++
}

func (u *Uploader) skipFileFromUploadManifest(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, taskIndex, fileIndex int, task gcfg.UploadTask, lf FileEntry, sha1Value, pickCode, entryStatus string, batchedStrm map[int][]string) {
	u.updateFileProgress(taskIndex, fileIndex, StatusSkipped, "已有本地上传缓存(SHA1匹配)")
	u.mu.Lock()
	progress := u.progress[taskIndex]
	if progress != nil && fileIndex >= 0 && fileIndex < len(progress.Files) {
		progress.Files[fileIndex].LocalSHA1 = sha1Value
		progress.Skipped++
	}
	u.mu.Unlock()
	if u.logger != nil {
		u.logger.Infof("[%s] 跳过（命中本地上传缓存）: %s", task.Name, lf.RelPath)
	}
	if strings.TrimSpace(entryStatus) == "" || strings.EqualFold(strings.TrimSpace(entryStatus), "uploaded") {
		u.cleanupLocalFileAfterUpload(task, lf)
	}
	u.collectOrGenerateStrm(ctx, drv, cfg, task, lf.RelPath, "", filepath.Base(lf.RelPath), pickCode, batchedStrm, false, nil)
}

func (u *Uploader) scanLocalFiles(localPath string) ([]FileEntry, error) {
	return u.scanLocalFilesWithFilter(localPath, nil, nil, uploadDirFilter{})
}

func (u *Uploader) pendingFilesAfterUploadHistory(ctx context.Context, drv UploadDriver, taskIndex int, task gcfg.UploadTask, localFiles []FileEntry, manifest *uploadManifest) []indexedFile {
	return u.pendingFilesAfterUploadHistoryWithConfig(ctx, drv, nil, taskIndex, task, localFiles, manifest)
}

func (u *Uploader) pendingFilesAfterUploadHistoryWithConfig(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, taskIndex int, task gcfg.UploadTask, localFiles []FileEntry, manifest *uploadManifest) []indexedFile {
	return u.pendingFilesAfterUploadHistoryOffset(ctx, drv, cfg, taskIndex, task, localFiles, 0, manifest)
}

func (u *Uploader) pendingFilesAfterUploadHistoryOffset(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, taskIndex int, task gcfg.UploadTask, localFiles []FileEntry, indexOffset int, manifest *uploadManifest) []indexedFile {
	if task.GenerateStrm && cfg == nil {
		if loaded, err := u.reloadConfig(); err == nil {
			cfg = loaded
		}
	}
	hasDB := u.store != nil && u.store.DB != nil && u.store.UploadRecords != nil

	u.mu.Lock()
	strmRunner := u.strmRunner
	u.mu.Unlock()
	var batchedStrm map[int][]string
	if task.GenerateStrm && strmRunner != nil {
		batchedStrm = make(map[int][]string)
	}

	needDBCheck := make([]indexedFile, 0, len(localFiles))
	for idx, lf := range localFiles {
		i := indexOffset + idx
		if err := ctx.Err(); err != nil {
			u.flushBatchedStrmPaths(ctx, task, strmRunner, batchedStrm)
			return needDBCheck
		}

		if entry, ok := u.findManifestEntry(manifest, task, lf.RelPath); ok && manifestEntryReusableForTask(entry, task) && uploadManifestEntryMatches(entry, lf) {
			u.skipFileFromUploadManifest(ctx, drv, cfg, taskIndex, i, task, lf, strings.ToUpper(entry.SHA1), entry.PickCode, entry.Status, batchedStrm)
			continue
		}

		// 如果仅修改时间变化（如挂载精度差异、硬链/touch）而大小一致，按 SHA1 复核本地缓存，避免重复上传。
		if entry, ok := u.findManifestEntry(manifest, task, lf.RelPath); ok && entry.SHA1 != "" && manifestEntryReusableForTask(entry, task) && entry.FileSize == lf.Size {
			localSHA1, err := u.calcFileSHA1(lf.AbsPath)
			if err == nil && strings.EqualFold(entry.SHA1, localSHA1) {
				status := strings.TrimSpace(entry.Status)
				if status == "" {
					status = "uploaded"
				}
				u.rememberUploadedFile(manifest, task, lf, localSHA1, status, entry.ED2K, entry.PickCode)
				u.skipFileFromUploadManifest(ctx, drv, cfg, taskIndex, i, task, lf, localSHA1, entry.PickCode, status, batchedStrm)
				continue
			}
		}

		needDBCheck = append(needDBCheck, indexedFile{Index: i, File: lf})
	}

	if !hasDB || len(needDBCheck) == 0 {
		u.flushBatchedStrmPaths(ctx, task, strmRunner, batchedStrm)
		return needDBCheck
	}

	fileSizes := make(map[string]int64, len(needDBCheck))
	for _, item := range needDBCheck {
		fileSizes[item.File.AbsPath] = item.File.Size
	}
	reusableByPath, err := u.store.UploadRecords.ListLatestReusableForTarget(
		u.store.DB, task.Name, uploadTaskDriverKey(task), task.RemotePath, fileSizes,
	)
	if err != nil {
		u.logger.Warnf("[%s] 批量查询上传记录失败: %v", task.Name, err)
		u.flushBatchedStrmPaths(ctx, task, strmRunner, batchedStrm)
		return needDBCheck
	}

	pending := make([]indexedFile, 0, len(needDBCheck))
	for _, item := range needDBCheck {
		if err := ctx.Err(); err != nil {
			u.flushBatchedStrmPaths(ctx, task, strmRunner, batchedStrm)
			return pending
		}
		i, lf := item.Index, item.File
		record := reusableByPath[lf.AbsPath]
		if record == nil {
			pending = append(pending, item)
			continue
		}

		localSHA1, err := u.calcFileSHA1Cached(manifest, task, lf)
		if err != nil {
			u.logger.Warnf("[%s] 复用上传记录前计算SHA1失败 %s: %v", task.Name, lf.RelPath, err)
			pending = append(pending, item)
			continue
		}
		if !strings.EqualFold(record.Sha1, localSHA1) {
			pending = append(pending, item)
			continue
		}

		u.updateFileProgress(taskIndex, i, StatusSkipped, "已有成功上传记录(SHA1匹配)")
		u.rememberUploadedFile(manifest, task, lf, localSHA1, "uploaded", record.ED2K)
		u.mu.Lock()
		progress := u.progress[taskIndex]
		if progress != nil && i >= 0 && i < len(progress.Files) {
			progress.Files[i].LocalSHA1 = localSHA1
			progress.Skipped++
		}
		u.mu.Unlock()
		u.logger.Infof("[%s] 跳过（命中历史上传记录）: %s", task.Name, lf.RelPath)
		u.cleanupLocalFileAfterUpload(task, lf)
		u.collectOrGenerateStrm(ctx, drv, cfg, task, lf.RelPath, "", filepath.Base(lf.RelPath), "", batchedStrm, false, nil)
	}

	u.flushBatchedStrmPaths(ctx, task, strmRunner, batchedStrm)
	return pending
}

func (u *Uploader) flushBatchedStrmPaths(ctx context.Context, task gcfg.UploadTask, strmRunner func(ctx context.Context, taskIndex int, paths []string) error, batched map[int][]string) {
	if strmRunner == nil || len(batched) == 0 {
		return
	}
	indices := make([]int, 0, len(batched))
	for idx := range batched {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		paths := batched[idx]
		if len(paths) == 0 {
			continue
		}
		if err := strmRunner(ctx, idx, paths); err != nil {
			u.logger.Warnf("[%s] 批量排队生成 STRM 失败，任务 #%d (%d 条): %v", task.Name, idx, len(paths), err)
		}
	}
}

func (u *Uploader) RunTask(taskIndex int) error {
	return u.startTask(taskIndex, nil)
}

// RunTaskForPaths 只扫描并上传给定的本地文件或目录，避免文件监控每次变动都全量遍历整个 local_path。
func (u *Uploader) RunTaskForPaths(taskIndex int, targetPaths []string) error {
	if len(targetPaths) == 0 {
		return nil
	}
	return u.startTask(taskIndex, targetPaths)
}

func (u *Uploader) canSkipRemoteInitForIncrementalFiles(cfg *gcfg.Config, task gcfg.UploadTask, localFiles []FileEntry) bool {
	if len(localFiles) == 0 {
		return true
	}
	if task.DeleteAfterUpload {
		return false
	}
	manifest := u.loadUploadManifest(task.LocalPath)
	if len(manifest.Entries) == 0 {
		return false
	}
	var mediaExts map[string]bool
	if task.GenerateStrm && cfg != nil {
		mediaExts = cfg.Strm.MediaExtMap()
	}
	for _, lf := range localFiles {
		entry, ok := u.findManifestEntry(manifest, task, lf.RelPath)
		if !ok || !manifestEntryReusableForTask(entry, task) || !uploadManifestEntryMatches(entry, lf) {
			return false
		}
		if task.GenerateStrm && cfg != nil && mediaExts[strings.ToLower(filepath.Ext(lf.RelPath))] {
			remotePath := uploadRemoteFilePath(task.RemotePath, lf.RelPath)
			matches := matchingUploadStrmTasksForDriver(cfg, remotePath, task, "", "")
			for _, match := range matches {
				if !expectedStrmAlreadyExists(cfg, match.Task, remotePath) {
					return false
				}
			}
		}
	}
	return true
}

func (u *Uploader) startTask(taskIndex int, targetPaths []string) error {
	cfg, err := u.reloadConfig()
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}

	if taskIndex < 0 || taskIndex >= len(cfg.Upload.Tasks) {
		return fmt.Errorf("任务索引超出范围（共 %d 个任务）", len(cfg.Upload.Tasks))
	}

	task := cfg.Upload.Tasks[taskIndex]
	if !task.Enabled {
		return fmt.Errorf("任务 %q 未启用", task.Name)
	}

	u.mu.Lock()
	if _, exists := u.running[taskIndex]; exists {
		if len(targetPaths) > 0 && u.enqueueRunningTaskPathsLocked(taskIndex, targetPaths) {
			u.mu.Unlock()
			if u.logger != nil {
				u.logger.Infof("[%s] 任务运行中，已将 %d 个增量路径动态并入当前队列（不等待冷却中文件）", task.Name, len(targetPaths))
			}
			return nil
		}
		u.mu.Unlock()
		return fmt.Errorf("任务 %q 正在运行中", task.Name)
	}
	u.mu.Unlock()

	var preScanned []FileEntry
	if targetPaths != nil {
		preScanned, err = u.scanLocalPathsForTask(task, targetPaths)
		if err != nil {
			return fmt.Errorf("扫描增量路径失败: %w", err)
		}
		if len(preScanned) == 0 {
			if u.logger != nil {
				u.logger.Infof("[%s] 增量变更路径下无可上传文件（已过滤或已移除），跳过远程检查", task.Name)
			}
			return nil
		}
		if u.canSkipRemoteInitForIncrementalFiles(cfg, task, preScanned) {
			if u.logger != nil {
				u.logger.Infof("[%s] 增量变更文件(%d 个)均已命中上传缓存且无需补建 STRM，跳过远程检查", task.Name, len(preScanned))
			}
			return nil
		}
	}

	d, err := u.getDriverForTask(taskIndex)
	if err != nil {
		return fmt.Errorf("任务 %q 初始化失败: %w", task.Name, err)
	}

	rootDirID, err := u.resolveRemoteDir(context.Background(), d, task.RemotePath)
	if err != nil {
		return fmt.Errorf("任务 %q 远程目录不可用: %w", task.Name, err)
	}

	u.mu.Lock()
	if _, exists := u.running[taskIndex]; exists {
		if len(targetPaths) > 0 && u.enqueueRunningTaskPathsLocked(taskIndex, targetPaths) {
			u.mu.Unlock()
			if u.logger != nil {
				u.logger.Infof("[%s] 任务运行中，已将 %d 个增量路径动态并入当前队列（不等待冷却中文件）", task.Name, len(targetPaths))
			}
			return nil
		}
		u.mu.Unlock()
		return fmt.Errorf("任务 %q 正在运行中", task.Name)
	}

	ctx, cancel := context.WithCancel(context.Background())
	inbox := newRunningTaskInbox()
	progress := &TaskProgress{
		TaskName:  task.Name,
		Running:   true,
		StartTime: timePtr(time.Now()),
	}
	if u.running == nil {
		u.running = make(map[int]context.CancelFunc)
	}
	if u.inboxes == nil {
		u.inboxes = make(map[int]*runningTaskInbox)
	}
	if u.progress == nil {
		u.progress = make(map[int]*TaskProgress)
	}
	u.running[taskIndex] = cancel
	u.inboxes[taskIndex] = inbox
	u.progress[taskIndex] = progress
	u.mu.Unlock()

	go func() {
		defer func() {
			if ctx.Err() != nil {
				u.cancelPendingFiles(taskIndex)
			}
			u.mu.Lock()
			inbox.closed = true
			if u.inboxes[taskIndex] == inbox {
				delete(u.inboxes, taskIndex)
			}
			progress.Running = false
			now := time.Now()
			progress.EndTime = &now
			delete(u.running, taskIndex)
			u.mu.Unlock()
			u.logTaskCompletion(ctx, taskIndex, task)
		}()

		u.executeTaskFiles(ctx, taskIndex, task, d, rootDirID, preScanned)
	}()

	return nil
}

func (u *Uploader) RetryRecord(record database.UploadRecord) error {
	cfg, err := u.reloadConfig()
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}

	taskIndex := -1
	for i, task := range cfg.Upload.Tasks {
		if task.Name == record.TaskName && normalizeRemotePath(task.RemotePath) == normalizeRemotePath(record.RemotePath) {
			taskIndex = i
			break
		}
	}
	if taskIndex < 0 {
		return fmt.Errorf("未找到匹配的上传任务: %s", record.TaskName)
	}

	task := cfg.Upload.Tasks[taskIndex]
	if !task.Enabled {
		return fmt.Errorf("任务 %q 未启用", task.Name)
	}

	u.mu.Lock()
	if _, exists := u.running[taskIndex]; exists {
		u.mu.Unlock()
		return fmt.Errorf("任务 %q 正在运行中", task.Name)
	}
	u.mu.Unlock()

	info, err := os.Stat(record.FilePath)
	if err != nil {
		return fmt.Errorf("本地文件不可用: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("本地路径不是文件: %s", record.FilePath)
	}

	relPath, err := filepath.Rel(task.LocalPath, record.FilePath)
	if err != nil {
		return fmt.Errorf("计算相对路径失败: %w", err)
	}
	if strings.HasPrefix(relPath, ".."+string(filepath.Separator)) || relPath == ".." || filepath.IsAbs(relPath) {
		return fmt.Errorf("文件不在任务本地目录内: %s", record.FilePath)
	}

	d, err := u.getDriverForTask(taskIndex)
	if err != nil {
		return fmt.Errorf("任务 %q 初始化失败: %w", task.Name, err)
	}

	rootDirID, err := u.resolveRemoteDir(context.Background(), d, task.RemotePath)
	if err != nil {
		return fmt.Errorf("任务 %q 远程目录不可用: %w", task.Name, err)
	}

	u.mu.Lock()
	if _, exists := u.running[taskIndex]; exists {
		u.mu.Unlock()
		return fmt.Errorf("任务 %q 正在运行中", task.Name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	file := FileEntry{
		RelPath: filepath.ToSlash(relPath),
		AbsPath: record.FilePath,
		Size:    info.Size(),
		ModTime: info.ModTime(),
		Status:  StatusPending,
	}
	progress := &TaskProgress{
		TaskName:  task.Name,
		Running:   true,
		Total:     1,
		Files:     []FileEntry{file},
		StartTime: timePtr(time.Now()),
	}
	u.running[taskIndex] = cancel
	u.progress[taskIndex] = progress
	u.mu.Unlock()

	go func() {
		defer func() {
			if ctx.Err() != nil {
				u.cancelPendingFiles(taskIndex)
			}
			u.mu.Lock()
			progress.Running = false
			now := time.Now()
			progress.EndTime = &now
			delete(u.running, taskIndex)
			u.mu.Unlock()
			u.logTaskCompletion(ctx, taskIndex, task)
		}()

		u.executeSingleFile(ctx, taskIndex, task, d, rootDirID, file)
	}()

	return nil
}

func (u *Uploader) CancelTask(taskIndex int) bool {
	u.mu.Lock()
	cancel, ok := u.running[taskIndex]
	if !ok {
		u.mu.Unlock()
		return false
	}
	u.mu.Unlock()

	cancel()
	u.markPendingFilesCanceled(taskIndex)
	return true
}

func (u *Uploader) executeTask(ctx context.Context, taskIndex int, task gcfg.UploadTask, d UploadDriver, dirID string) {
	u.executeTaskFiles(ctx, taskIndex, task, d, dirID, nil)
}

func (u *Uploader) markRemainingPendingAborted(taskIndex int, reason string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	progress := u.progress[taskIndex]
	if progress == nil {
		return
	}
	for i := range progress.Files {
		if progress.Files[i].Status == StatusPending {
			progress.Files[i].Status = StatusCanceled
			progress.Files[i].Message = reason
		}
	}
}

func (u *Uploader) executeTaskFiles(ctx context.Context, taskIndex int, task gcfg.UploadTask, d UploadDriver, dirID string, preScanned []FileEntry) {
	// 必须持锁取 map：其他任务并发 StartTask 时会写 u.progress，无锁读会触发
	// fatal error: concurrent map read and map write（运行时不可 recover）。
	u.mu.Lock()
	progress := u.progress[taskIndex]
	var inbox *runningTaskInbox
	if u.inboxes != nil {
		inbox = u.inboxes[taskIndex]
	}
	u.mu.Unlock()
	if progress == nil {
		u.logger.Warnf("[%s] 任务进度已不存在，跳过执行", task.Name)
		return
	}

	localFiles := preScanned
	if localFiles == nil {
		var err error
		localFiles, err = u.scanLocalFilesForTask(task)
		if err != nil {
			u.updateFileProgress(taskIndex, -1, StatusFailed, fmt.Sprintf("扫描本地文件失败: %v", err))
			u.incrementTaskFailed(taskIndex)
			u.logger.Errorf("[%s] 扫描本地文件失败: %v", task.Name, err)
			return
		}
	}

	u.mu.Lock()
	progress.Files = localFiles
	progress.Total = len(localFiles)
	u.mu.Unlock()

	if len(localFiles) == 0 {
		u.logger.Infof("[%s] 本地目录为空或无可上传文件，跳过上传", task.Name)
		return
	}

	manifest := u.loadUploadManifest(task.LocalPath)
	defer u.saveUploadManifest(task.LocalPath, manifest)

	var taskCfg *gcfg.Config
	if task.GenerateStrm {
		if loaded, err := u.reloadConfig(); err == nil {
			taskCfg = loaded
		}
	}

	pendingFiles := u.pendingFilesAfterUploadHistoryOffset(ctx, d, taskCfg, taskIndex, task, localFiles, 0, manifest)
	if len(pendingFiles) == 0 {
		if extra := u.tryFinalizeTaskInbox(taskIndex, inbox); len(extra) == 0 {
			u.logger.Infof("[%s] 本地文件均已有成功上传记录，无需检查远程目录", task.Name)
			return
		} else {
			scanned, scanErr := u.scanLocalPathsForTask(task, extra)
			if scanErr != nil || len(scanned) == 0 {
				u.logger.Infof("[%s] 本地文件均已有成功上传记录，无需检查远程目录", task.Name)
				return
			}
			u.mu.Lock()
			offset := len(progress.Files)
			progress.Files = append(progress.Files, scanned...)
			progress.Total = len(progress.Files)
			u.mu.Unlock()
			pendingFiles = u.pendingFilesAfterUploadHistoryOffset(ctx, d, taskCfg, taskIndex, task, scanned, offset, manifest)
			if len(pendingFiles) == 0 {
				u.logger.Infof("[%s] 本地文件均已有成功上传记录，无需检查远程目录", task.Name)
				return
			}
		}
	}

	remoteIndex, err := u.buildRemotePathIndex(ctx, d, task.RemotePath, dirID)
	if err != nil {
		u.logger.Warnf("[%s] 构建远程目录树索引失败（将退化为逐目录扫描）: %v", task.Name, err)
		remoteIndex = newRemotePathIndex(task.RemotePath, dirID)
	}

	var normalUploadStrm []uploadStrmCandidate
	var deferredRapid []deferredRapidUpload
	triggeredDirHooks := make(map[string]struct{})
	deferNormalUploadPickCode := u.shouldDeferNormalUploadPickCodeWithConfig(taskCfg, task, pendingFiles)
	abortedByUpstream := false

	processPendingBatch := func(batch []indexedFile) bool {
		if len(batch) == 0 {
			return false
		}
		localGroups := groupIndexedFilesByDir(batch, task.RemotePath)
		processedPending := 0
		for _, remoteDir := range sortedRemoteDirs(localGroups) {
			if err := ctx.Err(); err != nil {
				u.logger.Infof("[%s] 上传任务已取消: %v", task.Name, err)
				return true
			}
			remoteDirID, ok := remoteIndex.getDirID(remoteDir)
			if !ok {
				var err error
				remoteDirID, err = u.ensureRemoteDir(ctx, d, remoteIndex, remoteDir)
				if err != nil {
					u.logger.Warnf("[%s] 创建/定位远程目录失败 %s: %v", task.Name, remoteDir, err)
					for _, item := range localGroups[remoteDir] {
						msg := fmt.Sprintf("创建/定位远程目录失败: %v", err)
						u.updateFileProgress(taskIndex, item.Index, StatusFailed, msg)
						u.incrementTaskFailed(taskIndex)
						u.recordUploadForTask(task, filepath.Base(item.File.RelPath), item.File.AbsPath, task.RemotePath, item.File.Size, "", "", "failed", "", msg)
					}
					if shouldAbortUploadBatch(err) {
						abortedByUpstream = true
						u.logger.Warnf("[%s] 检测到云端限流/日预算或风控阻断，提前中止本轮剩余上传: %v", task.Name, err)
						u.markRemainingPendingAborted(taskIndex, "触发云端限流/日预算保护，已中止本轮剩余上传")
						return true
					}
					continue
				}
				remoteIndex.cacheDirID(remoteDir, remoteDirID)
			}

			remoteFiles, err := u.listRemoteChildren(ctx, d, remoteDirID, remoteIndex, remoteDir)
			if err != nil {
				u.logger.Errorf("[%s] 列出远程目录失败，跳过该目录以防重复上传 %s: %v", task.Name, remoteDir, err)
				for _, item := range localGroups[remoteDir] {
					msg := fmt.Sprintf("列出远程目录失败: %v", err)
					u.updateFileProgress(taskIndex, item.Index, StatusFailed, msg)
					u.incrementTaskFailed(taskIndex)
					u.recordUploadForTask(task, filepath.Base(item.File.RelPath), item.File.AbsPath, task.RemotePath, item.File.Size, "", "", "failed", "", msg)
				}
				if shouldAbortUploadBatch(err) {
					abortedByUpstream = true
					u.logger.Warnf("[%s] 检测到云端限流/日预算或风控阻断，提前中止本轮剩余上传: %v", task.Name, err)
					u.markRemainingPendingAborted(taskIndex, "触发云端限流/日预算保护，已中止本轮剩余上传")
					return true
				}
				continue
			}
			remoteIndex.markChecked(remoteDir)

			for _, item := range localGroups[remoteDir] {
				if err := ctx.Err(); err != nil {
					u.logger.Infof("[%s] 上传任务已取消: %v", task.Name, err)
					return true
				}
				candidate, deferredItem, abortErr := u.processFileWithDefer(ctx, d, taskCfg, taskIndex, item.Index, item.File, remoteDirID, task, remoteFiles, deferNormalUploadPickCode, manifest, triggeredDirHooks, true)
				if candidate != nil {
					normalUploadStrm = append(normalUploadStrm, *candidate)
				}
				if deferredItem != nil {
					deferredRapid = append(deferredRapid, *deferredItem)
				}
				if abortErr != nil {
					abortedByUpstream = true
					u.logger.Warnf("[%s] 检测到云端限流/日预算或风控阻断，提前中止本轮剩余上传: %v", task.Name, abortErr)
					u.markRemainingPendingAborted(taskIndex, "触发云端限流/日预算保护，已中止本轮剩余上传")
					return true
				}
				processedPending++
				if processedPending < len(batch) && shouldPaceUploadDriver(d) {
					if err := sleepWithContext(ctx, uploadFileInterval); err != nil {
						u.logger.Infof("[%s] 上传任务已取消: %v", task.Name, err)
						return true
					}
				}
			}
		}
		return false
	}

	ingestDynamicPaths := func(paths []string) bool {
		if len(paths) == 0 {
			return false
		}
		scanned, scanErr := u.scanLocalPathsForTask(task, paths)
		if scanErr != nil {
			u.logger.Warnf("[%s] 扫描动态并入路径失败: %v", task.Name, scanErr)
			return false
		}
		if len(scanned) == 0 {
			return false
		}
		fresh := make([]FileEntry, 0, len(scanned))
		for _, lf := range scanned {
			if isFileAlreadyDeferred(deferredRapid, lf) {
				continue
			}
			fresh = append(fresh, lf)
		}
		if len(fresh) == 0 {
			return false
		}
		u.mu.Lock()
		offset := len(progress.Files)
		progress.Files = append(progress.Files, fresh...)
		progress.Total = len(progress.Files)
		u.mu.Unlock()
		u.logger.Infof("[%s] 已动态并入 %d 个新文件，立即执行秒传/上传（不等待冷却中文件）", task.Name, len(fresh))
		incomingPending := u.pendingFilesAfterUploadHistoryOffset(ctx, d, taskCfg, taskIndex, task, fresh, offset, manifest)
		if len(incomingPending) == 0 {
			return false
		}
		return processPendingBatch(incomingPending)
	}

	if processPendingBatch(pendingFiles) {
		if ctx.Err() != nil {
			return
		}
	}

	for !abortedByUpstream && ctx.Err() == nil {
		if extra := u.drainRunningTaskInbox(inbox); len(extra) > 0 {
			if ingestDynamicPaths(extra) {
				if ctx.Err() != nil {
					return
				}
				continue
			}
		}
		if len(deferredRapid) > 0 {
			abortedByUpstream = u.processDeferredRapidUploads(ctx, d, taskCfg, taskIndex, task, &deferredRapid, &normalUploadStrm, deferNormalUploadPickCode, manifest, triggeredDirHooks, inbox, ingestDynamicPaths)
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if extra := u.tryFinalizeTaskInbox(taskIndex, inbox); len(extra) > 0 {
			if ingestDynamicPaths(extra) && ctx.Err() != nil {
				return
			}
			continue
		}
		break
	}

	if !abortedByUpstream && len(normalUploadStrm) > 0 {
		u.generateStrmForNormalUploadsWithConfigAndHooks(ctx, d, taskCfg, task, normalUploadStrm, triggeredDirHooks)
	}

	total, completed, skipped, failed := u.progressCounters(taskIndex)
	parts := hexlog.SummarizeCounts(
		hexlog.CountPart{Label: "上传", Count: completed, Unit: "个"},
		hexlog.CountPart{Label: "跳过", Count: skipped, Unit: "个"},
		hexlog.CountPart{Label: "失败", Count: failed, Unit: "个"},
	)
	if parts == "" {
		parts = fmt.Sprintf("无变更（共 %d 个）", total)
	}
	u.logger.Infof("[上传] 「%s」完成：%s", task.Name, parts)
}

func isFileAlreadyDeferred(queue []deferredRapidUpload, lf FileEntry) bool {
	for _, item := range queue {
		if item.File.RelPath == lf.RelPath && item.File.Size == lf.Size && item.File.ModTime.Equal(lf.ModTime) {
			return true
		}
	}
	return false
}

// progressCounters 在锁内取计数快照，避免与 CancelTask 等并发写入产生数据竞争。
func (u *Uploader) progressCounters(taskIndex int) (total, completed, skipped, failed int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	p := u.progress[taskIndex]
	if p == nil {
		return 0, 0, 0, 0
	}
	return p.Total, p.Completed, p.Skipped, p.Failed
}

func (u *Uploader) executeSingleFile(ctx context.Context, taskIndex int, task gcfg.UploadTask, d UploadDriver, dirID string, file FileEntry) {
	manifest := u.loadUploadManifest(task.LocalPath)
	defer u.saveUploadManifest(task.LocalPath, manifest)

	remoteIndex, err := u.buildRemotePathIndex(ctx, d, task.RemotePath, dirID)
	if err != nil {
		u.logger.Warnf("[%s] 构建远程目录树索引失败（将退化为逐目录扫描）: %v", task.Name, err)
		remoteIndex = newRemotePathIndex(task.RemotePath, dirID)
	}

	remoteDir := groupIndexedFilesByDir([]indexedFile{{Index: 0, File: file}}, task.RemotePath)
	for dir := range remoteDir {
		remoteDirID, ok := remoteIndex.getDirID(dir)
		if !ok {
			remoteDirID, err = u.ensureRemoteDir(ctx, d, remoteIndex, dir)
			if err != nil {
				u.updateFileProgress(taskIndex, 0, StatusFailed, fmt.Sprintf("创建/定位远程目录失败: %v", err))
				u.incrementTaskFailed(taskIndex)
				u.recordUpload(task.Name, filepath.Base(file.RelPath), file.AbsPath, task.RemotePath, file.Size, "", "failed", "", fmt.Sprintf("创建/定位远程目录失败: %v", err))
				return
			}
		}
		remoteFiles, err := u.listRemoteChildren(ctx, d, remoteDirID, remoteIndex, dir)
		if err != nil {
			msg := fmt.Sprintf("列出远程目录失败: %v", err)
			u.logger.Errorf("[%s] 列出远程目录失败，中止单文件上传以防重复 %s: %v", task.Name, dir, err)
			u.updateFileProgress(taskIndex, 0, StatusFailed, msg)
			u.incrementTaskFailed(taskIndex)
			u.recordUpload(task.Name, filepath.Base(file.RelPath), file.AbsPath, task.RemotePath, file.Size, "", "failed", "", msg)
			return
		}
		if candidate := u.processFile(ctx, d, taskIndex, 0, file, remoteDirID, task, remoteFiles, false, manifest); candidate != nil {
			u.generateStrmForNormalUploads(ctx, d, task, []uploadStrmCandidate{*candidate})
		}
		return
	}
}

func (u *Uploader) cancelPendingFiles(taskIndex int) {
	u.markPendingFilesCanceled(taskIndex)
	u.mu.Lock()
	defer u.mu.Unlock()
	progress := u.progress[taskIndex]
	if progress == nil {
		return
	}
	for i := range progress.Files {
		if progress.Files[i].Status == StatusUploading {
			progress.Files[i].Status = StatusCanceled
			progress.Files[i].Message = "任务已停止"
		}
	}
}

func (u *Uploader) markPendingFilesCanceled(taskIndex int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	progress := u.progress[taskIndex]
	if progress == nil {
		return
	}
	for i := range progress.Files {
		if progress.Files[i].Status == StatusPending {
			progress.Files[i].Status = StatusCanceled
			progress.Files[i].Message = "任务已停止"
		}
	}
}

func (u *Uploader) incrementTaskFailed(taskIndex int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if progress := u.progress[taskIndex]; progress != nil {
		progress.Failed++
	}
}

func (u *Uploader) logTaskCompletion(ctx context.Context, taskIndex int, task gcfg.UploadTask) {
	if u.store == nil {
		return
	}
	progress := u.GetProgress(taskIndex)
	if progress == nil {
		return
	}
	taskDisplay := strings.TrimSpace(task.Name)
	if taskDisplay == "" {
		taskDisplay = fmt.Sprintf("#%d", taskIndex)
	}
	if ctx.Err() != nil {
		cancelSummary := hexlog.SummarizeCounts(
			hexlog.CountPart{Label: "已上传", Count: progress.Completed},
			hexlog.CountPart{Label: "跳过", Count: progress.Skipped},
			hexlog.CountPart{Label: "失败", Count: progress.Failed},
		)
		cancelMsg := fmt.Sprintf("上传「%s」已取消", taskDisplay)
		if cancelSummary != "" {
			cancelMsg = fmt.Sprintf("上传「%s」已取消（%s）", taskDisplay, cancelSummary)
		}
		hexlog.New("warn", "upload", "upload.cancelled").
			Narrative("%s", cancelMsg).
			FlowLabeled("上传路径", task.LocalPath, task.RemotePath).
			Group("归属", hexlog.F("任务", fmt.Sprintf("%s (#%d)", taskDisplay, taskIndex))).
			Group("统计",
				hexlog.F("总计", fmt.Sprintf("%d", progress.Total)),
				hexlog.F("已上传", fmt.Sprintf("%d", progress.Completed)),
				hexlog.F("跳过", fmt.Sprintf("%d", progress.Skipped)),
				hexlog.F("失败", fmt.Sprintf("%d", progress.Failed)),
			).
			Emit(u.store)
		return
	}
	level := "success"
	if progress.Failed > 0 {
		level = "error"
	}
	duration := time.Duration(0)
	if progress.StartTime != nil && progress.EndTime != nil {
		duration = progress.EndTime.Sub(*progress.StartTime).Round(time.Millisecond)
	}
	durText := hexlog.FormatDuration(duration)
	if durText == "" {
		durText = duration.String()
	}
	var totalBytes int64
	for _, f := range progress.Files {
		totalBytes += f.Size
	}
	// 大目录（数千~万级文件）完成日志仅保留前 N 条重点明细（优先失败 > 已上传 > 跳过），
	// 避免单条 SQLite 系统日志序列化数 MB JSON。
	detailCap := len(progress.Files)
	if detailCap > maxUploadLogFileDetails {
		detailCap = maxUploadLogFileDetails
	}
	fileDetails := make([]hexlog.FileDetail, 0, detailCap)
	appendDetailsByStatus := func(want FileStatus) {
		if len(fileDetails) >= maxUploadLogFileDetails {
			return
		}
		for _, f := range progress.Files {
			if f.Status != want {
				continue
			}
			fileDetails = append(fileDetails, hexlog.FileDetail{
				Name:      filepath.Base(f.RelPath),
				From:      f.RelPath,
				To:        task.RemotePath,
				SizeBytes: f.Size,
				Status:    string(f.Status),
				Reason:    f.Message,
			})
			if len(fileDetails) >= maxUploadLogFileDetails {
				return
			}
		}
	}
	appendDetailsByStatus(StatusFailed)
	appendDetailsByStatus(StatusUploaded)
	appendDetailsByStatus(StatusSkipped)
	appendDetailsByStatus(StatusCanceled)
	appendDetailsByStatus(StatusPending)
	sizeText := hexlog.FormatBytes(totalBytes)
	failed := failedFileSummary(progress.Files, 3)

	var uploadNarrative string
	switch {
	case progress.Failed > 0:
		summary := hexlog.SummarizeCounts(
			hexlog.CountPart{Label: "上传", Count: progress.Completed, Unit: "个"},
			hexlog.CountPart{Label: "跳过", Count: progress.Skipped, Unit: "个"},
			hexlog.CountPart{Label: "失败", Count: progress.Failed, Unit: "个"},
		)
		uploadNarrative = fmt.Sprintf("上传「%s」存在失败：%s", taskDisplay, summary)
	case progress.Completed > 0:
		extra := ""
		if sizeText != "" && progress.Skipped > 0 {
			extra = fmt.Sprintf("（%s，跳过 %d 个）", sizeText, progress.Skipped)
		} else if sizeText != "" {
			extra = fmt.Sprintf("（%s）", sizeText)
		} else if progress.Skipped > 0 {
			extra = fmt.Sprintf("（跳过 %d 个）", progress.Skipped)
		}
		uploadNarrative = fmt.Sprintf("上传「%s」已送达 %d 个文件%s", taskDisplay, progress.Completed, extra)
	case progress.Total == 0:
		uploadNarrative = fmt.Sprintf("上传「%s」巡检完成，目录暂无待上传文件", taskDisplay)
	default:
		uploadNarrative = fmt.Sprintf("上传「%s」巡检完成，%d 个文件均已存在", taskDisplay, progress.Total)
	}

	ev := hexlog.New(level, "upload", "upload.complete").
		Narrative("%s", uploadNarrative).
		FlowLabeled("上传路径", task.LocalPath, task.RemotePath).
		DurationText(durText).
		Metric("上传", fmt.Sprintf("%d / %d", progress.Completed, progress.Total), "good")
	if progress.Failed > 0 {
		ev.Metric("失败", fmt.Sprintf("%d", progress.Failed), "bad")
	}
	ev.
		Group("归属",
			hexlog.F("任务", fmt.Sprintf("%s (#%d)", taskDisplay, taskIndex)),
			hexlog.F("目标驱动", strings.TrimSpace(task.DriverName)),
			hexlog.F("秒传", map[bool]string{true: "开启", false: "关闭"}[task.RapidUpload]),
		).
		Group("统计",
			hexlog.F("总计", fmt.Sprintf("%d", progress.Total)),
			hexlog.F("上传", fmt.Sprintf("%d", progress.Completed)),
			hexlog.F("跳过", fmt.Sprintf("%d", progress.Skipped)),
			hexlog.F("失败", fmt.Sprintf("%d", progress.Failed)),
			hexlog.F("总大小", sizeText),
		).
		Files(fileDetails...).
		Data("task_name", taskDisplay).
		Data("local", task.LocalPath).
		Data("remote", task.RemotePath).
		Data("total", progress.Total).
		Data("uploaded", progress.Completed).
		Data("skipped", progress.Skipped).
		Data("failed", progress.Failed).
		Data("duration", durText)

	if sizeText != "" {
		ev.Metric("大小", sizeText)
	}
	if failed != "" {
		ev.Group("诊断", hexlog.Mono("失败文件", failed)).Data("failed_files", failed)
	}
	ev.Emit(u.store)
}

func failedFileSummary(files []FileEntry, limit int) string {
	var parts []string
	for _, file := range files {
		if file.Status != StatusFailed {
			continue
		}
		item := file.RelPath
		if file.Message != "" {
			item += "(" + file.Message + ")"
		}
		parts = append(parts, item)
		if len(parts) >= limit {
			break
		}
	}
	return strings.Join(parts, "；")
}

func (u *Uploader) processFile(ctx context.Context, d UploadDriver, taskIndex int, fileIndex int, lf FileEntry, dirID string, task gcfg.UploadTask, remoteFiles map[string]*vfs.File, deferNormalUploadPickCode bool, manifest *uploadManifest) *uploadStrmCandidate {
	candidate, _ := u.processFileWithConfigAndHooks(ctx, d, nil, taskIndex, fileIndex, lf, dirID, task, remoteFiles, deferNormalUploadPickCode, manifest, nil)
	return candidate
}

func (u *Uploader) processFileWithConfig(ctx context.Context, d UploadDriver, cfg *gcfg.Config, taskIndex int, fileIndex int, lf FileEntry, dirID string, task gcfg.UploadTask, remoteFiles map[string]*vfs.File, deferNormalUploadPickCode bool, manifest *uploadManifest) *uploadStrmCandidate {
	candidate, _ := u.processFileWithConfigAndHooks(ctx, d, cfg, taskIndex, fileIndex, lf, dirID, task, remoteFiles, deferNormalUploadPickCode, manifest, nil)
	return candidate
}

func (u *Uploader) processFileWithConfigAndHooks(ctx context.Context, d UploadDriver, cfg *gcfg.Config, taskIndex int, fileIndex int, lf FileEntry, dirID string, task gcfg.UploadTask, remoteFiles map[string]*vfs.File, deferNormalUploadPickCode bool, manifest *uploadManifest, triggeredDirHooks map[string]struct{}) (*uploadStrmCandidate, error) {
	candidate, _, abortErr := u.processFileWithDefer(ctx, d, cfg, taskIndex, fileIndex, lf, dirID, task, remoteFiles, deferNormalUploadPickCode, manifest, triggeredDirHooks, false)
	return candidate, abortErr
}

func (u *Uploader) processFileWithDefer(ctx context.Context, d UploadDriver, cfg *gcfg.Config, taskIndex int, fileIndex int, lf FileEntry, dirID string, task gcfg.UploadTask, remoteFiles map[string]*vfs.File, deferNormalUploadPickCode bool, manifest *uploadManifest, triggeredDirHooks map[string]struct{}, allowDefer bool) (*uploadStrmCandidate, *deferredRapidUpload, error) {
	// 同 executeTask：map 读取必须持锁，字段写入已在下面各自加锁。
	u.mu.Lock()
	progress := u.progress[taskIndex]
	u.mu.Unlock()
	if progress == nil {
		return nil, nil, nil
	}

	u.updateFileProgress(taskIndex, fileIndex, StatusUploading, "")
	if err := ctx.Err(); err != nil {
		u.updateFileProgress(taskIndex, fileIndex, StatusCanceled, "任务已取消")
		return nil, nil, nil
	}

	fileName := filepath.Base(lf.RelPath)
	conflictMode := normalizeUploadConflictMode(task.ConflictMode)
	rf, exists := remoteFiles[fileName]

	// 按需计算哈希：
	// 1. 开启秒传且驱动支持秒传时，一趟计算 SHA1 + eD2k；
	// 2. 驱动支持秒传/哈希（或远端返回了 Sha1 去重字段）但未开启秒传时，仅计算 SHA1（跳过 MD4 eD2k 计算），
	//    同时保留 mtime 漂移与冲突跳过缓存的 SHA1 复核能力；
	// 3. 向显式不支持秒传（WebDAV / OpenList 等）且无远端 SHA1 的驱动上传时，跳过整文件预读哈希，省去一倍磁盘 IO。
	driverSupportsRapid := supportsRapidUpload(d)
	needRapidHash := task.RapidUpload && driverSupportsRapid
	_, hasUploadWithHash := d.(uploadWithHashDriver)
	needSHA1 := needRapidHash || driverSupportsRapid || (exists && rf != nil && rf.Sha1 != "") || hasUploadWithHash

	var localSHA1, localED2K string
	var err error
	if needRapidHash {
		localSHA1, localED2K, err = u.calcFileHashesCached(manifest, task, lf)
	} else if needSHA1 {
		localSHA1, err = u.calcFileSHA1Cached(manifest, task, lf)
	}
	if err != nil {
		u.updateFileProgress(taskIndex, fileIndex, StatusFailed, fmt.Sprintf("计算SHA1失败: %v", err))
		u.incrementTaskFailed(taskIndex)
		u.logger.Errorf("[%s] 计算SHA1失败 %s: %v", task.Name, lf.RelPath, err)
		u.recordUploadForTask(task, filepath.Base(lf.RelPath), lf.AbsPath, task.RemotePath, lf.Size, "", "", "failed", "", fmt.Sprintf("计算SHA1失败: %v", err))
		return nil, nil, nil
	}

	if stat, statErr := os.Stat(lf.AbsPath); statErr != nil || stat.Size() != lf.Size || (!lf.ModTime.IsZero() && !stat.ModTime().Equal(lf.ModTime)) {
		u.updateFileProgress(taskIndex, fileIndex, StatusSkipped, "文件仍在写入中，等待下次同步")
		u.mu.Lock()
		progress.Skipped++
		u.mu.Unlock()
		u.logger.Infof("[%s] 跳过（文件仍在写入中）: %s", task.Name, lf.RelPath)
		return nil, nil, nil
	}

	if localSHA1 != "" {
		u.mu.Lock()
		progress.Files[fileIndex].LocalSHA1 = localSHA1
		u.mu.Unlock()
	}

	if exists && rf != nil {
		if rf.Sha1 != "" && localSHA1 != "" && strings.EqualFold(rf.Sha1, localSHA1) {
			u.updateFileProgress(taskIndex, fileIndex, StatusSkipped, "远程已存在相同文件(SHA1匹配)")
			u.mu.Lock()
			progress.Files[fileIndex].RemoteSHA1 = rf.Sha1
			progress.Skipped++
			u.mu.Unlock()
			u.logger.Infof("[%s] 跳过（云端已存在相同文件）: %s", task.Name, lf.RelPath)
			u.recordUploadForTask(task, fileName, lf.AbsPath, task.RemotePath, lf.Size, localSHA1, localED2K, "skipped", "", "远程已存在相同文件(SHA1匹配)")
			u.rememberUploadedFile(manifest, task, lf, localSHA1, "uploaded", localED2K, rf.PickCode)
			u.maybeFlushUploadManifest(task.LocalPath, manifest)
			u.cleanupLocalFileAfterUpload(task, lf)
			u.generateStrmIfNeededWithConfigAndHooks(ctx, d, cfg, task, lf.RelPath, dirID, fileName, rf.PickCode, triggeredDirHooks)
			return nil, nil, nil
		}

		if conflictMode == "skip" {
			u.updateFileProgress(taskIndex, fileIndex, StatusSkipped, "远程存在同名文件(冲突策略:跳过)")
			u.mu.Lock()
			progress.Files[fileIndex].RemoteSHA1 = rf.Sha1
			progress.Skipped++
			u.mu.Unlock()
			u.logger.Infof("[%s] 跳过（云端存在同名冲突文件）: %s", task.Name, lf.RelPath)
			u.recordUploadForTask(task, fileName, lf.AbsPath, task.RemotePath, lf.Size, localSHA1, "", "skipped", "", "远程存在同名文件(冲突策略:跳过)")
			u.rememberUploadedFile(manifest, task, lf, localSHA1, "skipped", localED2K)
			u.maybeFlushUploadManifest(task.LocalPath, manifest)
			return nil, nil, nil
		}

		if conflictMode == "overwrite" {
			u.logger.Infof("[%s] 覆盖: %s (远程SHA1=%s, 本地SHA1=%s)", task.Name, lf.RelPath, rf.Sha1, localSHA1)
			if err := d.Delete(ctx, rf.ID); err != nil {
				u.updateFileProgress(taskIndex, fileIndex, StatusFailed, fmt.Sprintf("删除远程旧文件失败: %v", err))
				u.incrementTaskFailed(taskIndex)
				u.logger.Errorf("[%s] 删除远程旧文件失败 %s: %v", task.Name, lf.RelPath, err)
				u.recordUploadForTask(task, fileName, lf.AbsPath, task.RemotePath, lf.Size, localSHA1, "", "failed", "", fmt.Sprintf("删除远程旧文件失败: %v", err))
				if shouldAbortUploadBatch(err) {
					return nil, nil, err
				}
				return nil, nil, nil
			}
			delete(remoteFiles, fileName)
			u.logger.Infof("[%s] 已删除远程旧文件: %s (ID=%s)", task.Name, fileName, rf.ID)
		}
	}

	targetDirID := dirID

	var uploadResult *vfs.UploadResult
	if task.RapidUpload && supportsRapidUpload(d) {
		rapidMode, cooldowns := resolveRapidCooldownPolicy(task)
		if allowDefer {
			// 批量任务第一轮仅做一次秒传探测，未命中直接推迟至队尾，绝不原地阻塞后续可秒传文件。
			msg := "秒传尝试中"
			if rapidMode == gcfg.UploadRapidCooldownDeferred && len(cooldowns) > 0 {
				msg = fmt.Sprintf("秒传尝试中（第 1/%d 轮）", len(cooldowns)+1)
			}
			u.updateFileProgress(taskIndex, fileIndex, StatusUploading, msg)
			u.logger.Infof("[%s] %s: %s", task.Name, msg, lf.RelPath)
			res, ok, rapidErr := tryRapidUploadOnce(ctx, d, targetDirID, lf.AbsPath, localSHA1)
			if rapidErr != nil {
				u.updateFileProgress(taskIndex, fileIndex, StatusFailed, fmt.Sprintf("秒传失败: %v", rapidErr))
				u.incrementTaskFailed(taskIndex)
				u.logger.Errorf("[%s] 秒传失败 %s: %v", task.Name, lf.RelPath, rapidErr)
				u.recordUploadForTask(task, fileName, lf.AbsPath, task.RemotePath, lf.Size, localSHA1, localED2K, "failed", "rapid", fmt.Sprintf("秒传失败: %v", rapidErr))
				if shouldAbortUploadBatch(rapidErr) {
					return nil, nil, rapidErr
				}
				return nil, nil, nil
			}
			if ok {
				uploadResult = res
			} else if rapidMode == gcfg.UploadRapidCooldownRapidOnly {
				u.markRapidOnlySkipped(taskIndex, fileIndex, task, lf, localSHA1, localED2K)
				return nil, nil, nil
			} else {
				deferred := &deferredRapidUpload{
					FileIndex:   fileIndex,
					File:        lf,
					TargetDirID: targetDirID,
					LocalSHA1:   localSHA1,
					LocalED2K:   localED2K,
					NextRound:   0,
				}
				if rapidMode == gcfg.UploadRapidCooldownDeferred && len(cooldowns) > 0 {
					deferred.RetryAt = time.Now().Add(cooldowns[0])
					deferMsg := fmt.Sprintf("秒传未命中，已移至队尾（%s 后重试）", formatCooldown(cooldowns[0]))
					u.updateFileProgress(taskIndex, fileIndex, StatusPending, deferMsg)
					u.logger.Infof("[%s] %s: %s", task.Name, deferMsg, lf.RelPath)
				} else {
					deferMsg := "秒传未命中，已移至队尾等待普通上传"
					u.updateFileProgress(taskIndex, fileIndex, StatusPending, deferMsg)
					u.logger.Infof("[%s] %s: %s", task.Name, deferMsg, lf.RelPath)
				}
				return nil, deferred, nil
			}
		} else {
			uploadResult, err = u.tryRapidUploadWithPolicy(ctx, d, taskIndex, fileIndex, task, lf, targetDirID, localSHA1)
			if err != nil {
				u.updateFileProgress(taskIndex, fileIndex, StatusFailed, fmt.Sprintf("秒传失败: %v", err))
				u.incrementTaskFailed(taskIndex)
				u.logger.Errorf("[%s] 秒传失败 %s: %v", task.Name, lf.RelPath, err)
				u.recordUploadForTask(task, fileName, lf.AbsPath, task.RemotePath, lf.Size, localSHA1, localED2K, "failed", "rapid", fmt.Sprintf("秒传失败: %v", err))
				if shouldAbortUploadBatch(err) {
					return nil, nil, err
				}
				return nil, nil, nil
			}
			if uploadResult == nil && rapidMode == gcfg.UploadRapidCooldownRapidOnly {
				u.markRapidOnlySkipped(taskIndex, fileIndex, task, lf, localSHA1, localED2K)
				return nil, nil, nil
			}
		}
	}

	if uploadResult == nil {
		u.updateFileProgress(taskIndex, fileIndex, StatusUploading, "普通上传中")
		uploadResult, err = uploadFileNormal(ctx, d, targetDirID, lf.AbsPath, localSHA1, deferNormalUploadPickCode)
	}
	if err != nil {
		u.updateFileProgress(taskIndex, fileIndex, StatusFailed, fmt.Sprintf("上传失败: %v", err))
		u.incrementTaskFailed(taskIndex)
		u.logger.Errorf("[%s] 上传失败 %s: %v", task.Name, lf.RelPath, err)
		u.recordUploadForTask(task, fileName, lf.AbsPath, task.RemotePath, lf.Size, localSHA1, localED2K, "failed", "", fmt.Sprintf("上传失败: %v", err))
		if shouldAbortUploadBatch(err) {
			return nil, nil, err
		}
		return nil, nil, nil
	}

	candidate := u.finishUploadSuccess(ctx, d, cfg, taskIndex, fileIndex, task, lf, targetDirID, localSHA1, localED2K, uploadResult, manifest, triggeredDirHooks)
	return candidate, nil, nil
}

func (u *Uploader) markRapidOnlySkipped(taskIndex, fileIndex int, task gcfg.UploadTask, lf FileEntry, localSHA1, localED2K string) {
	const msg = "秒传未命中（仅秒传模式，已跳过普通上传）"
	u.updateFileProgress(taskIndex, fileIndex, StatusSkipped, msg)
	u.mu.Lock()
	if progress := u.progress[taskIndex]; progress != nil {
		progress.Skipped++
	}
	u.mu.Unlock()
	u.logger.Infof("[%s] %s: %s", task.Name, msg, lf.RelPath)
	u.recordUploadForTask(task, filepath.Base(lf.RelPath), lf.AbsPath, task.RemotePath, lf.Size, localSHA1, localED2K, "skipped", "rapid", msg)
}

func (u *Uploader) finishUploadSuccess(ctx context.Context, d UploadDriver, cfg *gcfg.Config, taskIndex, fileIndex int, task gcfg.UploadTask, lf FileEntry, targetDirID, localSHA1, localED2K string, uploadResult *vfs.UploadResult, manifest *uploadManifest, triggeredDirHooks map[string]struct{}) *uploadStrmCandidate {
	fileName := filepath.Base(lf.RelPath)
	uploadType := "normal"
	statusMsg := "上传成功"
	if uploadResult != nil && uploadResult.IsRapid {
		uploadType = "rapid"
		statusMsg = "秒传成功"
	}

	u.updateFileProgress(taskIndex, fileIndex, StatusUploaded, statusMsg)
	u.mu.Lock()
	if progress := u.progress[taskIndex]; progress != nil {
		progress.Completed++
	}
	u.mu.Unlock()
	u.logger.Infof("[%s] %s: %s", task.Name, statusMsg, lf.RelPath)
	pickCode := ""
	if uploadResult != nil {
		pickCode = uploadResult.PickCode
	}
	u.recordUploadForTask(task, fileName, lf.AbsPath, task.RemotePath, lf.Size, localSHA1, localED2K, "uploaded", uploadType, statusMsg)
	u.rememberUploadedFile(manifest, task, lf, localSHA1, "uploaded", localED2K, pickCode)
	u.maybeFlushUploadManifest(task.LocalPath, manifest)
	u.cleanupLocalFileAfterUpload(task, lf)
	if uploadType == "normal" {
		return &uploadStrmCandidate{
			RelPath:     lf.RelPath,
			RemotePath:  uploadRemoteFilePath(task.RemotePath, lf.RelPath),
			TargetDirID: targetDirID,
			FileName:    fileName,
			PickCode:    pickCode,
		}
	}
	u.generateStrmIfNeededWithConfigAndHooks(ctx, d, cfg, task, lf.RelPath, targetDirID, fileName, pickCode, triggeredDirHooks)
	return nil
}

func (u *Uploader) processDeferredRapidUploads(
	ctx context.Context,
	d UploadDriver,
	cfg *gcfg.Config,
	taskIndex int,
	task gcfg.UploadTask,
	queuePtr *[]deferredRapidUpload,
	normalUploadStrm *[]uploadStrmCandidate,
	deferNormalUploadPickCode bool,
	manifest *uploadManifest,
	triggeredDirHooks map[string]struct{},
	inbox *runningTaskInbox,
	ingestDynamicPaths func([]string) bool,
) bool {
	rapidMode, cooldowns := resolveRapidCooldownPolicy(task)
	var wakeCh <-chan struct{}
	if inbox != nil {
		wakeCh = inbox.notify
	}

	for len(*queuePtr) > 0 {
		if err := ctx.Err(); err != nil {
			u.logger.Infof("[%s] 上传任务已取消: %v", task.Name, err)
			return false
		}

		// 先消费动态并入的新文件，确保新资源优先尝试秒传、绝不被冷却中文件阻塞。
		if extra := u.drainRunningTaskInbox(inbox); len(extra) > 0 && ingestDynamicPaths != nil {
			if ingestDynamicPaths(extra) {
				return ctx.Err() == nil
			}
		}

		queue := *queuePtr
		if len(queue) == 0 {
			break
		}

		// 选取最早到期的队尾项（若均无需等待则保持 FIFO 顺序）。
		bestIdx := 0
		for i := 1; i < len(queue); i++ {
			if queue[i].RetryAt.Before(queue[bestIdx].RetryAt) {
				bestIdx = i
			}
		}
		item := queue[bestIdx]
		*queuePtr = append(queue[:bestIdx], queue[bestIdx+1:]...)

		if wait := time.Until(item.RetryAt); wait > 0 {
			// 休眠前先将已完成普通上传的 STRM 与本地缓存落盘，避免被冷却期延迟。
			if normalUploadStrm != nil && len(*normalUploadStrm) > 0 {
				u.generateStrmForNormalUploadsWithConfigAndHooks(ctx, d, cfg, task, *normalUploadStrm, triggeredDirHooks)
				*normalUploadStrm = nil
			}
			if manifest != nil && manifest.dirty {
				u.saveUploadManifest(task.LocalPath, manifest)
			}

			waitMsg := fmt.Sprintf("秒传冷却等待中（剩余 %s）", formatCooldown(wait.Round(time.Second)))
			u.updateFileProgress(taskIndex, item.FileIndex, StatusPending, waitMsg)
			u.logger.Infof("[%s] %s: %s", task.Name, waitMsg, item.File.RelPath)
			woken, err := sleepWithContextOrWake(ctx, wait, wakeCh)
			if err != nil {
				u.logger.Infof("[%s] 上传任务已取消: %v", task.Name, err)
				return false
			}
			if woken {
				// 冷却尚未到期，放回队列并立即优先处理新并入文件。
				*queuePtr = append(*queuePtr, item)
				continue
			}
		}

		if stat, statErr := os.Stat(item.File.AbsPath); statErr != nil || stat.Size() != item.File.Size || (!item.File.ModTime.IsZero() && !stat.ModTime().Equal(item.File.ModTime)) {
			u.updateFileProgress(taskIndex, item.FileIndex, StatusSkipped, "文件已变更或不存在，跳过本次上传")
			u.mu.Lock()
			if progress := u.progress[taskIndex]; progress != nil {
				progress.Skipped++
			}
			u.mu.Unlock()
			u.logger.Infof("[%s] 队尾任务跳过（文件已变更或不存在）: %s", task.Name, item.File.RelPath)
			continue
		}

		fileName := filepath.Base(item.File.RelPath)

		// 延迟冷却模式：仍有冷却轮次时先重试一次秒传（复用已缓存 SHA1，无需重复读盘）。
		if rapidMode == gcfg.UploadRapidCooldownDeferred && item.NextRound < len(cooldowns) {
			roundNum := item.NextRound + 2
			totalRounds := len(cooldowns) + 1
			msg := fmt.Sprintf("秒传冷却重试中（第 %d/%d 轮）", roundNum, totalRounds)
			u.updateFileProgress(taskIndex, item.FileIndex, StatusUploading, msg)
			u.logger.Infof("[%s] %s: %s", task.Name, msg, item.File.RelPath)

			res, ok, err := tryRapidUploadOnce(ctx, d, item.TargetDirID, item.File.AbsPath, item.LocalSHA1)
			if err != nil {
				u.updateFileProgress(taskIndex, item.FileIndex, StatusFailed, fmt.Sprintf("秒传失败: %v", err))
				u.incrementTaskFailed(taskIndex)
				u.logger.Errorf("[%s] 秒传失败 %s: %v", task.Name, item.File.RelPath, err)
				u.recordUploadForTask(task, fileName, item.File.AbsPath, task.RemotePath, item.File.Size, item.LocalSHA1, item.LocalED2K, "failed", "rapid", fmt.Sprintf("秒传失败: %v", err))
				if shouldAbortUploadBatch(err) {
					u.logger.Warnf("[%s] 检测到云端限流/日预算或风控阻断，提前中止本轮剩余上传: %v", task.Name, err)
					u.markRemainingPendingAborted(taskIndex, "触发云端限流/日预算保护，已中止本轮剩余上传")
					return true
				}
				continue
			}
			if ok {
				u.finishUploadSuccess(ctx, d, cfg, taskIndex, item.FileIndex, task, item.File, item.TargetDirID, item.LocalSHA1, item.LocalED2K, res, manifest, triggeredDirHooks)
				continue
			}

			item.NextRound++
			if item.NextRound < len(cooldowns) {
				nextCooldown := cooldowns[item.NextRound]
				item.RetryAt = time.Now().Add(nextCooldown)
				deferMsg := fmt.Sprintf("秒传未命中，已重新排入队尾（%s 后重试）", formatCooldown(nextCooldown))
				u.updateFileProgress(taskIndex, item.FileIndex, StatusPending, deferMsg)
				u.logger.Infof("[%s] %s: %s", task.Name, deferMsg, item.File.RelPath)
				*queuePtr = append(*queuePtr, item)
				continue
			}
		}

		// 冷却轮次用尽或立即回退模式：转普通上传。
		u.updateFileProgress(taskIndex, item.FileIndex, StatusUploading, "秒传未命中，普通上传中")
		u.logger.Infof("[%s] 秒传未命中，转普通上传: %s", task.Name, item.File.RelPath)
		uploadResult, err := uploadFileNormal(ctx, d, item.TargetDirID, item.File.AbsPath, item.LocalSHA1, deferNormalUploadPickCode)
		if err != nil {
			u.updateFileProgress(taskIndex, item.FileIndex, StatusFailed, fmt.Sprintf("上传失败: %v", err))
			u.incrementTaskFailed(taskIndex)
			u.logger.Errorf("[%s] 上传失败 %s: %v", task.Name, item.File.RelPath, err)
			u.recordUploadForTask(task, fileName, item.File.AbsPath, task.RemotePath, item.File.Size, item.LocalSHA1, item.LocalED2K, "failed", "", fmt.Sprintf("上传失败: %v", err))
			if shouldAbortUploadBatch(err) {
				u.logger.Warnf("[%s] 检测到云端限流/日预算或风控阻断，提前中止本轮剩余上传: %v", task.Name, err)
				u.markRemainingPendingAborted(taskIndex, "触发云端限流/日预算保护，已中止本轮剩余上传")
				return true
			}
			continue
		}

		if candidate := u.finishUploadSuccess(ctx, d, cfg, taskIndex, item.FileIndex, task, item.File, item.TargetDirID, item.LocalSHA1, item.LocalED2K, uploadResult, manifest, triggeredDirHooks); candidate != nil && normalUploadStrm != nil {
			*normalUploadStrm = append(*normalUploadStrm, *candidate)
		}
		if len(*queuePtr) > 0 {
			if _, err := sleepWithContextOrWake(ctx, uploadFileInterval, wakeCh); err != nil {
				u.logger.Infof("[%s] 上传任务已取消: %v", task.Name, err)
				return false
			}
		}
	}

	return false
}

func resolveRapidCooldownPolicy(task gcfg.UploadTask) (string, []time.Duration) {
	mode := gcfg.NormalizeRapidCooldownMode(task.RapidCooldownMode, task.RapidCooldownMinutes)
	if mode != gcfg.UploadRapidCooldownDeferred {
		return mode, nil
	}
	if mins := gcfg.NormalizeRapidCooldownMinutes(task.RapidCooldownMinutes); len(mins) > 0 {
		out := make([]time.Duration, 0, len(mins))
		for _, m := range mins {
			out = append(out, time.Duration(m)*time.Minute)
		}
		return mode, out
	}
	return mode, rapidUploadCooldowns
}

func tryRapidUploadOnce(ctx context.Context, d UploadDriver, dirID, localPath, localSHA1 string) (*vfs.UploadResult, bool, error) {
	if hDrv, ok := d.(rapidUploadWithHashDriver); ok {
		return hDrv.TryRapidUploadWithHash(ctx, dirID, localPath, localSHA1)
	}
	return d.TryRapidUpload(ctx, dirID, localPath)
}

func uploadFileNormal(ctx context.Context, d UploadDriver, dirID, localPath, localSHA1 string, deferPickCode bool) (*vfs.UploadResult, error) {
	if hDrv, ok := d.(uploadWithHashDriver); ok {
		return hDrv.UploadFileWithHash(ctx, dirID, localPath, localSHA1, !deferPickCode)
	}
	if deferPickCode {
		if noPickDrv, ok := d.(uploadWithoutPickCodeDriver); ok {
			return noPickDrv.UploadFileWithoutPickCode(ctx, dirID, localPath)
		}
	}
	return d.UploadFile(ctx, dirID, localPath)
}

func (u *Uploader) tryRapidUploadWithPolicy(ctx context.Context, d UploadDriver, taskIndex int, fileIndex int, task gcfg.UploadTask, lf FileEntry, dirID string, localSHA1 string) (*vfs.UploadResult, error) {
	_, cooldowns := resolveRapidCooldownPolicy(task)
	totalRounds := len(cooldowns) + 1

	for round := 0; round < totalRounds; round++ {
		msg := fmt.Sprintf("秒传尝试中（第 %d/%d 轮）", round+1, totalRounds)
		if totalRounds == 1 {
			msg = "秒传尝试中"
		}
		u.updateFileProgress(taskIndex, fileIndex, StatusUploading, msg)
		u.logger.Infof("[%s] %s: %s", task.Name, msg, lf.RelPath)

		result, ok, err := tryRapidUploadOnce(ctx, d, dirID, lf.AbsPath, localSHA1)
		if err != nil {
			u.updateFileProgress(taskIndex, fileIndex, StatusUploading, fmt.Sprintf("%s 失败: %v", msg, err))
			u.logger.Warnf("[%s] %s 失败: %s: %v", task.Name, msg, lf.RelPath, err)
			return nil, err
		}
		if ok {
			return result, nil
		}

		if round < len(cooldowns) {
			cooldown := cooldowns[round]
			waitMsg := fmt.Sprintf("秒传未命中，冷却 %s 后重试", formatCooldown(cooldown))
			u.updateFileProgress(taskIndex, fileIndex, StatusUploading, waitMsg)
			u.logger.Infof("[%s] %s: %s", task.Name, waitMsg, lf.RelPath)
			if err := sleepWithContext(ctx, cooldown); err != nil {
				return nil, err
			}
		}
	}

	u.updateFileProgress(taskIndex, fileIndex, StatusUploading, "秒传未命中，转普通上传")
	u.logger.Infof("[%s] 秒传未命中，转普通上传: %s", task.Name, lf.RelPath)
	return nil, nil
}

func (u *Uploader) recordUpload(taskName, fileName, filePath, remotePath string, fileSize int64, sha1, status, uploadType, message string) {
	u.recordUploadWithED2K(taskName, fileName, filePath, remotePath, fileSize, sha1, "", status, uploadType, message)
}

func (u *Uploader) recordUploadWithED2K(taskName, fileName, filePath, remotePath string, fileSize int64, sha1, ed2kLink, status, uploadType, message string) {
	u.recordUploadWithMeta(taskName, "", fileName, filePath, remotePath, fileSize, sha1, ed2kLink, status, uploadType, message)
}

func (u *Uploader) recordUploadForTask(task gcfg.UploadTask, fileName, filePath, remotePath string, fileSize int64, sha1, ed2kLink, status, uploadType, message string) {
	u.recordUploadWithMeta(task.Name, uploadTaskDriverKey(task), fileName, filePath, remotePath, fileSize, sha1, ed2kLink, status, uploadType, message)
}

func (u *Uploader) recordUploadWithMeta(taskName, driverName, fileName, filePath, remotePath string, fileSize int64, sha1, ed2kLink, status, uploadType, message string) {
	if u.store == nil {
		return
	}
	if err := u.store.RecordUploadWithMeta(taskName, driverName, fileName, filePath, remotePath, fileSize, sha1, ed2kLink, status, uploadType, message); err != nil {
		u.logger.Warnf("[%s] 写入上传记录失败: %v", taskName, err)
	}
}

func (u *Uploader) notifyUploadDirCompleteOnce(storageName string, task gcfg.UploadTask, triggered map[string]struct{}) {
	u.mu.Lock()
	onUploadDir := u.onUploadDirComplete
	u.mu.Unlock()
	if onUploadDir == nil {
		return
	}
	driverKey := firstNonEmptyUpload(storageName, task.DriverName)
	dirKey := driverKey + "\x00" + normalizeRemotePath(task.RemotePath)
	if triggered != nil {
		if _, already := triggered[dirKey]; already {
			return
		}
		triggered[dirKey] = struct{}{}
	}
	go onUploadDir(context.Background(), driverKey, task.RemotePath)
}

func (u *Uploader) collectOrGenerateStrm(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, task gcfg.UploadTask, relPath, targetDirID, fileName, pickCode string, batchedStrm map[int][]string, triggerDirHook bool, triggeredDirHooks map[string]struct{}) {
	if !task.GenerateStrm {
		return
	}
	if cfg == nil {
		loaded, err := u.reloadConfig()
		if err != nil {
			u.logger.Warnf("[%s] 读取配置失败，跳过 STRM 生成: %v", task.Name, err)
			return
		}
		cfg = loaded
	}
	if !cfg.Strm.MediaExtMap()[strings.ToLower(filepath.Ext(relPath))] {
		return
	}
	if task.RemotePath == "" || strings.TrimSpace(cfg.System.Host) == "" || strings.Contains(cfg.System.Host, "请填写") {
		return
	}
	remotePath := uploadRemoteFilePath(task.RemotePath, relPath)
	storageName, storageType := driverStorageMeta(drv)
	matches := matchingUploadStrmTasksForDriver(cfg, remotePath, task, storageName, storageType)
	if len(matches) == 0 {
		if triggerDirHook {
			u.notifyUploadDirCompleteOnce(storageName, task, triggeredDirHooks)
		}
		return
	}
	if batchedStrm == nil {
		u.generateStrmIfNeededWithConfigAndHooks(ctx, drv, cfg, task, relPath, targetDirID, fileName, pickCode, triggeredDirHooks)
		return
	}
	for _, match := range matches {
		if expectedStrmAlreadyExists(cfg, match.Task, remotePath) {
			continue
		}
		batchedStrm[match.Index] = append(batchedStrm[match.Index], remotePath)
	}
}

func (u *Uploader) generateStrmIfNeeded(ctx context.Context, drv UploadDriver, task gcfg.UploadTask, relPath, targetDirID, fileName, pickCode string) {
	u.generateStrmIfNeededWithConfigAndHooks(ctx, drv, nil, task, relPath, targetDirID, fileName, pickCode, nil)
}

func (u *Uploader) generateStrmIfNeededWithConfig(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, task gcfg.UploadTask, relPath, targetDirID, fileName, pickCode string) {
	u.generateStrmIfNeededWithConfigAndHooks(ctx, drv, cfg, task, relPath, targetDirID, fileName, pickCode, nil)
}

func (u *Uploader) generateStrmIfNeededWithConfigAndHooks(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, task gcfg.UploadTask, relPath, targetDirID, fileName, pickCode string, triggeredDirHooks map[string]struct{}) {
	if !task.GenerateStrm {
		return
	}
	if cfg == nil {
		loaded, err := u.reloadConfig()
		if err != nil {
			u.logger.Warnf("[%s] 读取配置失败，跳过 STRM 生成: %v", task.Name, err)
			return
		}
		cfg = loaded
	}
	if !cfg.Strm.MediaExtMap()[strings.ToLower(filepath.Ext(relPath))] {
		return
	}
	if task.RemotePath == "" {
		u.logger.Warnf("[%s] 远程路径为空，跳过 STRM 生成", task.Name)
		return
	}
	if strings.TrimSpace(cfg.System.Host) == "" || strings.Contains(cfg.System.Host, "请填写") {
		u.logger.Warnf("[%s] system.host 未配置，跳过 STRM 生成", task.Name)
		return
	}
	remotePath := uploadRemoteFilePath(task.RemotePath, relPath)
	storageName, storageType := driverStorageMeta(drv)
	matches := matchingUploadStrmTasksForDriver(cfg, remotePath, task, storageName, storageType)
	u.mu.Lock()
	strmRunner := u.strmRunner
	u.mu.Unlock()

	if len(matches) == 0 {
		u.notifyUploadDirCompleteOnce(storageName, task, triggeredDirHooks)
		u.logger.Warnf("[%s] 上传后的远程路径未匹配任何启用的 STRM 任务，跳过生成: %s", task.Name, remotePath)
		return
	}

	for _, match := range matches {
		if strmRunner != nil {
			if expectedStrmAlreadyExists(cfg, match.Task, remotePath) {
				continue
			}
			if err := strmRunner(ctx, match.Index, []string{remotePath}); err != nil {
				u.logger.Warnf("[%s] 排队生成 STRM 失败，任务 #%d (%s): %v", task.Name, match.Index, match.Task.Name, err)
			}
			continue
		}
		resolvedName, resolvedType := resolveUploadStrmTargetStorage(cfg, match.Task, storageName, storageType)
		taskPickCode := pickCode
		if !isCustomVFSStorage(resolvedType) && strmTaskUsesPickCode(match.Task) && taskPickCode == "" {
			if expectedStrmAlreadyExists(cfg, match.Task, remotePath) {
				continue
			}
			if targetDirID != "" {
				resolved, err := resolveUploadedPickCode(ctx, drv, targetDirID, fileName)
				if err != nil {
					u.logger.Warnf("[%s] 获取上传文件 pickCode 失败，跳过 STRM 任务 #%d (%s): %v", task.Name, match.Index, match.Task.Name, err)
					continue
				}
				taskPickCode = resolved
			} else if pathDrv, ok := drv.(interface {
				GetFileByPath(ctx context.Context, path string) (*vfs.File, error)
			}); ok && pathDrv != nil {
				if existingFile, err := pathDrv.GetFileByPath(ctx, remotePath); err == nil && existingFile != nil && existingFile.PickCode != "" {
					taskPickCode = existingFile.PickCode
				}
			}
		}
		if err := writeUploadStrmWithStorage(cfg, match.Task, remotePath, task.Name, cfg.RedirectHostForPort(match.Task.RedirectPort), taskPickCode, resolvedName, resolvedType, u.logger); err != nil {
			u.logger.Warnf("[%s] 生成 STRM 失败，任务 #%d (%s): %v", task.Name, match.Index, match.Task.Name, err)
		}
	}
}

func (u *Uploader) generateStrmForNormalUploads(ctx context.Context, drv UploadDriver, task gcfg.UploadTask, candidates []uploadStrmCandidate) {
	u.generateStrmForNormalUploadsWithConfigAndHooks(ctx, drv, nil, task, candidates, nil)
}

func (u *Uploader) generateStrmForNormalUploadsWithConfig(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, task gcfg.UploadTask, candidates []uploadStrmCandidate) {
	u.generateStrmForNormalUploadsWithConfigAndHooks(ctx, drv, cfg, task, candidates, nil)
}

func (u *Uploader) generateStrmForNormalUploadsWithConfigAndHooks(ctx context.Context, drv UploadDriver, cfg *gcfg.Config, task gcfg.UploadTask, candidates []uploadStrmCandidate, triggeredDirHooks map[string]struct{}) {
	if len(candidates) == 0 || !task.GenerateStrm {
		return
	}
	if len(candidates) < normalUploadStrmFullGenerationThreshold {
		for _, candidate := range candidates {
			u.generateStrmIfNeededWithConfigAndHooks(ctx, drv, cfg, task, candidate.RelPath, candidate.TargetDirID, candidate.FileName, candidate.PickCode, triggeredDirHooks)
		}
		return
	}

	if cfg == nil {
		loaded, err := u.reloadConfig()
		if err != nil {
			u.logger.Warnf("[%s] 读取配置失败，跳过批量 STRM 生成: %v", task.Name, err)
			return
		}
		cfg = loaded
	}
	if strings.TrimSpace(cfg.System.Host) == "" || strings.Contains(cfg.System.Host, "请填写") {
		u.logger.Warnf("[%s] system.host 未配置，跳过批量 STRM 生成", task.Name)
		return
	}

	mediaExts := cfg.Strm.MediaExtMap()
	storageName, storageType := driverStorageMeta(drv)
	matched := make(map[int]uploadStrmTaskMatch)
	matchedPaths := make(map[int][]string)
	matchedEntries := make(map[int][]strm.MediaEntry)
	hasMediaCandidate := false
	for _, candidate := range candidates {
		if !mediaExts[strings.ToLower(filepath.Ext(candidate.RemotePath))] {
			continue
		}
		hasMediaCandidate = true
		for _, match := range matchingUploadStrmTasksForDriver(cfg, candidate.RemotePath, task, storageName, storageType) {
			matched[match.Index] = match
			matchedPaths[match.Index] = append(matchedPaths[match.Index], candidate.RemotePath)
			matchedEntries[match.Index] = append(matchedEntries[match.Index], strm.MediaEntry{
				Path:     candidate.RemotePath,
				PickCode: candidate.PickCode,
			})
		}
	}
	if len(matched) == 0 {
		if hasMediaCandidate {
			u.notifyUploadDirCompleteOnce(storageName, task, triggeredDirHooks)
		}
		u.logger.Warnf("[%s] 普通上传文件未匹配任何启用的 STRM 任务，跳过批量生成", task.Name)
		return
	}

	u.mu.Lock()
	strmRunner := u.strmRunner
	u.mu.Unlock()

	indexes := make([]int, 0, len(matched))
	for index := range matched {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)

	if strmRunner != nil {
		u.logger.Infof("[%s] 普通上传文件 %d 个，按增量条目批量排队生成 STRM（避免全库扫描）", task.Name, len(candidates))
		for _, index := range indexes {
			match := matched[index]
			if err := strmRunner(ctx, index, matchedPaths[index]); err != nil {
				u.logger.Warnf("[%s] 批量增量生成 STRM 任务 #%d (%s) 失败: %v", task.Name, index, match.Task.Name, err)
			}
		}
		return
	}

	genDrv, ok := drv.(uploadStrmGenerateDriver)
	if !ok {
		u.logger.Warnf("[%s] 当前上传驱动不支持 STRM 任务批量生成，退回逐文件生成", task.Name)
		for _, candidate := range candidates {
			u.generateStrmIfNeededWithConfigAndHooks(ctx, drv, cfg, task, candidate.RelPath, candidate.TargetDirID, candidate.FileName, candidate.PickCode, triggeredDirHooks)
		}
		return
	}

	u.logger.Infof("[%s] 普通上传文件 %d 个，按增量条目批量生成 STRM（避免全库扫描）", task.Name, len(candidates))
	for _, index := range indexes {
		match := matched[index]
		resolvedName, resolvedType := resolveUploadStrmTargetStorage(cfg, match.Task, storageName, storageType)
		if err := u.runMatchedStrmTaskForEntries(ctx, genDrv, cfg, match.Task, task.Name, index, resolvedName, resolvedType, matchedEntries[index]); err != nil {
			u.logger.Warnf("[%s] 批量生成 STRM 任务 #%d (%s) 失败: %v", task.Name, index, match.Task.Name, err)
		}
	}
}

func (u *Uploader) shouldDeferNormalUploadPickCode(task gcfg.UploadTask, pendingFiles []indexedFile) bool {
	return u.shouldDeferNormalUploadPickCodeWithConfig(nil, task, pendingFiles)
}

func (u *Uploader) shouldDeferNormalUploadPickCodeWithConfig(cfg *gcfg.Config, task gcfg.UploadTask, pendingFiles []indexedFile) bool {
	if !task.GenerateStrm || len(pendingFiles) < normalUploadStrmFullGenerationThreshold {
		return false
	}
	if cfg == nil {
		loaded, err := u.reloadConfig()
		if err != nil {
			return false
		}
		cfg = loaded
	}
	if strings.TrimSpace(cfg.System.Host) == "" || strings.Contains(cfg.System.Host, "请填写") {
		return false
	}
	mediaExts := cfg.Strm.MediaExtMap()
	matchedCount := 0
	for _, item := range pendingFiles {
		remotePath := uploadRemoteFilePath(task.RemotePath, item.File.RelPath)
		if !mediaExts[strings.ToLower(filepath.Ext(remotePath))] {
			continue
		}
		if len(matchingUploadStrmTasks(cfg, remotePath)) == 0 {
			continue
		}
		matchedCount++
		if matchedCount >= normalUploadStrmFullGenerationThreshold {
			return true
		}
	}
	return false
}

func (u *Uploader) runMatchedStrmTaskForEntries(ctx context.Context, drv uploadStrmGenerateDriver, cfg *gcfg.Config, task gcfg.StrmTask, uploadTaskName string, taskIndex int, storageName, storageType string, entries []strm.MediaEntry) error {
	outputDir := task.OutputDir
	if outputDir == "" {
		outputDir = cfg.Strm.OutputDir
	}
	if outputDir == "" {
		return fmt.Errorf("STRM 任务未配置输出目录，且全局 STRM 输出目录为空")
	}
	taskCfg := strm.TaskConfig{
		Name:             task.Name,
		Path:             task.Path,
		Mode:             task.Mode,
		OutputDir:        task.OutputDir,
		StripPrefix:      task.StripPrefix,
		StrmFormat:       task.StrmFormat,
		StorageName:      storageName,
		StorageType:      storageType,
		DownloadMetadata: task.DownloadMetadata,
	}
	genCfg := strm.GenConfig{
		RedirectHost:   cfg.RedirectHostForPort(task.RedirectPort),
		APIDelayMs:     cfg.Strm.APIDelayMs,
		MediaExtMap:    cfg.Strm.MediaExtMap(),
		MetadataExtMap: cfg.Strm.MetadataExtMap(),
	}
	logFn := func(format string, args ...interface{}) {
		if u.logger != nil {
			u.logger.Infof("[%s][STRM任务#%d] "+format, append([]interface{}{uploadTaskName, taskIndex}, args...)...)
		}
	}
	stats, err := strm.GenerateForEntries(ctx, drv, task.Path, outputDir, entries, taskCfg, genCfg, logFn)
	if err != nil {
		return err
	}
	if u.logger != nil && stats != nil {
		u.logger.Infof("[%s] STRM 任务 #%d (%s) 增量生成完成: 媒体=%d 新增=%d 覆盖=%d 跳过=%d 失败=%d",
			uploadTaskName, taskIndex, task.Name, stats.MediaTotal, stats.Created, stats.Overwritten, stats.Skipped, stats.Failed)
	}
	return nil
}

func (u *Uploader) runMatchedStrmTask(ctx context.Context, drv uploadStrmGenerateDriver, cfg *gcfg.Config, task gcfg.StrmTask, uploadTaskName string, taskIndex int, storageName, storageType string) error {
	u.mu.Lock()
	strmRunner := u.strmRunner
	u.mu.Unlock()
	if strmRunner != nil {
		return strmRunner(ctx, taskIndex, nil)
	}
	outputDir := task.OutputDir
	if outputDir == "" {
		outputDir = cfg.Strm.OutputDir
	}
	if outputDir == "" {
		return fmt.Errorf("STRM 任务未配置输出目录，且全局 STRM 输出目录为空")
	}
	taskCfg := strm.TaskConfig{
		Name:             task.Name,
		Path:             task.Path,
		Mode:             task.Mode,
		OutputDir:        task.OutputDir,
		StripPrefix:      task.StripPrefix,
		StrmFormat:       task.StrmFormat,
		StorageName:      storageName,
		StorageType:      storageType,
		DownloadMetadata: task.DownloadMetadata,
	}
	genCfg := strm.GenConfig{
		RedirectHost:   cfg.RedirectHostForPort(task.RedirectPort),
		APIDelayMs:     cfg.Strm.APIDelayMs,
		MediaExtMap:    cfg.Strm.MediaExtMap(),
		MetadataExtMap: cfg.Strm.MetadataExtMap(),
	}
	logFn := func(format string, args ...interface{}) {
		if u.logger != nil {
			u.logger.Infof("[%s][STRM任务#%d] "+format, append([]interface{}{uploadTaskName, taskIndex}, args...)...)
		}
	}
	stats, err := strm.GenerateForPath(ctx, drv, task.Path, outputDir, taskCfg, genCfg, logFn)
	if err != nil {
		return err
	}
	if u.logger != nil && stats != nil {
		u.logger.Infof("[%s] STRM 任务 #%d (%s) 批量生成完成: 媒体=%d 新增=%d 覆盖=%d 跳过=%d 失败=%d",
			uploadTaskName, taskIndex, task.Name, stats.MediaTotal, stats.Created, stats.Overwritten, stats.Skipped, stats.Failed)
	}
	return nil
}

type uploadStrmTaskMatch struct {
	Index int
	Task  gcfg.StrmTask
}

func matchingUploadStrmTasks(cfg *gcfg.Config, remotePath string) []uploadStrmTaskMatch {
	if cfg == nil {
		return nil
	}
	var matches []uploadStrmTaskMatch
	for i, task := range cfg.Strm.Tasks {
		if !task.Enabled {
			continue
		}
		if isRemotePathWithin(remotePath, task.Path) {
			matches = append(matches, uploadStrmTaskMatch{Index: i, Task: task})
		}
	}
	return matches
}

func strmTaskUsesPickCode(task gcfg.StrmTask) bool {
	format := strings.ToLower(strings.TrimSpace(task.StrmFormat))
	return format != "path"
}

func resolveUploadedPickCode(ctx context.Context, drv UploadDriver, targetDirID, fileName string) (string, error) {
	if drv == nil {
		return "", fmt.Errorf("上传驱动为空")
	}
	files, err := drv.ListFiles(ctx, targetDirID)
	if err != nil {
		return "", err
	}
	for _, file := range files {
		if file.Name == fileName {
			if file.PickCode == "" {
				return "", fmt.Errorf("文件缺少 pickCode: %s", fileName)
			}
			return file.PickCode, nil
		}
	}
	return "", fmt.Errorf("上传文件未在目标目录中找到: %s", fileName)
}

func uploadRemoteFilePath(remoteRoot, relPath string) string {
	root := normalizeRemotePath(remoteRoot)
	rel := normalizeRemotePath(strings.ReplaceAll(relPath, "\\", "/"))
	if root == "" {
		return rel
	}
	if rel == "" {
		return root
	}
	return root + "/" + rel
}

func writeUploadStrmWithTask(cfg *gcfg.Config, task gcfg.StrmTask, remotePath, uploadTaskName, redirectHost, pickCode string, logger *zap.SugaredLogger) error {
	return writeUploadStrmWithStorage(cfg, task, remotePath, uploadTaskName, redirectHost, pickCode, "", "", logger)
}

func writeUploadStrmWithStorage(cfg *gcfg.Config, task gcfg.StrmTask, remotePath, uploadTaskName, redirectHost, pickCode, storageName, storageType string, logger *zap.SugaredLogger) error {
	cleanRoot := normalizeRemotePath(task.Path)
	if cleanRoot == "" {
		return fmt.Errorf("所选 STRM 任务缺少来源路径")
	}
	if !isRemotePathWithin(remotePath, cleanRoot) {
		return fmt.Errorf("上传后的远程路径不在所选 STRM 任务来源目录内: %s 不属于 %s", remotePath, cleanRoot)
	}
	outputDir := task.OutputDir
	if outputDir == "" {
		outputDir = cfg.Strm.OutputDir
	}
	if outputDir == "" {
		return fmt.Errorf("所选 STRM 任务未配置输出目录，且全局 STRM 输出目录为空")
	}
	mode := task.Mode
	if mode == "" {
		mode = "skip"
	}
	logFn := func(format string, args ...interface{}) {
		if logger != nil {
			logger.Infof("[%s] "+format, append([]interface{}{uploadTaskName}, args...)...)
		}
	}
	isCustomStorage := isCustomVFSStorage(storageType)
	preferPickCode := !isCustomStorage && strmTaskUsesPickCode(task)
	entry := strm.MediaEntry{Path: remotePath, PickCode: pickCode}
	if isCustomStorage {
		entry.StorageName = strings.TrimSpace(storageName)
		entry.PickCode = ""
	} else if preferPickCode && pickCode == "" {
		if strings.EqualFold(mode, "skip") {
			if relStrm, err := strmpath.ExpectedStrmRelPath(remotePath, cleanRoot, task.StripPrefix); err == nil && relStrm != "" {
				if _, statErr := os.Stat(filepath.Join(outputDir, filepath.FromSlash(relStrm))); statErr == nil {
					return nil
				}
			}
		}
		return fmt.Errorf("所选 STRM 任务为 pickcode 形式，但上传文件缺少 pickCode")
	}
	created, skipped, overwritten, failed, _ := strm.WriteStrmFilesDetailed(
		redirectHost,
		mode,
		task.StripPrefix,
		[]strm.MediaEntry{entry},
		outputDir,
		cleanRoot,
		preferPickCode,
		logFn,
	)
	if failed > 0 {
		return fmt.Errorf("写入失败=%d", failed)
	}
	if logger != nil {
		logger.Infof("[%s] 已按 STRM 任务生成 STRM: %s (新建=%d, 跳过=%d, 覆盖=%d)", uploadTaskName, remotePath, created, skipped, overwritten)
	}
	return nil
}

func driverStorageMeta(d UploadDriver) (storageName, storageType string) {
	meta, ok := d.(uploadDriverStorageMeta)
	if !ok || meta == nil {
		return "", ""
	}
	return strings.TrimSpace(meta.GetAccountName()), strings.ToLower(strings.TrimSpace(string(meta.Kind())))
}

func isCustomVFSStorage(storageType string) bool {
	t := strings.ToLower(strings.TrimSpace(storageType))
	return t != "" && t != string(vfs.Kind115)
}

func supportsRapidUpload(d UploadDriver) bool {
	capDrv, ok := d.(rapidUploadCapability)
	if !ok || capDrv == nil {
		return true
	}
	return capDrv.SupportsRapidUpload()
}

func resolveUploadStrmTargetStorage(cfg *gcfg.Config, strmTask gcfg.StrmTask, fallbackName, fallbackType string) (string, string) {
	req := strings.TrimSpace(strmTask.DriverName)
	if req != "" && cfg != nil {
		if storage := cfg.FindStoragePluginByName(req); storage != nil && strings.EqualFold(strings.TrimSpace(storage.Name), req) {
			return strings.TrimSpace(storage.Name), strings.ToLower(strings.TrimSpace(storage.Type))
		}
		return req, ""
	}
	if strings.TrimSpace(fallbackName) != "" || strings.TrimSpace(fallbackType) != "" {
		return strings.TrimSpace(fallbackName), strings.ToLower(strings.TrimSpace(fallbackType))
	}
	return "", ""
}

func matchingUploadStrmTasksForDriver(cfg *gcfg.Config, remotePath string, uploadTask gcfg.UploadTask, storageName, storageType string) []uploadStrmTaskMatch {
	if cfg != nil && uploadTask.StrmTaskIndex > 0 && uploadTask.StrmTaskIndex < len(cfg.Strm.Tasks) {
		explicit := cfg.Strm.Tasks[uploadTask.StrmTaskIndex]
		if explicit.Enabled {
			return []uploadStrmTaskMatch{{Index: uploadTask.StrmTaskIndex, Task: explicit}}
		}
	}
	allMatches := matchingUploadStrmTasks(cfg, remotePath)
	if len(allMatches) == 0 {
		return nil
	}
	uploadReq := strings.TrimSpace(storageName)
	if uploadReq == "" {
		uploadReq = strings.TrimSpace(uploadTask.DriverName)
	}
	if uploadReq == "" {
		uploadReq = strings.TrimSpace(uploadTask.CookieName)
	}
	if uploadReq == "" && !isCustomVFSStorage(storageType) {
		return allMatches
	}
	filtered := make([]uploadStrmTaskMatch, 0, len(allMatches))
	for _, match := range allMatches {
		strmReq := strings.TrimSpace(match.Task.DriverName)
		if strmReq != "" && uploadReq != "" && !strings.EqualFold(strmReq, uploadReq) && (cfg == nil || !cfg.SameLogical115Account(strmReq, uploadReq)) {
			continue
		}
		filtered = append(filtered, match)
	}
	return filtered
}

func isRemotePathWithin(path, root string) bool {
	path = normalizeRemotePath(path)
	root = normalizeRemotePath(root)
	return root != "" && (path == root || strings.HasPrefix(path, root+"/"))
}

func firstNonEmptyUpload(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func formatCooldown(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%d 小时", int(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	}
	return d.String()
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	_, err := sleepWithContextOrWake(ctx, d, nil)
	return err
}

func sleepWithContextOrWake(ctx context.Context, d time.Duration, wakeCh <-chan struct{}) (bool, error) {
	if d <= 0 {
		return false, ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-wakeCh:
		return true, nil
	case <-timer.C:
		return false, nil
	}
}

func (u *Uploader) updateFileProgress(taskIndex int, fileIndex int, status FileStatus, message string) {
	u.mu.Lock()
	defer u.mu.Unlock()

	p, ok := u.progress[taskIndex]
	if !ok {
		return
	}

	if fileIndex >= 0 && fileIndex < len(p.Files) {
		p.Files[fileIndex].Status = status
		p.Files[fileIndex].Message = message
	}
}

func (u *Uploader) GetProgress(taskIndex int) *TaskProgress {
	u.mu.Lock()
	defer u.mu.Unlock()

	p, ok := u.progress[taskIndex]
	if !ok {
		return nil
	}

	cp := *p
	cp.Files = make([]FileEntry, len(p.Files))
	copy(cp.Files, p.Files)
	return &cp
}

func (u *Uploader) GetAllProgress() map[int]*TaskProgress {
	u.mu.Lock()
	defer u.mu.Unlock()

	result := make(map[int]*TaskProgress)
	for k, v := range u.progress {
		cp := *v
		cp.Files = make([]FileEntry, len(v.Files))
		copy(cp.Files, v.Files)
		result[k] = &cp
	}
	return result
}

func (u *Uploader) IsRunning(taskIndex int) bool {
	u.mu.Lock()
	defer u.mu.Unlock()

	_, ok := u.running[taskIndex]
	return ok
}

func (u *Uploader) HasRunningAtOrAfter(taskIndex int) bool {
	u.mu.Lock()
	defer u.mu.Unlock()

	for idx := range u.running {
		if idx >= taskIndex {
			return true
		}
	}
	return false
}

func (u *Uploader) RemoveTaskState(deletedIndex int) {
	u.mu.Lock()
	defer u.mu.Unlock()

	delete(u.progress, deletedIndex)
	nextProgress := make(map[int]*TaskProgress, len(u.progress))
	for idx, p := range u.progress {
		if idx > deletedIndex {
			nextProgress[idx-1] = p
		} else {
			nextProgress[idx] = p
		}
	}
	u.progress = nextProgress
}

func timePtr(t time.Time) *time.Time {
	return &t
}
