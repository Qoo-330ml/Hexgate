package pluginhost

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// RemoteVFSDriver adapts an external UDS vfsplugin instance into internal/vfs interfaces.
type RemoteVFSDriver struct {
	mgr        *Manager
	pluginType string
	cfg        vfsplugin.InstanceConfig
	cdnClient  *http.Client

	syncMu       sync.Mutex
	syncedSocket string
}

// NewRemoteVFSDriver validates storage configuration and returns a lazy plugin-backed VFS driver.
func NewRemoteVFSDriver(mgr *Manager, cfg vfsplugin.InstanceConfig) (*RemoteVFSDriver, error) {
	if mgr == nil {
		mgr = Default()
	}
	pluginType := NormalizePluginType(cfg.Type)
	if pluginType == "" {
		return nil, fmt.Errorf("网盘插件类型不能为空")
	}

	rawURL := strings.TrimSpace(cfg.BaseURL)
	if pluginType == string(vfsplugin.KindWebDAV) || pluginType == string(vfsplugin.KindOpenList) {
		if rawURL == "" {
			return nil, fmt.Errorf("%s 服务地址不能为空", displayLabel(pluginType))
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return nil, fmt.Errorf("%s 服务地址无效: %s", displayLabel(pluginType), rawURL)
		}
	}

	cfg.Type = pluginType
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = buildInstanceID(pluginType, cfg)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.InsecureTLS {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		transport.TLSClientConfig.InsecureSkipVerify = true
	}

	return &RemoteVFSDriver{
		mgr:        mgr,
		pluginType: pluginType,
		cfg:        cfg,
		cdnClient:  &http.Client{Transport: transport},
	}, nil
}

func displayLabel(pluginType string) string {
	switch pluginType {
	case string(vfsplugin.KindWebDAV):
		return "WebDAV"
	case string(vfsplugin.KindOpenList):
		return "OpenList"
	default:
		return pluginType
	}
}

func buildInstanceID(pluginType string, cfg vfsplugin.InstanceConfig) string {
	raw, _ := json.Marshal(cfg)
	sum := sha256.Sum256(raw)
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "default"
	}
	return fmt.Sprintf("%s-%s-%s", pluginType, name, hex.EncodeToString(sum[:6]))
}

func (r *RemoteVFSDriver) Kind() vfs.Kind {
	return vfs.Kind(r.pluginType)
}

func (r *RemoteVFSDriver) AccountName() string {
	return strings.TrimSpace(r.cfg.Name)
}

func (r *RemoteVFSDriver) CDNClient() *http.Client {
	if r == nil {
		return nil
	}
	return r.cdnClient
}

func (r *RemoteVFSDriver) ensureClientAndInstance(ctx context.Context, forceUpsert bool) (*vfsplugin.Client, error) {
	client, err := r.mgr.EnsureClient(ctx, r.pluginType)
	if err != nil {
		return nil, err
	}

	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	if !forceUpsert && r.syncedSocket == client.SocketPath() {
		return client, nil
	}
	if err := client.UpsertInstance(ctx, r.cfg); err != nil {
		return nil, err
	}
	r.syncedSocket = client.SocketPath()
	return client, nil
}

func withClientRetry[T any](r *RemoteVFSDriver, ctx context.Context, fn func(*vfsplugin.Client) (T, error)) (T, error) {
	var zero T
	client, err := r.ensureClientAndInstance(ctx, false)
	if err != nil {
		return zero, err
	}
	out, err := fn(client)
	if err == nil {
		return out, nil
	}
	var pe *vfsplugin.PluginError
	if errors.As(err, &pe) && pe != nil && pe.Code == vfsplugin.ErrCodeNotFound && strings.Contains(pe.Message, "instance not configured") {
		client, syncErr := r.ensureClientAndInstance(ctx, true)
		if syncErr != nil {
			return zero, syncErr
		}
		return fn(client)
	}
	return zero, err
}

func withClientRetryErr(r *RemoteVFSDriver, ctx context.Context, fn func(*vfsplugin.Client) error) error {
	_, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, fn(c)
	})
	return err
}

func (r *RemoteVFSDriver) LoginCheck(ctx context.Context) error {
	return withClientRetryErr(r, ctx, func(c *vfsplugin.Client) error {
		return c.TestInstance(ctx, r.cfg.ID)
	})
}

func (r *RemoteVFSDriver) List(ctx context.Context, dirRef string) ([]vfs.Entry, error) {
	entries, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) ([]vfsplugin.Entry, error) {
		return c.List(ctx, r.cfg.ID, dirRef)
	})
	if err != nil {
		return nil, err
	}
	return toVFSEntries(entries), nil
}

func (r *RemoteVFSDriver) StatByPath(ctx context.Context, cleanPath string) (*vfs.Entry, error) {
	entry, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) (*vfsplugin.Entry, error) {
		return c.StatByPath(ctx, r.cfg.ID, cleanPath)
	})
	if err != nil {
		return nil, err
	}
	return toVFSEntry(entry), nil
}

func (r *RemoteVFSDriver) StatByID(ctx context.Context, id string) (*vfs.Entry, error) {
	entry, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) (*vfsplugin.Entry, error) {
		return c.StatByID(ctx, r.cfg.ID, id)
	})
	if err != nil {
		return nil, err
	}
	return toVFSEntry(entry), nil
}

func (r *RemoteVFSDriver) MakeDir(ctx context.Context, parentRef, dirName string) (*vfs.Entry, error) {
	entry, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) (*vfsplugin.Entry, error) {
		return c.MakeDir(ctx, r.cfg.ID, parentRef, dirName)
	})
	if err != nil {
		return nil, err
	}
	return toVFSEntry(entry), nil
}

func (r *RemoteVFSDriver) Move(ctx context.Context, dstDirRef string, refs ...string) error {
	return withClientRetryErr(r, ctx, func(c *vfsplugin.Client) error {
		return c.Move(ctx, r.cfg.ID, dstDirRef, refs...)
	})
}

func (r *RemoteVFSDriver) Copy(ctx context.Context, dstDirRef string, refs ...string) error {
	return withClientRetryErr(r, ctx, func(c *vfsplugin.Client) error {
		return c.Copy(ctx, r.cfg.ID, dstDirRef, refs...)
	})
}

func (r *RemoteVFSDriver) Rename(ctx context.Context, ref, newName string) error {
	return withClientRetryErr(r, ctx, func(c *vfsplugin.Client) error {
		return c.Rename(ctx, r.cfg.ID, ref, newName)
	})
}

func (r *RemoteVFSDriver) Delete(ctx context.Context, refs ...string) error {
	return withClientRetryErr(r, ctx, func(c *vfsplugin.Client) error {
		return c.Delete(ctx, r.cfg.ID, refs...)
	})
}

func (r *RemoteVFSDriver) ResolveStream(ctx context.Context, ref, userAgent string) (*vfs.StreamResolution, error) {
	res, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) (*vfsplugin.StreamResolution, error) {
		return c.ResolveStream(ctx, r.cfg.ID, ref, userAgent)
	})
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &vfs.StreamResolution{
		URL:      res.URL,
		FileName: res.FileName,
		FileSize: res.FileSize,
		Ref:      res.Ref,
		Header:   res.Header,
		Mode:     vfs.StreamMode(res.Mode),
	}, nil
}

func (r *RemoteVFSDriver) ExportTreePaths(ctx context.Context, dirRef string, timeout time.Duration) ([]string, error) {
	entries, err := r.ExportTreeEntries(ctx, dirRef, vfs.ResolveRefAsPath(dirRef), timeout)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	return paths, nil
}

func (r *RemoteVFSDriver) ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]vfs.Entry, error) {
	entries, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) ([]vfsplugin.Entry, error) {
		return c.ExportTreeEntries(ctx, r.cfg.ID, dirRef, rootPath, timeout)
	})
	if err != nil {
		return nil, err
	}
	return toVFSEntries(entries), nil
}

func (r *RemoteVFSDriver) Search(ctx context.Context, keyword, dirRef string) ([]vfs.Entry, error) {
	entries, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) ([]vfsplugin.Entry, error) {
		return c.Search(ctx, r.cfg.ID, keyword, dirRef)
	})
	if err != nil {
		return nil, err
	}
	return toVFSEntries(entries), nil
}

func (r *RemoteVFSDriver) UploadReader(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.ReadSeeker) error {
	// Rewind between retry attempts only if the initial call fails on a freshly restarted plugin instance.
	client, err := r.ensureClientAndInstance(ctx, false)
	if err != nil {
		return err
	}
	err = client.UploadStream(ctx, r.cfg.ID, dstDirRef, fileName, fileSize, reader)
	if err == nil {
		return nil
	}
	var pe *vfsplugin.PluginError
	if errors.As(err, &pe) && pe != nil && pe.Code == vfsplugin.ErrCodeNotFound && strings.Contains(pe.Message, "instance not configured") {
		if _, seekErr := reader.Seek(0, io.SeekStart); seekErr == nil {
			client, syncErr := r.ensureClientAndInstance(ctx, true)
			if syncErr != nil {
				return syncErr
			}
			return client.UploadStream(ctx, r.cfg.ID, dstDirRef, fileName, fileSize, reader)
		}
	}
	return err
}

func (r *RemoteVFSDriver) GetSpaceInfo(ctx context.Context) (*vfs.SpaceInfo, error) {
	info, err := withClientRetry(r, ctx, func(c *vfsplugin.Client) (*vfsplugin.SpaceInfo, error) {
		return c.GetSpaceInfo(ctx, r.cfg.ID)
	})
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, nil
	}
	return &vfs.SpaceInfo{
		TotalSize: info.TotalSize,
		UsedSize:  info.UsedSize,
	}, nil
}

func toVFSEntry(e *vfsplugin.Entry) *vfs.Entry {
	if e == nil {
		return nil
	}
	cp := vfs.Entry{
		ID:         e.ID,
		ParentID:   e.ParentID,
		Name:       e.Name,
		Path:       e.Path,
		Size:       e.Size,
		IsDir:      e.IsDir,
		ModTime:    e.ModTime,
		CreateTime: e.CreateTime,
		Hash:       e.Hash,
		Ref:        e.Ref,
		ThumbURL:   e.ThumbURL,
	}
	return &cp
}

func toVFSEntries(entries []vfsplugin.Entry) []vfs.Entry {
	out := make([]vfs.Entry, 0, len(entries))
	for i := range entries {
		out = append(out, *toVFSEntry(&entries[i]))
	}
	return out
}

var (
	_ vfs.Driver            = (*RemoteVFSDriver)(nil)
	_ vfs.TreeExporter      = (*RemoteVFSDriver)(nil)
	_ vfs.Searcher          = (*RemoteVFSDriver)(nil)
	_ vfs.Uploader          = (*RemoteVFSDriver)(nil)
	_ vfs.SpaceReporter     = (*RemoteVFSDriver)(nil)
	_ vfs.CDNClientProvider = (*RemoteVFSDriver)(nil)
)
