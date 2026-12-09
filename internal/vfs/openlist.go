package vfs

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// OpenListConfig configures an OpenList / AList v3 HTTP driver.
type OpenListConfig struct {
	Name        string
	BaseURL     string
	RootPath    string
	Username    string
	Password    string
	Token       string
	StreamMode  string
	InsecureTLS bool
}

// OpenListDriver implements vfs.Driver against OpenList / AList v3 REST APIs.
type OpenListDriver struct {
	name       string
	baseURL    string
	rootPath   string
	username   string
	password   string
	staticTok  string
	streamMode StreamMode
	client     *http.Client
	cdnClient  *http.Client

	tokenMu     sync.Mutex
	cachedToken string
}

// NewOpenListDriver validates configuration and creates an OpenListDriver.
func NewOpenListDriver(cfg OpenListConfig) (*OpenListDriver, error) {
	rawURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if rawURL == "" {
		return nil, fmt.Errorf("OpenList 服务地址不能为空")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("OpenList 服务地址无效: %s", rawURL)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.InsecureTLS {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		transport.TLSClientConfig.InsecureSkipVerify = true
	}

	var mode StreamMode
	switch strings.ToLower(strings.TrimSpace(cfg.StreamMode)) {
	case string(StreamModeProxy):
		mode = StreamModeProxy
	case string(StreamModeRedirect):
		mode = StreamModeRedirect
	}

	return &OpenListDriver{
		name:       strings.TrimSpace(cfg.Name),
		baseURL:    rawURL,
		rootPath:   CleanPath(cfg.RootPath),
		username:   strings.TrimSpace(cfg.Username),
		password:   cfg.Password,
		staticTok:  strings.TrimSpace(cfg.Token),
		streamMode: mode,
		client:     &http.Client{Timeout: 30 * time.Second, Transport: transport},
		cdnClient:  &http.Client{Transport: transport},
	}, nil
}

func (o *OpenListDriver) Kind() Kind          { return KindOpenList }
func (o *OpenListDriver) AccountName() string { return o.name }
func (o *OpenListDriver) CDNClient() *http.Client {
	if o == nil {
		return nil
	}
	return o.cdnClient
}

type openListResp[T any] struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    T      `json:"data"`
}

type openListItem struct {
	Name     string            `json:"name"`
	Size     int64             `json:"size"`
	IsDir    bool              `json:"is_dir"`
	Modified string            `json:"modified"`
	Created  string            `json:"created"`
	Sign     string            `json:"sign"`
	Thumb    string            `json:"thumb"`
	RawURL   string            `json:"raw_url"`
	Provider string            `json:"provider"`
	Header   map[string]string `json:"header"`
	HashInfo map[string]string `json:"hash_info"`
}

type openListListData struct {
	Content  []openListItem `json:"content"`
	Total    int            `json:"total"`
	Provider string         `json:"provider"`
}

func (o *OpenListDriver) LoginCheck(ctx context.Context) error {
	_, err := o.List(ctx, "/")
	return err
}

func (o *OpenListDriver) List(ctx context.Context, dirRef string) ([]Entry, error) {
	relDir := ResolveRefAsPath(dirRef)
	payload := map[string]any{
		"path":     o.remotePath(relDir),
		"password": "",
		"page":     1,
		"per_page": 0,
		"refresh":  false,
	}
	var resp openListResp[openListListData]
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/list", payload, &resp); err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(resp.Data.Content))
	for _, item := range resp.Data.Content {
		childPath := JoinPath(relDir, item.Name)
		out = append(out, o.toEntry(relDir, childPath, item))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func (o *OpenListDriver) StatByPath(ctx context.Context, cleanPath string) (*Entry, error) {
	rel := CleanPath(cleanPath)
	item, err := o.fsGet(ctx, rel)
	if err != nil {
		return nil, err
	}
	entry := o.toEntry(ParentPath(rel), rel, *item)
	return &entry, nil
}

func (o *OpenListDriver) StatByID(ctx context.Context, id string) (*Entry, error) {
	return o.StatByPath(ctx, ResolveRefAsPath(id))
}

func (o *OpenListDriver) MakeDir(ctx context.Context, parentRef, dirName string) (*Entry, error) {
	parent := ResolveRefAsPath(parentRef)
	cleanName := strings.Trim(strings.ReplaceAll(dirName, "\\", "/"), "/")
	if cleanName == "" {
		return nil, fmt.Errorf("目录名称不能为空")
	}
	target := JoinPath(parent, cleanName)
	var resp openListResp[any]
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/mkdir", map[string]any{
		"path": o.remotePath(target),
	}, &resp); err != nil {
		return nil, err
	}
	if stat, err := o.StatByPath(ctx, target); err == nil && stat != nil {
		return stat, nil
	}
	return &Entry{
		ID:       target,
		ParentID: parent,
		Name:     path.Base(target),
		Path:     target,
		IsDir:    true,
		Ref:      target,
	}, nil
}

func (o *OpenListDriver) Move(ctx context.Context, dstDirRef string, refs ...string) error {
	return o.batchTransfer(ctx, "/api/fs/move", dstDirRef, refs...)
}

func (o *OpenListDriver) Copy(ctx context.Context, dstDirRef string, refs ...string) error {
	return o.batchTransfer(ctx, "/api/fs/copy", dstDirRef, refs...)
}

func (o *OpenListDriver) batchTransfer(ctx context.Context, endpoint, dstDirRef string, refs ...string) error {
	dstDir := ResolveRefAsPath(dstDirRef)
	bySrcDir := make(map[string][]string)
	var order []string
	for _, ref := range refs {
		src := ResolveRefAsPath(ref)
		if src == "/" {
			return fmt.Errorf("不能操作根目录")
		}
		parent := ParentPath(src)
		if _, ok := bySrcDir[parent]; !ok {
			order = append(order, parent)
		}
		bySrcDir[parent] = append(bySrcDir[parent], path.Base(src))
	}
	for _, srcDir := range order {
		names := bySrcDir[srcDir]
		if srcDir == dstDir {
			continue
		}
		var resp openListResp[any]
		if err := o.doJSON(ctx, http.MethodPost, endpoint, map[string]any{
			"src_dir": o.remotePath(srcDir),
			"dst_dir": o.remotePath(dstDir),
			"names":   names,
		}, &resp); err != nil {
			return err
		}
	}
	return nil
}

func (o *OpenListDriver) Rename(ctx context.Context, ref, newName string) error {
	src := ResolveRefAsPath(ref)
	if src == "/" {
		return fmt.Errorf("不能重命名根目录")
	}
	cleanName := strings.Trim(strings.ReplaceAll(newName, "\\", "/"), "/")
	if cleanName == "" || strings.Contains(cleanName, "/") {
		return fmt.Errorf("无效的新名称: %s", newName)
	}
	if path.Base(src) == cleanName {
		return nil
	}
	var resp openListResp[any]
	return o.doJSON(ctx, http.MethodPost, "/api/fs/rename", map[string]any{
		"path": o.remotePath(src),
		"name": cleanName,
	}, &resp)
}

func (o *OpenListDriver) Delete(ctx context.Context, refs ...string) error {
	byDir := make(map[string][]string)
	var order []string
	for _, ref := range refs {
		target := ResolveRefAsPath(ref)
		if target == "/" {
			return fmt.Errorf("拒绝删除根目录")
		}
		parent := ParentPath(target)
		if _, ok := byDir[parent]; !ok {
			order = append(order, parent)
		}
		byDir[parent] = append(byDir[parent], path.Base(target))
	}
	for _, dir := range order {
		var resp openListResp[any]
		if err := o.doJSON(ctx, http.MethodPost, "/api/fs/remove", map[string]any{
			"dir":   o.remotePath(dir),
			"names": byDir[dir],
		}, &resp); err != nil {
			return err
		}
	}
	return nil
}

func (o *OpenListDriver) ResolveStream(ctx context.Context, ref, userAgent string) (*StreamResolution, error) {
	rel := ResolveRefAsPath(ref)
	item, err := o.fsGet(ctx, rel)
	if err != nil {
		return nil, err
	}
	if item.IsDir {
		return nil, fmt.Errorf("目标不是文件: %s", rel)
	}
	hdr := make(http.Header)
	for k, v := range item.Header {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			hdr.Set(k, v)
		}
	}
	if ua := strings.TrimSpace(userAgent); ua != "" && hdr.Get("User-Agent") == "" {
		hdr.Set("User-Agent", ua)
	}

	rawURL := strings.TrimSpace(item.RawURL)
	mode := o.streamMode
	if rawURL == "" {
		remote := o.remotePath(rel)
		rawURL = o.baseURL + "/d" + escapeURLPath(remote)
		if strings.TrimSpace(item.Sign) != "" {
			rawURL += "?sign=" + url.QueryEscape(strings.TrimSpace(item.Sign))
		}
		if mode == "" {
			mode = StreamModeRedirect
		}
	} else if mode == "" {
		if len(hdr) > 0 && hasNonUAHeaders(hdr) {
			mode = StreamModeProxy
		} else {
			mode = StreamModeRedirect
		}
	}

	return &StreamResolution{
		URL:      rawURL,
		FileName: item.Name,
		FileSize: item.Size,
		Ref:      rel,
		Header:   hdr,
		Mode:     mode,
	}, nil
}

func hasNonUAHeaders(hdr http.Header) bool {
	for k := range hdr {
		if !strings.EqualFold(k, "User-Agent") {
			return true
		}
	}
	return false
}

func (o *OpenListDriver) Search(ctx context.Context, keyword, dirRef string) ([]Entry, error) {
	parent := ResolveRefAsPath(dirRef)
	type searchItem struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
		IsDir  bool   `json:"is_dir"`
		Size   int64  `json:"size"`
	}
	type searchData struct {
		Content []searchItem `json:"content"`
	}
	var resp openListResp[searchData]
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/search", map[string]any{
		"parent":   o.remotePath(parent),
		"keywords": keyword,
		"page":     1,
		"per_page": 100,
	}, &resp); err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(resp.Data.Content))
	for _, it := range resp.Data.Content {
		relParent := o.stripRootPrefix(it.Parent)
		relPath := JoinPath(relParent, it.Name)
		out = append(out, Entry{
			ID:       relPath,
			ParentID: relParent,
			Name:     it.Name,
			Path:     relPath,
			Size:     it.Size,
			IsDir:    it.IsDir,
			Ref:      relPath,
		})
	}
	return out, nil
}

func (o *OpenListDriver) UploadReader(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.ReadSeeker) error {
	target := JoinPath(ResolveRefAsPath(dstDirRef), fileName)
	token, err := o.ensureToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, o.baseURL+"/api/fs/put", reader)
	if err != nil {
		return err
	}
	if fileSize >= 0 {
		req.ContentLength = fileSize
	}
	req.Header.Set("File-Path", url.QueryEscape(o.remotePath(target)))
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var parsed openListResp[any]
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("OpenList 上传失败 (%d)", resp.StatusCode)
		}
		return nil
	}
	if parsed.Code != 200 {
		return fmt.Errorf("OpenList 上传失败: %s (%d)", parsed.Message, parsed.Code)
	}
	return nil
}

func (o *OpenListDriver) ExportTreePaths(ctx context.Context, dirRef string, timeout time.Duration) ([]string, error) {
	entries, err := o.ExportTreeEntries(ctx, dirRef, ResolveRefAsPath(dirRef), timeout)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, e.Path)
	}
	return paths, nil
}

func (o *OpenListDriver) ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]Entry, error) {
	walkCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		walkCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	startPath := ResolveRefAsPath(rootPath)
	if strings.TrimSpace(rootPath) == "" {
		startPath = ResolveRefAsPath(dirRef)
	}
	queue := []string{startPath}
	visited := map[string]bool{startPath: true}
	var out []Entry
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		items, err := o.List(walkCtx, cur)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			out = append(out, item)
			if item.IsDir && !visited[item.Path] {
				visited[item.Path] = true
				queue = append(queue, item.Path)
			}
		}
	}
	return out, nil
}

func (o *OpenListDriver) fsGet(ctx context.Context, relPath string) (*openListItem, error) {
	var resp openListResp[openListItem]
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/get", map[string]any{
		"path":     o.remotePath(relPath),
		"password": "",
	}, &resp); err != nil {
		return nil, err
	}
	return &resp.Data, nil
}

func (o *OpenListDriver) remotePath(relPath string) string {
	rel := CleanPath(relPath)
	if o.rootPath == "/" {
		return rel
	}
	if rel == "/" {
		return o.rootPath
	}
	return o.rootPath + rel
}

func (o *OpenListDriver) stripRootPrefix(remote string) string {
	clean := CleanPath(remote)
	if o.rootPath == "/" {
		return clean
	}
	if clean == o.rootPath {
		return "/"
	}
	if strings.HasPrefix(clean, o.rootPath+"/") {
		return CleanPath(strings.TrimPrefix(clean, o.rootPath))
	}
	return clean
}

func (o *OpenListDriver) toEntry(parentRel, entryRel string, item openListItem) Entry {
	name := strings.TrimSpace(item.Name)
	if name == "" {
		name = path.Base(entryRel)
	}
	hash := strings.TrimSpace(item.HashInfo["sha1"])
	if hash == "" {
		hash = strings.TrimSpace(item.HashInfo["md5"])
	}
	return Entry{
		ID:         entryRel,
		ParentID:   parentRel,
		Name:       name,
		Path:       entryRel,
		Size:       item.Size,
		IsDir:      item.IsDir,
		ModTime:    parseOpenListTime(item.Modified),
		CreateTime: parseOpenListTime(item.Created),
		Hash:       hash,
		Ref:        entryRel,
		ThumbURL:   strings.TrimSpace(item.Thumb),
	}
}

func parseOpenListTime(raw string) int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			return ts.Unix()
		}
	}
	return 0
}

func escapeURLPath(clean string) string {
	parts := strings.Split(strings.TrimPrefix(CleanPath(clean), "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return "/" + strings.Join(parts, "/")
}

func (o *OpenListDriver) ensureToken(ctx context.Context) (string, error) {
	if o.staticTok != "" {
		return o.staticTok, nil
	}
	o.tokenMu.Lock()
	if o.cachedToken != "" {
		tok := o.cachedToken
		o.tokenMu.Unlock()
		return tok, nil
	}
	o.tokenMu.Unlock()

	if o.username == "" || o.password == "" {
		return "", nil
	}
	return o.refreshLoginToken(ctx)
}

func (o *OpenListDriver) refreshLoginToken(ctx context.Context) (string, error) {
	o.tokenMu.Lock()
	defer o.tokenMu.Unlock()

	body, err := json.Marshal(map[string]string{
		"username": o.username,
		"password": o.password,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var parsed openListResp[struct {
		Token string `json:"token"`
	}]
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", fmt.Errorf("OpenList 登录响应解析失败: %w", err)
	}
	if parsed.Code != 200 || strings.TrimSpace(parsed.Data.Token) == "" {
		return "", fmt.Errorf("OpenList 登录失败: %s (%d)", parsed.Message, parsed.Code)
	}
	o.cachedToken = strings.TrimSpace(parsed.Data.Token)
	return o.cachedToken, nil
}

func (o *OpenListDriver) doJSON(ctx context.Context, method, endpoint string, payload any, out any) error {
	return o.doJSONAttempt(ctx, method, endpoint, payload, out, true)
}

func (o *OpenListDriver) doJSONAttempt(ctx context.Context, method, endpoint string, payload any, out any, allowRelogin bool) error {
	token, err := o.ensureToken(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.baseURL+endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return err
	}
	var envelope openListResp[json.RawMessage]
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("OpenList 响应解析失败 (%d): %w", resp.StatusCode, err)
	}
	if envelope.Code == 401 && allowRelogin && o.staticTok == "" && o.username != "" && o.password != "" {
		if _, loginErr := o.refreshLoginToken(ctx); loginErr == nil {
			return o.doJSONAttempt(ctx, method, endpoint, payload, out, false)
		}
	}
	if envelope.Code != 200 {
		return fmt.Errorf("OpenList API 错误 [%s]: %s (%d)", endpoint, envelope.Message, envelope.Code)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("OpenList 数据解析失败 [%s]: %w", endpoint, err)
		}
	}
	return nil
}

var (
	_ Driver            = (*OpenListDriver)(nil)
	_ TreeExporter      = (*OpenListDriver)(nil)
	_ Searcher          = (*OpenListDriver)(nil)
	_ Uploader          = (*OpenListDriver)(nil)
	_ CDNClientProvider = (*OpenListDriver)(nil)
)
