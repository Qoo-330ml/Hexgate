package pluginhost

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type registeredDownloader struct {
	pluginType string
	instanceID string
	cfgHash    string
	client     *RemoteDownloaderClient
}

// RemoteDownloaderClient wraps an external UDS downloader plugin instance with host-enforced
// concurrency/QPS permits and automatic BootID instance resync.
type RemoteDownloaderClient struct {
	mgr        *Manager
	pluginType string
	cfg        vfsplugin.InstanceConfig

	policyMu   sync.RWMutex
	policy     HostPolicy
	apiLimiter *rate.Limiter
	concSem    chan struct{}

	syncMu       sync.Mutex
	syncedBootID string
	syncedSocket string
	syncVersion  uint64
}

// NewRemoteDownloaderClientWithPolicy constructs a host-managed downloader plugin client.
func NewRemoteDownloaderClientWithPolicy(mgr *Manager, cfg vfsplugin.InstanceConfig, policy HostPolicy) (*RemoteDownloaderClient, error) {
	if mgr == nil {
		mgr = Default()
	}
	pluginType := NormalizePluginType(cfg.Type)
	if pluginType == "" {
		return nil, fmt.Errorf("下载器插件类型不能为空")
	}
	cfg.Type = pluginType
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = buildInstanceID(pluginType, cfg)
	}
	c := &RemoteDownloaderClient{
		mgr:        mgr,
		pluginType: pluginType,
		cfg:        cfg,
	}
	c.SetHostPolicy(policy)
	return c, nil
}

func (r *RemoteDownloaderClient) PluginType() string                       { return r.pluginType }
func (r *RemoteDownloaderClient) InstanceID() string                       { return r.cfg.ID }
func (r *RemoteDownloaderClient) InstanceConfig() vfsplugin.InstanceConfig { return r.cfg }

// SetHostPolicy updates API QPS and concurrency limits on this downloader instance.
func (r *RemoteDownloaderClient) SetHostPolicy(policy HostPolicy) {
	if r == nil {
		return
	}
	r.policyMu.Lock()
	defer r.policyMu.Unlock()
	if r.policy == policy {
		return
	}
	if r.policy.APIQPS != policy.APIQPS {
		if policy.APIQPS > 0 {
			if r.apiLimiter != nil {
				r.apiLimiter.SetLimit(rate.Limit(policy.APIQPS))
			} else {
				r.apiLimiter = rate.NewLimiter(rate.Limit(policy.APIQPS), 2)
			}
		} else {
			r.apiLimiter = nil
		}
	}
	if r.policy.MaxConcurrent != policy.MaxConcurrent {
		if policy.MaxConcurrent > 0 {
			r.concSem = make(chan struct{}, policy.MaxConcurrent)
		} else {
			r.concSem = nil
		}
	}
	r.policy = policy
}

func (r *RemoteDownloaderClient) markSynced(bootID, socketPath string) {
	r.syncMu.Lock()
	r.syncedBootID = bootID
	r.syncedSocket = socketPath
	r.syncVersion++
	r.syncMu.Unlock()
}

func (r *RemoteDownloaderClient) acquireHostPermit(ctx context.Context) (func(), error) {
	r.policyMu.RLock()
	sem := r.concSem
	apiLim := r.apiLimiter
	r.policyMu.RUnlock()

	if apiLim != nil {
		if err := apiLim.Wait(ctx); err != nil {
			return nil, err
		}
	}
	if sem != nil {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return func() {
		if sem != nil {
			<-sem
		}
	}, nil
}

func (r *RemoteDownloaderClient) ensureClientAndInstance(ctx context.Context, forceUpsert bool, expectedVersion uint64) (*vfsplugin.Client, uint64, error) {
	client, bootID, err := r.mgr.EnsureClientWithBootID(ctx, r.pluginType)
	if err != nil {
		return nil, 0, err
	}
	sock := client.SocketPath()
	r.syncMu.Lock()
	defer r.syncMu.Unlock()

	if !forceUpsert && r.syncedBootID != "" && r.syncedBootID == bootID && r.syncedSocket == sock {
		return client, r.syncVersion, nil
	}
	if forceUpsert && expectedVersion > 0 && r.syncVersion != expectedVersion && r.syncedBootID == bootID && r.syncedSocket == sock {
		return client, r.syncVersion, nil
	}
	if err := client.UpsertInstance(ctx, r.cfg); err != nil {
		return nil, 0, err
	}
	r.syncedBootID = bootID
	r.syncedSocket = sock
	r.syncVersion++
	return client, r.syncVersion, nil
}

func withDownloaderClientRetry[T any](r *RemoteDownloaderClient, ctx context.Context, idempotent bool, fn func(*vfsplugin.Client) (T, error)) (T, error) {
	var zero T
	release, err := r.acquireHostPermit(ctx)
	if err != nil {
		return zero, err
	}
	defer release()

	client, ver, err := r.ensureClientAndInstance(ctx, false, 0)
	if err != nil {
		return zero, err
	}
	res, err := fn(client)
	if err == nil {
		return res, nil
	}
	if vfsplugin.IsNotFound(err) && strings.Contains(strings.ToLower(err.Error()), "instance not configured") {
		client, _, reErr := r.ensureClientAndInstance(ctx, true, ver)
		if reErr != nil {
			return zero, reErr
		}
		return fn(client)
	}
	if idempotent && isTransportRetryable(ctx, err) {
		r.mgr.InvalidateClient(r.pluginType, client)
		client, _, reErr := r.ensureClientAndInstance(ctx, true, ver)
		if reErr != nil {
			return zero, err
		}
		return fn(client)
	}
	return zero, err
}

func (r *RemoteDownloaderClient) TestConnection(ctx context.Context) error {
	_, err := withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.TestInstance(ctx, r.cfg.ID)
	})
	return err
}

func (r *RemoteDownloaderClient) GetStatus(ctx context.Context) (*vfsplugin.DownloaderStatusResponse, error) {
	return withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (*vfsplugin.DownloaderStatusResponse, error) {
		return c.GetDownloaderStatus(ctx, r.cfg.ID)
	})
}

func (r *RemoteDownloaderClient) Submit(ctx context.Context, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error) {
	return withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.DownloaderSubmitResponse, error) {
		return c.SubmitDownload(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteDownloaderClient) GetTorrent(ctx context.Context, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error) {
	return withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (*vfsplugin.DownloaderTask, error) {
		return c.GetDownloaderTorrent(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteDownloaderClient) ListTasks(ctx context.Context, req vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error) {
	return withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (*vfsplugin.DownloaderListResponse, error) {
		return c.ListDownloaderTasks(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteDownloaderClient) SetFileSelection(ctx context.Context, req vfsplugin.DownloaderSelectFilesRequest) (*vfsplugin.DownloaderSelectFilesResponse, error) {
	return withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (*vfsplugin.DownloaderSelectFilesResponse, error) {
		return c.SetDownloaderFileSelection(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteDownloaderClient) Resume(ctx context.Context, infoHash string) error {
	_, err := withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.ResumeDownloaderTask(ctx, r.cfg.ID, infoHash)
	})
	return err
}

func (r *RemoteDownloaderClient) Recheck(ctx context.Context, infoHash string) error {
	_, err := withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.RecheckDownloaderTask(ctx, r.cfg.ID, infoHash)
	})
	return err
}

func (r *RemoteDownloaderClient) SetLocation(ctx context.Context, infoHash, savePath string) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.MoveDownloaderTask(ctx, r.cfg.ID, infoHash, savePath)
	})
	return err
}

func (r *RemoteDownloaderClient) DeleteTasks(ctx context.Context, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error) {
	return withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.DownloaderDeleteResponse, error) {
		return c.DeleteDownloaderTasks(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteDownloaderClient) GetLimits(ctx context.Context) (*vfsplugin.DownloaderLimits, error) {
	return withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (*vfsplugin.DownloaderLimits, error) {
		return c.GetDownloaderLimits(ctx, r.cfg.ID)
	})
}

func (r *RemoteDownloaderClient) SetLimits(ctx context.Context, req vfsplugin.DownloaderLimits) (*vfsplugin.DownloaderLimits, error) {
	return withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.DownloaderLimits, error) {
		return c.SetDownloaderLimits(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteDownloaderClient) PauseTasks(ctx context.Context, hashes []string) error {
	_, err := withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.PauseDownloaderTasks(ctx, r.cfg.ID, hashes)
	})
	return err
}

func (r *RemoteDownloaderClient) ResumeTasks(ctx context.Context, hashes []string) error {
	_, err := withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.ResumeDownloaderTasks(ctx, r.cfg.ID, hashes)
	})
	return err
}

func (r *RemoteDownloaderClient) ReannounceTasks(ctx context.Context, hashes []string) error {
	_, err := withDownloaderClientRetry(r, ctx, true, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.ReannounceDownloaderTasks(ctx, r.cfg.ID, hashes)
	})
	return err
}

func (r *RemoteDownloaderClient) SetCategory(ctx context.Context, req vfsplugin.DownloaderSetCategoryRequest) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.SetDownloaderCategory(ctx, r.cfg.ID, req)
	})
	return err
}

func (r *RemoteDownloaderClient) UpdateTags(ctx context.Context, req vfsplugin.DownloaderTagsRequest) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.UpdateDownloaderTags(ctx, r.cfg.ID, req)
	})
	return err
}

func (r *RemoteDownloaderClient) SetTaskLimits(ctx context.Context, req vfsplugin.DownloaderTaskLimitsRequest) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.SetDownloaderTaskLimits(ctx, r.cfg.ID, req)
	})
	return err
}

func (r *RemoteDownloaderClient) SetTaskOptions(ctx context.Context, req vfsplugin.DownloaderTaskOptionsRequest) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.SetDownloaderTaskOptions(ctx, r.cfg.ID, req)
	})
	return err
}

func (r *RemoteDownloaderClient) SetQueuePosition(ctx context.Context, req vfsplugin.DownloaderQueueRequest) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.SetDownloaderQueuePosition(ctx, r.cfg.ID, req)
	})
	return err
}

func (r *RemoteDownloaderClient) SetShareLimits(ctx context.Context, req vfsplugin.DownloaderShareLimitsRequest) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.SetDownloaderShareLimits(ctx, r.cfg.ID, req)
	})
	return err
}

func (r *RemoteDownloaderClient) ManageTrackers(ctx context.Context, req vfsplugin.DownloaderTrackersRequest) error {
	_, err := withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.ManageDownloaderTrackers(ctx, r.cfg.ID, req)
	})
	return err
}

func (r *RemoteDownloaderClient) ReplaceTrackers(ctx context.Context, req vfsplugin.DownloaderReplaceTrackerRequest) (*vfsplugin.DownloaderReplaceTrackerResponse, error) {
	return withDownloaderClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.DownloaderReplaceTrackerResponse, error) {
		return c.ReplaceDownloaderTrackers(ctx, r.cfg.ID, req)
	})
}

// AcquireDownloaderClient returns a shared, host-managed RemoteDownloaderClient for the given instance.
func (m *Manager) AcquireDownloaderClient(cfg vfsplugin.InstanceConfig, policy HostPolicy) (*RemoteDownloaderClient, error) {
	if m == nil {
		m = Default()
	}
	pluginType := NormalizePluginType(cfg.Type)
	cfg.Type = pluginType
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = buildInstanceID(pluginType, cfg)
	}
	key := driverRegistryKey(pluginType, cfg.ID)
	cfgHash := hashInstanceConfig(cfg)

	m.mu.Lock()
	if m.downloaders == nil {
		m.downloaders = make(map[string]*registeredDownloader)
	}
	if existing := m.downloaders[key]; existing != nil && existing.client != nil && existing.cfgHash == cfgHash {
		cli := existing.client
		m.mu.Unlock()
		cli.SetHostPolicy(policy)
		return cli, nil
	}
	m.mu.Unlock()

	cli, err := NewRemoteDownloaderClientWithPolicy(m, cfg, policy)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if existing := m.downloaders[key]; existing != nil && existing.client != nil && existing.cfgHash == cfgHash {
		winner := existing.client
		m.mu.Unlock()
		winner.SetHostPolicy(policy)
		return winner, nil
	}
	m.downloaders[key] = &registeredDownloader{
		pluginType: pluginType,
		instanceID: cfg.ID,
		cfgHash:    cfgHash,
		client:     cli,
	}
	m.mu.Unlock()
	return cli, nil
}
