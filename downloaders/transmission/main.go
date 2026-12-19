package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const pluginVersion = "1.0.0"

type trPlugin struct{}

func (p *trPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          "transmission",
		Category:    vfsplugin.CategoryDownloader,
		DisplayName: "Transmission 下载器",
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
					Label:       "RPC 地址",
					Type:        "url",
					Required:    true,
					Placeholder: "http://127.0.0.1:9091/transmission/rpc",
				},
				{
					Key:         "username",
					Label:       "用户名",
					Type:        "text",
					Placeholder: "transmission",
				},
				{
					Key:   "password",
					Label: "密码",
					Type:  "password",
				},
				{
					Key:         "default_save_path",
					Label:       "默认下载目录（TR 视角）",
					Type:        "text",
					Placeholder: "/downloads/hexgate",
				},
				{
					Key:         "local_save_path",
					Label:       "本机对应路径（同路径留空）",
					Type:        "text",
					Placeholder: "与 TR 路径一致时留空即可",
					Help:        "仅当 Hexgate 与 TR 容器挂载路径不同时填写；留空则直接同路径读取，并在下载目录内自动同盘硬链暂存",
				},
			},
		},
	}
}

func (p *trPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "Transmission RPC 地址不能为空")
	}
	if strings.HasSuffix(baseURL, "/transmission") {
		baseURL += "/rpc"
	} else if !strings.HasSuffix(baseURL, "/rpc") {
		baseURL += "/transmission/rpc"
	}
	transport := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: cfg.InsecureTLS},
	}
	return &trInstance{
		BaseNonStorageInstance: vfsplugin.BaseNonStorageInstance{
			PluginKind: vfsplugin.Kind("transmission"),
			Name:       cfg.Name,
		},
		rpcURL:          baseURL,
		username:        strings.TrimSpace(cfg.Username),
		password:        cfg.Password,
		defaultSavePath: strings.TrimSpace(extraString(cfg.Extra, "default_save_path")),
		client:          &http.Client{Transport: transport, Timeout: 25 * time.Second},
	}, nil
}

type trInstance struct {
	vfsplugin.BaseNonStorageInstance
	rpcURL          string
	username        string
	password        string
	defaultSavePath string

	sidMu     sync.RWMutex
	sessionID string
	client    *http.Client

	listMu       sync.Mutex
	listInFlight chan struct{}
	listLastErr  error
	cachedByID   map[int]trTorrentJSON
	cachedOrder  []int
	lastFullSync time.Time
	lastSync     time.Time
	cacheGen     uint64
}

const (
	trListCoalesceTTL = 1200 * time.Millisecond
	trDeltaMaxGap     = 30 * time.Second
	trFullSyncMaxAge  = 5 * time.Minute
)

func drainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 64<<10))
	_ = rc.Close()
}

func (t *trInstance) invalidateListCache() {
	t.listMu.Lock()
	t.cacheGen++
	t.lastSync = time.Time{}
	t.lastFullSync = time.Time{}
	t.listMu.Unlock()
}

func (t *trInstance) Close() error {
	if t.client != nil && t.client.Transport != nil {
		if tr, ok := t.client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

type trRPCRequest struct {
	Method    string         `json:"method"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

func (t *trInstance) callRPC(ctx context.Context, method string, args map[string]any, out any) error {
	payload, err := json.Marshal(trRPCRequest{Method: method, Arguments: args})
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.rpcURL, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if t.username != "" || t.password != "" {
			req.SetBasicAuth(t.username, t.password)
		}
		t.sidMu.RLock()
		sid := t.sessionID
		t.sidMu.RUnlock()
		if sid != "" {
			req.Header.Set("X-Transmission-Session-Id", sid)
		}

		resp, err := t.client.Do(req)
		if err != nil {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "请求 Transmission 失败: %v", err)
		}
		if resp.StatusCode == http.StatusConflict {
			newSID := strings.TrimSpace(resp.Header.Get("X-Transmission-Session-Id"))
			drainAndClose(resp.Body)
			if newSID == "" {
				return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Transmission 未返回 Session ID")
			}
			t.sidMu.Lock()
			t.sessionID = newSID
			t.sidMu.Unlock()
			continue
		}
		defer drainAndClose(resp.Body)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "Transmission 认证失败: HTTP %d", resp.StatusCode)
		}
		if resp.StatusCode >= 400 {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Transmission RPC 失败: HTTP %d", resp.StatusCode)
		}

		// Single-pass JSON decode directly into `out` (avoiding json.RawMessage double-parse).
		var resultStr string
		if out != nil {
			env := struct {
				Result    string `json:"result"`
				Arguments any    `json:"arguments"`
			}{Arguments: out}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&env); err != nil {
				return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 Transmission RPC 响应失败: %v", err)
			}
			resultStr = env.Result
		} else {
			var env struct {
				Result string `json:"result"`
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&env); err != nil {
				return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 Transmission RPC 响应失败: %v", err)
			}
			resultStr = env.Result
		}
		if resultStr != "success" {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Transmission RPC 错误: %s", resultStr)
		}
		return nil
	}
	return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Transmission Session 握手重试超限")
}

func (t *trInstance) LoginCheck(ctx context.Context) error {
	_, err := t.GetDownloaderStatus(ctx)
	return err
}

func (t *trInstance) GetDownloaderStatus(ctx context.Context) (*vfsplugin.DownloaderStatusResponse, error) {
	var sess struct {
		Version     string `json:"version"`
		DownloadDir string `json:"download-dir"`
	}
	if err := t.callRPC(ctx, "session-get", nil, &sess); err != nil {
		return nil, err
	}
	savePath := t.defaultSavePath
	if savePath == "" {
		savePath = sess.DownloadDir
	}
	var freeBytes int64
	if savePath != "" {
		var fs struct {
			SizeBytes int64 `json:"size-bytes"`
		}
		if err := t.callRPC(ctx, "free-space", map[string]any{"path": savePath}, &fs); err == nil {
			freeBytes = fs.SizeBytes
		}
	}
	return &vfsplugin.DownloaderStatusResponse{
		OK:              true,
		Version:         sess.Version,
		FreeSpaceBytes:  freeBytes,
		DefaultSavePath: savePath,
		Message:         fmt.Sprintf("Transmission %s 连接正常", sess.Version),
	}, nil
}

func (t *trInstance) SubmitDownload(ctx context.Context, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error) {
	args := map[string]any{}
	infoHash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if strings.ToLower(strings.TrimSpace(req.Kind)) == "torrent" || strings.TrimSpace(req.PayloadB64) != "" {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.PayloadB64))
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的 payload_b64: %v", err)
		}
		meta, err := vfsplugin.ParseTorrentMeta(raw)
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "种子 Bencode 校验失败: %v", err)
		}
		if infoHash == "" {
			infoHash = meta.InfoHash
		}
		args["metainfo"] = strings.TrimSpace(req.PayloadB64)
	} else if strings.TrimSpace(req.Magnet) != "" {
		if infoHash == "" {
			infoHash = vfsplugin.ExtractMagnetInfoHash(req.Magnet)
		}
		args["filename"] = strings.TrimSpace(req.Magnet)
	} else {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "提交下载必须提供 payload_b64 或 magnet")
	}

	savePath := strings.TrimSpace(req.SavePath)
	if savePath == "" {
		savePath = t.defaultSavePath
	}
	if savePath != "" {
		args["download-dir"] = savePath
	}
	if req.Paused {
		args["paused"] = true
	}
	if len(req.Tags) > 0 {
		args["labels"] = req.Tags
	}

	var res struct {
		TorrentAdded     *trAdded `json:"torrent-added"`
		TorrentDuplicate *trAdded `json:"torrent-duplicate"`
	}
	if err := t.callRPC(ctx, "torrent-add", args, &res); err != nil {
		return nil, err
	}
	applyPostAdd := func(added *trAdded) error {
		if added == nil {
			return nil
		}
		setArgs := map[string]any{}
		if added.ID > 0 {
			setArgs["ids"] = []int{added.ID}
		} else if strings.TrimSpace(added.HashString) != "" {
			setArgs["ids"] = []string{strings.ToLower(strings.TrimSpace(added.HashString))}
		} else {
			return nil
		}
		hasPatch := false
		if len(req.Tags) > 0 {
			setArgs["labels"] = req.Tags
			hasPatch = true
		}
		if req.DownloadLimit > 0 {
			kb := req.DownloadLimit / 1000
			if kb < 1 {
				kb = 1
			}
			setArgs["downloadLimited"] = true
			setArgs["downloadLimit"] = kb
			hasPatch = true
		}
		if req.UploadLimit > 0 {
			kb := req.UploadLimit / 1000
			if kb < 1 {
				kb = 1
			}
			setArgs["uploadLimited"] = true
			setArgs["uploadLimit"] = kb
			hasPatch = true
		}
		if hasPatch {
			return t.callRPC(ctx, "torrent-set", setArgs, nil)
		}
		return nil
	}
	if res.TorrentDuplicate != nil {
		return &vfsplugin.DownloaderSubmitResponse{
			InfoHash:      strings.ToLower(res.TorrentDuplicate.HashString),
			Name:          res.TorrentDuplicate.Name,
			AlreadyExists: true,
		}, nil
	}
	if res.TorrentAdded != nil {
		t.invalidateListCache()
		if err := applyPostAdd(res.TorrentAdded); err != nil {
			return nil, fmt.Errorf("提交种子成功但应用标签/限速失败: %w", err)
		}
		t.invalidateListCache()
		return &vfsplugin.DownloaderSubmitResponse{
			InfoHash:      strings.ToLower(res.TorrentAdded.HashString),
			Name:          res.TorrentAdded.Name,
			AlreadyExists: false,
		}, nil
	}
	return &vfsplugin.DownloaderSubmitResponse{InfoHash: infoHash}, nil
}

type trAdded struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	HashString string `json:"hashString"`
}

type trPeerJSON struct {
	Address      string  `json:"address"`
	Port         int     `json:"port"`
	ClientName   string  `json:"clientName"`
	Progress     float64 `json:"progress"`
	RateToClient int64   `json:"rateToClient"`
	RateToPeer   int64   `json:"rateToPeer"`
	FlagStr      string  `json:"flagStr"`
	IsUTP        bool    `json:"isUTP"`
	IsEncrypted  bool    `json:"isEncrypted"`
}

type trTorrentJSON struct {
	ID                 int      `json:"id"`
	HashString         string   `json:"hashString"`
	Name               string   `json:"name"`
	Status             int      `json:"status"`
	PercentDone        float64  `json:"percentDone"`
	TotalSize          int64    `json:"totalSize"`
	DownloadedEver     int64    `json:"downloadedEver"`
	UploadedEver       int64    `json:"uploadedEver"`
	RateDownload       int64    `json:"rateDownload"`
	RateUpload         int64    `json:"rateUpload"`
	ETA                int64    `json:"eta"`
	PeersSendingToUs   int      `json:"peersSendingToUs"`
	PeersGettingFromUs int      `json:"peersGettingFromUs"`
	UploadRatio        float64  `json:"uploadRatio"`
	SecondsSeeding     int64    `json:"secondsSeeding"`
	DownloadDir        string   `json:"downloadDir"`
	DownloadLimited    bool     `json:"downloadLimited"`
	DownloadLimit      int64    `json:"downloadLimit"`
	UploadLimited      bool     `json:"uploadLimited"`
	UploadLimit        int64    `json:"uploadLimit"`
	QueuePosition      int      `json:"queuePosition"`
	SequentialDownload bool     `json:"sequentialDownload"`
	SeedRatioMode      int      `json:"seedRatioMode"`
	SeedRatioLimit     float64  `json:"seedRatioLimit"`
	SeedIdleMode       int      `json:"seedIdleMode"`
	SeedIdleLimit      int64    `json:"seedIdleLimit"`
	Labels             []string `json:"labels"`
	AddedDate          int64    `json:"addedDate"`
	DoneDate           int64    `json:"doneDate"`
	ErrorString        string   `json:"errorString"`
	Trackers           []struct {
		ID       int    `json:"id"`
		Announce string `json:"announce"`
	} `json:"trackers"`
	TrackerStats []struct {
		Announce              string `json:"announce"`
		AnnounceState         int    `json:"announceState"`
		LastAnnounceSucceeded bool   `json:"lastAnnounceSucceeded"`
		LastAnnounceResult    string `json:"lastAnnounceResult"`
		SeederCount           int    `json:"seederCount"`
		LeecherCount          int    `json:"leecherCount"`
		LastAnnouncePeerCount int    `json:"lastAnnouncePeerCount"`
	} `json:"trackerStats"`
	Peers []trPeerJSON `json:"peers"`
	Files []struct {
		Name           string `json:"name"`
		Length         int64  `json:"length"`
		BytesCompleted int64  `json:"bytesCompleted"`
	} `json:"files"`
	FileStats []struct {
		Wanted   bool `json:"wanted"`
		Priority int  `json:"priority"`
	} `json:"fileStats"`
}

func (t *trInstance) GetTorrent(ctx context.Context, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error) {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	res, err := t.listTasksWithOptions(ctx, vfsplugin.DownloaderListRequest{
		Hashes:       []string{hash},
		IncludeFiles: req.IncludeFiles,
	}, req.IncludeTrackers, req.IncludePeers)
	if err != nil {
		return nil, err
	}
	if len(res.Tasks) == 0 {
		return nil, nil
	}
	task := res.Tasks[0]
	return &task, nil
}

func (t *trInstance) ListTasks(ctx context.Context, req vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error) {
	return t.listTasksWithOptions(ctx, req, false, false)
}

var trBaseListFields = []string{
	"id", "hashString", "name", "status", "percentDone", "totalSize",
	"downloadedEver", "uploadedEver", "rateDownload", "rateUpload", "eta",
	"peersSendingToUs", "peersGettingFromUs", "uploadRatio",
	"secondsSeeding", "downloadDir", "downloadLimited", "downloadLimit",
	"uploadLimited", "uploadLimit", "queuePosition", "sequentialDownload",
	"seedRatioMode", "seedRatioLimit", "seedIdleMode", "seedIdleLimit",
	"labels", "addedDate", "doneDate", "errorString", "trackers",
}

func (t *trInstance) snapshotCachedTorrentsLocked() []trTorrentJSON {
	out := make([]trTorrentJSON, 0, len(t.cachedOrder))
	for _, id := range t.cachedOrder {
		if rt, ok := t.cachedByID[id]; ok {
			out = append(out, rt)
		}
	}
	return out
}

func (t *trInstance) fetchBaseTorrentsCached(ctx context.Context) ([]trTorrentJSON, error) {
	t.listMu.Lock()
	now := time.Now()
	if t.cachedByID != nil && !t.lastFullSync.IsZero() && now.Sub(t.lastFullSync) < trFullSyncMaxAge && now.Sub(t.lastSync) < trListCoalesceTTL {
		snap := t.snapshotCachedTorrentsLocked()
		t.listMu.Unlock()
		return snap, nil
	}
	if ch := t.listInFlight; ch != nil {
		t.listMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		}
		t.listMu.Lock()
		err := t.listLastErr
		var snap []trTorrentJSON
		if err == nil && t.cachedByID != nil {
			snap = t.snapshotCachedTorrentsLocked()
		}
		t.listMu.Unlock()
		if err != nil {
			return nil, err
		}
		return snap, nil
	}
	inFlight := make(chan struct{})
	t.listInFlight = inFlight
	gen := t.cacheGen
	useDelta := t.cachedByID != nil &&
		!t.lastSync.IsZero() && now.Sub(t.lastSync) < trDeltaMaxGap &&
		!t.lastFullSync.IsZero() && now.Sub(t.lastFullSync) < trFullSyncMaxAge
	t.listMu.Unlock()

	type rpcResult struct {
		snap []trTorrentJSON
		err  error
	}
	resCh := make(chan rpcResult, 1)
	rpcCtx, rpcCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)

	go func() {
		defer rpcCancel()
		args := map[string]any{"fields": trBaseListFields}
		if useDelta {
			args["ids"] = "recently-active"
		}
		var out struct {
			Torrents []trTorrentJSON `json:"torrents"`
			Removed  []int           `json:"removed"`
		}
		err := t.callRPC(rpcCtx, "torrent-get", args, &out)

		t.listMu.Lock()
		t.listLastErr = err
		var snap []trTorrentJSON
		if err == nil {
			doneAt := time.Now()
			if t.cacheGen == gen {
				if !useDelta || t.cachedByID == nil {
					nextMap := make(map[int]trTorrentJSON, len(out.Torrents))
					nextOrder := make([]int, 0, len(out.Torrents))
					for _, rt := range out.Torrents {
						nextMap[rt.ID] = rt
						nextOrder = append(nextOrder, rt.ID)
					}
					t.cachedByID = nextMap
					t.cachedOrder = nextOrder
					t.lastFullSync = doneAt
				} else {
					if len(out.Removed) > 0 {
						removedSet := make(map[int]struct{}, len(out.Removed))
						for _, id := range out.Removed {
							delete(t.cachedByID, id)
							removedSet[id] = struct{}{}
						}
						kept := t.cachedOrder[:0]
						for _, id := range t.cachedOrder {
							if _, rm := removedSet[id]; !rm {
								kept = append(kept, id)
							}
						}
						t.cachedOrder = kept
					}
					for _, rt := range out.Torrents {
						if _, exists := t.cachedByID[rt.ID]; !exists {
							t.cachedOrder = append(t.cachedOrder, rt.ID)
						}
						t.cachedByID[rt.ID] = rt
					}
				}
				t.lastSync = doneAt
				snap = t.snapshotCachedTorrentsLocked()
			} else if !useDelta {
				// A mutation invalidated cache while this full sync was in flight; return the fetched
				// snapshot to current callers without writing stale pre-mutation state into cache.
				snap = append([]trTorrentJSON(nil), out.Torrents...)
			} else if t.cachedByID != nil {
				snap = t.snapshotCachedTorrentsLocked()
			}
		}
		if t.listInFlight == inFlight {
			t.listInFlight = nil
		}
		close(inFlight)
		t.listMu.Unlock()

		resCh <- rpcResult{snap: snap, err: err}
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-resCh:
		if res.err != nil {
			return nil, res.err
		}
		return res.snap, nil
	}
}

func (t *trInstance) listTasksWithOptions(ctx context.Context, req vfsplugin.DownloaderListRequest, includeTrackers, includePeers bool) (*vfsplugin.DownloaderListResponse, error) {
	var rawTorrents []trTorrentJSON
	if len(req.Hashes) == 0 && !req.IncludeFiles && !includeTrackers && !includePeers {
		var err error
		rawTorrents, err = t.fetchBaseTorrentsCached(ctx)
		if err != nil {
			return nil, err
		}
	} else {
		fields := make([]string, len(trBaseListFields), len(trBaseListFields)+4)
		copy(fields, trBaseListFields)
		if req.IncludeFiles {
			fields = append(fields, "files", "fileStats")
		}
		if includeTrackers {
			fields = append(fields, "trackerStats")
		}
		if includePeers {
			fields = append(fields, "peers")
		}
		args := map[string]any{"fields": fields}
		if len(req.Hashes) > 0 {
			args["ids"] = req.Hashes
		}
		var out struct {
			Torrents []trTorrentJSON `json:"torrents"`
		}
		if err := t.callRPC(ctx, "torrent-get", args, &out); err != nil {
			return nil, err
		}
		rawTorrents = out.Torrents
	}

	requiredTags := make(map[string]struct{}, len(req.Tags))
	for _, tg := range req.Tags {
		if s := strings.TrimSpace(tg); s != "" {
			requiredTags[strings.ToLower(s)] = struct{}{}
		}
	}

	tasks := make([]vfsplugin.DownloaderTask, 0, len(rawTorrents))
	for _, rt := range rawTorrents {
		if len(requiredTags) > 0 && !containsAllTags(rt.Labels, requiredTags) {
			continue
		}
		var primaryTracker string
		if len(rt.Trackers) > 0 {
			primaryTracker = rt.Trackers[0].Announce
		}
		var dlLimit, upLimit int64
		if rt.DownloadLimited && rt.DownloadLimit > 0 {
			dlLimit = rt.DownloadLimit * 1000
		}
		if rt.UploadLimited && rt.UploadLimit > 0 {
			upLimit = rt.UploadLimit * 1000
		}
		eta := rt.ETA
		if eta < 0 {
			eta = -1
		}
		ratioLim := -2.0
		switch rt.SeedRatioMode {
		case 1:
			ratioLim = rt.SeedRatioLimit
		case 2:
			ratioLim = -1
		}
		seedIdleLim := int64(-2)
		switch rt.SeedIdleMode {
		case 1:
			seedIdleLim = rt.SeedIdleLimit
		case 2:
			seedIdleLim = -1
		}
		task := vfsplugin.DownloaderTask{
			InfoHash:            strings.ToLower(strings.TrimSpace(rt.HashString)),
			Name:                rt.Name,
			RootName:            rt.Name,
			State:               normalizeTRState(rt.Status, rt.PercentDone, rt.ErrorString),
			Progress:            rt.PercentDone,
			TotalSize:           rt.TotalSize,
			DownloadedBytes:     rt.DownloadedEver,
			UploadedBytes:       rt.UploadedEver,
			DownloadSpeed:       rt.RateDownload,
			UploadSpeed:         rt.RateUpload,
			ETA:                 eta,
			NumSeeds:            rt.PeersSendingToUs,
			NumLeechs:           rt.PeersGettingFromUs,
			Ratio:               rt.UploadRatio,
			SeedingTimeSec:      rt.SecondsSeeding,
			SavePath:            rt.DownloadDir,
			ContentPath:         path.Join(rt.DownloadDir, rt.Name),
			Tags:                rt.Labels,
			Tracker:             primaryTracker,
			DownloadLimit:       dlLimit,
			UploadLimit:         upLimit,
			QueuePosition:       rt.QueuePosition,
			SequentialDownload:  rt.SequentialDownload,
			RatioLimit:          &ratioLim,
			SeedingTimeLimitMin: &seedIdleLim,
			AddedAt:             rt.AddedDate,
			CompletedAt:         rt.DoneDate,
			ErrorMessage:        rt.ErrorString,
		}
		if includePeers && len(rt.Peers) > 0 {
			peers := make([]vfsplugin.DownloaderPeer, 0, len(rt.Peers))
			for _, p := range rt.Peers {
				conn := "TCP"
				if p.IsUTP {
					conn = "uTP"
				}
				if p.IsEncrypted {
					conn += " (Enc)"
				}
				peers = append(peers, vfsplugin.DownloaderPeer{
					IP:            p.Address,
					Port:          p.Port,
					Client:        p.ClientName,
					Progress:      p.Progress,
					DownloadSpeed: p.RateToClient,
					UploadSpeed:   p.RateToPeer,
					Flags:         strings.TrimSpace(p.FlagStr),
					Connection:    conn,
				})
			}
			sort.Slice(peers, func(i, j int) bool {
				si := peers[i].DownloadSpeed + peers[i].UploadSpeed
				sj := peers[j].DownloadSpeed + peers[j].UploadSpeed
				if si != sj {
					return si > sj
				}
				return peers[i].IP < peers[j].IP
			})
			task.Peers = peers
		}
		if includeTrackers && len(rt.TrackerStats) > 0 {
			trackers := make([]vfsplugin.DownloaderTracker, 0, len(rt.TrackerStats))
			for _, ts := range rt.TrackerStats {
				st := "not_contacted"
				if ts.LastAnnounceSucceeded {
					st = "working"
				} else if strings.TrimSpace(ts.LastAnnounceResult) != "" {
					st = "error"
				} else if ts.AnnounceState == 2 || ts.AnnounceState == 3 {
					st = "updating"
				}
				trackers = append(trackers, vfsplugin.DownloaderTracker{
					URL:        ts.Announce,
					Status:     st,
					NumPeers:   ts.LastAnnouncePeerCount,
					NumSeeds:   ts.SeederCount,
					NumLeeches: ts.LeecherCount,
					Message:    ts.LastAnnounceResult,
				})
			}
			task.Trackers = trackers
		}
		if req.IncludeFiles && len(rt.Files) > 0 {
			files := make([]vfsplugin.DownloaderFile, 0, len(rt.Files))
			for i, f := range rt.Files {
				var prog float64
				if f.Length > 0 {
					prog = float64(f.BytesCompleted) / float64(f.Length)
				}
				wanted := true
				prio := 0
				if i < len(rt.FileStats) {
					wanted = rt.FileStats[i].Wanted
					prio = rt.FileStats[i].Priority
				}
				files = append(files, vfsplugin.DownloaderFile{
					Index:    i,
					Name:     f.Name,
					Size:     f.Length,
					Progress: prog,
					Priority: prio,
					Selected: wanted,
				})
			}
			task.Files = files
		}
		tasks = append(tasks, task)
	}
	return &vfsplugin.DownloaderListResponse{Tasks: tasks}, nil
}

func (t *trInstance) SetFileSelection(ctx context.Context, req vfsplugin.DownloaderSelectFilesRequest) (*vfsplugin.DownloaderSelectFilesResponse, error) {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	task, err := t.GetTorrent(ctx, vfsplugin.DownloaderGetRequest{InfoHash: hash, IncludeFiles: true})
	if err != nil {
		return nil, err
	}
	if task == nil || len(task.Files) == 0 {
		return &vfsplugin.DownloaderSelectFilesResponse{OK: true, Changed: false}, nil
	}
	want := make(map[int]struct{}, len(req.SelectedIndices))
	for _, idx := range req.SelectedIndices {
		want[idx] = struct{}{}
	}
	var wantedIDs, unwantedIDs []int
	for _, f := range task.Files {
		_, shouldSelect := want[f.Index]
		if shouldSelect && !f.Selected {
			wantedIDs = append(wantedIDs, f.Index)
		} else if !shouldSelect && f.Selected {
			unwantedIDs = append(unwantedIDs, f.Index)
		}
	}
	if len(wantedIDs) == 0 && len(unwantedIDs) == 0 {
		return &vfsplugin.DownloaderSelectFilesResponse{OK: true, Changed: false}, nil
	}
	args := map[string]any{"ids": []string{hash}}
	if len(wantedIDs) > 0 {
		args["files-wanted"] = wantedIDs
	}
	if len(unwantedIDs) > 0 {
		args["files-unwanted"] = unwantedIDs
	}
	if err := t.callRPC(ctx, "torrent-set", args, nil); err != nil {
		return nil, err
	}
	t.invalidateListCache()
	return &vfsplugin.DownloaderSelectFilesResponse{OK: true, Changed: true}, nil
}

func (t *trInstance) ResumeTask(ctx context.Context, req vfsplugin.DownloaderHashRequest) error {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	if err := t.callRPC(ctx, "torrent-start", map[string]any{"ids": []string{hash}}, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func normalizeTRHashes(hashes []string) []string {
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

func (t *trInstance) ResumeTasks(ctx context.Context, req vfsplugin.DownloaderHashesRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	if err := t.callRPC(ctx, "torrent-start", map[string]any{"ids": ids}, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) PauseTasks(ctx context.Context, req vfsplugin.DownloaderHashesRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	if err := t.callRPC(ctx, "torrent-stop", map[string]any{"ids": ids}, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) ReannounceTasks(ctx context.Context, req vfsplugin.DownloaderHashesRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	return t.callRPC(ctx, "torrent-reannounce", map[string]any{"ids": ids}, nil)
}

func (t *trInstance) SetCategory(_ context.Context, _ vfsplugin.DownloaderSetCategoryRequest) error {
	return vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "Transmission 不支持分类，请改用标签管理")
}

func (t *trInstance) UpdateTags(ctx context.Context, req vfsplugin.DownloaderTagsRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	cleanTags := make([]string, 0, len(req.Tags))
	seen := make(map[string]struct{}, len(req.Tags))
	for _, tg := range req.Tags {
		s := strings.TrimSpace(tg)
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
	if mode == "set" {
		if err := t.callRPC(ctx, "torrent-set", map[string]any{
			"ids":    ids,
			"labels": cleanTags,
		}, nil); err != nil {
			return err
		}
		t.invalidateListCache()
		return nil
	}
	if mode != "add" && mode != "remove" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不支持的标签更新模式: %s", req.Mode)
	}
	cur, err := t.ListTasks(ctx, vfsplugin.DownloaderListRequest{Hashes: ids})
	if err != nil {
		return err
	}
	// Group hashes by canonicalized target label set to collapse N RPCs into O(unique label sets).
	type labelBatch struct {
		labels []string
		hashes []string
	}
	batches := make(map[string]*labelBatch)
	order := make([]string, 0, len(cur.Tasks))
	for _, task := range cur.Tasks {
		next := make([]string, 0, len(task.Tags)+len(cleanTags))
		have := make(map[string]struct{}, len(task.Tags))
		for _, tg := range task.Tags {
			if mode == "remove" {
				if _, rm := seen[tg]; rm {
					continue
				}
			}
			if _, dup := have[tg]; !dup {
				have[tg] = struct{}{}
				next = append(next, tg)
			}
		}
		if mode == "add" {
			for _, tg := range cleanTags {
				if _, dup := have[tg]; !dup {
					have[tg] = struct{}{}
					next = append(next, tg)
				}
			}
		}
		// Skip RPC if labels did not change at all.
		if len(next) == len(task.Tags) {
			same := true
			for i := range next {
				if next[i] != task.Tags[i] {
					same = false
					break
				}
			}
			if same {
				continue
			}
		}
		keyParts := make([]string, len(next))
		copy(keyParts, next)
		sort.Strings(keyParts)
		key := strings.Join(keyParts, "\x00")
		b, ok := batches[key]
		if !ok {
			b = &labelBatch{labels: next}
			batches[key] = b
			order = append(order, key)
		}
		b.hashes = append(b.hashes, task.InfoHash)
	}
	for idx, key := range order {
		b := batches[key]
		if err := t.callRPC(ctx, "torrent-set", map[string]any{
			"ids":    b.hashes,
			"labels": b.labels,
		}, nil); err != nil {
			if idx > 0 {
				t.invalidateListCache()
			}
			return err
		}
	}
	if len(order) > 0 {
		t.invalidateListCache()
	}
	return nil
}

func (t *trInstance) SetTaskLimits(ctx context.Context, req vfsplugin.DownloaderTaskLimitsRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	args := map[string]any{"ids": ids}
	if req.DownloadBPS != nil {
		if *req.DownloadBPS > 0 {
			kb := *req.DownloadBPS / 1000
			if kb < 1 {
				kb = 1
			}
			args["downloadLimited"] = true
			args["downloadLimit"] = kb
		} else {
			args["downloadLimited"] = false
		}
	}
	if req.UploadBPS != nil {
		if *req.UploadBPS > 0 {
			kb := *req.UploadBPS / 1000
			if kb < 1 {
				kb = 1
			}
			args["uploadLimited"] = true
			args["uploadLimit"] = kb
		} else {
			args["uploadLimited"] = false
		}
	}
	if len(args) <= 1 {
		return nil
	}
	if err := t.callRPC(ctx, "torrent-set", args, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) SetTaskOptions(ctx context.Context, req vfsplugin.DownloaderTaskOptionsRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	applied := false
	if req.ForceStart != nil {
		method := "torrent-start"
		if *req.ForceStart {
			method = "torrent-start-now"
		}
		if err := t.callRPC(ctx, method, map[string]any{"ids": ids}, nil); err != nil {
			return err
		}
		applied = true
	}
	if req.SequentialDownload != nil {
		if err := t.callRPC(ctx, "torrent-set", map[string]any{
			"ids":                ids,
			"sequentialDownload": *req.SequentialDownload,
		}, nil); err != nil {
			if applied {
				t.invalidateListCache()
			}
			return err
		}
		applied = true
	}
	if !applied {
		return vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "Transmission 仅支持强制开始与顺序下载，不支持首尾块优先 / 超级做种 / AutoTMM")
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) SetQueuePosition(ctx context.Context, req vfsplugin.DownloaderQueueRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	var method string
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "top":
		method = "queue-move-top"
	case "up":
		method = "queue-move-up"
	case "down":
		method = "queue-move-down"
	case "bottom":
		method = "queue-move-bottom"
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不支持的队列操作: %s", req.Action)
	}
	if err := t.callRPC(ctx, method, map[string]any{"ids": ids}, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) SetShareLimits(ctx context.Context, req vfsplugin.DownloaderShareLimitsRequest) error {
	ids := normalizeTRHashes(req.Hashes)
	if len(ids) == 0 {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "hashes 不能为空")
	}
	args := map[string]any{"ids": ids}
	if req.RatioLimit != nil {
		v := *req.RatioLimit
		switch {
		case v <= -1.5:
			args["seedRatioMode"] = 0
		case v < 0:
			args["seedRatioMode"] = 2
		default:
			args["seedRatioMode"] = 1
			args["seedRatioLimit"] = v
		}
	}
	if req.SeedingTimeLimitMin != nil {
		v := *req.SeedingTimeLimitMin
		switch {
		case v <= -2:
			args["seedIdleMode"] = 0
		case v < 0:
			args["seedIdleMode"] = 2
		default:
			args["seedIdleMode"] = 1
			args["seedIdleLimit"] = v
		}
	}
	if len(args) <= 1 {
		return nil
	}
	if err := t.callRPC(ctx, "torrent-set", args, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) ManageTrackers(ctx context.Context, req vfsplugin.DownloaderTrackersRequest) error {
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
		if err := t.callRPC(ctx, "torrent-set", map[string]any{
			"ids":        []string{hash},
			"trackerAdd": clean,
		}, nil); err != nil {
			return err
		}
		t.invalidateListCache()
		return nil
	case "remove", "edit":
		var out struct {
			Torrents []trTorrentJSON `json:"torrents"`
		}
		if err := t.callRPC(ctx, "torrent-get", map[string]any{
			"ids":    []string{hash},
			"fields": []string{"hashString", "trackers"},
		}, &out); err != nil {
			return err
		}
		if len(out.Torrents) == 0 {
			return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "任务不存在: %s", hash)
		}
		trackers := out.Torrents[0].Trackers
		if action == "remove" {
			want := make(map[string]struct{}, len(req.URLs))
			for _, u := range req.URLs {
				if s := strings.TrimSpace(u); s != "" {
					want[s] = struct{}{}
				}
			}
			var removeIDs []int
			for _, tr := range trackers {
				if _, hit := want[strings.TrimSpace(tr.Announce)]; hit {
					removeIDs = append(removeIDs, tr.ID)
				}
			}
			if len(removeIDs) == 0 {
				return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "未找到匹配的 Tracker")
			}
			if err := t.callRPC(ctx, "torrent-set", map[string]any{
				"ids":           []string{hash},
				"trackerRemove": removeIDs,
			}, nil); err != nil {
				return err
			}
			t.invalidateListCache()
			return nil
		}
		oldU := strings.TrimSpace(req.OldURL)
		newU := strings.TrimSpace(req.NewURL)
		if oldU == "" || newU == "" {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "原 Tracker URL 与新 Tracker URL 均不能为空")
		}
		var replacePairs []any
		for _, tr := range trackers {
			if strings.TrimSpace(tr.Announce) == oldU {
				replacePairs = append(replacePairs, tr.ID, newU)
			}
		}
		if len(replacePairs) == 0 {
			return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "未找到待修改的 Tracker")
		}
		if err := t.callRPC(ctx, "torrent-set", map[string]any{
			"ids":            []string{hash},
			"trackerReplace": replacePairs,
		}, nil); err != nil {
			return err
		}
		t.invalidateListCache()
		return nil
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不支持的 Tracker 操作: %s", req.Action)
	}
}

func (t *trInstance) ReplaceTrackers(ctx context.Context, req vfsplugin.DownloaderReplaceTrackerRequest) (*vfsplugin.DownloaderReplaceTrackerResponse, error) {
	find := strings.TrimSpace(req.Find)
	if find == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "匹配关键字不能为空")
	}
	if find == req.Replace {
		return &vfsplugin.DownloaderReplaceTrackerResponse{}, nil
	}
	args := map[string]any{
		"fields": []string{"hashString", "trackers"},
	}
	if norm := normalizeTRHashes(req.Hashes); len(norm) > 0 {
		args["ids"] = norm
	}
	var out struct {
		Torrents []trTorrentJSON `json:"torrents"`
	}
	if err := t.callRPC(ctx, "torrent-get", args, &out); err != nil {
		return nil, err
	}
	type replaceJob struct {
		hash    string
		pairs   []any
		updated int
	}
	var jobsList []replaceJob
	for _, rt := range out.Torrents {
		var replacePairs []any
		updated := 0
		for _, tr := range rt.Trackers {
			u := strings.TrimSpace(tr.Announce)
			if u == "" || !strings.Contains(u, find) {
				continue
			}
			nextURL := strings.ReplaceAll(u, find, req.Replace)
			if nextURL == u {
				continue
			}
			replacePairs = append(replacePairs, tr.ID, nextURL)
			updated++
		}
		if updated == 0 {
			continue
		}
		jobsList = append(jobsList, replaceJob{
			hash:    strings.ToLower(strings.TrimSpace(rt.HashString)),
			pairs:   replacePairs,
			updated: updated,
		})
	}
	resp := &vfsplugin.DownloaderReplaceTrackerResponse{}
	if len(jobsList) == 0 {
		return resp, nil
	}
	workers := 6
	if len(jobsList) < workers {
		workers = len(jobsList)
	}
	jobs := make(chan replaceJob, len(jobsList))
	for _, jb := range jobsList {
		jobs <- jb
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
			for jb := range jobs {
				if ctx.Err() != nil {
					skippedTasks.Add(1)
					continue
				}
				if err := t.callRPC(ctx, "torrent-set", map[string]any{
					"ids":            []string{jb.hash},
					"trackerReplace": jb.pairs,
				}, nil); err != nil {
					skippedTasks.Add(1)
					continue
				}
				matchedTasks.Add(1)
				updatedTracks.Add(int64(jb.updated))
			}
		}()
	}
	wg.Wait()
	resp.MatchedTasks = int(matchedTasks.Load())
	resp.UpdatedTracks = int(updatedTracks.Load())
	resp.SkippedTasks = int(skippedTasks.Load())
	if resp.MatchedTasks > 0 {
		t.invalidateListCache()
	}
	return resp, nil
}

func (t *trInstance) RecheckTask(ctx context.Context, req vfsplugin.DownloaderHashRequest) error {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	if err := t.callRPC(ctx, "torrent-verify", map[string]any{"ids": []string{hash}}, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) SetLocation(ctx context.Context, req vfsplugin.DownloaderMoveRequest) error {
	if err := t.callRPC(ctx, "torrent-set-location", map[string]any{
		"ids":      []string{strings.ToLower(strings.TrimSpace(req.InfoHash))},
		"location": strings.TrimSpace(req.SavePath),
		"move":     true,
	}, nil); err != nil {
		return err
	}
	t.invalidateListCache()
	return nil
}

func (t *trInstance) DeleteTasks(ctx context.Context, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error) {
	if len(req.Hashes) == 0 {
		return &vfsplugin.DownloaderDeleteResponse{Deleted: 0}, nil
	}
	if err := t.callRPC(ctx, "torrent-remove", map[string]any{
		"ids":               req.Hashes,
		"delete-local-data": req.DeleteFiles,
	}, nil); err != nil {
		return nil, err
	}
	t.invalidateListCache()
	return &vfsplugin.DownloaderDeleteResponse{Deleted: len(req.Hashes)}, nil
}

func (t *trInstance) GetLimits(ctx context.Context) (*vfsplugin.DownloaderLimits, error) {
	var sess struct {
		SpeedLimitDown        int64 `json:"speed-limit-down"`
		SpeedLimitDownEnabled bool  `json:"speed-limit-down-enabled"`
		SpeedLimitUp          int64 `json:"speed-limit-up"`
		SpeedLimitUpEnabled   bool  `json:"speed-limit-up-enabled"`
		AltSpeedEnabled       bool  `json:"alt-speed-enabled"`
		DownloadQueueSize     int   `json:"download-queue-size"`
		SeedQueueSize         int   `json:"seed-queue-size"`
	}
	if err := t.callRPC(ctx, "session-get", nil, &sess); err != nil {
		return nil, err
	}
	var dlBPS, upBPS int64
	if sess.SpeedLimitDownEnabled {
		dlBPS = sess.SpeedLimitDown * 1000
	}
	if sess.SpeedLimitUpEnabled {
		upBPS = sess.SpeedLimitUp * 1000
	}
	alt := sess.AltSpeedEnabled
	maxDL := sess.DownloadQueueSize
	maxUP := sess.SeedQueueSize
	return &vfsplugin.DownloaderLimits{
		DownloadBPS:        &dlBPS,
		UploadBPS:          &upBPS,
		AltSpeed:           &alt,
		MaxActiveDownloads: &maxDL,
		MaxActiveUploads:   &maxUP,
	}, nil
}

func (t *trInstance) SetLimits(ctx context.Context, req vfsplugin.DownloaderLimits) (*vfsplugin.DownloaderLimits, error) {
	args := map[string]any{}
	if req.DownloadBPS != nil {
		if *req.DownloadBPS > 0 {
			kb := *req.DownloadBPS / 1000
			if kb < 1 {
				kb = 1
			}
			args["speed-limit-down-enabled"] = true
			args["speed-limit-down"] = kb
		} else {
			args["speed-limit-down-enabled"] = false
		}
	}
	if req.UploadBPS != nil {
		if *req.UploadBPS > 0 {
			kb := *req.UploadBPS / 1000
			if kb < 1 {
				kb = 1
			}
			args["speed-limit-up-enabled"] = true
			args["speed-limit-up"] = kb
		} else {
			args["speed-limit-up-enabled"] = false
		}
	}
	if req.AltSpeed != nil {
		args["alt-speed-enabled"] = *req.AltSpeed
	}
	if req.MaxActiveDownloads != nil {
		args["download-queue-enabled"] = *req.MaxActiveDownloads > 0
		args["download-queue-size"] = *req.MaxActiveDownloads
	}
	if req.MaxActiveUploads != nil {
		args["seed-queue-enabled"] = *req.MaxActiveUploads > 0
		args["seed-queue-size"] = *req.MaxActiveUploads
	}
	if len(args) > 0 {
		if err := t.callRPC(ctx, "session-set", args, nil); err != nil {
			return nil, err
		}
	}
	return t.GetLimits(ctx)
}

func normalizeTRState(status int, percentDone float64, errMsg string) string {
	if strings.TrimSpace(errMsg) != "" {
		return "error"
	}
	switch status {
	case 0:
		if percentDone >= 0.9999 {
			return "completed"
		}
		return "paused"
	case 1, 2:
		return "checking"
	case 3:
		return "queued"
	case 4:
		return "downloading"
	case 5, 6:
		return "seeding"
	default:
		return "unknown"
	}
}

func containsAllTags(actual []string, want map[string]struct{}) bool {
	if len(want) == 0 {
		return true
	}
	have := make(map[string]struct{}, len(actual))
	for _, t := range actual {
		have[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
	}
	for k := range want {
		if _, ok := have[k]; !ok {
			return false
		}
	}
	return true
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
	vfsplugin.ServeCLI(&trPlugin{})
}
