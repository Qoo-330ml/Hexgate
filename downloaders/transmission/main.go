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
	"strings"
	"sync"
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

type trRPCResponse struct {
	Result    string          `json:"result"`
	Arguments json.RawMessage `json:"arguments"`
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
			resp.Body.Close()
			if newSID == "" {
				return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Transmission 未返回 Session ID")
			}
			t.sidMu.Lock()
			t.sessionID = newSID
			t.sidMu.Unlock()
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "Transmission 认证失败: HTTP %d", resp.StatusCode)
		}
		if resp.StatusCode >= 400 {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Transmission RPC 失败: HTTP %d", resp.StatusCode)
		}

		var env trRPCResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&env); err != nil {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析 Transmission RPC 响应失败: %v", err)
		}
		if env.Result != "success" {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "Transmission RPC 错误: %s", env.Result)
		}
		if out != nil && len(env.Arguments) > 0 {
			if err := json.Unmarshal(env.Arguments, out); err != nil {
				return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解码 Transmission 结果失败: %v", err)
			}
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
		if err := applyPostAdd(res.TorrentAdded); err != nil {
			return nil, fmt.Errorf("提交种子成功但应用标签/限速失败: %w", err)
		}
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

type trTorrentJSON struct {
	ID             int      `json:"id"`
	HashString     string   `json:"hashString"`
	Name           string   `json:"name"`
	Status         int      `json:"status"`
	PercentDone    float64  `json:"percentDone"`
	TotalSize      int64    `json:"totalSize"`
	DownloadedEver int64    `json:"downloadedEver"`
	RateDownload   int64    `json:"rateDownload"`
	RateUpload     int64    `json:"rateUpload"`
	UploadRatio    float64  `json:"uploadRatio"`
	SecondsSeeding int64    `json:"secondsSeeding"`
	DownloadDir    string   `json:"downloadDir"`
	Labels         []string `json:"labels"`
	AddedDate      int64    `json:"addedDate"`
	DoneDate       int64    `json:"doneDate"`
	ErrorString    string   `json:"errorString"`
	Files          []struct {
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
	res, err := t.ListTasks(ctx, vfsplugin.DownloaderListRequest{
		Hashes:       []string{hash},
		IncludeFiles: req.IncludeFiles,
	})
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
	fields := []string{
		"id", "hashString", "name", "status", "percentDone", "totalSize",
		"downloadedEver", "rateDownload", "rateUpload", "uploadRatio",
		"secondsSeeding", "downloadDir", "labels", "addedDate", "doneDate", "errorString",
	}
	if req.IncludeFiles {
		fields = append(fields, "files", "fileStats")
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

	requiredTags := make(map[string]struct{}, len(req.Tags))
	for _, tg := range req.Tags {
		if s := strings.TrimSpace(tg); s != "" {
			requiredTags[strings.ToLower(s)] = struct{}{}
		}
	}

	tasks := make([]vfsplugin.DownloaderTask, 0, len(out.Torrents))
	for _, rt := range out.Torrents {
		if len(requiredTags) > 0 && !containsAllTags(rt.Labels, requiredTags) {
			continue
		}
		task := vfsplugin.DownloaderTask{
			InfoHash:        strings.ToLower(strings.TrimSpace(rt.HashString)),
			Name:            rt.Name,
			RootName:        rt.Name,
			State:           normalizeTRState(rt.Status, rt.PercentDone, rt.ErrorString),
			Progress:        rt.PercentDone,
			TotalSize:       rt.TotalSize,
			DownloadedBytes: rt.DownloadedEver,
			DownloadSpeed:   rt.RateDownload,
			UploadSpeed:     rt.RateUpload,
			Ratio:           rt.UploadRatio,
			SeedingTimeSec:  rt.SecondsSeeding,
			SavePath:        rt.DownloadDir,
			ContentPath:     path.Join(rt.DownloadDir, rt.Name),
			Tags:            rt.Labels,
			AddedAt:         rt.AddedDate,
			CompletedAt:     rt.DoneDate,
			ErrorMessage:    rt.ErrorString,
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
	return &vfsplugin.DownloaderSelectFilesResponse{OK: true, Changed: true}, nil
}

func (t *trInstance) ResumeTask(ctx context.Context, req vfsplugin.DownloaderHashRequest) error {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	return t.callRPC(ctx, "torrent-start", map[string]any{"ids": []string{hash}}, nil)
}

func (t *trInstance) RecheckTask(ctx context.Context, req vfsplugin.DownloaderHashRequest) error {
	hash := strings.ToLower(strings.TrimSpace(req.InfoHash))
	if hash == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "info_hash 不能为空")
	}
	return t.callRPC(ctx, "torrent-verify", map[string]any{"ids": []string{hash}}, nil)
}

func (t *trInstance) SetLocation(ctx context.Context, req vfsplugin.DownloaderMoveRequest) error {
	return t.callRPC(ctx, "torrent-set-location", map[string]any{
		"ids":      []string{strings.ToLower(strings.TrimSpace(req.InfoHash))},
		"location": strings.TrimSpace(req.SavePath),
		"move":     true,
	}, nil)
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
