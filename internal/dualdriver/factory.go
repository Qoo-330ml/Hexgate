package dualdriver

import (
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// BuildStorageDriver constructs an external-plugin-backed vfs.Driver from a configured StorageEntry.
func BuildStorageDriver(entry gcfg.StorageEntry) (vfs.Driver, error) {
	switch strings.ToLower(strings.TrimSpace(entry.Type)) {
	case string(vfs.KindWebDAV), string(vfs.KindOpenList), "alist":
		return pluginhost.NewRemoteVFSDriver(pluginhost.Default(), vfsplugin.InstanceConfig{
			Name:        entry.Name,
			Type:        pluginhost.NormalizePluginType(entry.Type),
			Enabled:     entry.Enabled,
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

// NewStorageDualDriver builds a DualDriver backed by an external storage plugin instance.
func NewStorageDualDriver(entry gcfg.StorageEntry) (*DualDriver, error) {
	drv, err := BuildStorageDriver(entry)
	if err != nil {
		return nil, err
	}
	return NewVFSDriver(drv), nil
}
