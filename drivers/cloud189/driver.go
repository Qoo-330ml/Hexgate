package main

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// Config configures a Cloud189 PC-protocol driver adapted from OpenList drivers/189pc.
type Config struct {
	ID           string
	Name         string
	RootPath     string
	RootFolderID string
	AccessToken  string
	RefreshToken string
	DriveType    string // personal | family
	FamilyID     string
	StreamMode   string
	InsecureTLS  bool
	StateDir     string

	// Optional endpoint overrides for unit testing.
	APIURL    string
	AuthURL   string
	UploadURL string
}

type cloud189TokenState struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

type cloud189String string

func (s *cloud189String) UnmarshalJSON(b []byte) error {
	*s = cloud189String(strings.Trim(string(b), `"`))
	return nil
}

type cloud189RespErr struct {
	ResCode    any      `json:"res_code"`
	ResMessage string   `json:"res_message"`
	XMLName    xml.Name `xml:"error"`
	Code       string   `json:"code" xml:"code"`
	Message    string   `json:"message" xml:"message"`
	Msg        string   `json:"msg"`
	ErrorCode  string   `json:"errorCode"`
	ErrorMsg   string   `json:"errorMsg"`
	ErrorText  string   `json:"error"`
}

func (e *cloud189RespErr) HasError() bool {
	switch v := e.ResCode.(type) {
	case float64:
		if v != 0 {
			return true
		}
	case int:
		if v != 0 {
			return true
		}
	case string:
		if v != "" && v != "0" {
			return true
		}
	}
	return (e.Code != "" && e.Code != "SUCCESS") || e.ErrorCode != "" || e.ErrorText != ""
}

func (e *cloud189RespErr) Error() string {
	if e.ResMessage != "" {
		return fmt.Sprintf("res_code=%v msg=%s", e.ResCode, e.ResMessage)
	}
	if e.ErrorMsg != "" {
		return fmt.Sprintf("errorCode=%s msg=%s", e.ErrorCode, e.ErrorMsg)
	}
	if e.Message != "" {
		return fmt.Sprintf("code=%s msg=%s", firstNonEmpty(e.Code, e.ErrorText), e.Message)
	}
	if e.Msg != "" {
		return fmt.Sprintf("code=%s msg=%s", e.Code, e.Msg)
	}
	return fmt.Sprintf("code=%v", firstNonEmpty(e.Code, e.ErrorCode, e.ErrorText, fmt.Sprint(e.ResCode)))
}

type userSessionResp struct {
	ResCode             int    `json:"res_code"`
	ResMessage          string `json:"res_message"`
	LoginName           string `json:"loginName"`
	SessionKey          string `json:"sessionKey"`
	SessionSecret       string `json:"sessionSecret"`
	FamilySessionKey    string `json:"familySessionKey"`
	FamilySessionSecret string `json:"familySessionSecret"`
}

type appSessionResp struct {
	userSessionResp
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

type cloud189File struct {
	ID         cloud189String `json:"id"`
	Name       string         `json:"name"`
	Size       int64          `json:"size"`
	MD5        string         `json:"md5"`
	LastOpTime string         `json:"lastOpTime"`
	CreateDate string         `json:"createDate"`
	Icon       struct {
		SmallURL string `json:"smallUrl"`
	} `json:"icon"`
}

type cloud189Folder struct {
	ID         cloud189String `json:"id"`
	ParentID   cloud189String `json:"parentId"`
	Name       string         `json:"name"`
	LastOpTime string         `json:"lastOpTime"`
	CreateDate string         `json:"createDate"`
}

type cloud189FilesResp struct {
	FileListAO struct {
		Count      int              `json:"count"`
		FileList   []cloud189File   `json:"fileList"`
		FolderList []cloud189Folder `json:"folderList"`
	} `json:"fileListAO"`
}

type cloud189BatchTaskInfo struct {
	FileID   string `json:"fileId"`
	FileName string `json:"fileName"`
	IsFolder int    `json:"isFolder"`
}

// Driver implements vfsplugin.Instance and optional capabilities for Cloud189 PC protocol.
type Driver struct {
	id           string
	name         string
	apiURL       string
	authURL      string
	uploadURL    string
	rootPath     string
	rootFolderID string
	isFamily     bool
	streamMode   vfsplugin.StreamMode
	insecureTLS  bool
	statePath    string

	httpClient       *http.Client
	noRedirectClient *http.Client

	refreshMu    sync.Mutex
	authMu       sync.RWMutex
	accessToken  string
	refreshToken string
	session      *userSessionResp
	familyID     string

	mu            sync.RWMutex
	cache         *vfsplugin.EntryCache
	resolvedRoot  bool
	effectiveRoot string

	familyFlight vfsplugin.FlightGroup[string]
	rootFlight   vfsplugin.FlightGroup[string]
	listFlight   vfsplugin.FlightGroup[cloud189DirListing]
}

type cloud189DirListing struct {
	folders []cloud189Folder
	files   []cloud189File
}

// NewDriver constructs a Cloud189 PC-protocol plugin instance.
func NewDriver(cfg Config) (*Driver, error) {
	accessTok := strings.TrimSpace(cfg.AccessToken)
	refreshTok := strings.TrimSpace(cfg.RefreshToken)
	if accessTok == "" && refreshTok == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "天翼云盘需提供 Refresh Token 或 Access Token（可通过扫码登录获取）")
	}

	apiURL := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if apiURL == "" {
		apiURL = defaultCloud189APIURL
	}
	authURL := strings.TrimRight(strings.TrimSpace(cfg.AuthURL), "/")
	if authURL == "" {
		authURL = defaultCloud189AuthURL
	}
	uploadURL := strings.TrimRight(strings.TrimSpace(cfg.UploadURL), "/")
	if uploadURL == "" {
		uploadURL = defaultCloud189UploadURL
	}

	transport := vfsplugin.NewPooledTransport(cfg.InsecureTLS)

	mode := vfsplugin.StreamModeRedirect
	if strings.EqualFold(strings.TrimSpace(cfg.StreamMode), string(vfsplugin.StreamModeProxy)) {
		mode = vfsplugin.StreamModeProxy
	}

	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		stateDir = strings.TrimSpace(os.Getenv("HEXGATE_PLUGIN_STATE_DIR"))
	}
	statePath := ""
	if stateDir != "" {
		key := strings.TrimSpace(cfg.ID)
		if key == "" {
			key = strings.TrimSpace(cfg.Name)
		}
		if key == "" {
			key = firstNonEmpty(refreshTok, accessTok)
		}
		statePath = filepath.Join(stateDir, "cloud189", hashKey(key)+".json")
	}

	d := &Driver{
		id:           strings.TrimSpace(cfg.ID),
		name:         strings.TrimSpace(cfg.Name),
		apiURL:       apiURL,
		authURL:      authURL,
		uploadURL:    uploadURL,
		rootPath:     vfsplugin.CleanPath(cfg.RootPath),
		rootFolderID: strings.TrimSpace(cfg.RootFolderID),
		isFamily:     strings.EqualFold(strings.TrimSpace(cfg.DriveType), "family"),
		familyID:     strings.TrimSpace(cfg.FamilyID),
		streamMode:   mode,
		insecureTLS:  cfg.InsecureTLS,
		statePath:    statePath,
		httpClient:   &http.Client{Timeout: 60 * time.Second, Transport: transport},
		noRedirectClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		accessToken:  accessTok,
		refreshToken: refreshTok,
		cache:        vfsplugin.NewEntryCache(vfsplugin.DefaultEntryCacheTTL, vfsplugin.DefaultEntryCacheMaxEntries),
	}
	d.loadCachedState()
	return d, nil
}

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

func (d *Driver) loadCachedState() {
	if d.statePath == "" {
		return
	}
	raw, err := os.ReadFile(d.statePath)
	if err != nil {
		return
	}
	var st cloud189TokenState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	if st.RefreshToken != "" && d.refreshToken == "" {
		d.refreshToken = st.RefreshToken
	}
	if st.AccessToken != "" && d.accessToken == "" {
		d.accessToken = st.AccessToken
	}
}

func (d *Driver) persistState(st cloud189TokenState) {
	if d.statePath == "" {
		return
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0o700); err != nil {
		return
	}
	tmp := d.statePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		_ = os.Rename(tmp, d.statePath)
	}
}

func (d *Driver) ensureSession(ctx context.Context) error {
	d.authMu.RLock()
	hasSess := d.session != nil && (d.session.SessionKey != "" || d.session.FamilySessionKey != "")
	d.authMu.RUnlock()
	if hasSess {
		return nil
	}
	return d.refreshSession(ctx, "")
}

func (d *Driver) refreshSession(ctx context.Context, failedSessionKey string) error {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()

	d.authMu.RLock()
	curSess := d.session
	curAccess := d.accessToken
	curRefresh := d.refreshToken
	d.authMu.RUnlock()

	// Double-check: another concurrent caller already established/rotated the session.
	if curSess != nil && (curSess.SessionKey != "" || curSess.FamilySessionKey != "") {
		if failedSessionKey == "" || (curSess.SessionKey != failedSessionKey && curSess.FamilySessionKey != failedSessionKey) {
			return nil
		}
	}

	sess, newAccess, newRefresh, err := d.fetchSession(ctx, curAccess, curRefresh, 0)
	if err != nil {
		return err
	}

	d.authMu.Lock()
	d.session = sess
	tokenChanged := false
	if newAccess != "" && newAccess != d.accessToken {
		d.accessToken = newAccess
		tokenChanged = true
	}
	if newRefresh != "" && newRefresh != d.refreshToken {
		d.refreshToken = newRefresh
		tokenChanged = true
	}
	st := cloud189TokenState{
		AccessToken:  d.accessToken,
		RefreshToken: d.refreshToken,
	}
	d.authMu.Unlock()

	if tokenChanged {
		d.persistState(st)
	}
	return nil
}

func (d *Driver) fetchSession(ctx context.Context, accessTok, refreshTok string, depth int) (*userSessionResp, string, string, error) {
	if depth > 2 {
		return nil, accessTok, refreshTok, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "天翼云盘会话刷新重试次数过多")
	}
	if accessTok == "" {
		na, nr, err := d.fetchRefreshedAccessToken(ctx, refreshTok)
		if err != nil {
			return nil, accessTok, refreshTok, err
		}
		accessTok = na
		if nr != "" {
			refreshTok = nr
		}
	}
	params := clientSuffix()
	params["returnType"] = "JSON"
	params["appId"] = cloud189AppID
	params["accessToken"] = accessTok
	reqURL, err := addQueryParams(d.apiURL+"/getSessionForPC.action", params)
	if err != nil {
		return nil, accessTok, refreshTok, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, accessTok, refreshTok, err
	}
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", defaultCloud189WebURL)
	req.Header.Set("X-Request-ID", newRequestID())

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, accessTok, refreshTok, wrap189Err("刷新天翼云盘会话失败", err)
	}
	defer vfsplugin.DrainAndClose(resp.Body)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, accessTok, refreshTok, wrap189Err("读取天翼云盘会话响应失败", err)
	}

	var apiErr cloud189RespErr
	_ = json.Unmarshal(raw, &apiErr)
	if apiErr.HasError() {
		if fmt.Sprint(apiErr.ResCode) == "UserInvalidOpenToken" || strings.Contains(string(raw), "UserInvalidOpenToken") {
			na, nr, rErr := d.fetchRefreshedAccessToken(ctx, refreshTok)
			if rErr != nil {
				return nil, accessTok, refreshTok, rErr
			}
			if nr != "" {
				refreshTok = nr
			}
			return d.fetchSession(ctx, na, refreshTok, depth+1)
		}
		return nil, accessTok, refreshTok, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "刷新天翼云盘会话失败: %s", apiErr.Error())
	}

	var sess userSessionResp
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, accessTok, refreshTok, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析天翼云盘会话失败: %v", err)
	}
	if sess.SessionKey == "" && sess.FamilySessionKey == "" {
		return nil, accessTok, refreshTok, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "天翼云盘未返回有效 sessionKey")
	}
	return &sess, accessTok, refreshTok, nil
}

func (d *Driver) fetchRefreshedAccessToken(ctx context.Context, refreshTok string) (string, string, error) {
	if strings.TrimSpace(refreshTok) == "" {
		return "", "", vfsplugin.NewError(vfsplugin.ErrCodeAuth, "天翼云盘未配置 refresh_token，请重新扫码登录")
	}
	form := url.Values{
		"clientId":     {cloud189AppID},
		"refreshToken": {refreshTok},
		"grantType":    {"refresh_token"},
		"format":       {"json"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.authURL+"/api/oauth2/refreshToken.do", strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json;charset=UTF-8")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", "", wrap189Err("刷新天翼云盘令牌失败", err)
	}
	defer vfsplugin.DrainAndClose(resp.Body)

	var out struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		Result       int    `json:"result"`
		Msg          string `json:"msg"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", "", vfsplugin.NewError(vfsplugin.ErrCodeAuth, "解析天翼令牌刷新响应失败: %v", err)
	}
	if out.Result != 0 || out.AccessToken == "" {
		return "", "", vfsplugin.NewError(vfsplugin.ErrCodeAuth, "天翼令牌已失效，请重新扫码登录: %s (result=%d)", out.Msg, out.Result)
	}
	return out.AccessToken, out.RefreshToken, nil
}

func (d *Driver) signedRequest(ctx context.Context, method, fullURL string, query map[string]string, form url.Values, encParams encryptedParams, out any, useFamily bool) ([]byte, error) {
	return d.signedRequestRetry(ctx, method, fullURL, query, form, encParams, out, useFamily, false)
}

func (d *Driver) signedRequestRetry(ctx context.Context, method, fullURL string, query map[string]string, form url.Values, encParams encryptedParams, out any, useFamily, retried bool) ([]byte, error) {
	if err := d.ensureSession(ctx); err != nil {
		return nil, err
	}

	d.authMu.RLock()
	sess := d.session
	d.authMu.RUnlock()
	if sess == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "天翼云盘会话未初始化")
	}

	sessionKey := sess.SessionKey
	sessionSecret := sess.SessionSecret
	if useFamily {
		sessionKey = firstNonEmpty(sess.FamilySessionKey, sess.SessionKey)
		sessionSecret = firstNonEmpty(sess.FamilySessionSecret, sess.SessionSecret)
	}

	q := clientSuffix()
	for k, v := range query {
		q[k] = v
	}

	encStr := ""
	if len(encParams) > 0 {
		if len(sessionSecret) < 16 {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeAuth, "天翼 sessionSecret 长度不足，无法加密参数")
		}
		var err error
		encStr, err = aesECBEncrypt(encParams.Encode(), sessionSecret[:16])
		if err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "加密天翼请求参数失败: %v", err)
		}
		q["params"] = encStr
	}

	reqURL, err := addQueryParams(fullURL, q)
	if err != nil {
		return nil, err
	}

	var bodyReader io.Reader
	if form != nil {
		bodyReader = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
	if err != nil {
		return nil, err
	}
	dateStr := getHTTPDateStr()
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", defaultCloud189WebURL)
	req.Header.Set("Date", dateStr)
	req.Header.Set("SessionKey", sessionKey)
	req.Header.Set("X-Request-ID", newRequestID())
	req.Header.Set("Signature", signatureOfHmac(sessionSecret, sessionKey, method, fullURL, dateStr, encStr))
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, wrap189Err("请求天翼云盘接口失败", err)
	}
	defer vfsplugin.DrainAndClose(resp.Body)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, wrap189Err("读取天翼云盘响应失败", err)
	}

	rawStr := string(raw)
	if !retried && (strings.Contains(rawStr, "InvalidSessionKey") || strings.Contains(rawStr, "userSessionBO is null") || resp.StatusCode == http.StatusUnauthorized) {
		if rErr := d.refreshSession(ctx, sessionKey); rErr != nil {
			return nil, rErr
		}
		return d.signedRequestRetry(ctx, method, fullURL, query, form, encParams, out, useFamily, true)
	}

	var apiErr cloud189RespErr
	_ = json.Unmarshal(raw, &apiErr)
	if !apiErr.HasError() && strings.HasPrefix(strings.TrimSpace(rawStr), "<") {
		_ = xml.Unmarshal(raw, &apiErr)
	}
	if apiErr.HasError() {
		return raw, map189APIError(apiErr)
	}
	if resp.StatusCode >= 400 {
		return raw, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "天翼云盘返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(rawStr))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return raw, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析天翼云盘响应失败: %v", err)
		}
	}
	return raw, nil
}

func (d *Driver) ensureFamilyID(ctx context.Context) (string, error) {
	if !d.isFamily {
		return "", nil
	}
	d.authMu.RLock()
	fid := d.familyID
	d.authMu.RUnlock()
	if fid != "" {
		return fid, nil
	}
	return d.familyFlight.Do(ctx, "family_id", func(fctx context.Context) (string, error) {
		d.authMu.RLock()
		if d.familyID != "" {
			id := d.familyID
			d.authMu.RUnlock()
			return id, nil
		}
		d.authMu.RUnlock()

		var resp struct {
			FamilyInfoResp []struct {
				FamilyID   int64  `json:"familyId"`
				RemarkName string `json:"remarkName"`
			} `json:"familyInfoResp"`
		}
		if _, err := d.signedRequest(fctx, http.MethodGet, d.apiURL+"/family/manage/getFamilyList.action", nil, nil, nil, &resp, true); err != nil {
			return "", err
		}
		if len(resp.FamilyInfoResp) == 0 {
			return "", vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "未找到可用家庭云，请在配置中指定 family_id")
		}
		id := strconv.FormatInt(resp.FamilyInfoResp[0].FamilyID, 10)
		d.authMu.Lock()
		d.familyID = id
		d.authMu.Unlock()
		return id, nil
	})
}

func (d *Driver) Kind() vfsplugin.Kind { return vfsplugin.Kind("cloud189") }
func (d *Driver) AccountName() string  { return d.name }

func (d *Driver) LoginCheck(ctx context.Context) error {
	if err := d.ensureSession(ctx); err != nil {
		return err
	}
	if d.isFamily {
		if _, err := d.ensureFamilyID(ctx); err != nil {
			return err
		}
	}
	_, err := d.GetSpaceInfo(ctx)
	return err
}

func (d *Driver) GetSpaceInfo(ctx context.Context) (*vfsplugin.SpaceInfo, error) {
	var resp struct {
		Account           string `json:"account"`
		CloudCapacityInfo struct {
			TotalSize int64 `json:"totalSize"`
			UsedSize  int64 `json:"usedSize"`
		} `json:"cloudCapacityInfo"`
		FamilyCapacityInfo struct {
			TotalSize int64 `json:"totalSize"`
			UsedSize  int64 `json:"usedSize"`
		} `json:"familyCapacityInfo"`
	}
	if _, err := d.signedRequest(ctx, http.MethodGet, d.apiURL+"/portal/getUserSizeInfo.action", nil, nil, nil, &resp, false); err != nil {
		return nil, err
	}
	if d.isFamily {
		return &vfsplugin.SpaceInfo{
			TotalSize: resp.FamilyCapacityInfo.TotalSize,
			UsedSize:  resp.FamilyCapacityInfo.UsedSize,
		}, nil
	}
	return &vfsplugin.SpaceInfo{
		TotalSize: resp.CloudCapacityInfo.TotalSize,
		UsedSize:  resp.CloudCapacityInfo.UsedSize,
	}, nil
}

func (d *Driver) resolveEffectiveRoot(ctx context.Context) (string, error) {
	d.mu.RLock()
	if d.resolvedRoot {
		id := d.effectiveRoot
		d.mu.RUnlock()
		return id, nil
	}
	d.mu.RUnlock()

	return d.rootFlight.Do(ctx, "root", func(fctx context.Context) (string, error) {
		d.mu.RLock()
		if d.resolvedRoot {
			id := d.effectiveRoot
			d.mu.RUnlock()
			return id, nil
		}
		d.mu.RUnlock()

		if d.isFamily {
			if _, err := d.ensureFamilyID(fctx); err != nil {
				return "", err
			}
		}

		defaultRoot := "-11"
		if d.isFamily {
			defaultRoot = ""
		}
		var id string
		switch {
		case d.rootFolderID != "":
			id = d.rootFolderID
		case d.rootPath == "" || d.rootPath == "/":
			id = defaultRoot
		default:
			entry, err := d.walkPathFrom(fctx, defaultRoot, "/", d.rootPath, false)
			if err != nil {
				return "", err
			}
			if !entry.IsDir {
				return "", vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "配置的根路径不是目录: %s", d.rootPath)
			}
			id = entry.ID
		}

		d.mu.Lock()
		d.effectiveRoot = id
		d.resolvedRoot = true
		d.mu.Unlock()
		d.cache.SetRootID(id)
		return id, nil
	})
}

func (d *Driver) resolveRef(ctx context.Context, ref string) (vfsplugin.Entry, string, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || trimmed == "/" {
		rootID, err := d.resolveEffectiveRoot(ctx)
		if err != nil {
			return vfsplugin.Entry{}, "", err
		}
		return vfsplugin.Entry{ID: rootID, Name: "/", Path: "/", IsDir: true, Ref: rootID}, "/", nil
	}
	if strings.HasPrefix(trimmed, "id:") || (!strings.HasPrefix(trimmed, "/") && !strings.Contains(trimmed, "/")) {
		id := strings.TrimSpace(strings.TrimPrefix(trimmed, "id:"))
		if cached, ok := d.cache.GetByID(id); ok {
			return cached, cached.Path, nil
		}
		return vfsplugin.Entry{ID: id, Ref: id}, "", nil
	}
	clean := vfsplugin.CleanPath(trimmed)
	if cached, ok := d.cache.Get(clean); ok {
		return cached, clean, nil
	}
	entry, err := d.StatByPath(ctx, clean)
	if err != nil {
		return vfsplugin.Entry{}, "", err
	}
	return *entry, clean, nil
}

func (d *Driver) listDirRaw(ctx context.Context, folderID string) ([]cloud189Folder, []cloud189File, error) {
	fid, err := d.ensureFamilyID(ctx)
	if err != nil {
		return nil, nil, err
	}
	res, err := d.listFlight.Do(ctx, fid+":"+folderID, func(fctx context.Context) (cloud189DirListing, error) {
		fullURL := d.apiURL + "/listFiles.action"
		if d.isFamily {
			fullURL = d.apiURL + "/family/file/listFiles.action"
		}

		const pageSize = 500
		var folders []cloud189Folder
		var files []cloud189File
		for pageNum := 1; pageNum <= 200; pageNum++ {
			q := map[string]string{
				"folderId":   folderID,
				"fileType":   "0",
				"mediaAttr":  "0",
				"iconOption": "5",
				"pageNum":    strconv.Itoa(pageNum),
				"pageSize":   strconv.Itoa(pageSize),
			}
			if d.isFamily {
				q["familyId"] = fid
				q["orderBy"] = "1"
				q["descending"] = "false"
			} else {
				q["recursive"] = "0"
				q["orderBy"] = "filename"
				q["descending"] = "false"
			}
			var resp cloud189FilesResp
			if _, err := d.signedRequest(fctx, http.MethodGet, fullURL, q, nil, nil, &resp, d.isFamily); err != nil {
				return cloud189DirListing{}, err
			}
			folders = append(folders, resp.FileListAO.FolderList...)
			files = append(files, resp.FileListAO.FileList...)
			got := len(resp.FileListAO.FolderList) + len(resp.FileListAO.FileList)
			if got == 0 || got < pageSize {
				break
			}
		}
		return cloud189DirListing{folders: folders, files: files}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return res.folders, res.files, nil
}

func (d *Driver) List(ctx context.Context, dirRef string) ([]vfsplugin.Entry, error) {
	entryRef, basePath, err := d.resolveRef(ctx, dirRef)
	if err != nil {
		return nil, err
	}
	folders, files, err := d.listDirRaw(ctx, entryRef.ID)
	if err != nil {
		return nil, err
	}

	entries := make([]vfsplugin.Entry, 0, len(folders)+len(files))
	for _, fld := range folders {
		entries = append(entries, folder189ToEntry(fld, basePath))
	}
	for _, f := range files {
		entries = append(entries, file189ToEntry(f, entryRef.ID, basePath))
	}
	d.cache.PutBatch(entries)
	sortEntries(entries)
	return entries, nil
}

func (d *Driver) StatByPath(ctx context.Context, cleanPath string) (*vfsplugin.Entry, error) {
	clean := vfsplugin.CleanPath(cleanPath)
	if clean != "/" {
		if cached, ok := d.cache.Get(clean); ok {
			return &cached, nil
		}
	}
	rootID, err := d.resolveEffectiveRoot(ctx)
	if err != nil {
		return nil, err
	}
	if clean == "/" {
		return &vfsplugin.Entry{
			ID:    rootID,
			Name:  "/",
			Path:  "/",
			IsDir: true,
			Ref:   rootID,
		}, nil
	}
	return d.walkPathFrom(ctx, rootID, "/", clean, true)
}

func (d *Driver) walkPathFrom(ctx context.Context, startID, startPath, targetClean string, cacheEntries bool) (*vfsplugin.Entry, error) {
	parts := strings.Split(strings.TrimPrefix(vfsplugin.CleanPath(targetClean), "/"), "/")
	curID := startID
	curPath := vfsplugin.CleanPath(startPath)

	var current *vfsplugin.Entry
	for idx, seg := range parts {
		if seg == "" {
			continue
		}
		nextPath := vfsplugin.CleanPath(path.Join(curPath, seg))
		if cacheEntries {
			if idx < len(parts)-1 {
				if cached, ok := d.cache.Get(nextPath); ok {
					if !cached.IsDir {
						return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "路径中间节点不是目录: %s", nextPath)
					}
					curID = cached.ID
					curPath = nextPath
					continue
				}
			} else if cached, ok := d.cache.Get(nextPath); ok {
				return &cached, nil
			}
		}

		folders, files, err := d.listDirRaw(ctx, curID)
		if err != nil {
			return nil, err
		}

		batch := make([]vfsplugin.Entry, 0, len(folders)+len(files))
		var matched *vfsplugin.Entry
		for _, fld := range folders {
			e := folder189ToEntry(fld, curPath)
			batch = append(batch, e)
			if e.Name == seg {
				cp := e
				matched = &cp
			}
		}
		for _, f := range files {
			e := file189ToEntry(f, curID, curPath)
			batch = append(batch, e)
			if e.Name == seg {
				cp := e
				matched = &cp
			}
		}
		if cacheEntries {
			d.cache.PutBatch(batch)
		}

		if matched == nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "文件或目录不存在: %s", targetClean)
		}
		current = matched
		curID = matched.ID
		curPath = nextPath
		if idx < len(parts)-1 && !matched.IsDir {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "路径中间节点不是目录: %s", nextPath)
		}
	}
	if current == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "文件或目录不存在: %s", targetClean)
	}
	return current, nil
}

func (d *Driver) StatByID(ctx context.Context, id string) (*vfsplugin.Entry, error) {
	cleanID := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(id), "id:"))
	if cleanID == "" {
		return d.StatByPath(ctx, "/")
	}
	if cached, ok := d.cache.GetByID(cleanID); ok {
		return &cached, nil
	}
	var resp struct {
		ID         cloud189String `json:"id"`
		ParentID   cloud189String `json:"parentId"`
		Name       string         `json:"name"`
		Size       int64          `json:"size"`
		MD5        string         `json:"md5"`
		LastOpTime string         `json:"lastOpTime"`
		CreateDate string         `json:"createDate"`
		IsFolder   bool           `json:"isFolder"`
	}
	q := map[string]string{"fileId": cleanID}
	if _, err := d.signedRequest(ctx, http.MethodGet, d.apiURL+"/getFileInfo.action", q, nil, nil, &resp, d.isFamily); err != nil {
		return nil, err
	}
	e := vfsplugin.Entry{
		ID:         firstNonEmpty(string(resp.ID), cleanID),
		ParentID:   string(resp.ParentID),
		Name:       normalize189Name(resp.Name),
		Size:       resp.Size,
		IsDir:      resp.IsFolder,
		ModTime:    parse189Time(resp.LastOpTime),
		CreateTime: parse189Time(resp.CreateDate),
		Hash:       resp.MD5,
		Ref:        firstNonEmpty(string(resp.ID), cleanID),
	}
	d.cache.Put(e)
	return &e, nil
}

func (d *Driver) MakeDir(ctx context.Context, parentRef, dirName string) (*vfsplugin.Entry, error) {
	cleanName := strings.TrimSpace(dirName)
	if cleanName == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "目录名不能为空")
	}
	parentEntry, parentPath, err := d.resolveRef(ctx, parentRef)
	if err != nil {
		return nil, err
	}
	fid, err := d.ensureFamilyID(ctx)
	if err != nil {
		return nil, err
	}

	fullURL := d.apiURL + "/createFolder.action"
	q := map[string]string{
		"folderName":   cleanName,
		"relativePath": "",
	}
	if d.isFamily {
		fullURL = d.apiURL + "/family/file/createFolder.action"
		q["familyId"] = fid
		q["parentId"] = parentEntry.ID
	} else {
		q["parentFolderId"] = parentEntry.ID
	}
	var fld cloud189Folder
	if _, err := d.signedRequest(ctx, http.MethodPost, fullURL, q, nil, nil, &fld, d.isFamily); err != nil {
		return nil, err
	}
	e := folder189ToEntry(fld, parentPath)
	if e.Name == "" {
		e.Name = cleanName
	}
	d.cache.Put(e)
	return &e, nil
}

func (d *Driver) runBatchTask(ctx context.Context, taskType, dstFolderID string, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	fid, err := d.ensureFamilyID(ctx)
	if err != nil {
		return err
	}
	tasks := make([]cloud189BatchTaskInfo, 0, len(refs))
	for _, ref := range refs {
		entry, _, err := d.resolveRef(ctx, ref)
		if err != nil {
			return err
		}
		isFolder := 0
		if entry.IsDir {
			isFolder = 1
		}
		tasks = append(tasks, cloud189BatchTaskInfo{
			FileID:   entry.ID,
			FileName: entry.Name,
			IsFolder: isFolder,
		})
	}
	taskJSON, err := json.Marshal(tasks)
	if err != nil {
		return err
	}
	form := url.Values{
		"type":      {taskType},
		"taskInfos": {string(taskJSON)},
	}
	if dstFolderID != "" {
		form.Set("targetFolderId", dstFolderID)
	}
	if d.isFamily && fid != "" {
		form.Set("familyId", fid)
	}
	var createResp struct {
		TaskID string `json:"taskId"`
	}
	if _, err := d.signedRequest(ctx, http.MethodPost, d.apiURL+"/batch/createBatchTask.action", nil, form, nil, &createResp, d.isFamily); err != nil {
		return err
	}
	if strings.TrimSpace(createResp.TaskID) == "" {
		return nil
	}
	for attempt := 0; attempt < 30; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return wrap189Err("等待天翼批处理任务超时", ctx.Err())
			case <-time.After(300 * time.Millisecond):
			}
		}
		checkForm := url.Values{
			"type":   {taskType},
			"taskId": {createResp.TaskID},
		}
		var state struct {
			TaskStatus int `json:"taskStatus"`
		}
		if _, err := d.signedRequest(ctx, http.MethodPost, d.apiURL+"/batch/checkBatchTask.action", nil, checkForm, nil, &state, false); err != nil {
			return err
		}
		if state.TaskStatus == 4 {
			return nil
		}
		if state.TaskStatus == 2 {
			return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "目标目录已存在同名文件冲突")
		}
	}
	return vfsplugin.NewError(vfsplugin.ErrCodeTimeout, "天翼批处理任务等待超时")
}

func (d *Driver) Move(ctx context.Context, dstDirRef string, refs ...string) error {
	dst, _, err := d.resolveRef(ctx, dstDirRef)
	if err != nil {
		return err
	}
	if err := d.runBatchTask(ctx, "MOVE", dst.ID, refs); err != nil {
		return err
	}
	d.clearCaches()
	return nil
}

func (d *Driver) Copy(ctx context.Context, dstDirRef string, refs ...string) error {
	dst, _, err := d.resolveRef(ctx, dstDirRef)
	if err != nil {
		return err
	}
	if err := d.runBatchTask(ctx, "COPY", dst.ID, refs); err != nil {
		return err
	}
	d.clearCaches()
	return nil
}

func (d *Driver) Rename(ctx context.Context, ref, newName string) error {
	cleanName := strings.TrimSpace(newName)
	if cleanName == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "新名称不能为空")
	}
	entry, _, err := d.resolveRef(ctx, ref)
	if err != nil {
		return err
	}
	fid, err := d.ensureFamilyID(ctx)
	if err != nil {
		return err
	}
	method := http.MethodPost
	fullURL := d.apiURL
	q := map[string]string{}
	if d.isFamily {
		fullURL += "/family/file"
		method = http.MethodGet
		q["familyId"] = fid
	}
	if entry.IsDir {
		fullURL += "/renameFolder.action"
		q["folderId"] = entry.ID
		q["destFolderName"] = cleanName
	} else {
		fullURL += "/renameFile.action"
		q["fileId"] = entry.ID
		q["destFileName"] = cleanName
	}
	if _, err := d.signedRequest(ctx, method, fullURL, q, nil, nil, nil, d.isFamily); err != nil {
		return err
	}
	d.clearCaches()
	return nil
}

func (d *Driver) Delete(ctx context.Context, refs ...string) error {
	if err := d.runBatchTask(ctx, "DELETE", "", refs); err != nil {
		return err
	}
	d.clearCaches()
	return nil
}

func (d *Driver) Search(ctx context.Context, keyword, dirRef string) ([]vfsplugin.Entry, error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil, nil
	}
	start, _, err := d.resolveRef(ctx, dirRef)
	if err != nil {
		return nil, err
	}
	if d.isFamily {
		// Family cloud search fallback: filter current directory listing.
		entries, err := d.List(ctx, start.ID)
		if err != nil {
			return nil, err
		}
		var out []vfsplugin.Entry
		lowerKW := strings.ToLower(kw)
		for _, e := range entries {
			if strings.Contains(strings.ToLower(e.Name), lowerKW) {
				out = append(out, e)
			}
		}
		return out, nil
	}
	q := map[string]string{
		"folderId":   start.ID,
		"recursive":  "1",
		"filename":   kw,
		"iconOption": "5",
		"pageNum":    "1",
		"pageSize":   "100",
	}
	var resp cloud189FilesResp
	if _, err := d.signedRequest(ctx, http.MethodGet, d.apiURL+"/searchFiles.action", q, nil, nil, &resp, false); err != nil {
		return nil, err
	}
	out := make([]vfsplugin.Entry, 0, len(resp.FileListAO.FolderList)+len(resp.FileListAO.FileList))
	for _, fld := range resp.FileListAO.FolderList {
		out = append(out, folder189ToEntry(fld, ""))
	}
	for _, f := range resp.FileListAO.FileList {
		out = append(out, file189ToEntry(f, start.ID, ""))
	}
	return out, nil
}

func (d *Driver) ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]vfsplugin.Entry, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	start, resolvedPath, err := d.resolveRef(ctx, dirRef)
	if err != nil {
		return nil, err
	}
	basePath := strings.TrimSpace(rootPath)
	canCachePaths := resolvedPath != "" && (basePath == "" || vfsplugin.CleanPath(basePath) == resolvedPath)
	if basePath == "" {
		basePath = resolvedPath
	}
	if basePath == "" {
		basePath = "/"
	}
	basePath = vfsplugin.CleanPath(basePath)

	type qItem struct {
		id   string
		path string
	}
	queue := []qItem{{id: start.ID, path: basePath}}
	var out []vfsplugin.Entry
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeTimeout, "导出目录树超时: %v", err)
		}
		cur := queue[0]
		queue = queue[1:]
		folders, files, err := d.listDirRaw(ctx, cur.id)
		if err != nil {
			return nil, err
		}
		dirEntries := make([]vfsplugin.Entry, 0, len(folders)+len(files))
		for _, fld := range folders {
			e := folder189ToEntry(fld, cur.path)
			out = append(out, e)
			if canCachePaths {
				dirEntries = append(dirEntries, e)
			} else {
				idOnly := e
				idOnly.Path = ""
				dirEntries = append(dirEntries, idOnly)
			}
			queue = append(queue, qItem{id: e.ID, path: e.Path})
		}
		for _, f := range files {
			e := file189ToEntry(f, cur.id, cur.path)
			out = append(out, e)
			if canCachePaths {
				dirEntries = append(dirEntries, e)
			} else {
				idOnly := e
				idOnly.Path = ""
				dirEntries = append(dirEntries, idOnly)
			}
		}
		d.cache.PutBatch(dirEntries)
	}
	return out, nil
}

func (d *Driver) UploadStream(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.Reader) error {
	cleanName := strings.TrimSpace(fileName)
	if cleanName == "" {
		return vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "文件名不能为空")
	}
	dst, _, err := d.resolveRef(ctx, dstDirRef)
	if err != nil {
		return err
	}
	fid, err := d.ensureFamilyID(ctx)
	if err != nil {
		return err
	}

	var srcReaderAt io.ReaderAt
	if ra, ok := reader.(io.ReaderAt); ok && fileSize >= 0 {
		srcReaderAt = ra
	} else {
		tmp, err := os.CreateTemp("", "hexgate-cloud189-upload-*")
		if err != nil {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "创建上传临时文件失败: %v", err)
		}
		tmpPath := tmp.Name()
		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}()

		written, err := io.Copy(tmp, reader)
		if err != nil {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "缓冲上传流失败: %v", err)
		}
		if fileSize <= 0 {
			fileSize = written
		}
		srcReaderAt = tmp
	}

	sliceSize := cloud189PartSize(fileSize)
	count := 1
	if fileSize > sliceSize {
		count = int((fileSize + sliceSize - 1) / sliceSize)
	}

	fullMD5 := md5.New()
	sliceMD5Hexs := make([]string, 0, count)
	partInfos := make([]string, 0, count)
	for i := 1; i <= count; i++ {
		offset := int64(i-1) * sliceSize
		length := min(sliceSize, fileSize-offset)
		if length < 0 {
			length = 0
		}
		partHash := md5.New()
		sr := io.NewSectionReader(srcReaderAt, offset, length)
		if _, err := io.Copy(io.MultiWriter(fullMD5, partHash), sr); err != nil {
			return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "计算分片 MD5 失败: %v", err)
		}
		sum := partHash.Sum(nil)
		sliceMD5Hexs = append(sliceMD5Hexs, strings.ToUpper(hex.EncodeToString(sum)))
		partInfos = append(partInfos, fmt.Sprintf("%d-%s", i, base64.StdEncoding.EncodeToString(sum)))
	}

	fileMD5Hex := strings.ToUpper(hex.EncodeToString(fullMD5.Sum(nil)))
	sliceMD5Hex := fileMD5Hex
	if fileSize > sliceSize {
		sliceMD5Hex = md5HexUpper(strings.Join(sliceMD5Hexs, "\n"))
	}

	baseUploadURL := d.uploadURL + "/person"
	if d.isFamily {
		baseUploadURL = d.uploadURL + "/family"
	}
	initParams := encryptedParams{
		"parentFolderId": dst.ID,
		"fileName":       url.QueryEscape(cleanName),
		"fileSize":       strconv.FormatInt(fileSize, 10),
		"fileMd5":        fileMD5Hex,
		"sliceSize":      strconv.FormatInt(sliceSize, 10),
		"sliceMd5":       sliceMD5Hex,
	}
	if d.isFamily {
		initParams["familyId"] = fid
	}
	var initResp struct {
		Data struct {
			UploadFileID   string `json:"uploadFileId"`
			FileDataExists int    `json:"fileDataExists"`
		} `json:"data"`
	}
	if _, err := d.signedRequest(ctx, http.MethodGet, baseUploadURL+"/initMultiUpload", nil, nil, initParams, &initResp, d.isFamily); err != nil {
		return err
	}
	uploadFileID := initResp.Data.UploadFileID

	// Upload slices if rapid upload did not hit.
	if initResp.Data.FileDataExists != 1 {
		for i, partInfo := range partInfos {
			urlParams := encryptedParams{
				"partInfo":     partInfo,
				"uploadFileId": uploadFileID,
			}
			var urlResp struct {
				UploadUrls map[string]struct {
					RequestURL    string `json:"requestURL"`
					RequestHeader string `json:"requestHeader"`
				} `json:"uploadUrls"`
			}
			if _, err := d.signedRequest(ctx, http.MethodGet, baseUploadURL+"/getMultiUploadUrls", nil, nil, urlParams, &urlResp, d.isFamily); err != nil {
				return err
			}
			var targetURL, targetHdr string
			for _, v := range urlResp.UploadUrls {
				targetURL = v.RequestURL
				targetHdr = v.RequestHeader
				break
			}
			if targetURL == "" {
				return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "天翼云盘未返回分片 %d 的上传地址", i+1)
			}
			offset := int64(i) * sliceSize
			length := min(sliceSize, fileSize-offset)
			sr := io.NewSectionReader(srcReaderAt, offset, length)
			putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, sr)
			if err != nil {
				return err
			}
			putReq.ContentLength = length
			for k, v := range parse189UploadHeader(targetHdr) {
				putReq.Header.Set(k, v)
			}
			putResp, err := d.httpClient.Do(putReq)
			if err != nil {
				return wrap189Err(fmt.Sprintf("上传分片 %d 失败", i+1), err)
			}
			vfsplugin.DrainAndClose(putResp.Body)
			if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
				return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "上传分片 %d 返回 HTTP %d", i+1, putResp.StatusCode)
			}
		}
	}

	commitParams := encryptedParams{
		"uploadFileId": uploadFileID,
		"fileMd5":      fileMD5Hex,
		"sliceMd5":     sliceMD5Hex,
		"lazyCheck":    "1",
		"isLog":        "0",
		"opertype":     "3",
	}
	if _, err := d.signedRequest(ctx, http.MethodGet, baseUploadURL+"/commitMultiUploadFile", nil, nil, commitParams, nil, d.isFamily); err != nil {
		return err
	}
	d.clearCaches()
	return nil
}

func (d *Driver) ResolveStream(ctx context.Context, ref, _ string) (*vfsplugin.StreamResolution, error) {
	entry, resolvedPath, err := d.resolveRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	fid, err := d.ensureFamilyID(ctx)
	if err != nil {
		return nil, err
	}

	fullURL := d.apiURL + "/getFileDownloadUrl.action"
	q := map[string]string{"fileId": entry.ID}
	if d.isFamily {
		fullURL = d.apiURL + "/family/file/getFileDownloadUrl.action"
		q["familyId"] = fid
	} else {
		q["dt"] = "3"
		q["flag"] = "1"
	}
	var dlResp struct {
		FileDownloadURL string `json:"fileDownloadUrl"`
	}
	if _, err := d.signedRequest(ctx, http.MethodGet, fullURL, q, nil, nil, &dlResp, d.isFamily); err != nil {
		return nil, err
	}
	rawURL := strings.TrimSpace(strings.ReplaceAll(dlResp.FileDownloadURL, "&amp;", "&"))
	if rawURL == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "天翼云盘返回空下载链接")
	}
	if strings.HasPrefix(rawURL, "http://") && !strings.Contains(rawURL, "127.0.0.1") {
		rawURL = "https://" + strings.TrimPrefix(rawURL, "http://")
	}

	// Follow the first 302 hop (ported from OpenList drivers/189pc/driver.go) to obtain final CDN URL.
	finalURL := rawURL
	hopReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err == nil {
		hopResp, hopErr := d.noRedirectClient.Do(hopReq)
		if hopErr == nil {
			vfsplugin.DrainAndClose(hopResp.Body)
			if hopResp.StatusCode == http.StatusFound || hopResp.StatusCode == http.StatusMovedPermanently || hopResp.StatusCode == http.StatusTemporaryRedirect {
				if loc := strings.TrimSpace(hopResp.Header.Get("Location")); loc != "" {
					finalURL = loc
				}
			}
		}
	}

	fileName := strings.TrimSpace(entry.Name)
	if fileName == "" && resolvedPath != "" && resolvedPath != "/" {
		if base := path.Base(resolvedPath); base != "." && base != "/" {
			fileName = base
		}
	}
	return &vfsplugin.StreamResolution{
		URL:         finalURL,
		FileName:    fileName,
		Ref:         entry.ID,
		Mode:        d.streamMode,
		InsecureTLS: d.insecureTLS,
		CacheTTLSec: 300,
		Account:     d.name,
		DriverType:  "cloud189",
	}, nil
}

func (d *Driver) ExecuteAction(ctx context.Context, actionID string, _ map[string]any) (*vfsplugin.ActionResponse, error) {
	if strings.TrimSpace(actionID) != "account_info" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "不支持的操作: %s", actionID)
	}
	if err := d.ensureSession(ctx); err != nil {
		return nil, err
	}
	var sizeResp struct {
		Account           string `json:"account"`
		CloudCapacityInfo struct {
			TotalSize int64 `json:"totalSize"`
			UsedSize  int64 `json:"usedSize"`
		} `json:"cloudCapacityInfo"`
		FamilyCapacityInfo struct {
			TotalSize int64 `json:"totalSize"`
			UsedSize  int64 `json:"usedSize"`
		} `json:"familyCapacityInfo"`
	}
	if _, err := d.signedRequest(ctx, http.MethodGet, d.apiURL+"/portal/getUserSizeInfo.action", nil, nil, nil, &sizeResp, false); err != nil {
		return nil, err
	}

	var famResp struct {
		FamilyInfoResp []struct {
			FamilyID   int64  `json:"familyId"`
			RemarkName string `json:"remarkName"`
			UserRole   int    `json:"userRole"`
		} `json:"familyInfoResp"`
	}
	families := make([]map[string]any, 0)
	recommendedFamilyID := ""
	if _, fErr := d.signedRequest(ctx, http.MethodGet, d.apiURL+"/family/manage/getFamilyList.action", nil, nil, nil, &famResp, true); fErr == nil {
		for _, fam := range famResp.FamilyInfoResp {
			fidStr := strconv.FormatInt(fam.FamilyID, 10)
			if recommendedFamilyID == "" && fidStr != "" && fidStr != "0" {
				recommendedFamilyID = fidStr
			}
			families = append(families, map[string]any{
				"family_id":   fidStr,
				"remark_name": fam.RemarkName,
				"user_role":   fam.UserRole,
			})
		}
	}

	d.authMu.RLock()
	loginName := ""
	if d.session != nil {
		loginName = d.session.LoginName
	}
	fid := d.familyID
	d.authMu.RUnlock()
	if fid == "" {
		fid = recommendedFamilyID
	}

	driveLabel := "个人云"
	totalSize := sizeResp.CloudCapacityInfo.TotalSize
	usedSize := sizeResp.CloudCapacityInfo.UsedSize
	if d.isFamily {
		driveLabel = "家庭云"
		totalSize = sizeResp.FamilyCapacityInfo.TotalSize
		usedSize = sizeResp.FamilyCapacityInfo.UsedSize
	}

	data := map[string]any{
		"login_name":          firstNonEmpty(loginName, sizeResp.Account),
		"drive_type":          driveLabel,
		"family_id":           fid,
		"total_size":          totalSize,
		"used_size":           usedSize,
		"personal_total_size": sizeResp.CloudCapacityInfo.TotalSize,
		"personal_used_size":  sizeResp.CloudCapacityInfo.UsedSize,
		"family_total_size":   sizeResp.FamilyCapacityInfo.TotalSize,
		"family_used_size":    sizeResp.FamilyCapacityInfo.UsedSize,
		"families":            families,
	}
	if recommendedFamilyID != "" {
		data["recommended_family_id"] = recommendedFamilyID
	}

	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: fmt.Sprintf("天翼云盘 (%s): %s · 共发现 %d 个家庭云", driveLabel, firstNonEmpty(loginName, sizeResp.Account, d.name), len(families)),
		Data:    data,
	}, nil
}

func (d *Driver) clearCaches() {
	d.cache.Clear()
}

func normalize189Name(s string) string {
	return strings.ReplaceAll(s, `\'`, `'`)
}

func folder189ToEntry(f cloud189Folder, parentPath string) vfsplugin.Entry {
	id := string(f.ID)
	name := normalize189Name(f.Name)
	fullPath := ""
	if parentPath != "" && name != "" {
		fullPath = vfsplugin.CleanPath(path.Join(parentPath, name))
	}
	return vfsplugin.Entry{
		ID:         id,
		ParentID:   string(f.ParentID),
		Name:       name,
		Path:       fullPath,
		IsDir:      true,
		ModTime:    parse189Time(f.LastOpTime),
		CreateTime: parse189Time(f.CreateDate),
		Ref:        id,
	}
}

func file189ToEntry(f cloud189File, parentID, parentPath string) vfsplugin.Entry {
	id := string(f.ID)
	name := normalize189Name(f.Name)
	fullPath := ""
	if parentPath != "" && name != "" {
		fullPath = vfsplugin.CleanPath(path.Join(parentPath, name))
	}
	return vfsplugin.Entry{
		ID:         id,
		ParentID:   parentID,
		Name:       name,
		Path:       fullPath,
		Size:       f.Size,
		IsDir:      false,
		ModTime:    parse189Time(f.LastOpTime),
		CreateTime: parse189Time(f.CreateDate),
		Hash:       f.MD5,
		Ref:        id,
		ThumbURL:   f.Icon.SmallURL,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func sortEntries(entries []vfsplugin.Entry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

func map189APIError(apiErr cloud189RespErr) error {
	msg := apiErr.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "invalid") && strings.Contains(lower, "token"),
		strings.Contains(lower, "session"):
		return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "天翼云盘会话无效: %s", msg)
	case strings.Contains(lower, "notfound") || strings.Contains(lower, "not exist") || strings.Contains(msg, "不存在"):
		return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "文件或目录不存在: %s", msg)
	case strings.Contains(lower, "too many") || strings.Contains(msg, "频繁"):
		return vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "天翼云盘接口限流: %s", msg)
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "天翼云盘接口错误: %s", msg)
	}
}

func wrap189Err(prefix string, err error) error {
	if err == nil {
		return nil
	}
	var pe *vfsplugin.PluginError
	if errors.As(err, &pe) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return vfsplugin.NewError(vfsplugin.ErrCodeTimeout, "%s: %v", prefix, err)
	}
	if errors.Is(err, context.Canceled) {
		return vfsplugin.NewError(vfsplugin.ErrCodeCanceled, "%s: %v", prefix, err)
	}
	return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s: %v", prefix, err)
}
