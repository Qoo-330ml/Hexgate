package dualdriver

import (
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

// BuildStorageDriver constructs a vfs.Driver from a configured StorageEntry.
func BuildStorageDriver(entry gcfg.StorageEntry) (vfs.Driver, error) {
	switch strings.ToLower(strings.TrimSpace(entry.Type)) {
	case string(vfs.KindWebDAV):
		return vfs.NewWebDAVDriver(vfs.WebDAVConfig{
			Name:        entry.Name,
			BaseURL:     entry.BaseURL,
			RootPath:    entry.RootPath,
			Username:    entry.Username,
			Password:    entry.Password,
			Token:       entry.Token,
			StreamMode:  entry.StreamMode,
			InsecureTLS: entry.InsecureTLS,
		})
	case string(vfs.KindOpenList), "alist":
		return vfs.NewOpenListDriver(vfs.OpenListConfig{
			Name:        entry.Name,
			BaseURL:     entry.BaseURL,
			RootPath:    entry.RootPath,
			Username:    entry.Username,
			Password:    entry.Password,
			Token:       entry.Token,
			StreamMode:  entry.StreamMode,
			InsecureTLS: entry.InsecureTLS,
		})
	default:
		return nil, fmt.Errorf("不支持的网盘存储类型: %s", entry.Type)
	}
}

// NewStorageDualDriver builds a DualDriver backed by a non-115 StorageEntry.
func NewStorageDualDriver(entry gcfg.StorageEntry) (*DualDriver, error) {
	drv, err := BuildStorageDriver(entry)
	if err != nil {
		return nil, err
	}
	return NewVFSDriver(drv), nil
}
