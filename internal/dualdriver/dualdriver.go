package dualdriver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"github.com/Qoo-330ml/Hexgate/internal/httpx"
)

type DualDriver struct {
	cookieDriver *driver115.Driver115

	// 目前 DualDriver 只挂 cookie 驱动（HasOpen 恒为 false），取链来源恒为 "cookie"，
	// 因此不再保存共享可变的 lastDownloadDriverType，避免并发请求互相覆盖。
	cookieCDNClient *http.Client
}

func NewDualDriver(cookieDriver *driver115.Driver115, _ ...any) *DualDriver {
	return &DualDriver{cookieDriver: cookieDriver}
}

func (d *DualDriver) SetCookieCDNClient(client *http.Client) {
	d.cookieCDNClient = client
}

func (d *DualDriver) SetOpenCDNClient(_ *http.Client) {}

// CDNClient 返回用于 CDN 数据下载的 client。
// 调用方用它做 302 转发与元数据/媒体内容传输，属于大文件流式下载，
// 因此返回不设整体超时的 httpx.Streaming()，避免长传输被整体超时打断。
func (d *DualDriver) CDNClient() *http.Client {
	if d.cookieCDNClient != nil {
		return d.cookieCDNClient
	}
	return httpx.Streaming()
}

func (d *DualDriver) LastDownloadDriverType() string {
	if d.cookieDriver != nil {
		return "cookie"
	}
	return ""
}

func (d *DualDriver) HasCookie() bool { return d.cookieDriver != nil }
func (d *DualDriver) HasOpen() bool   { return false }

func (d *DualDriver) CookieDriver() *driver115.Driver115 {
	return d.cookieDriver
}

func (d *DualDriver) LoginCheck() error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.LoginCheck()
}

func (d *DualDriver) ListFiles(ctx context.Context, dirID string) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ListFiles(ctx, dirID)
}

func (d *DualDriver) ListFilesSearch(ctx context.Context, dirID, searchValue string) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ListFilesSearch(ctx, dirID, searchValue)
}

func (d *DualDriver) ListPage(ctx context.Context, dirID string, offset, limit int) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ListPage(ctx, dirID, offset, limit)
}

func (d *DualDriver) ListWithLimit(ctx context.Context, dirID string, limit int) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ListWithLimit(ctx, dirID, limit)
}

func (d *DualDriver) ListAllFiles(ctx context.Context, dirID string) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ListAllFiles(ctx, dirID)
}

func (d *DualDriver) ListFilesRecursive(ctx context.Context, dirID, rootPath string, delayMs int) (<-chan models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ListFilesRecursive(ctx, dirID, rootPath, delayMs)
}

func (d *DualDriver) GetAllFilesWithChannel(ctx context.Context, dirID string) (<-chan models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.GetAllFilesWithChannel(ctx, dirID)
}

func (d *DualDriver) GetFileInfo(ctx context.Context, fileID string) (*models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.GetFileInfo(ctx, fileID)
}

func (d *DualDriver) GetFileByPath(ctx context.Context, path string) (*models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.GetFileByPath(ctx, path)
}

func (d *DualDriver) GetFileByPickCode(ctx context.Context, pickCode string) (*models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.GetFileByPickCode(ctx, pickCode)
}

func (d *DualDriver) GetFileIDByPath(ctx context.Context, path string) (string, error) {
	if d.cookieDriver == nil {
		return "", fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.GetFileIDByPath(ctx, path)
}

func (d *DualDriver) Search(ctx context.Context, keyword, dirID string) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.Search(ctx, keyword, dirID)
}

func (d *DualDriver) MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.MakeDir(ctx, parentID, dirName)
}

func (d *DualDriver) Delete(ctx context.Context, fileIDs ...string) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.Delete(ctx, fileIDs...)
}

func (d *DualDriver) Move(ctx context.Context, dstDirID string, fileIDs ...string) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.Move(ctx, dstDirID, fileIDs...)
}

func (d *DualDriver) Copy(ctx context.Context, dstDirID string, fileIDs ...string) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.Copy(ctx, dstDirID, fileIDs...)
}

func (d *DualDriver) Rename(ctx context.Context, fileID, newName string) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.Rename(ctx, fileID, newName)
}

func (d *DualDriver) BatchRename(ctx context.Context, files map[string]string) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.BatchRename(ctx, files)
}

func (d *DualDriver) ExportDirTree(ctx context.Context, dirID string, timeout time.Duration) ([]string, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ExportDirTree(ctx, dirID, timeout)
}

func (d *DualDriver) ExportDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ExportDirTreeEntries(ctx, dirID, rootPath, timeout)
}

func (d *DualDriver) ExportStrmDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]models.File, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.ExportStrmDirTreeEntries(ctx, dirID, rootPath, timeout)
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

func (d *DualDriver) GetDownloadURL(ctx context.Context, pickCode string) (string, error) {
	return d.GetDownloadURLWithUA(ctx, pickCode, "")
}

func (d *DualDriver) GetDownloadURLWithUA(ctx context.Context, pickCode string, ua string) (string, error) {
	if d.cookieDriver == nil {
		return "", fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.GetDownloadURLWithUA(ctx, pickCode, ua)
}

func (d *DualDriver) DownloadInfo(ctx context.Context, pickCode string) (*models.DownloadInfo, error) {
	return d.DownloadInfoWithUA(ctx, pickCode, "")
}

func (d *DualDriver) DownloadInfoWithUA(ctx context.Context, pickCode string, ua string) (*models.DownloadInfo, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.DownloadInfoWithUA(ctx, pickCode, ua)
}

func (d *DualDriver) UploadFile(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.UploadFile(ctx, dirID, localPath)
}

func (d *DualDriver) UploadFileWithoutPickCode(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.UploadFileWithoutPickCode(ctx, dirID, localPath)
}

func (d *DualDriver) TryRapidUpload(ctx context.Context, dirID, localPath string) (*models.UploadResult, bool, error) {
	if d.cookieDriver == nil {
		return nil, false, fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.TryRapidUpload(ctx, dirID, localPath)
}

func (d *DualDriver) UploadReader(ctx context.Context, dirID, fileName string, fileSize int64, reader io.ReadSeeker) error {
	if d.cookieDriver == nil {
		return fmt.Errorf("cookie 驱动不可用")
	}
	return d.cookieDriver.UploadReader(ctx, dirID, fileName, fileSize, reader)
}

type SpaceInfoResponse struct {
	TotalSize   int64 `json:"total_size"`
	UsedSize    int64 `json:"used_size"`
	FileCount   int64 `json:"file_count"`
	FolderCount int64 `json:"folder_count"`
}

func (d *DualDriver) GetSpaceInfo(ctx context.Context) (*SpaceInfoResponse, error) {
	if d.cookieDriver == nil {
		return nil, fmt.Errorf("cookie 驱动不可用")
	}
	info, err := d.cookieDriver.GetSpaceInfo(ctx)
	if err != nil {
		return nil, err
	}
	return &SpaceInfoResponse{
		TotalSize: info.TotalSize,
		UsedSize:  info.UsedSize,
	}, nil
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
	return ""
}

func (d *DualDriver) SetOnTokenRefresh(_ func(accessToken, refreshToken string)) {}

func (d *DualDriver) InitClients(cookie string) {
	if d.cookieDriver != nil {
		d.cookieDriver.InitClients(cookie)
	}
}
