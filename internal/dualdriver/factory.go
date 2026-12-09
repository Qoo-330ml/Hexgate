package dualdriver

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// BuildStorageDriver constructs an external-plugin-backed vfs.Driver from a configured StorageEntry.
func BuildStorageDriver(entry gcfg.StorageEntry) (vfs.Driver, error) {
	return BuildPluginInstanceDriver(entry.ToPluginInstance())
}

// BuildPluginInstanceDriver constructs an external-plugin-backed vfs.Driver from a unified PluginInstance
// with host-enforced QPS and concurrency policies via the shared host registry.
func BuildPluginInstanceDriver(inst gcfg.PluginInstance) (vfs.Driver, error) {
	pluginType := pluginhost.NormalizePluginType(inst.Type)
	if pluginType == "" {
		return nil, fmt.Errorf("不支持的网盘插件类型: %s", inst.Type)
	}
	return pluginhost.Default().AcquireDriver(vfsplugin.InstanceConfig{
		ID:          inst.ID,
		Name:        inst.Name,
		Type:        pluginType,
		Enabled:     inst.Enabled,
		BaseURL:     inst.BaseURL,
		RootPath:    inst.RootPath,
		Username:    inst.Username,
		Password:    inst.Password,
		Token:       inst.Token,
		StreamMode:  inst.StreamMode,
		InsecureTLS: inst.InsecureTLS,
		Extra:       inst.Extra,
	}, pluginhost.HostPolicy{
		APIQPS:         inst.HostPolicy.QPS,
		DownloadQPS:    inst.HostPolicy.DownloadQPS,
		MaxConcurrent:  inst.HostPolicy.MaxConcurrent,
		MinIntervalSec: inst.HostPolicy.MinIntervalSec,
		JitterRatio:    inst.HostPolicy.JitterRatio,
	})
}

// NewStorageDualDriver builds a DualDriver backed by an external storage plugin instance.
func NewStorageDualDriver(entry gcfg.StorageEntry) (*DualDriver, error) {
	drv, err := BuildStorageDriver(entry)
	if err != nil {
		return nil, err
	}
	return NewVFSDriver(drv), nil
}

// NewPluginInstanceDualDriver builds a DualDriver backed by a unified PluginInstance.
func NewPluginInstanceDualDriver(inst gcfg.PluginInstance) (*DualDriver, error) {
	drv, err := BuildPluginInstanceDriver(inst)
	if err != nil {
		return nil, err
	}
	return NewVFSDriver(drv), nil
}

// NewCookie115DualDriver builds a DualDriver backed by the external hexgate-driver-115 plugin.
func NewCookie115DualDriver(name, cookie string, qps float64, proxy string) (*DualDriver, error) {
	trimmedCookie := strings.TrimSpace(cookie)
	if trimmedCookie == "" {
		return nil, fmt.Errorf("115 Cookie 不能为空")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "default"
	}
	sum := sha256.Sum256([]byte(name + "\x00" + trimmedCookie))
	extra := map[string]any{
		"cookie": trimmedCookie,
		"role":   "main",
	}
	if strings.TrimSpace(proxy) != "" {
		extra["proxy"] = strings.TrimSpace(proxy)
	}
	return NewPluginInstanceDualDriver(gcfg.PluginInstance{
		ID:      "115-cookie-" + hex.EncodeToString(sum[:6]),
		Name:    name,
		Type:    string(vfs.Kind115),
		Enabled: true,
		Token:   trimmedCookie,
		Extra:   extra,
		HostPolicy: gcfg.PluginHostPolicy{
			QPS: qps,
		},
	})
}

// NewOpen115DualDriver builds a DualDriver backed by hexgate-driver-115 in open115 auth mode.
func NewOpen115DualDriver(clientID, name, refreshToken, accessToken string, expiresIn, tokenObtainedAt int64, qps float64) (*DualDriver, error) {
	rt := strings.TrimSpace(refreshToken)
	if rt == "" {
		return nil, fmt.Errorf("115 Open refresh_token 不能为空")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "open115"
	}
	sum := sha256.Sum256([]byte(name + "\x00" + rt))
	return NewPluginInstanceDualDriver(gcfg.PluginInstance{
		ID:      "115-open-" + hex.EncodeToString(sum[:6]),
		Name:    name,
		Type:    string(vfs.Kind115),
		Enabled: true,
		Token:   rt,
		Extra: map[string]any{
			"auth_mode":         "open115",
			"client_id":         strings.TrimSpace(clientID),
			"refresh_token":     rt,
			"access_token":      strings.TrimSpace(accessToken),
			"expires_in":        expiresIn,
			"token_obtained_at": tokenObtainedAt,
		},
		HostPolicy: gcfg.PluginHostPolicy{
			QPS: qps,
		},
	})
}
