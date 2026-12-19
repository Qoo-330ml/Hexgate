package pluginhost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// Options configures a plugin Manager lifecycle and discovery paths.
type Options struct {
	PluginDirs  []string
	RunDir      string
	StateDir    string
	SocketsFile string
	Logger      func(format string, args ...any)
}

type managedProcess struct {
	pluginID   string
	binaryPath string
	socketPath string
	bootID     string
	adopted    bool
	lastCheck  time.Time
	cmd        *exec.Cmd
	stdinPipe  io.WriteCloser
	logFile    *os.File
	client     *vfsplugin.Client
	manifest   vfsplugin.Manifest
	doneCh     chan struct{}
}

type cachedExternalClient struct {
	socketPath  string
	bootID      string
	client      *vfsplugin.Client
	lastCheck   time.Time
	manifest    vfsplugin.Manifest
	hasManifest bool
}

// Manager discovers, launches, monitors, and connects to external Go VFS plugin processes.
type Manager struct {
	mu          sync.Mutex
	pluginDirs  []string
	runDir      string
	stateDir    string
	socketsFile string
	logf        func(format string, args ...any)
	procs       map[string]*managedProcess
	external    map[string]string
	extClients  map[string]*cachedExternalClient
	startLocks  map[string]*sync.Mutex
	drivers     map[string]*registeredDriver
	sources     map[string]*registeredSource
	downloaders map[string]*registeredDownloader
	buildMu     sync.Mutex

	socketsCacheMu   sync.Mutex
	socketsCachePath string
	socketsCacheMod  time.Time
	socketsCacheSize int64
	socketsCacheAt   time.Time
	socketsCacheData map[string]string
}

var (
	defaultOnce sync.Once
	defaultMgr  *Manager
)

// Default returns the process-wide shared plugin manager.
func Default() *Manager {
	defaultOnce.Do(func() {
		defaultMgr = NewManager(defaultOptions())
	})
	return defaultMgr
}

func defaultOptions() Options {
	var dirs []string
	if envDir := strings.TrimSpace(os.Getenv("HEXGATE_PLUGIN_DIR")); envDir != "" {
		dirs = append(dirs, filepath.SplitList(envDir)...)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		dirs = append(dirs,
			filepath.Join(exeDir, "plugins", "drivers"),
			filepath.Join(exeDir, "plugins", "sources"),
			filepath.Join(exeDir, "plugins", "downloaders"),
			filepath.Join(exeDir, "drivers"),
			filepath.Join(exeDir, "sources"),
			filepath.Join(exeDir, "downloaders"),
		)
	}
	dirs = append(dirs,
		filepath.Join("plugins", "drivers"),
		filepath.Join("plugins", "sources"),
		filepath.Join("plugins", "downloaders"),
		filepath.Join("data", "plugins", "drivers"),
		filepath.Join("data", "plugins", "sources"),
		filepath.Join("data", "plugins", "downloaders"),
	)

	runDir := strings.TrimSpace(os.Getenv("HEXGATE_PLUGIN_RUN_DIR"))
	socketsFile := strings.TrimSpace(os.Getenv("HEXGATE_PLUGIN_SOCKETS_FILE"))
	stateDir := strings.TrimSpace(os.Getenv("HEXGATE_PLUGIN_STATE_DIR"))
	if testing.Testing() {
		// Isolate per test binary PID so parallel `go test` packages never contend on UDS sockets.
		if runDir == "" {
			runDir = filepath.Join("/tmp", fmt.Sprintf("hg-sock-%d", os.Getpid()))
		}
		if socketsFile == "" {
			socketsFile = filepath.Join(runDir, "sockets.json")
		}
		if stateDir == "" {
			stateDir = filepath.Join(runDir, "state")
		}
	} else {
		cfgDir := "data"
		if cfgPath := strings.TrimSpace(os.Getenv("CONFIG_PATH")); cfgPath != "" {
			cfgDir = filepath.Dir(cfgPath)
		}
		if runDir == "" {
			runDir = filepath.Join(cfgDir, "run", "plugins")
		}
		if socketsFile == "" {
			socketsFile = filepath.Join(cfgDir, "run", "plugin_sockets.json")
		}
		if stateDir == "" {
			stateDir = filepath.Join(cfgDir, "plugins", "state")
		}
	}

	return Options{
		PluginDirs:  dirs,
		RunDir:      runDir,
		StateDir:    stateDir,
		SocketsFile: socketsFile,
	}
}

// NewManager constructs a plugin Manager with explicit options.
func NewManager(opts Options) *Manager {
	if opts.RunDir == "" {
		opts.RunDir = filepath.Join("/tmp", fmt.Sprintf("hg-sock-%d", os.Getpid()))
	}
	if opts.SocketsFile == "" {
		opts.SocketsFile = filepath.Join(opts.RunDir, "sockets.json")
	}
	if opts.StateDir == "" {
		opts.StateDir = filepath.Join(opts.RunDir, "state")
	}
	logf := opts.Logger
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Manager{
		pluginDirs:  opts.PluginDirs,
		runDir:      opts.RunDir,
		stateDir:    opts.StateDir,
		socketsFile: opts.SocketsFile,
		logf:        logf,
		procs:       make(map[string]*managedProcess),
		external:    make(map[string]string),
		extClients:  make(map[string]*cachedExternalClient),
		startLocks:  make(map[string]*sync.Mutex),
		drivers:     make(map[string]*registeredDriver),
		sources:     make(map[string]*registeredSource),
		downloaders: make(map[string]*registeredDownloader),
	}
}

func (m *Manager) startLockFor(id string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startLocks == nil {
		m.startLocks = make(map[string]*sync.Mutex)
	}
	lk, ok := m.startLocks[id]
	if !ok {
		lk = &sync.Mutex{}
		m.startLocks[id] = lk
	}
	return lk
}

// Configure updates runtime directories/logger on an existing Manager (used during server startup).
func (m *Manager) Configure(opts Options) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(opts.PluginDirs) > 0 {
		m.pluginDirs = opts.PluginDirs
	}
	if strings.TrimSpace(opts.RunDir) != "" {
		m.runDir = opts.RunDir
	}
	if strings.TrimSpace(opts.StateDir) != "" {
		m.stateDir = opts.StateDir
	}
	if strings.TrimSpace(opts.SocketsFile) != "" {
		m.socketsFile = opts.SocketsFile
		m.socketsCacheMu.Lock()
		m.socketsCachePath = ""
		m.socketsCacheAt = time.Time{}
		m.socketsCacheData = nil
		m.socketsCacheMu.Unlock()
	}
	if opts.Logger != nil {
		m.logf = opts.Logger
	}
}

// NormalizePluginType canonicalizes plugin type identifiers.
func NormalizePluginType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "openlist":
		return string(vfsplugin.KindOpenList)
	case "webdav":
		return string(vfsplugin.KindWebDAV)
	case "115":
		return string(vfsplugin.Kind115)
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// RegisterSocket associates a plugin type with an already-running Unix domain socket (for tests/remote dev).
func (m *Manager) RegisterSocket(pluginType, socketPath string) {
	id := NormalizePluginType(pluginType)
	if id == "" || strings.TrimSpace(socketPath) == "" {
		return
	}
	m.mu.Lock()
	old := m.extClients[id]
	delete(m.extClients, id)
	m.external[id] = socketPath
	m.mu.Unlock()
	if old != nil && old.client != nil {
		old.client.CloseIdleConnections()
	}
}

// InvalidateClient drops cached UDS client/process references for pluginType after a transport failure.
func (m *Manager) InvalidateClient(pluginType string, failed *vfsplugin.Client) {
	id := NormalizePluginType(pluginType)
	if id == "" {
		return
	}
	var toClose []*vfsplugin.Client
	m.mu.Lock()
	if ext := m.extClients[id]; ext != nil && (failed == nil || ext.client == failed) {
		delete(m.extClients, id)
		if ext.client != nil {
			toClose = append(toClose, ext.client)
		}
	}
	if proc := m.procs[id]; proc != nil && (failed == nil || proc.client == failed) {
		if proc.adopted || !isProcessAlive(proc.doneCh) {
			delete(m.procs, id)
			if proc.client != nil {
				toClose = append(toClose, proc.client)
			}
		}
	}
	m.mu.Unlock()
	m.socketsCacheMu.Lock()
	m.socketsCacheAt = time.Time{}
	m.socketsCacheMu.Unlock()
	for _, c := range toClose {
		c.CloseIdleConnections()
	}
}

// StartAll scans configured plugin directories and launches every hexgate-driver-* executable found.
func (m *Manager) StartAll(ctx context.Context) error {
	bins := m.discoverBinaries()
	var firstErr error
	for id, binPath := range bins {
		if _, err := m.ensureBinaryStarted(ctx, id, binPath); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// StopAll terminates all child plugin processes started by this Manager and cleans runtime sockets.
func (m *Manager) StopAll() {
	m.CloseAllDrivers()

	m.mu.Lock()
	procs := make([]*managedProcess, 0, len(m.procs))
	for _, p := range m.procs {
		procs = append(procs, p)
	}
	m.procs = make(map[string]*managedProcess)
	extClients := make([]*cachedExternalClient, 0, len(m.extClients))
	for _, ec := range m.extClients {
		extClients = append(extClients, ec)
	}
	m.extClients = make(map[string]*cachedExternalClient)
	_ = m.writeSocketsFileLocked(nil)
	m.mu.Unlock()

	for _, ec := range extClients {
		if ec != nil && ec.client != nil {
			ec.client.CloseIdleConnections()
		}
	}

	for _, p := range procs {
		if p.client != nil {
			p.client.CloseIdleConnections()
		}
		if p.stdinPipe != nil {
			_ = p.stdinPipe.Close()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.doneCh:
			case <-time.After(3 * time.Second):
				_ = p.cmd.Process.Kill()
				<-p.doneCh
			}
		}
		if p.logFile != nil {
			_ = p.logFile.Close()
		}
		// Only remove sockets owned by child processes spawned by this Manager.
		if !p.adopted && p.cmd != nil && p.socketPath != "" {
			_ = os.Remove(p.socketPath)
		}
	}
}

const externalClientHealthTTL = 5 * time.Second

// EnsureClient returns a ready UDS Client for the given storage/plugin type.
func (m *Manager) EnsureClient(ctx context.Context, pluginType string) (*vfsplugin.Client, error) {
	client, _, err := m.EnsureClientWithBootID(ctx, pluginType)
	return client, err
}

// EnsureClientWithBootID returns a ready UDS Client along with the server's BootID so callers
// can reliably detect plugin restarts even when the Unix socket path is unchanged.
func (m *Manager) EnsureClientWithBootID(ctx context.Context, pluginType string) (*vfsplugin.Client, string, error) {
	id := NormalizePluginType(pluginType)
	if id == "" {
		return nil, "", fmt.Errorf("网盘插件类型不能为空")
	}

	m.mu.Lock()
	extSock := strings.TrimSpace(m.external[id])
	cachedExt := m.extClients[id]
	var cachedExtLastCheck time.Time
	var cachedExtBootID string
	var cachedExtClient *vfsplugin.Client
	if cachedExt != nil {
		cachedExtLastCheck = cachedExt.lastCheck
		cachedExtBootID = cachedExt.bootID
		cachedExtClient = cachedExt.client
	}
	proc := m.procs[id]
	var procBootID string
	var procLastCheck time.Time
	if proc != nil {
		procBootID = proc.bootID
		procLastCheck = proc.lastCheck
	}
	m.mu.Unlock()

	if extSock != "" {
		if c, bootID, err := m.ensureCachedExternalClient(ctx, id, extSock, cachedExt); err == nil {
			return c, bootID, nil
		}
		return nil, "", fmt.Errorf("外部插件连接失败 [%s]: %s", id, extSock)
	}

	if proc != nil && proc.client != nil {
		if !proc.adopted && isProcessAlive(proc.doneCh) {
			return proc.client, procBootID, nil
		}
		if proc.adopted {
			if time.Since(procLastCheck) < externalClientHealthTTL {
				return proc.client, procBootID, nil
			}
			lk := m.startLockFor("adopted:" + id)
			lk.Lock()
			m.mu.Lock()
			cur := m.procs[id]
			if cur != nil && cur.adopted && cur.client != nil && time.Since(cur.lastCheck) < externalClientHealthTTL {
				c := cur.client
				b := cur.bootID
				m.mu.Unlock()
				lk.Unlock()
				return c, b, nil
			}
			m.mu.Unlock()
			if cur == proc {
				probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				h, err := proc.client.Health(probeCtx)
				cancel()
				if err == nil && h != nil {
					bootID := h.BootID
					if bootID == "" {
						bootID = procBootID
					}
					m.mu.Lock()
					if curNow := m.procs[id]; curNow == proc {
						curNow.lastCheck = time.Now()
						if bootID != "" {
							curNow.bootID = bootID
						}
					}
					m.mu.Unlock()
					lk.Unlock()
					return proc.client, bootID, nil
				}
				m.InvalidateClient(id, proc.client)
			}
			lk.Unlock()
		}
	}

	// Fast path for Caddy / external host attaching via sockets.json:
	// reuse the healthy cached external client without re-reading sockets.json on every request.
	if cachedExtClient != nil && time.Since(cachedExtLastCheck) < externalClientHealthTTL {
		return cachedExtClient, cachedExtBootID, nil
	}

	// Check sockets.json (e.g. caddy attaching to plugins started by hexgate-server).
	if sock := m.lookupSocketFromFile(id); sock != "" {
		if c, bootID, err := m.ensureCachedExternalClient(ctx, id, sock, cachedExt); err == nil {
			return c, bootID, nil
		}
	}

	binPath := m.findBinary(id)
	if binPath == "" && testing.Testing() {
		var buildErr error
		binPath, buildErr = m.buildDevPluginForTest(id)
		if buildErr != nil {
			return nil, "", fmt.Errorf("构建测试网盘插件失败 [%s]: %w", id, buildErr)
		}
	}
	if binPath == "" {
		return nil, "", fmt.Errorf("未找到插件二进制: hexgate-{driver,source,downloader}-%s", id)
	}

	started, err := m.ensureBinaryStarted(ctx, id, binPath)
	if err != nil {
		return nil, "", err
	}
	return started.client, started.bootID, nil
}

func (m *Manager) ensureCachedExternalClient(ctx context.Context, id, sock string, cached *cachedExternalClient) (*vfsplugin.Client, string, error) {
	if cached != nil && cached.socketPath == sock && cached.client != nil {
		m.mu.Lock()
		lastCheck := cached.lastCheck
		cachedBootID := cached.bootID
		m.mu.Unlock()
		if time.Since(lastCheck) < externalClientHealthTTL {
			return cached.client, cachedBootID, nil
		}
	}

	lk := m.startLockFor("ext:" + id)
	lk.Lock()
	defer lk.Unlock()

	m.mu.Lock()
	cur := m.extClients[id]
	if cur != nil && cur.socketPath == sock && cur.client != nil && time.Since(cur.lastCheck) < externalClientHealthTTL {
		client := cur.client
		bootID := cur.bootID
		m.mu.Unlock()
		return client, bootID, nil
	}
	m.mu.Unlock()

	// Singleflight health probe on the existing client before tearing it down.
	if cur != nil && cur.socketPath == sock && cur.client != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		h, err := cur.client.Health(probeCtx)
		cancel()
		if err == nil && h != nil {
			bootID := h.BootID
			if bootID == "" {
				bootID = sock
			}
			m.mu.Lock()
			if curNow := m.extClients[id]; curNow == cur {
				curNow.lastCheck = time.Now()
				curNow.bootID = bootID
			}
			m.mu.Unlock()
			return cur.client, bootID, nil
		}
		m.InvalidateClient(id, cur.client)
	}

	client := vfsplugin.NewClient(sock)
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	h, err := client.Health(probeCtx)
	cancel()
	if err != nil || h == nil {
		client.CloseIdleConnections()
		if err == nil {
			err = fmt.Errorf("empty health response")
		}
		return nil, "", err
	}
	bootID := h.BootID
	if bootID == "" {
		bootID = sock
	}

	m.mu.Lock()
	prev := m.extClients[id]
	m.extClients[id] = &cachedExternalClient{
		socketPath: sock,
		bootID:     bootID,
		client:     client,
		lastCheck:  time.Now(),
	}
	m.mu.Unlock()
	if prev != nil && prev.client != nil && prev.client != client {
		prev.client.CloseIdleConnections()
	}
	return client, bootID, nil
}

// PluginDescriptor describes a discovered or running VFS driver plugin and its manifest.
type PluginDescriptor struct {
	ID         string             `json:"id"`
	Running    bool               `json:"running"`
	SocketPath string             `json:"socket_path,omitempty"`
	BinaryPath string             `json:"binary_path,omitempty"`
	Manifest   vfsplugin.Manifest `json:"manifest"`
	Error      string             `json:"error,omitempty"`
}

// ListLoadedManifests returns manifests for currently active plugins.
func (m *Manager) ListLoadedManifests() []vfsplugin.Manifest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]vfsplugin.Manifest, 0, len(m.procs))
	for _, p := range m.procs {
		out = append(out, p.manifest)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// getOrFetchManifest returns the cached Manifest for an active managed/external plugin
// when the client pointer matches, avoiding redundant UDS RPCs on hot paths.
func (m *Manager) getOrFetchManifest(ctx context.Context, id string, client *vfsplugin.Client) (*vfsplugin.Manifest, error) {
	id = NormalizePluginType(id)
	m.mu.Lock()
	if proc := m.procs[id]; proc != nil && proc.client == client && proc.manifest.ID != "" {
		cp := proc.manifest
		m.mu.Unlock()
		return &cp, nil
	}
	if ext := m.extClients[id]; ext != nil && ext.client == client && ext.hasManifest && ext.manifest.ID != "" {
		cp := ext.manifest
		m.mu.Unlock()
		return &cp, nil
	}
	m.mu.Unlock()

	manifest, err := client.Manifest(ctx)
	if err != nil {
		return nil, err
	}
	if manifest != nil && manifest.ID != "" {
		m.mu.Lock()
		if proc := m.procs[id]; proc != nil && proc.client == client {
			proc.manifest = *manifest
		}
		if ext := m.extClients[id]; ext != nil && ext.client == client {
			ext.manifest = *manifest
			ext.hasManifest = true
		}
		m.mu.Unlock()
	}
	return manifest, nil
}

// DiscoverPlugins inspects all configured binaries, running processes, and external sockets,
// starting discovered binaries on demand to collect live Manifest metadata.
func (m *Manager) DiscoverPlugins(ctx context.Context) []PluginDescriptor {
	bins := m.discoverBinaries()

	m.mu.Lock()
	idsMap := make(map[string]struct{}, len(bins)+len(m.procs)+len(m.external))
	extSockets := make(map[string]string, len(m.external))
	for id := range bins {
		idsMap[id] = struct{}{}
	}
	for id := range m.procs {
		idsMap[id] = struct{}{}
	}
	for id, sock := range m.external {
		idsMap[id] = struct{}{}
		extSockets[id] = sock
	}
	m.mu.Unlock()

	ids := make([]string, 0, len(idsMap))
	for id := range idsMap {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]PluginDescriptor, len(ids))
	if len(ids) == 0 {
		return out
	}

	const maxWorkers = 6
	workers := len(ids)
	if workers > maxWorkers {
		workers = maxWorkers
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup

	for i, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, pluginID string) {
			defer wg.Done()
			defer func() { <-sem }()

			desc := PluginDescriptor{
				ID:         pluginID,
				BinaryPath: bins[pluginID],
				Manifest:   vfsplugin.Manifest{ID: pluginID, DisplayName: displayLabel(pluginID), APIVersion: vfsplugin.APIVersion},
			}
			client, err := m.EnsureClient(ctx, pluginID)
			if err != nil {
				desc.Error = err.Error()
				out[idx] = desc
				return
			}
			manifest, mErr := m.getOrFetchManifest(ctx, pluginID, client)
			if mErr != nil {
				desc.Error = mErr.Error()
				out[idx] = desc
				return
			}
			desc.Running = true
			desc.SocketPath = client.SocketPath()
			if extSock, ok := extSockets[pluginID]; ok && desc.SocketPath == "" {
				desc.SocketPath = extSock
			}
			desc.Manifest = manifestVal(manifest)
			out[idx] = desc
		}(i, id)
	}
	wg.Wait()
	return out
}

// TestEphemeralInstance tests an unsaved or edited instance config without leaving residual state in the plugin.
func (m *Manager) TestEphemeralInstance(ctx context.Context, cfg vfsplugin.InstanceConfig) (int, vfsplugin.Manifest, error) {
	pluginType := NormalizePluginType(cfg.Type)
	if pluginType == "" {
		return 0, vfsplugin.Manifest{}, fmt.Errorf("网盘插件类型不能为空")
	}
	client, err := m.EnsureClient(ctx, pluginType)
	if err != nil {
		return 0, vfsplugin.Manifest{}, err
	}
	manifest, _ := m.getOrFetchManifest(ctx, pluginType, client)

	testCfg := cfg
	testCfg.Type = pluginType
	testCfg.ID = fmt.Sprintf("__probe__-%d", time.Now().UnixNano())
	if err := client.UpsertInstance(ctx, testCfg); err != nil {
		return 0, manifestVal(manifest), err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = client.DeleteInstance(cleanCtx, testCfg.ID)
	}()

	if err := client.TestInstance(ctx, testCfg.ID); err != nil {
		return 0, manifestVal(manifest), err
	}
	mval := manifestVal(manifest)
	if mval.NormalizedCategory() == vfsplugin.CategorySource {
		if mval.HasCapability(vfsplugin.CapSourceDiagnose) {
			diag, dErr := client.DiagnoseSource(ctx, testCfg.ID)
			if dErr != nil {
				return 0, mval, dErr
			}
			if diag != nil {
				if !diag.OK {
					return 0, mval, fmt.Errorf("%s", diag.Message)
				}
				return diag.SampleCount, mval, nil
			}
		}
		return 0, mval, nil
	}
	if mval.NormalizedCategory() == vfsplugin.CategoryDownloader {
		status, sErr := client.GetDownloaderStatus(ctx, testCfg.ID)
		if sErr != nil {
			return 0, mval, sErr
		}
		if status != nil && !status.OK {
			return 0, mval, fmt.Errorf("%s", status.Message)
		}
		return 0, mval, nil
	}
	if mval.NormalizedCategory() != vfsplugin.CategoryStorage {
		return 0, mval, nil
	}
	entries, listErr := client.List(ctx, testCfg.ID, "/")
	if listErr != nil {
		return 0, mval, listErr
	}
	return len(entries), mval, nil
}

// WithEphemeralDownloaderClient registers a temporary downloader plugin instance, runs fn,
// and always cleans up the ephemeral instance afterwards.
func (m *Manager) WithEphemeralDownloaderClient(ctx context.Context, cfg vfsplugin.InstanceConfig, fn func(client *vfsplugin.Client, instanceID string) error) error {
	pluginType := NormalizePluginType(cfg.Type)
	if pluginType == "" {
		return fmt.Errorf("下载器插件类型不能为空")
	}
	client, err := m.EnsureClient(ctx, pluginType)
	if err != nil {
		return err
	}
	tmpCfg := cfg
	tmpCfg.Type = pluginType
	tmpCfg.ID = fmt.Sprintf("__detect__-%d", time.Now().UnixNano())
	if err := client.UpsertInstance(ctx, tmpCfg); err != nil {
		return err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = client.DeleteInstance(cleanCtx, tmpCfg.ID)
	}()
	return fn(client, tmpCfg.ID)
}

func (m *Manager) ensureBinaryStarted(ctx context.Context, id, binPath string) (*managedProcess, error) {
	startMu := m.startLockFor(id)
	startMu.Lock()
	defer startMu.Unlock()

	m.mu.Lock()
	if existing := m.procs[id]; existing != nil {
		if !existing.adopted && isProcessAlive(existing.doneCh) {
			m.mu.Unlock()
			return existing, nil
		}
		if existing.adopted && existing.client != nil {
			m.mu.Unlock()
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			h, err := existing.client.Health(probeCtx)
			cancel()
			if err == nil && h != nil {
				m.mu.Lock()
				if cur := m.procs[id]; cur == existing {
					cur.lastCheck = time.Now()
					if h.BootID != "" {
						cur.bootID = h.BootID
					}
				}
				m.mu.Unlock()
				return existing, nil
			}
			m.InvalidateClient(id, existing.client)
			m.mu.Lock()
		}
	}
	runDir := m.runDir
	stateDir := filepath.Join(m.stateDir, id)
	m.mu.Unlock()

	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建插件运行时目录失败: %w", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建插件状态目录失败: %w", err)
	}

	sockPath := filepath.Join(runDir, fmt.Sprintf("%s.sock", id))
	// Check if an existing process already serves sockPath cleanly (e.g. surviving supervisor restart).
	existingClient := vfsplugin.NewClient(sockPath)
	probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
	h, probeErr := existingClient.Health(probeCtx)
	probeCancel()
	if probeErr == nil && h != nil && strings.EqualFold(h.PluginID, id) {
		manifest, _ := existingClient.Manifest(ctx)
		bootID := h.BootID
		if bootID == "" {
			bootID = sockPath
		}
		proc := &managedProcess{
			pluginID:   id,
			binaryPath: binPath,
			socketPath: sockPath,
			bootID:     bootID,
			adopted:    true,
			lastCheck:  time.Now(),
			client:     existingClient,
			manifest:   manifestVal(manifest),
		}
		m.mu.Lock()
		m.procs[id] = proc
		_ = m.writeSocketsFileLocked(m.snapshotSocketsLocked())
		m.mu.Unlock()
		return proc, nil
	}
	existingClient.CloseIdleConnections()
	_ = os.Remove(sockPath)

	args := []string{"-socket", sockPath, "-state-dir", stateDir, "-watch-stdin"}
	cmd := exec.Command(binPath, args...)
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%s", vfsplugin.PluginMagicEnv, vfsplugin.PluginMagicValue))

	var stdinPipe io.WriteCloser
	var logFile *os.File
	if pipe, err := cmd.StdinPipe(); err == nil {
		stdinPipe = pipe
	}
	if testing.Testing() {
		// Prevent test subprocesses from holding `go test` stdout/stderr pipes open after exit.
		if lf, err := os.OpenFile(filepath.Join(stateDir, "plugin.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			logFile = lf
			cmd.Stdout = lf
			cmd.Stderr = lf
		} else {
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
		}
	} else {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, fmt.Errorf("启动插件 %s 失败: %w", binPath, err)
	}

	doneCh := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		if logFile != nil {
			_ = logFile.Close()
		}
		close(doneCh)
	}()

	client := vfsplugin.NewClient(sockPath)
	health, err := waitPluginReady(ctx, client, doneCh)
	if err != nil {
		client.CloseIdleConnections()
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-doneCh
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("插件 %s 就绪检查失败: %w", id, err)
	}

	manifest, err := client.Manifest(ctx)
	if err != nil {
		client.CloseIdleConnections()
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-doneCh
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("读取插件 %s Manifest 失败: %w", id, err)
	}

	bootID := ""
	if health != nil {
		bootID = health.BootID
	}
	if bootID == "" {
		bootID = fmt.Sprintf("%s@%d", sockPath, time.Now().UnixNano())
	}

	proc := &managedProcess{
		pluginID:   id,
		binaryPath: binPath,
		socketPath: sockPath,
		bootID:     bootID,
		lastCheck:  time.Now(),
		cmd:        cmd,
		stdinPipe:  stdinPipe,
		logFile:    logFile,
		client:     client,
		manifest:   manifestVal(manifest),
		doneCh:     doneCh,
	}

	m.mu.Lock()
	prev := m.procs[id]
	m.procs[id] = proc
	_ = m.writeSocketsFileLocked(m.snapshotSocketsLocked())
	m.mu.Unlock()
	if prev != nil && prev.client != nil && prev.client != client {
		prev.client.CloseIdleConnections()
	}

	m.logf("外部插件「%s」已就绪（v%s，套接字 %s）", proc.manifest.ID, proc.manifest.Version, sockPath)
	return proc, nil
}

func waitPluginReady(ctx context.Context, client *vfsplugin.Client, doneCh <-chan struct{}) (*vfsplugin.HealthResponse, error) {
	deadline := time.Now().Add(8 * time.Second)
	for {
		select {
		case <-doneCh:
			return nil, fmt.Errorf("插件进程已提前退出")
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		pingCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		h, err := client.Health(pingCtx)
		cancel()
		if err == nil {
			return h, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("超时未响应 health: %w", err)
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func manifestVal(m *vfsplugin.Manifest) vfsplugin.Manifest {
	if m == nil {
		return vfsplugin.Manifest{}
	}
	return *m
}

func isProcessAlive(doneCh <-chan struct{}) bool {
	if doneCh == nil {
		return true
	}
	select {
	case <-doneCh:
		return false
	default:
		return true
	}
}

var pluginBinaryPrefixes = []string{
	"hexgate-driver-",
	"hexgate-source-",
	"hexgate-downloader-",
}

func (m *Manager) discoverBinaries() map[string]string {
	m.mu.Lock()
	dirs := append([]string(nil), m.pluginDirs...)
	m.mu.Unlock()

	found := make(map[string]string)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			var id string
			for _, prefix := range pluginBinaryPrefixes {
				if strings.HasPrefix(name, prefix) {
					id = strings.TrimPrefix(name, prefix)
					break
				}
			}
			if id == "" || found[id] != "" {
				continue
			}
			full := filepath.Join(dir, name)
			if info, statErr := os.Stat(full); statErr == nil && info.Mode()&0o111 != 0 {
				found[id] = full
			}
		}
	}
	return found
}

func (m *Manager) findBinary(pluginID string) string {
	m.mu.Lock()
	dirs := append([]string(nil), m.pluginDirs...)
	m.mu.Unlock()

	for _, dir := range dirs {
		for _, prefix := range pluginBinaryPrefixes {
			full := filepath.Join(dir, prefix+pluginID)
			if info, err := os.Stat(full); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return full
			}
		}
	}
	return ""
}

func (m *Manager) snapshotSocketsLocked() map[string]string {
	out := make(map[string]string, len(m.procs))
	for id, proc := range m.procs {
		if proc != nil && proc.socketPath != "" {
			out[id] = proc.socketPath
		}
	}
	return out
}

func (m *Manager) writeSocketsFileLocked(sockets map[string]string) error {
	if strings.TrimSpace(m.socketsFile) == "" {
		return nil
	}
	if len(sockets) == 0 {
		_ = os.Remove(m.socketsFile)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.socketsFile), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(sockets, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.socketsFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.socketsFile)
}

const socketsFileStatTTL = 1 * time.Second

func (m *Manager) lookupSocketFromFile(pluginID string) string {
	m.mu.Lock()
	file := m.socketsFile
	m.mu.Unlock()
	if strings.TrimSpace(file) == "" {
		return ""
	}

	now := time.Now()
	m.socketsCacheMu.Lock()
	if m.socketsCachePath == file && !m.socketsCacheAt.IsZero() && now.Sub(m.socketsCacheAt) < socketsFileStatTTL {
		sock := strings.TrimSpace(m.socketsCacheData[pluginID])
		m.socketsCacheMu.Unlock()
		return sock
	}
	prevMod := m.socketsCacheMod
	prevSize := m.socketsCacheSize
	samePath := m.socketsCachePath == file && m.socketsCacheData != nil
	m.socketsCacheMu.Unlock()

	info, err := os.Stat(file)
	if err != nil {
		m.socketsCacheMu.Lock()
		m.socketsCachePath = file
		m.socketsCacheMod = time.Time{}
		m.socketsCacheSize = 0
		m.socketsCacheData = nil
		m.socketsCacheAt = now
		m.socketsCacheMu.Unlock()
		return ""
	}
	if samePath && info.ModTime().Equal(prevMod) && info.Size() == prevSize {
		m.socketsCacheMu.Lock()
		m.socketsCacheAt = now
		sock := strings.TrimSpace(m.socketsCacheData[pluginID])
		m.socketsCacheMu.Unlock()
		return sock
	}

	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	var sockets map[string]string
	if err := json.Unmarshal(raw, &sockets); err != nil {
		return ""
	}
	m.socketsCacheMu.Lock()
	m.socketsCachePath = file
	m.socketsCacheMod = info.ModTime()
	m.socketsCacheSize = info.Size()
	m.socketsCacheData = sockets
	m.socketsCacheAt = now
	m.socketsCacheMu.Unlock()
	return strings.TrimSpace(sockets[pluginID])
}

func (m *Manager) buildDevPluginForTest(pluginID string) (string, error) {
	m.buildMu.Lock()
	defer m.buildMu.Unlock()

	driverDir, repoRoot, binPrefix := findRepoPluginDir(pluginID)
	if driverDir == "" {
		return "", fmt.Errorf("未找到测试插件源码目录 {drivers,sources,downloaders}/%s", pluginID)
	}

	outDir := filepath.Join(os.TempDir(), "hexgate-dev-plugins-v1")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	binPath := filepath.Join(outDir, binPrefix+pluginID)

	lockFile, err := os.OpenFile(binPath+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err == nil {
		defer lockFile.Close()
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX)
		defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	}

	sdkDir := filepath.Join(repoRoot, "pkg", "vfsplugin")
	if !needsDriverRebuild(binPath, driverDir, sdkDir) {
		return binPath, nil
	}

	tmpBin := fmt.Sprintf("%s.tmp.%d", binPath, os.Getpid())
	cmd := exec.Command("go", "build", "-o", tmpBin, ".")
	cmd.Dir = driverDir
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpBin)
		return "", fmt.Errorf("go build %s failed: %w\n%s", driverDir, err, string(out))
	}
	if err := os.Rename(tmpBin, binPath); err != nil {
		_ = os.Remove(tmpBin)
		return "", err
	}
	return binPath, nil
}

func needsDriverRebuild(binPath string, watchDirs ...string) bool {
	binInfo, err := os.Stat(binPath)
	if err != nil || binInfo.IsDir() || binInfo.Mode()&0o111 == 0 {
		return true
	}
	binMod := binInfo.ModTime()
	stale := false
	for _, dir := range watchDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			if info, err := d.Info(); err == nil && info.ModTime().After(binMod) {
				stale = true
			}
			return nil
		})
		if stale {
			return true
		}
	}
	return false
}

func findRepoPluginDir(pluginID string) (pluginDir, repoRoot, binPrefix string) {
	wd, err := os.Getwd()
	if err != nil {
		return "", "", ""
	}
	searchRoots := []struct {
		dir    string
		prefix string
	}{
		{"drivers", "hexgate-driver-"},
		{"sources", "hexgate-source-"},
		{"downloaders", "hexgate-downloader-"},
	}
	cur := wd
	for {
		for _, sr := range searchRoots {
			candidate := filepath.Join(cur, sr.dir, pluginID)
			if info, err := os.Stat(filepath.Join(candidate, "go.mod")); err == nil && !info.IsDir() {
				return candidate, cur, sr.prefix
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", ""
		}
		cur = parent
	}
}
