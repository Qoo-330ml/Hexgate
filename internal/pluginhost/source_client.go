package pluginhost

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type registeredSource struct {
	pluginType string
	instanceID string
	cfgHash    string
	client     *RemoteSourceClient
}

// RemoteSourceClient wraps an external UDS source plugin instance with host-enforced
// interval+jitter rate limiting, QPS/concurrency permits, and automatic BootID resync.
type RemoteSourceClient struct {
	mgr        *Manager
	pluginType string
	cfg        vfsplugin.InstanceConfig

	policyMu        sync.RWMutex
	policy          HostPolicy
	apiLimiter      *rate.Limiter
	intervalLimiter *IntervalLimiter
	concSem         chan struct{}

	syncMu       sync.Mutex
	syncedBootID string
	syncedSocket string
	syncVersion  uint64
}

// NewRemoteSourceClientWithPolicy constructs a host-managed source plugin client.
func NewRemoteSourceClientWithPolicy(mgr *Manager, cfg vfsplugin.InstanceConfig, policy HostPolicy) (*RemoteSourceClient, error) {
	if mgr == nil {
		mgr = Default()
	}
	pluginType := NormalizePluginType(cfg.Type)
	if pluginType == "" {
		return nil, fmt.Errorf("资源源插件类型不能为空")
	}
	cfg.Type = pluginType
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = buildInstanceID(pluginType, cfg)
	}
	c := &RemoteSourceClient{
		mgr:        mgr,
		pluginType: pluginType,
		cfg:        cfg,
	}
	c.SetHostPolicy(policy)
	return c, nil
}

func (r *RemoteSourceClient) PluginType() string                       { return r.pluginType }
func (r *RemoteSourceClient) InstanceID() string                       { return r.cfg.ID }
func (r *RemoteSourceClient) InstanceConfig() vfsplugin.InstanceConfig { return r.cfg }

// SetHostPolicy updates interval+jitter, API QPS, and concurrency limits on this source instance.
func (r *RemoteSourceClient) SetHostPolicy(policy HostPolicy) {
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
				r.apiLimiter = rate.NewLimiter(rate.Limit(policy.APIQPS), 1)
			}
		} else {
			r.apiLimiter = nil
		}
	}
	if r.policy.MinIntervalSec != policy.MinIntervalSec || r.policy.JitterRatio != policy.JitterRatio {
		if policy.MinIntervalSec > 0 {
			if r.intervalLimiter == nil {
				r.intervalLimiter = NewIntervalLimiter(policy.MinIntervalSec, policy.JitterRatio)
			} else {
				r.intervalLimiter.Configure(policy.MinIntervalSec, policy.JitterRatio)
			}
		} else {
			r.intervalLimiter = nil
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

func (r *RemoteSourceClient) markSynced(bootID, socketPath string) {
	r.syncMu.Lock()
	r.syncedBootID = bootID
	r.syncedSocket = socketPath
	r.syncVersion++
	r.syncMu.Unlock()
}

func (r *RemoteSourceClient) acquireHostPermit(ctx context.Context) (func(), error) {
	r.policyMu.RLock()
	sem := r.concSem
	apiLim := r.apiLimiter
	intLim := r.intervalLimiter
	r.policyMu.RUnlock()

	if intLim != nil {
		if err := intLim.Wait(ctx); err != nil {
			return nil, err
		}
	}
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

func (r *RemoteSourceClient) ensureClientAndInstance(ctx context.Context, forceUpsert bool, expectedVersion uint64) (*vfsplugin.Client, uint64, error) {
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

func withSourceClientRetry[T any](r *RemoteSourceClient, ctx context.Context, skipPermit bool, fn func(*vfsplugin.Client) (T, error)) (T, error) {
	var zero T
	if !skipPermit {
		release, err := r.acquireHostPermit(ctx)
		if err != nil {
			return zero, err
		}
		defer release()
	}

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
	if isTransportRetryable(ctx, err) {
		r.mgr.InvalidateClient(r.pluginType, client)
		client, _, reErr := r.ensureClientAndInstance(ctx, true, ver)
		if reErr != nil {
			return zero, err
		}
		return fn(client)
	}
	return zero, err
}

func (r *RemoteSourceClient) TestConnection(ctx context.Context) error {
	_, err := withSourceClientRetry(r, ctx, false, func(c *vfsplugin.Client) (struct{}, error) {
		return struct{}{}, c.TestInstance(ctx, r.cfg.ID)
	})
	return err
}

func (r *RemoteSourceClient) SearchSources(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	return withSourceClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.SourceItemsResponse, error) {
		return c.SearchSources(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteSourceClient) FetchFeed(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	return withSourceClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.SourceItemsResponse, error) {
		return c.FetchSourceFeed(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteSourceClient) GetSourceDetail(ctx context.Context, req vfsplugin.SourceDetailRequest) (*vfsplugin.SourceItem, error) {
	return withSourceClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.SourceItem, error) {
		return c.GetSourceDetail(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteSourceClient) FetchSourcePayload(ctx context.Context, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	return withSourceClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.SourcePayloadResponse, error) {
		return c.FetchSourcePayload(ctx, r.cfg.ID, req)
	})
}

func (r *RemoteSourceClient) DiagnoseSource(ctx context.Context) (*vfsplugin.SourceDiagnoseResponse, error) {
	return withSourceClientRetry(r, ctx, false, func(c *vfsplugin.Client) (*vfsplugin.SourceDiagnoseResponse, error) {
		return c.DiagnoseSource(ctx, r.cfg.ID)
	})
}

// AcquireSourceClient returns a shared, host-managed RemoteSourceClient for the given source plugin instance.
func (m *Manager) AcquireSourceClient(cfg vfsplugin.InstanceConfig, policy HostPolicy) (*RemoteSourceClient, error) {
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
	if m.sources == nil {
		m.sources = make(map[string]*registeredSource)
	}
	if existing := m.sources[key]; existing != nil && existing.client != nil && existing.cfgHash == cfgHash {
		cli := existing.client
		m.mu.Unlock()
		cli.SetHostPolicy(policy)
		return cli, nil
	}
	m.mu.Unlock()

	cli, err := NewRemoteSourceClientWithPolicy(m, cfg, policy)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if existing := m.sources[key]; existing != nil && existing.client != nil && existing.cfgHash == cfgHash {
		winner := existing.client
		m.mu.Unlock()
		winner.SetHostPolicy(policy)
		return winner, nil
	}
	m.sources[key] = &registeredSource{
		pluginType: pluginType,
		instanceID: cfg.ID,
		cfgHash:    cfgHash,
		client:     cli,
	}
	m.mu.Unlock()
	return cli, nil
}
