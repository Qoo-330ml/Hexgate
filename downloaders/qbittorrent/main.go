package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	neturl "net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const pluginVersion = "1.0.0"

type qbPlugin struct{}

func (p *qbPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          "qbittorrent",
		Category:    vfsplugin.CategoryDownloader,
		DisplayName: "qBittorrent 下载器",
		Version:     pluginVersion,
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapDownloadSubmit,
			vfsplugin.CapDownloadQuery,
			vfsplugin.CapDownloadDelete,
			vfsplugin.CapDownloadFileSelect,
			vfsplugin.CapDownloadMove,
			vfsplugin.CapDownloadLimits,
		},
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:        5.0,
			MaxConcurrent: 4,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{
					Key:         "base_url",
					Label:       "WebUI 地址",
					Type:        "url",
					Required:    true,
					Placeholder: "http://127.0.0.1:8080",
				},
				{
					Key:         "username",
					Label:       "用户名",
					Type:        "text",
					Placeholder: "admin",
				},
				{
					Key:   "password",
					Label: "密码",
					Type:  "password",
				},
				{
					Key:         "default_save_path",
					Label:       "默认下载目录（qB 视角）",
					Type:        "text",
					Placeholder: "/downloads/hexgate",
				},
				{
					Key:         "local_save_path",
					Label:       "本机对应路径（同路径留空）",
					Type:        "text",
					Placeholder: "与 qB 路径一致时留空即可",
					Help:        "仅当 Hexgate 与 qB 容器挂载路径不同时填写；留空则直接同路径读取，并在下载目录内自动同盘硬链暂存",
				},
				{
					Key:         "default_category",
					Label:       "默认分类",
					Type:        "text",
					Default:     "hexgate",
					Placeholder: "hexgate",
				},
			},
		},
	}
}

func (p *qbPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "qBittorrent WebUI 地址不能为空")
	}
	jar, _ := cookiejar.New(nil)
	transport := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: cfg.InsecureTLS},
	}
	return &qbInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind("qbittorrent"),
			Name:       cfg.Name,
		},
		baseURL:         baseURL,
		username:        strings.TrimSpace(cfg.Username),
		password:        cfg.Password,
		defaultSavePath: strings.TrimSpace(extraString(cfg.Extra, "default_save_path")),
		defaultCategory: strings.TrimSpace(extraString(cfg.Extra, "default_category")),
		client: &http.Client{
			Transport: transport,
			Jar:       jar,
			Timeout:   25 * time.Second,
		},
	}, nil
}

type qbInstance struct {
	vfsplugin.BaseNonStorageInstance
	baseURL         string
	username        string
	password        string
	defaultSavePath string
	defaultCategory string

	authMu               sync.Mutex
	authEpoch            atomic.Uint64
	useLegacyPauseResume atomic.Bool
	client               *http.Client

	syncMu          sync.Mutex
	syncInFlight    chan struct{}
	syncLastErr     error
	syncRID         int64
	cachedFreeSpace int64

	filesMu        sync.RWMutex
	completedFiles map[string]qbCompletedFilesEntry
}

type qbCompletedFilesEntry struct {
	files     []vfsplugin.DownloaderFile
	expiresAt time.Time
}

const (
	qbMaxCompletedFilesCache = 2000
	qbCompletedFilesCacheTTL = 15 * time.Minute
)

func drainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 64<<10))
	_ = rc.Close()
}

func (q *qbInstance) Close() error {
	if q.client != nil && q.client.Transport != nil {
		if tr, ok := q.client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (q *qbInstance) ensureLogin(ctx context.Context, failedEpoch uint64) error {
	if q.username == "" && q.password == "" {
		return nil
	}
	// Lock-free fast path when already authenticated and not recovering from a 403.
	if failedEpoch == 0 && q.authEpoch.Load() > 0 {
		return nil
	}
	q.authMu.Lock()
	defer q.authMu.Unlock()
	cur := q.authEpoch.Load()
	if failedEpoch == 0 && cur > 0 {
		return nil
	}
	if failedEpoch > 0 && cur != failedEpoch {
		return nil
	}
	form := neturl.Values{}
	form.Set("username", q.username)
	form.Set("password", q.password)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", q.baseURL)
	resp, err := q.client.Do(req)
	if err != nil {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "连接 qBittorrent 失败: %v", err)
	}
	defer drainAndClose(resp.Body)
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(body)), "ok") {
		return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "qBittorrent 登录失败: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	q.authEpoch.Add(1)
	return nil
}

func (q *qbInstance) doAuthRequest(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, error) {
	if err := q.ensureLogin(ctx, 0); err != nil {
		return nil, err
	}
	epoch := q.authEpoch.Load()
	req, err := buildReq()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", q.baseURL)
	resp, err := q.client.Do(req)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 qBittorrent 失败: %v", err)
	}
	if resp.StatusCode == http.StatusForbidden && (q.username != "" || q.password != "") {
		drainAndClose(resp.Body)
		if err := q.ensureLogin(ctx, epoch); err != nil {
			return nil, err
		}
		req2, err := buildReq()
		if err != nil {
			return nil, err
		}
		req2.Header.Set("Referer", q.baseURL)
		resp, err = q.client.Do(req2)
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "重试请求 qBittorrent 失败: %v", err)
		}
	}
	return resp, nil
}

func (q *qbInstance) LoginCheck(ctx context.Context) error {
	_, err := q.GetDownloaderStatus(ctx)
	return err
}

func (q *qbInstance) fetchFreeSpaceViaSync(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	q.syncMu.Lock()
	if ch := q.syncInFlight; ch != nil {
		q.syncMu.Unlock()
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ch:
		}
		q.syncMu.Lock()
		fs, err := q.cachedFreeSpace, q.syncLastErr
		q.syncMu.Unlock()
		return fs, err
	}
	inFlight := make(chan struct{})
	q.syncInFlight = inFlight
	rid := q.syncRID
	q.syncMu.Unlock()

	type syncRes struct {
		freeSpace int64
		err       error
	}
	resCh := make(chan syncRes, 1)
	rpcCtx, rpcCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)

	go func() {
		defer rpcCancel()
		var (
			freeSpace int64
			syncErr   error
			nextRID   = rid
			hasFree   bool
		)
		defer func() {
			q.syncMu.Lock()
			if syncErr == nil {
				if nextRID > 0 {
					q.syncRID = nextRID
				}
				if hasFree {
					q.cachedFreeSpace = freeSpace
				} else {
					freeSpace = q.cachedFreeSpace
				}
			}
			q.syncLastErr = syncErr
			if q.syncInFlight == inFlight {
				q.syncInFlight = nil
			}
			close(inFlight)
			q.syncMu.Unlock()
			resCh <- syncRes{freeSpace: freeSpace, err: syncErr}
		}()

		endpoint := q.baseURL + "/api/v2/sync/maindata?rid=" + strconv.FormatInt(rid, 10)
		mainResp, err := q.doAuthRequest(rpcCtx, func() (*http.Request, error) {
			return http.NewRequestWithContext(rpcCtx, http.MethodGet, endpoint, nil)
		})
		if err != nil {
			syncErr = err
			return
		}
		defer drainAndClose(mainResp.Body)
		if mainResp.StatusCode != http.StatusOK {
			syncErr = vfsplugin.NewError(vfsplugin.ErrCodeInternal, "查询 qBittorrent maindata 失败: HTTP %d", mainResp.StatusCode)
			return
		}
		var md struct {
			RID         int64 `json:"rid"`
			ServerState *struct {
				FreeSpaceOnDisk *int64 `json:"free_space_on_disk"`
			} `json:"server_state"`
		}
		if err := json.NewDecoder(io.LimitReader(mainResp.Body, 64<<20)).Decode(&md); err != nil {
			syncErr = err
			return
		}
		if md.RID > 0 {
			nextRID = md.RID
		}
		if md.ServerState != nil && md.ServerState.FreeSpaceOnDisk != nil {
			freeSpace = *md.ServerState.FreeSpaceOnDisk
			hasFree = true
		} else {
			q.syncMu.Lock()
			freeSpace = q.cachedFreeSpace
			q.syncMu.Unlock()
		}
	}()

	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case res := <-resCh:
		return res.freeSpace, res.err
	}
}

func (q *qbInstance) GetDownloaderStatus(ctx context.Context) (*vfsplugin.DownloaderStatusResponse, error) {
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/app/version", nil)
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "qBittorrent 鉴权失败")
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "qBittorrent 状态异常: HTTP %d", resp.StatusCode)
	}
	verBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	version := strings.TrimSpace(string(verBytes))

	out := &vfsplugin.DownloaderStatusResponse{
		OK:              true,
		Version:         version,
		DefaultSavePath: q.defaultSavePath,
		Message:         fmt.Sprintf("qBittorrent %s 连接正常", version),
	}

	// Only fetch /app/preferences when defaultSavePath is not already configured.
	if out.DefaultSavePath == "" {
		if prefResp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/app/preferences", nil)
		}); err == nil {
			defer drainAndClose(prefResp.Body)
			if prefResp.StatusCode == http.StatusOK {
				var pref struct {
					SavePath string `json:"save_path"`
				}
				if json.NewDecoder(io.LimitReader(prefResp.Body, 2<<20)).Decode(&pref) == nil {
					out.DefaultSavePath = strings.TrimSpace(pref.SavePath)
				}
			}
		}
	}
	if freeSpace, err := q.fetchFreeSpaceViaSync(ctx); err == nil {
		out.FreeSpaceBytes = freeSpace
	}
	return out, nil
}

func (q *qbInstance) SubmitDownload(ctx context.Context, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error) {
	infoHash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	var rawTorrent []byte
	var parsedName string

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "torrent" || strings.TrimSpace(req.PayloadB64) != "" {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.PayloadB64))
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的 payload_b64: %v", err)
		}
		meta, err := vfsplugin.ParseTorrentMeta(raw)
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "种子 Bencode 校验失败: %v", err)
		}
		rawTorrent = raw
		parsedName = meta.Name
		if infoHash == "" {
			infoHash = meta.InfoHash
		}
	} else if strings.TrimSpace(req.Magnet) != "" {
		if infoHash == "" {
			infoHash = vfsplugin.ExtractMagnetInfoHash(req.Magnet)
		}
	} else {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "提交下载必须提供 payload_b64 或 magnet")
	}

	// Idempotent pre-check if info_hash is known.
	if infoHash != "" {
		if existing, err := q.GetTorrent(ctx, vfsplugin.DownloaderGetRequest{InfoHash: infoHash}); err == nil && existing != nil {
			return &vfsplugin.DownloaderSubmitResponse{
				InfoHash:      existing.InfoHash,
				Name:          existing.Name,
				AlreadyExists: true,
			}, nil
		}
	}

	savePath := strings.TrimSpace(req.SavePath)
	if savePath == "" {
		savePath = q.defaultSavePath
	}
	category := strings.TrimSpace(req.Category)
	if category == "" && req.AutoTMM == nil {
		category = q.defaultCategory
	}

	buildMultipart := func() (*bytes.Buffer, string, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if len(rawTorrent) > 0 {
			part, err := w.CreateFormFile("torrents", "hexgate.torrent")
			if err != nil {
				return nil, "", err
			}
			if _, err := part.Write(rawTorrent); err != nil {
				return nil, "", err
			}
		} else {
			_ = w.WriteField("urls", strings.TrimSpace(req.Magnet))
		}
		if savePath != "" {
			_ = w.WriteField("savepath", savePath)
		}
		if category != "" {
			_ = w.WriteField("category", category)
		}
		if len(req.Tags) > 0 {
			_ = w.WriteField("tags", strings.Join(req.Tags, ","))
		}
		if req.Paused {
			// Support both qBittorrent 4.x ("paused") and 5.x ("stopped").
			_ = w.WriteField("paused", "true")
			_ = w.WriteField("stopped", "true")
		}
		switch strings.ToLower(strings.TrimSpace(req.ContentLayout)) {
		case "original":
			_ = w.WriteField("contentLayout", "Original")
			_ = w.WriteField("root_folder", "true")
		case "no_subfolder":
			_ = w.WriteField("contentLayout", "NoSubfolder")
			_ = w.WriteField("root_folder", "false")
		}
		if req.AutoTMM != nil {
			if *req.AutoTMM {
				_ = w.WriteField("autoTMM", "true")
			} else {
				_ = w.WriteField("autoTMM", "false")
			}
		}
		if req.UploadLimit > 0 {
			_ = w.WriteField("upLimit", strconv.FormatInt(req.UploadLimit, 10))
		}
		if req.DownloadLimit > 0 {
			_ = w.WriteField("dlLimit", strconv.FormatInt(req.DownloadLimit, 10))
		}
		_ = w.Close()
		return &buf, w.FormDataContentType(), nil
	}

	buf, ct, err := buildMultipart()
	if err != nil {
		return nil, err
	}
	payloadBytes := buf.Bytes()

	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/torrents/add", bytes.NewReader(payloadBytes))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", ct)
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 || strings.Contains(strings.ToLower(string(body)), "fails") {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "qBittorrent 添加任务失败: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if infoHash != "" {
		q.invalidateCompletedFiles(infoHash)
	}

	// Best-effort poll back up to 5 times to read canonical name from qB.
	name := parsedName
	if infoHash != "" {
	pollLoop:
		for attempt := 0; attempt < 5; attempt++ {
			if task, err := q.GetTorrent(ctx, vfsplugin.DownloaderGetRequest{InfoHash: infoHash}); err == nil && task != nil {
				if task.Name != "" {
					name = task.Name
				}
				break
			}
			select {
			case <-ctx.Done():
				break pollLoop
			case <-time.After(120 * time.Millisecond):
			}
		}
	}

	return &vfsplugin.DownloaderSubmitResponse{
		InfoHash:      infoHash,
		Name:          name,
		AlreadyExists: false,
	}, nil
}

type qbTorrentJSON struct {
	Hash             string   `json:"hash"`
	Name             string   `json:"name"`
	State            string   `json:"state"`
	Progress         float64  `json:"progress"`
	Size             int64    `json:"size"`
	TotalSize        int64    `json:"total_size"`
	Downloaded       int64    `json:"downloaded"`
	Completed        int64    `json:"completed"`
	Uploaded         int64    `json:"uploaded"`
	DLSpeed          int64    `json:"dlspeed"`
	UPSpeed          int64    `json:"upspeed"`
	ETA              int64    `json:"eta"`
	NumSeeds         int      `json:"num_seeds"`
	NumLeechs        int      `json:"num_leechs"`
	Ratio            float64  `json:"ratio"`
	SeedingTime      int64    `json:"seeding_time"`
	SavePath         string   `json:"save_path"`
	ContentPath      string   `json:"content_path"`
	Category         string   `json:"category"`
	Tags             string   `json:"tags"`
	Tracker          string   `json:"tracker"`
	DLLimit          int64    `json:"dl_limit"`
	UPLimit          int64    `json:"up_limit"`
	Priority         int      `json:"priority"`
	ForceStart       bool     `json:"force_start"`
	SeqDL            bool     `json:"seq_dl"`
	FLPiecePrio      bool     `json:"f_l_piece_prio"`
	SuperSeeding     bool     `json:"super_seeding"`
	AutoTMM          bool     `json:"auto_tmm"`
	RatioLimit       *float64 `json:"ratio_limit"`
	SeedingTimeLimit *int64   `json:"seeding_time_limit"`
	AddedOn          int64    `json:"added_on"`
	Completion       int64    `json:"completion_on"`
}

type qbPeerJSON struct {
	IP          string  `json:"ip"`
	Port        int     `json:"port"`
	Client      string  `json:"client"`
	Country     string  `json:"country"`
	CountryCode string  `json:"country_code"`
	Progress    float64 `json:"progress"`
	DLSpeed     int64   `json:"dl_speed"`
	UPSpeed     int64   `json:"up_speed"`
	Downloaded  int64   `json:"downloaded"`
	Uploaded    int64   `json:"uploaded"`
	Flags       string  `json:"flags"`
	Connection  string  `json:"connection"`
}

type qbTrackerJSON struct {
	URL        string `json:"url"`
	Status     int    `json:"status"`
	NumPeers   int    `json:"num_peers"`
	NumSeeds   int    `json:"num_seeds"`
	NumLeeches int    `json:"num_leeches"`
	Msg        string `json:"msg"`
}

type qbFileJSON struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Priority int     `json:"priority"`
}

func (q *qbInstance) GetTorrent(ctx context.Context, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error) {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	res, err := q.ListTasks(ctx, vfsplugin.DownloaderListRequest{
		Hashes:       []string{hash},
		IncludeFiles: req.IncludeFiles,
	})
	if err != nil {
		return nil, err
	}
	if len(res.Tasks) == 0 {
		return nil, nil
	}
	t := res.Tasks[0]
	if req.IncludeTrackers {
		trackers, tErr := q.fetchTrackers(ctx, t.InfoHash)
		if tErr == nil {
			t.Trackers = trackers
		}
	}
	if req.IncludePeers {
		peers, pErr := q.fetchPeers(ctx, t.InfoHash)
		if pErr == nil {
			t.Peers = peers
		}
	}
	return &t, nil
}

func (q *qbInstance) getCachedCompletedFiles(hash string) ([]vfsplugin.DownloaderFile, bool) {
	now := time.Now()
	q.filesMu.RLock()
	cached, ok := q.completedFiles[hash]
	q.filesMu.RUnlock()
	if !ok || (!cached.expiresAt.IsZero() && now.After(cached.expiresAt)) {
		return nil, false
	}
	out := make([]vfsplugin.DownloaderFile, len(cached.files))
	copy(out, cached.files)
	return out, true
}

func (q *qbInstance) setCachedCompletedFiles(hash string, files []vfsplugin.DownloaderFile) {
	if hash == "" || len(files) == 0 {
		return
	}
	for _, f := range files {
		if f.Selected && f.Progress < 0.9999 {
			return
		}
	}
	cp := make([]vfsplugin.DownloaderFile, len(files))
	copy(cp, files)
	now := time.Now()
	q.filesMu.Lock()
	if q.completedFiles == nil {
		q.completedFiles = make(map[string]qbCompletedFilesEntry)
	}
	if len(q.completedFiles) >= qbMaxCompletedFilesCache {
		for k, v := range q.completedFiles {
			if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
				delete(q.completedFiles, k)
			}
		}
		if len(q.completedFiles) >= qbMaxCompletedFilesCache {
			q.completedFiles = make(map[string]qbCompletedFilesEntry)
		}
	}
	q.completedFiles[hash] = qbCompletedFilesEntry{
		files:     cp,
		expiresAt: now.Add(qbCompletedFilesCacheTTL),
	}
	q.filesMu.Unlock()
}

func (q *qbInstance) invalidateCompletedFiles(hashes ...string) {
	if len(hashes) == 0 {
		return
	}
	q.filesMu.Lock()
	if len(q.completedFiles) > 0 {
		for _, h := range hashes {
			delete(q.completedFiles, h)
		}
	}
	q.filesMu.Unlock()
}

func (q *qbInstance) ListTasks(ctx context.Context, req vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error) {
	vals := neturl.Values{}
	if strings.TrimSpace(req.Category) != "" {
		vals.Set("category", strings.TrimSpace(req.Category))
	}
	if len(req.Hashes) > 0 {
		norm := normalizeHashes(req.Hashes)
		if len(norm) > 0 {
			vals.Set("hashes", strings.Join(norm, "|"))
		}
	}
	requiredTags := make(map[string]struct{}, len(req.Tags))
	for _, tg := range req.Tags {
		if s := strings.TrimSpace(tg); s != "" {
			requiredTags[strings.ToLower(s)] = struct{}{}
		}
	}
	// Note: qBittorrent server-side ?tag= is case-sensitive, so keep tag filtering client-side
	// via containsAllTags to preserve case-insensitive and multi-tag matching semantics.
	endpoint := q.baseURL + "/api/v2/torrents/info"
	if encoded := vals.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "查询 qBittorrent 列表失败: HTTP %d", resp.StatusCode)
	}
	var rawList []qbTorrentJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&rawList); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析任务列表失败: %v", err)
	}

	tasks := make([]vfsplugin.DownloaderTask, 0, len(rawList))
	for _, rt := range rawList {
		tags := splitCSVTags(rt.Tags)
		if len(requiredTags) > 0 && !containsAllTags(tags, requiredTags) {
			continue
		}
		totalSize := rt.TotalSize
		if totalSize <= 0 {
			totalSize = rt.Size
		}
		dlBytes := rt.Downloaded
		if dlBytes <= 0 && rt.Completed > 0 {
			dlBytes = rt.Completed
		}
		dlLimit := rt.DLLimit
		if dlLimit < 0 {
			dlLimit = 0
		}
		upLimit := rt.UPLimit
		if upLimit < 0 {
			upLimit = 0
		}
		eta := rt.ETA
		if eta >= 8640000 {
			eta = -1
		}
		task := vfsplugin.DownloaderTask{
			InfoHash:            strings.ToLower(strings.TrimSpace(rt.Hash)),
			Name:                rt.Name,
			RootName:            rt.Name,
			State:               normalizeQBState(rt.State, rt.Progress),
			Progress:            rt.Progress,
			TotalSize:           totalSize,
			DownloadedBytes:     dlBytes,
			UploadedBytes:       rt.Uploaded,
			DownloadSpeed:       rt.DLSpeed,
			UploadSpeed:         rt.UPSpeed,
			ETA:                 eta,
			NumSeeds:            rt.NumSeeds,
			NumLeechs:           rt.NumLeechs,
			Ratio:               rt.Ratio,
			SeedingTimeSec:      rt.SeedingTime,
			SavePath:            rt.SavePath,
			ContentPath:         rt.ContentPath,
			Category:            rt.Category,
			Tags:                tags,
			Tracker:             rt.Tracker,
			DownloadLimit:       dlLimit,
			UploadLimit:         upLimit,
			QueuePosition:       rt.Priority,
			ForceStart:          rt.ForceStart,
			SequentialDownload:  rt.SeqDL,
			FirstLastPiecePrio:  rt.FLPiecePrio,
			SuperSeeding:        rt.SuperSeeding,
			AutoTMM:             rt.AutoTMM,
			RatioLimit:          rt.RatioLimit,
			SeedingTimeLimitMin: rt.SeedingTimeLimit,
			AddedAt:             rt.AddedOn,
			CompletedAt:         rt.Completion,
		}
		tasks = append(tasks, task)
	}
	if req.IncludeFiles && len(tasks) > 0 {
		if err := q.populateTaskFiles(ctx, tasks); err != nil {
			return nil, err
		}
	}
	return &vfsplugin.DownloaderListResponse{Tasks: tasks}, nil
}

func (q *qbInstance) populateTaskFiles(ctx context.Context, tasks []vfsplugin.DownloaderTask) error {
	pending := make([]int, 0, len(tasks))
	for i := range tasks {
		if tasks[i].Progress >= 0.9999 {
			if cached, ok := q.getCachedCompletedFiles(tasks[i].InfoHash); ok {
				tasks[i].Files = cached
				continue
			}
		}
		pending = append(pending, i)
	}
	if len(pending) == 0 {
		return nil
	}
	if len(pending) == 1 {
		idx := pending[0]
		files, err := q.fetchFiles(ctx, tasks[idx].InfoHash)
		if err != nil {
			return fmt.Errorf("获取种子 %s 文件列表失败: %w", tasks[idx].InfoHash, err)
		}
		tasks[idx].Files = files
		if tasks[idx].Progress >= 0.9999 {
			q.setCachedCompletedFiles(tasks[idx].InfoHash, files)
		}
		return nil
	}

	workers := 6
	if len(pending) < workers {
		workers = len(pending)
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int, len(pending))
	for _, idx := range pending {
		jobs <- idx
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if workCtx.Err() != nil {
					return
				}
				hash := tasks[idx].InfoHash
				files, err := q.fetchFiles(workCtx, hash)
				if err != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("获取种子 %s 文件列表失败: %w", hash, err)
						cancel()
					})
					return
				}
				tasks[idx].Files = files
				if tasks[idx].Progress >= 0.9999 {
					q.setCachedCompletedFiles(hash, files)
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func (q *qbInstance) fetchFiles(ctx context.Context, hash string) ([]vfsplugin.DownloaderFile, error) {
	endpoint := q.baseURL + "/api/v2/torrents/files?hash=" + neturl.QueryEscape(hash)
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "查询文件列表失败: HTTP %d", resp.StatusCode)
	}
	var raw []qbFileJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&raw); err != nil {
		return nil, err
	}
	files := make([]vfsplugin.DownloaderFile, 0, len(raw))
	for i, f := range raw {
		idx := f.Index
		if idx == 0 && i > 0 {
			idx = i
		}
		files = append(files, vfsplugin.DownloaderFile{
			Index:    idx,
			Name:     f.Name,
			Size:     f.Size,
			Progress: f.Progress,
			Priority: f.Priority,
			Selected: f.Priority > 0,
		})
	}
	return files, nil
}

func (q *qbInstance) fetchTrackers(ctx context.Context, hash string) ([]vfsplugin.DownloaderTracker, error) {
	endpoint := q.baseURL + "/api/v2/torrents/trackers?hash=" + neturl.QueryEscape(hash)
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "查询 Tracker 列表失败: HTTP %d", resp.StatusCode)
	}
	var raw []qbTrackerJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]vfsplugin.DownloaderTracker, 0, len(raw))
	for _, tr := range raw {
		status := "unknown"
		switch tr.Status {
		case 0:
			status = "disabled"
		case 1:
			status = "not_contacted"
		case 2:
			status = "working"
		case 3:
			status = "updating"
		case 4:
			status = "error"
		}
		out = append(out, vfsplugin.DownloaderTracker{
			URL:        tr.URL,
			Status:     status,
			NumPeers:   tr.NumPeers,
			NumSeeds:   tr.NumSeeds,
			NumLeeches: tr.NumLeeches,
			Message:    tr.Msg,
		})
	}
	return out, nil
}

func (q *qbInstance) fetchPeers(ctx context.Context, hash string) ([]vfsplugin.DownloaderPeer, error) {
	endpoint := q.baseURL + "/api/v2/sync/torrentPeers?hash=" + neturl.QueryEscape(hash) + "&rid=0"
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "查询 Peer 列表失败: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Peers map[string]qbPeerJSON `json:"peers"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	out := make([]vfsplugin.DownloaderPeer, 0, len(payload.Peers))
	for _, p := range payload.Peers {
		out = append(out, vfsplugin.DownloaderPeer{
			IP:            p.IP,
			Port:          p.Port,
			Client:        p.Client,
			Country:       p.Country,
			CountryCode:   strings.ToUpper(strings.TrimSpace(p.CountryCode)),
			Progress:      p.Progress,
			DownloadSpeed: p.DLSpeed,
			UploadSpeed:   p.UPSpeed,
			Downloaded:    p.Downloaded,
			Uploaded:      p.Uploaded,
			Flags:         strings.TrimSpace(p.Flags),
			Connection:    strings.TrimSpace(p.Connection),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		si := out[i].DownloadSpeed + out[i].UploadSpeed
		sj := out[j].DownloadSpeed + out[j].UploadSpeed
		if si != sj {
			return si > sj
		}
		return out[i].IP < out[j].IP
	})
	return out, nil
}

func (q *qbInstance) SetFileSelection(ctx context.Context, req vfsplugin.DownloaderSelectFilesRequest) (*vfsplugin.DownloaderSelectFilesResponse, error) {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	files, err := q.fetchFiles(ctx, hash)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return &vfsplugin.DownloaderSelectFilesResponse{OK: true, Changed: false}, nil
	}
	want := make(map[int]struct{}, len(req.SelectedIndices))
	for _, idx := range req.SelectedIndices {
		want[idx] = struct{}{}
	}
	var enableIDs, disableIDs []string
	for _, f := range files {
		_, shouldSelect := want[f.Index]
		if shouldSelect && !f.Selected {
			enableIDs = append(enableIDs, strconv.Itoa(f.Index))
		} else if !shouldSelect && f.Selected {
			disableIDs = append(disableIDs, strconv.Itoa(f.Index))
		}
	}
	changed := false
	if len(disableIDs) > 0 {
		if err := q.setFilePrio(ctx, hash, disableIDs, 0); err != nil {
			return nil, err
		}
		changed = true
	}
	if len(enableIDs) > 0 {
		if err := q.setFilePrio(ctx, hash, enableIDs, 1); err != nil {
			return nil, err
		}
		changed = true
	}
	if changed {
		q.invalidateCompletedFiles(hash)
	}
	return &vfsplugin.DownloaderSelectFilesResponse{OK: true, Changed: changed}, nil
}

func (q *qbInstance) setFilePrio(ctx context.Context, hash string, ids []string, prio int) error {
	form := neturl.Values{}
	form.Set("hash", hash)
	form.Set("id", strings.Join(ids, "|"))
	form.Set("priority", strconv.Itoa(prio))
	encoded := form.Encode()
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/torrents/filePrio", strings.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r, nil
	})
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusNotFound {
			return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "设置文件优先级失败：任务不存在 (%s)", hash)
		}
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "设置文件优先级失败: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (q *qbInstance) ResumeTask(ctx context.Context, req vfsplugin.DownloaderHashRequest) error {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	return q.ResumeTasks(ctx, vfsplugin.DownloaderHashesRequest{Hashes: []string{hash}})
}

func (q *qbInstance) postHashesEndpoints(ctx context.Context, hashes []string, endpoints []string, actionLabel string) (int, error) {
	norm := normalizeHashes(hashes)
	if len(norm) == 0 {
		return -1, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	form := neturl.Values{}
	form.Set("hashes", strings.Join(norm, "|"))
	encoded := form.Encode()
	for idx, ep := range endpoints {
		resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+ep, strings.NewReader(encoded))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r, nil
		})
		if err != nil {
			return -1, err
		}
		drainAndClose(resp.Body)
		if resp.StatusCode == http.StatusNotFound {
			continue
		}
		if resp.StatusCode >= 400 {
			return -1, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s失败: HTTP %d", actionLabel, resp.StatusCode)
		}
		return idx, nil
	}
	return -1, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "%s失败：qBittorrent 接口或任务不存在", actionLabel)
}

func (q *qbInstance) ResumeTasks(ctx context.Context, req vfsplugin.DownloaderHashesRequest) error {
	// qB 5.x uses /torrents/start; qB 4.x uses /torrents/resume.
	endpoints := []string{"/api/v2/torrents/start", "/api/v2/torrents/resume"}
	legacyFirst := q.useLegacyPauseResume.Load()
	if legacyFirst {
		endpoints = []string{"/api/v2/torrents/resume", "/api/v2/torrents/start"}
	}
	used, err := q.postHashesEndpoints(ctx, req.Hashes, endpoints, "恢复任务")
	if err == nil && used == 1 {
		q.useLegacyPauseResume.Store(!legacyFirst)
	}
	return err
}

func (q *qbInstance) PauseTasks(ctx context.Context, req vfsplugin.DownloaderHashesRequest) error {
	// qB 5.x uses /torrents/stop; qB 4.x uses /torrents/pause.
	endpoints := []string{"/api/v2/torrents/stop", "/api/v2/torrents/pause"}
	legacyFirst := q.useLegacyPauseResume.Load()
	if legacyFirst {
		endpoints = []string{"/api/v2/torrents/pause", "/api/v2/torrents/stop"}
	}
	used, err := q.postHashesEndpoints(ctx, req.Hashes, endpoints, "暂停任务")
	if err == nil && used == 1 {
		q.useLegacyPauseResume.Store(!legacyFirst)
	}
	return err
}

func (q *qbInstance) ReannounceTasks(ctx context.Context, req vfsplugin.DownloaderHashesRequest) error {
	_, err := q.postHashesEndpoints(ctx, req.Hashes, []string{"/api/v2/torrents/reannounce"}, "强制汇报 Tracker")
	return err
}

func (q *qbInstance) SetCategory(ctx context.Context, req vfsplugin.DownloaderSetCategoryRequest) error {
	norm := normalizeHashes(req.Hashes)
	if len(norm) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	cat := strings.TrimSpace(req.Category)
	postSet := func() (int, error) {
		form := neturl.Values{}
		form.Set("hashes", strings.Join(norm, "|"))
		form.Set("category", cat)
		encoded := form.Encode()
		resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/torrents/setCategory", strings.NewReader(encoded))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r, nil
		})
		if err != nil {
			return 0, err
		}
		defer drainAndClose(resp.Body)
		return resp.StatusCode, nil
	}
	status, err := postSet()
	if err != nil {
		return err
	}
	if status == http.StatusConflict && cat != "" {
		// Category does not exist yet in qB; create it automatically then retry.
		cForm := neturl.Values{}
		cForm.Set("category", cat)
		cForm.Set("savePath", "")
		cEncoded := cForm.Encode()
		if cResp, cErr := q.doAuthRequest(ctx, func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/torrents/createCategory", strings.NewReader(cEncoded))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r, nil
		}); cErr == nil {
			drainAndClose(cResp.Body)
		}
		status, err = postSet()
		if err != nil {
			return err
		}
	}
	if status >= 400 {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "修改分类失败: HTTP %d", status)
	}
	return nil
}

func (q *qbInstance) postTagsEndpoint(ctx context.Context, ep string, hashes, tags []string) error {
	if len(hashes) == 0 || len(tags) == 0 {
		return nil
	}
	form := neturl.Values{}
	form.Set("hashes", strings.Join(hashes, "|"))
	form.Set("tags", strings.Join(tags, ","))
	encoded := form.Encode()
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+ep, strings.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r, nil
	})
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "更新标签失败: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (q *qbInstance) UpdateTags(ctx context.Context, req vfsplugin.DownloaderTagsRequest) error {
	norm := normalizeHashes(req.Hashes)
	if len(norm) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	cleanTags := make([]string, 0, len(req.Tags))
	seen := make(map[string]struct{}, len(req.Tags))
	for _, t := range req.Tags {
		s := strings.TrimSpace(t)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		cleanTags = append(cleanTags, s)
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "add"
	}
	switch mode {
	case "add":
		return q.postTagsEndpoint(ctx, "/api/v2/torrents/addTags", norm, cleanTags)
	case "remove":
		return q.postTagsEndpoint(ctx, "/api/v2/torrents/removeTags", norm, cleanTags)
	case "set":
		// Clear existing tags on target torrents first, then apply desired tags.
		cur, err := q.ListTasks(ctx, vfsplugin.DownloaderListRequest{Hashes: norm})
		if err != nil {
			return err
		}
		existingSet := make(map[string]struct{})
		for _, t := range cur.Tasks {
			for _, tg := range t.Tags {
				if _, keep := seen[tg]; !keep {
					existingSet[tg] = struct{}{}
				}
			}
		}
		if len(existingSet) > 0 {
			toRemove := make([]string, 0, len(existingSet))
			for tg := range existingSet {
				toRemove = append(toRemove, tg)
			}
			if err := q.postTagsEndpoint(ctx, "/api/v2/torrents/removeTags", norm, toRemove); err != nil {
				return err
			}
		}
		return q.postTagsEndpoint(ctx, "/api/v2/torrents/addTags", norm, cleanTags)
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不支持的标签更新模式: %s", req.Mode)
	}
}

func (q *qbInstance) SetTaskLimits(ctx context.Context, req vfsplugin.DownloaderTaskLimitsRequest) error {
	norm := normalizeHashes(req.Hashes)
	if len(norm) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	postLimit := func(ep string, limit int64) error {
		if limit < 0 {
			limit = 0
		}
		form := neturl.Values{}
		form.Set("hashes", strings.Join(norm, "|"))
		form.Set("limit", strconv.FormatInt(limit, 10))
		encoded := form.Encode()
		resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+ep, strings.NewReader(encoded))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r, nil
		})
		if err != nil {
			return err
		}
		defer drainAndClose(resp.Body)
		if resp.StatusCode >= 400 {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "设置单任务限速失败: HTTP %d", resp.StatusCode)
		}
		return nil
	}
	if req.DownloadBPS != nil {
		if err := postLimit("/api/v2/torrents/setDownloadLimit", *req.DownloadBPS); err != nil {
			return err
		}
	}
	if req.UploadBPS != nil {
		if err := postLimit("/api/v2/torrents/setUploadLimit", *req.UploadBPS); err != nil {
			return err
		}
	}
	return nil
}

func (q *qbInstance) postForm(ctx context.Context, ep string, form neturl.Values, actionLabel string) error {
	encoded := form.Encode()
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+ep, strings.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r, nil
	})
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s失败: HTTP %d %s", actionLabel, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (q *qbInstance) SetTaskOptions(ctx context.Context, req vfsplugin.DownloaderTaskOptionsRequest) error {
	norm := normalizeHashes(req.Hashes)
	if len(norm) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	joined := strings.Join(norm, "|")
	if req.ForceStart != nil {
		form := neturl.Values{}
		form.Set("hashes", joined)
		form.Set("value", strconv.FormatBool(*req.ForceStart))
		if err := q.postForm(ctx, "/api/v2/torrents/setForceStart", form, "设置强制开始"); err != nil {
			return err
		}
	}
	if req.SuperSeeding != nil {
		form := neturl.Values{}
		form.Set("hashes", joined)
		form.Set("value", strconv.FormatBool(*req.SuperSeeding))
		if err := q.postForm(ctx, "/api/v2/torrents/setSuperSeeding", form, "设置超级做种"); err != nil {
			return err
		}
	}
	if req.AutoTMM != nil {
		form := neturl.Values{}
		form.Set("hashes", joined)
		form.Set("enable", strconv.FormatBool(*req.AutoTMM))
		if err := q.postForm(ctx, "/api/v2/torrents/setAutoManagement", form, "设置自动种子管理"); err != nil {
			return err
		}
	}
	if req.SequentialDownload != nil || req.FirstLastPiecePrio != nil {
		cur, err := q.ListTasks(ctx, vfsplugin.DownloaderListRequest{Hashes: norm})
		if err != nil {
			return err
		}
		if req.SequentialDownload != nil {
			var toToggle []string
			for _, t := range cur.Tasks {
				if t.SequentialDownload != *req.SequentialDownload {
					toToggle = append(toToggle, t.InfoHash)
				}
			}
			if len(toToggle) > 0 {
				form := neturl.Values{}
				form.Set("hashes", strings.Join(toToggle, "|"))
				if err := q.postForm(ctx, "/api/v2/torrents/toggleSequentialDownload", form, "切换顺序下载"); err != nil {
					return err
				}
			}
		}
		if req.FirstLastPiecePrio != nil {
			var toToggle []string
			for _, t := range cur.Tasks {
				if t.FirstLastPiecePrio != *req.FirstLastPiecePrio {
					toToggle = append(toToggle, t.InfoHash)
				}
			}
			if len(toToggle) > 0 {
				form := neturl.Values{}
				form.Set("hashes", strings.Join(toToggle, "|"))
				if err := q.postForm(ctx, "/api/v2/torrents/toggleFirstLastPiecePrio", form, "切换首尾块优先"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (q *qbInstance) SetQueuePosition(ctx context.Context, req vfsplugin.DownloaderQueueRequest) error {
	norm := normalizeHashes(req.Hashes)
	if len(norm) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	var ep string
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "top":
		ep = "/api/v2/torrents/topPrio"
	case "up":
		ep = "/api/v2/torrents/increasePrio"
	case "down":
		ep = "/api/v2/torrents/decreasePrio"
	case "bottom":
		ep = "/api/v2/torrents/bottomPrio"
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不支持的队列操作: %s", req.Action)
	}
	_, err := q.postHashesEndpoints(ctx, norm, []string{ep}, "调整队列顺序")
	return err
}

func (q *qbInstance) SetShareLimits(ctx context.Context, req vfsplugin.DownloaderShareLimitsRequest) error {
	norm := normalizeHashes(req.Hashes)
	if len(norm) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	ratioVal := -2.0
	if req.RatioLimit != nil {
		ratioVal = *req.RatioLimit
	}
	seedMinVal := int64(-2)
	if req.SeedingTimeLimitMin != nil {
		seedMinVal = *req.SeedingTimeLimitMin
	}
	form := neturl.Values{}
	form.Set("hashes", strings.Join(norm, "|"))
	form.Set("ratioLimit", strconv.FormatFloat(ratioVal, 'f', -1, 64))
	form.Set("seedingTimeLimit", strconv.FormatInt(seedMinVal, 10))
	form.Set("inactiveSeedingTimeLimit", "-2")
	return q.postForm(ctx, "/api/v2/torrents/setShareLimits", form, "设置保种上限")
}

func (q *qbInstance) ManageTrackers(ctx context.Context, req vfsplugin.DownloaderTrackersRequest) error {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "add":
		var clean []string
		for _, u := range req.URLs {
			if s := strings.TrimSpace(u); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) == 0 {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "至少需要提供一个 Tracker URL")
		}
		form := neturl.Values{}
		form.Set("hash", hash)
		form.Set("urls", strings.Join(clean, "\n"))
		return q.postForm(ctx, "/api/v2/torrents/addTrackers", form, "添加 Tracker")
	case "remove":
		var clean []string
		for _, u := range req.URLs {
			if s := strings.TrimSpace(u); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) == 0 {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "至少需要提供一个待删除的 Tracker URL")
		}
		form := neturl.Values{}
		form.Set("hash", hash)
		form.Set("urls", strings.Join(clean, "|"))
		return q.postForm(ctx, "/api/v2/torrents/removeTrackers", form, "删除 Tracker")
	case "edit":
		oldU := strings.TrimSpace(req.OldURL)
		newU := strings.TrimSpace(req.NewURL)
		if oldU == "" || newU == "" {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "原 Tracker URL 与新 Tracker URL 均不能为空")
		}
		form := neturl.Values{}
		form.Set("hash", hash)
		form.Set("origUrl", oldU)
		form.Set("newUrl", newU)
		return q.postForm(ctx, "/api/v2/torrents/editTracker", form, "修改 Tracker")
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不支持的 Tracker 操作: %s", req.Action)
	}
}

func (q *qbInstance) ReplaceTrackers(ctx context.Context, req vfsplugin.DownloaderReplaceTrackerRequest) (*vfsplugin.DownloaderReplaceTrackerResponse, error) {
	find := strings.TrimSpace(req.Find)
	if find == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "匹配关键字不能为空")
	}
	if find == req.Replace {
		return &vfsplugin.DownloaderReplaceTrackerResponse{}, nil
	}
	listRes, err := q.ListTasks(ctx, vfsplugin.DownloaderListRequest{Hashes: normalizeHashes(req.Hashes)})
	if err != nil {
		return nil, err
	}
	resp := &vfsplugin.DownloaderReplaceTrackerResponse{}
	tasks := listRes.Tasks
	if len(tasks) == 0 {
		return resp, nil
	}
	workers := 6
	if len(tasks) < workers {
		workers = len(tasks)
	}
	jobs := make(chan string, len(tasks))
	for _, task := range tasks {
		jobs <- task.InfoHash
	}
	close(jobs)

	var (
		wg            sync.WaitGroup
		matchedTasks  atomic.Int64
		updatedTracks atomic.Int64
		skippedTasks  atomic.Int64
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for hash := range jobs {
				if ctx.Err() != nil {
					skippedTasks.Add(1)
					continue
				}
				trackers, tErr := q.fetchTrackers(ctx, hash)
				if tErr != nil {
					skippedTasks.Add(1)
					continue
				}
				taskMatched := false
				for _, tr := range trackers {
					u := strings.TrimSpace(tr.URL)
					if u == "" || strings.HasPrefix(u, "**[") {
						continue
					}
					if !strings.Contains(u, find) {
						continue
					}
					nextURL := strings.ReplaceAll(u, find, req.Replace)
					if nextURL == u {
						continue
					}
					form := neturl.Values{}
					form.Set("hash", hash)
					form.Set("origUrl", u)
					form.Set("newUrl", nextURL)
					if err := q.postForm(ctx, "/api/v2/torrents/editTracker", form, "批量替换 Tracker"); err != nil {
						skippedTasks.Add(1)
						continue
					}
					taskMatched = true
					updatedTracks.Add(1)
				}
				if taskMatched {
					matchedTasks.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	resp.MatchedTasks = int(matchedTasks.Load())
	resp.UpdatedTracks = int(updatedTracks.Load())
	resp.SkippedTasks = int(skippedTasks.Load())
	return resp, nil
}

func (q *qbInstance) RecheckTask(ctx context.Context, req vfsplugin.DownloaderHashRequest) error {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	form := neturl.Values{}
	form.Set("hashes", hash)
	encoded := form.Encode()
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/torrents/recheck", strings.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r, nil
	})
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "触发任务校验失败: HTTP %d", resp.StatusCode)
	}
	q.invalidateCompletedFiles(hash)
	return nil
}

func (q *qbInstance) SetLocation(ctx context.Context, req vfsplugin.DownloaderMoveRequest) error {
	form := neturl.Values{}
	form.Set("hashes", strings.ToLower(strings.TrimSpace(req.InfoHash)))
	form.Set("location", strings.TrimSpace(req.SavePath))
	encoded := form.Encode()
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/torrents/setLocation", strings.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r, nil
	})
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "迁移任务目录失败: HTTP %d", resp.StatusCode)
	}
	return nil
}

func normalizeHashes(hashes []string) []string {
	out := make([]string, 0, len(hashes))
	seen := make(map[string]struct{}, len(hashes))
	for _, h := range hashes {
		n := strings.ToLower(strings.TrimSpace(h))
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out
}

func (q *qbInstance) DeleteTasks(ctx context.Context, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error) {
	hashes := normalizeHashes(req.Hashes)
	if len(hashes) == 0 {
		return &vfsplugin.DownloaderDeleteResponse{Deleted: 0}, nil
	}
	form := neturl.Values{}
	form.Set("hashes", strings.Join(hashes, "|"))
	if req.DeleteFiles {
		form.Set("deleteFiles", "true")
	} else {
		form.Set("deleteFiles", "false")
	}
	encoded := form.Encode()
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/torrents/delete", strings.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "删除任务失败: HTTP %d", resp.StatusCode)
	}
	q.invalidateCompletedFiles(hashes...)
	return &vfsplugin.DownloaderDeleteResponse{Deleted: len(hashes)}, nil
}

func (q *qbInstance) getAltSpeedMode(ctx context.Context) (*bool, error) {
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/transfer/speedLimitsMode", nil)
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取 qB 备用限速模式失败: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(string(raw))
	if mode == "1" {
		v := true
		return &v, nil
	}
	if mode == "0" {
		v := false
		return &v, nil
	}
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "qB 备用限速模式返回异常值: %q", mode)
}

func (q *qbInstance) GetLimits(ctx context.Context) (*vfsplugin.DownloaderLimits, error) {
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/app/preferences", nil)
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "读取 qB 限速配置失败: HTTP %d", resp.StatusCode)
	}
	var pref map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&pref); err != nil {
		return nil, err
	}
	out := &vfsplugin.DownloaderLimits{}
	if v, ok := asInt64(pref["dl_limit"]); ok {
		out.DownloadBPS = &v
	}
	if v, ok := asInt64(pref["up_limit"]); ok {
		out.UploadBPS = &v
	}
	if v, ok := asInt(pref["max_active_downloads"]); ok {
		out.MaxActiveDownloads = &v
	}
	if v, ok := asInt(pref["max_active_uploads"]); ok {
		out.MaxActiveUploads = &v
	}
	if v, ok := asInt(pref["max_active_torrents"]); ok {
		out.MaxActiveTorrents = &v
	}
	if alt, err := q.getAltSpeedMode(ctx); err == nil && alt != nil {
		out.AltSpeed = alt
	}
	return out, nil
}

func (q *qbInstance) SetLimits(ctx context.Context, req vfsplugin.DownloaderLimits) (*vfsplugin.DownloaderLimits, error) {
	patch := make(map[string]any)
	if req.DownloadBPS != nil {
		patch["dl_limit"] = *req.DownloadBPS
	}
	if req.UploadBPS != nil {
		patch["up_limit"] = *req.UploadBPS
	}
	if req.MaxActiveDownloads != nil {
		patch["max_active_downloads"] = *req.MaxActiveDownloads
	}
	if req.MaxActiveUploads != nil {
		patch["max_active_uploads"] = *req.MaxActiveUploads
	}
	if req.MaxActiveTorrents != nil {
		patch["max_active_torrents"] = *req.MaxActiveTorrents
	}
	if len(patch) > 0 {
		rawPatch, _ := json.Marshal(patch)
		form := neturl.Values{}
		form.Set("json", string(rawPatch))
		encoded := form.Encode()
		resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/app/setPreferences", strings.NewReader(encoded))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r, nil
		})
		if err != nil {
			return nil, err
		}
		drainAndClose(resp.Body)
		if resp.StatusCode >= 400 {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "更新 qB 限速配置失败: HTTP %d", resp.StatusCode)
		}
	}
	if req.AltSpeed != nil {
		curAlt, err := q.getAltSpeedMode(ctx)
		if err != nil {
			return nil, err
		}
		if curAlt != nil && *curAlt != *req.AltSpeed {
			resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
				return http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/transfer/toggleSpeedLimitsMode", nil)
			})
			if err != nil {
				return nil, err
			}
			drainAndClose(resp.Body)
			if resp.StatusCode >= 400 {
				return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "切换 qB 备用限速模式失败: HTTP %d", resp.StatusCode)
			}
		}
	}
	return q.GetLimits(ctx)
}

func normalizeQBState(raw string, progress float64) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "downloading", "forceddl", "metadl", "allocating":
		return "downloading"
	case "stalleddl":
		return "stalled"
	case "uploading", "forcedup", "stalledup", "queuedup":
		return "seeding"
	case "pauseddl", "stoppeddl", "pausedup", "stoppedup":
		if progress >= 0.9999 {
			return "completed"
		}
		return "paused"
	case "checkingdl", "checkingup", "checkingresumedata", "moving":
		return "checking"
	case "queueddl":
		return "queued"
	case "error", "missingfiles":
		return "error"
	default:
		if progress >= 0.9999 {
			return "completed"
		}
		return "unknown"
	}
}

func splitCSVTags(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func containsAllTags(actual []string, want map[string]struct{}) bool {
	if len(want) == 0 {
		return true
	}
	have := make(map[string]struct{}, len(actual))
	for _, t := range actual {
		have[strings.ToLower(t)] = struct{}{}
	}
	for k := range want {
		if _, ok := have[k]; !ok {
			return false
		}
	}
	return true
}

func asInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case float64:
		return int64(val), true
	case int64:
		return val, true
	case int:
		return int64(val), true
	default:
		return 0, false
	}
}

func asInt(v any) (int, bool) {
	n, ok := asInt64(v)
	return int(n), ok
}

func extraString(extra map[string]any, key string) string {
	if extra == nil {
		return ""
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func main() {
	vfsplugin.ServeCLI(&qbPlugin{})
}
