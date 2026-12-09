package dualdriver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"github.com/Qoo-330ml/Hexgate/internal/httpx"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type DualDriver struct {
	cookieDriver *driver115.Driver115
	vfsDriver    vfs.Driver

	// 115 cookie 驱动取链来源恒为 "cookie"；非 115 VFS 驱动时使用其 Kind（如 webdav / openlist）。
	cookieCDNClient *http.Client
}

func NewDualDriver(cookieDriver *driver115.Driver115, _ ...any) *DualDriver {
	var vfsDrv vfs.Driver
	if cookieDriver != nil {
		vfsDrv = vfs.Wrap115(cookieDriver)
	}
	return &DualDriver{
		cookieDriver: cookieDriver,
		vfsDriver:    vfsDrv,
	}
}

// NewVFSDriver wraps any non-115 vfs.Driver (WebDAV, OpenList, etc.) for uniform use across Hexgate.
func NewVFSDriver(drv vfs.Driver) *DualDriver {
	if adapter, ok := drv.(*vfs.Driver115Adapter); ok && adapter != nil {
		return NewDualDriver(adapter.Raw())
	}
	return &DualDriver{vfsDriver: drv}
}

func (d *DualDriver) VFS() vfs.Driver {
	if d == nil {
		return nil
	}
	return d.vfsDriver
}

func (d *DualDriver) Kind() vfs.Kind {
	if d == nil {
		return ""
	}
	if d.cookieDriver != nil {
		return vfs.Kind115
	}
	if d.vfsDriver != nil {
		return d.vfsDriver.Kind()
	}
	return ""
}

func (d *DualDriver) HasStorage() bool {
	return d != nil && (d.cookieDriver != nil || d.vfsDriver != nil)
}

func (d *DualDriver) SetCookieCDNClient(client *http.Client) {
	d.cookieCDNClient = client
}

func (d *DualDriver) SetOpenCDNClient(_ *http.Client) {}

// CDNClient 返回用于 CDN 数据下载的 client。
func (d *DualDriver) CDNClient() *http.Client {
	if d.cookieCDNClient != nil {
		return d.cookieCDNClient
	}
	if provider, ok := d.vfsDriver.(vfs.CDNClientProvider); ok {
		if c := provider.CDNClient(); c != nil {
			return c
		}
	}
	return httpx.Streaming()
}

func (d *DualDriver) LastDownloadDriverType() string {
	if d.cookieDriver != nil {
		return "cookie"
	}
	if d.vfsDriver != nil {
		return string(d.vfsDriver.Kind())
	}
	return ""
}

func (d *DualDriver) HasCookie() bool { return d.cookieDriver != nil }
func (d *DualDriver) HasOpen() bool   { return false }

func (d *DualDriver) CookieDriver() *driver115.Driver115 {
	return d.cookieDriver
}

func (d *DualDriver) LoginCheck() error {
	if d.cookieDriver != nil {
		return d.cookieDriver.LoginCheck()
	}
	if d.vfsDriver != nil {
		return d.vfsDriver.LoginCheck(context.Background())
	}
	return fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) ListFiles(ctx context.Context, dirID string) ([]models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.ListFiles(ctx, dirID)
	}
	if d.vfsDriver != nil {
		entries, err := d.vfsDriver.List(ctx, dirID)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelFiles(entries), nil
	}
	return nil, fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) ListFilesSearch(ctx context.Context, dirID, searchValue string) ([]models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.ListFilesSearch(ctx, dirID, searchValue)
	}
	return d.Search(ctx, searchValue, dirID)
}

func (d *DualDriver) ListPage(ctx context.Context, dirID string, offset, limit int) ([]models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.ListPage(ctx, dirID, offset, limit)
	}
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

func (d *DualDriver) ListWithLimit(ctx context.Context, dirID string, limit int) ([]models.File, error) {
	return d.ListPage(ctx, dirID, 0, limit)
}

func (d *DualDriver) ListAllFiles(ctx context.Context, dirID string) ([]models.File, error) {
	return d.ListFiles(ctx, dirID)
}

func (d *DualDriver) ListFilesRecursive(ctx context.Context, dirID, rootPath string, delayMs int) (<-chan models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.ListFilesRecursive(ctx, dirID, rootPath, delayMs)
	}
	entries, err := d.ExportDirTreeEntries(ctx, dirID, rootPath, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	ch := make(chan models.File, len(entries))
	for _, entry := range entries {
		ch <- entry
	}
	close(ch)
	return ch, nil
}

func (d *DualDriver) GetAllFilesWithChannel(ctx context.Context, dirID string) (<-chan models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.GetAllFilesWithChannel(ctx, dirID)
	}
	files, err := d.ListFiles(ctx, dirID)
	if err != nil {
		return nil, err
	}
	ch := make(chan models.File, len(files))
	for _, f := range files {
		ch <- f
	}
	close(ch)
	return ch, nil
}

func (d *DualDriver) GetFileInfo(ctx context.Context, fileID string) (*models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.GetFileInfo(ctx, fileID)
	}
	if d.vfsDriver != nil {
		entry, err := d.vfsDriver.StatByID(ctx, fileID)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelFile(entry), nil
	}
	return nil, fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) GetFileByPath(ctx context.Context, path string) (*models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.GetFileByPath(ctx, path)
	}
	if d.vfsDriver != nil {
		entry, err := d.vfsDriver.StatByPath(ctx, path)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelFile(entry), nil
	}
	return nil, fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) GetFileByPickCode(ctx context.Context, pickCode string) (*models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.GetFileByPickCode(ctx, pickCode)
	}
	if d.vfsDriver != nil {
		entry, err := d.vfsDriver.StatByPath(ctx, pickCode)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelFile(entry), nil
	}
	return nil, fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) GetFileIDByPath(ctx context.Context, path string) (string, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.GetFileIDByPath(ctx, path)
	}
	if d.vfsDriver != nil {
		entry, err := d.vfsDriver.StatByPath(ctx, path)
		if err != nil {
			return "", err
		}
		return entry.ID, nil
	}
	return "", fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) Search(ctx context.Context, keyword, dirID string) ([]models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.Search(ctx, keyword, dirID)
	}
	if searcher, ok := d.vfsDriver.(vfs.Searcher); ok {
		entries, err := searcher.Search(ctx, keyword, dirID)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelFiles(entries), nil
	}
	return nil, fmt.Errorf("当前存储驱动不支持搜索")
}

func (d *DualDriver) MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.MakeDir(ctx, parentID, dirName)
	}
	if d.vfsDriver != nil {
		entry, err := d.vfsDriver.MakeDir(ctx, parentID, dirName)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelFile(entry), nil
	}
	return nil, fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) Delete(ctx context.Context, fileIDs ...string) error {
	if d.cookieDriver != nil {
		return d.cookieDriver.Delete(ctx, fileIDs...)
	}
	if d.vfsDriver != nil {
		return d.vfsDriver.Delete(ctx, fileIDs...)
	}
	return fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) Move(ctx context.Context, dstDirID string, fileIDs ...string) error {
	if d.cookieDriver != nil {
		return d.cookieDriver.Move(ctx, dstDirID, fileIDs...)
	}
	if d.vfsDriver != nil {
		return d.vfsDriver.Move(ctx, dstDirID, fileIDs...)
	}
	return fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) Copy(ctx context.Context, dstDirID string, fileIDs ...string) error {
	if d.cookieDriver != nil {
		return d.cookieDriver.Copy(ctx, dstDirID, fileIDs...)
	}
	if d.vfsDriver != nil {
		return d.vfsDriver.Copy(ctx, dstDirID, fileIDs...)
	}
	return fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) Rename(ctx context.Context, fileID, newName string) error {
	if d.cookieDriver != nil {
		return d.cookieDriver.Rename(ctx, fileID, newName)
	}
	if d.vfsDriver != nil {
		return d.vfsDriver.Rename(ctx, fileID, newName)
	}
	return fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) BatchRename(ctx context.Context, files map[string]string) error {
	if d.cookieDriver != nil {
		return d.cookieDriver.BatchRename(ctx, files)
	}
	if d.vfsDriver != nil {
		for ref, newName := range files {
			if err := d.vfsDriver.Rename(ctx, ref, newName); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) ExportDirTree(ctx context.Context, dirID string, timeout time.Duration) ([]string, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.ExportDirTree(ctx, dirID, timeout)
	}
	if exporter, ok := d.vfsDriver.(vfs.TreeExporter); ok {
		return exporter.ExportTreePaths(ctx, dirID, timeout)
	}
	return nil, fmt.Errorf("当前存储驱动不支持目录树导出")
}

func (d *DualDriver) ExportDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.ExportDirTreeEntries(ctx, dirID, rootPath, timeout)
	}
	if exporter, ok := d.vfsDriver.(vfs.TreeExporter); ok {
		entries, err := exporter.ExportTreeEntries(ctx, dirID, rootPath, timeout)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelFiles(entries), nil
	}
	return nil, fmt.Errorf("当前存储驱动不支持目录树导出")
}

func (d *DualDriver) ExportStrmDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]models.File, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.ExportStrmDirTreeEntries(ctx, dirID, rootPath, timeout)
	}
	return d.ExportDirTreeEntries(ctx, dirID, rootPath, timeout)
}

func (d *DualDriver) SignIn(ctx context.Context) (*driver115.PointsSignResponse, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.SignIn(ctx)
}

func (d *DualDriver) OfflineDownloadURLs(ctx context.Context, urls []string, dirID string) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.OfflineDownloadURLs(ctx, urls, dirID)
}

func (d *DualDriver) ListOfflineTasks(ctx context.Context, page int64) (*sdkdriver.OfflineTaskResp, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ListOfflineTasks(ctx, page)
}

func (d *DualDriver) DeleteOfflineTasks(ctx context.Context, hashes []string, deleteFiles bool) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.DeleteOfflineTasks(ctx, hashes, deleteFiles)
}

func (d *DualDriver) ClearOfflineTasks(ctx context.Context, clearFlag int64) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ClearOfflineTasks(ctx, clearFlag)
}

func (d *DualDriver) GetShareSnap(shareCode, receiveCode, dirID string) (*sdkdriver.ShareSnapResp, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.GetShareSnap(shareCode, receiveCode, dirID)
}

func (d *DualDriver) DownloadByShareCode(shareCode, receiveCode, fileID string) (*sdkdriver.SharedDownloadInfo, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.DownloadByShareCode(shareCode, receiveCode, fileID)
}

func (d *DualDriver) ResolveStream(ctx context.Context, ref, ua string) (*vfs.StreamResolution, error) {
	if d.vfsDriver != nil {
		return d.vfsDriver.ResolveStream(ctx, ref, ua)
	}
	if d.cookieDriver != nil {
		return vfs.Wrap115(d.cookieDriver).ResolveStream(ctx, ref, ua)
	}
	return nil, fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) GetDownloadURL(ctx context.Context, pickCode string) (string, error) {
	return d.GetDownloadURLWithUA(ctx, pickCode, "")
}

func (d *DualDriver) GetDownloadURLWithUA(ctx context.Context, pickCode string, ua string) (string, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.GetDownloadURLWithUA(ctx, pickCode, ua)
	}
	res, err := d.ResolveStream(ctx, pickCode, ua)
	if err != nil {
		return "", err
	}
	return res.URL, nil
}

func (d *DualDriver) DownloadInfo(ctx context.Context, pickCode string) (*models.DownloadInfo, error) {
	return d.DownloadInfoWithUA(ctx, pickCode, "")
}

func (d *DualDriver) DownloadInfoWithUA(ctx context.Context, pickCode string, ua string) (*models.DownloadInfo, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.DownloadInfoWithUA(ctx, pickCode, ua)
	}
	if d.vfsDriver != nil {
		res, err := d.vfsDriver.ResolveStream(ctx, pickCode, ua)
		if err != nil {
			return nil, err
		}
		return vfs.ToModelDownloadInfo(res), nil
	}
	return nil, fmt.Errorf("cookie 驱动不可用")
}

func (d *DualDriver) SupportsRapidUpload() bool {
	return d != nil && d.cookieDriver != nil
}

func (d *DualDriver) UploadFile(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.UploadFile(ctx, dirID, localPath)
	}
	if d.vfsDriver == nil {
		return nil, fmt.Errorf("存储驱动不可用")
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
	return &models.UploadResult{
		Success:  true,
		FileName: fileName,
		FileSize: info.Size(),
		IsRapid:  false,
	}, nil
}

func (d *DualDriver) UploadFileWithoutPickCode(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.UploadFileWithoutPickCode(ctx, dirID, localPath)
	}
	return d.UploadFile(ctx, dirID, localPath)
}

func (d *DualDriver) TryRapidUpload(ctx context.Context, dirID, localPath string) (*models.UploadResult, bool, error) {
	if d.cookieDriver != nil {
		return d.cookieDriver.TryRapidUpload(ctx, dirID, localPath)
	}
	if d.vfsDriver != nil {
		// 非 115 VFS 存储不支持秒传，直接回落到普通上传。
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("存储驱动不可用")
}

func (d *DualDriver) UploadReader(ctx context.Context, dirID, fileName string, fileSize int64, reader io.ReadSeeker) error {
	if d.cookieDriver != nil {
		return d.cookieDriver.UploadReader(ctx, dirID, fileName, fileSize, reader)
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
	if d.cookieDriver != nil {
		info, err := d.cookieDriver.GetSpaceInfo(ctx)
		if err != nil {
			return nil, err
		}
		return &SpaceInfoResponse{
			TotalSize: info.TotalSize,
			UsedSize:  info.UsedSize,
		}, nil
	}
	if reporter, ok := d.vfsDriver.(vfs.SpaceReporter); ok {
		info, err := reporter.GetSpaceInfo(ctx)
		if err != nil {
			return nil, err
		}
		return &SpaceInfoResponse{
			TotalSize: info.TotalSize,
			UsedSize:  info.UsedSize,
		}, nil
	}
	return nil, fmt.Errorf("当前存储驱动不支持容量查询")
}

func (d *DualDriver) SetQPS(qps float64) {
	if d.cookieDriver != nil {
		d.cookieDriver.SetQPS(qps)
	}
}

func (d *DualDriver) GetAccountName() string {
	if d.cookieDriver != nil {
		return d.cookieDriver.GetAccountName()
	}
	if d.vfsDriver != nil {
		return d.vfsDriver.AccountName()
	}
	return ""
}

func (d *DualDriver) SetOnTokenRefresh(_ func(accessToken, refreshToken string)) {}

func (d *DualDriver) InitClients(cookie string) {
	if d.cookieDriver != nil {
		d.cookieDriver.InitClients(cookie)
	}
}
