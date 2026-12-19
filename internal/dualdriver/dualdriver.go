package dualdriver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/httpx"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// DualDriver adapts unified vfs.Driver implementations (115, WebDAV, OpenList, etc.)
// to the storage-agnostic File/Upload/Stream contract consumed across Hexgate.
type DualDriver struct {
	vfsDriver vfs.Driver
	cdnClient *http.Client
}

// NewVFSDriver wraps any vfs.Driver for uniform use across Hexgate.
func NewVFSDriver(drv vfs.Driver) *DualDriver {
	return &DualDriver{vfsDriver: drv}
}

func (d *DualDriver) VFS() vfs.Driver {
	if d == nil {
		return nil
	}
	return d.vfsDriver
}

func (d *DualDriver) Kind() vfs.Kind {
	if d == nil || d.vfsDriver == nil {
		return ""
	}
	return d.vfsDriver.Kind()
}

func (d *DualDriver) HasStorage() bool {
	return d != nil && d.vfsDriver != nil
}

// CDNClient returns the HTTP client suitable for streaming downloads.
func (d *DualDriver) CDNClient() *http.Client {
	if d != nil {
		if d.cdnClient != nil {
			return d.cdnClient
		}
		if provider, ok := d.vfsDriver.(vfs.CDNClientProvider); ok {
			if c := provider.CDNClient(); c != nil {
				return c
			}
		}
	}
	return httpx.Streaming()
}

func (d *DualDriver) LastDownloadDriverType() string {
	if d == nil || d.vfsDriver == nil {
		return ""
	}
	if reporter, ok := d.vfsDriver.(interface{ LastDownloadDriverType() string }); ok {
		if kind := reporter.LastDownloadDriverType(); kind != "" {
			return kind
		}
	}
	return string(d.vfsDriver.Kind())
}

func (d *DualDriver) HasCookie() bool { return d != nil && d.Kind() == vfs.Kind115 }
func (d *DualDriver) HasOpen() bool   { return false }

func (d *DualDriver) LoginCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return d.LoginCheckWithContext(ctx)
}

func (d *DualDriver) LoginCheckWithContext(ctx context.Context) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return d.vfsDriver.LoginCheck(ctx)
}

func (d *DualDriver) ListFiles(ctx context.Context, dirID string) ([]vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	entries, err := d.vfsDriver.List(ctx, dirID)
	if err != nil {
		return nil, err
	}
	return vfs.EntriesToFiles(entries), nil
}

func (d *DualDriver) ListFilesSearch(ctx context.Context, dirID, searchValue string) ([]vfs.File, error) {
	return d.Search(ctx, searchValue, dirID)
}

func (d *DualDriver) ListPage(ctx context.Context, dirID string, offset, limit int) ([]vfs.File, error) {
	files, err := d.ListFiles(ctx, dirID)
	if err != nil {
		return nil, err
	}
	if offset >= len(files) {
		return nil, nil
	}
	if offset < 0 {
		offset = 0
	}
	end := len(files)
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	return files[offset:end], nil
}

func (d *DualDriver) ListWithLimit(ctx context.Context, dirID string, limit int) ([]vfs.File, error) {
	return d.ListPage(ctx, dirID, 0, limit)
}

func (d *DualDriver) ListAllFiles(ctx context.Context, dirID string) ([]vfs.File, error) {
	return d.ListFiles(ctx, dirID)
}

func (d *DualDriver) ListFilesRecursive(ctx context.Context, dirID, rootPath string, _ int) (<-chan vfs.File, error) {
	entries, err := d.ExportDirTreeEntries(ctx, dirID, rootPath, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	ch := make(chan vfs.File, len(entries))
	for _, entry := range entries {
		ch <- entry
	}
	close(ch)
	return ch, nil
}

func (d *DualDriver) GetAllFilesWithChannel(ctx context.Context, dirID string) (<-chan vfs.File, error) {
	files, err := d.ListFiles(ctx, dirID)
	if err != nil {
		return nil, err
	}
	ch := make(chan vfs.File, len(files))
	for _, f := range files {
		ch <- f
	}
	close(ch)
	return ch, nil
}

func (d *DualDriver) GetFileInfo(ctx context.Context, fileID string) (*vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	entry, err := d.vfsDriver.StatByID(ctx, fileID)
	if err != nil {
		return nil, err
	}
	return vfs.EntryToFile(entry), nil
}

func (d *DualDriver) GetFileByPath(ctx context.Context, path string) (*vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	entry, err := d.vfsDriver.StatByPath(ctx, path)
	if err != nil {
		return nil, err
	}
	return vfs.EntryToFile(entry), nil
}

func (d *DualDriver) GetFileByPathFresh(ctx context.Context, path string) (*vfs.File, error) {
	return d.GetFileByPath(ctx, path)
}

func (d *DualDriver) GetFileByPickCode(ctx context.Context, pickCode string) (*vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	lookup := strings.TrimSpace(pickCode)
	if d.vfsDriver.Kind() == vfs.Kind115 && !strings.HasPrefix(lookup, "pickcode:") {
		lookup = "pickcode:" + lookup
	}
	entry, err := d.vfsDriver.StatByPath(ctx, lookup)
	if err != nil {
		return nil, err
	}
	return vfs.EntryToFile(entry), nil
}

func (d *DualDriver) GetFileIDByPath(ctx context.Context, path string) (string, error) {
	if d == nil || d.vfsDriver == nil {
		return "", fmt.Errorf("存储驱动不可用")
	}
	entry, err := d.vfsDriver.StatByPath(ctx, path)
	if err != nil {
		return "", err
	}
	if entry == nil {
		return "", fmt.Errorf("路径不存在: %s", path)
	}
	return entry.ID, nil
}

func (d *DualDriver) Search(ctx context.Context, keyword, dirID string) ([]vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if searcher, ok := d.vfsDriver.(vfs.Searcher); ok {
		entries, err := searcher.Search(ctx, keyword, dirID)
		if err != nil {
			return nil, err
		}
		return vfs.EntriesToFiles(entries), nil
	}
	return nil, fmt.Errorf("当前存储驱动不支持搜索")
}

func (d *DualDriver) MakeDir(ctx context.Context, parentID, dirName string) (*vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	entry, err := d.vfsDriver.MakeDir(ctx, parentID, dirName)
	if err != nil {
		return nil, err
	}
	return vfs.EntryToFile(entry), nil
}

func (d *DualDriver) Delete(ctx context.Context, fileIDs ...string) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	return d.vfsDriver.Delete(ctx, fileIDs...)
}

func (d *DualDriver) Move(ctx context.Context, dstDirID string, fileIDs ...string) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	return d.vfsDriver.Move(ctx, dstDirID, fileIDs...)
}

func (d *DualDriver) Copy(ctx context.Context, dstDirID string, fileIDs ...string) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	return d.vfsDriver.Copy(ctx, dstDirID, fileIDs...)
}

func (d *DualDriver) Rename(ctx context.Context, fileID, newName string) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	return d.vfsDriver.Rename(ctx, fileID, newName)
}

func (d *DualDriver) BatchRename(ctx context.Context, files map[string]string) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	refs := make([]string, 0, len(files))
	for ref := range files {
		refs = append(refs, ref)
	}
	// Rename deeper paths first so path-based VFS backends (WebDAV/OpenList) never invalidate child refs
	// by renaming their parent directory first.
	sort.Slice(refs, func(i, j int) bool {
		di := strings.Count(refs[i], "/")
		dj := strings.Count(refs[j], "/")
		if di != dj {
			return di > dj
		}
		if len(refs[i]) != len(refs[j]) {
			return len(refs[i]) > len(refs[j])
		}
		return refs[i] < refs[j]
	})
	for _, ref := range refs {
		if err := d.vfsDriver.Rename(ctx, ref, files[ref]); err != nil {
			return err
		}
	}
	return nil
}

func (d *DualDriver) ExportDirTree(ctx context.Context, dirID string, timeout time.Duration) ([]string, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if exporter, ok := d.vfsDriver.(vfs.TreeExporter); ok {
		return exporter.ExportTreePaths(ctx, dirID, timeout)
	}
	return nil, fmt.Errorf("当前存储驱动不支持目录树导出")
}

func (d *DualDriver) ExportDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if exporter, ok := d.vfsDriver.(vfs.TreeExporter); ok {
		entries, err := exporter.ExportTreeEntries(ctx, dirID, rootPath, timeout)
		if err != nil {
			return nil, err
		}
		return vfs.EntriesToFiles(entries), nil
	}
	return nil, fmt.Errorf("当前存储驱动不支持目录树导出")
}

func (d *DualDriver) ExportStrmDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]vfs.File, error) {
	return d.ExportStrmDirTreeEntriesWithType(ctx, dirID, rootPath, timeout, 0)
}

// ExportStrmDirTreeEntriesWithType enumerates descendant entries for STRM generation, optionally passing
// a 115 server-side file type filter (e.g., 4 = video) to reduce pagination requests.
func (d *DualDriver) ExportStrmDirTreeEntriesWithType(ctx context.Context, dirID, rootPath string, timeout time.Duration, fileType int) ([]vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if d.vfsDriver.Kind() == vfs.Kind115 {
		if _, ok := d.vfsDriver.(vfs.ActionRunner); ok {
			params := map[string]any{
				"dir_id":     dirID,
				"root_path":  rootPath,
				"background": vfs.IsBackgroundPriority(ctx),
			}
			if fileType > 0 {
				params["file_type"] = fileType
			}
			if timeout > 0 {
				params["timeout_seconds"] = int(timeout.Seconds())
			}
			if typed, ok := d.vfsDriver.(vfs.TypedActionRunner); ok {
				var env struct {
					OK   bool `json:"ok"`
					Data *struct {
						Entries []vfsplugin.Entry `json:"entries"`
					} `json:"data"`
				}
				err := typed.ExecuteActionLongInto(ctx, "export_strm_dir_tree", params, &env)
				if err == nil && env.Data != nil {
					out := make([]vfs.File, 0, len(env.Data.Entries))
					for i := range env.Data.Entries {
						if f := vfs.PluginEntryToFile(&env.Data.Entries[i]); f != nil {
							out = append(out, *f)
						}
					}
					return out, nil
				}
				if err != nil && vfs.ShouldAbortFallback(err) {
					return nil, err
				}
			} else {
				resp, err := d.executeLongAction(ctx, "export_strm_dir_tree", params)
				if err == nil && resp != nil && resp.Data != nil {
					raw, _ := json.Marshal(resp.Data["entries"])
					var entries []vfsplugin.Entry
					if uerr := json.Unmarshal(raw, &entries); uerr == nil {
						out := make([]vfs.File, 0, len(entries))
						for i := range entries {
							if f := vfs.PluginEntryToFile(&entries[i]); f != nil {
								out = append(out, *f)
							}
						}
						return out, nil
					}
				}
				if err != nil && vfs.ShouldAbortFallback(err) {
					return nil, err
				}
			}
		}
	}
	return d.ExportDirTreeEntries(ctx, dirID, rootPath, timeout)
}

func (d *DualDriver) SignIn(ctx context.Context) (*vfs.SignInResult, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if runner, ok := d.vfsDriver.(vfs.ActionRunner); ok {
		resp, err := runner.ExecuteAction(ctx, "signin", nil)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			return nil, fmt.Errorf("签到响应为空")
		}
		msg := resp.Message
		if s, ok := resp.Data["msg"].(string); ok && s != "" {
			msg = s
		}
		return &vfs.SignInResult{
			Success: resp.OK,
			Points:  intFromMap(resp.Data, "points"),
			Msg:     msg,
		}, nil
	}
	return nil, fmt.Errorf("当前驱动不支持签到")
}

func (d *DualDriver) ResolveStream(ctx context.Context, ref, ua string) (*vfs.StreamResolution, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	return d.vfsDriver.ResolveStream(ctx, ref, ua)
}

func (d *DualDriver) GetDownloadURL(ctx context.Context, pickCode string) (string, error) {
	return d.GetDownloadURLWithUA(ctx, pickCode, "")
}

func (d *DualDriver) GetDownloadURLWithUA(ctx context.Context, pickCode string, ua string) (string, error) {
	res, err := d.ResolveStream(ctx, pickCode, ua)
	if err != nil {
		return "", err
	}
	if res == nil || strings.TrimSpace(res.URL) == "" {
		return "", fmt.Errorf("获取直链失败: 返回为空")
	}
	return res.URL, nil
}

func (d *DualDriver) DownloadInfo(ctx context.Context, pickCode string) (*vfs.DownloadInfo, error) {
	return d.DownloadInfoWithUA(ctx, pickCode, "")
}

func (d *DualDriver) DownloadInfoWithUA(ctx context.Context, pickCode string, ua string) (*vfs.DownloadInfo, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if d.vfsDriver.Kind() == vfs.Kind115 && vfs.IsBackgroundPriority(ctx) {
		if runner, ok := d.vfsDriver.(vfs.ActionRunner); ok {
			resp, err := runner.ExecuteAction(ctx, "download_info", map[string]any{
				"pick_code":  pickCode,
				"user_agent": ua,
				"background": true,
			})
			if err != nil {
				return nil, err
			}
			if resp == nil {
				return nil, fmt.Errorf("下载信息响应为空")
			}
			return decodeDownloadInfoResponse(resp.Data), nil
		}
	}
	res, err := d.vfsDriver.ResolveStream(ctx, pickCode, ua)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("获取下载信息失败: 返回为空")
	}
	return vfs.StreamResolutionToDownloadInfo(res), nil
}

func (d *DualDriver) executeLongAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	if longRunner, ok := d.vfsDriver.(vfs.LongActionRunner); ok {
		return longRunner.ExecuteActionLong(ctx, actionID, params)
	}
	if runner, ok := d.vfsDriver.(vfs.ActionRunner); ok {
		return runner.ExecuteAction(ctx, actionID, params)
	}
	return nil, fmt.Errorf("当前存储驱动不支持扩展动作: %s", actionID)
}

func (d *DualDriver) ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if runner, ok := d.vfsDriver.(vfs.ActionRunner); ok {
		return runner.ExecuteAction(ctx, actionID, params)
	}
	return nil, fmt.Errorf("当前存储驱动不支持扩展动作: %s", actionID)
}

func (d *DualDriver) WalkDownloadDirEntries(ctx context.Context, dirPickCode, rootID, rootPath string, consume func(vfs.File) error) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	params := map[string]any{
		"dir_pick_code": dirPickCode,
		"root_id":       rootID,
		"root_path":     rootPath,
	}
	if typed, ok := d.vfsDriver.(vfs.TypedActionRunner); ok {
		var env struct {
			Data *struct {
				Entries []vfsplugin.Entry `json:"entries"`
			} `json:"data"`
		}
		if err := typed.ExecuteActionLongInto(ctx, "walk_download_dir", params, &env); err != nil {
			return err
		}
		if env.Data == nil {
			return nil
		}
		for i := range env.Data.Entries {
			if f := vfs.PluginEntryToFile(&env.Data.Entries[i]); f != nil {
				if err := consume(*f); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if _, ok := d.vfsDriver.(vfs.ActionRunner); ok {
		resp, err := d.executeLongAction(ctx, "walk_download_dir", params)
		if err != nil {
			return err
		}
		if resp == nil || resp.Data == nil {
			return nil
		}
		raw, _ := json.Marshal(resp.Data["entries"])
		var entries []vfsplugin.Entry
		if err := json.Unmarshal(raw, &entries); err != nil {
			return err
		}
		for i := range entries {
			if f := vfs.PluginEntryToFile(&entries[i]); f != nil {
				if err := consume(*f); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return fmt.Errorf("当前存储驱动不支持目录抓取遍历")
}

// ListFlatFilesWithPaths enumerates descendant files under dirID in minimal requests
// (115 show_dir=0 flat listing + downfolders path reconstruction) with optional extension filtering.
func (d *DualDriver) ListFlatFilesWithPaths(ctx context.Context, dirID, rootPath string, maxFiles int, extensions []string) ([]vfs.File, bool, error) {
	return d.ListFlatFilesWithPathsWithType(ctx, dirID, rootPath, maxFiles, 0, extensions)
}

// ListFlatFilesWithPathsWithType is like ListFlatFilesWithPaths and optionally passes a 115 server-side
// file type filter (e.g., 4 = video) to avoid paginating non-matching files.
func (d *DualDriver) ListFlatFilesWithPathsWithType(ctx context.Context, dirID, rootPath string, maxFiles int, fileType int, extensions []string) ([]vfs.File, bool, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, false, fmt.Errorf("存储驱动不可用")
	}
	if d.vfsDriver.Kind() != vfs.Kind115 {
		return nil, false, fmt.Errorf("当前存储驱动不支持 115 扁平目录扫描")
	}
	if _, ok := d.vfsDriver.(vfs.ActionRunner); !ok {
		return nil, false, fmt.Errorf("当前存储驱动不支持扩展动作: list_flat_files")
	}
	params := map[string]any{
		"dir_id":     strings.TrimSpace(dirID),
		"root_path":  strings.TrimSpace(rootPath),
		"max_files":  maxFiles,
		"background": vfs.IsBackgroundPriority(ctx),
	}
	if fileType > 0 {
		params["file_type"] = fileType
	}
	if len(extensions) > 0 {
		params["extensions"] = extensions
	}
	if typed, ok := d.vfsDriver.(vfs.TypedActionRunner); ok {
		var env struct {
			Data *struct {
				Entries   []vfsplugin.Entry `json:"entries"`
				Truncated bool              `json:"truncated"`
			} `json:"data"`
		}
		if err := typed.ExecuteActionLongInto(ctx, "list_flat_files", params, &env); err != nil {
			return nil, false, err
		}
		if env.Data == nil {
			return nil, false, nil
		}
		files := make([]vfs.File, 0, len(env.Data.Entries))
		for i := range env.Data.Entries {
			if f := vfs.PluginEntryToFile(&env.Data.Entries[i]); f != nil {
				files = append(files, *f)
			}
		}
		return files, env.Data.Truncated, nil
	}
	resp, err := d.executeLongAction(ctx, "list_flat_files", params)
	if err != nil {
		return nil, false, err
	}
	if resp == nil || resp.Data == nil {
		return nil, false, nil
	}
	raw, err := json.Marshal(resp.Data["entries"])
	if err != nil {
		return nil, false, err
	}
	var entries []vfsplugin.Entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, false, err
	}
	files := make([]vfs.File, 0, len(entries))
	for i := range entries {
		if f := vfs.PluginEntryToFile(&entries[i]); f != nil {
			files = append(files, *f)
		}
	}
	truncated, _ := resp.Data["truncated"].(bool)
	return files, truncated, nil
}

// GetDirByPath resolves an existing directory path in at most 1 request (115 files/getid),
// avoiding parent lookup + Search + ListFiles fallbacks when the directory does not exist.
func (d *DualDriver) GetDirByPath(ctx context.Context, targetPath string) (*vfs.File, error) {
	return d.getDirByPath(ctx, targetPath, false)
}

// GetDirByPathFresh resolves an existing directory path bypassing 115's dirCache in at most 1 request.
func (d *DualDriver) GetDirByPathFresh(ctx context.Context, targetPath string) (*vfs.File, error) {
	return d.getDirByPath(ctx, targetPath, true)
}

func (d *DualDriver) getDirByPath(ctx context.Context, targetPath string, fresh bool) (*vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if d.vfsDriver.Kind() == vfs.Kind115 {
		params := map[string]any{
			"path":       targetPath,
			"fresh":      fresh,
			"background": vfs.IsBackgroundPriority(ctx),
		}
		if typed, ok := d.vfsDriver.(vfs.TypedActionRunner); ok {
			var env struct {
				Data *struct {
					Entry *vfsplugin.Entry `json:"entry"`
				} `json:"data"`
			}
			if err := typed.ExecuteActionInto(ctx, "get_dir_by_path", params, &env); err != nil {
				return nil, err
			}
			if env.Data == nil || env.Data.Entry == nil {
				return nil, fmt.Errorf("目录不存在: %s", targetPath)
			}
			f := vfs.PluginEntryToFile(env.Data.Entry)
			if f == nil || f.ID == "" {
				return nil, fmt.Errorf("目录不存在: %s", targetPath)
			}
			return f, nil
		}
		if runner, ok := d.vfsDriver.(vfs.ActionRunner); ok {
			resp, err := runner.ExecuteAction(ctx, "get_dir_by_path", params)
			if err != nil {
				return nil, err
			}
			if resp == nil || resp.Data == nil {
				return nil, fmt.Errorf("目录不存在: %s", targetPath)
			}
			raw, err := json.Marshal(resp.Data["entry"])
			if err != nil {
				return nil, err
			}
			var entry vfsplugin.Entry
			if err := json.Unmarshal(raw, &entry); err != nil {
				return nil, err
			}
			f := vfs.PluginEntryToFile(&entry)
			if f == nil || f.ID == "" {
				return nil, fmt.Errorf("目录不存在: %s", targetPath)
			}
			return f, nil
		}
	}
	if fresh {
		return d.GetFileByPathFresh(ctx, targetPath)
	}
	return d.GetFileByPath(ctx, targetPath)
}

// ListChanges polls incremental remote filesystem mutations (115 /behavior/detail) since cursor.
// When cursor is empty, it returns the latest event cursor without listing historical changes.
func (d *DualDriver) ListChanges(ctx context.Context, cursor string) (*vfs.ChangePage, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if d.vfsDriver.Kind() != vfs.Kind115 {
		return nil, fmt.Errorf("当前存储驱动不支持增量事件拉取")
	}
	params := map[string]any{
		"cursor":     strings.TrimSpace(cursor),
		"background": vfs.IsBackgroundPriority(ctx),
	}
	if typed, ok := d.vfsDriver.(vfs.TypedActionRunner); ok {
		var env struct {
			Data *vfs.ChangePage `json:"data"`
		}
		if err := typed.ExecuteActionInto(ctx, "list_changes", params, &env); err != nil {
			return nil, err
		}
		if env.Data == nil {
			return &vfs.ChangePage{Cursor: strings.TrimSpace(cursor)}, nil
		}
		return env.Data, nil
	}
	runner, ok := d.vfsDriver.(vfs.ActionRunner)
	if !ok {
		return nil, fmt.Errorf("当前存储驱动不支持扩展动作: list_changes")
	}
	resp, err := runner.ExecuteAction(ctx, "list_changes", params)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.Data == nil {
		return &vfs.ChangePage{Cursor: strings.TrimSpace(cursor)}, nil
	}
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		return nil, err
	}
	var page vfs.ChangePage
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (d *DualDriver) RapidUploadBySHA1(ctx context.Context, dirID, fileName string, fileSize int64, sha1Value, rangeSignKey, rangeSignValue string) (*vfs.File, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if d.vfsDriver.Kind() == vfs.Kind115 {
		params := map[string]any{
			"dir_id":    dirID,
			"file_name": fileName,
			"file_size": fileSize,
			"sha1":      sha1Value,
			"sign_key":  rangeSignKey,
			"sign_val":  rangeSignValue,
		}
		if typed, ok := d.vfsDriver.(vfs.TypedActionRunner); ok {
			var env struct {
				OK      bool   `json:"ok"`
				Message string `json:"message"`
				Data    *struct {
					RangeRequired bool             `json:"range_required"`
					SignKey       string           `json:"sign_key"`
					SignCheck     string           `json:"sign_check"`
					File          *vfsplugin.Entry `json:"file"`
				} `json:"data"`
			}
			if err := typed.ExecuteActionInto(ctx, "rapid_upload", params, &env); err != nil {
				return nil, err
			}
			if env.Data != nil && env.Data.RangeRequired {
				return nil, &vfs.RapidUploadRangeRequiredError{SignKey: env.Data.SignKey, SignCheck: env.Data.SignCheck}
			}
			if !env.OK {
				msg := strings.TrimSpace(env.Message)
				if msg == "" {
					msg = "SHA1 秒传未命中"
				}
				return nil, fmt.Errorf("%s", msg)
			}
			if env.Data == nil || env.Data.File == nil || (env.Data.File.Name == "" && env.Data.File.Ref == "") {
				return nil, fmt.Errorf("SHA1 秒传响应缺少文件信息")
			}
			return vfs.PluginEntryToFile(env.Data.File), nil
		}
		if runner, ok := d.vfsDriver.(vfs.ActionRunner); ok {
			resp, err := runner.ExecuteAction(ctx, "rapid_upload", params)
			if err != nil {
				return nil, err
			}
			if resp == nil {
				return nil, fmt.Errorf("SHA1 秒传响应为空")
			}
			if reqRange, _ := resp.Data["range_required"].(bool); reqRange {
				signKey, _ := resp.Data["sign_key"].(string)
				signCheck, _ := resp.Data["sign_check"].(string)
				return nil, &vfs.RapidUploadRangeRequiredError{SignKey: signKey, SignCheck: signCheck}
			}
			if !resp.OK {
				msg := strings.TrimSpace(resp.Message)
				if msg == "" {
					msg = "SHA1 秒传未命中"
				}
				return nil, fmt.Errorf("%s", msg)
			}
			raw, err := json.Marshal(resp.Data["file"])
			if err != nil {
				return nil, fmt.Errorf("解析 SHA1 秒传响应失败: %w", err)
			}
			var entry vfsplugin.Entry
			if err := json.Unmarshal(raw, &entry); err != nil || (entry.Name == "" && entry.Ref == "") {
				return nil, fmt.Errorf("SHA1 秒传响应缺少文件信息")
			}
			return vfs.PluginEntryToFile(&entry), nil
		}
	}
	return nil, fmt.Errorf("当前存储驱动不支持 SHA1 秒传")
}

func (d *DualDriver) SupportsRapidUpload() bool {
	return d != nil && d.vfsDriver != nil && d.vfsDriver.Kind() == vfs.Kind115
}

func (d *DualDriver) UploadFile(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, error) {
	return d.UploadFileWithHash(ctx, dirID, localPath, "", true)
}

func (d *DualDriver) UploadFileWithoutPickCode(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, error) {
	return d.UploadFileWithHash(ctx, dirID, localPath, "", false)
}

func (d *DualDriver) UploadFileWithHash(ctx context.Context, dirID, localPath, sha1Hex string, resolvePickCode bool) (*vfs.UploadResult, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if _, ok := d.vfsDriver.(vfs.ActionRunner); ok && d.vfsDriver.Kind() == vfs.Kind115 {
		return uploadLocalViaPluginAction(ctx, d, dirID, localPath, sha1Hex, resolvePickCode)
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("不能直接上传目录: %s", localPath)
	}
	fileName := filepath.Base(localPath)
	if err := d.UploadReader(ctx, dirID, fileName, info.Size(), f); err != nil {
		return nil, err
	}
	return &vfs.UploadResult{
		Success:  true,
		FileName: fileName,
		FileSize: info.Size(),
		IsRapid:  false,
	}, nil
}

func (d *DualDriver) TryRapidUpload(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, bool, error) {
	return d.TryRapidUploadWithHash(ctx, dirID, localPath, "")
}

func (d *DualDriver) TryRapidUploadWithHash(ctx context.Context, dirID, localPath, sha1Hex string) (*vfs.UploadResult, bool, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, false, fmt.Errorf("存储驱动不可用")
	}
	if _, ok := d.vfsDriver.(vfs.ActionRunner); ok && d.vfsDriver.Kind() == vfs.Kind115 {
		params := map[string]any{
			"dir_id":     dirID,
			"local_path": localPath,
		}
		if sha1Trim := strings.ToUpper(strings.TrimSpace(sha1Hex)); sha1Trim != "" {
			params["sha1"] = sha1Trim
		}
		resp, err := d.executeLongAction(ctx, "rapid_upload", params)
		if err != nil {
			return nil, false, err
		}
		if resp == nil {
			return nil, false, nil
		}
		rapid, hasRapid := resp.Data["rapid"].(bool)
		isRapid, hasIsRapid := resp.Data["is_rapid"].(bool)
		hit := (hasRapid && rapid) || (hasIsRapid && isRapid)
		if !hit || !resp.OK {
			return nil, false, nil
		}
		res := decodeUploadResultMap(resp.Data, resp.OK, resp.Message)
		if res == nil {
			res = &vfs.UploadResult{Success: true}
		}
		res.IsRapid = true
		return res, true, nil
	}
	// 非 115 VFS 存储不支持秒传，直接回落到普通上传。
	return nil, false, nil
}

func (d *DualDriver) UploadReader(ctx context.Context, dirID, fileName string, fileSize int64, reader io.ReadSeeker) error {
	if d == nil || d.vfsDriver == nil {
		return fmt.Errorf("存储驱动不可用")
	}
	if uploader, ok := d.vfsDriver.(vfs.Uploader); ok {
		return uploader.UploadReader(ctx, dirID, fileName, fileSize, reader)
	}
	return fmt.Errorf("当前存储驱动不支持上传")
}

type SpaceInfoResponse struct {
	TotalSize   int64 `json:"total_size"`
	UsedSize    int64 `json:"used_size"`
	FileCount   int64 `json:"file_count"`
	FolderCount int64 `json:"folder_count"`
}

func (d *DualDriver) GetSpaceInfo(ctx context.Context) (*SpaceInfoResponse, error) {
	if d == nil || d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
	}
	if reporter, ok := d.vfsDriver.(vfs.SpaceReporter); ok {
		info, err := reporter.GetSpaceInfo(ctx)
		if err != nil {
			return nil, err
		}
		if info == nil {
			return &SpaceInfoResponse{}, nil
		}
		return &SpaceInfoResponse{
			TotalSize: info.TotalSize,
			UsedSize:  info.UsedSize,
		}, nil
	}
	return nil, fmt.Errorf("当前存储驱动不支持容量查询")
}

func (d *DualDriver) SetQPS(qps float64) {
	if d == nil || d.vfsDriver == nil {
		return
	}
	if setter, ok := d.vfsDriver.(interface{ SetQPS(float64) }); ok {
		setter.SetQPS(qps)
	}
}

func (d *DualDriver) GetAccountName() string {
	if d == nil || d.vfsDriver == nil {
		return ""
	}
	return d.vfsDriver.AccountName()
}

func uploadLocalViaPluginAction(ctx context.Context, d *DualDriver, dirID, localPath, sha1Hex string, resolvePickCode bool) (*vfs.UploadResult, error) {
	params := map[string]any{
		"dir_id":           dirID,
		"local_path":       localPath,
		"resolve_pickcode": resolvePickCode,
	}
	if sha1Trim := strings.ToUpper(strings.TrimSpace(sha1Hex)); sha1Trim != "" {
		params["sha1"] = sha1Trim
	}
	resp, err := d.executeLongAction(ctx, "upload_local", params)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return &vfs.UploadResult{Success: false, Msg: "上传响应为空"}, nil
	}
	res := decodeUploadResultMap(resp.Data, resp.OK, resp.Message)
	if res == nil {
		res = &vfs.UploadResult{Success: resp.OK, Msg: resp.Message}
	}
	return res, nil
}

func decodeUploadResultMap(data map[string]any, fallbackOK bool, fallbackMsg string) *vfs.UploadResult {
	if data == nil {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	var out vfs.UploadResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	if rapid, ok := data["rapid"].(bool); ok && rapid {
		out.IsRapid = true
	}
	if _, hasSuccess := data["success"]; !hasSuccess {
		out.Success = fallbackOK
	}
	if out.Msg == "" && fallbackMsg != "" {
		out.Msg = fallbackMsg
	}
	return &out
}

func decodeDownloadInfoResponse(data map[string]any) *vfs.DownloadInfo {
	if data == nil {
		return nil
	}
	raw, _ := json.Marshal(data)
	var out struct {
		URL      string      `json:"url"`
		FileName string      `json:"file_name"`
		FileSize int64       `json:"file_size"`
		PickCode string      `json:"pick_code"`
		Header   http.Header `json:"header"`
	}
	_ = json.Unmarshal(raw, &out)
	return &vfs.DownloadInfo{
		URL:      out.URL,
		FileName: out.FileName,
		FileSize: out.FileSize,
		PickCode: out.PickCode,
		Header:   out.Header,
	}
}

func intFromMap(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
