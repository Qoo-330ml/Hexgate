package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const propfindRequestBody = `<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:displayname/>
    <D:getcontentlength/>
    <D:getlastmodified/>
    <D:resourcetype/>
    <D:getetag/>
  </D:prop>
</D:propfind>`

// Config configures a RFC 4918 WebDAV virtual filesystem driver.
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

// Driver implements vfsplugin.Instance over HTTP/HTTPS WebDAV endpoints.
type Driver struct {
	name        string
	baseURL     *url.URL
	rootPath    string
	username    string
	password    string
	token       string
	streamMode  vfsplugin.StreamMode
	insecureTLS bool
	client      *http.Client
	streamCli   *http.Client
	cache       *vfsplugin.EntryCache
	statGroup   vfsplugin.FlightGroup[*vfsplugin.Entry]
}

// NewDriver validates configuration and builds a WebDAV plugin instance.
func NewDriver(cfg Config) (*Driver, error) {
	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "WebDAV 服务地址不能为空")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "WebDAV 服务地址无效: %s", rawURL)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawQuery = ""
	parsed.Fragment = ""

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

	hasAuth := strings.TrimSpace(cfg.Token) != "" || cfg.Username != "" || cfg.Password != ""
	streamMode := vfsplugin.StreamModeProxy
	switch strings.ToLower(strings.TrimSpace(cfg.StreamMode)) {
	case string(vfsplugin.StreamModeRedirect):
		if !hasAuth {
			streamMode = vfsplugin.StreamModeRedirect
		}
	case "auto":
		if !hasAuth {
			streamMode = vfsplugin.StreamModeRedirect
		}
	}

	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		orig := via[0]
		// Never downgrade WebDAV methods (PROPFIND/DELETE/MKCOL/MOVE/COPY/PUT) to GET on redirects.
		if orig.Method != http.MethodGet && orig.Method != http.MethodHead && req.Method != orig.Method {
			return http.ErrUseLastResponse
		}
		// Strip Authorization header on cross-origin or HTTPS->HTTP downgrade redirects.
		if !sameOrigin(orig.URL, req.URL) || (strings.EqualFold(orig.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https")) {
			req.Header.Del("Authorization")
		}
		return nil
	}

	return &Driver{
		name:        strings.TrimSpace(cfg.Name),
		baseURL:     parsed,
		rootPath:    vfsplugin.CleanPath(cfg.RootPath),
		username:    cfg.Username,
		password:    cfg.Password,
		token:       strings.TrimSpace(cfg.Token),
		streamMode:  streamMode,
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

func (w *Driver) Close() error {
	if w == nil || w.client == nil {
		return nil
	}
	if tr, ok := w.client.Transport.(*http.Transport); ok && tr != nil {
		tr.CloseIdleConnections()
	}
	return nil
}

func mapWebDAVStatusError(op, target string, status int) error {
	switch status {
	case http.StatusBadRequest:
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "WebDAV %s 请求无效 [%s] (%d)", op, target, status)
	case http.StatusUnauthorized, http.StatusForbidden:
		return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "WebDAV %s 鉴权失败 [%s] (%d)", op, target, status)
	case http.StatusNotFound:
		return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "WebDAV 路径不存在: %s", target)
	case http.StatusTooManyRequests:
		return vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "WebDAV %s 触发限流 [%s] (%d)", op, target, status)
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "WebDAV %s 失败 [%s] (%d)", op, target, status)
	}
}

func (w *Driver) Kind() vfsplugin.Kind { return vfsplugin.KindWebDAV }
func (w *Driver) AccountName() string  { return w.name }

func (w *Driver) LoginCheck(ctx context.Context) error {
	_, err := w.propfind(ctx, "/", "0")
	return err
}

func (w *Driver) List(ctx context.Context, dirRef string) ([]vfsplugin.Entry, error) {
	dirPath := vfsplugin.ResolveRefAsPath(dirRef)
	entries, err := w.propfind(ctx, dirPath, "1")
	if err != nil {
		return nil, err
	}
	out := make([]vfsplugin.Entry, 0, len(entries))
	for _, entry := range entries {
		if entry.Path == dirPath {
			continue
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	w.cache.PutBatch(entries)
	return out, nil
}

func (w *Driver) StatByPath(ctx context.Context, cleanPath string) (*vfsplugin.Entry, error) {
	target := vfsplugin.CleanPath(cleanPath)
	if cached, ok := w.cache.Get(target); ok {
		cp := cached
		return &cp, nil
	}
	entry, err := w.statGroup.Do(ctx, target, func(fctx context.Context) (*vfsplugin.Entry, error) {
		if cached, ok := w.cache.Get(target); ok {
			cp := cached
			return &cp, nil
		}
		entries, err := w.propfind(fctx, target, "0")
		if err != nil {
			return nil, err
		}
		for i := range entries {
			if entries[i].Path == target {
				cp := entries[i]
				w.cache.Put(cp)
				return &cp, nil
			}
		}
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "WebDAV 路径不存在: %s", target)
	})
	if err != nil {
		return nil, err
	}
	cp := *entry
	return &cp, nil
}

func (w *Driver) StatByID(ctx context.Context, id string) (*vfsplugin.Entry, error) {
	return w.StatByPath(ctx, vfsplugin.ResolveRefAsPath(id))
}

func (w *Driver) MakeDir(ctx context.Context, parentRef, dirName string) (*vfsplugin.Entry, error) {
	parent := vfsplugin.ResolveRefAsPath(parentRef)
	cleanName := strings.Trim(strings.ReplaceAll(dirName, "\\", "/"), "/")
	if cleanName == "" || strings.Contains(cleanName, "/") {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的目录名称: %s", dirName)
	}
	target := vfsplugin.JoinPath(parent, cleanName)
	if existing, ok := w.cache.Get(target); ok && existing.IsDir {
		cp := existing
		return &cp, nil
	}
	req, err := w.newRequest(ctx, "MKCOL", w.remoteURL(target, true), nil)
	if err != nil {
		return nil, err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusMethodNotAllowed {
		if stat, err := w.StatByPath(ctx, target); err == nil && stat != nil && stat.IsDir {
			return stat, nil
		}
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusMethodNotAllowed {
		return nil, mapWebDAVStatusError("创建目录", target, resp.StatusCode)
	}
	entry := vfsplugin.Entry{
		ID:       target,
		ParentID: parent,
		Name:     path.Base(target),
		Path:     target,
		IsDir:    true,
		Ref:      target,
	}
	w.cache.Put(entry)
	return &entry, nil
}

func (w *Driver) Move(ctx context.Context, dstDirRef string, refs ...string) error {
	dstDir := vfsplugin.ResolveRefAsPath(dstDirRef)
	for _, ref := range refs {
		src := vfsplugin.ResolveRefAsPath(ref)
		if src == "/" {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不能移动根目录")
		}
		dst := vfsplugin.JoinPath(dstDir, path.Base(src))
		if src == dst {
			continue
		}
		if err := w.moveOrCopy(ctx, "MOVE", src, dst); err != nil {
			return err
		}
	}
	return nil
}

func (w *Driver) Copy(ctx context.Context, dstDirRef string, refs ...string) error {
	dstDir := vfsplugin.ResolveRefAsPath(dstDirRef)
	for _, ref := range refs {
		src := vfsplugin.ResolveRefAsPath(ref)
		if src == "/" {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不能复制根目录")
		}
		dst := vfsplugin.JoinPath(dstDir, path.Base(src))
		if src == dst {
			continue
		}
		if err := w.moveOrCopy(ctx, "COPY", src, dst); err != nil {
			return err
		}
	}
	return nil
}

func (w *Driver) Rename(ctx context.Context, ref, newName string) error {
	src := vfsplugin.ResolveRefAsPath(ref)
	if src == "/" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "不能重命名根目录")
	}
	cleanName := strings.Trim(strings.ReplaceAll(newName, "\\", "/"), "/")
	if cleanName == "" || strings.Contains(cleanName, "/") {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的新名称: %s", newName)
	}
	dst := vfsplugin.JoinPath(vfsplugin.ParentPath(src), cleanName)
	if src == dst {
		return nil
	}
	return w.moveOrCopy(ctx, "MOVE", src, dst)
}

func (w *Driver) Delete(ctx context.Context, refs ...string) error {
	mutated := false
	for _, ref := range refs {
		target := vfsplugin.ResolveRefAsPath(ref)
		if target == "/" {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "拒绝删除根目录")
		}
		isDir := false
		if cached, ok := w.cache.Get(target); ok {
			isDir = cached.IsDir
		} else if stat, err := w.StatByPath(ctx, target); err == nil && stat != nil && stat.IsDir {
			isDir = true
		}
		statusCode, err := w.deleteOnce(ctx, target, isDir)
		if err != nil {
			if mutated {
				w.cache.Clear()
			}
			return err
		}
		if !isDir && (statusCode == http.StatusConflict || statusCode == http.StatusMovedPermanently || statusCode == http.StatusMethodNotAllowed) {
			statusCode, err = w.deleteOnce(ctx, target, true)
			if err != nil {
				if mutated {
					w.cache.Clear()
				}
				return err
			}
		}
		if statusCode != http.StatusOK && statusCode != http.StatusNoContent && statusCode != http.StatusAccepted && statusCode != http.StatusNotFound {
			if mutated {
				w.cache.Clear()
			}
			return mapWebDAVStatusError("删除", target, statusCode)
		}
		mutated = true
	}
	if mutated {
		w.cache.Clear()
	}
	return nil
}

func (w *Driver) deleteOnce(ctx context.Context, target string, trailingSlash bool) (int, error) {
	req, err := w.newRequest(ctx, http.MethodDelete, w.remoteURL(target, trailingSlash), nil)
	if err != nil {
		return 0, err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func (w *Driver) ResolveStream(ctx context.Context, ref, userAgent string) (*vfsplugin.StreamResolution, error) {
	target := vfsplugin.ResolveRefAsPath(ref)
	entry, err := w.StatByPath(ctx, target)
	if err != nil {
		return nil, err
	}
	if entry == nil || entry.IsDir {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "目标不是文件: %s", target)
	}
	hdr := make(http.Header)
	if w.token != "" {
		hdr.Set("Authorization", "Bearer "+w.token)
	} else if w.username != "" || w.password != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(w.username + ":" + w.password))
		hdr.Set("Authorization", "Basic "+cred)
	}
	if ua := strings.TrimSpace(userAgent); ua != "" {
		hdr.Set("User-Agent", ua)
	}
	mode := w.streamMode
	if mode == "" {
		mode = vfsplugin.StreamModeProxy
	}
	return &vfsplugin.StreamResolution{
		URL:         w.remoteURL(target, false),
		FileName:    entry.Name,
		FileSize:    entry.Size,
		Ref:         target,
		Header:      hdr,
		Mode:        mode,
		CacheTTLSec: 300,
		InsecureTLS: w.insecureTLS,
	}, nil
}

func (w *Driver) UploadStream(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.Reader) error {
	cleanName := strings.TrimSpace(fileName)
	if cleanName == "" || cleanName == "." || cleanName == ".." || strings.ContainsAny(cleanName, "/\\") {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的上传文件名: %s", fileName)
	}
	dstPath := vfsplugin.JoinPath(vfsplugin.ResolveRefAsPath(dstDirRef), cleanName)
	req, err := w.newRequest(ctx, http.MethodPut, w.remoteURL(dstPath, false), reader)
	if err != nil {
		return err
	}
	if fileSize >= 0 {
		req.ContentLength = fileSize
	}
	resp, err := w.streamCli.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapWebDAVStatusError("上传", dstPath, resp.StatusCode)
	}
	w.cache.Clear()
	return nil
}

const webdavExportConcurrency = 6

func (w *Driver) ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]vfsplugin.Entry, error) {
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
			items, err := w.List(walkCtx, level[0])
			if err != nil {
				return nil, err
			}
			results[0] = items
		} else {
			levelCtx, cancelLevel := context.WithCancel(walkCtx)
			workers := webdavExportConcurrency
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
						items, err := w.List(levelCtx, level[idx])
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

func (w *Driver) moveOrCopy(ctx context.Context, method, srcPath, dstPath string) error {
	isDir := false
	if cached, ok := w.cache.Get(srcPath); ok {
		isDir = cached.IsDir
	} else if srcEntry, err := w.StatByPath(ctx, srcPath); err == nil && srcEntry != nil && srcEntry.IsDir {
		isDir = true
	}
	req, err := w.newRequest(ctx, method, w.remoteURL(srcPath, isDir), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Destination", w.remoteURL(dstPath, isDir))
	req.Header.Set("Overwrite", "T")
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapWebDAVStatusError(method, srcPath+" -> "+dstPath, resp.StatusCode)
	}
	w.cache.Clear()
	return nil
}

func (w *Driver) remoteURL(cleanPath string, trailingSlash bool) string {
	joined := w.fullDAVPath(cleanPath)
	cloned := *w.baseURL
	cloned.Path = joined
	if trailingSlash && !strings.HasSuffix(cloned.Path, "/") {
		cloned.Path += "/"
	}
	return cloned.String()
}

func (w *Driver) fullDAVPath(cleanPath string) string {
	rel := strings.TrimPrefix(vfsplugin.CleanPath(cleanPath), "/")
	parts := []string{}
	if bp := strings.Trim(w.baseURL.Path, "/"); bp != "" {
		parts = append(parts, bp)
	}
	if rp := strings.Trim(w.rootPath, "/"); rp != "" {
		parts = append(parts, rp)
	}
	if rel != "" {
		parts = append(parts, rel)
	}
	if len(parts) == 0 {
		return "/"
	}
	return "/" + strings.Join(parts, "/")
}

func (w *Driver) newRequest(ctx context.Context, method, rawURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	if w.token != "" {
		req.Header.Set("Authorization", "Bearer "+w.token)
	} else if w.username != "" || w.password != "" {
		req.SetBasicAuth(w.username, w.password)
	}
	return req, nil
}

func (w *Driver) propfind(ctx context.Context, cleanPath, depth string) ([]vfsplugin.Entry, error) {
	trailingSlash := depth == "1" || vfsplugin.CleanPath(cleanPath) == "/"
	req, err := w.newRequest(ctx, "PROPFIND", w.remoteURL(cleanPath, trailingSlash), bytes.NewBufferString(propfindRequestBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")

	resp, err := w.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, mapWebDAVStatusError("PROPFIND", cleanPath, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}
	return w.parsePropfind(raw)
}

type davMultistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davProp struct {
	DisplayName      string          `xml:"displayname"`
	GetContentLength string          `xml:"getcontentlength"`
	GetLastModified  string          `xml:"getlastmodified"`
	GetETag          string          `xml:"getetag"`
	ResourceType     davResourceType `xml:"resourcetype"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (w *Driver) parsePropfind(raw []byte) ([]vfsplugin.Entry, error) {
	var ms davMultistatus
	if err := xml.Unmarshal(raw, &ms); err != nil {
		return nil, fmt.Errorf("解析 WebDAV XML 失败: %w", err)
	}
	prefix := w.fullDAVPath("/")
	if prefix == "/" {
		prefix = ""
	}
	out := make([]vfsplugin.Entry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		p := w.extractRelativePath(r.Href, prefix)
		if p == "" {
			continue
		}
		var merged davProp
		hasOK := false
		for i := range r.Propstats {
			st := strings.TrimSpace(r.Propstats[i].Status)
			if st != "" && !strings.Contains(st, " 200") && !strings.HasPrefix(st, "200") {
				continue
			}
			hasOK = true
			pItem := r.Propstats[i].Prop
			if merged.DisplayName == "" && strings.TrimSpace(pItem.DisplayName) != "" {
				merged.DisplayName = pItem.DisplayName
			}
			if merged.GetContentLength == "" && strings.TrimSpace(pItem.GetContentLength) != "" {
				merged.GetContentLength = pItem.GetContentLength
			}
			if merged.GetLastModified == "" && strings.TrimSpace(pItem.GetLastModified) != "" {
				merged.GetLastModified = pItem.GetLastModified
			}
			if merged.GetETag == "" && strings.TrimSpace(pItem.GetETag) != "" {
				merged.GetETag = pItem.GetETag
			}
			if merged.ResourceType.Collection == nil && pItem.ResourceType.Collection != nil {
				merged.ResourceType.Collection = pItem.ResourceType.Collection
			}
		}
		if !hasOK {
			continue
		}
		prop := &merged
		isDir := prop.ResourceType.Collection != nil || strings.HasSuffix(strings.TrimSpace(r.Href), "/")
		var size int64
		if !isDir && strings.TrimSpace(prop.GetContentLength) != "" {
			size, _ = strconv.ParseInt(strings.TrimSpace(prop.GetContentLength), 10, 64)
		}
		var modUnix int64
		if lm := strings.TrimSpace(prop.GetLastModified); lm != "" {
			if ts, err := http.ParseTime(lm); err == nil {
				modUnix = ts.Unix()
			} else if ts, err := time.Parse(time.RFC3339, lm); err == nil {
				modUnix = ts.Unix()
			}
		}
		name := strings.TrimSpace(prop.DisplayName)
		if name == "" {
			if p == "/" {
				name = "/"
			} else {
				name = path.Base(p)
			}
		}
		etag := strings.Trim(strings.TrimSpace(prop.GetETag), `"`)
		out = append(out, vfsplugin.Entry{
			ID:       p,
			ParentID: vfsplugin.ParentPath(p),
			Name:     name,
			Path:     p,
			Size:     size,
			IsDir:    isDir,
			ModTime:  modUnix,
			Hash:     etag,
			Ref:      p,
		})
	}
	return out, nil
}

func (w *Driver) extractRelativePath(href, davPrefix string) string {
	trimmed := strings.TrimSpace(href)
	if trimmed == "" {
		return ""
	}
	var rawPath string
	if parsed, err := url.Parse(trimmed); err == nil && parsed.Path != "" {
		// url.Parse already performs a single percent-decode into parsed.Path; do NOT unescape a second time.
		rawPath = parsed.Path
	} else if unescaped, err := url.PathUnescape(trimmed); err == nil {
		rawPath = unescaped
	} else {
		rawPath = trimmed
	}
	cleanRaw := vfsplugin.CleanPath(rawPath)
	if davPrefix != "" {
		if cleanRaw == davPrefix {
			return "/"
		}
		if strings.HasPrefix(cleanRaw, davPrefix+"/") {
			return vfsplugin.CleanPath(strings.TrimPrefix(cleanRaw, davPrefix))
		}
		return ""
	}
	return cleanRaw
}

var (
	_ vfsplugin.Instance     = (*Driver)(nil)
	_ vfsplugin.TreeExporter = (*Driver)(nil)
	_ vfsplugin.Uploader     = (*Driver)(nil)
)
