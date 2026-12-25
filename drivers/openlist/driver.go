package main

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
	"sync/atomic"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// Config configures an OpenList / AList v3 HTTP driver.
type Config struct {
	Name        string
	BaseURL     string
	RootPath    string
	Username    string
	Password    string
	Token       string
	StreamMode  string
	InsecureTLS bool
}

// Driver implements vfsplugin.Instance against OpenList / AList v3 REST APIs.
type Driver struct {
	name        string
	baseURL     string
	baseParsed  *url.URL
	rootPath    string
	username    string
	password    string
	staticTok   string
	streamMode  vfsplugin.StreamMode
	insecureTLS bool
	client      *http.Client
	streamCli   *http.Client

	tokenMu     sync.Mutex
	cachedToken string

	cache     *vfsplugin.EntryCache
	statGroup vfsplugin.FlightGroup[*vfsplugin.Entry]
}

// NewDriver validates configuration and creates an OpenList plugin instance.
func NewDriver(cfg Config) (*Driver, error) {
	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "OpenList 服务地址不能为空")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "OpenList 服务地址无效: %s", rawURL)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawQuery = ""
	parsed.Fragment = ""
	cleanBase := strings.TrimRight(parsed.String(), "/")

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 64
	transport.MaxIdleConnsPerHost = 16
	if cfg.InsecureTLS {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		transport.TLSClientConfig.InsecureSkipVerify = true
	}

	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		orig := via[0]
		if !sameOrigin(orig.URL, req.URL) || (strings.EqualFold(orig.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https")) {
			req.Header.Del("Authorization")
		}
		return nil
	}

	var mode vfsplugin.StreamMode
	switch strings.ToLower(strings.TrimSpace(cfg.StreamMode)) {
	case string(vfsplugin.StreamModeProxy):
		mode = vfsplugin.StreamModeProxy
	case string(vfsplugin.StreamModeRedirect):
		mode = vfsplugin.StreamModeRedirect
	}

	return &Driver{
		name:        strings.TrimSpace(cfg.Name),
		baseURL:     cleanBase,
		baseParsed:  parsed,
		rootPath:    vfsplugin.CleanPath(cfg.RootPath),
		username:    strings.TrimSpace(cfg.Username),
		password:    cfg.Password,
		staticTok:   strings.TrimSpace(cfg.Token),
		streamMode:  mode,
		insecureTLS: cfg.InsecureTLS,
		client:      &http.Client{Timeout: 30 * time.Second, Transport: transport, CheckRedirect: checkRedirect},
		streamCli:   &http.Client{Transport: transport, CheckRedirect: checkRedirect},
		cache:       vfsplugin.NewEntryCache(60*time.Second, vfsplugin.DefaultEntryCacheMaxEntries),
	}, nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func (o *Driver) Close() error {
	if o == nil || o.client == nil {
		return nil
	}
	if tr, ok := o.client.Transport.(*http.Transport); ok && tr != nil {
		tr.CloseIdleConnections()
	}
	return nil
}

func mapOpenListCodeError(endpoint, message string, code int) error {
	errCode := vfsplugin.ErrCodeInternal
	switch code {
	case 400:
		errCode = vfsplugin.ErrCodeBadRequest
	case 401, 403:
		errCode = vfsplugin.ErrCodeAuth
	case 404:
		errCode = vfsplugin.ErrCodeNotFound
	case 429:
		errCode = vfsplugin.ErrCodeRateLimited
	}
	return vfsplugin.NewError(errCode, "OpenList API 错误 [%s]: %s (%d)", endpoint, message, code)
}

func (o *Driver) Kind() vfsplugin.Kind { return vfsplugin.KindOpenList }
func (o *Driver) AccountName() string  { return o.name }

type openListResp[T any] struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    T      `json:"data"`
}

type openListHeader map[string]string

func (h *openListHeader) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*h = nil
		return nil
	}
	// Real OpenList/AList v3 returns `"header": ""` (or directory HEADER.md text) as a JSON string.
	if trimmed[0] == '"' {
		var ignored string
		if err := json.Unmarshal(trimmed, &ignored); err != nil {
			return err
		}
		*h = nil
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return err
	}
	*h = m
	return nil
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
	Header   openListHeader    `json:"header"`
	HashInfo map[string]string `json:"hash_info"`
}

type openListListData struct {
	Content  []openListItem `json:"content"`
	Total    int            `json:"total"`
	Provider string         `json:"provider"`
}

func (o *Driver) LoginCheck(ctx context.Context) error {
	_, err := o.List(ctx, "/")
	return err
}

func (o *Driver) List(ctx context.Context, dirRef string) ([]vfsplugin.Entry, error) {
	relDir := vfsplugin.ResolveRefAsPath(dirRef)
	payload := map[string]any{
		"path":     o.remotePath(relDir),
		"password": "",
		"page":     1,
		"per_page": 0,
		"refresh":  false,
	}
	var data openListListData
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/list", payload, &data); err != nil {
		return nil, err
	}
	out := make([]vfsplugin.Entry, 0, len(data.Content))
	for _, item := range data.Content {
		childPath := vfsplugin.JoinPath(relDir, item.Name)
		out = append(out, o.toEntry(relDir, childPath, item))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	o.cache.PutBatch(out)
	return out, nil
}

func (o *Driver) StatByPath(ctx context.Context, cleanPath string) (*vfsplugin.Entry, error) {
	rel := vfsplugin.CleanPath(cleanPath)
	if cached, ok := o.cache.Get(rel); ok {
		cp := cached
		return &cp, nil
	}
	entry, err := o.statGroup.Do(ctx, rel, func(fctx context.Context) (*vfsplugin.Entry, error) {
		if cached, ok := o.cache.Get(rel); ok {
			cp := cached
			return &cp, nil
		}
		item, err := o.fsGet(fctx, rel)
		if err != nil {
			return nil, err
		}
		e := o.toEntry(vfsplugin.ParentPath(rel), rel, *item)
		o.cache.Put(e)
		return &e, nil
	})
	if err != nil {
		return nil, err
	}
	cp := *entry
	return &cp, nil
}

func (o *Driver) StatByID(ctx context.Context, id string) (*vfsplugin.Entry, error) {
	return o.StatByPath(ctx, vfsplugin.ResolveRefAsPath(id))
}

func (o *Driver) MakeDir(ctx context.Context, parentRef, dirName string) (*vfsplugin.Entry, error) {
	parent := vfsplugin.ResolveRefAsPath(parentRef)
	cleanName := strings.Trim(strings.ReplaceAll(dirName, "\\", "/"), "/")
	if cleanName == "" || strings.Contains(cleanName, "/") {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的目录名称: %s", dirName)
	}
	target := vfsplugin.JoinPath(parent, cleanName)
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/mkdir", map[string]any{
		"path": o.remotePath(target),
	}, nil); err != nil {
		return nil, err
	}
	o.cache.Clear()
	if stat, err := o.StatByPath(ctx, target); err == nil && stat != nil {
		return stat, nil
	}
	entry := vfsplugin.Entry{
		ID:       target,
		ParentID: parent,
		Name:     path.Base(target),
		Path:     target,
		IsDir:    true,
		Ref:      target,
	}
	o.cache.Put(entry)
	return &entry, nil
}

func (o *Driver) Move(ctx context.Context, dstDirRef string, refs ...string) error {
	return o.batchTransfer(ctx, "/api/fs/move", dstDirRef, refs...)
}

func (o *Driver) Copy(ctx context.Context, dstDirRef string, refs ...string) error {
	return o.batchTransfer(ctx, "/api/fs/copy", dstDirRef, refs...)
}

func (o *Driver) batchTransfer(ctx context.Context, endpoint, dstDirRef string, refs ...string) error {
	dstDir := vfsplugin.ResolveRefAsPath(dstDirRef)
	bySrcDir := make(map[string][]string)
	var order []string
	for _, ref := range refs {
		src := vfsplugin.ResolveRefAsPath(ref)
		if src == "/" {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不能操作根目录")
		}
		parent := vfsplugin.ParentPath(src)
		if _, ok := bySrcDir[parent]; !ok {
			order = append(order, parent)
		}
		bySrcDir[parent] = append(bySrcDir[parent], path.Base(src))
	}
	mutated := false
	for _, srcDir := range order {
		names := bySrcDir[srcDir]
		if srcDir == dstDir {
			continue
		}
		if err := o.doJSON(ctx, http.MethodPost, endpoint, map[string]any{
			"src_dir": o.remotePath(srcDir),
			"dst_dir": o.remotePath(dstDir),
			"names":   names,
		}, nil); err != nil {
			if mutated {
				o.cache.Clear()
			}
			return err
		}
		mutated = true
	}
	if mutated {
		o.cache.Clear()
	}
	return nil
}

func (o *Driver) Rename(ctx context.Context, ref, newName string) error {
	src := vfsplugin.ResolveRefAsPath(ref)
	if src == "/" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不能重命名根目录")
	}
	cleanName := strings.Trim(strings.ReplaceAll(newName, "\\", "/"), "/")
	if cleanName == "" || strings.Contains(cleanName, "/") {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的新名称: %s", newName)
	}
	if path.Base(src) == cleanName {
		return nil
	}
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/rename", map[string]any{
		"path": o.remotePath(src),
		"name": cleanName,
	}, nil); err != nil {
		return err
	}
	o.cache.Clear()
	return nil
}

func (o *Driver) Delete(ctx context.Context, refs ...string) error {
	byDir := make(map[string][]string)
	var order []string
	for _, ref := range refs {
		target := vfsplugin.ResolveRefAsPath(ref)
		if target == "/" {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "拒绝删除根目录")
		}
		parent := vfsplugin.ParentPath(target)
		if _, ok := byDir[parent]; !ok {
			order = append(order, parent)
		}
		byDir[parent] = append(byDir[parent], path.Base(target))
	}
	mutated := false
	for _, dir := range order {
		if err := o.doJSON(ctx, http.MethodPost, "/api/fs/remove", map[string]any{
			"dir":   o.remotePath(dir),
			"names": byDir[dir],
		}, nil); err != nil {
			if mutated {
				o.cache.Clear()
			}
			return err
		}
		mutated = true
	}
	if mutated {
		o.cache.Clear()
	}
	return nil
}

func (o *Driver) ResolveStream(ctx context.Context, ref, userAgent string) (*vfsplugin.StreamResolution, error) {
	rel := vfsplugin.ResolveRefAsPath(ref)
	item, err := o.fsGet(ctx, rel)
	if err != nil {
		return nil, err
	}
	if item.IsDir {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "目标不是文件: %s", rel)
	}
	hdr := make(http.Header)
	upstreamSetUA := false
	for k, v := range item.Header {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			hdr.Set(k, v)
			if strings.EqualFold(strings.TrimSpace(k), "User-Agent") {
				upstreamSetUA = true
			}
		}
	}
	if ua := strings.TrimSpace(userAgent); ua != "" && hdr.Get("User-Agent") == "" {
		hdr.Set("User-Agent", ua)
	}

	rawURL := strings.TrimSpace(item.RawURL)
	if rawURL != "" && o.baseParsed != nil {
		if parsedRaw, err := url.Parse(rawURL); err == nil && !parsedRaw.IsAbs() {
			rawURL = o.baseParsed.ResolveReference(parsedRaw).String()
		}
	}
	mode := o.streamMode
	if rawURL == "" {
		remote := o.remotePath(rel)
		rawURL = o.baseURL + "/d" + escapeURLPath(remote)
		if strings.TrimSpace(item.Sign) != "" {
			rawURL += "?sign=" + url.QueryEscape(strings.TrimSpace(item.Sign))
		}
		if mode == "" {
			mode = vfsplugin.StreamModeRedirect
		}
	} else if mode == "" {
		if upstreamSetUA || (len(hdr) > 0 && hasNonUAHeaders(hdr)) {
			mode = vfsplugin.StreamModeProxy
		} else {
			mode = vfsplugin.StreamModeRedirect
		}
	}

	return &vfsplugin.StreamResolution{
		URL:         rawURL,
		FileName:    item.Name,
		FileSize:    item.Size,
		Ref:         rel,
		Header:      hdr,
		Mode:        mode,
		CacheTTLSec: 180,
		InsecureTLS: o.insecureTLS,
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

func (o *Driver) Search(ctx context.Context, keyword, dirRef string) ([]vfsplugin.Entry, error) {
	parent := vfsplugin.ResolveRefAsPath(dirRef)
	type searchItem struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
		IsDir  bool   `json:"is_dir"`
		Size   int64  `json:"size"`
	}
	type searchData struct {
		Content []searchItem `json:"content"`
		Total   int          `json:"total"`
	}
	const perPage = 100
	const maxPages = 5
	var out []vfsplugin.Entry
	for page := 1; page <= maxPages; page++ {
		var data searchData
		if err := o.doJSON(ctx, http.MethodPost, "/api/fs/search", map[string]any{
			"parent":   o.remotePath(parent),
			"keywords": keyword,
			"page":     page,
			"per_page": perPage,
		}, &data); err != nil {
			return nil, err
		}
		for _, it := range data.Content {
			relParent, ok := o.stripRootPrefixChecked(it.Parent)
			if !ok {
				continue
			}
			relPath := vfsplugin.JoinPath(relParent, it.Name)
			out = append(out, vfsplugin.Entry{
				ID:       relPath,
				ParentID: relParent,
				Name:     it.Name,
				Path:     relPath,
				Size:     it.Size,
				IsDir:    it.IsDir,
				Ref:      relPath,
			})
		}
		if len(data.Content) < perPage || (data.Total > 0 && page*perPage >= data.Total) {
			break
		}
	}
	return out, nil
}

func (o *Driver) UploadStream(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.Reader) error {
	cleanName := strings.TrimSpace(fileName)
	if cleanName == "" || cleanName == "." || cleanName == ".." || strings.ContainsAny(cleanName, "/\\") {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的上传文件名: %s", fileName)
	}
	target := vfsplugin.JoinPath(vfsplugin.ResolveRefAsPath(dstDirRef), cleanName)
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
	// OpenList / AList parses File-Path with URL path unescaping; spaces must be %20, not '+'.
	req.Header.Set("File-Path", escapeURLPath(o.remotePath(target)))
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := o.streamCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return fmt.Errorf("读取 OpenList 上传响应失败: %w", readErr)
	}
	var parsed openListResp[any]
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if resp.StatusCode == http.StatusUnauthorized {
			o.invalidateCachedToken(token)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return mapOpenListCodeError("/api/fs/put", http.StatusText(resp.StatusCode), resp.StatusCode)
		}
		return fmt.Errorf("OpenList 上传返回非 JSON 响应 (%d): %w", resp.StatusCode, err)
	}
	if parsed.Code == 401 {
		o.invalidateCachedToken(token)
	}
	if parsed.Code != 200 {
		return mapOpenListCodeError("/api/fs/put", parsed.Message, parsed.Code)
	}
	o.cache.Clear()
	return nil
}

const openListExportConcurrency = 6

func (o *Driver) ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]vfsplugin.Entry, error) {
	walkCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		walkCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	startPath := vfsplugin.ResolveRefAsPath(rootPath)
	if strings.TrimSpace(rootPath) == "" {
		startPath = vfsplugin.ResolveRefAsPath(dirRef)
	}
	level := []string{startPath}
	visited := map[string]bool{startPath: true}
	var out []vfsplugin.Entry
	for len(level) > 0 {
		results := make([][]vfsplugin.Entry, len(level))
		if len(level) == 1 {
			items, err := o.List(walkCtx, level[0])
			if err != nil {
				return nil, err
			}
			results[0] = items
		} else {
			levelCtx, cancelLevel := context.WithCancel(walkCtx)
			workers := openListExportConcurrency
			if len(level) < workers {
				workers = len(level)
			}
			var (
				nextIdx  atomic.Int64
				wg       sync.WaitGroup
				errOnce  sync.Once
				firstErr error
			)
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						idx := int(nextIdx.Add(1) - 1)
						if idx >= len(level) {
							return
						}
						if levelCtx.Err() != nil {
							return
						}
						items, err := o.List(levelCtx, level[idx])
						if err != nil {
							errOnce.Do(func() {
								firstErr = err
								cancelLevel()
							})
							return
						}
						results[idx] = items
					}
				}()
			}
			wg.Wait()
			cancelLevel()
			if firstErr != nil {
				return nil, firstErr
			}
		}

		var nextLevel []string
		for _, items := range results {
			for _, item := range items {
				out = append(out, item)
				if item.IsDir && !visited[item.Path] {
					visited[item.Path] = true
					nextLevel = append(nextLevel, item.Path)
				}
			}
		}
		level = nextLevel
	}
	return out, nil
}

func (o *Driver) fsGet(ctx context.Context, relPath string) (*openListItem, error) {
	var item openListItem
	if err := o.doJSON(ctx, http.MethodPost, "/api/fs/get", map[string]any{
		"path":     o.remotePath(relPath),
		"password": "",
	}, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

func (o *Driver) remotePath(relPath string) string {
	rel := vfsplugin.CleanPath(relPath)
	if o.rootPath == "/" {
		return rel
	}
	if rel == "/" {
		return o.rootPath
	}
	return o.rootPath + rel
}

func (o *Driver) stripRootPrefixChecked(remote string) (string, bool) {
	clean := vfsplugin.CleanPath(remote)
	if o.rootPath == "/" {
		return clean, true
	}
	if clean == o.rootPath {
		return "/", true
	}
	if strings.HasPrefix(clean, o.rootPath+"/") {
		return vfsplugin.CleanPath(strings.TrimPrefix(clean, o.rootPath)), true
	}
	return "", false
}

func (o *Driver) toEntry(parentRel, entryRel string, item openListItem) vfsplugin.Entry {
	name := strings.TrimSpace(item.Name)
	if name == "" {
		name = path.Base(entryRel)
	}
	hash := strings.TrimSpace(item.HashInfo["sha1"])
	if hash == "" {
		hash = strings.TrimSpace(item.HashInfo["md5"])
	}
	return vfsplugin.Entry{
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
	parts := strings.Split(strings.TrimPrefix(vfsplugin.CleanPath(clean), "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return "/" + strings.Join(parts, "/")
}

func (o *Driver) ensureToken(ctx context.Context) (string, error) {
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
	return o.refreshLoginToken(ctx, "")
}

func (o *Driver) invalidateCachedToken(failedToken string) {
	if o.staticTok != "" {
		return
	}
	o.tokenMu.Lock()
	if failedToken == "" || o.cachedToken == failedToken {
		o.cachedToken = ""
	}
	o.tokenMu.Unlock()
}

func (o *Driver) refreshLoginToken(ctx context.Context, failedToken string) (string, error) {
	o.tokenMu.Lock()
	defer o.tokenMu.Unlock()

	// Double-checked locking: if another concurrent goroutine already refreshed the token, reuse it.
	if o.cachedToken != "" && o.cachedToken != failedToken {
		return o.cachedToken, nil
	}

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
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&parsed); err != nil {
		return "", mapOpenListCodeError("/api/auth/login", http.StatusText(resp.StatusCode), resp.StatusCode)
	}
	if parsed.Code != 200 || strings.TrimSpace(parsed.Data.Token) == "" {
		return "", vfsplugin.NewError(vfsplugin.ErrCodeAuth, "OpenList 登录失败: %s (%d)", parsed.Message, parsed.Code)
	}
	o.cachedToken = strings.TrimSpace(parsed.Data.Token)
	return o.cachedToken, nil
}

func (o *Driver) doJSON(ctx context.Context, method, endpoint string, payload any, dataOut any) error {
	return o.doJSONAttempt(ctx, method, endpoint, payload, dataOut, true)
}

func (o *Driver) doJSONAttempt(ctx context.Context, method, endpoint string, payload any, dataOut any, allowRelogin bool) error {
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
		if resp.StatusCode == http.StatusUnauthorized {
			o.invalidateCachedToken(token)
		}
		if resp.StatusCode >= 400 {
			return mapOpenListCodeError(endpoint, http.StatusText(resp.StatusCode), resp.StatusCode)
		}
		return fmt.Errorf("OpenList 响应解析失败 (%d): %w", resp.StatusCode, err)
	}
	if envelope.Code == 401 && allowRelogin && o.staticTok == "" && o.username != "" && o.password != "" {
		if _, loginErr := o.refreshLoginToken(ctx, token); loginErr != nil {
			return fmt.Errorf("OpenList 令牌失效后重新登录失败: %w", loginErr)
		}
		return o.doJSONAttempt(ctx, method, endpoint, payload, dataOut, false)
	}
	if envelope.Code != 200 {
		return mapOpenListCodeError(endpoint, envelope.Message, envelope.Code)
	}
	if dataOut != nil {
		trimmed := bytes.TrimSpace(envelope.Data)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if err := json.Unmarshal(trimmed, dataOut); err != nil {
				return fmt.Errorf("OpenList 数据解析失败 [%s]: %w", endpoint, err)
			}
		}
	}
	return nil
}

var (
	_ vfsplugin.Instance     = (*Driver)(nil)
	_ vfsplugin.TreeExporter = (*Driver)(nil)
	_ vfsplugin.Searcher     = (*Driver)(nil)
	_ vfsplugin.Uploader     = (*Driver)(nil)
)
