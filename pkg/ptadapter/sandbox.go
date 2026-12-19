package ptadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/cascadia"
	"github.com/dop251/goja"
	"golang.org/x/net/html"
)

const (
	DefaultExecTimeout = 20 * time.Second
	MaxExecTimeout     = 30 * time.Second
	MaxCallStackSize   = 128
	MaxHTTPRequests    = 32
	MaxResponseBytes   = 16 * 1024 * 1024
	MaxTorrentBytes    = 10 * 1024 * 1024
	MaxRedirects       = 10
)

var forbiddenManualHeaders = map[string]struct{}{
	"cookie":              {},
	"authorization":       {},
	"x-api-key":           {},
	"proxy-authorization": {},
}

const (
	maxCompiledPrograms  = 256
	maxCompiledSelectors = 512
)

var (
	defaultSandboxTransport = func() *http.Transport {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = 64
		tr.MaxIdleConnsPerHost = 16
		tr.IdleConnTimeout = 90 * time.Second
		tr.ForceAttemptHTTP2 = true
		return tr
	}()

	programCacheMu sync.RWMutex
	programCache   = make(map[[32]byte]*goja.Program)

	selectorCacheMu sync.RWMutex
	selectorCache   = make(map[string]cascadia.Selector)
)

func getCompiledProgram(id, script string) (*goja.Program, error) {
	sum := sha256.Sum256([]byte(script))
	programCacheMu.RLock()
	if prog, ok := programCache[sum]; ok {
		programCacheMu.RUnlock()
		return prog, nil
	}
	programCacheMu.RUnlock()

	prog, err := goja.Compile(id+".js", script, false)
	if err != nil {
		return nil, err
	}
	programCacheMu.Lock()
	if len(programCache) >= maxCompiledPrograms {
		clear(programCache)
	}
	programCache[sum] = prog
	programCacheMu.Unlock()
	return prog, nil
}

func compileCSSSelector(selector string) (cascadia.Selector, error) {
	selectorCacheMu.RLock()
	if sel, ok := selectorCache[selector]; ok {
		selectorCacheMu.RUnlock()
		return sel, nil
	}
	selectorCacheMu.RUnlock()

	sel, err := cascadia.Compile(selector)
	if err != nil {
		return nil, err
	}
	selectorCacheMu.Lock()
	if len(selectorCache) >= maxCompiledSelectors {
		clear(selectorCache)
	}
	selectorCache[selector] = sel
	selectorCacheMu.Unlock()
	return sel, nil
}

// RuntimeOptions 控制沙箱单次执行的 HTTP 客户端、基础地址与安全超时。
type RuntimeOptions struct {
	BaseURL     string
	Credentials AdapterCredentials
	HTTPClient  *http.Client
	Timeout     time.Duration
}

type sandboxHTTPState struct {
	pkg        *AdapterPackage
	baseURL    string
	creds      AdapterCredentials
	client     *http.Client
	reqCount   atomic.Int32
	primarySet map[string]struct{}
	networkSet map[string]struct{}
	credSet    map[string]struct{}
}

func newSandboxHTTPState(pkg *AdapterPackage, opts RuntimeOptions) *sandboxHTTPState {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = pkg.PrimaryBaseURL()
	}

	primarySet := make(map[string]struct{}, len(pkg.Domains)+1)
	networkSet := make(map[string]struct{}, len(pkg.Domains)+len(pkg.NetworkDomains)+len(pkg.CredentialDomains)+1)
	credSet := make(map[string]struct{}, len(pkg.CredentialDomains))

	for _, d := range pkg.Domains {
		primarySet[d] = struct{}{}
		networkSet[d] = struct{}{}
	}
	if u, err := neturl.Parse(baseURL); err == nil && u.Hostname() != "" {
		h := strings.ToLower(u.Hostname())
		primarySet[h] = struct{}{}
		networkSet[h] = struct{}{}
	}
	for _, d := range pkg.NetworkDomains {
		networkSet[d] = struct{}{}
	}
	for _, d := range pkg.CredentialDomains {
		credSet[d] = struct{}{}
		networkSet[d] = struct{}{}
	}

	baseClient := opts.HTTPClient
	var transport http.RoundTripper
	if baseClient != nil {
		transport = baseClient.Transport
	}
	if transport == nil {
		transport = defaultSandboxTransport
	}

	st := &sandboxHTTPState{
		pkg:        pkg,
		baseURL:    baseURL,
		creds:      opts.Credentials,
		primarySet: primarySet,
		networkSet: networkSet,
		credSet:    credSet,
	}

	st.client = &http.Client{
		Transport: transport,
		Timeout:   20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= MaxRedirects {
				return errors.New("redirect limit exceeded")
			}
			if err := st.validateTargetURL(req.URL); err != nil {
				return err
			}
			// 重定向离开允许注入凭据的域名时强制剥离所有凭据头。
			if !st.canInjectCredentials(req.URL) {
				req.Header.Del("Cookie")
				req.Header.Del("Authorization")
				req.Header.Del("X-API-Key")
			}
			return nil
		},
	}
	return st
}

func (s *sandboxHTTPState) isHostAllowed(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	_, ok := s.networkSet[h]
	return ok
}

func (s *sandboxHTTPState) isPrimaryHost(host string) bool {
	_, ok := s.primarySet[strings.ToLower(strings.TrimSpace(host))]
	return ok
}

func (s *sandboxHTTPState) canInjectCredentials(u *neturl.URL) bool {
	if u == nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if s.isPrimaryHost(h) {
		return true
	}
	if _, ok := s.credSet[h]; ok {
		// 跨域 credential_domains 仅允许标准 HTTPS 443 端口
		port := u.Port()
		return strings.EqualFold(u.Scheme, "https") && (port == "" || port == "443")
	}
	return false
}

func (s *sandboxHTTPState) validateTargetURL(u *neturl.URL) error {
	if u == nil {
		return errors.New("invalid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("disallowed URL scheme: %s", scheme)
	}
	if !s.isHostAllowed(u.Hostname()) {
		return fmt.Errorf("host %q is not in adapter domain allowlist", u.Hostname())
	}
	return nil
}

func (s *sandboxHTTPState) injectCredentials(req *http.Request, authMode string) {
	mode := strings.ToLower(strings.TrimSpace(authMode))
	if mode == "" {
		mode = "all"
	}
	if mode == "none" || !s.canInjectCredentials(req.URL) {
		return
	}
	switch mode {
	case "all":
		if s.creds.Cookie != "" {
			req.Header.Set("Cookie", s.creds.Cookie)
		}
		if s.creds.Authorization != "" {
			req.Header.Set("Authorization", s.creds.Authorization)
		}
		if s.creds.APIKey != "" {
			req.Header.Set("x-api-key", s.creds.APIKey)
		}
	case "cookie":
		if s.creds.Cookie != "" {
			req.Header.Set("Cookie", s.creds.Cookie)
		}
	case "authorization":
		if s.creds.Authorization != "" {
			req.Header.Set("Authorization", s.creds.Authorization)
		}
	case "api_key":
		if s.creds.APIKey != "" {
			req.Header.Set("x-api-key", s.creds.APIKey)
		}
	}
}

func (s *sandboxHTTPState) doRequest(ctx context.Context, method, rawURL string, body []byte, opts map[string]any, maxBytes int64) (int, string, map[string]string, []byte, error) {
	if s.reqCount.Add(1) > MaxHTTPRequests {
		return 0, "", nil, nil, fmt.Errorf("HTTP request quota exceeded (max %d)", MaxHTTPRequests)
	}

	resolved := s.resolveURL(rawURL, s.baseURL)
	parsed, err := neturl.Parse(resolved)
	if err != nil {
		return 0, "", nil, nil, errors.New("invalid request URL")
	}
	if err := s.validateTargetURL(parsed); err != nil {
		return 0, "", nil, nil, err
	}

	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, parsed.String(), reader)
	if err != nil {
		return 0, "", nil, nil, errors.New("failed to construct HTTP request")
	}

	ua := strings.TrimSpace(s.creds.UserAgent)
	if ua == "" {
		ua = "Mozilla/5.0 (compatible; Hexgate-PT-Adapter/1.0)"
	}
	req.Header.Set("User-Agent", ua)

	authMode := "all"
	if opts != nil {
		if rawAuth, ok := opts["auth"].(string); ok && strings.TrimSpace(rawAuth) != "" {
			authMode = rawAuth
		}
		if rawHeaders, ok := opts["headers"].(map[string]any); ok {
			for k, v := range rawHeaders {
				lk := strings.ToLower(strings.TrimSpace(k))
				if _, forbidden := forbiddenManualHeaders[lk]; forbidden {
					return 0, "", nil, nil, fmt.Errorf("manual %q header is forbidden; use opts.auth instead", k)
				}
				if lk == "" {
					continue
				}
				req.Header.Set(k, fmt.Sprint(v))
			}
		}
	}

	s.injectCredentials(req, authMode)

	resp, err := s.client.Do(req)
	if err != nil {
		// 脱敏网络报错，避免泄露敏感 URL query 或响应内容
		return 0, "", nil, nil, sanitizeNetworkError(err)
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, maxBytes+1)
	rawBytes, err := io.ReadAll(limited)
	if err != nil {
		return 0, "", nil, nil, errors.New("failed reading HTTP response body")
	}
	if int64(len(rawBytes)) > maxBytes {
		return 0, "", nil, nil, fmt.Errorf("HTTP response exceeded size limit (%d bytes)", maxBytes)
	}

	respHeaders := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		lk := strings.ToLower(k)
		// 不向脚本暴露 Set-Cookie 原始值
		if lk == "set-cookie" {
			continue
		}
		if len(vals) > 0 {
			respHeaders[lk] = strings.Join(vals, ", ")
		}
	}
	finalURL := parsed.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return resp.StatusCode, finalURL, respHeaders, rawBytes, nil
}

func (s *sandboxHTTPState) resolveURL(path, base string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return base
	}
	ref, err := neturl.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	if ref.IsAbs() {
		return ref.String()
	}
	b := strings.TrimSpace(base)
	if b == "" {
		b = s.baseURL
	}
	bu, err := neturl.Parse(b)
	if err != nil {
		return trimmed
	}
	return bu.ResolveReference(ref).String()
}

func sanitizeNetworkError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *neturl.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return fmt.Errorf("HTTP request failed: %v", urlErr.Err)
	}
	return errors.New("HTTP request failed")
}

// sanitizeScriptError 隐藏潜在的响应正文或凭据，仅保留简短安全的错误位置/原因。
func sanitizeScriptError(err error) error {
	if err == nil {
		return nil
	}
	var interrupted *goja.InterruptedError
	if errors.As(err, &interrupted) {
		return fmt.Errorf("脚本执行中断: %v", interrupted.Value())
	}
	var jsErr *goja.Exception
	if errors.As(err, &jsErr) {
		msg := strings.TrimSpace(jsErr.Value().String())
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		return fmt.Errorf("脚本执行异常: %s", msg)
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	return fmt.Errorf("脚本执行失败: %s", msg)
}

// Execute 在受控 Goja 沙箱中执行自定义站点适配包指定操作。
func Execute(ctx context.Context, pkg *AdapterPackage, operation string, input ExecutionInput, opts RuntimeOptions) (any, error) {
	if pkg == nil {
		return nil, errors.New("适配包不能为空")
	}
	if err := pkg.NormalizeAndValidate(); err != nil {
		return nil, err
	}
	op := strings.ToLower(strings.TrimSpace(operation))
	if !pkg.SupportsOperation(op) {
		return nil, fmt.Errorf("适配包 %q 未声明支持操作 %q", pkg.ID, op)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultExecTimeout
	}
	if timeout > MaxExecTimeout {
		timeout = MaxExecTimeout
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	vm := goja.New()
	vm.SetMaxCallStackSize(MaxCallStackSize)

	// 超时或外部取消时强制中断 Goja VM（防死循环）
	stopDone := make(chan struct{})
	go func() {
		select {
		case <-execCtx.Done():
			vm.Interrupt("execution timeout or cancelled")
		case <-stopDone:
		}
	}()
	defer close(stopDone)

	httpState := newSandboxHTTPState(pkg, opts)
	if err := registerSandboxBuiltins(execCtx, vm, httpState); err != nil {
		return nil, err
	}

	prog, err := getCompiledProgram(pkg.ID, pkg.Script)
	if err != nil {
		return nil, sanitizeScriptError(err)
	}
	if _, err := vm.RunProgram(prog); err != nil {
		return nil, sanitizeScriptError(err)
	}

	fnVal := vm.Get(op)
	fn, ok := goja.AssertFunction(fnVal)
	if !ok {
		return nil, fmt.Errorf("脚本中未找到顶层函数 %s(ctx)", op)
	}

	settingsMap := make(map[string]string, len(pkg.SettingsFields))
	for _, f := range pkg.SettingsFields {
		if f.Default != "" {
			settingsMap[f.Key] = f.Default
		}
	}
	for k, v := range opts.Credentials.Settings {
		settingsMap[k] = v
	}

	jsCtx := map[string]any{
		"base_url": httpState.baseURL,
		"rss_url":  strings.TrimSpace(opts.Credentials.RSSURL),
		"settings": settingsMap,
		"input": map[string]any{
			"query":        input.Query,
			"imdb_id":      input.IMDbID,
			"tmdb_id":      input.TMDBID,
			"media_type":   input.MediaType,
			"page":         maxInt(input.Page, 1),
			"max_pages":    maxInt(input.MaxPages, 1),
			"limit":        maxInt(input.Limit, 50),
			"torrent_id":   input.TorrentID,
			"download_url": input.DownloadURL,
		},
	}

	res, err := fn(goja.Undefined(), vm.ToValue(jsCtx))
	if err != nil {
		return nil, sanitizeScriptError(err)
	}
	if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return nil, nil
	}
	return res.Export(), nil
}

// ExecuteItems 执行 latest/search/rss 并规范解码为 []AdapterItem。
func ExecuteItems(ctx context.Context, pkg *AdapterPackage, operation string, input ExecutionInput, opts RuntimeOptions) ([]AdapterItem, error) {
	raw, err := Execute(ctx, pkg, operation, input, opts)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return []AdapterItem{}, nil
	}
	if obj, ok := raw.(map[string]any); ok {
		if inner, exists := obj["items"]; exists {
			raw = inner
		}
	}
	if items, ok := decodeAdapterItemsDirect(raw); ok {
		return items, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("序列化脚本返回列表失败: %w", err)
	}
	var items []AdapterItem
	if err := json.Unmarshal(b, &items); err != nil {
		return nil, fmt.Errorf("脚本返回条目格式不符合契约: %w", err)
	}
	return items, nil
}

// ExecuteDownload 执行 download(ctx) 并规范解码为 AdapterDownloadResult。
func ExecuteDownload(ctx context.Context, pkg *AdapterPackage, input ExecutionInput, opts RuntimeOptions) (*AdapterDownloadResult, error) {
	raw, err := Execute(ctx, pkg, "download", input, opts)
	if err != nil {
		return nil, err
	}
	if out, ok := decodeAdapterDownloadDirect(raw); ok {
		return out, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("序列化下载结果失败: %w", err)
	}
	var out AdapterDownloadResult
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("download 返回格式不符合契约: %w", err)
	}
	return &out, nil
}

// ExecuteProfile 执行 profile(ctx) 并规范解码为 AdapterProfile。
func ExecuteProfile(ctx context.Context, pkg *AdapterPackage, opts RuntimeOptions) (*AdapterProfile, error) {
	raw, err := Execute(ctx, pkg, "profile", ExecutionInput{}, opts)
	if err != nil {
		return nil, err
	}
	if out, ok := decodeAdapterProfileDirect(raw); ok {
		return out, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("序列化站点资料失败: %w", err)
	}
	var out AdapterProfile
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("profile 返回格式不符合契约: %w", err)
	}
	return &out, nil
}

func mapGetString(m map[string]any, key string) (string, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

func mapGetBool(m map[string]any, key string) (bool, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return false, true
	}
	b, ok := v.(bool)
	return b, ok
}

func mapGetInt64(m map[string]any, key string) (int64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, true
	}
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

func mapGetFloat64(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, true
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

func decodeAdapterItemsDirect(raw any) ([]AdapterItem, bool) {
	if raw == nil {
		return []AdapterItem{}, true
	}
	slice, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	items := make([]AdapterItem, 0, len(slice))
	for _, elem := range slice {
		if elem == nil {
			items = append(items, AdapterItem{})
			continue
		}
		m, ok := elem.(map[string]any)
		if !ok {
			return nil, false
		}
		var it AdapterItem
		var ok1 bool
		if it.TorrentID, ok1 = mapGetString(m, "torrent_id"); !ok1 {
			return nil, false
		}
		if it.Title, ok1 = mapGetString(m, "title"); !ok1 {
			return nil, false
		}
		if it.Subtitle, ok1 = mapGetString(m, "subtitle"); !ok1 {
			return nil, false
		}
		if it.PageURL, ok1 = mapGetString(m, "page_url"); !ok1 {
			return nil, false
		}
		if it.DownloadURL, ok1 = mapGetString(m, "download_url"); !ok1 {
			return nil, false
		}
		if it.SizeBytes, ok1 = mapGetInt64(m, "size_bytes"); !ok1 {
			return nil, false
		}
		var seeders, leechers int64
		if seeders, ok1 = mapGetInt64(m, "seeders"); !ok1 {
			return nil, false
		}
		if leechers, ok1 = mapGetInt64(m, "leechers"); !ok1 {
			return nil, false
		}
		it.Seeders = int(seeders)
		it.Leechers = int(leechers)
		if it.PublishTime, ok1 = mapGetString(m, "publish_time"); !ok1 {
			return nil, false
		}
		if it.IMDbID, ok1 = mapGetString(m, "imdb_id"); !ok1 {
			return nil, false
		}
		if it.Free, ok1 = mapGetBool(m, "free"); !ok1 {
			return nil, false
		}
		if it.FreeFactor, ok1 = mapGetFloat64(m, "free_factor"); !ok1 {
			return nil, false
		}
		if it.HR, ok1 = mapGetBool(m, "hr"); !ok1 {
			return nil, false
		}
		if it.Category, ok1 = mapGetString(m, "category"); !ok1 {
			return nil, false
		}
		items = append(items, it)
	}
	return items, true
}

func decodeAdapterDownloadDirect(raw any) (*AdapterDownloadResult, bool) {
	if raw == nil {
		return &AdapterDownloadResult{}, true
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	var out AdapterDownloadResult
	var ok1 bool
	if out.TorrentBase64, ok1 = mapGetString(m, "torrent_base64"); !ok1 {
		return nil, false
	}
	if out.DownloadURL, ok1 = mapGetString(m, "download_url"); !ok1 {
		return nil, false
	}
	if out.FileName, ok1 = mapGetString(m, "file_name"); !ok1 {
		return nil, false
	}
	return &out, true
}

func decodeAdapterProfileDirect(raw any) (*AdapterProfile, bool) {
	if raw == nil {
		return &AdapterProfile{}, true
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	var out AdapterProfile
	var ok1 bool
	if out.Username, ok1 = mapGetString(m, "username"); !ok1 {
		return nil, false
	}
	if out.UserLevel, ok1 = mapGetString(m, "user_level"); !ok1 {
		return nil, false
	}
	if out.UploadedBytes, ok1 = mapGetInt64(m, "uploaded_bytes"); !ok1 {
		return nil, false
	}
	if out.DownloadedBytes, ok1 = mapGetInt64(m, "downloaded_bytes"); !ok1 {
		return nil, false
	}
	if out.Ratio, ok1 = mapGetFloat64(m, "ratio"); !ok1 {
		return nil, false
	}
	if out.Bonus, ok1 = mapGetFloat64(m, "bonus"); !ok1 {
		return nil, false
	}
	var unread int64
	if unread, ok1 = mapGetInt64(m, "unread_messages"); !ok1 {
		return nil, false
	}
	out.UnreadMessages = int(unread)
	return &out, true
}

func registerSandboxBuiltins(ctx context.Context, vm *goja.Runtime, st *sandboxHTTPState) error {
	set := func(name string, fn any) error {
		return vm.Set(name, fn)
	}

	if err := set("http_get", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("http_get requires url argument"))
		}
		rawURL := call.Argument(0).String()
		var opts map[string]any
		if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			if m, ok := call.Argument(1).Export().(map[string]any); ok {
				opts = m
			}
		}
		status, finalURL, headers, body, err := st.doRequest(ctx, http.MethodGet, rawURL, nil, opts, MaxResponseBytes)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(map[string]any{
			"status":  status,
			"url":     finalURL,
			"headers": headers,
			"body":    string(body),
		})
	}); err != nil {
		return err
	}

	if err := set("http_post", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("http_post requires url argument"))
		}
		rawURL := call.Argument(0).String()
		var bodyBytes []byte
		if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			arg1 := call.Argument(1).Export()
			switch v := arg1.(type) {
			case string:
				bodyBytes = []byte(v)
			default:
				b, err := json.Marshal(v)
				if err != nil {
					panic(vm.NewTypeError("failed to serialize http_post body"))
				}
				bodyBytes = b
			}
		}
		var opts map[string]any
		if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Argument(2)) && !goja.IsNull(call.Argument(2)) {
			if m, ok := call.Argument(2).Export().(map[string]any); ok {
				opts = m
			}
		}
		status, finalURL, headers, body, err := st.doRequest(ctx, http.MethodPost, rawURL, bodyBytes, opts, MaxResponseBytes)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(map[string]any{
			"status":  status,
			"url":     finalURL,
			"headers": headers,
			"body":    string(body),
		})
	}); err != nil {
		return err
	}

	if err := set("torrent_get", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("torrent_get requires url argument"))
		}
		rawURL := call.Argument(0).String()
		var opts map[string]any
		if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			if m, ok := call.Argument(1).Export().(map[string]any); ok {
				opts = m
			}
		}
		status, _, _, body, err := st.doRequest(ctx, http.MethodGet, rawURL, nil, opts, MaxTorrentBytes)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		if status < 200 || status >= 300 {
			panic(vm.NewGoError(fmt.Errorf("torrent_get received non-2xx HTTP status %d", status)))
		}
		return vm.ToValue(base64.StdEncoding.EncodeToString(body))
	}); err != nil {
		return err
	}

	if err := set("html_select", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			panic(vm.NewTypeError("html_select requires (html, selector)"))
		}
		rawHTML := call.Argument(0).String()
		selector := call.Argument(1).String()
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			panic(vm.NewGoError(errors.New("failed to parse HTML")))
		}
		sel, err := compileCSSSelector(selector)
		if err != nil {
			panic(vm.NewGoError(fmt.Errorf("invalid CSS selector %q", selector)))
		}
		nodes := sel.MatchAll(doc)
		return buildHTMLSelectionArray(vm, nodes)
	}); err != nil {
		return err
	}

	if err := set("rss_items", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("rss_items requires xml string"))
		}
		items, err := parseRSSXML(call.Argument(0).String())
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(items)
	}); err != nil {
		return err
	}

	if err := set("json_parse", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return goja.Null()
		}
		var out any
		if err := json.Unmarshal([]byte(call.Argument(0).String()), &out); err != nil {
			panic(vm.NewGoError(errors.New("invalid JSON string")))
		}
		return vm.ToValue(out)
	}); err != nil {
		return err
	}

	if err := set("json_stringify", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return vm.ToValue("null")
		}
		b, err := json.Marshal(call.Argument(0).Export())
		if err != nil {
			panic(vm.NewGoError(errors.New("failed to stringify JSON")))
		}
		return vm.ToValue(string(b))
	}); err != nil {
		return err
	}

	if err := set("absolute_url", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return vm.ToValue(st.baseURL)
		}
		path := call.Argument(0).String()
		base := st.baseURL
		if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			if customBase := strings.TrimSpace(call.Argument(1).String()); customBase != "" {
				base = customBase
			}
		}
		return vm.ToValue(st.resolveURL(path, base))
	}); err != nil {
		return err
	}

	if err := set("url_encode", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return vm.ToValue("")
		}
		return vm.ToValue(neturl.QueryEscape(call.Argument(0).String()))
	}); err != nil {
		return err
	}

	return nil
}

func buildHTMLSelectionArray(vm *goja.Runtime, nodes []*html.Node) goja.Value {
	arr := make([]any, 0, len(nodes))
	for _, n := range nodes {
		arr = append(arr, buildHTMLNodeObject(vm, n))
	}
	return vm.ToValue(arr)
}

func buildHTMLNodeObject(vm *goja.Runtime, n *html.Node) *goja.Object {
	obj := vm.NewObject()

	var (
		textReady  bool
		textVal    goja.Value
		htmlReady  bool
		htmlVal    goja.Value
		attrsReady bool
		attrsVal   goja.Value
	)

	_ = obj.DefineAccessorProperty("text", vm.ToValue(func(goja.FunctionCall) goja.Value {
		if !textReady {
			textVal = vm.ToValue(strings.TrimSpace(extractNodeText(n)))
			textReady = true
		}
		return textVal
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)

	_ = obj.DefineAccessorProperty("html", vm.ToValue(func(goja.FunctionCall) goja.Value {
		if !htmlReady {
			var htmlBuf bytes.Buffer
			_ = html.Render(&htmlBuf, n)
			htmlVal = vm.ToValue(htmlBuf.String())
			htmlReady = true
		}
		return htmlVal
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)

	_ = obj.DefineAccessorProperty("attrs", vm.ToValue(func(goja.FunctionCall) goja.Value {
		if !attrsReady {
			attrs := make(map[string]string, len(n.Attr))
			for _, a := range n.Attr {
				attrs[a.Key] = a.Val
			}
			attrsVal = vm.ToValue(attrs)
			attrsReady = true
		}
		return attrsVal
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)

	_ = obj.Set("select", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return vm.ToValue([]any{})
		}
		selector := call.Argument(0).String()
		subSel, err := compileCSSSelector(selector)
		if err != nil {
			panic(vm.NewGoError(fmt.Errorf("invalid CSS selector %q", selector)))
		}
		return buildHTMLSelectionArray(vm, subSel.MatchAll(n))
	})
	return obj
}

func extractNodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

type rssDocument struct {
	Channel struct {
		Items []struct {
			Title       string `xml:"title"`
			Link        string `xml:"link"`
			GUID        string `xml:"guid"`
			PubDate     string `xml:"pubDate"`
			Description string `xml:"description"`
			Enclosure   struct {
				URL    string `xml:"url,attr"`
				Length string `xml:"length,attr"`
			} `xml:"enclosure"`
		} `xml:"item"`
	} `xml:"channel"`
}

func parseRSSXML(rawXML string) ([]map[string]any, error) {
	var doc rssDocument
	if err := xml.Unmarshal([]byte(rawXML), &doc); err != nil {
		return nil, errors.New("invalid RSS XML")
	}
	out := make([]map[string]any, 0, len(doc.Channel.Items))
	for _, it := range doc.Channel.Items {
		sizeVal, _ := strconv.ParseInt(strings.TrimSpace(it.Enclosure.Length), 10, 64)
		dlURL := strings.TrimSpace(it.Enclosure.URL)
		if dlURL == "" {
			dlURL = strings.TrimSpace(it.Link)
		}
		out = append(out, map[string]any{
			"title":        strings.TrimSpace(it.Title),
			"guid":         strings.TrimSpace(it.GUID),
			"page_url":     strings.TrimSpace(it.Link),
			"download_url": dlURL,
			"size":         sizeVal,
			"publish_time": strings.TrimSpace(it.PubDate),
			"description":  strings.TrimSpace(it.Description),
		})
	}
	return out, nil
}

func maxInt(v, fallback int) int {
	if v <= 0 {
		return fallback
	}
	return v
}
