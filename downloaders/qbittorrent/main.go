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
	"strconv"
	"strings"
	"sync"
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

	authMu   sync.Mutex
	loggedIn bool
	client   *http.Client
}

func (q *qbInstance) Close() error {
	if q.client != nil && q.client.Transport != nil {
		if tr, ok := q.client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (q *qbInstance) ensureLogin(ctx context.Context, force bool) error {
	if q.username == "" && q.password == "" {
		return nil
	}
	q.authMu.Lock()
	defer q.authMu.Unlock()
	if q.loggedIn && !force {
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
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(body)), "ok") {
		return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "qBittorrent 登录失败: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	q.loggedIn = true
	return nil
}

func (q *qbInstance) doAuthRequest(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, error) {
	if err := q.ensureLogin(ctx, false); err != nil {
		return nil, err
	}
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
		resp.Body.Close()
		if err := q.ensureLogin(ctx, true); err != nil {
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

func (q *qbInstance) GetDownloaderStatus(ctx context.Context) (*vfsplugin.DownloaderStatusResponse, error) {
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/app/version", nil)
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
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

	// Best-effort read default save_path & free disk space.
	if prefResp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/app/preferences", nil)
	}); err == nil {
		defer prefResp.Body.Close()
		if prefResp.StatusCode == http.StatusOK {
			var pref map[string]any
			if json.NewDecoder(io.LimitReader(prefResp.Body, 2<<20)).Decode(&pref) == nil {
				if out.DefaultSavePath == "" {
					if sp, ok := pref["save_path"].(string); ok {
						out.DefaultSavePath = strings.TrimSpace(sp)
					}
				}
			}
		}
	}
	if mainResp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/sync/maindata?rid=0", nil)
	}); err == nil {
		defer mainResp.Body.Close()
		if mainResp.StatusCode == http.StatusOK {
			var md struct {
				ServerState struct {
					FreeSpaceOnDisk int64 `json:"free_space_on_disk"`
				} `json:"server_state"`
			}
			if json.NewDecoder(io.LimitReader(mainResp.Body, 64<<20)).Decode(&md) == nil {
				out.FreeSpaceBytes = md.ServerState.FreeSpaceOnDisk
			}
		}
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
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 || strings.Contains(strings.ToLower(string(body)), "fails") {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "qBittorrent 添加任务失败: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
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
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	State       string  `json:"state"`
	Progress    float64 `json:"progress"`
	Size        int64   `json:"size"`
	TotalSize   int64   `json:"total_size"`
	Downloaded  int64   `json:"downloaded"`
	Completed   int64   `json:"completed"`
	DLSpeed     int64   `json:"dlspeed"`
	UPSpeed     int64   `json:"upspeed"`
	Ratio       float64 `json:"ratio"`
	SeedingTime int64   `json:"seeding_time"`
	SavePath    string  `json:"save_path"`
	ContentPath string  `json:"content_path"`
	Category    string  `json:"category"`
	Tags        string  `json:"tags"`
	AddedOn     int64   `json:"added_on"`
	Completion  int64   `json:"completion_on"`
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
	return &t, nil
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
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "查询 qBittorrent 列表失败: HTTP %d", resp.StatusCode)
	}
	var rawList []qbTorrentJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&rawList); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析任务列表失败: %v", err)
	}

	requiredTags := make(map[string]struct{}, len(req.Tags))
	for _, tg := range req.Tags {
		if s := strings.TrimSpace(tg); s != "" {
			requiredTags[strings.ToLower(s)] = struct{}{}
		}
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
		task := vfsplugin.DownloaderTask{
			InfoHash:        strings.ToLower(strings.TrimSpace(rt.Hash)),
			Name:            rt.Name,
			RootName:        rt.Name,
			State:           normalizeQBState(rt.State, rt.Progress),
			Progress:        rt.Progress,
			TotalSize:       totalSize,
			DownloadedBytes: dlBytes,
			DownloadSpeed:   rt.DLSpeed,
			UploadSpeed:     rt.UPSpeed,
			Ratio:           rt.Ratio,
			SeedingTimeSec:  rt.SeedingTime,
			SavePath:        rt.SavePath,
			ContentPath:     rt.ContentPath,
			Category:        rt.Category,
			Tags:            tags,
			AddedAt:         rt.AddedOn,
			CompletedAt:     rt.Completion,
		}
		if req.IncludeFiles {
			files, err := q.fetchFiles(ctx, task.InfoHash)
			if err != nil {
				return nil, fmt.Errorf("获取种子 %s 文件列表失败: %w", task.InfoHash, err)
			}
			task.Files = files
		}
		tasks = append(tasks, task)
	}
	return &vfsplugin.DownloaderListResponse{Tasks: tasks}, nil
}

func (q *qbInstance) fetchFiles(ctx context.Context, hash string) ([]vfsplugin.DownloaderFile, error) {
	endpoint := q.baseURL + "/api/v2/torrents/files?hash=" + neturl.QueryEscape(hash)
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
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
	defer resp.Body.Close()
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
	form := neturl.Values{}
	form.Set("hashes", hash)
	encoded := form.Encode()

	// qB 5.x uses /torrents/start; qB 4.x uses /torrents/resume.
	for _, ep := range []string{"/api/v2/torrents/start", "/api/v2/torrents/resume"} {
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
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			continue
		}
		if resp.StatusCode >= 400 {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "恢复任务失败: HTTP %d", resp.StatusCode)
		}
		return nil
	}
	return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "恢复任务失败：qBittorrent 接口或任务不存在 (%s)", hash)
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
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "触发任务校验失败: HTTP %d", resp.StatusCode)
	}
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
	defer resp.Body.Close()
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
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "删除任务失败: HTTP %d", resp.StatusCode)
	}
	return &vfsplugin.DownloaderDeleteResponse{Deleted: len(hashes)}, nil
}

func (q *qbInstance) getAltSpeedMode(ctx context.Context) (*bool, error) {
	resp, err := q.doAuthRequest(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, q.baseURL+"/api/v2/transfer/speedLimitsMode", nil)
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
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
	defer resp.Body.Close()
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
		resp.Body.Close()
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
			resp.Body.Close()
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
