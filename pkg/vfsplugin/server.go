package vfsplugin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type managedInstance struct {
	cfg     InstanceConfig
	cfgHash string
	drv     Instance
}

// Server exposes a Plugin over HTTP/1.1 on a Unix Domain Socket.
type Server struct {
	plugin    Plugin
	bootID    string
	mu        sync.RWMutex
	instances map[string]*managedInstance
}

func generateBootID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 16)
}

func instanceConfigHash(cfg InstanceConfig) string {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// NewServer creates an HTTP handler backed by plugin.
func NewServer(plugin Plugin) *Server {
	return &Server{
		plugin:    plugin,
		bootID:    generateBootID(),
		instances: make(map[string]*managedInstance),
	}
}

// ServeCLI runs a standard driver plugin binary CLI and blocks until shutdown.
func ServeCLI(plugin Plugin) {
	socketPath := flag.String("socket", "", "Unix domain socket path")
	stateDir := flag.String("state-dir", "", "Plugin persistent state directory")
	allowStandalone := flag.Bool("allow-standalone", false, "Allow running without supervisor handshake env")
	watchStdin := flag.Bool("watch-stdin", false, "Shut down automatically when stdin closes")
	flag.Parse()

	if plugin == nil {
		fmt.Fprintln(os.Stderr, "plugin cannot be nil")
		os.Exit(2)
	}
	if !*allowStandalone && os.Getenv(PluginMagicEnv) != PluginMagicValue {
		fmt.Fprintf(os.Stderr, "refusing to start without %s=%s (pass -allow-standalone for manual debug)\n", PluginMagicEnv, PluginMagicValue)
		os.Exit(2)
	}
	sock := strings.TrimSpace(*socketPath)
	if sock == "" {
		fmt.Fprintln(os.Stderr, "-socket is required")
		os.Exit(2)
	}
	if dir := strings.TrimSpace(*stateDir); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "create state-dir failed: %v\n", err)
			os.Exit(1)
		}
		if s, ok := plugin.(interface{ SetStateDir(string) }); ok {
			s.SetStateDir(dir)
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if *watchStdin {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			cancel()
		}()
	}

	if err := ServeUDS(ctx, sock, plugin); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "plugin server error: %v\n", err)
		os.Exit(1)
	}
	if c, ok := plugin.(io.Closer); ok {
		_ = c.Close()
	}
}

// ServeUDS binds socketPath as a Unix Domain Socket server and serves until ctx is canceled.
func ServeUDS(ctx context.Context, socketPath string, plugin Plugin) error {
	ln, srv, err := StartUDS(socketPath, plugin)
	if err != nil {
		return err
	}
	defer func() {
		if s, ok := srv.Handler.(*Server); ok {
			s.CloseInstances()
		}
		_ = os.Remove(socketPath)
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = srv.Shutdown(shutCtx)
		srv.Close()
		err := <-errCh
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case err := <-errCh:
		return err
	}
}

// StartUDS creates and listens on socketPath immediately, returning the listener and http.Server.
func StartUDS(socketPath string, plugin Plugin) (net.Listener, *http.Server, error) {
	if plugin == nil {
		return nil, nil, fmt.Errorf("plugin cannot be nil")
	}
	cleanSock := filepath.Clean(socketPath)
	if err := os.MkdirAll(filepath.Dir(cleanSock), 0o755); err != nil {
		return nil, nil, fmt.Errorf("create socket dir: %w", err)
	}
	_ = os.Remove(cleanSock)

	ln, err := net.Listen("unix", cleanSock)
	if err != nil {
		return nil, nil, fmt.Errorf("listen unix %s: %w", cleanSock, err)
	}
	_ = os.Chmod(cleanSock, 0o600)

	srv := &http.Server{
		Handler:           NewServer(plugin),
		ReadHeaderTimeout: 15 * time.Second,
	}
	return ln, srv, nil
}

// CloseInstances closes any active instances implementing io.Closer.
func (s *Server) CloseInstances() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, inst := range s.instances {
		if c, ok := inst.drv.(io.Closer); ok {
			_ = c.Close()
		}
		delete(s.instances, id)
	}
}

// ServeHTTP dispatches plugin protocol requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/v1/health" && r.Method == http.MethodGet:
		s.handleHealth(w)
	case r.URL.Path == "/v1/manifest" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.plugin.Manifest())
	case r.URL.Path == "/v1/form-options" && r.Method == http.MethodPost:
		s.handleFormOptionsRoute(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/ui-assets/") && r.Method == http.MethodGet:
		s.handleUIAssetRoute(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/stream/"):
		s.handleStreamPoolRoute(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/auth/"):
		s.handleAuthRoute(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/actions/"):
		s.handlePluginActionRoute(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/instances/"):
		s.handleInstanceRoute(w, r)
	default:
		writeError(w, NewError(ErrCodeNotFound, "unknown endpoint: %s %s", r.Method, r.URL.Path))
	}
}

func (s *Server) handleHealth(w http.ResponseWriter) {
	s.mu.RLock()
	count := len(s.instances)
	s.mu.RUnlock()
	m := s.plugin.Manifest()
	writeJSON(w, http.StatusOK, HealthResponse{
		Status:     "ok",
		PluginID:   m.ID,
		APIVersion: APIVersion,
		BootID:     s.bootID,
		Instances:  count,
	})
}

func (s *Server) handleInstanceRoute(w http.ResponseWriter, r *http.Request) {
	escaped := r.URL.EscapedPath()
	rest := strings.TrimPrefix(escaped, "/v1/instances/")
	rawID, opPath, hasOp := strings.Cut(rest, "/")
	instanceID, err := neturl.PathUnescape(rawID)
	if err != nil || strings.TrimSpace(instanceID) == "" {
		writeError(w, NewError(ErrCodeBadRequest, "invalid instance id"))
		return
	}

	if !hasOp || opPath == "" {
		switch r.Method {
		case http.MethodPut:
			s.handleUpsertInstance(w, r, instanceID)
		case http.MethodDelete:
			s.handleDeleteInstance(w, instanceID)
		default:
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
		}
		return
	}

	inst, ok := s.getInstance(instanceID)
	if !ok {
		writeError(w, NewError(ErrCodeNotFound, "instance not configured: %s", instanceID))
		return
	}

	switch opPath {
	case "test":
		if r.Method != http.MethodPost {
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
			return
		}
		if err := inst.drv.LoginCheck(r.Context()); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "list":
		var req dirRefRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		entries, err := inst.drv.List(r.Context(), req.DirRef)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, entriesResponse{Entries: entries})

	case "stat-path":
		var req pathRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		entry, err := inst.drv.StatByPath(r.Context(), req.Path)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, entryResponse{Entry: entry})

	case "stat-id":
		var req dirRefRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		entry, err := inst.drv.StatByID(r.Context(), req.DirRef)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, entryResponse{Entry: entry})

	case "mkdir":
		var req makeDirRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		entry, err := inst.drv.MakeDir(r.Context(), req.ParentRef, req.DirName)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, entryResponse{Entry: entry})

	case "move":
		var req transferRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if err := inst.drv.Move(r.Context(), req.DstDirRef, req.Refs...); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "copy":
		var req transferRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if err := inst.drv.Copy(r.Context(), req.DstDirRef, req.Refs...); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "rename":
		var req renameRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if err := inst.drv.Rename(r.Context(), req.Ref, req.NewName); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "delete":
		var req deleteRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if err := inst.drv.Delete(r.Context(), req.Refs...); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "search":
		var req searchRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		searcher, ok := inst.drv.(Searcher)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "search capability not supported"))
			return
		}
		entries, err := searcher.Search(r.Context(), req.Keyword, req.DirRef)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, entriesResponse{Entries: entries})

	case "space":
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
			return
		}
		reporter, ok := inst.drv.(SpaceReporter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "space_info capability not supported"))
			return
		}
		info, err := reporter.GetSpaceInfo(r.Context())
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, info)

	case "stream/resolve":
		var req StreamRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		var (
			res        *StreamResolution
			resolveErr error
		)
		if resolver, ok := inst.drv.(StreamResolverWithContext); ok {
			res, resolveErr = resolver.ResolveStreamWithContext(r.Context(), req)
		} else {
			res, resolveErr = inst.drv.ResolveStream(r.Context(), req.Ref, req.UserAgent)
		}
		if resolveErr != nil {
			writeMappedError(w, resolveErr)
			return
		}
		if res != nil && inst.cfg.InsecureTLS {
			res.InsecureTLS = true
		}
		writeJSON(w, http.StatusOK, res)

	case "export-tree":
		var req exportTreeRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		exporter, ok := inst.drv.(TreeExporter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "tree_export capability not supported"))
			return
		}
		timeout := time.Duration(req.TimeoutMs) * time.Millisecond
		entries, err := exporter.ExportTreeEntries(r.Context(), req.DirRef, req.RootPath, timeout)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		for i := range entries {
			if encErr := enc.Encode(exportTreeFrame{Entry: &entries[i]}); encErr != nil {
				return
			}
		}

	case "upload":
		if r.Method != http.MethodPut {
			writeError(w, NewError(ErrCodeBadRequest, "upload requires PUT"))
			return
		}
		uploader, ok := inst.drv.(Uploader)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "upload_stream capability not supported"))
			return
		}
		q := r.URL.Query()
		dstDirRef := q.Get("dir_ref")
		fileName := q.Get("file_name")
		if strings.TrimSpace(fileName) == "" {
			writeError(w, NewError(ErrCodeBadRequest, "file_name query parameter is required"))
			return
		}
		fileSize := r.ContentLength
		if rawSize := strings.TrimSpace(q.Get("file_size")); rawSize != "" {
			if parsed, parseErr := strconv.ParseInt(rawSize, 10, 64); parseErr == nil {
				fileSize = parsed
			}
		}
		if err := uploader.UploadStream(r.Context(), dstDirRef, fileName, fileSize, r.Body); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "source/search":
		var req SourceSearchRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		searcher, ok := inst.drv.(SourceSearcher)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "source_search capability not supported"))
			return
		}
		res, err := searcher.SearchSources(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		if res == nil {
			res = &SourceItemsResponse{}
		}
		writeJSON(w, http.StatusOK, res)

	case "source/feed":
		var req SourceFeedRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		feeder, ok := inst.drv.(SourceFeeder)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "source_feed capability not supported"))
			return
		}
		res, err := feeder.FetchFeed(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		if res == nil {
			res = &SourceItemsResponse{}
		}
		writeJSON(w, http.StatusOK, res)

	case "source/detail":
		var req SourceDetailRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		fetcher, ok := inst.drv.(SourceDetailFetcher)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "source_detail capability not supported"))
			return
		}
		item, err := fetcher.GetSourceDetail(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"item": item})

	case "source/payload":
		var req SourcePayloadRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		fetcher, ok := inst.drv.(SourcePayloadFetcher)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "source_payload capability not supported"))
			return
		}
		res, err := fetcher.FetchSourcePayload(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "source/diagnose":
		if r.Method != http.MethodPost && r.Method != http.MethodGet {
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
			return
		}
		if diagnoser, ok := inst.drv.(SourceDiagnoser); ok {
			res, err := diagnoser.DiagnoseSource(r.Context())
			if err != nil {
				writeMappedError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		start := time.Now()
		if err := inst.drv.LoginCheck(r.Context()); err != nil {
			writeJSON(w, http.StatusOK, &SourceDiagnoseResponse{
				OK:        false,
				LatencyMs: time.Since(start).Milliseconds(),
				Message:   err.Error(),
				Checks:    []DiagnoseCheck{{Name: "connectivity", OK: false, Message: err.Error()}},
			})
			return
		}
		writeJSON(w, http.StatusOK, &SourceDiagnoseResponse{
			OK:        true,
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   "连接正常",
			Checks:    []DiagnoseCheck{{Name: "connectivity", OK: true, Message: "ok"}},
		})

	case "downloader/status":
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
			return
		}
		if reporter, ok := inst.drv.(DownloaderStatusReporter); ok {
			res, err := reporter.GetDownloaderStatus(r.Context())
			if err != nil {
				writeMappedError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		if err := inst.drv.LoginCheck(r.Context()); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, &DownloaderStatusResponse{OK: true, Message: "ok"})

	case "downloader/submit":
		var req DownloaderSubmitRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		submitter, ok := inst.drv.(DownloaderSubmitter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_submit capability not supported"))
			return
		}
		res, err := submitter.SubmitDownload(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "downloader/get":
		var req DownloaderGetRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		querier, ok := inst.drv.(DownloaderQuerier)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_query capability not supported"))
			return
		}
		task, err := querier.GetTorrent(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"task": task})

	case "downloader/list":
		var req DownloaderListRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		querier, ok := inst.drv.(DownloaderQuerier)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_query capability not supported"))
			return
		}
		res, err := querier.ListTasks(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		if res == nil {
			res = &DownloaderListResponse{}
		}
		writeJSON(w, http.StatusOK, res)

	case "downloader/select-files":
		var req DownloaderSelectFilesRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		selector, ok := inst.drv.(DownloaderFileSelector)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_file_select capability not supported"))
			return
		}
		res, err := selector.SetFileSelection(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "downloader/resume":
		var req DownloaderHashRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		selector, ok := inst.drv.(DownloaderFileSelector)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_file_select capability not supported"))
			return
		}
		if err := selector.ResumeTask(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/recheck":
		var req DownloaderHashRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		rechecker, ok := inst.drv.(DownloaderRechecker)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_recheck capability not supported"))
			return
		}
		if err := rechecker.RecheckTask(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/move":
		var req DownloaderMoveRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		mover, ok := inst.drv.(DownloaderMover)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_move capability not supported"))
			return
		}
		if err := mover.SetLocation(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/delete":
		var req DownloaderDeleteRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		deleter, ok := inst.drv.(DownloaderDeleter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_delete capability not supported"))
			return
		}
		res, err := deleter.DeleteTasks(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "downloader/limits":
		limiter, ok := inst.drv.(DownloaderLimiter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_limits capability not supported"))
			return
		}
		if r.Method == http.MethodGet {
			res, err := limiter.GetLimits(r.Context())
			if err != nil {
				writeMappedError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		var req DownloaderLimits
		if !decodeJSONBody(w, r, &req) {
			return
		}
		res, err := limiter.SetLimits(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "downloader/pause":
		var req DownloaderHashesRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		pauser, ok := inst.drv.(DownloaderPauser)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_pause capability not supported"))
			return
		}
		if err := pauser.PauseTasks(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/resume-batch":
		var req DownloaderHashesRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if pauser, ok := inst.drv.(DownloaderPauser); ok {
			if err := pauser.ResumeTasks(r.Context(), req); err != nil {
				writeMappedError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		selector, ok := inst.drv.(DownloaderFileSelector)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_resume capability not supported"))
			return
		}
		for _, h := range req.Hashes {
			if err := selector.ResumeTask(r.Context(), DownloaderHashRequest{InfoHash: h}); err != nil {
				writeMappedError(w, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/reannounce":
		var req DownloaderHashesRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		reannouncer, ok := inst.drv.(DownloaderReannouncer)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_reannounce capability not supported"))
			return
		}
		if err := reannouncer.ReannounceTasks(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/category":
		var req DownloaderSetCategoryRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		organizer, ok := inst.drv.(DownloaderOrganizer)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_category capability not supported"))
			return
		}
		if err := organizer.SetCategory(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/tags":
		var req DownloaderTagsRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		organizer, ok := inst.drv.(DownloaderOrganizer)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_tags capability not supported"))
			return
		}
		if err := organizer.UpdateTags(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/task-limits":
		var req DownloaderTaskLimitsRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		limiter, ok := inst.drv.(DownloaderTaskLimiter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_task_limits capability not supported"))
			return
		}
		if err := limiter.SetTaskLimits(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/task-options":
		var req DownloaderTaskOptionsRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		setter, ok := inst.drv.(DownloaderOptionSetter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_task_options capability not supported"))
			return
		}
		if err := setter.SetTaskOptions(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/queue":
		var req DownloaderQueueRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		setter, ok := inst.drv.(DownloaderOptionSetter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_queue capability not supported"))
			return
		}
		if err := setter.SetQueuePosition(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/share-limits":
		var req DownloaderShareLimitsRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		limiter, ok := inst.drv.(DownloaderShareLimiter)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_share_limits capability not supported"))
			return
		}
		if err := limiter.SetShareLimits(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/trackers":
		var req DownloaderTrackersRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		mgr, ok := inst.drv.(DownloaderTrackerManager)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_trackers capability not supported"))
			return
		}
		if err := mgr.ManageTrackers(r.Context(), req); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "downloader/trackers-replace":
		var req DownloaderReplaceTrackerRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		mgr, ok := inst.drv.(DownloaderTrackerManager)
		if !ok {
			writeError(w, NewError(ErrCodeUnsupported, "download_trackers_replace capability not supported"))
			return
		}
		res, err := mgr.ReplaceTrackers(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	default:
		if strings.HasPrefix(opPath, "actions/") {
			rawAction := strings.TrimPrefix(opPath, "actions/")
			actionID, unescErr := neturl.PathUnescape(rawAction)
			if unescErr != nil || strings.TrimSpace(actionID) == "" {
				writeError(w, NewError(ErrCodeBadRequest, "invalid action id"))
				return
			}
			s.handleInstanceAction(w, r, inst.drv, actionID)
			return
		}
		writeError(w, NewError(ErrCodeNotFound, "unknown instance operation: %s", opPath))
	}
}

func (s *Server) handleStreamPoolRoute(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.URL.Path, "/v1/stream/")
	poolPlugin, supported := s.plugin.(StreamPoolPlugin)
	switch op {
	case "config":
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
			return
		}
		if !supported {
			writeError(w, NewError(ErrCodeUnsupported, "stream pool config is not supported by this plugin"))
			return
		}
		var cfg StreamPoolConfig
		if !decodeJSONBody(w, r, &cfg) {
			return
		}
		if err := poolPlugin.SyncStreamPool(r.Context(), cfg); err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "instances": len(cfg.Instances)})

	case "resolve":
		var req StreamRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if supported {
			res, err := poolPlugin.ResolvePoolStream(r.Context(), req)
			if err != nil {
				writeMappedError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		if strings.TrimSpace(req.InstanceID) == "" {
			writeError(w, NewError(ErrCodeUnsupported, "pool stream resolution requires instance_id or StreamPoolPlugin"))
			return
		}
		inst, ok := s.getInstance(req.InstanceID)
		if !ok {
			writeError(w, NewError(ErrCodeNotFound, "instance not configured: %s", req.InstanceID))
			return
		}
		var (
			res        *StreamResolution
			resolveErr error
		)
		if resolver, ok := inst.drv.(StreamResolverWithContext); ok {
			res, resolveErr = resolver.ResolveStreamWithContext(r.Context(), req)
		} else {
			res, resolveErr = inst.drv.ResolveStream(r.Context(), req.Ref, req.UserAgent)
		}
		if resolveErr != nil {
			writeMappedError(w, resolveErr)
			return
		}
		if res != nil && inst.cfg.InsecureTLS {
			res.InsecureTLS = true
		}
		writeJSON(w, http.StatusOK, res)

	case "invalidate":
		if !supported {
			writeError(w, NewError(ErrCodeUnsupported, "stream cache invalidation is not supported by this plugin"))
			return
		}
		var req StreamInvalidateRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		resp, err := poolPlugin.InvalidateStreamCache(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "lease/touch":
		if !supported {
			writeError(w, NewError(ErrCodeUnsupported, "stream lease touch is not supported by this plugin"))
			return
		}
		var req StreamLeaseRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		resp, err := poolPlugin.TouchStreamLease(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	default:
		writeError(w, NewError(ErrCodeNotFound, "unknown stream endpoint: %s", r.URL.Path))
	}
}

func (s *Server) handleAuthRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/v1/auth/")
	rawFlow, op, ok := strings.Cut(rest, "/")
	flowID, err := neturl.PathUnescape(rawFlow)
	if !ok || err != nil || strings.TrimSpace(flowID) == "" {
		writeError(w, NewError(ErrCodeNotFound, "unknown auth endpoint: %s", r.URL.Path))
		return
	}
	provider, supported := s.plugin.(AuthFlowProvider)
	if !supported {
		writeError(w, NewError(ErrCodeUnsupported, "auth flows are not supported by this plugin"))
		return
	}
	switch op {
	case "start":
		if r.Method != http.MethodPost {
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
			return
		}
		var req AuthStartRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		resp, flowErr := provider.StartAuthFlow(r.Context(), flowID, req.Params)
		if flowErr != nil {
			writeMappedError(w, flowErr)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case "status":
		if r.Method != http.MethodGet {
			writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
			return
		}
		sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
		resp, flowErr := provider.PollAuthFlow(r.Context(), flowID, sessionID)
		if flowErr != nil {
			writeMappedError(w, flowErr)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeError(w, NewError(ErrCodeNotFound, "unknown auth operation: %s", op))
	}
}

func (s *Server) handlePluginActionRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
		return
	}
	rawAction := strings.TrimPrefix(r.URL.EscapedPath(), "/v1/actions/")
	actionID, err := neturl.PathUnescape(rawAction)
	if err != nil || strings.TrimSpace(actionID) == "" {
		writeError(w, NewError(ErrCodeBadRequest, "invalid action id"))
		return
	}
	var req ActionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	executor, ok := s.plugin.(PluginActionExecutor)
	if !ok {
		writeError(w, NewError(ErrCodeUnsupported, "plugin actions are not supported by this plugin"))
		return
	}
	resp, err := executor.ExecutePluginAction(r.Context(), actionID, req.Params)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleInstanceAction(w http.ResponseWriter, r *http.Request, drv Instance, actionID string) {
	if r.Method != http.MethodPost {
		writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
		return
	}
	var req ActionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	executor, ok := drv.(ActionExecutor)
	if !ok {
		writeError(w, NewError(ErrCodeUnsupported, "actions are not supported by this instance"))
		return
	}
	resp, err := executor.ExecuteAction(r.Context(), actionID, req.Params)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpsertInstance(w http.ResponseWriter, r *http.Request, instanceID string) {
	var cfg InstanceConfig
	if !decodeJSONBody(w, r, &cfg) {
		return
	}
	cfg.ID = instanceID
	cfgHash := instanceConfigHash(cfg)

	if cfgHash != "" {
		s.mu.RLock()
		existing := s.instances[instanceID]
		s.mu.RUnlock()
		if existing != nil && existing.cfgHash == cfgHash {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"instance_id":  instanceID,
				"kind":         existing.drv.Kind(),
				"account_name": existing.drv.AccountName(),
				"reused":       true,
			})
			return
		}
	}

	drv, err := s.plugin.BuildInstance(r.Context(), cfg)
	if err != nil {
		writeMappedError(w, err)
		return
	}

	s.mu.Lock()
	prev := s.instances[instanceID]
	if prev != nil && cfgHash != "" && prev.cfgHash == cfgHash {
		s.mu.Unlock()
		if c, ok := drv.(io.Closer); ok {
			_ = c.Close()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"instance_id":  instanceID,
			"kind":         prev.drv.Kind(),
			"account_name": prev.drv.AccountName(),
			"reused":       true,
		})
		return
	}
	s.instances[instanceID] = &managedInstance{cfg: cfg, cfgHash: cfgHash, drv: drv}
	s.mu.Unlock()

	if prev != nil {
		if c, ok := prev.drv.(io.Closer); ok {
			_ = c.Close()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"instance_id":  instanceID,
		"kind":         drv.Kind(),
		"account_name": drv.AccountName(),
	})
}

func (s *Server) handleFormOptionsRoute(w http.ResponseWriter, r *http.Request) {
	var req FormOptionsRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.FieldKey) == "" {
		writeError(w, NewError(ErrCodeBadRequest, "field_key is required"))
		return
	}
	if provider, ok := s.plugin.(FormOptionsProvider); ok {
		resp, err := provider.GetFormOptions(r.Context(), req)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		if resp == nil {
			resp = &FormOptionsResponse{OK: true, FieldKey: req.FieldKey, Options: []SchemaOption{}}
		}
		if resp.FieldKey == "" {
			resp.FieldKey = req.FieldKey
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if executor, ok := s.plugin.(PluginActionExecutor); ok {
		params := map[string]any{
			"field_key":      req.FieldKey,
			"instance_id":    req.InstanceID,
			"current_values": req.CurrentValues,
			"query":          req.Query,
		}
		actResp, err := executor.ExecutePluginAction(r.Context(), "form_options", params)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ParseOptionsFromActionResponse(req.FieldKey, actResp))
		return
	}
	writeError(w, NewError(ErrCodeUnsupported, "form_options capability not supported"))
}

func (s *Server) handleUIAssetRoute(w http.ResponseWriter, r *http.Request) {
	provider, ok := s.plugin.(UIAssetProvider)
	if !ok {
		writeError(w, NewError(ErrCodeUnsupported, "ui_assets capability not supported"))
		return
	}
	rawAsset := strings.TrimPrefix(r.URL.Path, "/v1/ui-assets/")
	defaultEntry := ""
	if m := s.plugin.Manifest(); m.UIEntry != nil {
		defaultEntry = m.UIEntry.EntryPath
	}
	cleanPath, err := SanitizeUIAssetPath(rawAsset, defaultEntry)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	asset, err := provider.ReadUIAsset(r.Context(), cleanPath)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if asset == nil {
		writeError(w, NewError(ErrCodeNotFound, "ui asset not found: %s", cleanPath))
		return
	}
	if len(asset.Data) > MaxUIAssetBytes {
		writeError(w, NewError(ErrCodeBadRequest, "ui asset exceeds size limit (%d bytes)", MaxUIAssetBytes))
		return
	}
	ct := strings.TrimSpace(asset.ContentType)
	if ct == "" {
		ct = http.DetectContentType(asset.Data)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.Data)
}

func (s *Server) handleDeleteInstance(w http.ResponseWriter, instanceID string) {
	s.mu.Lock()
	prev := s.instances[instanceID]
	delete(s.instances, instanceID)
	s.mu.Unlock()

	if prev != nil {
		if c, ok := prev.drv.(io.Closer); ok {
			_ = c.Close()
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) getInstance(instanceID string) (*managedInstance, bool) {
	s.mu.RLock()
	inst, ok := s.instances[instanceID]
	s.mu.RUnlock()
	return inst, ok
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeError(w, NewError(ErrCodeBadRequest, "method not allowed"))
		return false
	}
	defer r.Body.Close()
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(dst); err != nil {
		writeError(w, NewError(ErrCodeBadRequest, "invalid json body: %v", err))
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeMappedError(w http.ResponseWriter, err error) {
	var pe *PluginError
	if errors.As(err, &pe) && pe != nil {
		writeError(w, pe)
		return
	}
	switch {
	case errors.Is(err, context.Canceled):
		writeError(w, NewError(ErrCodeCanceled, "%v", err))
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, NewError(ErrCodeTimeout, "%v", err))
	case errors.Is(err, os.ErrNotExist):
		writeError(w, NewError(ErrCodeNotFound, "%v", err))
	default:
		writeError(w, NewError(ErrCodeInternal, "%v", err))
	}
}

func writeError(w http.ResponseWriter, pe *PluginError) {
	status := pe.HTTPStatus
	if status == 0 {
		status = HTTPStatusForCode(pe.Code)
	}
	writeJSON(w, status, errorEnvelope{Error: *pe})
}
