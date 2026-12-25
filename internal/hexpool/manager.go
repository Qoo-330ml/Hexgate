package hexpool

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/net/websocket"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/filemanager"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/httpx"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const ua115Disk = "Mozilla/5.0 115disk/30.5.1"

// RapidDriver abstracts the cloud storage capabilities needed by HexPool without importing any concrete drive SDK.
type RapidDriver interface {
	filemanager.RapidTransferDriver
	MakeDir(ctx context.Context, parentID, dirName string) (*vfs.File, error)
	ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error)
}

// DriverProvider resolves a configured cloud storage name/ID to a RapidDriver instance.
type DriverProvider func(driverName string) (RapidDriver, string, error)

// ReceivePipelineHook is optionally called after a HexPool file lands in cloud storage when auto_pipeline is enabled.
type ReceivePipelineHook func(ctx context.Context, driverName, remoteDir, fileName string, item ReceiveItemRequest)

type ManagerOptions struct {
	Store                    *database.Store
	ConfigLoader             func() *gcfg.Config
	DriverProvider           DriverProvider
	CDNHTTPClient            *http.Client
	GWHTTPClient             *http.Client
	PipelineHook             ReceivePipelineHook
	Logger                   *zap.SugaredLogger
	BatchPace                time.Duration
	ChallengePace            time.Duration
	RateLimitMaxRetries      int
	RateLimitBaseBackoff     time.Duration
	GatewayBatchTimeout      time.Duration
	GatewayBatchMaxAttempts  int
	GatewayBatchRetryBackoff time.Duration
	GatewayPhaseMinTimeout   time.Duration
}

const (
	defaultStartupSyncDelay     = 10 * time.Second
	defaultReceiveChallengePace = 10 * time.Second
	defaultRateLimitMaxRetries  = 3
	defaultRateLimitBaseBackoff = 5500 * time.Millisecond
)

type Manager struct {
	store                    *database.Store
	configLoader             func() *gcfg.Config
	driverProvider           DriverProvider
	cdnClient                *http.Client
	gwHTTPClient             *http.Client
	pipelineHook             ReceivePipelineHook
	logger                   *zap.SugaredLogger
	batchPace                time.Duration
	challengePace            time.Duration
	rateLimitMaxRetries      int
	rateLimitBaseBackoff     time.Duration
	gatewayBatchTimeout      time.Duration
	gatewayBatchMaxAttempts  int
	gatewayBatchRetryBackoff time.Duration
	gatewayPhaseMinTimeout   time.Duration

	challengeGate   chan struct{}
	nextChallengeAt time.Time

	limiter   *AssistLimiter
	urlCache  *DownloadURLCache
	recvCache *receiveDirCache

	urlFlightMu sync.Mutex
	urlFlights  map[string]*downloadURLFlight

	wsMu             sync.Mutex
	lifeCtx          context.Context
	lifeCancel       context.CancelFunc
	wsCancel         context.CancelFunc
	wsConnected      atomic.Bool
	wsLastError      string
	wsLastPingAt     time.Time
	wsConnectedAt    time.Time
	autoSyncCancel   context.CancelFunc
	lastScopeKey     string
	scopeInitialized bool

	syncMu                sync.Mutex
	syncInProgress        atomic.Bool
	syncStatMu            sync.RWMutex
	lastSyncAt            time.Time
	lastSyncError         string
	lastSyncSummary       *PublishSyncSummary
	dirSync               map[string]*hexpoolDirSyncState
	scopeSyncedAt         map[string]time.Time
	fullReconcileInterval time.Duration
	startupSyncDelay      time.Duration

	tasksMu sync.RWMutex
	tasks   map[string]*ReceiveTaskStatus
}

func NewManager(opts ManagerOptions) *Manager {
	var fullCfg *gcfg.Config
	cfg := gcfg.HexPoolConfig{}
	if opts.ConfigLoader != nil {
		if full := opts.ConfigLoader(); full != nil {
			fullCfg = full
			cfg = full.HexPool
		}
	}
	cdnCli := opts.CDNHTTPClient
	if cdnCli == nil {
		cdnCli = httpx.Default()
	}
	pace := opts.BatchPace
	if pace <= 0 {
		pace = 1500 * time.Millisecond
	}
	challengePace := opts.ChallengePace
	if challengePace == 0 {
		challengePace = defaultReceiveChallengePace
	} else if challengePace < 0 {
		challengePace = 0
	}
	rateLimitRetries := opts.RateLimitMaxRetries
	if rateLimitRetries == 0 {
		rateLimitRetries = defaultRateLimitMaxRetries
	} else if rateLimitRetries < 0 {
		rateLimitRetries = 0
	}
	rateLimitBackoff := opts.RateLimitBaseBackoff
	if rateLimitBackoff <= 0 {
		rateLimitBackoff = defaultRateLimitBaseBackoff
	}
	return &Manager{
		store:                    opts.Store,
		configLoader:             opts.ConfigLoader,
		driverProvider:           opts.DriverProvider,
		cdnClient:                cdnCli,
		gwHTTPClient:             opts.GWHTTPClient,
		pipelineHook:             opts.PipelineHook,
		logger:                   opts.Logger,
		batchPace:                pace,
		challengePace:            challengePace,
		rateLimitMaxRetries:      rateLimitRetries,
		rateLimitBaseBackoff:     rateLimitBackoff,
		gatewayBatchTimeout:      opts.GatewayBatchTimeout,
		gatewayBatchMaxAttempts:  opts.GatewayBatchMaxAttempts,
		gatewayBatchRetryBackoff: opts.GatewayBatchRetryBackoff,
		gatewayPhaseMinTimeout:   opts.GatewayPhaseMinTimeout,
		challengeGate:            make(chan struct{}, 1),
		limiter: NewAssistLimiter(
			cfg.EffectiveAssistMaxQPS(),
			cfg.EffectiveAssistMaxPerHour(),
			cfg.EffectiveAssistMaxPerDay(),
			cfg.EffectiveAssistMaxConcurrency(),
		),
		urlCache:         NewDownloadURLCache(120 * time.Second),
		recvCache:        newReceiveDirCache(60 * time.Second),
		urlFlights:       make(map[string]*downloadURLFlight),
		tasks:            make(map[string]*ReceiveTaskStatus),
		lastScopeKey:     ShareScopesKey(fullCfg),
		scopeInitialized: fullCfg != nil,
	}
}

func (m *Manager) lifecycleContext() context.Context {
	m.wsMu.Lock()
	defer m.wsMu.Unlock()
	if m.lifeCtx == nil || m.lifeCtx.Err() != nil {
		m.lifeCtx, m.lifeCancel = context.WithCancel(context.Background())
	}
	return m.lifeCtx
}

func (m *Manager) currentFullConfig() *gcfg.Config {
	if m.configLoader == nil {
		return nil
	}
	return m.configLoader()
}

func (m *Manager) currentConfig() gcfg.HexPoolConfig {
	if full := m.currentFullConfig(); full != nil {
		return full.HexPool
	}
	return gcfg.HexPoolConfig{}
}

func (m *Manager) GatewayClient() *GatewayClient {
	cfg := m.currentConfig()
	return NewGatewayClient(cfg.PoolURL, cfg.NodeToken, m.gwHTTPClient)
}

func (m *Manager) Start() {
	m.reload(true)
}

func (m *Manager) Stop() {
	m.wsMu.Lock()
	if m.lifeCancel != nil {
		m.lifeCancel()
		m.lifeCancel = nil
		m.lifeCtx = nil
	}
	if m.wsCancel != nil {
		m.wsCancel()
		m.wsCancel = nil
	}
	if m.autoSyncCancel != nil {
		m.autoSyncCancel()
		m.autoSyncCancel = nil
	}
	m.wsConnected.Store(false)
	m.wsMu.Unlock()
}

func (m *Manager) Reload() {
	m.reload(false)
}

func (m *Manager) reload(runInitialSync bool) {
	fullCfg := m.currentFullConfig()
	cfg := gcfg.HexPoolConfig{}
	if fullCfg != nil {
		cfg = fullCfg.HexPool
	}
	m.limiter.Reconfigure(
		cfg.EffectiveAssistMaxQPS(),
		cfg.EffectiveAssistMaxPerHour(),
		cfg.EffectiveAssistMaxPerDay(),
		cfg.EffectiveAssistMaxConcurrency(),
	)

	newScopeKey := ShareScopesKey(fullCfg)
	m.wsMu.Lock()
	scopeChanged := m.scopeInitialized && newScopeKey != m.lastScopeKey
	m.lastScopeKey = newScopeKey
	m.scopeInitialized = true
	if m.wsCancel != nil {
		m.wsCancel()
		m.wsCancel = nil
	}
	if m.autoSyncCancel != nil {
		m.autoSyncCancel()
		m.autoSyncCancel = nil
	}
	m.wsConnected.Store(false)
	m.wsLastError = ""
	if !cfg.Enabled || strings.TrimSpace(cfg.PoolURL) == "" || strings.TrimSpace(cfg.NodeToken) == "" {
		m.wsMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.wsCancel = cancel

	var syncCtx context.Context
	intervalMin := cfg.EffectiveAutoSyncIntervalMin()
	if intervalMin > 0 || runInitialSync {
		var syncCancel context.CancelFunc
		syncCtx, syncCancel = context.WithCancel(context.Background())
		m.autoSyncCancel = syncCancel
	}
	m.wsMu.Unlock()

	go m.runWSLoop(ctx, strings.TrimSpace(cfg.PoolURL), strings.TrimSpace(cfg.NodeToken))
	if syncCtx != nil {
		go m.runAutoSyncLoop(syncCtx, time.Duration(intervalMin)*time.Minute, runInitialSync)
	}
	if scopeChanged && !runInitialSync {
		m.TriggerAsyncSync()
	}
}

func (m *Manager) runAutoSyncLoop(ctx context.Context, interval time.Duration, runInitialSync bool) {
	runOnce := func(tag string, staleAfter time.Duration) {
		if m.syncInProgress.Load() {
			return
		}
		syncCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
		summary, err := m.SyncStaleScopes(syncCtx, staleAfter)
		cancel()
		if m.logger != nil {
			if err != nil {
				m.logger.Warnf("[HexPool] %s失败：%v", tag, err)
			} else if summary != nil && (summary.Scanned > 0 || summary.Pruned > 0 || summary.Upserted > 0 || summary.RemovedFromGateway > 0) {
				m.logger.Infof("[HexPool] %s完成：%s", tag, formatPublishSyncSummary(summary))
			}
		}
	}

	if runInitialSync {
		delay := m.startupSyncDelay
		if delay <= 0 {
			delay = defaultStartupSyncDelay
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			runOnce("启动首次同步", defaultStartupSyncMinAge)
		}
	}

	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce("兜底目录对账同步", 0)
		}
	}
}

type StatusSnapshot struct {
	Enabled             bool                `json:"enabled"`
	PoolURL             string              `json:"pool_url"`
	NodeID              string              `json:"node_id"`
	NodeName            string              `json:"node_name"`
	ApprovalStatus      string              `json:"approval_status"`
	WSConnected         bool                `json:"ws_connected"`
	WSLastError         string              `json:"ws_last_error,omitempty"`
	WSConnectedAt       *time.Time          `json:"ws_connected_at,omitempty"`
	PublishedCount      int64               `json:"published_count"`
	UserDisabledCount   int64               `json:"user_disabled_count,omitempty"`
	PoolTotalResources  *int64              `json:"pool_total_resources,omitempty"`
	PoolOnlineResources *int64              `json:"pool_online_resources,omitempty"`
	TodayAssists        int64               `json:"today_assists"`
	AssistEnabled       bool                `json:"assist_enabled"`
	AssistQuota         AssistQuotaSnapshot `json:"assist_quota"`
	AutoSyncIntervalMin int                 `json:"auto_sync_interval_min"`
	ShareScopes         []ShareScope        `json:"share_scopes"`
	ExcludedScopes      []ShareScope        `json:"excluded_scopes,omitempty"`
	SyncRunning         bool                `json:"sync_running"`
	LastSyncAt          *time.Time          `json:"last_sync_at,omitempty"`
	LastSyncError       string              `json:"last_sync_error,omitempty"`
	LastSyncSummary     *PublishSyncSummary `json:"last_sync_summary,omitempty"`
}

func (m *Manager) Status() StatusSnapshot {
	cfg := m.currentConfig()
	m.wsMu.Lock()
	lastErr := m.wsLastError
	var connAt *time.Time
	if !m.wsConnectedAt.IsZero() && m.wsConnected.Load() {
		t := m.wsConnectedAt
		connAt = &t
	}
	m.wsMu.Unlock()

	m.syncStatMu.RLock()
	var lastSyncAt *time.Time
	if !m.lastSyncAt.IsZero() {
		t := m.lastSyncAt
		lastSyncAt = &t
	}
	lastSyncErr := m.lastSyncError
	var lastSyncSummary *PublishSyncSummary
	if m.lastSyncSummary != nil {
		cp := *m.lastSyncSummary
		lastSyncSummary = &cp
	}
	m.syncStatMu.RUnlock()

	var pubCount, userDisabledCount, todayAssists int64
	if m.store != nil && m.store.DB != nil && m.store.HexPool != nil {
		pubCount = m.store.HexPool.CountEnabledPublished(m.store.DB)
		userDisabledCount = m.store.HexPool.CountUserDisabledPublished(m.store.DB)
		now := time.Now()
		dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		todayAssists = m.store.HexPool.CountAssistsSince(m.store.DB, dayStart)
	}
	fullCfg := m.currentFullConfig()
	scopes := ResolveStrmShareScopes(fullCfg)
	if scopes == nil {
		scopes = []ShareScope{}
	}
	excludedScopes := ResolveExcludedStrmShareScopes(fullCfg)
	return StatusSnapshot{
		Enabled:             cfg.Enabled,
		PoolURL:             cfg.PoolURL,
		NodeID:              cfg.NodeID,
		NodeName:            cfg.NodeName,
		ApprovalStatus:      cfg.ApprovalStatus,
		WSConnected:         m.wsConnected.Load(),
		WSLastError:         lastErr,
		WSConnectedAt:       connAt,
		PublishedCount:      pubCount,
		UserDisabledCount:   userDisabledCount,
		TodayAssists:        todayAssists,
		AssistEnabled:       cfg.EffectiveAssistEnabled(),
		AssistQuota:         m.limiter.Snapshot(),
		AutoSyncIntervalMin: cfg.EffectiveAutoSyncIntervalMin(),
		ShareScopes:         scopes,
		ExcludedScopes:      excludedScopes,
		SyncRunning:         m.syncInProgress.Load(),
		LastSyncAt:          lastSyncAt,
		LastSyncError:       lastSyncErr,
		LastSyncSummary:     lastSyncSummary,
	}
}

// FetchPoolResourceCounts queries the gateway with a short timeout to get total and online resource counts.
// Failures degrade gracefully to nil without blocking status responses.
func (m *Manager) FetchPoolResourceCounts(ctx context.Context) (*int64, *int64) {
	cfg := m.currentConfig()
	if !cfg.Enabled || strings.TrimSpace(cfg.PoolURL) == "" || strings.TrimSpace(cfg.NodeToken) == "" {
		return nil, nil
	}
	gw := m.GatewayClient()
	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	var total, online *int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if resp, err := gw.BrowseResources(reqCtx, BrowseQuery{Page: 1, PageSize: 1}); err == nil && resp != nil {
			v := resp.Total
			total = &v
		}
	}()
	go func() {
		defer wg.Done()
		if resp, err := gw.BrowseResources(reqCtx, BrowseQuery{OnlineOnly: true, Page: 1, PageSize: 1}); err == nil && resp != nil {
			v := resp.Total
			online = &v
		}
	}()
	wg.Wait()
	return total, online
}

// ---- WebSocket Reverse Tunnel Loop ----

func (m *Manager) runWSLoop(ctx context.Context, poolURL, nodeToken string) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := m.connectAndServeWS(ctx, poolURL, nodeToken)
		if ctx.Err() != nil {
			return
		}
		m.wsConnected.Store(false)
		if err != nil {
			m.wsMu.Lock()
			m.wsLastError = err.Error()
			m.wsMu.Unlock()
			if m.logger != nil {
				m.logger.Warnf("[HexPool] WS 连接中断，%v 后重连: %v", backoff, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

func buildWSURL(poolURL string) (string, string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(poolURL), "/")
	if strings.HasPrefix(trimmed, "https://") {
		return "wss://" + strings.TrimPrefix(trimmed, "https://") + "/hexpool/v1/ws", trimmed, nil
	}
	if strings.HasPrefix(trimmed, "http://") {
		return "ws://" + strings.TrimPrefix(trimmed, "http://") + "/hexpool/v1/ws", trimmed, nil
	}
	return "", "", fmt.Errorf("invalid pool_url scheme: %s", poolURL)
}

func (m *Manager) connectAndServeWS(ctx context.Context, poolURL, nodeToken string) error {
	wsURL, origin, err := buildWSURL(poolURL)
	if err != nil {
		return err
	}
	wsCfg, err := websocket.NewConfig(wsURL, origin)
	if err != nil {
		return err
	}
	wsCfg.Header.Set("Authorization", "Bearer "+nodeToken)
	conn, err := websocket.DialConfig(wsCfg)
	if err != nil {
		return err
	}
	defer conn.Close()

	m.wsMu.Lock()
	m.wsLastError = ""
	m.wsConnectedAt = time.Now().UTC()
	m.wsMu.Unlock()
	m.wsConnected.Store(true)

	var writeMu sync.Mutex
	sendJSON := func(msg hexpoolproto.WSMessage) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
		return websocket.JSON.Send(conn, msg)
	}

	// Close conn on context cancellation
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	// 25s heartbeat ping loop
	go func() {
		ticker := time.NewTicker(hexpoolproto.DefaultWSPingSec * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				if err := sendJSON(hexpoolproto.WSMessage{
					Type: hexpoolproto.WSTypePing,
					TS:   time.Now().Unix(),
				}); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	const wsClientReadIdleTimeout = 90 * time.Second
	maxChallengeWorkers := m.currentConfig().EffectiveAssistMaxConcurrency() * 2
	if maxChallengeWorkers < 4 {
		maxChallengeWorkers = 4
	}
	challengeSlots := make(chan struct{}, maxChallengeWorkers)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(wsClientReadIdleTimeout))
		var msg hexpoolproto.WSMessage
		if err := websocket.JSON.Receive(conn, &msg); err != nil {
			return err
		}
		switch msg.Type {
		case hexpoolproto.WSTypePing:
			_ = sendJSON(hexpoolproto.WSMessage{Type: hexpoolproto.WSTypePong, TS: time.Now().Unix()})
		case hexpoolproto.WSTypePong:
			m.wsMu.Lock()
			m.wsLastPingAt = time.Now().UTC()
			m.wsMu.Unlock()
		case hexpoolproto.WSTypeChallengeReq:
			req := hexpoolproto.ChallengeRequest{
				RequestID:    msg.RequestID,
				SHA1:         msg.SHA1,
				SignCheck:    msg.SignCheck,
				DeadlineUnix: msg.DeadlineUnix,
			}
			select {
			case challengeSlots <- struct{}{}:
				go func() {
					defer func() { <-challengeSlots }()
					resp := m.HandleChallenge(ctx, req)
					_ = sendJSON(hexpoolproto.WSMessage{
						Type:      hexpoolproto.WSTypeChallengeResp,
						RequestID: req.RequestID,
						OK:        resp.OK,
						SignVal:   resp.SignVal,
						ErrorCode: resp.ErrorCode,
						ErrorMsg:  resp.ErrorMsg,
					})
				}()
			default:
				_ = sendJSON(hexpoolproto.WSMessage{
					Type:      hexpoolproto.WSTypeChallengeResp,
					RequestID: req.RequestID,
					OK:        false,
					ErrorCode: "RATE_LIMITED",
					ErrorMsg:  "assist worker queue saturated",
				})
			}
		}
	}
}

// ---- Source Node Challenge Executor (Core Security Boundary) ----

// HandleChallenge verifies local allowlist, range bounds, deadline, and rate limits,
// then computes the 40-char uppercase Range SHA1 locally using BackgroundPriority.
// It NEVER returns Cookie, PickCode, CDN URL, headers, or raw file bytes.
func (m *Manager) HandleChallenge(ctx context.Context, req hexpoolproto.ChallengeRequest) hexpoolproto.ChallengeResponse {
	startTime := time.Now()
	cfg := m.currentConfig()
	resp := hexpoolproto.ChallengeResponse{RequestID: req.RequestID}

	record := func(status, sha, fileName, errMsg string) {
		if m.store != nil && m.store.DB != nil && m.store.HexPool != nil {
			formattedErr := ""
			if status != "success" || strings.TrimSpace(errMsg) != "" {
				formattedErr = FormatAssistLogError(resp.ErrorCode, errMsg)
			}
			_ = m.store.HexPool.RecordLog(m.store.DB, &database.HexPoolTransferLog{
				Direction:    "assist",
				SHA1:         sha,
				FileName:     fileName,
				Status:       status,
				FallbackUsed: "rapid",
				LatencyMs:    time.Since(startTime).Milliseconds(),
				ErrorMessage: formattedErr,
			})
		}
	}

	if !cfg.Enabled || !cfg.EffectiveAssistEnabled() {
		resp.ErrorCode = hexpoolproto.ErrCodeAssistDisabled
		resp.ErrorMsg = "node assist is disabled"
		return resp
	}

	if req.DeadlineUnix > 0 && time.Now().Unix() > req.DeadlineUnix {
		resp.ErrorCode = hexpoolproto.ErrCodeDeadlineExceeded
		resp.ErrorMsg = "challenge deadline already exceeded"
		return resp
	}

	sha1Norm, err := hexpoolproto.ValidateSHA1(req.SHA1)
	if err != nil {
		resp.ErrorCode = hexpoolproto.ErrCodeInvalidRange
		resp.ErrorMsg = err.Error()
		return resp
	}
	if _, _, err := hexpoolproto.ValidateSignCheck(req.SignCheck, 0); err != nil {
		resp.ErrorCode = hexpoolproto.ErrCodeInvalidRange
		resp.ErrorMsg = err.Error()
		return resp
	}

	// Invariant #3: Local explicit allowlist lookup (NEVER compute range for unshared files).
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil {
		resp.ErrorCode = hexpoolproto.ErrCodeInternal
		resp.ErrorMsg = "store unavailable"
		return resp
	}
	published, err := m.store.HexPool.FindEnabledBySHA1(m.store.DB, sha1Norm)
	if err != nil || published == nil || strings.TrimSpace(published.PickCode) == "" {
		resp.ErrorCode = hexpoolproto.ErrCodeNotShared
		resp.ErrorMsg = "file is not in local shared allowlist"
		record("failed", sha1Norm, "", resp.ErrorMsg)
		return resp
	}

	// Invariant #4: Range bounds + file_size upper bound check.
	start, end, err := hexpoolproto.ValidateSignCheck(req.SignCheck, published.FileSize)
	if err != nil {
		resp.ErrorCode = hexpoolproto.ErrCodeInvalidRange
		resp.ErrorMsg = err.Error()
		record("failed", sha1Norm, published.FileName, resp.ErrorMsg)
		return resp
	}

	// Invariant #5: Independent QPS / hourly / daily / concurrency rate limiter.
	release, ok, reason := m.limiter.Acquire()
	if !ok {
		resp.ErrorCode = hexpoolproto.ErrCodeRateLimited
		resp.ErrorMsg = reason
		record("failed", sha1Norm, published.FileName, reason)
		return resp
	}
	defer release()

	if m.driverProvider == nil {
		resp.ErrorCode = hexpoolproto.ErrCodeInternal
		resp.ErrorMsg = "driver provider unavailable"
		record("failed", sha1Norm, published.FileName, resp.ErrorMsg)
		return resp
	}
	driverName := strings.TrimSpace(published.DriverName)
	drv, resolvedName, err := m.driverProvider(driverName)
	if err != nil || drv == nil {
		resp.ErrorCode = hexpoolproto.ErrCodeInternal
		resp.ErrorMsg = fmt.Sprintf("acquire driver failed: %v", err)
		record("failed", sha1Norm, published.FileName, resp.ErrorMsg)
		return resp
	}

	signVal, err := m.computeRangeSHA1WithCache(ctx, resolvedName, drv, published.PickCode, start, end)
	if err != nil {
		if isSourceFileMissingError(err) {
			// Auto-disable stale local allowlist entry and notify gateway to prune holder immediately.
			_, _ = m.store.HexPool.SetPublishedEnabled(m.store.DB, published.ID, false)
			resp.ErrorCode = hexpoolproto.ErrCodeHolderFileMissing
			resp.ErrorMsg = "source file no longer exists in cloud storage"
		} else {
			resp.ErrorCode = hexpoolproto.ErrCodeInternal
			resp.ErrorMsg = err.Error()
		}
		record("failed", sha1Norm, published.FileName, resp.ErrorMsg)
		return resp
	}

	resp.OK = true
	resp.SignVal = signVal
	record("success", sha1Norm, published.FileName, "")
	return resp
}

func isSourceFileMissingError(err error) bool {
	if err == nil {
		return false
	}
	var pe *vfsplugin.PluginError
	if errors.As(err, &pe) && pe != nil && pe.Code == vfsplugin.ErrCodeNotFound {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "不存在") ||
		strings.Contains(msg, "deleted") ||
		strings.Contains(msg, "990002") ||
		strings.Contains(msg, "status 404")
}

type downloadURLFlight struct {
	done chan struct{}
	info *vfs.DownloadInfo
	err  error
}

func (m *Manager) resolveDownloadInfoShared(ctx context.Context, driverName string, drv RapidDriver, pickCode string) (*vfs.DownloadInfo, error) {
	if info, ok := m.urlCache.Get(driverName, pickCode, ua115Disk); ok {
		return info, nil
	}

	flightKey := driverName + "\x00" + pickCode + "\x00" + ua115Disk
	m.urlFlightMu.Lock()
	if m.urlFlights == nil {
		m.urlFlights = make(map[string]*downloadURLFlight)
	}
	if existing, ok := m.urlFlights[flightKey]; ok {
		m.urlFlightMu.Unlock()
		select {
		case <-existing.done:
			return existing.info, existing.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &downloadURLFlight{done: make(chan struct{})}
	m.urlFlights[flightKey] = flight
	m.urlFlightMu.Unlock()

	// Always mark assist link resolution as low-priority background work.
	info, err := drv.DownloadInfoWithUA(vfs.WithBackgroundPriority(ctx), pickCode, ua115Disk)
	if err == nil && (info == nil || strings.TrimSpace(info.URL) == "") {
		err = fmt.Errorf("empty download url")
	}
	if err == nil && info != nil {
		m.urlCache.Set(driverName, pickCode, ua115Disk, info)
	}

	flight.info = info
	flight.err = err
	close(flight.done)

	m.urlFlightMu.Lock()
	delete(m.urlFlights, flightKey)
	m.urlFlightMu.Unlock()

	return info, err
}

func (m *Manager) computeRangeSHA1WithCache(ctx context.Context, driverName string, drv RapidDriver, pickCode string, start, end int64) (string, error) {
	if info, ok := m.urlCache.Get(driverName, pickCode, ua115Disk); ok {
		if signVal, err := fetchRangeSHA1FromInfo(ctx, info, start, end, m.cdnClient); err == nil {
			return signVal, nil
		}
		m.urlCache.Delete(driverName, pickCode, ua115Disk)
	}

	info, err := m.resolveDownloadInfoShared(ctx, driverName, drv, pickCode)
	if err != nil {
		return "", err
	}
	signVal, err := fetchRangeSHA1FromInfo(ctx, info, start, end, m.cdnClient)
	if err != nil {
		m.urlCache.Delete(driverName, pickCode, ua115Disk)
		return "", err
	}
	return signVal, nil
}

func fetchRangeSHA1FromInfo(ctx context.Context, info *vfs.DownloadInfo, start, end int64, client *http.Client) (string, error) {
	if client == nil {
		client = httpx.Default()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return "", err
	}
	for _, key := range []string{"User-Agent", "Cookie", "Referer"} {
		if value := info.Header.Get(key); value != "" {
			req.Header.Set(key, value)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", ua115Disk)
	}
	if req.Header.Get("Referer") == "" {
		req.Header.Set("Referer", "https://115.com/")
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("range request status %d", resp.StatusCode)
	}
	h := sha1.New()
	if _, err := io.CopyN(h, resp.Body, end-start+1); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))), nil
}

// ---- Local Allowlist Scan & Gateway Index Sync ----

type PublishSyncSummary struct {
	Scanned            int  `json:"scanned"`
	LocalEnabled       int  `json:"local_enabled"`
	Upserted           int  `json:"upserted"`
	Skipped            int  `json:"skipped"`
	Pruned             int  `json:"pruned"`
	RemovedFromGateway int  `json:"removed_from_gateway"`
	Truncated          bool `json:"truncated,omitempty"`
	Incremental        bool `json:"incremental,omitempty"`
}

func (m *Manager) pushEnabledToGateway(ctx context.Context, cfg gcfg.HexPoolConfig, summary *PublishSyncSummary) error {
	enabledList, err := m.store.HexPool.ListAllEnabledPublished(m.store.DB)
	if err != nil {
		return err
	}
	summary.LocalEnabled = len(enabledList)

	// Push enabled items to gateway in chunks of <= 200 (never sending PickCode!).
	return m.pushPublishedItemsToGateway(ctx, cfg, enabledList, summary)
}

func (m *Manager) prunePublishedRows(
	ctx context.Context,
	cfg gcfg.HexPoolConfig,
	rows []database.HexPoolPublishedFile,
	keepSHA1s map[string]struct{},
	summary *PublishSyncSummary,
) error {
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil || len(rows) == 0 {
		return nil
	}

	// Group candidate rows by SHA1 without mutating local DB yet so that if gateway
	// BatchDelete fails mid-way, un-deleted entries remain enabled locally and will be
	// retried cleanly on the next sync instead of leaving orphaned records on the gateway.
	rowsBySHA1 := make(map[string][]uint)
	seenRowID := make(map[uint]struct{}, len(rows))
	candidateSHA1s := make([]string, 0, len(rows))
	for _, row := range rows {
		if _, dupID := seenRowID[row.ID]; dupID {
			continue
		}
		shaNorm := strings.ToUpper(strings.TrimSpace(row.SHA1))
		if keepSHA1s != nil {
			if _, alive := keepSHA1s[shaNorm]; alive {
				continue
			}
		}
		seenRowID[row.ID] = struct{}{}
		if _, exists := rowsBySHA1[shaNorm]; !exists {
			candidateSHA1s = append(candidateSHA1s, shaNorm)
		}
		rowsBySHA1[shaNorm] = append(rowsBySHA1[shaNorm], row.ID)
	}
	if len(candidateSHA1s) == 0 {
		return nil
	}

	disableLocalRows := func(ids []uint) {
		if len(ids) == 0 {
			return
		}
		if n, err := m.store.HexPool.DisablePublishedBatch(m.store.DB, ids); err == nil {
			summary.Pruned += int(n)
		}
	}

	gatewayEnabled := cfg.Enabled && strings.TrimSpace(cfg.PoolURL) != "" && strings.TrimSpace(cfg.NodeToken) != ""
	if !gatewayEnabled {
		allIDs := make([]uint, 0, len(seenRowID))
		for _, sha := range candidateSHA1s {
			allIDs = append(allIDs, rowsBySHA1[sha]...)
		}
		disableLocalRows(allIDs)
		return nil
	}

	otherEnabled, _ := m.store.HexPool.FindOtherEnabledSHA1Set(m.store.DB, candidateSHA1s, seenRowID)
	gatewayDeleteSHA1s := make([]string, 0, len(candidateSHA1s))
	localOnlyDisableIDs := make([]uint, 0)
	for _, sha := range candidateSHA1s {
		ids := rowsBySHA1[sha]
		// Only remove from gateway if no other enabled allowlist row on this node still holds the same SHA1.
		if _, hasOther := otherEnabled[sha]; hasOther {
			localOnlyDisableIDs = append(localOnlyDisableIDs, ids...)
			continue
		}
		gatewayDeleteSHA1s = append(gatewayDeleteSHA1s, sha)
	}
	disableLocalRows(localOnlyDisableIDs)

	if len(gatewayDeleteSHA1s) == 0 {
		return nil
	}

	gw := m.GatewayClient()
	return m.deleteSHA1sAdaptive(ctx, gw, gatewayDeleteSHA1s, func(chunk []string, deleted int) {
		summary.RemovedFromGateway += deleted
		chunkIDs := make([]uint, 0, len(chunk))
		for _, sha := range chunk {
			chunkIDs = append(chunkIDs, rowsBySHA1[sha]...)
		}
		disableLocalRows(chunkIDs)
	})
}

func (m *Manager) reconcileStalePublished(
	ctx context.Context,
	cfg gcfg.HexPoolConfig,
	driverScope string,
	origins []string,
	seenSHA1s map[string]struct{},
	summary *PublishSyncSummary,
) error {
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil {
		return nil
	}
	existing, err := m.store.HexPool.ListEnabledPublishedByOrigins(m.store.DB, driverScope, origins)
	if err != nil {
		return err
	}
	return m.prunePublishedRows(ctx, cfg, existing, seenSHA1s, summary)
}

func (m *Manager) reconcileRemovedDrivers(
	ctx context.Context,
	cfg gcfg.HexPoolConfig,
	keepDrivers []string,
	summary *PublishSyncSummary,
) error {
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil {
		return nil
	}
	staleRows, err := m.store.HexPool.ListEnabledPublishedExcludingDrivers(m.store.DB, keepDrivers)
	if err != nil {
		return err
	}
	if err := m.prunePublishedRows(ctx, cfg, staleRows, nil, summary); err != nil {
		return err
	}
	if m.dirSync != nil {
		keepSet := make(map[string]struct{}, len(keepDrivers))
		for _, dn := range keepDrivers {
			keepSet[dn] = struct{}{}
		}
		for dn := range m.dirSync {
			if _, ok := keepSet[dn]; !ok {
				delete(m.dirSync, dn)
			}
		}
	}
	return nil
}

// TriggerAsyncSync schedules a non-blocking incremental publish sync in the background
// when HexPool is enabled and connected to a gateway.
func (m *Manager) TriggerAsyncSync() {
	cfg := m.currentConfig()
	if !cfg.Enabled || strings.TrimSpace(cfg.PoolURL) == "" || strings.TrimSpace(cfg.NodeToken) == "" {
		return
	}
	if m.syncInProgress.Load() {
		return
	}
	parentCtx := m.lifecycleContext()
	go func() {
		ctx, cancel := context.WithTimeout(parentCtx, 25*time.Minute)
		defer cancel()
		summary, err := m.SyncStaleScopes(ctx, 0)
		if m.logger != nil {
			if err != nil {
				m.logger.Warnf("[HexPool] 共享范围同步失败: %v", err)
			} else if summary != nil && (summary.Scanned > 0 || summary.Pruned > 0 || summary.Upserted > 0 || summary.RemovedFromGateway > 0) {
				m.logger.Infof("[HexPool] 共享范围同步完成: 扫描=%d 下架失效=%d 上报网关=%d 网关移除=%d",
					summary.Scanned, summary.Pruned, summary.Upserted, summary.RemovedFromGateway)
			}
		}
	}()
}

func (m *Manager) recordSyncStatus(summary *PublishSyncSummary, err error) {
	m.syncStatMu.Lock()
	defer m.syncStatMu.Unlock()
	m.lastSyncAt = time.Now().UTC()
	if err != nil {
		m.lastSyncError = err.Error()
	} else {
		m.lastSyncError = ""
	}
	if summary != nil {
		cp := *summary
		m.lastSyncSummary = &cp
	}
}

func (m *Manager) SyncPublished(ctx context.Context) (summary *PublishSyncSummary, retErr error) {
	return m.syncPublished(ctx, false)
}

// SyncPublishedIncremental attempts a 1-request incremental poll via 115 /behavior/detail
// per active 115 STRM driver when a recent full scan baseline exists, falling back to full flat scan when needed.
func (m *Manager) SyncPublishedIncremental(ctx context.Context) (summary *PublishSyncSummary, retErr error) {
	return m.syncPublished(ctx, true)
}

func (m *Manager) syncPublished(ctx context.Context, allowIncremental bool) (summary *PublishSyncSummary, retErr error) {
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil {
		return nil, fmt.Errorf("store unavailable")
	}
	m.syncMu.Lock()
	m.syncInProgress.Store(true)
	defer func() {
		m.syncInProgress.Store(false)
		m.recordSyncStatus(summary, retErr)
		m.syncMu.Unlock()
	}()

	fullCfg := m.currentFullConfig()
	cfg := gcfg.HexPoolConfig{}
	if fullCfg != nil {
		cfg = fullCfg.HexPool
	}
	summary = &PublishSyncSummary{}
	syncStart := time.Now()
	now := syncStart.UTC()
	filter := newPublishFilter(cfg, m.store.DB)

	scopes := ResolveStrmShareScopes(fullCfg)
	if len(scopes) == 0 {
		m.resetDirSyncState()
		if err := m.reconcileStalePublished(ctx, cfg, "", nil, map[string]struct{}{}, summary); err != nil {
			return summary, err
		}
		summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
		return summary, nil
	}

	if m.driverProvider == nil {
		return summary, fmt.Errorf("未配置 115 驱动提供器，无法扫描 STRM 共享目录")
	}

	type driverGroup struct {
		resolvedName string
		drv          RapidDriver
		paths        []string
	}
	type cachedDriver struct {
		drv          RapidDriver
		resolvedName string
	}
	reqCache := make(map[string]cachedDriver)
	groupsByName := make(map[string]*driverGroup)

	for _, sc := range scopes {
		reqKey := sc.requestDriver
		cached, ok := reqCache[reqKey]
		if !ok {
			drv, resolvedName, err := m.driverProvider(reqKey)
			if err != nil {
				return summary, fmt.Errorf("获取 115 驱动失败 (%s): %w", firstNonEmpty(sc.DriverName, "默认主 115 账号"), err)
			}
			if drv == nil {
				return summary, fmt.Errorf("获取 115 驱动失败 (%s): 返回空驱动实例", firstNonEmpty(sc.DriverName, "默认主 115 账号"))
			}
			resolvedName = strings.TrimSpace(resolvedName)
			if resolvedName == "" {
				resolvedName = strings.TrimSpace(sc.DriverName)
			}
			cached = cachedDriver{drv: drv, resolvedName: resolvedName}
			reqCache[reqKey] = cached
		}
		grp, exists := groupsByName[cached.resolvedName]
		if !exists {
			grp = &driverGroup{
				resolvedName: cached.resolvedName,
				drv:          cached.drv,
			}
			groupsByName[cached.resolvedName] = grp
		}
		grp.paths = append(grp.paths, sc.Path)
	}

	driverNames := make([]string, 0, len(groupsByName))
	for dn := range groupsByName {
		driverNames = append(driverNames, dn)
	}
	sort.Strings(driverNames)

	allIncremental := len(driverNames) > 0
	anyFullScan := false

	for _, resolvedName := range driverNames {
		grp := groupsByName[resolvedName]
		validDirs := collapseNestedPaths(grp.paths)
		if len(validDirs) == 0 {
			continue
		}

		if allowIncremental {
			handled, incErr := m.tryIncrementalDirsSync(ctx, cfg, grp.drv, resolvedName, validDirs, now, summary)
			if handled {
				if incErr != nil {
					return summary, incErr
				}
				for _, dirPath := range validDirs {
					m.markScopeSynced(resolvedName, dirPath, now)
				}
				continue
			}
		}

		allIncremental = false
		anyFullScan = true

		// Record the latest behavior cursor BEFORE scanning so concurrent mutations during
		// the full scan are replayed on the next incremental tick instead of being lost.
		var startCursor string
		if poller, ok := grp.drv.(ChangePoller); ok {
			if page, perr := poller.ListChanges(vfs.WithBackgroundPriority(ctx), ""); perr == nil && page != nil {
				startCursor = strings.TrimSpace(page.Cursor)
			}
		}
		knownDirs := make(map[string]string)
		seenSHA1s := make(map[string]struct{})
		driverSummary := &PublishSyncSummary{}
		driverTruncated := false

		for _, dirPath := range validDirs {
			trunc, serr := m.scan115PathRecursive(ctx, grp.drv, resolvedName, dirPath, "strm", now, filter, driverSummary, seenSHA1s, knownDirs)
			if serr != nil {
				summary.Scanned += driverSummary.Scanned
				summary.Skipped += driverSummary.Skipped
				return summary, serr
			}
			if trunc {
				driverTruncated = true
			}
		}
		summary.Scanned += driverSummary.Scanned
		summary.Skipped += driverSummary.Skipped
		if driverTruncated {
			summary.Truncated = true
		}

		// Safety guard: only reconcile & prune stale entries when the full directory scan completed without truncation.
		if !driverTruncated {
			gwCtx, gwCancel := m.deriveGatewayPhaseContext(ctx, syncStart)
			err := m.reconcileStalePublished(gwCtx, cfg, resolvedName, nil, seenSHA1s, summary)
			gwCancel()
			if err != nil {
				return summary, err
			}
		}
		// Keep the incremental cursor even if a driver reports truncation so large libraries
		// still use 1-request incremental syncs instead of full-scanning every tick.
		for _, dirPath := range validDirs {
			m.markScopeSynced(resolvedName, dirPath, now)
		}
		if startCursor != "" && len(knownDirs) > 0 {
			m.setDirSyncState(resolvedName, &hexpoolDirSyncState{
				driverName:     resolvedName,
				dirsKey:        buildPublishDirsKey(validDirs, FilterFingerprint(cfg)),
				cursor:         startCursor,
				lastFullSyncAt: now,
				knownDirs:      knownDirs,
			})
		} else if driverTruncated {
			m.deleteDirSyncState(resolvedName)
		}
	}

	// Prune any enabled published entries belonging to 115 drivers that no longer have any STRM task.
	gwCtx, gwCancel := m.deriveGatewayPhaseContext(ctx, syncStart)
	defer gwCancel()
	if err := m.reconcileRemovedDrivers(gwCtx, cfg, driverNames, summary); err != nil {
		return summary, err
	}

	if anyFullScan {
		if err := m.pushEnabledToGateway(gwCtx, cfg, summary); err != nil {
			return summary, err
		}
	} else {
		summary.Incremental = allIncremental
		summary.LocalEnabled = int(m.store.HexPool.CountEnabledPublished(m.store.DB))
	}
	return summary, nil
}

// SetPublishedUserDisabled manually excludes (disabled=true) or restores (disabled=false) a single
// published file, persisting the user override across subsequent rescans and syncing the delta to the gateway.
func (m *Manager) SetPublishedUserDisabled(ctx context.Context, id uint, disabled bool) (*database.HexPoolPublishedFile, error) {
	if m.store == nil || m.store.DB == nil || m.store.HexPool == nil {
		return nil, fmt.Errorf("store unavailable")
	}
	existing, err := m.store.HexPool.GetPublishedByID(m.store.DB, id)
	if err != nil {
		return nil, err
	}
	cfg := m.currentConfig()
	if cfg.Enabled && strings.TrimSpace(cfg.PoolURL) != "" && strings.TrimSpace(cfg.NodeToken) != "" {
		gw := m.GatewayClient()
		shaNorm := strings.ToUpper(strings.TrimSpace(existing.SHA1))
		if disabled {
			if hasOther, hErr := m.store.HexPool.HasOtherEnabledSHA1(m.store.DB, shaNorm, []uint{existing.ID}); hErr == nil && !hasOther {
				if _, delErr := m.batchDeleteWithRetry(ctx, gw, []string{shaNorm}); delErr != nil {
					return existing, delErr
				}
			}
		} else {
			if _, upErr := m.batchUpsertWithRetry(ctx, gw, []hexpoolproto.ResourceMetadata{{
				SHA1:       shaNorm,
				FileSize:   existing.FileSize,
				FileName:   existing.FileName,
				MediaType:  existing.MediaType,
				TMDBID:     existing.TMDBID,
				TMDBTitle:  existing.TMDBTitle,
				TMDBYear:   existing.TMDBYear,
				Season:     existing.Season,
				Episode:    existing.Episode,
				Quality:    existing.Quality,
				Source:     existing.Source,
				VideoCodec: existing.VideoCodec,
			}}); upErr != nil {
				return existing, upErr
			}
		}
	}
	return m.store.HexPool.SetPublishedUserDisabled(m.store.DB, id, disabled)
}

// ---- Target Node Receive Rapid-Transfer Flow ----

type ReceiveItemRequest struct {
	SHA1               string `json:"sha1"`
	FileName           string `json:"file_name"`
	FileSize           int64  `json:"file_size"`
	ReceiveDriver      string `json:"receive_driver,omitempty"`
	ReceiveDir         string `json:"receive_dir,omitempty"`
	SubscriptionID     uint   `json:"subscription_id,omitempty"`
	MediaType          string `json:"media_type,omitempty"`
	TMDBID             int    `json:"tmdb_id,omitempty"`
	TMDBTitle          string `json:"tmdb_title,omitempty"`
	OriginalTitle      string `json:"original_title,omitempty"`
	TMDBYear           int    `json:"tmdb_year,omitempty"`
	Season             int    `json:"season,omitempty"`
	Episode            int    `json:"episode,omitempty"`
	Origin             string `json:"origin,omitempty"`
	OrganizerTaskIndex *int   `json:"organizer_task_index,omitempty"`
	StrmTaskIndexes    []int  `json:"strm_task_indexes,omitempty"`
	PlaybackStorageID  string `json:"playback_storage_id,omitempty"`
	OverwriteExisting  bool   `json:"overwrite_existing,omitempty"`
	SkipAutoPipeline   bool   `json:"-"`
}

type ReceiveResult struct {
	OK           bool   `json:"ok"`
	Existed      bool   `json:"existed,omitempty"`
	Method       string `json:"method"` // "rapid" | "existed" | "failed"
	RemoteDir    string `json:"remote_dir"`
	FileName     string `json:"file_name"`
	FileID       string `json:"file_id,omitempty"`
	HolderAlias  string `json:"holder_alias,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

type ReceiveTaskStatus struct {
	TaskID    string          `json:"task_id"`
	Running   bool            `json:"running"`
	Total     int             `json:"total"`
	Completed int             `json:"completed"`
	Succeeded int             `json:"succeeded"`
	Failed    int             `json:"failed"`
	Results   []ReceiveResult `json:"results"`
	StartedAt time.Time       `json:"started_at"`
	EndedAt   *time.Time      `json:"ended_at,omitempty"`
}

func (m *Manager) StartReceiveBatch(items []ReceiveItemRequest) *ReceiveTaskStatus {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	taskID := "hp_rx_" + hex.EncodeToString(buf)
	st := &ReceiveTaskStatus{
		TaskID:    taskID,
		Running:   true,
		Total:     len(items),
		Results:   make([]ReceiveResult, 0, len(items)),
		StartedAt: time.Now().UTC(),
	}
	m.tasksMu.Lock()
	if len(m.tasks) >= 100 {
		for id, existing := range m.tasks {
			if existing != nil && !existing.Running {
				delete(m.tasks, id)
				if len(m.tasks) < 80 {
					break
				}
			}
		}
	}
	m.tasks[taskID] = st
	snapshot := *st
	snapshot.Results = append([]ReceiveResult(nil), st.Results...)
	m.tasksMu.Unlock()

	batchCtx := m.lifecycleContext()
	go func() {
		batchCache := newReceiveBatchCache()
		prevWasRemote := false
		for _, item := range items {
			if batchCtx.Err() != nil {
				break
			}
			if prevWasRemote && m.batchPace > 0 {
				timer := time.NewTimer(m.batchPace)
				select {
				case <-batchCtx.Done():
					timer.Stop()
					goto done
				case <-timer.C:
				}
			}
			res := m.receiveFile(batchCtx, item, batchCache)
			// 仅当前一项实际触达远端网盘时才节流休眠；命中本地已存在缓存时立即处理下一项。
			prevWasRemote = !res.Existed
			m.tasksMu.Lock()
			st.Completed++
			if res.OK {
				st.Succeeded++
			} else {
				st.Failed++
			}
			st.Results = append(st.Results, res)
			m.tasksMu.Unlock()
		}
	done:
		now := time.Now().UTC()
		m.tasksMu.Lock()
		st.Running = false
		st.EndedAt = &now
		m.tasksMu.Unlock()
	}()
	return &snapshot
}

func (m *Manager) GetReceiveTask(taskID string) (*ReceiveTaskStatus, bool) {
	m.tasksMu.RLock()
	defer m.tasksMu.RUnlock()
	st, ok := m.tasks[taskID]
	if !ok {
		return nil, false
	}
	cp := *st
	cp.Results = append([]ReceiveResult(nil), st.Results...)
	return &cp, true
}

type receiveBatchCache struct {
	dirs     map[string]*vfs.File
	existing map[string]map[string]string
}

func newReceiveBatchCache() *receiveBatchCache {
	return &receiveBatchCache{
		dirs:     make(map[string]*vfs.File),
		existing: make(map[string]map[string]string),
	}
}

func (m *Manager) ReceiveFile(ctx context.Context, req ReceiveItemRequest) ReceiveResult {
	return m.receiveFile(ctx, req, nil)
}

func (m *Manager) receiveFile(ctx context.Context, req ReceiveItemRequest, batchCache *receiveBatchCache) ReceiveResult {
	startTime := time.Now()
	cfg := m.currentConfig()
	shaNorm, err := hexpoolproto.ValidateSHA1(req.SHA1)
	if err != nil {
		return ReceiveResult{OK: false, Method: "failed", ErrorCode: hexpoolproto.ErrCodeInvalidRange, ErrorMessage: err.Error()}
	}
	fileName := strings.TrimSpace(req.FileName)
	if fileName == "" || req.FileSize <= 0 {
		return ReceiveResult{OK: false, Method: "failed", ErrorMessage: "file_name and file_size are required"}
	}
	driverName := firstNonEmpty(req.ReceiveDriver, cfg.ReceiveDriver)
	receiveDir := cfg.EffectiveReceiveDir()

	res := ReceiveResult{
		FileName:  fileName,
		RemoteDir: receiveDir,
	}

	record := func(status, method, peer, errMsg string) {
		if m.store != nil && m.store.DB != nil && m.store.HexPool != nil {
			_ = m.store.HexPool.RecordLog(m.store.DB, &database.HexPoolTransferLog{
				Direction:    "receive",
				SHA1:         shaNorm,
				FileName:     fileName,
				PeerNodeID:   peer,
				Status:       status,
				FallbackUsed: method,
				LatencyMs:    time.Since(startTime).Milliseconds(),
				ErrorMessage: errMsg,
			})
		}
	}

	if m.driverProvider == nil {
		res.Method = "failed"
		res.ErrorMessage = "driver provider unavailable"
		record("failed", "rapid", "", res.ErrorMessage)
		return res
	}
	drv, resolvedDriver, err := m.driverProvider(driverName)
	if err != nil || drv == nil {
		res.Method = "failed"
		res.ErrorMessage = fmt.Sprintf("获取接收网盘驱动失败: %v", err)
		record("failed", "rapid", "", res.ErrorMessage)
		return res
	}

	cleanReceiveDir := path.Clean("/" + strings.TrimSpace(receiveDir))
	dirCacheKey := resolvedDriver + "\x00" + cleanReceiveDir
	var targetDir *vfs.File
	if batchCache != nil {
		targetDir = batchCache.dirs[dirCacheKey]
	}
	if targetDir == nil && m.recvCache != nil {
		if cachedDir, ok := m.recvCache.GetDir(dirCacheKey); ok {
			targetDir = cachedDir
		}
	}
	if targetDir == nil {
		targetDir, err = ensureRemoteDir(ctx, drv, receiveDir)
		if err != nil {
			res.Method = "failed"
			res.ErrorMessage = fmt.Sprintf("准备接收目录失败: %v", err)
			record("failed", "rapid", "", res.ErrorMessage)
			return res
		}
		if batchCache != nil && targetDir != nil {
			batchCache.dirs[dirCacheKey] = targetDir
		}
		if m.recvCache != nil && targetDir != nil {
			m.recvCache.SetDir(dirCacheKey, targetDir)
		}
	}

	// Idempotency check: skip if identical SHA1 already exists in target directory.
	// Reuse the target directory's SHA1 index across batch items and short-lived consecutive single receives.
	listCacheKey := resolvedDriver + "\x00" + targetDir.ID
	var shaMap map[string]string
	var hasSHAMap bool
	if batchCache != nil {
		shaMap, hasSHAMap = batchCache.existing[listCacheKey]
	}
	if !hasSHAMap && m.recvCache != nil {
		if existingID, found, cached := m.recvCache.LookupSHA1(listCacheKey, shaNorm); cached {
			if found {
				res.OK = true
				res.Existed = true
				res.Method = "existed"
				res.FileID = existingID
				record("skipped", "rapid", "", "目标目录已存在同 SHA1 文件")
				return res
			}
			hasSHAMap = true
		}
	}
	if !hasSHAMap {
		if children, listErr := drv.ListFiles(ctx, targetDir.ID); listErr == nil {
			shaMap = make(map[string]string, len(children))
			for _, ch := range children {
				if !ch.IsDir() {
					if s := strings.ToUpper(strings.TrimSpace(ch.Sha1)); s != "" {
						shaMap[s] = ch.ID
					}
				}
			}
			if batchCache != nil {
				batchCache.existing[listCacheKey] = shaMap
			}
			if m.recvCache != nil {
				m.recvCache.SetSHA1Map(listCacheKey, shaMap)
			}
		}
	}
	if shaMap != nil {
		if existingID, found := shaMap[shaNorm]; found {
			res.OK = true
			res.Existed = true
			res.Method = "existed"
			res.FileID = existingID
			record("skipped", "rapid", "", "目标目录已存在同 SHA1 文件")
			return res
		}
	}

	markCachedSHA1 := func(fileID string) {
		if batchCache != nil {
			mMap := batchCache.existing[listCacheKey]
			if mMap == nil {
				mMap = make(map[string]string)
				batchCache.existing[listCacheKey] = mMap
			}
			mMap[shaNorm] = fileID
		}
	}

	// Step 1: First rapid upload attempt without sign_key/sign_val.
	created, err := drv.RapidUploadBySHA1(ctx, targetDir.ID, fileName, req.FileSize, shaNorm, "", "")
	if err == nil && created != nil {
		res.OK = true
		res.Method = "rapid"
		res.FileID = created.ID
		markCachedSHA1(created.ID)
		record("success", "rapid", "direct", "")
		if cfg.AutoPipeline && !req.SkipAutoPipeline && m.pipelineHook != nil {
			m.pipelineHook(ctx, resolvedDriver, receiveDir, fileName, req)
		}
		return res
	}

	// Step 2: Handle 115 status=7 Range challenge via HexPool Gateway.
	// Serialize and pace outbound challenges (default 10s between requests) to stay comfortably
	// below peer assist QPS limits and automatically back off and retry on RATE_LIMITED.
	var rangeErr *vfs.RapidUploadRangeRequiredError
	if errors.As(err, &rangeErr) && rangeErr.SignKey != "" && rangeErr.SignCheck != "" {
		chResp, gwErr := m.requestChallengeWithPacingAndRetry(ctx, shaNorm, rangeErr.SignCheck, fileName)
		if gwErr == nil && chResp != nil {
			if chResp.OK && chResp.SignVal != "" {
				created, err = drv.RapidUploadBySHA1(ctx, targetDir.ID, fileName, req.FileSize, shaNorm, rangeErr.SignKey, chResp.SignVal)
				if err == nil && created != nil {
					res.OK = true
					res.Method = "rapid"
					res.FileID = created.ID
					res.HolderAlias = chResp.HolderNodeAlias
					markCachedSHA1(created.ID)
					record("success", "rapid", chResp.HolderNodeAlias, "")
					if cfg.AutoPipeline && !req.SkipAutoPipeline && m.pipelineHook != nil {
						m.pipelineHook(ctx, resolvedDriver, receiveDir, fileName, req)
					}
					return res
				}
			} else {
				res.ErrorCode = chResp.ErrorCode
				res.ErrorMessage = firstNonEmpty(chResp.ErrorMsg, chResp.ErrorCode)
			}
		} else if gwErr != nil {
			res.ErrorCode = hexpoolproto.ErrCodeInternal
			res.ErrorMessage = gwErr.Error()
		}
	} else if err != nil {
		res.ErrorMessage = err.Error()
	}

	res.OK = false
	res.Method = "failed"
	if res.ErrorMessage == "" && err != nil {
		res.ErrorMessage = err.Error()
	}
	res.ErrorMessage = FormatUserError(res.ErrorCode, res.ErrorMessage)
	record("failed", "rapid", "", res.ErrorMessage)
	return res
}

func (m *Manager) rateLimitBackoffDuration(attempt int) time.Duration {
	base := m.rateLimitBaseBackoff
	if base <= 0 {
		base = defaultRateLimitBaseBackoff
	}
	step := 1500 * time.Millisecond
	if half := base / 2; half < step {
		step = half
	}
	if attempt <= 1 {
		return base
	}
	return base + time.Duration(attempt-1)*step
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *Manager) requestChallengeWithPacingAndRetry(
	ctx context.Context,
	shaNorm, signCheck, fileName string,
) (*hexpoolproto.ChallengeResponse, error) {
	if m.challengeGate != nil {
		select {
		case m.challengeGate <- struct{}{}:
			defer func() { <-m.challengeGate }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	maxRetries := m.rateLimitMaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	var lastResp *hexpoolproto.ChallengeResponse
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt == 0 {
			if !m.nextChallengeAt.IsZero() {
				if wait := time.Until(m.nextChallengeAt); wait > 0 {
					if err := sleepWithContext(ctx, wait); err != nil {
						return nil, err
					}
				}
			}
		} else {
			backoff := m.rateLimitBackoffDuration(attempt)
			if m.logger != nil {
				m.logger.Infof("[HexPool] 协助节点限流 (RATE_LIMITED)，%v 后第 %d/%d 次重试: %s",
					backoff.Round(100*time.Millisecond), attempt, maxRetries, fileName)
			}
			if err := sleepWithContext(ctx, backoff); err != nil {
				return nil, err
			}
		}

		buf := make([]byte, 8)
		_, _ = rand.Read(buf)
		chResp, gwErr := m.GatewayClient().RequestChallenge(ctx, hexpoolproto.ChallengeRequest{
			RequestID: "req_" + hex.EncodeToString(buf),
			SHA1:      shaNorm,
			SignCheck: signCheck,
		})

		if gwErr == nil && chResp != nil &&
			(chResp.OK ||
				(chResp.ErrorCode == hexpoolproto.ErrCodeRateLimited && !IsQuotaExhaustedRateLimit(chResp.ErrorCode, chResp.ErrorMsg)) ||
				chResp.ErrorCode == hexpoolproto.ErrCodeChallengeTimeout) {
			if m.challengePace > 0 {
				m.nextChallengeAt = time.Now().Add(m.challengePace)
			}
		}

		if gwErr != nil {
			return nil, gwErr
		}
		lastResp = chResp
		if chResp == nil || chResp.OK || chResp.ErrorCode != hexpoolproto.ErrCodeRateLimited {
			return chResp, nil
		}
		if IsQuotaExhaustedRateLimit(chResp.ErrorCode, chResp.ErrorMsg) {
			if m.logger != nil {
				m.logger.Infof("[HexPool] 对方协助节点配额已用完，跳过短重试: %s (%s)", fileName, chResp.ErrorMsg)
			}
			return chResp, nil
		}
	}
	return lastResp, nil
}

type dirOnlyResolver interface {
	GetDirByPath(ctx context.Context, path string) (*vfs.File, error)
}

func resolveDirOnly(ctx context.Context, drv RapidDriver, remotePath string) (*vfs.File, error) {
	if resolver, ok := drv.(dirOnlyResolver); ok {
		return resolver.GetDirByPath(ctx, remotePath)
	}
	return drv.GetFileByPathFresh(ctx, remotePath)
}

func ensureRemoteDir(ctx context.Context, drv RapidDriver, remotePath string) (*vfs.File, error) {
	cleaned := path.Clean("/" + strings.TrimSpace(remotePath))
	if f, err := resolveDirOnly(ctx, drv, cleaned); err == nil && f != nil && f.IsDir() {
		return f, nil
	}
	if cleaned == "/" {
		return &vfs.File{ID: "0", Name: "/", IsDirFlag: 1}, nil
	}
	parts := strings.Split(strings.Trim(cleaned, "/"), "/")
	curID := "0"
	curPath := ""
	var curDir *vfs.File
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		curPath += "/" + seg
		if existing, err := resolveDirOnly(ctx, drv, curPath); err == nil && existing != nil && existing.IsDir() {
			curID = existing.ID
			curDir = existing
			continue
		}
		created, err := drv.MakeDir(ctx, curID, seg)
		if err != nil {
			return nil, err
		}
		curID = created.ID
		curDir = created
	}
	if curDir == nil {
		return nil, fmt.Errorf("failed to resolve directory %s", cleaned)
	}
	return curDir, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
