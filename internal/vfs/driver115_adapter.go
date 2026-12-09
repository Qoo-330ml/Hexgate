package vfs

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
)

// Driver115Adapter exposes *driver115.Driver115 through the unified vfs.Driver contract.
type Driver115Adapter struct {
	drv *driver115.Driver115
}

// Wrap115 wraps an existing 115 driver instance as a vfs.Driver.
func Wrap115(drv *driver115.Driver115) *Driver115Adapter {
	return &Driver115Adapter{drv: drv}
}

func (a *Driver115Adapter) Raw() *driver115.Driver115 {
	if a == nil {
		return nil
	}
	return a.drv
}

func (a *Driver115Adapter) Kind() Kind { return Kind115 }

func (a *Driver115Adapter) AccountName() string {
	if a == nil || a.drv == nil {
		return ""
	}
	return a.drv.GetAccountName()
}

func (a *Driver115Adapter) LoginCheck(_ context.Context) error {
	if a == nil || a.drv == nil {
		return fmt.Errorf("115 驱动不可用")
	}
	return a.drv.LoginCheck()
}

func (a *Driver115Adapter) List(ctx context.Context, dirRef string) ([]Entry, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	dirID := strings.TrimSpace(dirRef)
	if dirID == "" || dirID == "/" {
		dirID = "0"
	}
	files, err := a.drv.ListFiles(ctx, dirID)
	if err != nil {
		return nil, err
	}
	return FromModelFiles(files), nil
}

func (a *Driver115Adapter) StatByPath(ctx context.Context, cleanPath string) (*Entry, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	f, err := a.drv.GetFileByPath(ctx, cleanPath)
	if err != nil {
		return nil, err
	}
	return FromModelFile(f), nil
}

func (a *Driver115Adapter) StatByID(ctx context.Context, id string) (*Entry, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	f, err := a.drv.GetFileInfo(ctx, id)
	if err != nil {
		return nil, err
	}
	return FromModelFile(f), nil
}

func (a *Driver115Adapter) MakeDir(ctx context.Context, parentRef, dirName string) (*Entry, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	if strings.TrimSpace(parentRef) == "" || parentRef == "/" {
		parentRef = "0"
	}
	f, err := a.drv.MakeDir(ctx, parentRef, dirName)
	if err != nil {
		return nil, err
	}
	return FromModelFile(f), nil
}

func (a *Driver115Adapter) Move(ctx context.Context, dstDirRef string, refs ...string) error {
	if a == nil || a.drv == nil {
		return fmt.Errorf("115 驱动不可用")
	}
	return a.drv.Move(ctx, dstDirRef, refs...)
}

func (a *Driver115Adapter) Copy(ctx context.Context, dstDirRef string, refs ...string) error {
	if a == nil || a.drv == nil {
		return fmt.Errorf("115 驱动不可用")
	}
	return a.drv.Copy(ctx, dstDirRef, refs...)
}

func (a *Driver115Adapter) Rename(ctx context.Context, ref, newName string) error {
	if a == nil || a.drv == nil {
		return fmt.Errorf("115 驱动不可用")
	}
	return a.drv.Rename(ctx, ref, newName)
}

func (a *Driver115Adapter) Delete(ctx context.Context, refs ...string) error {
	if a == nil || a.drv == nil {
		return fmt.Errorf("115 驱动不可用")
	}
	return a.drv.Delete(ctx, refs...)
}

func (a *Driver115Adapter) ResolveStream(ctx context.Context, ref, userAgent string) (*StreamResolution, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	info, err := a.drv.DownloadInfoWithUA(ctx, ref, userAgent)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("115 未返回下载地址")
	}
	return &StreamResolution{
		URL:      info.URL,
		FileName: info.FileName,
		FileSize: info.FileSize,
		Ref:      info.PickCode,
		Header:   info.Header,
		Mode:     StreamModeRedirect,
	}, nil
}

func (a *Driver115Adapter) ExportTreePaths(ctx context.Context, dirRef string, timeout time.Duration) ([]string, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	return a.drv.ExportDirTree(ctx, dirRef, timeout)
}

func (a *Driver115Adapter) ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]Entry, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	files, err := a.drv.ExportDirTreeEntries(ctx, dirRef, rootPath, timeout)
	if err != nil {
		return nil, err
	}
	return FromModelFiles(files), nil
}

func (a *Driver115Adapter) Search(ctx context.Context, keyword, dirRef string) ([]Entry, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	files, err := a.drv.Search(ctx, keyword, dirRef)
	if err != nil {
		return nil, err
	}
	return FromModelFiles(files), nil
}

func (a *Driver115Adapter) UploadReader(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.ReadSeeker) error {
	if a == nil || a.drv == nil {
		return fmt.Errorf("115 驱动不可用")
	}
	return a.drv.UploadReader(ctx, dstDirRef, fileName, fileSize, reader)
}

func (a *Driver115Adapter) GetSpaceInfo(ctx context.Context) (*SpaceInfo, error) {
	if a == nil || a.drv == nil {
		return nil, fmt.Errorf("115 驱动不可用")
	}
	info, err := a.drv.GetSpaceInfo(ctx)
	if err != nil {
		return nil, err
	}
	return &SpaceInfo{
		TotalSize: info.TotalSize,
		UsedSize:  info.UsedSize,
	}, nil
}

func (a *Driver115Adapter) CDNClient() *http.Client {
	return nil
}

var (
	_ Driver        = (*Driver115Adapter)(nil)
	_ TreeExporter  = (*Driver115Adapter)(nil)
	_ Searcher      = (*Driver115Adapter)(nil)
	_ Uploader      = (*Driver115Adapter)(nil)
	_ SpaceReporter = (*Driver115Adapter)(nil)
)
