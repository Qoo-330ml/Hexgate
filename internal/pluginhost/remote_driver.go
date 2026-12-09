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

	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// HostPolicy controls core-enforced rate limits and concurrency per RemoteVFSDriver instance.
type HostPolicy struct {
	APIQPS        float64
	DownloadQPS   float64
	MaxConcurrent int
}

// RemoteVFSDriver adapts an external UDS vfsplugin instance into internal/vfs interfaces.
type RemoteVFSDriver struct {
	mgr        *Manager
	pluginType string
	cfg        vfsplugin.InstanceConfig
	cdnClient  *http.Client

	policyMu   sync.RWMutex
	apiLimiter *rate.Limiter
	dlLimiter  *rate.Limiter
	concSem    chan struct{}

	syncMu       sync.Mutex
	syncedSocket string
}

// NewRemoteVFSDriver validates storage configuration and returns a lazy plugin-backed VFS driver.
func NewRemoteVFSDriver(mgr *Manager, cfg vfsplugin.InstanceConfig) (*RemoteVFSDriver, error) {
	return NewRemoteVFSDriverWithPolicy(mgr, cfg, HostPolicy{})
}

// NewRemoteVFSDriverWithPolicy constructs a RemoteVFSDriver with host-enforced rate limits and concurrency.
func NewRemoteVFSDriverWithPolicy(mgr *Manager, cfg vfsplugin.InstanceConfig, policy HostPolicy) (*RemoteVFSDriver, error) {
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

	drv := &RemoteVFSDriver{
		mgr:        mgr,
		pluginType: pluginType,
		cfg:        cfg,
		cdnClient:  &http.Client{Transport: transport},
	}
	drv.SetHostPolicy(policy)
	return drv, nil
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

func (r *RemoteVFSDriver) InstanceConfig() vfsplugin.InstanceConfig {
	return r.cfg
}

// ExecuteAction invokes a manifest-declared action on this plugin instance under host permits.
func (r *RemoteVFSDriver) ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	return withClientRetry(r, ctx, func(c *vfsplugin.Client) (*vfsplugin.ActionResponse, error) {
		return c.ExecuteAction(ctx, r.cfg.ID, actionID, params)
	})
}

func (r *RemoteVFSDriver) CDNClient() *http.Client {
	if r == nil {
		return nil
	}
	return r.cdnClient
}

// SetQPS updates the host-enforced API rate limit for this instance (<=0 means unlimited).
func (r *RemoteVFSDriver) SetQPS(qps float64) {
	if r == nil {
		return
	}
	r.policyMu.Lock()
	defer r.policyMu.Unlock()
	if qps > 0 {
		r.apiLimiter = rate.NewLimiter(rate.Limit(qps), 1)
	} else {
		r.apiLimiter = nil
	}
}

// SetHostPolicy configures host-side API QPS, download/stream QPS, and concurrency semaphore.
func (r *RemoteVFSDriver) SetHostPolicy(policy HostPolicy) {
	if r == nil {
		return
	}
	r.policyMu.Lock()
	defer r.policyMu.Unlock()
	if policy.APIQPS > 0 {
		r.apiLimiter = rate.NewLimiter(rate.Limit(policy.APIQPS), 1)
	} else {
		r.apiLimiter = nil
	}
	if policy.DownloadQPS > 0 {
		r.dlLimiter = rate.NewLimiter(rate.Limit(policy.DownloadQPS), 1)
	} else {
		r.dlLimiter = nil
	}
	if policy.MaxConcurrent > 0 {
		r.concSem = make(chan struct{}, policy.MaxConcurrent)
	} else {
		r.concSem = nil
	}
}

func (r *RemoteVFSDriver) acquireHostPermit(ctx context.Context, isStream bool) (func(), error) {
	r.policyMu.RLock()
	sem := r.concSem
	limiter := r.apiLimiter
	if isStream && r.dlLimiter != nil {
		limiter = r.dlLimiter
	}
	r.policyMu.RUnlock()

	if sem != nil {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	release := func() {
		if sem != nil {
			<-sem
		}
	}
	if limiter != nil {
		if err := limiter.Wait(ctx); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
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
	return withClientRetryMode(r, ctx, false, fn)
}

func withClientRetryMode[T any](r *RemoteVFSDriver, ctx context.Context, isStream bool, fn func(*vfsplugin.Client) (T, error)) (T, error) {
	var zero T
	release, err := r.acquireHostPermit(ctx, isStream)
	if err != nil {
		return zero, err
	}
	defer release()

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
	res, err := r.ResolveStreamWithContext(ctx, vfsplugin.StreamRequest{
		Ref:       ref,
		UserAgent: userAgent,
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

// ResolveStreamWithContext resolves a stream with anonymous playback context under host QPS/concurrency permits.
func (r *RemoteVFSDriver) ResolveStreamWithContext(ctx context.Context, req vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
	return withClientRetryMode(r, ctx, true, func(c *vfsplugin.Client) (*vfsplugin.StreamResolution, error) {
		return c.ResolveStreamWithContext(ctx, r.cfg.ID, req)
	})
}

// LastDownloadDriverType implements vfs driver metadata reporting for redir302 playback logging.
func (r *RemoteVFSDriver) LastDownloadDriverType() string {
	if r == nil {
		return ""
	}
	return r.pluginType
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
	release, err := r.acquireHostPermit(ctx, false)
	if err != nil {
		return err
	}
	defer release()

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
