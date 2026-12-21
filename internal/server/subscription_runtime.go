package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/hexpool"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"golang.org/x/sync/singleflight"
)

type actionStorageDriver interface {
	ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error)
}

// serverSourceCatalog bridges internal/subscription to host-managed external UDS source plugins.
type serverSourceCatalog struct {
	cfg *gcfg.Config
}

func (c *serverSourceCatalog) ListActiveSources() []subscription.SourceInstanceDescriptor {
	if c.cfg == nil {
		return nil
	}
	active := c.cfg.ActivePluginInstancesByCategory("source")
	if len(active) == 0 {
		return nil
	}
	manifests := map[string]vfsplugin.Manifest{}
	for _, m := range pluginhost.Default().ListLoadedManifests() {
		manifests[pluginhost.NormalizePluginType(m.ID)] = m
	}
	out := make([]subscription.SourceInstanceDescriptor, 0, len(active))
	for _, inst := range active {
		normType := pluginhost.NormalizePluginType(inst.Type)
		var caps []vfsplugin.Capability
		if m, ok := manifests[normType]; ok {
			caps = m.Capabilities
		} else {
			lCtx, lCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if mf, err := pluginhost.Default().LookupPluginManifest(lCtx, normType); err == nil && mf != nil {
				caps = mf.Capabilities
				manifests[normType] = *mf
			}
			lCancel()
		}
		out = append(out, subscription.SourceInstanceDescriptor{
			ID:           inst.ID,
			Name:         inst.Name,
			PluginType:   normType,
			Capabilities: caps,
		})
	}
	return out
}

func (c *serverSourceCatalog) acquireSource(instanceID string) (*pluginhost.RemoteSourceClient, error) {
	if c.cfg == nil {
		return nil, fmt.Errorf("配置未加载")
	}
	inst := c.cfg.FindPluginInstanceAny(instanceID)
	if inst == nil || !inst.Enabled || inst.NormalizedCategory() != "source" {
		return nil, fmt.Errorf("未找到启用的资源源插件实例: %s", instanceID)
	}
	pol := pluginhost.HostPolicy{
		APIQPS:         inst.HostPolicy.QPS,
		DownloadQPS:    inst.HostPolicy.DownloadQPS,
		MinIntervalSec: inst.HostPolicy.MinIntervalSec,
		JitterRatio:    inst.HostPolicy.JitterRatio,
		MaxConcurrent:  inst.HostPolicy.MaxConcurrent,
	}
	if pol.MinIntervalSec == 0 && pol.APIQPS == 0 {
		pol.MinIntervalSec = 1.5
		pol.JitterRatio = 0.2
	}
	return pluginhost.Default().AcquireSourceClient(toPluginRPCConfigWithSystem(*inst, c.cfg.System.Proxy), pol)
}

func (c *serverSourceCatalog) SearchSource(ctx context.Context, instanceID string, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	cli, err := c.acquireSource(instanceID)
	if err != nil {
		return nil, err
	}
	return cli.SearchSources(ctx, req)
}

func (c *serverSourceCatalog) FetchSourceFeed(ctx context.Context, instanceID string, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	cli, err := c.acquireSource(instanceID)
	if err != nil {
		return nil, err
	}
	return cli.FetchFeed(ctx, req)
}

func (c *serverSourceCatalog) FetchSourcePayload(ctx context.Context, instanceID string, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	cli, err := c.acquireSource(instanceID)
	if err != nil {
		return nil, err
	}
	return cli.FetchSourcePayload(ctx, req)
}

func (c *serverSourceCatalog) GetSourceDetail(ctx context.Context, instanceID string, req vfsplugin.SourceDetailRequest) (*vfsplugin.SourceItem, error) {
	cli, err := c.acquireSource(instanceID)
	if err != nil {
		return nil, err
	}
	return cli.GetSourceDetail(ctx, req)
}

// serverDownloaderCatalog bridges internal/subscription to host-managed external UDS downloader plugins.
type serverDownloaderCatalog struct {
	cfg *gcfg.Config
}

func (d *serverDownloaderCatalog) ListActiveDownloaders() []subscription.DownloaderInstanceDescriptor {
	if d.cfg == nil {
		return nil
	}
	active := d.cfg.ActivePluginInstancesByCategory("downloader")
	if len(active) == 0 {
		return nil
	}
	manifests := map[string]vfsplugin.Manifest{}
	for _, m := range pluginhost.Default().ListLoadedManifests() {
		manifests[pluginhost.NormalizePluginType(m.ID)] = m
	}
	out := make([]subscription.DownloaderInstanceDescriptor, 0, len(active))
	for _, inst := range active {
		normType := pluginhost.NormalizePluginType(inst.Type)
		var caps []vfsplugin.Capability
		if m, ok := manifests[normType]; ok {
			caps = m.Capabilities
		}
		out = append(out, subscription.DownloaderInstanceDescriptor{
			ID:           inst.ID,
			Name:         inst.Name,
			PluginType:   normType,
			Capabilities: caps,
		})
	}
	return out
}

func (d *serverDownloaderCatalog) acquireDownloader(downloaderID string) (*pluginhost.RemoteDownloaderClient, error) {
	if d.cfg == nil {
		return nil, fmt.Errorf("配置未加载")
	}
	inst := d.cfg.FindPluginInstanceAny(downloaderID)
	if inst == nil || !inst.Enabled || inst.NormalizedCategory() != "downloader" {
		return nil, fmt.Errorf("未找到启用的下载器插件实例: %s", downloaderID)
	}
	pol := pluginhost.HostPolicy{
		APIQPS:        inst.HostPolicy.QPS,
		MaxConcurrent: inst.HostPolicy.MaxConcurrent,
	}
	if pol.APIQPS == 0 {
		pol.APIQPS = 5
	}
	if pol.MaxConcurrent == 0 {
		pol.MaxConcurrent = 4
	}
	return pluginhost.Default().AcquireDownloaderClient(toPluginRPCConfig(*inst), pol)
}

func (d *serverDownloaderCatalog) GetStatus(ctx context.Context, downloaderID string) (*vfsplugin.DownloaderStatusResponse, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.GetStatus(ctx)
}

func (d *serverDownloaderCatalog) Submit(ctx context.Context, downloaderID string, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.Submit(ctx, req)
}

func (d *serverDownloaderCatalog) GetTorrent(ctx context.Context, downloaderID string, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.GetTorrent(ctx, req)
}

func (d *serverDownloaderCatalog) ListTasks(ctx context.Context, downloaderID string, req vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.ListTasks(ctx, req)
}

func (d *serverDownloaderCatalog) SetFileSelection(ctx context.Context, downloaderID string, req vfsplugin.DownloaderSelectFilesRequest) (*vfsplugin.DownloaderSelectFilesResponse, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.SetFileSelection(ctx, req)
}

func (d *serverDownloaderCatalog) Resume(ctx context.Context, downloaderID, infoHash string) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.Resume(ctx, infoHash)
}

func (d *serverDownloaderCatalog) Recheck(ctx context.Context, downloaderID, infoHash string) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.Recheck(ctx, infoHash)
}

func (d *serverDownloaderCatalog) SetLocation(ctx context.Context, downloaderID, infoHash, savePath string) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.SetLocation(ctx, infoHash, savePath)
}

func (d *serverDownloaderCatalog) DeleteTasks(ctx context.Context, downloaderID string, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.DeleteTasks(ctx, req)
}

func (d *serverDownloaderCatalog) GetLimits(ctx context.Context, downloaderID string) (*vfsplugin.DownloaderLimits, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.GetLimits(ctx)
}

func (d *serverDownloaderCatalog) SetLimits(ctx context.Context, downloaderID string, req vfsplugin.DownloaderLimits) (*vfsplugin.DownloaderLimits, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.SetLimits(ctx, req)
}

func (d *serverDownloaderCatalog) PauseTasks(ctx context.Context, downloaderID string, hashes []string) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.PauseTasks(ctx, hashes)
}

func (d *serverDownloaderCatalog) ResumeTasks(ctx context.Context, downloaderID string, hashes []string) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.ResumeTasks(ctx, hashes)
}

func (d *serverDownloaderCatalog) ReannounceTasks(ctx context.Context, downloaderID string, hashes []string) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.ReannounceTasks(ctx, hashes)
}

func (d *serverDownloaderCatalog) SetCategory(ctx context.Context, downloaderID string, req vfsplugin.DownloaderSetCategoryRequest) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.SetCategory(ctx, req)
}

func (d *serverDownloaderCatalog) UpdateTags(ctx context.Context, downloaderID string, req vfsplugin.DownloaderTagsRequest) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.UpdateTags(ctx, req)
}

func (d *serverDownloaderCatalog) SetTaskLimits(ctx context.Context, downloaderID string, req vfsplugin.DownloaderTaskLimitsRequest) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.SetTaskLimits(ctx, req)
}

func (d *serverDownloaderCatalog) SetTaskOptions(ctx context.Context, downloaderID string, req vfsplugin.DownloaderTaskOptionsRequest) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.SetTaskOptions(ctx, req)
}

func (d *serverDownloaderCatalog) SetQueuePosition(ctx context.Context, downloaderID string, req vfsplugin.DownloaderQueueRequest) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.SetQueuePosition(ctx, req)
}

func (d *serverDownloaderCatalog) SetShareLimits(ctx context.Context, downloaderID string, req vfsplugin.DownloaderShareLimitsRequest) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.SetShareLimits(ctx, req)
}

func (d *serverDownloaderCatalog) ManageTrackers(ctx context.Context, downloaderID string, req vfsplugin.DownloaderTrackersRequest) error {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return err
	}
	return cli.ManageTrackers(ctx, req)
}

func (d *serverDownloaderCatalog) ReplaceTrackers(ctx context.Context, downloaderID string, req vfsplugin.DownloaderReplaceTrackerRequest) (*vfsplugin.DownloaderReplaceTrackerResponse, error) {
	cli, err := d.acquireDownloader(downloaderID)
	if err != nil {
		return nil, err
	}
	return cli.ReplaceTrackers(ctx, req)
}

// serverDeliveryBackend bridges L1/L2/L3 subscription delivery to Hexgate's VFS storage plugins
// and locked-identity MediaPipelineJob -> Organizer -> Cloud STRM workflow.
type serverDeliveryBackend struct {
	cfg *gcfg.Config
}

func (b *serverDeliveryBackend) StorageProvider(storageID string) string {
	if b.cfg == nil {
		return ""
	}
	target := strings.TrimSpace(storageID)
	if target == "" {
		return ""
	}
	if inst := b.cfg.FindPluginInstance(target); inst != nil {
		return pluginhost.NormalizePluginType(inst.Type)
	}
	for _, mc := range b.cfg.Cookies.MainCookies {
		if strings.EqualFold(strings.TrimSpace(mc.Name), target) {
			return string(vfsplugin.Kind115)
		}
	}
	if b.cfg.FindLogicalMain115Account(target) != nil {
		return string(vfsplugin.Kind115)
	}
	return ""
}

func (b *serverDeliveryBackend) manifestForStorage(storageID string) (vfsplugin.Manifest, bool) {
	prov := b.StorageProvider(storageID)
	if prov == "" {
		return vfsplugin.Manifest{}, false
	}
	for _, m := range pluginhost.Default().ListLoadedManifests() {
		if pluginhost.NormalizePluginType(m.ID) == prov {
			return m, true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if cli, err := pluginhost.Default().EnsureClient(ctx, prov); err == nil {
		if m, err := cli.Manifest(ctx); err == nil && m != nil {
			return *m, true
		}
	}
	return vfsplugin.Manifest{}, false
}

func (b *serverDeliveryBackend) isOpen115Storage(storageID string) bool {
	if b.cfg == nil {
		return false
	}
	target := strings.TrimSpace(storageID)
	if target == "" {
		return false
	}
	if inst := b.cfg.FindPluginInstance(target); inst != nil {
		if pluginhost.NormalizePluginType(inst.Type) == string(vfsplugin.Kind115) {
			if inst.Extra != nil {
				if mode, ok := inst.Extra["auth_mode"].(string); ok {
					lower := strings.ToLower(strings.TrimSpace(mode))
					if lower == "open" || lower == "115open" || lower == "openapi" {
						return true
					}
				}
				hasOpenToken := strings.TrimSpace(fmt.Sprint(inst.Extra["access_token"])) != "" && strings.TrimSpace(fmt.Sprint(inst.Extra["access_token"])) != "<nil>"
				hasCookie := strings.TrimSpace(fmt.Sprint(inst.Extra["cookie"])) != "" && strings.TrimSpace(fmt.Sprint(inst.Extra["cookie"])) != "<nil>"
				if hasOpenToken && !hasCookie && strings.TrimSpace(inst.Token) == "" {
					return true
				}
			}
		}
	}
	return false
}

func (b *serverDeliveryBackend) SupportsShareTransfer(storageID string) bool {
	if b.isOpen115Storage(storageID) {
		return false
	}
	m, ok := b.manifestForStorage(storageID)
	return ok && m.HasCapability(vfsplugin.CapShareTransfer)
}

func (b *serverDeliveryBackend) SupportsOfflineDownload(storageID string) bool {
	if b.isOpen115Storage(storageID) {
		return false
	}
	m, ok := b.manifestForStorage(storageID)
	return ok && m.HasCapability(vfsplugin.CapOfflineDownload)
}

func (b *serverDeliveryBackend) resolveStorageDriver(storageID string) (actionStorageDriver, string, error) {
	if b.cfg == nil {
		return nil, "", fmt.Errorf("配置未加载")
	}
	target := strings.TrimSpace(storageID)
	if inst := b.cfg.FindPluginInstance(target); inst != nil {
		pol := pluginhost.HostPolicy{
			APIQPS:         inst.HostPolicy.QPS,
			DownloadQPS:    inst.HostPolicy.DownloadQPS,
			MinIntervalSec: inst.HostPolicy.MinIntervalSec,
			JitterRatio:    inst.HostPolicy.JitterRatio,
			MaxConcurrent:  inst.HostPolicy.MaxConcurrent,
		}
		drv, err := pluginhost.Default().AcquireDriver(toPluginRPCConfig(*inst), pol)
		return drv, inst.Name, err
	}
	// Fallback to 115 cookie pool via existing buildShareTransferDriver helper.
	// Unwrap DualDriver.VFS() so callers receive the underlying RemoteVFSDriver
	// implementing vfs.Driver (StatByPath/MakeDir) and ExecuteActionLong (upload_local).
	drv, err := buildShareTransferDriver(b.cfg, target)
	if err != nil {
		return nil, target, err
	}
	return unwrapActionStorageDriver(drv), target, nil
}

func unwrapActionStorageDriver(drv actionStorageDriver) actionStorageDriver {
	if drv == nil {
		return nil
	}
	if holder, ok := drv.(interface{ VFS() vfs.Driver }); ok {
		if inner := holder.VFS(); inner != nil {
			if act, ok := inner.(actionStorageDriver); ok {
				return act
			}
		}
	}
	return drv
}

func mapSharePluginError(err error) error {
	if err == nil {
		return nil
	}
	var pe *vfsplugin.PluginError
	if errors.As(err, &pe) && pe != nil {
		if pe.Details != nil {
			switch fmt.Sprint(pe.Details["share_error"]) {
			case "share_expired":
				return fmt.Errorf("%w: %s", subscription.ErrShareExpired, pe.Message)
			case "share_banned":
				return fmt.Errorf("%w: %s", subscription.ErrShareBanned, pe.Message)
			case "quota_exceeded":
				return fmt.Errorf("%w: %s", subscription.ErrQuotaExceeded, pe.Message)
			}
		}
		if pe.Code == vfsplugin.ErrCodeNotFound {
			return fmt.Errorf("%w: %s", subscription.ErrShareExpired, pe.Message)
		}
		if pe.Code == vfsplugin.ErrCodeRiskBlocked {
			return fmt.Errorf("%w: %s", subscription.ErrShareBanned, pe.Message)
		}
	}
	return err
}

const (
	serverStatic115ShareListTTL        = 6 * time.Hour
	serverStatic115ShareListNegTTL     = 30 * time.Minute
	serverStatic115ShareListMaxEntries = 512
)

type cachedServerShareList struct {
	entries    []subscription.ShareFileEntry
	shareTitle string
	err        error
	expiresAt  time.Time
}

type serverStaticShareListCache struct {
	mu      sync.Mutex
	entries map[string]cachedServerShareList
	group   singleflight.Group
	nowFn   func() time.Time
}

var static115ShareListCache = &serverStaticShareListCache{
	entries: make(map[string]cachedServerShareList),
	nowFn:   time.Now,
}

func (c *serverStaticShareListCache) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func resetStatic115ShareListCacheForTest() {
	static115ShareListCache.mu.Lock()
	static115ShareListCache.entries = make(map[string]cachedServerShareList)
	static115ShareListCache.nowFn = time.Now
	static115ShareListCache.mu.Unlock()
}

func cloneServerShareEntries(src []subscription.ShareFileEntry) []subscription.ShareFileEntry {
	if len(src) == 0 {
		return nil
	}
	out := make([]subscription.ShareFileEntry, len(src))
	copy(out, src)
	return out
}

func isStatic115ShareListTarget(provider, shareURL string) bool {
	if strings.EqualFold(strings.TrimSpace(provider), "115") {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(shareURL))
	return strings.Contains(lower, "115.com/s/") ||
		strings.Contains(lower, "115cdn.com/s/") ||
		strings.Contains(lower, "anxia.com/s/")
}

func (c *serverStaticShareListCache) get(key string, now time.Time) (cachedServerShareList, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.entries[key]
	if !ok {
		return cachedServerShareList{}, false
	}
	if !now.Before(item.expiresAt) {
		delete(c.entries, key)
		return cachedServerShareList{}, false
	}
	return item, true
}

func (c *serverStaticShareListCache) set(key string, item cachedServerShareList, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]cachedServerShareList)
	}
	if len(c.entries) >= serverStatic115ShareListMaxEntries {
		for k, v := range c.entries {
			if !now.Before(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= serverStatic115ShareListMaxEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range c.entries {
				if oldestKey == "" || v.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = item
}

func (b *serverDeliveryBackend) listShareFilesLive(ctx context.Context, storageID, shareURL, receiveCode string) ([]subscription.ShareFileEntry, string, error) {
	drv, _, err := b.resolveStorageDriver(storageID)
	if err != nil {
		return nil, "", err
	}
	params := map[string]any{"link": shareURL}
	if strings.TrimSpace(receiveCode) != "" {
		params["receive_code"] = strings.TrimSpace(receiveCode)
	}
	resp, err := drv.ExecuteAction(ctx, "share_list", params)
	if err != nil {
		return nil, "", mapSharePluginError(err)
	}
	shareTitle, _ := resp.Data["share_title"].(string)
	if resp.Data["files"] == nil {
		return nil, shareTitle, nil
	}
	rawFiles, err := json.Marshal(resp.Data["files"])
	if err != nil {
		return nil, shareTitle, fmt.Errorf("序列化分享文件列表失败: %w", err)
	}
	var entries []subscription.ShareFileEntry
	if err := json.Unmarshal(rawFiles, &entries); err != nil {
		return nil, shareTitle, fmt.Errorf("解析分享文件列表失败: %w", err)
	}
	return entries, shareTitle, nil
}

func (b *serverDeliveryBackend) ListShareFiles(ctx context.Context, storageID, shareURL, receiveCode string) ([]subscription.ShareFileEntry, string, error) {
	return listShareFilesWithCache(ctx, static115ShareListCache, storageID, b.StorageProvider(storageID), shareURL, receiveCode, func(callCtx context.Context) ([]subscription.ShareFileEntry, string, error) {
		return b.listShareFilesLive(callCtx, storageID, shareURL, receiveCode)
	})
}

func listShareFilesWithCache(
	ctx context.Context,
	cache *serverStaticShareListCache,
	storageID, provider, shareURL, receiveCode string,
	fetchFn func(context.Context) ([]subscription.ShareFileEntry, string, error),
) ([]subscription.ShareFileEntry, string, error) {
	if cache == nil || !isStatic115ShareListTarget(provider, shareURL) {
		return fetchFn(ctx)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
	}
	cacheKey := strings.ToLower(strings.TrimSpace(storageID)) + "|" + strings.TrimSpace(shareURL) + "|" + strings.TrimSpace(receiveCode)
	if shareCode := subscription.Extract115ShareCode(shareURL); shareCode != "" {
		cacheKey = "115:" + shareCode
	}
	bypass := subscription.ShouldBypassStaticShareCache(ctx)
	if !bypass {
		if hit, ok := cache.get(cacheKey, cache.now()); ok {
			return cloneServerShareEntries(hit.entries), hit.shareTitle, hit.err
		}
	}

	sfKey := cacheKey
	if bypass {
		sfKey = "bypass|" + cacheKey
	}
	resAny, _, _ := cache.group.Do(sfKey, func() (any, error) {
		now := cache.now()
		if !bypass {
			if hit, ok := cache.get(cacheKey, now); ok {
				return hit, nil
			}
		}
		baseCtx := ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), 45*time.Second)
		defer cancel()
		entries, shareTitle, err := fetchFn(callCtx)
		result := cachedServerShareList{
			entries:    cloneServerShareEntries(entries),
			shareTitle: shareTitle,
			err:        err,
		}
		if err == nil || errors.Is(err, subscription.ErrShareExpired) || errors.Is(err, subscription.ErrShareBanned) {
			ttl := serverStatic115ShareListTTL
			if err != nil {
				ttl = serverStatic115ShareListNegTTL
			}
			nowAfter := cache.now()
			result.expiresAt = nowAfter.Add(ttl)
			cache.set(cacheKey, result, nowAfter)
		}
		return result, nil
	})
	res, _ := resAny.(cachedServerShareList)
	return cloneServerShareEntries(res.entries), res.shareTitle, res.err
}

func (b *serverDeliveryBackend) TransferShare(ctx context.Context, req subscription.ShareTransferRequest) (*subscription.ShareTransferOutcome, error) {
	if b.cfg == nil {
		return nil, fmt.Errorf("配置未加载")
	}
	drv, driverName, err := b.resolveStorageDriver(req.StorageID)
	if err != nil {
		return nil, err
	}

	savePath := gcfg.DefaultTransferInboxDir
	taskIndex := -1
	var task gcfg.OrganizerTask
	if req.PipelineHint.OrganizerTaskIndex != nil && *req.PipelineHint.OrganizerTaskIndex >= 0 && *req.PipelineHint.OrganizerTaskIndex < len(b.cfg.Organizer.Tasks) {
		candTask := b.cfg.Organizer.Tasks[*req.PipelineHint.OrganizerTaskIndex]
		if !strings.EqualFold(strings.TrimSpace(candTask.TaskType), "local") {
			taskIndex = *req.PipelineHint.OrganizerTaskIndex
			task = candTask
		}
	}
	if taskIndex < 0 {
		if idx, matched, findErr := findOrganizerTaskBySourcePathForDriver(b.cfg, savePath, driverName); findErr == nil {
			taskIndex = idx
			task = matched
		}
	}

	params := map[string]any{
		"link":      req.ShareURL,
		"save_path": savePath,
	}
	if strings.TrimSpace(req.ReceiveCode) != "" {
		params["receive_code"] = strings.TrimSpace(req.ReceiveCode)
	}
	if len(req.FileIDs) > 0 {
		params["file_ids"] = req.FileIDs
	}
	if len(req.FileNames) > 0 {
		params["file_names"] = req.FileNames
	}

	resp, err := drv.ExecuteAction(ctx, "share_transfer", params)
	if err != nil {
		return nil, mapSharePluginError(err)
	}

	receivedIDs := stringSliceFromMap(resp.Data, "received_file_ids")
	alreadyReceived, _ := resp.Data["already_received"].(bool)
	topLevel := stringSliceFromMap(resp.Data, "top_level")
	if len(topLevel) == 0 && len(req.FileNames) > 0 {
		topLevel = req.FileNames
	}
	shareCode, _ := resp.Data["share_code"].(string)
	receiveCode, _ := resp.Data["receive_code"].(string)

	outcome := &subscription.ShareTransferOutcome{
		SavePath:        savePath,
		ReceivedFileIDs: receivedIDs,
		AlreadyReceived: alreadyReceived,
		RemotePath:      savePath,
	}

	// Wire into MediaPipelineJob -> Organizer -> Cloud STRM when an organizer task is matched.
	if store != nil && taskIndex >= 0 && task.Enabled {
		strmTasks := req.PipelineHint.StrmTaskIndexes
		if len(strmTasks) == 0 {
			strmTasks = b.resolvePlaybackStrmTasks(task, req.PipelineHint.PlaybackStorageID, driverName)
		}
		autoOrganize := b.cfg.Organizer.ShareTransfer.AutoOrganize
		autoSTRM := (b.cfg.Organizer.ShareTransfer.AutoGenerateStrm || len(strmTasks) > 0) && autoOrganize
		seasonNum := req.PipelineHint.SeasonNumber
		if strings.EqualFold(strings.TrimSpace(req.PipelineHint.MediaType), "movie") {
			seasonNum = nil
		}
		pipeReq := shareTransferRequest{
			Link:              req.ShareURL,
			SavePath:          savePath,
			SubscriptionID:    req.PipelineHint.SubscriptionID,
			TMDBID:            req.PipelineHint.TMDBID,
			MediaType:         req.PipelineHint.MediaType,
			CanonicalTitle:    req.PipelineHint.CanonicalTitle,
			OriginalTitle:     req.PipelineHint.OriginalTitle,
			Year:              req.PipelineHint.Year,
			SeasonNumber:      seasonNum,
			Origin:            req.PipelineHint.Origin,
			OverwriteExisting: req.PipelineHint.OverwriteExisting,
		}
		pipeJob, pErr := buildMediaPipelineJob(pipeReq, taskIndex, strmTasks, autoOrganize, autoSTRM)
		if pErr != nil {
			hexlog.New("error", "subscription", "sub.share_pipeline_build_failed").
				Narrative("分享转存完成后构建媒体流水线失败，已阻止跳过整理直接入库").
				Group("路径", hexlog.Mono("转存目录", savePath)).
				Error(pErr).
				Emit(store)
			return outcome, fmt.Errorf("构建媒体整理流水线失败: %w", pErr)
		}
		if cErr := store.CreateMediaPipelineJob(pipeJob); cErr != nil {
			hexlog.New("error", "subscription", "sub.share_pipeline_save_failed").
				Narrative("分享转存完成后保存媒体流水线失败").
				Group("路径", hexlog.Mono("转存目录", savePath)).
				Error(cErr).
				Emit(store)
			return outcome, fmt.Errorf("保存媒体整理流水线失败: %w", cErr)
		}
		outcome.PipelineJobID = pipeJob.ID
		var snapID uint
		if autoOrganize {
			snapID = recordPendingShareTransferTopLevel(taskIndex, savePath, shareCode, receiveCode, pipeJob.ID, topLevel)
		}
		if mErr := markMediaPipelineTransferred(pipeJob.ID, snapID, autoOrganize, autoSTRM); mErr != nil {
			hexlog.New("error", "subscription", "sub.share_pipeline_ready_failed").
				Narrative("分享转存后更新媒体流水线 #%d 状态失败", pipeJob.ID).
				Error(mErr).
				Emit(store)
			return outcome, mErr
		}
		if (autoOrganize && snapID > 0) || autoSTRM {
			enqueuePostShareTransferFlow(postShareTransferJob{
				PipelineJobID:    pipeJob.ID,
				TaskIndex:        taskIndex,
				Task:             task,
				StrmTasks:        strmTasks,
				AutoOrganize:     autoOrganize && snapID > 0,
				AutoGenerateStrm: autoSTRM,
				TMDBID:           req.PipelineHint.TMDBID,
				MediaType:        req.PipelineHint.MediaType,
				SeasonNumber:     seasonNum,
				SnapshotID:       snapID,
			})
		}
	}
	return outcome, nil
}

// resolvePlaybackStrmTasks supports transfer_storage_id + playback_storage_id separation:
// when a subscription targets OpenList/WebDAV for STRM playback, prefer STRM tasks bound to that playback storage.
func (b *serverDeliveryBackend) resolvePlaybackStrmTasks(task gcfg.OrganizerTask, playbackStorageID, transferDriverName string) []int {
	if b.cfg == nil {
		return nil
	}
	if pb := strings.TrimSpace(playbackStorageID); pb != "" && !strings.EqualFold(pb, transferDriverName) {
		var matched []int
		pbName := pb
		if inst := b.cfg.FindPluginInstance(pb); inst != nil && inst.Name != "" {
			pbName = inst.Name
		}
		for idx, st := range b.cfg.Strm.Tasks {
			if !st.Enabled {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(st.DriverName), pb) || strings.EqualFold(strings.TrimSpace(st.DriverName), pbName) {
				matched = append(matched, idx)
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}
	return matchingStrmTaskIndexes(b.cfg, task)
}

func (b *serverDeliveryBackend) resolveCloudOfflineTarget(storageID, reqSavePath string, hint subscription.MediaPipelineHint) (int, gcfg.OrganizerTask, string) {
	return b.resolveCloudOfflineTargetWithDriver(storageID, "", reqSavePath, hint)
}

func (b *serverDeliveryBackend) resolveCloudOfflineTargetWithDriver(storageID, resolvedDriverName, reqSavePath string, hint subscription.MediaPipelineHint) (int, gcfg.OrganizerTask, string) {
	savePath := gcfg.DefaultTransferInboxDir
	taskIndex := -1
	var task gcfg.OrganizerTask
	if b.cfg == nil {
		return taskIndex, task, savePath
	}
	if hint.OrganizerTaskIndex != nil && *hint.OrganizerTaskIndex >= 0 && *hint.OrganizerTaskIndex < len(b.cfg.Organizer.Tasks) {
		candTask := b.cfg.Organizer.Tasks[*hint.OrganizerTaskIndex]
		if !strings.EqualFold(strings.TrimSpace(candTask.TaskType), "local") {
			taskIndex = *hint.OrganizerTaskIndex
			task = candTask
		}
	}
	if taskIndex < 0 {
		driverName := strings.TrimSpace(resolvedDriverName)
		if driverName == "" {
			_, driverName, _ = b.resolveStorageDriver(storageID)
		}
		if idx, matched, findErr := findOrganizerTaskBySourcePathForDriver(b.cfg, savePath, driverName); findErr == nil {
			taskIndex = idx
			task = matched
		}
	}
	return taskIndex, task, savePath
}

func (b *serverDeliveryBackend) SubmitCloudOffline(ctx context.Context, req subscription.CloudOfflineRequest) (string, error) {
	drv, resolvedName, err := b.resolveStorageDriver(req.StorageID)
	if err != nil {
		return "", err
	}
	dirID := "0"
	_, _, savePath := b.resolveCloudOfflineTargetWithDriver(req.StorageID, resolvedName, req.SavePath, req.PipelineHint)
	if savePath != "" && savePath != "/" {
		if vfsDrv, ok := drv.(vfs.Driver); ok {
			entry, statErr := ensureRemoteDirPath(ctx, vfsDrv, savePath)
			if statErr != nil || entry == nil || strings.TrimSpace(entry.ID) == "" {
				return "", fmt.Errorf("创建或解析离线保存目录 %s 失败: %w", savePath, statErr)
			}
			dirID = entry.ID
		} else if statter, ok := drv.(interface {
			StatByPath(ctx context.Context, cleanPath string) (*vfs.Entry, error)
		}); ok {
			entry, statErr := statter.StatByPath(ctx, savePath)
			if statErr != nil || entry == nil || strings.TrimSpace(entry.ID) == "" {
				return "", fmt.Errorf("解析离线保存目录 %s 失败: %w", savePath, statErr)
			}
			dirID = entry.ID
		} else {
			return "", fmt.Errorf("存储驱动不支持查询离线保存目录: %s", savePath)
		}
	}
	prov := b.StorageProvider(req.StorageID)
	offlineURLs := splitOfflineURLs(req.URL)
	singleURL := strings.TrimSpace(req.URL)
	if len(offlineURLs) > 0 {
		singleURL = offlineURLs[0]
	}
	var resp *vfsplugin.ActionResponse
	switch prov {
	case "123pan":
		resp, err = drv.ExecuteAction(ctx, "offline_download", map[string]any{
			"url":    singleURL,
			"dir_id": dirID,
		})
	case "guangyapan":
		params := map[string]any{"url": singleURL}
		if dirID != "" && dirID != "0" {
			params["parent_id"] = dirID
		}
		resp, err = drv.ExecuteAction(ctx, "offline_download", params)
	default:
		submitURLs := offlineURLs
		if len(submitURLs) == 0 && singleURL != "" {
			submitURLs = []string{singleURL}
		}
		resp, err = drv.ExecuteAction(ctx, "offline_add", map[string]any{
			"urls":   submitURLs,
			"dir_id": dirID,
		})
	}
	if err != nil {
		if prov != "123pan" && prov != "guangyapan" && len(offlineURLs) <= 1 && isOfflineTaskExistedError(err) {
			if h := extractOfflineURLHash(singleURL); h != "" {
				return h, nil
			}
		}
		return "", err
	}
	if prov != "123pan" && prov != "guangyapan" {
		cloudOffline115Cache.invalidate(canonicalOfflineListCacheKey(resolvedName, req.StorageID))
	}
	if resp != nil {
		if tid := strings.TrimSpace(resp.TaskID); tid != "" {
			return tid, nil
		}
		if resp.Data != nil {
			if rawID, ok := resp.Data["task_id"]; ok && fmt.Sprint(rawID) != "" && fmt.Sprint(rawID) != "0" {
				return strings.TrimSpace(fmt.Sprint(rawID)), nil
			}
		}
		if h := firstReturnedOfflineHash(resp); h != "" {
			return h, nil
		}
	}
	if len(offlineURLs) <= 1 {
		if h := extractOfflineURLHash(singleURL); h != "" {
			return h, nil
		}
	}
	return fmt.Sprintf("offline-%d", time.Now().UnixNano()), nil
}

func splitOfflineURLs(raw string) []string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isHexHashString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// extractED2KHash extracts the lowercase 32-char hex MD4 hash from an ed2k://|file|...|size|<hash>|/ URI.
func extractED2KHash(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(strings.ToLower(trimmed), "ed2k://") {
		return ""
	}
	parts := strings.Split(trimmed, "|")
	if len(parts) < 5 || !strings.EqualFold(strings.TrimSpace(parts[1]), "file") {
		return ""
	}
	h := strings.TrimSpace(parts[4])
	if len(h) == 32 && isHexHashString(h) {
		return strings.ToLower(h)
	}
	return ""
}

// extractOfflineURLHash extracts a canonical lowercase hex hash from a magnet (40-char SHA1)
// or ed2k (32-char MD4) offline link.
func extractOfflineURLHash(rawURL string) string {
	if h := vfsplugin.ExtractMagnetInfoHash(rawURL); h != "" {
		return h
	}
	return extractED2KHash(rawURL)
}

// normalizeOfflineTaskHash normalizes a 115 offline task hash: 40-char hex (BT),
// 32-char hex (ED2K/HTTP), or 32-char base32 BTIH fallback.
func normalizeOfflineTaskHash(raw string) string {
	s := strings.TrimSpace(raw)
	if (len(s) == 40 || len(s) == 32) && isHexHashString(s) {
		return strings.ToLower(s)
	}
	return vfsplugin.NormalizeInfoHash(s)
}

func isOfflineTaskExistedError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "offline task existed") ||
		strings.Contains(lower, `"errcode":10008`) ||
		strings.Contains(lower, `"errcode":"10008"`) ||
		strings.Contains(err.Error(), "任务已存在") ||
		strings.Contains(err.Error(), "任务已经存在")
}

func firstReturnedOfflineHash(resp *vfsplugin.ActionResponse) string {
	if resp == nil || resp.Data == nil {
		return ""
	}
	raw, ok := resp.Data["hashes"]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case []string:
		for _, item := range v {
			if h := normalizeOfflineTaskHash(item); h != "" {
				return h
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				if h := normalizeOfflineTaskHash(s); h != "" {
					return h
				}
			}
		}
	}
	return ""
}

// CompleteCloudOfflinePipeline creates a locked MediaPipelineJob + ShareTransferSnapshot once a
// cloud offline download finishes, so the landed files are organized with the subscription's TMDB ID.
func (b *serverDeliveryBackend) CompleteCloudOfflinePipeline(ctx context.Context, req subscription.CloudOfflineCompleteRequest) (uint, error) {
	if b.cfg == nil || store == nil {
		return 0, nil
	}
	_, driverName, _ := b.resolveStorageDriver(req.StorageID)
	taskIndex, task, savePath := b.resolveCloudOfflineTargetWithDriver(req.StorageID, driverName, req.SavePath, req.PipelineHint)
	if taskIndex < 0 || !task.Enabled {
		return 0, nil
	}
	itemName := strings.TrimSpace(req.ItemName)
	if itemName == "" {
		return 0, fmt.Errorf("云端离线完成但驱动未返回落地文件名，无法安全构建锁定快照")
	}
	strmTasks := req.PipelineHint.StrmTaskIndexes
	if len(strmTasks) == 0 {
		strmTasks = b.resolvePlaybackStrmTasks(task, req.PipelineHint.PlaybackStorageID, driverName)
	}
	autoOrganize := b.cfg.Organizer.ShareTransfer.AutoOrganize
	autoSTRM := (b.cfg.Organizer.ShareTransfer.AutoGenerateStrm || len(strmTasks) > 0) && autoOrganize
	if !autoOrganize && !autoSTRM {
		return 0, nil
	}
	origin := strings.TrimSpace(req.PipelineHint.Origin)
	if origin == "" {
		origin = "subscription"
	}
	seasonNum := req.PipelineHint.SeasonNumber
	if strings.EqualFold(strings.TrimSpace(req.PipelineHint.MediaType), "movie") {
		seasonNum = nil
	}
	pipeReq := shareTransferRequest{
		SavePath:          savePath,
		SubscriptionID:    req.PipelineHint.SubscriptionID,
		TMDBID:            req.PipelineHint.TMDBID,
		MediaType:         req.PipelineHint.MediaType,
		CanonicalTitle:    req.PipelineHint.CanonicalTitle,
		OriginalTitle:     req.PipelineHint.OriginalTitle,
		Year:              req.PipelineHint.Year,
		SeasonNumber:      seasonNum,
		Origin:            origin,
		OverwriteExisting: req.PipelineHint.OverwriteExisting,
	}
	pipeJob, err := buildMediaPipelineJob(pipeReq, taskIndex, strmTasks, autoOrganize, autoSTRM)
	if err != nil {
		return 0, err
	}
	if err := store.CreateMediaPipelineJob(pipeJob); err != nil {
		return 0, err
	}
	shareCode := "offline"
	if tid := strings.TrimSpace(req.TaskID); tid != "" {
		shareCode = "offline:" + tid
	}
	var snapID uint
	if autoOrganize {
		snapID = recordPendingShareTransferTopLevel(taskIndex, savePath, shareCode, "", pipeJob.ID, []string{itemName})
	}
	if err := markMediaPipelineTransferred(pipeJob.ID, snapID, autoOrganize, autoSTRM); err != nil {
		return pipeJob.ID, err
	}
	if (autoOrganize && snapID > 0) || autoSTRM {
		enqueuePostShareTransferFlow(postShareTransferJob{
			PipelineJobID:    pipeJob.ID,
			TaskIndex:        taskIndex,
			Task:             task,
			StrmTasks:        strmTasks,
			AutoOrganize:     autoOrganize && snapID > 0,
			AutoGenerateStrm: autoSTRM,
			TMDBID:           req.PipelineHint.TMDBID,
			MediaType:        req.PipelineHint.MediaType,
			SeasonNumber:     seasonNum,
			SnapshotID:       snapID,
		})
	}
	return pipeJob.ID, nil
}

func extractMagnetInfoHash(rawURL string) string {
	return vfsplugin.ExtractMagnetInfoHash(rawURL)
}

func offlineTaskMatches(taskID, rawURL, taskInfoHash, taskURL string) bool {
	targetHash := normalizeOfflineTaskHash(taskID)
	if targetHash == "" {
		targetHash = extractOfflineURLHash(rawURL)
	}
	if targetHash != "" {
		gotHash := normalizeOfflineTaskHash(taskInfoHash)
		if gotHash == "" {
			gotHash = extractOfflineURLHash(taskURL)
		}
		if gotHash != "" {
			return gotHash == targetHash
		}
	}
	needle := strings.ToLower(strings.TrimSpace(rawURL))
	if needle == "" {
		return false
	}
	return strings.ToLower(strings.TrimSpace(taskURL)) == needle
}

const cloudOffline115CacheTTL = 25 * time.Second

type cloudOffline115Task struct {
	InfoHash string  `json:"info_hash"`
	URL      string  `json:"url"`
	Status   int     `json:"status"`
	Percent  float64 `json:"percentDone"`
	Name     string  `json:"name"`
}

type cloudOffline115Snapshot struct {
	fetchedAt time.Time
	pages     [][]cloudOffline115Task
	exhausted bool
}

type cloudOfflinePageCall struct {
	done        chan struct{}
	tasks       []cloudOffline115Task
	err         error
	invalidated bool
}

type cloudOffline115Bucket struct {
	mu         sync.Mutex
	generation uint64
	snapshot   *cloudOffline115Snapshot
	inflight   map[int]*cloudOfflinePageCall
}

type cloudOffline115ListCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	nowFn   func() time.Time
	buckets map[string]*cloudOffline115Bucket
}

func newCloudOffline115ListCache(ttl time.Duration) *cloudOffline115ListCache {
	if ttl <= 0 {
		ttl = cloudOffline115CacheTTL
	}
	return &cloudOffline115ListCache{
		ttl:     ttl,
		nowFn:   time.Now,
		buckets: make(map[string]*cloudOffline115Bucket),
	}
}

func (c *cloudOffline115ListCache) bucket(key string) *cloudOffline115Bucket {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buckets == nil {
		c.buckets = make(map[string]*cloudOffline115Bucket)
	}
	b, ok := c.buckets[key]
	if !ok {
		b = &cloudOffline115Bucket{
			inflight: make(map[int]*cloudOfflinePageCall),
		}
		c.buckets[key] = b
	}
	return b
}

func (c *cloudOffline115ListCache) invalidate(key string) {
	if c == nil || key == "" {
		return
	}
	b := c.bucket(key)
	b.mu.Lock()
	b.generation++
	b.snapshot = nil
	b.mu.Unlock()
}

func (c *cloudOffline115ListCache) getPage(
	ctx context.Context,
	key string,
	page int,
	fetchFn func(ctx context.Context, page int) ([]cloudOffline115Task, error),
) ([]cloudOffline115Task, bool, error) {
	if page < 1 {
		return nil, true, nil
	}
	b := c.bucket(key)

	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		b.mu.Lock()
		now := time.Now()
		if c.nowFn != nil {
			now = c.nowFn()
		}
		if b.snapshot == nil || now.Sub(b.snapshot.fetchedAt) >= c.ttl {
			b.generation++
			b.snapshot = &cloudOffline115Snapshot{fetchedAt: now}
		}
		snap := b.snapshot
		gen := b.generation
		if page <= len(snap.pages) {
			res := snap.pages[page-1]
			exh := snap.exhausted && page == len(snap.pages)
			b.mu.Unlock()
			return res, exh, nil
		}
		if snap.exhausted {
			b.mu.Unlock()
			return nil, true, nil
		}

		nextPage := len(snap.pages) + 1
		if b.inflight == nil {
			b.inflight = make(map[int]*cloudOfflinePageCall)
		}
		if existing, waiting := b.inflight[nextPage]; waiting {
			b.mu.Unlock()
			select {
			case <-existing.done:
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
			if existing.err != nil {
				return nil, false, existing.err
			}
			continue
		}

		call := &cloudOfflinePageCall{done: make(chan struct{})}
		b.inflight[nextPage] = call
		b.mu.Unlock()

		// 网络 RPC 完全在无锁且隔离取消的上下文中执行，避免单个调用方取消连坐其他等待者或阻塞 SubmitCloudOffline 的即时 invalidate。
		fetchCtx, fetchCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		go func(p int, expectedGen uint64, expectedSnap *cloudOffline115Snapshot, cCall *cloudOfflinePageCall) {
			defer fetchCancel()
			var (
				tasks []cloudOffline115Task
				err   error
			)
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("cloud offline list panic: %v", r)
				}
				b.mu.Lock()
				if b.inflight[p] == cCall {
					delete(b.inflight, p)
				}
				cCall.tasks = tasks
				cCall.err = err
				invalidated := b.generation != expectedGen || b.snapshot != expectedSnap
				cCall.invalidated = invalidated
				if err != nil {
					if !invalidated && len(expectedSnap.pages) == 0 {
						b.snapshot = nil
					}
				} else if !invalidated {
					if len(tasks) == 0 {
						expectedSnap.exhausted = true
					} else if len(expectedSnap.pages) == p-1 {
						expectedSnap.pages = append(expectedSnap.pages, tasks)
						if len(tasks) < 20 {
							expectedSnap.exhausted = true
						}
					}
				}
				close(cCall.done)
				b.mu.Unlock()
			}()
			tasks, err = fetchFn(fetchCtx, p)
		}(nextPage, gen, snap, call)

		select {
		case <-call.done:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		if call.err != nil {
			return nil, false, call.err
		}
		if call.invalidated && nextPage == page {
			return call.tasks, len(call.tasks) < 20, nil
		}
	}
}

var cloudOffline115Cache = newCloudOffline115ListCache(cloudOffline115CacheTTL)

func canonicalOfflineListCacheKey(resolvedName, storageID string) string {
	if k := strings.ToLower(strings.TrimSpace(resolvedName)); k != "" {
		return k
	}
	if k := strings.ToLower(strings.TrimSpace(storageID)); k != "" {
		return k
	}
	return "default"
}

func fetch115OfflineListPage(ctx context.Context, drv actionStorageDriver, page int) ([]cloudOffline115Task, error) {
	resp, err := drv.ExecuteAction(vfs.WithBackgroundPriority(ctx), "offline_list", map[string]any{"page": page})
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.Data["tasks"] == nil {
		return nil, nil
	}
	rawTasks, err := json.Marshal(resp.Data["tasks"])
	if err != nil {
		return nil, fmt.Errorf("序列化云端离线任务列表失败: %w", err)
	}
	var tasks []cloudOffline115Task
	if err := json.Unmarshal(rawTasks, &tasks); err != nil {
		return nil, fmt.Errorf("解析云端离线任务列表失败: %w", err)
	}
	return tasks, nil
}

func check115CloudOfflineWithCache(
	ctx context.Context,
	drv actionStorageDriver,
	cacheKey, taskID, rawURL string,
	cache *cloudOffline115ListCache,
) (subscription.CloudOfflineStatus, error) {
	if cache == nil {
		cache = cloudOffline115Cache
	}
	for page := 1; page <= 5; page++ {
		tasks, exhausted, err := cache.getPage(ctx, cacheKey, page, func(fetchCtx context.Context, p int) ([]cloudOffline115Task, error) {
			return fetch115OfflineListPage(fetchCtx, drv, p)
		})
		if err != nil {
			return subscription.CloudOfflineStatus{}, err
		}
		for _, t := range tasks {
			if !offlineTaskMatches(taskID, rawURL, t.InfoHash, t.URL) {
				continue
			}
			switch t.Status {
			case 2:
				return subscription.CloudOfflineStatus{State: "completed", Percent: 100, Message: t.Name}, nil
			case -1:
				return subscription.CloudOfflineStatus{State: "failed", Percent: t.Percent, Message: "云端离线失败"}, nil
			default:
				return subscription.CloudOfflineStatus{State: "running", Percent: t.Percent, Message: t.Name}, nil
			}
		}
		if exhausted || len(tasks) < 20 {
			break
		}
	}
	return subscription.CloudOfflineStatus{State: "pending"}, nil
}

func (b *serverDeliveryBackend) CheckCloudOffline(ctx context.Context, storageID, taskID, rawURL string) (subscription.CloudOfflineStatus, error) {
	drv, resolvedName, err := b.resolveStorageDriver(storageID)
	if err != nil {
		return subscription.CloudOfflineStatus{}, err
	}
	prov := b.StorageProvider(storageID)
	switch prov {
	case "123pan":
		resp, err := drv.ExecuteAction(ctx, "offline_status", map[string]any{"task_id": strings.TrimSpace(taskID)})
		if err != nil {
			return subscription.CloudOfflineStatus{}, err
		}
		var stCode int
		var pct float64
		if resp != nil && resp.Data != nil {
			if v, ok := resp.Data["status"]; ok {
				fmt.Sscan(fmt.Sprint(v), &stCode)
			}
			if v, ok := resp.Data["progress_pct"]; ok {
				fmt.Sscan(fmt.Sprint(v), &pct)
			}
		}
		switch stCode {
		case 2:
			return subscription.CloudOfflineStatus{State: "completed", Percent: 100, Message: strings.TrimSpace(resp.Message)}, nil
		case -1, 1:
			return subscription.CloudOfflineStatus{State: "failed", Percent: pct, Message: firstNonEmpty(strings.TrimSpace(resp.Message), "123网盘离线失败")}, nil
		default:
			return subscription.CloudOfflineStatus{State: "running", Percent: pct, Message: strings.TrimSpace(resp.Message)}, nil
		}

	case "guangyapan":
		params := map[string]any{"limit": "20"}
		if tid := strings.TrimSpace(taskID); tid != "" && !strings.HasPrefix(tid, "offline-") {
			params["task_id"] = tid
		}
		resp, err := drv.ExecuteAction(ctx, "offline_tasks", params)
		if err != nil {
			return subscription.CloudOfflineStatus{}, err
		}
		if resp == nil || resp.Data["tasks"] == nil {
			return subscription.CloudOfflineStatus{State: "pending"}, nil
		}
		rawTasks, err := json.Marshal(resp.Data["tasks"])
		if err != nil {
			return subscription.CloudOfflineStatus{}, err
		}
		var tasks []struct {
			TaskID   string `json:"task_id"`
			FileName string `json:"file_name"`
			Status   int    `json:"status"`
			ErrMsg   string `json:"err_msg"`
		}
		if err := json.Unmarshal(rawTasks, &tasks); err != nil {
			return subscription.CloudOfflineStatus{}, err
		}
		for _, t := range tasks {
			if taskID != "" && !strings.HasPrefix(taskID, "offline-") && !strings.EqualFold(strings.TrimSpace(t.TaskID), strings.TrimSpace(taskID)) {
				continue
			}
			switch t.Status {
			case 2, 3, 100:
				return subscription.CloudOfflineStatus{State: "completed", Percent: 100, Message: strings.TrimSpace(t.FileName)}, nil
			case -1, 4, 5:
				return subscription.CloudOfflineStatus{State: "failed", Percent: 0, Message: firstNonEmpty(strings.TrimSpace(t.ErrMsg), "光鸭离线失败")}, nil
			default:
				return subscription.CloudOfflineStatus{State: "running", Percent: 0, Message: strings.TrimSpace(t.FileName)}, nil
			}
		}
		return subscription.CloudOfflineStatus{State: "pending"}, nil
	}

	// Default 115 offline_list polling across up to 5 pages using a short-TTL per-account shared snapshot
	// so K subscription attempts + M manual tasks in the same poll cycle never cause 5*(K+M) N+1 requests.
	cacheKey := canonicalOfflineListCacheKey(resolvedName, storageID)
	return check115CloudOfflineWithCache(ctx, drv, cacheKey, taskID, rawURL, cloudOffline115Cache)
}

func (b *serverDeliveryBackend) resolveCloudOrganizerTaskForUpload(req subscription.StageUploadRequest) (int, gcfg.OrganizerTask, string) {
	remoteDir := strings.TrimSpace(req.RemoteDir)
	taskIndex := -1
	var task gcfg.OrganizerTask
	if req.DirectUpload && req.DirectTaskIndex >= 0 && req.DirectTaskIndex < len(b.cfg.Organizer.Tasks) {
		taskIndex = req.DirectTaskIndex
		task = b.cfg.Organizer.Tasks[taskIndex]
		if remoteDir == "" {
			remoteDir = strings.TrimSpace(task.SourcePath)
		}
		return taskIndex, task, remoteDir
	}
	if req.PipelineHint.OrganizerTaskIndex != nil && *req.PipelineHint.OrganizerTaskIndex >= 0 && *req.PipelineHint.OrganizerTaskIndex < len(b.cfg.Organizer.Tasks) {
		taskIndex = *req.PipelineHint.OrganizerTaskIndex
		task = b.cfg.Organizer.Tasks[taskIndex]
		if remoteDir == "" {
			remoteDir = strings.TrimSpace(task.SourcePath)
		}
	}
	if remoteDir == "" {
		remoteDir = strings.TrimSpace(b.cfg.Organizer.ShareTransfer.SavePath)
	}
	if taskIndex < 0 && remoteDir != "" {
		_, driverName, _ := b.resolveStorageDriver(req.StorageID)
		if idx, matched, findErr := findOrganizerTaskBySourcePathForDriver(b.cfg, remoteDir, driverName); findErr == nil {
			taskIndex = idx
			task = matched
		}
	}
	return taskIndex, task, remoteDir
}

// PlanStagedRename computes canonical organizer target paths before local PT hardlink staging
// so files can be renamed during hardlinking and uploaded straight to their final cloud folder.
func (b *serverDeliveryBackend) PlanStagedRename(ctx context.Context, req subscription.StageUploadRequest) (*subscription.StageRenamePlan, error) {
	if b.cfg == nil || !b.cfg.Organizer.ShareTransfer.AutoOrganize {
		return &subscription.StageRenamePlan{DirectUpload: false}, nil
	}
	taskIndex, task, _ := b.resolveCloudOrganizerTaskForUpload(req)
	if taskIndex < 0 || !task.Enabled || task.DryRun || strings.EqualFold(strings.TrimSpace(task.TaskType), "local") {
		return &subscription.StageRenamePlan{DirectUpload: false}, nil
	}
	if len(req.Files) == 0 || req.PipelineHint.TMDBID <= 0 || strings.TrimSpace(req.PipelineHint.MediaType) == "" {
		return &subscription.StageRenamePlan{DirectUpload: false}, nil
	}

	plan, err := organizer.PlanDirectTargets(ctx, organizer.DirectTargetInput{
		Task:        task,
		MoviePolicy: b.cfg.Movie,
		TVPolicy:    b.cfg.TV,
		TMDBAPIKey:  b.cfg.Organizer.TMDBAPIKey,
		Language:    b.cfg.Organizer.Language,
		Region:      b.cfg.Organizer.Region,
		MediaType:   req.PipelineHint.MediaType,
		TMDBID:      req.PipelineHint.TMDBID,
		Title:       req.PipelineHint.CanonicalTitle,
		Year:        req.PipelineHint.Year,
		SeasonHint:  req.PipelineHint.SeasonNumber,
		Files:       req.Files,
	})
	if err != nil || plan == nil || len(plan.Files) == 0 {
		if err != nil && store != nil {
			hexlog.New("info", "subscription", "sub.pt_direct_fallback").
				Narrative("PT 硬链直传规划未能命中，已自动回退至云端整理流程（TMDB #%d）", req.PipelineHint.TMDBID).
				Group("媒体", hexlog.Mono("TMDB", fmt.Sprintf("#%d", req.PipelineHint.TMDBID))).
				Error(err).
				Emit(store)
		}
		return &subscription.StageRenamePlan{DirectUpload: false}, err
	}

	out := &subscription.StageRenamePlan{
		DirectUpload: true,
		TaskIndex:    taskIndex,
		RemoteRoot:   plan.RemoteRoot,
		Files:        make([]subscription.StagedFilePlan, 0, len(plan.Files)),
	}
	for _, f := range plan.Files {
		out.Files = append(out.Files, subscription.StagedFilePlan{
			SourcePath:       f.SourcePath,
			StageRelPath:     f.StageRelPath,
			RemoteDir:        f.RemoteDir,
			RemoteFileName:   f.RemoteFileName,
			RemoteTargetPath: f.RemoteTargetPath,
			Skip:             f.Skip,
			SkipReason:       f.SkipReason,
			MediaType:        f.MediaType,
			TMDBID:           f.TMDBID,
			TMDBTitle:        f.TMDBTitle,
			TMDBYear:         f.TMDBYear,
			Season:           f.Season,
			Episode:          f.Episode,
			Quality:          f.Quality,
			Source:           f.Source,
			VideoCodec:       f.VideoCodec,
			Confidence:       f.Confidence,
		})
	}
	return out, nil
}

func uploadLocalFileToCloudDir(ctx context.Context, drv actionStorageDriver, storageID, targetDirRef, localFile, fileName string, fileSize int64) error {
	// Prefer plugin rapid/local upload action when supported (e.g. 115 rapid upload).
	if longExec, ok := drv.(interface {
		ExecuteActionLong(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error)
	}); ok {
		actResp, actErr := longExec.ExecuteActionLong(ctx, "upload_local", map[string]any{
			"dir_id":     targetDirRef,
			"local_path": localFile,
			"file_name":  fileName,
		})
		if actErr == nil {
			if actResp != nil && !actResp.OK {
				return fmt.Errorf("云盘本地上传失败(%s): %s", fileName, firstNonEmpty(strings.TrimSpace(actResp.Message), "云盘返回上传失败"))
			}
			return nil
		}
		var pluginErr *vfsplugin.PluginError
		isUnsupported := errors.As(actErr, &pluginErr) && pluginErr.Code == vfsplugin.ErrCodeUnsupported
		if !isUnsupported {
			errLower := strings.ToLower(actErr.Error())
			isUnsupported = strings.Contains(errLower, "unsupported") ||
				strings.Contains(errLower, "not supported") ||
				strings.Contains(errLower, "unknown action") ||
				strings.Contains(errLower, "not implemented") ||
				strings.Contains(actErr.Error(), "不支持")
		}
		if !isUnsupported {
			return fmt.Errorf("云盘本地上传失败(%s): %w", fileName, actErr)
		}
	}

	// Standard streaming upload via VFS Uploader (OpenList / WebDAV / generic storage plugins).
	uploader, ok := drv.(vfs.Uploader)
	if !ok {
		return fmt.Errorf("目标存储 %s 不支持文件上传", storageID)
	}
	f, openErr := os.Open(localFile)
	if openErr != nil {
		return fmt.Errorf("打开暂存文件失败(%s): %w", localFile, openErr)
	}
	upErr := uploader.UploadReader(ctx, targetDirRef, fileName, fileSize, f)
	_ = f.Close()
	if upErr != nil {
		return fmt.Errorf("上传文件到云盘失败(%s): %w", fileName, upErr)
	}
	return nil
}

// UploadStagedDir uploads hardlinked local PT media files to any configured cloud storage plugin
// (115 rapid/direct upload, OpenList, or WebDAV) and triggers locked-identity Cloud STRM pipeline.
func (b *serverDeliveryBackend) UploadStagedDir(ctx context.Context, req subscription.StageUploadRequest) (*subscription.StageUploadOutcome, error) {
	if b.cfg == nil {
		return nil, fmt.Errorf("配置未加载")
	}
	drv, driverName, err := b.resolveStorageDriver(req.StorageID)
	if err != nil {
		return nil, err
	}

	taskIndex, task, remoteDir := b.resolveCloudOrganizerTaskForUpload(req)

	// Scheme B: files are already hardlink-renamed under their canonical paths — upload
	// directly to each file's final cloud destination folder and skip cloud move/rename.
	if req.DirectUpload && len(req.PlannedFiles) > 0 {
		return b.uploadStagedDirDirectly(ctx, drv, driverName, req, taskIndex, task)
	}

	if remoteDir == "" {
		return nil, fmt.Errorf("未配置暂存上传目标目录（请指定远程目录或配置整理任务/转存默认路径）")
	}

	targetDirRef := remoteDir
	if vfsDrv, ok := drv.(vfs.Driver); ok {
		entry, statErr := ensureRemoteDirPath(ctx, vfsDrv, remoteDir)
		if statErr != nil || entry == nil {
			return nil, fmt.Errorf("创建或定位目标云盘目录 %s 失败: %w", remoteDir, statErr)
		}
		if entry.ID != "" {
			targetDirRef = entry.ID
		} else if entry.Path != "" {
			targetDirRef = entry.Path
		}
	}

	uploaded := 0
	var topLevel []string
	topLevelSeen := make(map[string]bool)
	subDirRefCache := map[string]string{"": targetDirRef}
	stageRoot := filepath.Clean(strings.TrimSpace(req.LocalStageDir))
	vfsDrv, hasVFS := drv.(vfs.Driver)
	for _, localFile := range req.Files {
		info, statErr := os.Stat(localFile)
		if statErr != nil || info.IsDir() {
			continue
		}
		fileName := filepath.Base(localFile)
		destRef := targetDirRef
		topEntry := fileName
		if stageRoot != "" && stageRoot != "." {
			if rel, relErr := filepath.Rel(stageRoot, localFile); relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
				relSlash := filepath.ToSlash(rel)
				if slashIdx := strings.IndexByte(relSlash, '/'); slashIdx > 0 {
					topEntry = relSlash[:slashIdx]
					relDir := filepath.ToSlash(filepath.Dir(rel))
					if cachedRef, ok := subDirRefCache[relDir]; ok {
						destRef = cachedRef
					} else if hasVFS {
						subRemote := strings.TrimRight(remoteDir, "/") + "/" + strings.TrimLeft(relDir, "/")
						if subEntry, mkErr := ensureRemoteDirPath(ctx, vfsDrv, subRemote); mkErr == nil && subEntry != nil {
							if subEntry.ID != "" {
								destRef = subEntry.ID
							} else if subEntry.Path != "" {
								destRef = subEntry.Path
							}
							subDirRefCache[relDir] = destRef
						}
					}
				}
			}
		}
		if upErr := uploadLocalFileToCloudDir(ctx, drv, req.StorageID, destRef, localFile, fileName, info.Size()); upErr != nil {
			return nil, upErr
		}
		uploaded++
		if topEntry != "" && !topLevelSeen[topEntry] {
			topLevelSeen[topEntry] = true
			topLevel = append(topLevel, topEntry)
		}
	}
	if uploaded == 0 {
		return nil, fmt.Errorf("未上传任何暂存媒体文件")
	}

	outcome := &subscription.StageUploadOutcome{
		UploadedFiles: uploaded,
		RemotePath:    remoteDir,
	}

	// Chain locked-identity MediaPipelineJob -> Organizer -> Cloud STRM.
	if store != nil && taskIndex >= 0 && task.Enabled {
		strmTasks := req.PipelineHint.StrmTaskIndexes
		if len(strmTasks) == 0 {
			strmTasks = b.resolvePlaybackStrmTasks(task, req.PipelineHint.PlaybackStorageID, driverName)
		}
		autoOrganize := b.cfg.Organizer.ShareTransfer.AutoOrganize
		autoSTRM := (b.cfg.Organizer.ShareTransfer.AutoGenerateStrm || len(strmTasks) > 0) && autoOrganize
		origin := firstNonEmpty(strings.TrimSpace(req.PipelineHint.Origin), "subscription_pt")
		seasonNum := req.PipelineHint.SeasonNumber
		if strings.EqualFold(strings.TrimSpace(req.PipelineHint.MediaType), "movie") {
			seasonNum = nil
		}
		pipeReq := shareTransferRequest{
			SavePath:          remoteDir,
			SubscriptionID:    req.PipelineHint.SubscriptionID,
			TMDBID:            req.PipelineHint.TMDBID,
			MediaType:         req.PipelineHint.MediaType,
			CanonicalTitle:    req.PipelineHint.CanonicalTitle,
			OriginalTitle:     req.PipelineHint.OriginalTitle,
			Year:              req.PipelineHint.Year,
			SeasonNumber:      seasonNum,
			Origin:            origin,
			OverwriteExisting: req.PipelineHint.OverwriteExisting,
		}
		pipeJob, pErr := buildMediaPipelineJob(pipeReq, taskIndex, strmTasks, autoOrganize, autoSTRM)
		if pErr != nil {
			hexlog.New("error", "subscription", "sub.pt_pipeline_build_failed").
				Narrative("PT 暂存上传完成后未能构建整理流水线").
				Group("路径", hexlog.Mono("远程目录", remoteDir)).
				Error(pErr).
				Emit(store)
		} else if cErr := store.CreateMediaPipelineJob(pipeJob); cErr != nil {
			hexlog.New("error", "subscription", "sub.pt_pipeline_save_failed").
				Narrative("PT 暂存上传完成后未能保存整理流水线").
				Group("路径", hexlog.Mono("远程目录", remoteDir)).
				Error(cErr).
				Emit(store)
		} else {
			outcome.PipelineJobID = pipeJob.ID
			var snapID uint
			if autoOrganize {
				snapID = recordPendingShareTransferTopLevel(taskIndex, remoteDir, "pt-upload", "", pipeJob.ID, topLevel)
			}
			if mErr := markMediaPipelineTransferred(pipeJob.ID, snapID, autoOrganize, autoSTRM); mErr != nil {
				hexlog.New("error", "subscription", "sub.pt_pipeline_ready_failed").
					Narrative("PT 暂存上传后更新流水线 #%d 状态失败", pipeJob.ID).
					Group("流水线", hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipeJob.ID))).
					Error(mErr).
					Emit(store)
			} else if (autoOrganize && snapID > 0) || autoSTRM {
				enqueuePostShareTransferFlow(postShareTransferJob{
					PipelineJobID:    pipeJob.ID,
					TaskIndex:        taskIndex,
					Task:             task,
					StrmTasks:        strmTasks,
					AutoOrganize:     autoOrganize && snapID > 0,
					AutoGenerateStrm: autoSTRM,
					TMDBID:           req.PipelineHint.TMDBID,
					MediaType:        req.PipelineHint.MediaType,
					SeasonNumber:     seasonNum,
					SnapshotID:       snapID,
				})
			}
		}
	}

	return outcome, nil
}

func (b *serverDeliveryBackend) uploadStagedDirDirectly(
	ctx context.Context,
	drv actionStorageDriver,
	driverName string,
	req subscription.StageUploadRequest,
	taskIndex int,
	task gcfg.OrganizerTask,
) (*subscription.StageUploadOutcome, error) {
	vfsDrv, hasVFS := drv.(vfs.Driver)
	dirRefCache := make(map[string]string)

	type uploadedDirectEntry struct {
		plan     subscription.StagedFilePlan
		fileSize int64
	}
	uploadedEntries := make([]uploadedDirectEntry, 0, len(req.PlannedFiles))
	firstRemoteDir := ""

	for _, pf := range req.PlannedFiles {
		if pf.Skip {
			continue
		}
		localFile := strings.TrimSpace(pf.StagedLocalPath)
		if localFile == "" {
			continue
		}
		info, statErr := os.Stat(localFile)
		if statErr != nil || info.IsDir() {
			continue
		}
		remoteDir := strings.Trim(strings.TrimSpace(pf.RemoteDir), "/")
		if remoteDir == "" {
			return nil, fmt.Errorf("直传目标目录为空(%s)", pf.RemoteFileName)
		}
		targetDirRef, cached := dirRefCache[remoteDir]
		if !cached {
			targetDirRef = remoteDir
			if hasVFS {
				entry, ensureErr := ensureRemoteDirPath(ctx, vfsDrv, remoteDir)
				if ensureErr != nil || entry == nil {
					return nil, fmt.Errorf("创建或定位最终云盘目录 %s 失败: %w", remoteDir, ensureErr)
				}
				if entry.ID != "" {
					targetDirRef = entry.ID
				} else if entry.Path != "" {
					targetDirRef = entry.Path
				}
			}
			dirRefCache[remoteDir] = targetDirRef
		}
		fileName := strings.TrimSpace(pf.RemoteFileName)
		if fileName == "" {
			fileName = filepath.Base(localFile)
		}
		if upErr := uploadLocalFileToCloudDir(ctx, drv, req.StorageID, targetDirRef, localFile, fileName, info.Size()); upErr != nil {
			return nil, upErr
		}
		if firstRemoteDir == "" {
			firstRemoteDir = remoteDir
		}
		uploadedEntries = append(uploadedEntries, uploadedDirectEntry{plan: pf, fileSize: info.Size()})
	}
	if len(uploadedEntries) == 0 {
		return nil, fmt.Errorf("未上传任何暂存媒体文件")
	}

	outcome := &subscription.StageUploadOutcome{
		UploadedFiles: len(uploadedEntries),
		RemotePath:    firstRemoteDir,
	}

	if store != nil && taskIndex >= 0 && task.Enabled {
		strmTasks := req.PipelineHint.StrmTaskIndexes
		if len(strmTasks) == 0 {
			strmTasks = b.resolvePlaybackStrmTasks(task, req.PipelineHint.PlaybackStorageID, driverName)
		}
		autoSTRM := b.cfg.Organizer.ShareTransfer.AutoGenerateStrm || len(strmTasks) > 0
		origin := firstNonEmpty(strings.TrimSpace(req.PipelineHint.Origin), "subscription_pt")
		seasonNum := req.PipelineHint.SeasonNumber
		if strings.EqualFold(strings.TrimSpace(req.PipelineHint.MediaType), "movie") {
			seasonNum = nil
		}
		pipeReq := shareTransferRequest{
			SavePath:          firstRemoteDir,
			SubscriptionID:    req.PipelineHint.SubscriptionID,
			TMDBID:            req.PipelineHint.TMDBID,
			MediaType:         req.PipelineHint.MediaType,
			CanonicalTitle:    req.PipelineHint.CanonicalTitle,
			OriginalTitle:     req.PipelineHint.OriginalTitle,
			Year:              req.PipelineHint.Year,
			SeasonNumber:      seasonNum,
			Origin:            origin,
			OverwriteExisting: req.PipelineHint.OverwriteExisting,
		}
		// Keep AutoOrganize=true on the job metadata so runPostShareTransferFlow loads our
		// pre-recorded OrganizerRecords for incremental STRM generation, while advancing the
		// stage straight to STRM (or completed) so cloud organizer is skipped completely.
		pipeJob, pErr := buildMediaPipelineJob(pipeReq, taskIndex, strmTasks, true, autoSTRM)
		if pErr != nil {
			hexlog.New("warn", "subscription", "sub.pt_direct_pipeline_failed").
				Narrative("PT 硬链直传完成后构建后续流水线失败").
				Group("路径", hexlog.Mono("远程目录", firstRemoteDir)).
				Error(pErr).
				Emit(store)
		} else if cErr := store.CreateMediaPipelineJob(pipeJob); cErr != nil {
			hexlog.New("warn", "subscription", "sub.pt_direct_pipeline_failed").
				Narrative("PT 硬链直传完成后保存后续流水线失败").
				Group("路径", hexlog.Mono("远程目录", firstRemoteDir)).
				Error(cErr).
				Emit(store)
		} else {
			outcome.PipelineJobID = pipeJob.ID
			recs := make([]database.OrganizerRecord, 0, len(uploadedEntries))
			for _, item := range uploadedEntries {
				pf := item.plan
				targetPath := strings.Trim(strings.TrimSpace(pf.RemoteTargetPath), "/")
				recs = append(recs, database.OrganizerRecord{
					TaskIndex:          taskIndex,
					TaskName:           task.Name,
					PipelineJobID:      pipeJob.ID,
					MediaType:          pf.MediaType,
					Status:             "success",
					OriginalName:       filepath.Base(pf.SourcePath),
					OriginalPath:       pf.SourcePath,
					CurrentPath:        targetPath,
					TargetName:         pf.RemoteFileName,
					TargetPath:         targetPath,
					TMDBID:             pf.TMDBID,
					TMDBTitle:          pf.TMDBTitle,
					TMDBYear:           pf.TMDBYear,
					Season:             pf.Season,
					Episode:            pf.Episode,
					Quality:            pf.Quality,
					Source:             pf.Source,
					VideoCodec:         pf.VideoCodec,
					IdentityConfidence: pf.Confidence,
					FileSize:           item.fileSize,
					Message:            "PT 硬链直传已规范命名",
				})
			}
			if len(recs) > 0 {
				if store.DB != nil {
					if rErr := store.DB.CreateInBatches(&recs, 100).Error; rErr != nil {
						hexlog.New("warn", "subscription", "sub.pt_direct_record_failed").
							Narrative("批量写入 PT 硬链直传整理记录失败（共 %d 条）", len(recs)).
							Error(rErr).
							Emit(store)
					}
				} else {
					for i := range recs {
						if rErr := store.CreateOrganizerRecord(&recs[i]); rErr != nil {
							hexlog.New("warn", "subscription", "sub.pt_direct_record_failed").
								Narrative("写入 PT 硬链直传整理记录失败：「%s」", recs[i].TargetName).
								Group("文件", hexlog.Mono("文件名", recs[i].TargetName)).
								Error(rErr).
								Emit(store)
						}
					}
				}
			}
			if mErr := markMediaPipelineTransferred(pipeJob.ID, 0, false, autoSTRM); mErr != nil {
				hexlog.New("warn", "subscription", "sub.pt_direct_pipeline_failed").
					Narrative("PT 硬链直传后推进流水线 #%d 状态失败", pipeJob.ID).
					Group("流水线", hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipeJob.ID))).
					Error(mErr).
					Emit(store)
			} else if autoSTRM {
				enqueuePostShareTransferFlow(postShareTransferJob{
					PipelineJobID:    pipeJob.ID,
					TaskIndex:        taskIndex,
					Task:             task,
					StrmTasks:        strmTasks,
					AutoOrganize:     false,
					AutoGenerateStrm: true,
					TMDBID:           req.PipelineHint.TMDBID,
					MediaType:        req.PipelineHint.MediaType,
					SeasonNumber:     req.PipelineHint.SeasonNumber,
				})
			}
			hexlog.New("info", "subscription", "sub.pt_direct_uploaded").
				Narrative("PT 硬链直传已按规范命名将 %d 个文件直接落库至 %s（免去云端二次整理）", len(uploadedEntries), hexlog.PathLeaf(firstRemoteDir)).
				FlowLabeled("直传目标", "", firstRemoteDir).
				Metric("入库文件", fmt.Sprintf("%d 个", len(uploadedEntries)), "good").
				Group("流水线", hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipeJob.ID)), hexlog.Mono("目标目录", firstRemoteDir)).
				Emit(store)
		}
	}

	return outcome, nil
}

// CheckMediaPipelineJob verifies the durable MediaPipelineJob state and collects organized cloud paths.
func (b *serverDeliveryBackend) CheckMediaPipelineJob(_ context.Context, jobID uint) (subscription.PipelineJobState, error) {
	if store == nil {
		return subscription.PipelineJobState{}, fmt.Errorf("数据库未初始化")
	}
	job, err := store.GetMediaPipelineJob(jobID)
	if err != nil {
		return subscription.PipelineJobState{}, err
	}
	st := subscription.PipelineJobState{
		Status:        job.Status,
		Stage:         job.Stage,
		ErrorMessage:  job.ErrorMessage,
		UsedOrganizer: job.AutoOrganize,
	}
	if records, rErr := store.ListSuccessfulOrganizerRecordsByPipeline(jobID); rErr == nil {
		for _, rec := range records {
			p := strings.TrimSpace(rec.CurrentPath)
			if p == "" {
				p = strings.TrimSpace(rec.TargetPath)
			}
			if p != "" {
				st.OrganizedPaths = append(st.OrganizedPaths, p)
				st.OrganizedFiles = append(st.OrganizedFiles, subscription.OrganizedFileRecord{
					Path:      p,
					Season:    rec.Season,
					Episode:   rec.Episode,
					MediaType: strings.TrimSpace(rec.MediaType),
				})
			}
		}
	}
	return st, nil
}

// EnqueueUpgradeDeletion safely places a superseded cloud file into Hexgate's PendingDeletion
// delayed recycle bin instead of immediately deleting it from cloud storage.
func (b *serverDeliveryBackend) EnqueueUpgradeDeletion(ctx context.Context, req subscription.UpgradeDeletionRequest) (uint, error) {
	if store == nil {
		return 0, fmt.Errorf("数据库未初始化")
	}
	remotePath := strings.TrimSpace(req.RemotePath)
	if remotePath == "" {
		return 0, fmt.Errorf("旧云端文件路径为空")
	}
	driverName := strings.TrimSpace(req.StorageID)
	var fileID string
	var sizeBytes int64

	drv, resolvedName, err := b.resolveStorageDriver(req.StorageID)
	if err != nil {
		return 0, fmt.Errorf("解析洗版回收存储驱动失败: %w", err)
	}
	if resolvedName != "" {
		driverName = resolvedName
	}
	statter, ok := drv.(interface {
		StatByPath(ctx context.Context, cleanPath string) (*vfs.Entry, error)
	})
	if !ok {
		return 0, fmt.Errorf("存储驱动不支持查询待回收文件信息: %s", remotePath)
	}
	entry, sErr := statter.StatByPath(vfs.WithBackgroundPriority(ctx), remotePath)
	if sErr != nil || entry == nil || strings.TrimSpace(entry.ID) == "" {
		return 0, fmt.Errorf("定位待回收旧云端文件 %s 失败: %w", remotePath, sErr)
	}
	fileID = strings.TrimSpace(entry.ID)
	sizeBytes = entry.Size
	// Guard against recycling the exact same physical file (same FileID) when paths only differ by formatting/alias.
	if newPath := strings.TrimSpace(req.NewRemotePath); newPath != "" {
		if newEntry, nErr := statter.StatByPath(vfs.WithBackgroundPriority(ctx), newPath); nErr == nil && newEntry != nil {
			if strings.TrimSpace(newEntry.ID) != "" && strings.TrimSpace(newEntry.ID) == fileID {
				return 0, fmt.Errorf("新旧文件为同一物理对象(id=%s)，跳过回收以保护唯一正本", fileID)
			}
		}
	}

	localStrmPaths := strings.Join(resolveLocalStrmPathsForRemotePath(b.cfg, driverName, remotePath), "|")
	item, err := enqueuePendingRemoteDeletion(
		ctx,
		b.cfg,
		"subscription_upgrade",
		driverName,
		fileID,
		remotePath,
		localStrmPaths,
		sizeBytes,
		strings.TrimSpace(req.Reason),
	)
	if err != nil {
		return 0, err
	}
	reason := firstNonEmpty(strings.TrimSpace(req.Reason), "画质洗版")
	hexlog.New("info", "subscription", "sub.upgrade_recycled").
		Narrative("已将旧版本文件「%s」移入延迟回收站（原因：%s）", hexlog.PathLeaf(remotePath), reason).
		Group("回收", hexlog.Mono("记录 ID", fmt.Sprintf("#%d", item.ID)), hexlog.Mono("路径", remotePath), hexlog.F("原因", reason)).
		Emit(store)
	return item.ID, nil
}

// CancelSubscriptionInflight cancels active MediaPipelineJobs, releases their snapshots,
// and removes Hexgate-owned in-flight PT downloader tasks when a subscription is deleted.
func (b *serverDeliveryBackend) CancelSubscriptionInflight(ctx context.Context, subscriptionID uint) {
	if store == nil || subscriptionID == 0 {
		return
	}
	jobIDSet := make(map[uint]struct{})
	if jobs, err := store.ListActiveMediaPipelineJobsBySubscription(subscriptionID); err == nil {
		for _, job := range jobs {
			if job.ID > 0 {
				jobIDSet[job.ID] = struct{}{}
			}
		}
	}
	// Also release any active snapshots bound via wanted items whose pipeline job had SubscriptionID=0 (legacy).
	if store.DB != nil {
		var wantedJobIDs []uint
		if err := store.DB.Model(&database.SubscriptionWantedItem{}).
			Where("subscription_id = ? AND pipeline_job_id IS NOT NULL AND pipeline_job_id > 0", subscriptionID).
			Pluck("pipeline_job_id", &wantedJobIDs).Error; err == nil {
			for _, id := range wantedJobIDs {
				if id > 0 {
					jobIDSet[id] = struct{}{}
				}
			}
		}
	}

	if len(jobIDSet) > 0 {
		jobIDs := make([]uint, 0, len(jobIDSet))
		for id := range jobIDSet {
			jobIDs = append(jobIDs, id)
		}
		if store.DB != nil {
			_ = store.DB.Model(&database.MediaPipelineJob{}).
				Where("id IN ?", jobIDs).
				Updates(map[string]any{
					"status":        database.MediaPipelineStatusCancelled,
					"error_code":    "SUBSCRIPTION_DELETED",
					"error_message": "所属订阅已被删除，已取消在途媒体流水线",
				}).Error
			_ = store.DB.Model(&database.ShareTransferSnapshot{}).
				Where("pipeline_job_id IN ? AND status IN ?", jobIDs, []string{"pending", "processing"}).
				Update("status", "failed").Error
		} else {
			for _, id := range jobIDs {
				_ = store.UpdateMediaPipelineJob(id, map[string]any{
					"status":        database.MediaPipelineStatusCancelled,
					"error_code":    "SUBSCRIPTION_DELETED",
					"error_message": "所属订阅已被删除，已取消在途媒体流水线",
				})
				_ = store.FailShareTransferSnapshotsByPipelineJob(id)
			}
		}
	}

	if store.DB != nil {
		var attempts []database.SubscriptionAttempt
		if err := store.DB.Select("downloader_id", "info_hash").
			Where("subscription_id = ? AND method = ? AND owned_by_hexgate = ? AND info_hash != '' AND status IN ?",
				subscriptionID, "pt_upload", true,
				[]string{database.AttemptStatusSubmitting, database.AttemptStatusActive, database.AttemptStatusTrial, database.AttemptStatusReplacementPending}).
			Find(&attempts).Error; err == nil && len(attempts) > 0 {
			hashesByDL := make(map[string][]string)
			seenHashByDL := make(map[string]map[string]struct{})
			for _, att := range attempts {
				dlID := strings.TrimSpace(att.DownloaderID)
				hash := strings.TrimSpace(att.InfoHash)
				if dlID == "" || hash == "" {
					continue
				}
				seen := seenHashByDL[dlID]
				if seen == nil {
					seen = make(map[string]struct{})
					seenHashByDL[dlID] = seen
				}
				if _, dup := seen[hash]; dup {
					continue
				}
				seen[hash] = struct{}{}
				hashesByDL[dlID] = append(hashesByDL[dlID], hash)
			}
			dlBackend := &serverDownloaderCatalog{cfg: b.cfg}
			for dlID, hashes := range hashesByDL {
				_, _ = dlBackend.DeleteTasks(ctx, dlID, vfsplugin.DownloaderDeleteRequest{
					Hashes:      hashes,
					DeleteFiles: true,
				})
			}
		}
	}
}

func (b *serverDeliveryBackend) MovieInEmbyLibrary(ctx context.Context, tmdbID int) (bool, error) {
	return movieInEmbyLibrary(ctx, tmdbID)
}

func ensureRemoteDirPath(ctx context.Context, drv vfs.Driver, cleanPath string) (*vfs.Entry, error) {
	cleanPath = "/" + strings.Trim(strings.TrimSpace(cleanPath), "/")
	if entry, err := drv.StatByPath(ctx, cleanPath); err == nil && entry != nil {
		return entry, nil
	}
	parts := strings.Split(strings.Trim(cleanPath, "/"), "/")
	curRef := "/"
	if root, err := drv.StatByPath(ctx, "/"); err == nil && root != nil && root.ID != "" {
		curRef = root.ID
	}
	var last *vfs.Entry
	curPath := ""
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		curPath += "/" + seg
		if existing, err := drv.StatByPath(ctx, curPath); err == nil && existing != nil {
			last = existing
			if existing.ID != "" {
				curRef = existing.ID
			} else {
				curRef = curPath
			}
			continue
		}
		created, err := drv.MakeDir(ctx, curRef, seg)
		if err != nil {
			return nil, err
		}
		last = created
		if created != nil && created.ID != "" {
			curRef = created.ID
		} else {
			curRef = curPath
		}
	}
	return last, nil
}

// ---- Background Subscription Scheduler ----

type subscriptionWorker struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	stopped chan struct{}
}

var (
	subWorkerMu                sync.Mutex
	subWorker                  *subscriptionWorker
	subscriptionTickMu         sync.Mutex
	subscriptionPTPollMu       sync.Mutex
	subscriptionMetaRefreshMu  sync.Mutex
	subscriptionDiscoveryMu    sync.Mutex
	subscriptionFeedPollMu     sync.Mutex
	subscriptionShareWatchMu   sync.Mutex
	subscriptionActiveSearchMu sync.Mutex
	subscriptionSearchingMu    sync.Mutex
	subscriptionSearching      = map[uint]bool{}
)

func startSubscriptionWorker() {
	subWorkerMu.Lock()
	if subWorker != nil {
		subWorkerMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &subscriptionWorker{
		ctx:     ctx,
		cancel:  cancel,
		stopped: make(chan struct{}),
	}
	subWorker = w
	subWorkerMu.Unlock()
	go w.loop(ctx)
}

func stopSubscriptionWorker() {
	subWorkerMu.Lock()
	w := subWorker
	subWorker = nil
	subWorkerMu.Unlock()
	if w == nil {
		return
	}
	w.mu.Lock()
	cancel := w.cancel
	stopped := w.stopped
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stopped != nil {
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
		}
	}
}

// subscriptionDetachedContext returns a context decoupled from HTTP request cancellation
// (so browser disconnects or proxy timeouts do not abort in-flight cloud uploads) while
// still honoring graceful server shutdown when the subscription worker is active.
func subscriptionDetachedContext(reqCtx context.Context) context.Context {
	subWorkerMu.Lock()
	w := subWorker
	subWorkerMu.Unlock()
	if w != nil && w.ctx != nil {
		return w.ctx
	}
	if reqCtx != nil {
		return context.WithoutCancel(reqCtx)
	}
	return context.Background()
}

func runManualPTPoll(reqCtx context.Context, pollFn func(context.Context) (*subscription.PTPollReport, error)) (*subscription.PTPollReport, bool, error) {
	if !subscriptionPTPollMu.TryLock() {
		return nil, true, nil
	}
	defer subscriptionPTPollMu.Unlock()
	rep, err := pollFn(subscriptionDetachedContext(reqCtx))
	return rep, false, err
}

func tryMarkSubscriptionSearching(id uint) bool {
	if id == 0 {
		return false
	}
	subscriptionSearchingMu.Lock()
	defer subscriptionSearchingMu.Unlock()
	if subscriptionSearching[id] {
		return false
	}
	subscriptionSearching[id] = true
	return true
}

func unmarkSubscriptionSearching(id uint) {
	if id == 0 {
		return
	}
	subscriptionSearchingMu.Lock()
	delete(subscriptionSearching, id)
	subscriptionSearchingMu.Unlock()
}

func isSubscriptionSearching(id uint) bool {
	if id == 0 {
		return false
	}
	subscriptionSearchingMu.Lock()
	defer subscriptionSearchingMu.Unlock()
	return subscriptionSearching[id]
}

func listSearchingSubscriptionIDs() []uint {
	subscriptionSearchingMu.Lock()
	defer subscriptionSearchingMu.Unlock()
	if len(subscriptionSearching) == 0 {
		return []uint{}
	}
	ids := make([]uint, 0, len(subscriptionSearching))
	for id := range subscriptionSearching {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// triggerSubscriptionSearchAsync launches a detached background search for subscriptionID.
// Returns (queued=true, alreadyRunning=false) when a new background run is started,
// or (queued=false, alreadyRunning=true) when a search for the same subscription is already in flight.
func triggerSubscriptionSearchAsync(
	reqCtx context.Context,
	subscriptionID uint,
	title string,
	searchFn func(context.Context, uint) (*subscription.SearchDispatchReport, error),
) (queued bool, alreadyRunning bool) {
	if subscriptionID == 0 || searchFn == nil {
		return false, false
	}
	if !tryMarkSubscriptionSearching(subscriptionID) {
		return false, true
	}
	bgCtx := subscriptionDetachedContext(reqCtx)
	PublishServerEvent("subscriptions", map[string]any{
		"action":          "search_started",
		"subscription_id": subscriptionID,
	})
	go func() {
		var (
			rep *subscription.SearchDispatchReport
			err error
		)
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("后台搜源异常中止: %v", r)
			}
			unmarkSubscriptionSearching(subscriptionID)
			resolvedTitle := strings.TrimSpace(title)
			if rep != nil && strings.TrimSpace(rep.Title) != "" {
				resolvedTitle = strings.TrimSpace(rep.Title)
			}
			evDetail := map[string]any{
				"action":          "search_finished",
				"subscription_id": subscriptionID,
				"title":           resolvedTitle,
			}
			if err != nil {
				evDetail["error"] = err.Error()
				if store != nil && !errors.Is(err, context.Canceled) {
					hexlog.New("warn", "subscription", "sub.search_failed").
						Narrative("订阅《%s》后台搜源失败：%v", resolvedTitle, err).
						Emit(store)
				}
			} else if rep != nil {
				evDetail["queried_sources"] = rep.QueriedSources
				evDetail["fetched_items"] = rep.FetchedItems
				evDetail["matched_items"] = rep.MatchedItems
				evDetail["dispatched_units"] = rep.DispatchedUnits
				if store != nil {
					hexlog.New("info", "subscription", "sub.search_done").
						Narrative("订阅《%s》后台搜源完成：检索 %d 个源（%d 条结果，命中 %d 条），投递 %d 单元",
							resolvedTitle, rep.QueriedSources, rep.FetchedItems, rep.MatchedItems, rep.DispatchedUnits).
						Metric("命中候选", fmt.Sprintf("%d 条", rep.MatchedItems)).
						Metric("已投递", fmt.Sprintf("%d 单元", rep.DispatchedUnits), "good").
						Emit(store)
				}
			}
			PublishServerEvent("subscriptions", evDetail)
		}()
		rep, err = searchFn(bgCtx, subscriptionID)
	}()
	return true, false
}

func (w *subscriptionWorker) loop(ctx context.Context) {
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		close(w.stopped)
	}()
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	var (
		lastFeedPoll    time.Time
		lastShareWatch  time.Time
		lastActiveTick  time.Time
		lastOfflineChk  time.Time
		lastMetaRefresh time.Time
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cfg, err := gcfg.Load(configPath)
			if err != nil || store == nil {
				continue
			}
			svc, err := newSubscriptionServiceWithConfig(cfg)
			if err != nil {
				continue
			}
			// Even when the background subscription scheduler is disabled, still finalize
			// already in-flight organizing pipeline units so they never stay stuck forever.
			if !cfg.Subscription.EffectiveSchedulerEnabled() {
				if subscriptionTickMu.TryLock() {
					func() {
						defer subscriptionTickMu.Unlock()
						_, _ = svc.PollOrganizingWanted(ctx)
					}()
				}
				continue
			}
			now := time.Now()
			feedEvery := time.Duration(cfg.Subscription.EffectiveFeedPollIntervalMinutes()) * time.Minute
			shareEvery := time.Duration(maxInt(cfg.Subscription.ShareWatchIntervalMinutes, 10)) * time.Minute
			searchEvery := time.Duration(maxInt(cfg.Subscription.ActiveSearchIntervalMin, 5)) * time.Minute

			// 轻量状态收敛车道（同步快速完成，永不被 PT 上传/主动搜索阻塞）
			if subscriptionTickMu.TryLock() {
				func() {
					defer subscriptionTickMu.Unlock()
					_ = svc.RecoverStuckDeliveries(ctx)
					if now.Sub(lastOfflineChk) >= 2*time.Minute {
						lastOfflineChk = now
						if _, timedOut, _ := svc.PollCloudOfflineAttempts(ctx); timedOut > 0 {
							hexlog.New("error", "subscription", "sub.cloud_offline_failed").
								Narrative("%d 个云端离线下载失败或超时，已跳过该链接并自动换源重试", timedOut).
								Metric("失败/超时", fmt.Sprintf("%d 项", timedOut), "bad").
								Emit(store)
						}
					}
					if orgRep, oErr := svc.PollOrganizingWanted(ctx); oErr == nil && orgRep != nil {
						emitSubscriptionVerifyLogs(orgRep)
					}
				}()
			}

			// 重负载网络/上传车道：PT 轮询与元数据刷新独立异步执行；资源发现（被动→置顶→主动）在同一发现车道内严格串行，防止抢跑与重复搜索/解锁。
			if subscriptionPTPollMu.TryLock() {
				wg.Add(1)
				go func(s *subscription.Service) {
					defer wg.Done()
					defer subscriptionPTPollMu.Unlock()
					if ptRep, ptErr := s.PollPTAttempts(ctx); ptErr == nil && ptRep != nil && (ptRep.StagedUploaded > 0 || ptRep.TrialPromoted > 0 || ptRep.LandingBraked > 0) {
						if ptRep.LandingBraked > 0 {
							hexlog.New("error", "subscription", "sub.pt_landing_brake").
								Narrative("PT 下载落点安全刹车已触发（发现 %d 处异常挂载），已暂停自动换源以保护流量", ptRep.LandingBraked).
								Metric("异常挂载", fmt.Sprintf("%d 处", ptRep.LandingBraked), "bad").
								Emit(store)
						} else {
							hexlog.New("info", "subscription", "sub.pt_poll").
								Narrative("PT 下载队列巡检完成：入云 %d 项、试用晋升 %d 项、保种清理 %d 项", ptRep.StagedUploaded, ptRep.TrialPromoted, ptRep.SeedCleaned).
								Metric("入云", fmt.Sprintf("%d", ptRep.StagedUploaded), "good").
								Metric("晋升", fmt.Sprintf("%d", ptRep.TrialPromoted)).
								Metric("清理", fmt.Sprintf("%d", ptRep.SeedCleaned)).
								Emit(store)
						}
					}
				}(svc)
			}

			if subscriptionDue(now, lastMetaRefresh, 1*time.Hour) && subscriptionMetaRefreshMu.TryLock() {
				lastMetaRefresh = now
				wg.Add(1)
				go func(s *subscription.Service) {
					defer wg.Done()
					defer subscriptionMetaRefreshMu.Unlock()
					_, _ = s.RefreshDueMetadata(ctx, false)
				}(svc)
			}

			feedDue := subscriptionDue(now, lastFeedPoll, feedEvery)
			shareDue := subscriptionDue(now, lastShareWatch, shareEvery)
			activeDue := subscriptionDue(now, lastActiveTick, searchEvery)
			if (feedDue || shareDue || activeDue) && subscriptionDiscoveryMu.TryLock() {
				if feedDue {
					lastFeedPoll = now
				}
				if shareDue {
					lastShareWatch = now
				}
				if activeDue {
					lastActiveTick = now
				}
				wg.Add(1)
				go func(s *subscription.Service, runFeed, runShare, runActive bool) {
					defer wg.Done()
					defer subscriptionDiscoveryMu.Unlock()
					if runFeed && ctx.Err() == nil && subscriptionFeedPollMu.TryLock() {
						func() {
							defer subscriptionFeedPollMu.Unlock()
							if sum, fErr := s.PollAllSourceFeeds(ctx); fErr == nil && sum != nil && sum.Dispatched > 0 {
								hexlog.New("info", "subscription", "sub.feed_hit").
									Narrative("被动订阅源巡检命中：本次拉取 %d 条资源并自动投递 %d 个订阅单元", sum.Upserted, sum.Dispatched).
									Metric("自动投递", fmt.Sprintf("%d 单元", sum.Dispatched), "good").
									Metric("拉取入池", fmt.Sprintf("%d 条", sum.Upserted)).
									Emit(store)
							}
						}()
					}
					if runShare && ctx.Err() == nil && subscriptionShareWatchMu.TryLock() {
						func() {
							defer subscriptionShareWatchMu.Unlock()
							if rep, sErr := s.RunPinnedShareWatch(ctx, 0); sErr == nil && rep != nil && rep.TransferredUnits > 0 {
								hexlog.New("info", "subscription", "sub.share_watch").
									Narrative("固定分享增量追更命中：自动转存 %d 个新单元，更换失效链接 %d 条", rep.TransferredUnits, rep.RelinkedShares).
									Metric("自动转存", fmt.Sprintf("%d 单元", rep.TransferredUnits), "good").
									Metric("自动换链", fmt.Sprintf("%d 条", rep.RelinkedShares)).
									Emit(store)
							}
						}()
					}
					if runActive && ctx.Err() == nil && subscriptionActiveSearchMu.TryLock() {
						func() {
							defer subscriptionActiveSearchMu.Unlock()
							if reps, aErr := s.RunActiveSearchTick(ctx); aErr == nil && len(reps) > 0 {
								total := 0
								for _, r := range reps {
									total += r.DispatchedUnits
								}
								if total > 0 {
									hexlog.New("info", "subscription", "sub.backfill_hit").
										Narrative("订阅主动补漏搜索命中：共检索 %d 部作品，成功投递 %d 个缺失单元", len(reps), total).
										Metric("成功投递", fmt.Sprintf("%d 单元", total), "good").
										Metric("检索作品", fmt.Sprintf("%d 部", len(reps))).
										Emit(store)
								}
							}
						}()
					}
				}(svc, feedDue, shareDue, activeDue)
			}
		}
	}
}

const subscriptionTickJitter = 2 * time.Second

func subscriptionDue(now, last time.Time, every time.Duration) bool {
	if last.IsZero() {
		return true
	}
	return now.Sub(last)+subscriptionTickJitter >= every
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// SearchHexPool implements subscription.HexPoolDeliveryBackend (private collaborative rapid-transfer index).
func (b *serverDeliveryBackend) SearchHexPool(ctx context.Context, tmdbID int, mediaType, title string) ([]vfsplugin.SourceItem, error) {
	if b.cfg == nil || !b.cfg.HexPool.Enabled || strings.TrimSpace(b.cfg.HexPool.PoolURL) == "" || strings.TrimSpace(b.cfg.HexPool.NodeToken) == "" {
		return nil, nil
	}
	gw := hexpool.NewGatewayClient(b.cfg.HexPool.PoolURL, b.cfg.HexPool.NodeToken, nil)
	return searchHexPoolWithClient(ctx, gw, tmdbID, mediaType, title)
}

func searchHexPoolWithClient(ctx context.Context, gw *hexpool.GatewayClient, tmdbID int, mediaType, title string) ([]vfsplugin.SourceItem, error) {
	if gw == nil {
		return nil, nil
	}
	cleanTitle := strings.TrimSpace(title)
	query := hexpool.BrowseQuery{
		MediaType:  mediaType,
		OnlineOnly: true,
		Page:       1,
		PageSize:   100,
	}
	if tmdbID > 0 {
		// Query by exact TMDB ID without AND-filtering on localized title,
		// so English filenames with matching tmdb_id are not excluded by Chinese titles.
		query.TMDBID = tmdbID
	} else {
		query.Q = cleanTitle
	}
	resp, err := gw.BrowseResources(ctx, query)
	if err != nil {
		return nil, err
	}
	// Fallback to title search when TMDB ID lookup yields no hits (e.g. legacy unscraped pool items).
	if (resp == nil || len(resp.Items) == 0) && tmdbID > 0 && cleanTitle != "" {
		fallbackResp, fbErr := gw.BrowseResources(ctx, hexpool.BrowseQuery{
			Q:          cleanTitle,
			MediaType:  mediaType,
			OnlineOnly: true,
			Page:       1,
			PageSize:   100,
		})
		if fbErr == nil && fallbackResp != nil {
			resp = fallbackResp
		}
	}
	if resp == nil || len(resp.Items) == 0 {
		return nil, nil
	}
	items := make([]vfsplugin.SourceItem, 0, len(resp.Items))
	for _, r := range resp.Items {
		if r.OnlineHoldersCount <= 0 {
			continue
		}
		items = append(items, vfsplugin.SourceItem{
			SourceKind:  "hexpool_rapid",
			Provider:    string(vfsplugin.Kind115),
			ExternalID:  r.SHA1,
			Title:       r.FileName,
			Subtitle:    r.TMDBTitle,
			SHA1:        r.SHA1,
			TMDBID:      r.TMDBID,
			SizeBytes:   r.FileSize,
			PublishedAt: r.UpdatedAt,
		})
	}
	return items, nil
}

// ReceiveHexPool implements subscription.HexPoolDeliveryBackend (collaborative status=7 rapid-transfer).
func (b *serverDeliveryBackend) ReceiveHexPool(ctx context.Context, req subscription.HexPoolRapidRequest) (*subscription.ShareTransferOutcome, error) {
	if b.cfg == nil || !b.cfg.HexPool.Enabled {
		return nil, subscription.ErrDeliveryUnsup
	}
	savePath := b.cfg.HexPool.EffectiveReceiveDir()
	rxReq := hexpool.ReceiveItemRequest{
		SHA1:               req.SHA1,
		FileName:           req.FileName,
		FileSize:           req.FileSize,
		ReceiveDriver:      req.StorageID,
		ReceiveDir:         savePath,
		SubscriptionID:     req.PipelineHint.SubscriptionID,
		MediaType:          req.PipelineHint.MediaType,
		TMDBID:             req.PipelineHint.TMDBID,
		TMDBTitle:          req.PipelineHint.CanonicalTitle,
		OriginalTitle:      req.PipelineHint.OriginalTitle,
		TMDBYear:           req.PipelineHint.Year,
		Origin:             req.PipelineHint.Origin,
		OrganizerTaskIndex: req.PipelineHint.OrganizerTaskIndex,
		StrmTaskIndexes:    req.PipelineHint.StrmTaskIndexes,
		PlaybackStorageID:  req.PipelineHint.PlaybackStorageID,
		OverwriteExisting:  req.PipelineHint.OverwriteExisting,
		SkipAutoPipeline:   true,
	}
	if req.PipelineHint.SeasonNumber != nil && *req.PipelineHint.SeasonNumber > 0 {
		rxReq.Season = *req.PipelineHint.SeasonNumber
	}
	res := getHexPoolManager().ReceiveFile(ctx, rxReq)
	if !res.OK {
		msg := hexpool.FormatUserError(res.ErrorCode, res.ErrorMessage)
		if hexpool.IsQuotaExhaustedRateLimit(res.ErrorCode, res.ErrorMessage) {
			return nil, &subscription.HexPoolQuotaExhaustedError{Message: msg}
		}
		return nil, fmt.Errorf("%s", msg)
	}
	outcome := &subscription.ShareTransferOutcome{
		SavePath:        res.RemoteDir,
		AlreadyReceived: res.Existed,
		RemotePath:      strings.TrimRight(res.RemoteDir, "/") + "/" + res.FileName,
	}
	if b.cfg.Organizer.ShareTransfer.AutoOrganize || b.cfg.HexPool.AutoPipeline {
		if pipeJobID, ok := enqueueHexPoolPipelineJob(b.cfg, req.StorageID, res.RemoteDir, res.FileName, rxReq); ok && pipeJobID > 0 {
			outcome.PipelineJobID = pipeJobID
		}
	}
	return outcome, nil
}
