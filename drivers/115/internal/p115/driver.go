package p115

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/httpx"
	sdkdriver "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/sdk"
	"github.com/rs/xid"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
)

var log *zap.SugaredLogger

// ponytail: process-local per-account limiter; use distributed limiting if multiple Hexgate instances share one 115 account.
var sharedAPILimiters = struct {
	sync.Mutex
	items map[string]*priorityLimiter
}{
	items: make(map[string]*priorityLimiter),
}

func init() {
	cfg := zap.NewProductionConfig()
	cfg.Level = zap.NewAtomicLevelAt(zap.InfoLevel)
	logger, _ := cfg.Build()
	log = logger.Sugar()
}

func SetLogger(l *zap.SugaredLogger) { log = l }

func (d *Driver115) SetAccountName(name string) {
	d.mu.Lock()
	d.accountName = name
	d.mu.Unlock()
}

func (d *Driver115) SetProxy(proxy string) {
	d.mu.Lock()
	if d.proxy != proxy {
		if d.proxyTr != nil {
			d.proxyTr.CloseIdleConnections()
			d.proxyTr = nil
			d.proxyHTTP = nil
			d.proxyStream = nil
		}
		d.proxy = proxy
	}
	d.mu.Unlock()
}

func (d *Driver115) GetAccountName() string {
	d.mu.RLock()
	v := d.accountName
	d.mu.RUnlock()
	return v
}

func (d *Driver115) GetUserID() string {
	d.mu.RLock()
	v := d.userID
	d.mu.RUnlock()
	return v
}

func (d *Driver115) GetUserName() string {
	d.mu.RLock()
	v := d.userName
	d.mu.RUnlock()
	return v
}

func closeSDKClientIdle(cli *sdkdriver.Pan115Client) {
	if cli != nil && cli.Client != nil {
		if hc := cli.Client.GetClient(); hc != nil {
			if tr, ok := hc.Transport.(*http.Transport); ok && tr != nil {
				tr.CloseIdleConnections()
			}
		}
	}
}

// Close releases idle connections held by the underlying SDK and direct HTTP transports.
func (d *Driver115) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	cli := d.client
	proxyTr := d.proxyTr
	d.proxyTr = nil
	d.proxyHTTP = nil
	d.proxyStream = nil
	d.mu.Unlock()
	closeSDKClientIdle(cli)
	if proxyTr != nil {
		proxyTr.CloseIdleConnections()
	}
	return nil
}

func (d *Driver115) directHTTPClient(streaming bool) *http.Client {
	d.mu.RLock()
	proxy := strings.TrimSpace(d.proxy)
	if proxy == "" {
		d.mu.RUnlock()
		if streaming {
			return httpx.Streaming()
		}
		return httpx.Default()
	}
	if streaming && d.proxyStream != nil {
		cli := d.proxyStream
		d.mu.RUnlock()
		return cli
	}
	if !streaming && d.proxyHTTP != nil {
		cli := d.proxyHTTP
		d.mu.RUnlock()
		return cli
	}
	d.mu.RUnlock()

	d.mu.Lock()
	defer d.mu.Unlock()
	proxy = strings.TrimSpace(d.proxy)
	if proxy == "" {
		if streaming {
			return httpx.Streaming()
		}
		return httpx.Default()
	}
	if d.proxyTr == nil {
		hc := sdkHTTPClient(proxy)
		tr, _ := hc.Transport.(*http.Transport)
		if tr != nil {
			tr.ResponseHeaderTimeout = 30 * time.Second
		}
		d.proxyTr = tr
		d.proxyHTTP = &http.Client{Transport: hc.Transport, Timeout: httpx.DefaultTimeout}
		d.proxyStream = &http.Client{Transport: hc.Transport}
	}
	if streaming {
		return d.proxyStream
	}
	return d.proxyHTTP
}

func (d *Driver115) waitDirectAPILimit(ctx context.Context) error {
	d.mu.RLock()
	limiter := d.apiLimiter
	d.mu.RUnlock()
	if limiter == nil {
		return nil
	}
	return limiter.Wait(ctx)
}

func (d *Driver115) currentCookieAndAccount() (string, string) {
	d.mu.RLock()
	cookie := d.cookie
	account := d.accountName
	d.mu.RUnlock()
	return cookie, account
}

func (d *Driver115) invalidateDirCache() {
	d.dirCache.Range(func(key, _ any) bool {
		d.dirCache.Delete(key)
		return true
	})
}

type Driver115 struct {
	client      *sdkdriver.Pan115Client
	cookie      string
	userID      string
	userName    string
	appVer      string
	userAgent   string
	accountName string
	proxy       string
	proxyTr     *http.Transport
	proxyHTTP   *http.Client
	proxyStream *http.Client
	apiLimiter  *priorityLimiter
	// androidHealth 是 Android 取链接口的按账号熔断状态，只保护降级策略，不影响其他接口。
	androidHealth androidAPIHealth
	dirCache      sync.Map
	mu            sync.RWMutex
}

func (d *Driver115) SetQPS(qps float64) {
	if qps <= 0 {
		d.mu.Lock()
		d.apiLimiter = nil
		d.mu.Unlock()
		return
	}
	accountName := strings.TrimSpace(d.GetAccountName())
	if accountName == "" {
		d.mu.Lock()
		d.apiLimiter = newPriorityLimiter(rate.NewLimiter(rate.Limit(qps), 1))
		d.mu.Unlock()
		return
	}
	key := accountName + "|" + strconv.FormatFloat(qps, 'f', -1, 64)
	sharedAPILimiters.Lock()
	limiter := sharedAPILimiters.items[key]
	if limiter == nil {
		limiter = newPriorityLimiter(rate.NewLimiter(rate.Limit(qps), 1))
		sharedAPILimiters.items[key] = limiter
	}
	sharedAPILimiters.Unlock()
	d.mu.Lock()
	d.apiLimiter = limiter
	d.mu.Unlock()
}

type Driver115Mgr struct {
	drivers map[string]*Driver115
	mu      sync.RWMutex
}

type PointsSignResponse struct {
	Success bool   `json:"success"`
	Points  int    `json:"points"`
	Msg     string `json:"msg"`
}

type SpaceInfoResponse struct {
	TotalSize   int64 `json:"total_size"`
	UsedSize    int64 `json:"used_size"`
	FileCount   int64 `json:"file_count"`
	FolderCount int64 `json:"folder_count"`
}

type ShareURLInfo struct {
	ShareCode   string `json:"share_code"`
	ReceiveCode string `json:"receive_code"`
	URL         string `json:"url"`
}

type ProgressWriter struct {
	Writer     io.Writer
	Total      int64
	Written    int64
	OnProgress func(written, total int64)
	mu         sync.Mutex
}

func (pw *ProgressWriter) Write(p []byte) (int, error) {
	n, err := pw.Writer.Write(p)
	pw.mu.Lock()
	pw.Written += int64(n)
	written := pw.Written
	pw.mu.Unlock()
	if pw.OnProgress != nil {
		pw.OnProgress(written, pw.Total)
	}
	return n, err
}

func NewDriver115Mgr() *Driver115Mgr {
	return &Driver115Mgr{drivers: make(map[string]*Driver115)}
}

func (m *Driver115Mgr) GetDrivers() []*Driver115 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Driver115, 0, len(m.drivers))
	for _, d := range m.drivers {
		out = append(out, d)
	}
	return out
}

func (m *Driver115Mgr) GetDriver(uid string) (*Driver115, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.drivers[uid]
	return d, ok
}

func (m *Driver115Mgr) AddDriver(d *Driver115) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drivers[d.userID] = d
}

func (m *Driver115Mgr) DelDriver(uid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.drivers, uid)
}

func (d *Driver115) LoginCheck() error {
	d.mu.RLock()
	cookie := d.cookie
	proxy := d.proxy
	accountName := d.accountName
	d.mu.RUnlock()

	var cr sdkdriver.Credential
	if err := cr.FromCookie(cookie); err != nil {
		return fmt.Errorf("cookie parse failed: %w", err)
	}

	// WithClient 必须放在 UA 之前：WithClient 会替换 resty client，先设的 UA 头会丢。
	opts := []sdkdriver.Option{
		sdkdriver.WithClient(sdkHTTPClient(proxy)),
		sdkdriver.UA(sdkdriver.UA115Disk),
	}
	cli := sdkdriver.New(opts...).ImportCredential(&cr)

	cookieMap := parseCookieString(cookie)
	if len(cookieMap) > 0 {
		cli.ImportCookies(cookieMap, sdkdriver.CookieDomain115)
	}

	cli.Client.SetHeader("Referer", "https://115.com/")

	attachRestyMiddleware(cli, accountName)

	if err := cli.CookieCheck(); err != nil {
		closeSDKClientIdle(cli)
		return fmt.Errorf("cookie check failed: %w", err)
	}

	userName := ""
	if userInfo, err := cli.GetUser(); err == nil {
		userName = userInfo.UserName
	}

	appVer := fetchLatestAppVerForClient(cli)

	d.mu.Lock()
	oldCli := d.client
	d.client = cli
	d.userID = cr.UID
	if userName != "" {
		d.userName = userName
	}
	d.appVer = appVer
	finalUserName := d.userName
	d.mu.Unlock()
	if oldCli != nil && oldCli != cli {
		closeSDKClientIdle(oldCli)
	}

	log.Infof("115 login check done, user=%s, appVer=%s", finalUserName, appVer)
	return nil
}

func fetchLatestAppVerForClient(cli *sdkdriver.Pan115Client) string {
	versions, err := cli.GetAppVersion()
	if err != nil {
		log.Warnf("获取115最新版本失败: %v, 使用默认版本", err)
		sdkdriver.SetAppVer("30.5.1")
		return "30.5.1"
	}
	for _, v := range versions {
		if v.AppName == "android" {
			sdkdriver.SetAppVer(v.Version)
			cli.SetUserAgent("Mozilla/5.0 115disk/" + v.Version)
			log.Infof("获取115最新版本: %s (android)", v.Version)
			return v.Version
		}
	}
	sdkdriver.SetAppVer("30.5.1")
	return "30.5.1"
}

func (d *Driver115) fetchLatestAppVer() {
	d.mu.RLock()
	cli := d.client
	d.mu.RUnlock()
	if cli == nil {
		return
	}
	ver := fetchLatestAppVerForClient(cli)
	d.mu.Lock()
	d.appVer = ver
	d.mu.Unlock()
}

func sdkFileToModel(f sdkdriver.File) models.File {
	return models.File{
		ID:         f.FileID,
		CID:        f.ParentID,
		Name:       f.Name,
		Size:       f.Size,
		Sha1:       f.Sha1,
		PickCode:   f.PickCode,
		IsDirFlag:  boolToInt(f.IsDirectory),
		ModTime:    f.UpdateTime.Unix(),
		CreateTime: f.CreateTime.Unix(),
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (d *Driver115) getSDKClient(ctx context.Context) (*sdkdriver.Pan115Client, error) {
	return d.getSDKClientWithPriority(ctx, false)
}

// getSDKClientForDownload 按调用场景选择取链令牌通道：
// 默认（播放取链）走优先通道；带 WithBackgroundPriority 标记的后台批量任务走低优先级。
func (d *Driver115) getSDKClientForDownload(ctx context.Context) (*sdkdriver.Pan115Client, error) {
	return d.getSDKClientWithPriority(ctx, !isBackgroundPriority(ctx))
}

func (d *Driver115) getSDKClientWithPriority(ctx context.Context, priority bool) (*sdkdriver.Pan115Client, error) {
	d.mu.RLock()
	cli := d.client
	accountName := d.accountName
	limiter := d.apiLimiter
	d.mu.RUnlock()

	if cli == nil {
		return nil, errors.New("sdk client not initialized")
	}
	if err := getOrCreateAccountBudget(accountName).acquire(priority); err != nil {
		return nil, err
	}
	if limiter != nil {
		var err error
		if priority {
			err = limiter.WaitPriority(ctx)
		} else {
			err = limiter.Wait(ctx)
		}
		if err != nil {
			return nil, fmt.Errorf("API 限速等待失败: %w", err)
		}
	}
	return cli, nil
}

func (d *Driver115) getSDKClientBG() (*sdkdriver.Pan115Client, error) {
	return d.getSDKClient(context.Background())
}

func (d *Driver115) ListFiles(ctx context.Context, dirID string) ([]models.File, error) {
	if dirID == "" {
		dirID = "0"
	}

	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("sdk client not initialized: %w", err)
	}

	sdkFiles, err := client.List(dirID)
	if err != nil {
		return nil, fmt.Errorf("list files failed: %w", err)
	}
	if sdkFiles == nil {
		return nil, nil
	}
	result := make([]models.File, 0, len(*sdkFiles))
	for _, f := range *sdkFiles {
		result = append(result, sdkFileToModel(f))
	}
	return result, nil
}

func (d *Driver115) ListFilesSearch(ctx context.Context, dirID, searchValue string) ([]models.File, error) {
	if dirID == "" {
		dirID = "0"
	}

	if searchValue == "" {
		return d.ListFiles(ctx, dirID)
	}

	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("sdk client not initialized: %w", err)
	}

	searchResult, err := client.Search(&sdkdriver.SearchOption{
		SearchValue: searchValue,
		Cid:         dirID,
		Limit:       1150,
		Asc:         1,
	})
	if err != nil {
		log.Warnf("SDK search failed, falling back to normal list: %v", err)
		return d.ListFiles(ctx, dirID)
	}

	result := make([]models.File, 0, len(searchResult.Files))
	for _, f := range searchResult.Files {
		result = append(result, sdkFileToModel(f))
	}
	return result, nil
}

func (d *Driver115) ExportDirTree(ctx context.Context, dirID string, timeout time.Duration) ([]string, error) {
	exportID, err := d.httpExportDir(ctx, dirID)
	if err != nil {
		return nil, fmt.Errorf("触发目录树导出失败: %w", err)
	}
	log.Infof("已触发目录树导出, export_id=%d, 等待生成...", exportID)

	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	checkInterval := 60 * time.Second

	for time.Now().Before(deadline) {
		timer := time.NewTimer(checkInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}

		result, err := d.httpGetExportDirStatus(ctx, exportID)
		if err != nil {
			log.Warnf("查询导出状态失败: %v, 继续等待...", err)
			continue
		}
		if result == nil {
			continue
		}

		log.Infof("目录树已生成: file_name=%s pick_code=%s", result.FileName, result.PickCode)
		if result.FileID != "" {
			defer func(fileID, fileName string) {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := d.Delete(cleanupCtx, fileID); err != nil {
					log.Warnf("删除目录树临时文件失败: file_id=%s file_name=%s err=%v", fileID, fileName, err)
					return
				}
				log.Infof("目录树临时文件已删除: file_id=%s file_name=%s", fileID, fileName)
			}(result.FileID, result.FileName)
		}

		// 下载阶段沿用本函数的等待预算：把剩余时间作为 ctx deadline 传给下载，
		// 这样既不受 60s 整体超时限制，也不会在 body 传输阶段无限期挂住。
		downloadCtx, cancelDownload := context.WithTimeout(ctx, time.Until(deadline))
		data, err := d.readExportDirTreeData(downloadCtx, result.PickCode, httpx.MaxFileDownloadBytes)
		cancelDownload()
		if err != nil {
			return nil, err
		}

		var textContent string
		if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE {
			textContent = decodeUTF16LE(data[2:])
		} else if len(data) >= 2 && data[0] == 0xFE && data[1] == 0xFF {
			textContent = decodeUTF16BE(data[2:])
		} else if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
			textContent = string(data[3:])
		} else {
			textContent = string(data)
		}

		paths := parseExportDirTree(textContent, "")
		log.Infof("目录树解析完成: 共 %d 个条目", len(paths))

		return paths, nil
	}

	return nil, fmt.Errorf("目录树导出超时 (%v)", timeout)
}

// fetchExportDirTreeDownloadInfo 取目录树导出文件的下载链接。
// 抽成包级变量是为了让测试能注入「已有下载链接」的场景，
// 从而在不触碰 115 加密 API 的前提下覆盖 SDK 下载阶段的 ctx 传递。
var fetchExportDirTreeDownloadInfo = func(d *Driver115, ctx context.Context, pickCode string) (*sdkdriver.DownloadInfo, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	return client.Download(pickCode)
}

// openExportDirTreeSDK 通过 SDK 打开目录树文件内容流。
// 抽成包级变量是为了让测试能注入「下载失败 / 超出读取上限」等场景。
// 内容下载必须用带 ctx 的 GetWithContext：SDK 下载属于大文件 streaming 传输，
// 时长由调用方 ctx 的 deadline 约束（Get() 只有内置默认超时，会忽略调用方的取消）。
var openExportDirTreeSDK = func(d *Driver115, ctx context.Context, pickCode string) (io.ReadSeeker, error) {
	info, err := fetchExportDirTreeDownloadInfo(d, ctx, pickCode)
	if err != nil {
		return nil, err
	}
	return info.GetWithContext(ctx)
}

// readExportDirTreeData 读取目录树导出文件内容：优先 SDK 流，失败时回退 HTTP 下载。
// 两条路径都受 maxBytes 上限约束（生产传 httpx.MaxFileDownloadBytes），
// ctx 需带 deadline，以便约束 streaming 下载的 body 传输时长。
func (d *Driver115) readExportDirTreeData(ctx context.Context, pickCode string, maxBytes int64) ([]byte, error) {
	var data []byte
	var sdkErr error
	if reader, openErr := openExportDirTreeSDK(d, ctx, pickCode); openErr != nil {
		sdkErr = openErr
	} else {
		data, sdkErr = httpx.ReadAllLimited(reader, maxBytes)
	}
	// 超出上限是确定性失败：回退 HTTP 只会再下载一遍并再次超限，直接返回明确错误。
	if errors.Is(sdkErr, httpx.ErrBodyTooLarge) {
		return nil, fmt.Errorf("目录树文件过大 (上限 %d 字节): %w", maxBytes, sdkErr)
	}
	if data != nil {
		return data, nil
	}
	// 取消/超时、限流、风控、账号凭据失效等错误换接口也一样会失败，回退只会白白多打 115 一次请求。
	if skipExportDirTreeHTTPFallback(ctx, sdkErr) {
		return nil, fmt.Errorf("下载目录树文件失败: %w", sdkErr)
	}
	log.Warnf("SDK下载目录树文件失败, trying HTTP: %v", sdkErr)
	downloadURL, err := d.getDownloadURLHTTP(ctx, pickCode)
	if err != nil {
		return nil, fmt.Errorf("获取目录树下载链接失败: %w", err)
	}
	data, err = d.httpDownloadFileContent(ctx, downloadURL, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("下载目录树文件失败: %w", err)
	}
	return data, nil
}

func (d *Driver115) ExportDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]models.File, error) {
	return d.exportDirTreeEntries(ctx, dirID, rootPath, timeout, true)
}

func (d *Driver115) ExportStrmDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration) ([]models.File, error) {
	if files, _, err := d.listFlatTreeEntries(ctx, dirID, "", rootPath, true, 0, nil); err == nil {
		return files, nil
	} else {
		log.Warnf("STRM 扁平同步失败，回退 downfiles 常规同步: %v", err)
	}
	root, err := d.GetFileInfo(ctx, dirID)
	if err != nil {
		return nil, fmt.Errorf("获取 STRM 源目录信息失败: %w", err)
	}
	if root == nil || root.PickCode == "" {
		return nil, fmt.Errorf("STRM 源目录缺少 pickCode")
	}

	files, err := d.downloadDirs(ctx, root.PickCode, dirID, rootPath, false)
	if err != nil {
		return nil, fmt.Errorf("STRM 常规同步失败: %w", err)
	}
	return files, nil
}

func (d *Driver115) exportDirTreeEntries(ctx context.Context, dirID, rootPath string, timeout time.Duration, requireSHA1 bool) ([]models.File, error) {
	// 优先使用 show_dir=0 + downfolders 扁平拉取：天然带完整 Name/Size/PickCode/SHA1，避免 downfiles + skimFiles 的 O(N) 逐文件请求。
	if files, _, err := d.listFlatTreeEntries(ctx, dirID, "", rootPath, true, 0, nil); err == nil {
		return files, nil
	} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		log.Warnf("扁平目录树同步失败，回退 downfiles/export_dir: %v", err)
	} else {
		return nil, err
	}
	if !requireSHA1 {
		if root, err := d.GetFileInfo(ctx, dirID); err == nil && root != nil && root.PickCode != "" {
			files, err := d.downloadDirs(ctx, root.PickCode, dirID, rootPath, false)
			if err == nil && len(files) > 0 {
				return files, nil
			}
			if err != nil {
				log.Warnf("downfiles/downfolders 常规同步失败，回退 export_dir: %v", err)
			}
		}
	}
	paths, err := d.ExportDirTree(ctx, dirID, timeout)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	return d.enrichExportDirTreeEntries(ctx, dirID, rootPath, paths)
}

func (d *Driver115) DownloadDirs(ctx context.Context, dirPickCode, rootID, rootPath string) ([]models.File, error) {
	if files, _, err := d.listFlatTreeEntries(ctx, rootID, dirPickCode, rootPath, true, 0, nil); err == nil {
		return files, nil
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	} else {
		log.Warnf("DownloadDirs 扁平拉取失败，回退 downfiles: %v", err)
	}
	return d.downloadDirs(ctx, dirPickCode, rootID, rootPath, true)
}

func buildDirPathResolver(rootID, rootPath string, folders []downloadDirFolder) func(string) string {
	cleanRoot := strings.Trim(filepath.Clean(rootPath), "/")
	if cleanRoot == "." {
		cleanRoot = ""
	}
	dirNodes := map[string]downloadDirFolder{
		rootID: {ID: rootID, Name: filepath.Base(cleanRoot), ParentID: "0"},
	}
	for _, folder := range folders {
		if folder.ID != "" {
			dirNodes[folder.ID] = folder
		}
	}
	dirPathCache := map[string]string{rootID: cleanRoot, "0": ""}
	visiting := map[string]bool{}
	var resolveDirPath func(string) string
	resolveDirPath = func(id string) string {
		if p, ok := dirPathCache[id]; ok {
			return p
		}
		if visiting[id] {
			return cleanRoot
		}
		node, ok := dirNodes[id]
		if !ok {
			return ""
		}
		visiting[id] = true
		parent := resolveDirPath(node.ParentID)
		delete(visiting, id)
		if parent == "" {
			dirPathCache[id] = node.Name
		} else {
			dirPathCache[id] = strings.Trim(parent+"/"+node.Name, "/")
		}
		return dirPathCache[id]
	}
	for id := range dirNodes {
		resolveDirPath(id)
	}
	return resolveDirPath
}

// walkFlatTreeEntries enumerates descendant folders (when includeDirs=true) and files under dirID
// with minimal 115 API requests:
// 1) Fetch the directory's folder hierarchy via proapi downfolders (per_page=5000);
// 2) Paginate descendant files via /files?show_dir=0&limit=1150 (native sha1/pick_code/size/cid);
// 3) Reconstruct full paths from each file's parent cid and stream entries to consume.
func (d *Driver115) walkFlatTreeEntries(
	ctx context.Context,
	dirID, dirPickCode, rootPath string,
	includeDirs bool,
	maxFiles int,
	filter func(models.File) bool,
	consume func(models.File) error,
) (bool, error) {
	dirID = strings.TrimSpace(dirID)
	dirPickCode = strings.TrimSpace(dirPickCode)
	if dirID == "" && dirPickCode != "" {
		dirID = pickCodeToIDString(dirPickCode)
	}
	if dirID == "" || dirID == "0" {
		return false, fmt.Errorf("扁平扫描需要具体子目录 ID")
	}
	cleanRoot := strings.Trim(filepath.Clean(rootPath), "/")
	if cleanRoot == "." {
		cleanRoot = ""
	}

	if dirPickCode == "" {
		root, err := d.GetFileInfo(ctx, dirID)
		if err != nil {
			return false, fmt.Errorf("获取目录信息失败: %w", err)
		}
		if root == nil || strings.TrimSpace(root.PickCode) == "" {
			return false, fmt.Errorf("目录 %s 缺少有效 pickCode", dirID)
		}
		dirPickCode = strings.TrimSpace(root.PickCode)
	}

	folders, err := d.downloadDirFolders(ctx, dirPickCode)
	if err != nil {
		return false, fmt.Errorf("拉取目录结构失败: %w", err)
	}
	resolveDirPath := buildDirPathResolver(dirID, cleanRoot, folders)

	if includeDirs {
		for _, folder := range folders {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if err := consume(models.File{
				ID:        folder.ID,
				CID:       folder.ParentID,
				Name:      folder.Name,
				Path:      resolveDirPath(folder.ID),
				IsDirFlag: 1,
			}); err != nil {
				return false, err
			}
		}
	}

	var offset int64
	emittedFiles := 0
	truncated := false

	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		client, err := d.getSDKClient(ctx)
		if err != nil {
			return false, fmt.Errorf("sdk client not initialized: %w", err)
		}
		pageFiles, rawCount, totalCount, nextOffset, err := client.ListFlatPage(dirID, offset, sdkdriver.MaxDirPageLimit)
		if err != nil {
			return false, fmt.Errorf("扁平拉取文件列表失败 (offset=%d): %w", offset, err)
		}
		if rawCount == 0 {
			break
		}

		for _, sf := range pageFiles {
			mf := sdkFileToModel(sf)
			parentPath := resolveDirPath(mf.CID)
			if parentPath == "" {
				parentPath = cleanRoot
			}
			mf.Path = strings.Trim(parentPath+"/"+mf.Name, "/")

			if filter != nil && !filter(mf) {
				continue
			}
			if maxFiles > 0 && emittedFiles >= maxFiles {
				return true, nil
			}
			if err := consume(mf); err != nil {
				return false, err
			}
			emittedFiles++
		}

		if nextOffset <= offset || nextOffset >= totalCount {
			break
		}
		if maxFiles > 0 && emittedFiles >= maxFiles {
			truncated = true
			break
		}
		offset = nextOffset
	}
	return truncated, nil
}

func (d *Driver115) listFlatTreeEntries(
	ctx context.Context,
	dirID, dirPickCode, rootPath string,
	includeDirs bool,
	maxFiles int,
	filter func(models.File) bool,
) ([]models.File, bool, error) {
	results := make([]models.File, 0, 128)
	truncated, err := d.walkFlatTreeEntries(ctx, dirID, dirPickCode, rootPath, includeDirs, maxFiles, filter, func(f models.File) error {
		results = append(results, f)
		return nil
	})
	if err != nil {
		return results, false, err
	}
	return results, truncated, nil
}

// ListFlatFilesWithPaths enumerates descendant files under dirID with minimal 115 API requests:
// 1) Fetch the directory's folder hierarchy via proapi downfolders (per_page=5000);
// 2) Paginate descendant files via /files?show_dir=0&limit=1150 (native sha1/pick_code/size/cid);
// 3) Reconstruct full paths from each file's parent cid.
// When maxFiles > 0, stops early once maxFiles matching entries have been collected and returns truncated=true
// if additional items remain.
func (d *Driver115) ListFlatFilesWithPaths(
	ctx context.Context,
	dirID, rootPath string,
	maxFiles int,
	filter func(models.File) bool,
) ([]models.File, bool, error) {
	return d.listFlatTreeEntries(ctx, dirID, "", rootPath, false, maxFiles, filter)
}

func (d *Driver115) downloadDirs(ctx context.Context, dirPickCode, rootID, rootPath string, requireSHA1 bool) ([]models.File, error) {
	if dirPickCode == "" {
		return nil, fmt.Errorf("目录 pickCode 为空")
	}
	rootPath = strings.Trim(filepath.Clean(rootPath), "/")
	folders, err := d.downloadDirFolders(ctx, dirPickCode)
	if err != nil {
		return nil, err
	}
	files, err := d.downloadDirFiles(ctx, dirPickCode)
	if err != nil {
		return nil, err
	}

	dirNodes := map[string]downloadDirFolder{
		rootID: {ID: rootID, Name: filepath.Base(rootPath), ParentID: "0"},
	}
	for _, folder := range folders {
		if folder.ID != "" {
			dirNodes[folder.ID] = folder
		}
	}
	dirPathCache := map[string]string{rootID: rootPath, "0": ""}
	var resolveDirPath func(string) string
	resolveDirPath = func(id string) string {
		if path, ok := dirPathCache[id]; ok {
			return path
		}
		node, ok := dirNodes[id]
		if !ok {
			return ""
		}
		parent := resolveDirPath(node.ParentID)
		if parent == "" {
			dirPathCache[id] = node.Name
		} else {
			dirPathCache[id] = strings.Trim(parent+"/"+node.Name, "/")
		}
		return dirPathCache[id]
	}
	for id := range dirNodes {
		resolveDirPath(id)
	}

	if err := d.fillDownloadDirFileNames(ctx, files, requireSHA1); err != nil {
		return nil, fmt.Errorf("downfiles 文件名补齐失败: %w", err)
	}

	result := make([]models.File, 0, len(folders)+len(files))
	for _, folder := range folders {
		result = append(result, models.File{
			ID:        folder.ID,
			CID:       folder.ParentID,
			Name:      folder.Name,
			Path:      resolveDirPath(folder.ID),
			IsDirFlag: 1,
		})
	}
	for _, f := range files {
		parentPath := resolveDirPath(f.ParentID)
		name := f.Name
		if name == "" {
			name = f.PickCode
		}
		if name == "" {
			name = f.ID
		}
		path := strings.Trim(parentPath+"/"+name, "/")
		result = append(result, models.File{
			ID:       f.ID,
			CID:      f.ParentID,
			Name:     name,
			Path:     path,
			Size:     f.Size,
			PickCode: f.PickCode,
			Sha1:     f.Sha1,
		})
	}
	return result, nil
}

func (d *Driver115) WalkDownloadDirEntries(ctx context.Context, dirPickCode, rootID, rootPath string, consume func(models.File) error) error {
	if dirPickCode == "" {
		return fmt.Errorf("目录 pickCode 为空")
	}
	// 优先使用 show_dir=0 + downfolders 流式扁平遍历，避免 downfiles 触发 skimFiles 逐文件请求。
	emitted := 0
	_, flatErr := d.walkFlatTreeEntries(ctx, rootID, dirPickCode, rootPath, true, 0, nil, func(f models.File) error {
		emitted++
		return consume(f)
	})
	if flatErr == nil {
		return nil
	}
	if emitted > 0 || errors.Is(flatErr, context.Canceled) || errors.Is(flatErr, context.DeadlineExceeded) {
		return flatErr
	}
	log.Warnf("WalkDownloadDirEntries 扁平遍历失败，回退 downfiles: %v", flatErr)

	rootPath = strings.Trim(filepath.Clean(rootPath), "/")
	folders, err := d.downloadDirFolders(ctx, dirPickCode)
	if err != nil {
		return err
	}
	dirNodes := map[string]downloadDirFolder{rootID: {ID: rootID, Name: filepath.Base(rootPath), ParentID: "0"}}
	for _, folder := range folders {
		if folder.ID != "" {
			dirNodes[folder.ID] = folder
		}
	}
	dirPathCache := map[string]string{rootID: rootPath, "0": ""}
	var resolveDirPath func(string) string
	resolveDirPath = func(id string) string {
		if path, ok := dirPathCache[id]; ok {
			return path
		}
		node, ok := dirNodes[id]
		if !ok {
			return ""
		}
		parent := resolveDirPath(node.ParentID)
		if parent == "" {
			dirPathCache[id] = node.Name
		} else {
			dirPathCache[id] = strings.Trim(parent+"/"+node.Name, "/")
		}
		return dirPathCache[id]
	}
	for _, folder := range folders {
		if err := consume(models.File{ID: folder.ID, CID: folder.ParentID, Name: folder.Name, Path: resolveDirPath(folder.ID), IsDirFlag: 1}); err != nil {
			return err
		}
	}
	return d.walkDownloadDirFiles(ctx, dirPickCode, func(files []downloadDirFile) error {
		if err := d.fillDownloadDirFileNames(ctx, files, true); err != nil {
			return fmt.Errorf("downfiles 文件名补齐失败: %w", err)
		}
		for _, f := range files {
			parentPath := resolveDirPath(f.ParentID)
			name := f.Name
			if name == "" {
				name = f.PickCode
			}
			if name == "" {
				name = f.ID
			}
			if err := consume(models.File{
				ID:       f.ID,
				CID:      f.ParentID,
				Name:     name,
				Path:     strings.Trim(parentPath+"/"+name, "/"),
				Size:     f.Size,
				PickCode: f.PickCode,
				Sha1:     f.Sha1,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *Driver115) ListFilesByDirPickCode(ctx context.Context, dirPickCode string) ([]models.File, error) {
	if dirPickCode == "" {
		return nil, fmt.Errorf("目录 pickCode 为空")
	}
	if dirID := pickCodeToIDString(dirPickCode); dirID != "" && dirID != "0" {
		result := make([]models.File, 0, 128)
		var offset int64
		var flatErr error
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			client, err := d.getSDKClient(ctx)
			if err != nil {
				flatErr = err
				break
			}
			pageFiles, rawCount, totalCount, nextOffset, err := client.ListFlatPage(dirID, offset, sdkdriver.MaxDirPageLimit)
			if err != nil {
				flatErr = err
				break
			}
			if rawCount == 0 {
				break
			}
			for _, sf := range pageFiles {
				result = append(result, sdkFileToModel(sf))
			}
			if nextOffset <= offset || nextOffset >= totalCount {
				break
			}
			offset = nextOffset
		}
		if flatErr == nil {
			return result, nil
		}
		if errors.Is(flatErr, context.Canceled) || errors.Is(flatErr, context.DeadlineExceeded) {
			return nil, flatErr
		}
		log.Warnf("ListFilesByDirPickCode 扁平拉取失败，回退 downfiles: %v", flatErr)
	}
	files, err := d.downloadDirFiles(ctx, dirPickCode)
	if err != nil {
		return nil, err
	}
	if err := d.fillDownloadDirFileNames(ctx, files, true); err != nil {
		return nil, fmt.Errorf("downfiles 文件名补齐失败: %w", err)
	}
	result := make([]models.File, 0, len(files))
	for _, f := range files {
		name := f.Name
		if name == "" {
			name = f.ID
		}
		result = append(result, models.File{
			ID:       f.ID,
			CID:      f.ParentID,
			Name:     name,
			Size:     f.Size,
			PickCode: f.PickCode,
			Sha1:     f.Sha1,
		})
	}
	return result, nil
}

func (d *Driver115) httpExportDir(ctx context.Context, fileID string) (int, error) {
	form := neturl.Values{}
	form.Set("file_ids", fileID)
	form.Set("target", "U_0_0")

	endpoints := []string{
		"https://webapi.115.com/files/export_dir",
		"http://web.api.115.com/files/export_dir",
	}

	cookie, accountName := d.currentCookieAndAccount()
	httpClient := d.directHTTPClient(false)
	var lastErr error
	for _, endpoint := range endpoints {
		if err := d.waitDirectAPILimit(ctx); err != nil {
			return 0, fmt.Errorf("export_dir rate limit wait failed: %w", err)
		}
		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Cookie", cookie)
		req.Header.Set("User-Agent", "Mozilla/5.0 115disk/30.5.1")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			logDirectHTTPEvent("export_dir", "export", "POST", endpoint, 0, time.Since(start), false, err.Error(), accountName)
			lastErr = err
			continue
		}
		body, readErr := httpx.ReadAllLimited(resp.Body, httpx.MaxResponseBytes)
		resp.Body.Close()
		if readErr != nil {
			logDirectHTTPEvent("export_dir", "export", "POST", endpoint, resp.StatusCode, time.Since(start), false, readErr.Error(), d.accountName)
			lastErr = fmt.Errorf("%s response read failed: %w", endpoint, readErr)
			continue
		}
		logDirectHTTPEvent("export_dir", "export", "POST", endpoint, resp.StatusCode, time.Since(start), resp.StatusCode == 200, "", d.accountName)
		log.Infof("httpExportDir response (%s): %s", endpoint, string(body[:min(len(body), 500)]))

		if !looksLikeJSON(body) {
			lastErr = fmt.Errorf("%s returned non-json status=%d body=%q", endpoint, resp.StatusCode, string(body[:min(len(body), 120)]))
			continue
		}

		var r struct {
			State bool   `json:"state"`
			ErrNo int    `json:"errno"`
			Error string `json:"error"`
			Data  struct {
				ExportID int `json:"export_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			lastErr = fmt.Errorf("%s json decode failed: %w", endpoint, err)
			continue
		}
		if !r.State || r.ErrNo != 0 {
			lastErr = fmt.Errorf("%s export_dir failed: errno=%d error=%s", endpoint, r.ErrNo, r.Error)
			continue
		}
		return r.Data.ExportID, nil
	}
	return 0, lastErr
}

func (d *Driver115) enrichExportDirTreeEntries(ctx context.Context, rootID, rootPath string, paths []string) ([]models.File, error) {
	rootPath = strings.Trim(filepath.Clean(rootPath), "/")
	rootName := filepath.Base(rootPath)
	if rootName == "." {
		rootName = ""
	}

	// 优先一次性用 show_dir=0 + downfolders 建立路径映射，避免按每个父目录逐一 ListFiles。
	if flatFiles, _, err := d.listFlatTreeEntries(ctx, rootID, "", rootPath, false, 0, nil); err == nil {
		byPath := make(map[string]models.File, len(flatFiles))
		for _, f := range flatFiles {
			key := strings.Trim(filepath.Clean(f.Path), "/")
			if key != "" && key != "." {
				byPath[key] = f
			}
		}
		entries := make([]models.File, 0, len(paths))
		for _, rawPath := range paths {
			if err := ctx.Err(); err != nil {
				return entries, err
			}
			p := normalizeExportDirPath(rawPath, rootPath, rootName)
			if p == "" || filepath.Ext(p) == "" {
				continue
			}
			if entry, ok := byPath[p]; ok {
				entry.Path = p
				entries = append(entries, entry)
			} else {
				entries = append(entries, models.File{Name: filepath.Base(p), Path: p})
			}
		}
		return entries, nil
	}

	dirIDs := map[string]string{rootPath: rootID}
	dirFiles := make(map[string][]models.File)
	resolveDirID := func(dirPath string) (string, error) {
		dirPath = strings.Trim(filepath.Clean(dirPath), "/")
		if dirPath == "." || dirPath == "" {
			dirPath = rootPath
		}
		if id, ok := dirIDs[dirPath]; ok {
			return id, nil
		}
		rel := strings.Trim(strings.TrimPrefix(dirPath, rootPath), "/")
		if rel == "" {
			return rootID, nil
		}

		currentPath := rootPath
		currentID := rootID
		for _, part := range strings.Split(rel, "/") {
			if part == "" {
				continue
			}
			nextPath := strings.Trim(currentPath+"/"+part, "/")
			if id, ok := dirIDs[nextPath]; ok {
				currentPath = nextPath
				currentID = id
				continue
			}
			files, ok := dirFiles[currentPath]
			if !ok {
				var err error
				files, err = d.ListFiles(ctx, currentID)
				if err != nil {
					return "", err
				}
				dirFiles[currentPath] = files
			}
			found := ""
			for _, f := range files {
				if f.Name == part && f.IsDir() {
					found = f.ID
					break
				}
			}
			if found == "" {
				return "", fmt.Errorf("导出目录树补齐失败，找不到目录: %s", nextPath)
			}
			dirIDs[nextPath] = found
			currentPath = nextPath
			currentID = found
		}
		return currentID, nil
	}

	entries := make([]models.File, 0, len(paths))
	for _, rawPath := range paths {
		if err := ctx.Err(); err != nil {
			return entries, err
		}
		path := normalizeExportDirPath(rawPath, rootPath, rootName)
		if path == "" || filepath.Ext(path) == "" {
			continue
		}
		parent := strings.Trim(filepath.Clean(filepath.Dir(path)), "/")
		parentID, err := resolveDirID(parent)
		if err != nil {
			entries = append(entries, models.File{Path: path, Name: filepath.Base(path)})
			continue
		}
		files, ok := dirFiles[parent]
		if !ok {
			files, err = d.ListFiles(ctx, parentID)
			if err != nil {
				entries = append(entries, models.File{Path: path, Name: filepath.Base(path)})
				continue
			}
			dirFiles[parent] = files
		}
		name := filepath.Base(path)
		var entry models.File
		for _, f := range files {
			if f.Name == name && !f.IsDir() {
				entry = f
				break
			}
		}
		if entry.Name == "" {
			entry = models.File{Name: name}
		}
		entry.Path = path
		entries = append(entries, entry)
	}
	return entries, nil
}

func normalizeExportDirPath(path, rootPath, rootName string) string {
	path = strings.Trim(filepath.Clean(path), "/")
	if path == "." {
		return ""
	}
	if rootPath == "" {
		return path
	}
	if path == rootPath || strings.HasPrefix(path, rootPath+"/") {
		return path
	}
	if rootName != "" {
		if path == rootName {
			return rootPath
		}
		if strings.HasPrefix(path, rootName+"/") {
			return strings.Trim(rootPath+"/"+strings.TrimPrefix(path, rootName+"/"), "/")
		}
	}
	return strings.Trim(rootPath+"/"+path, "/")
}

type downloadDirFolder struct {
	ID       string
	Name     string
	ParentID string
}

type downloadDirFile struct {
	ID       string
	Name     string
	ParentID string
	Size     int64
	PickCode string
	Sha1     string
}

func (d *Driver115) downloadDirFolders(ctx context.Context, pickCode string) ([]downloadDirFolder, error) {
	var folders []downloadDirFolder
	err := d.walkDownloadDirPages(ctx, "https://proapi.115.com/app/chrome/downfolders", pickCode, func(items []map[string]any) error {
		for _, item := range items {
			id := firstStringValue(item, "fid", "file_id", "id")
			name := firstStringValue(item, "fn", "file_name", "name")
			parentID := firstStringValue(item, "pid", "parent_id", "cid")
			if id != "" {
				folders = append(folders, downloadDirFolder{ID: id, Name: name, ParentID: parentID})
			}
		}
		return nil
	})
	return folders, err
}

func (d *Driver115) downloadDirFiles(ctx context.Context, pickCode string) ([]downloadDirFile, error) {
	var files []downloadDirFile
	err := d.walkDownloadDirFiles(ctx, pickCode, func(page []downloadDirFile) error {
		files = append(files, page...)
		return nil
	})
	return files, err
}

func (d *Driver115) walkDownloadDirFiles(ctx context.Context, pickCode string, consume func([]downloadDirFile) error) error {
	return d.walkDownloadDirPages(ctx, "https://proapi.115.com/app/chrome/downfiles", pickCode, func(items []map[string]any) error {
		files := make([]downloadDirFile, 0, len(items))
		for _, item := range items {
			pc := firstStringValue(item, "pc", "pick_code", "pickcode")
			id := firstStringValue(item, "fid", "file_id", "id")
			if id == "" && pc != "" {
				id = pickCodeToIDString(pc)
			}
			files = append(files, downloadDirFile{
				ID:       id,
				Name:     firstStringValue(item, "fn", "file_name", "name", "n"),
				ParentID: firstStringValue(item, "pid", "parent_id", "cid"),
				Size:     firstInt64Value(item, "fs", "file_size", "size", "s"),
				PickCode: pc,
				Sha1:     firstStringValue(item, "sha", "sha1"),
			})
		}
		return consume(files)
	})
}

func (d *Driver115) walkDownloadDirPages(ctx context.Context, endpoint, pickCode string, consume func([]map[string]any) error) error {
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		u, err := neturl.Parse(endpoint)
		if err != nil {
			return err
		}
		q := u.Query()
		q.Set("pickcode", pickCode)
		q.Set("page", strconv.Itoa(page))
		q.Set("per_page", "5000")
		u.RawQuery = q.Encode()

		if err := d.waitDirectAPILimit(ctx); err != nil {
			return fmt.Errorf("down dir rate limit wait failed: %w", err)
		}
		cookie, accountName := d.currentCookieAndAccount()
		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Cookie", cookie)
		req.Header.Set("User-Agent", "Mozilla/5.0 115Browser/27.0.5.7")
		req.Header.Set("Accept", "application/json")

		resp, err := d.directHTTPClient(false).Do(req)
		if err != nil {
			logDirectHTTPEvent("download_content", "download", "GET", endpoint, 0, time.Since(start), false, err.Error(), accountName)
			return err
		}
		body, readErr := httpx.ReadAllLimited(resp.Body, httpx.MaxResponseBytes)
		resp.Body.Close()
		readErrMsg := ""
		if readErr != nil {
			readErrMsg = readErr.Error()
		}
		logDirectHTTPEvent("download_content", "download", "GET", endpoint, resp.StatusCode, time.Since(start), resp.StatusCode == 200 && readErr == nil, readErrMsg, d.accountName)
		if readErr != nil {
			return fmt.Errorf("down dir response read failed: %w", readErr)
		}

		var parsed struct {
			State bool   `json:"state"`
			ErrNo int    `json:"errno"`
			Error string `json:"error"`
			Data  struct {
				List        []map[string]any `json:"list"`
				HasNextPage bool             `json:"has_next_page"`
				Count       int              `json:"count"`
			} `json:"data"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		if err := decoder.Decode(&parsed); err != nil {
			return fmt.Errorf("down dir json decode failed: %w", err)
		}
		if !parsed.State || parsed.ErrNo != 0 {
			return fmt.Errorf("down dir failed: errno=%d error=%s", parsed.ErrNo, parsed.Error)
		}
		if err := consume(parsed.Data.List); err != nil {
			return err
		}
		if !parsed.Data.HasNextPage || len(parsed.Data.List) == 0 {
			return nil
		}
	}
}

func (d *Driver115) fillDownloadDirFileNames(ctx context.Context, files []downloadDirFile, requireSHA1 bool) error {
	const batchSize = 5000
	ids := make([]string, 0, batchSize)
	indexByID := make(map[string][]int)
	flush := func() error {
		if len(ids) == 0 {
			return nil
		}
		names, err := d.skimFiles(ctx, ids)
		if err != nil {
			return err
		}
		for id, info := range names {
			for _, idx := range indexByID[id] {
				if info.Name != "" {
					files[idx].Name = info.Name
				}
				if info.Sha1 != "" {
					files[idx].Sha1 = info.Sha1
				}
			}
		}
		ids = ids[:0]
		for k := range indexByID {
			delete(indexByID, k)
		}
		return nil
	}
	for i, f := range files {
		if !needsDownloadDirFileInfo(f, requireSHA1) {
			continue
		}
		if _, ok := indexByID[f.ID]; !ok {
			ids = append(ids, f.ID)
		}
		indexByID[f.ID] = append(indexByID[f.ID], i)
		if len(ids) >= batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func needsDownloadDirFileInfo(file downloadDirFile, requireSHA1 bool) bool {
	if file.ID == "" {
		return false
	}
	return file.Name == "" || (requireSHA1 && file.Sha1 == "")
}

type skimFileInfo struct {
	Name string
	Sha1 string
}

func (d *Driver115) skimFiles(ctx context.Context, ids []string) (map[string]skimFileInfo, error) {
	const endpoint = "https://webapi.115.com/files/file"
	result := make(map[string]skimFileInfo, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if err := d.waitDirectAPILimit(ctx); err != nil {
			return nil, fmt.Errorf("files/file rate limit wait failed for file_id=%s: %w", id, err)
		}
		cookie, accountName := d.currentCookieAndAccount()

		form := neturl.Values{}
		form.Set("file_id", id)
		startedAt := time.Now()
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, fmt.Errorf("files/file request failed for file_id=%s: %w", id, err)
		}
		req.Header.Set("Cookie", cookie)
		req.Header.Set("User-Agent", "Mozilla/5.0 115Browser/27.0.5.7")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := d.directHTTPClient(false).Do(req)
		if err != nil {
			logDirectHTTPEvent("file_info", "file", "POST", endpoint, 0, time.Since(startedAt), false, err.Error(), accountName)
			return nil, fmt.Errorf("files/file request failed for file_id=%s: %w", id, err)
		}
		body, readErr := httpx.ReadAllLimited(resp.Body, httpx.MaxResponseBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			logDirectHTTPEvent("file_info", "file", "POST", endpoint, resp.StatusCode, time.Since(startedAt), false, readErr.Error(), d.accountName)
			return nil, fmt.Errorf("files/file response read failed for file_id=%s: %w", id, readErr)
		}
		var parsed struct {
			State bool   `json:"state"`
			ErrNo int    `json:"errno"`
			Error string `json:"error"`
			Data  []struct {
				FileID   string `json:"file_id"`
				FileName string `json:"file_name"`
				Sha1     string `json:"sha1"`
			} `json:"data"`
		}
		parseErr := json.Unmarshal(body, &parsed)
		success := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && parseErr == nil && parsed.State && parsed.ErrNo == 0
		errorMessage := ""
		if parseErr != nil {
			errorMessage = parseErr.Error()
		} else if !success {
			errorMessage = fmt.Sprintf("files/file failed for file_id=%s: status=%d errno=%d error=%s", id, resp.StatusCode, parsed.ErrNo, parsed.Error)
		}
		logDirectHTTPEvent("file_info", "file", "POST", endpoint, resp.StatusCode, time.Since(startedAt), success, errorMessage, d.accountName)
		if parseErr != nil {
			return nil, fmt.Errorf("files/file response decode failed for file_id=%s: %w", id, parseErr)
		}
		if !success {
			return nil, fmt.Errorf("%s", errorMessage)
		}
		for _, item := range parsed.Data {
			result[item.FileID] = skimFileInfo{Name: item.FileName, Sha1: item.Sha1}
		}
	}
	return result, nil
}

func firstStringValue(item map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := item[key]; ok {
			switch x := v.(type) {
			case string:
				return x
			case float64:
				return strconv.FormatInt(int64(x), 10)
			case json.Number:
				return x.String()
			case int:
				return strconv.Itoa(x)
			case int64:
				return strconv.FormatInt(x, 10)
			}
		}
	}
	return ""
}

func firstInt64Value(item map[string]any, keys ...string) int64 {
	for _, key := range keys {
		if v, ok := item[key]; ok {
			switch x := v.(type) {
			case float64:
				return int64(x)
			case json.Number:
				n, _ := x.Int64()
				return n
			case int:
				return int64(x)
			case int64:
				return x
			case string:
				n, _ := strconv.ParseInt(x, 10, 64)
				return n
			}
		}
	}
	return 0
}

var pickCodeTransRev = map[string]map[rune]rune{
	"a":  reversePickCodeAlphabet("fuln1ytpj3smg8d5a094qh7cxkbi62zvewro"),
	"b":  reversePickCodeAlphabet("sk721n9a0emlfpcrzbqdw3gjh6ty5xui48vo"),
	"c":  reversePickCodeAlphabet("ywcz3hite6f1j0guoakvdb2ns7p8qr9ml5x4"),
	"d":  reversePickCodeAlphabet("rq2vl5o7wsken9u8tp4jg3zbyc6xmhifd01a"),
	"e":  reversePickCodeAlphabet("ljm9eqbcfhw7ktv3x1dgp5ua8y6s4znr2io0"),
	"fa": reversePickCodeAlphabet("fumk0ytpj3sng8d5a194qh7cxlbi62zvewro"),
	"fb": reversePickCodeAlphabet("sk732o9a1enmfpcrzbqdw4gjh6ty5xui08vl"),
	"fc": reversePickCodeAlphabet("ywcz6hite9f4j3gup2kvdb5osal0qr1nm8x7"),
	"fd": reversePickCodeAlphabet("on6vl0r2wpkeq9u3ts8jg7zbyc1xmhifd45a"),
	"fe": reversePickCodeAlphabet("ljm0es2cfhwakqv6x4dgp8r1by9u7znt5io3"),
}

func reversePickCodeAlphabet(cipherAlphabet string) map[rune]rune {
	const plain = "0123456789abcdefghijklmnopqrstuvwxyz"
	m := make(map[rune]rune, len(plain))
	for i, r := range cipherAlphabet {
		m[rune(plain[i])] = r
	}
	return m
}

func pickCodeToIDString(pickCode string) string {
	id, err := pickCodeToID(pickCode)
	if err != nil {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func pickCodeToID(pickCode string) (int64, error) {
	if pickCode == "" {
		return 0, nil
	}
	prefix := pickCode[:1]
	cipherStart := 1
	if strings.HasPrefix(pickCode, "f") {
		if len(pickCode) < 6 {
			return 0, fmt.Errorf("invalid pickCode: %s", pickCode)
		}
		prefix = pickCode[:2]
		cipherStart = 2
	}
	if len(pickCode) < cipherStart+4 {
		return 0, fmt.Errorf("invalid pickCode: %s", pickCode)
	}
	trans, ok := pickCodeTransRev[prefix]
	if !ok {
		return 0, fmt.Errorf("unsupported pickCode prefix: %s", prefix)
	}
	cipher := pickCode[cipherStart : len(pickCode)-4]
	var plain strings.Builder
	for _, r := range cipher {
		decoded, ok := trans[r]
		if !ok {
			return 0, fmt.Errorf("invalid pickCode char: %c", r)
		}
		plain.WriteRune(decoded)
	}
	return strconv.ParseInt(plain.String(), 36, 64)
}

type exportDirResult struct {
	ExportID string
	FileID   string
	FileName string
	PickCode string
}

func (d *Driver115) httpGetExportDirStatus(ctx context.Context, exportID int) (*exportDirResult, error) {
	endpoints := []string{
		fmt.Sprintf("https://webapi.115.com/files/export_dir?export_id=%d", exportID),
		fmt.Sprintf("http://web.api.115.com/files/export_dir?export_id=%d", exportID),
	}

	cookie, accountName := d.currentCookieAndAccount()
	httpClient := d.directHTTPClient(false)
	var lastErr error
	for _, url := range endpoints {
		if err := d.waitDirectAPILimit(ctx); err != nil {
			return nil, fmt.Errorf("export_dir status rate limit wait failed: %w", err)
		}
		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Cookie", cookie)
		req.Header.Set("User-Agent", "Mozilla/5.0 115disk/30.5.1")
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			logDirectHTTPEvent("export_status", "export", "GET", url, 0, time.Since(start), false, err.Error(), accountName)
			lastErr = err
			continue
		}
		body, readErr := httpx.ReadAllLimited(resp.Body, httpx.MaxResponseBytes)
		resp.Body.Close()
		if readErr != nil {
			logDirectHTTPEvent("export_status", "export", "GET", url, resp.StatusCode, time.Since(start), false, readErr.Error(), d.accountName)
			lastErr = fmt.Errorf("%s response read failed: %w", url, readErr)
			continue
		}
		logDirectHTTPEvent("export_status", "export", "GET", url, resp.StatusCode, time.Since(start), resp.StatusCode == 200, "", d.accountName)

		if !looksLikeJSON(body) {
			lastErr = fmt.Errorf("%s returned non-json status=%d body=%q", url, resp.StatusCode, string(body[:min(len(body), 120)]))
			continue
		}

		var r struct {
			State bool            `json:"state"`
			ErrNo int             `json:"errno"`
			Error string          `json:"error"`
			Data  json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			lastErr = fmt.Errorf("%s json decode failed: %w", url, err)
			continue
		}
		if !r.State || r.ErrNo != 0 {
			lastErr = fmt.Errorf("%s export_dir_progress failed: errno=%d error=%s", url, r.ErrNo, r.Error)
			continue
		}

		data := bytes.TrimSpace(r.Data)
		if len(data) == 0 || bytes.Equal(data, []byte("null")) || bytes.Equal(data, []byte("[]")) {
			return nil, nil
		}

		var statusData struct {
			ExportID string `json:"export_id"`
			FileID   string `json:"file_id"`
			FileName string `json:"file_name"`
			PickCode string `json:"pick_code"`
		}
		if err := json.Unmarshal(data, &statusData); err != nil {
			lastErr = fmt.Errorf("%s json decode failed: %w", url, err)
			continue
		}
		if statusData.PickCode == "" {
			return nil, nil
		}
		return &exportDirResult{
			ExportID: statusData.ExportID,
			FileID:   statusData.FileID,
			FileName: statusData.FileName,
			PickCode: statusData.PickCode,
		}, nil
	}
	return nil, lastErr
}

func looksLikeJSON(body []byte) bool {
	for _, b := range body {
		switch b {
		case ' ', '\n', '\r', '\t':
			continue
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}

// skipExportDirTreeHTTPFallback 判断 SDK 目录树下载失败后是否不应再回退手写 HTTP 取链。
func skipExportDirTreeHTTPFallback(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || isTimeoutError(err) {
		return true
	}
	msg := err.Error()
	return is115RateLimitMessage(msg) || is115SecurityBlockMessage(msg) || isAccountFatalDownloadError(err)
}

// getDownloadURLHTTP 是目录树导出 SDK 下载失败后的唯一回退：直接走 Chrome 接口取链。
// 调用前 SDK 路径（openExportDirTreeSDK）已经取过一次链，这里不再重复走 SDK 取链，
// 避免同一次导出对 115 多发一次相同的 downurl 请求。仅后台导出使用。
func (d *Driver115) getDownloadURLHTTP(ctx context.Context, pickCode string) (string, error) {
	if err := d.waitDirectAPILimit(ctx); err != nil {
		return "", fmt.Errorf("download url rate limit wait failed: %w", err)
	}
	cookie, accountName := d.currentCookieAndAccount()
	start := time.Now()
	key := generateKey115()
	params, _ := json.Marshal(map[string]string{"pickcode": pickCode})
	encryptedData := encode115(params, key)

	form := neturl.Values{}
	form.Set("data", encryptedData)
	body := strings.NewReader(form.Encode())

	url := fmt.Sprintf("https://proapi.115.com/app/chrome/downurl?t=%d", time.Now().Unix())
	req, err := http.NewRequestWithContext(ctx, "POST", url, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0 115disk/30.5.1")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := d.directHTTPClient(false).Do(req)
	if err != nil {
		logDirectHTTPEvent("download_url", "download", "POST", url, 0, time.Since(start), false, err.Error(), accountName)
		return "", err
	}
	defer resp.Body.Close()

	respBody, readErr := httpx.ReadAllLimited(resp.Body, httpx.MaxResponseBytes)
	if readErr != nil {
		logDirectHTTPEvent("download_url", "download", "POST", url, resp.StatusCode, time.Since(start), false, readErr.Error(), d.accountName)
		return "", fmt.Errorf("download url response read failed: %w", readErr)
	}
	logDirectHTTPEvent("download_url", "download", "POST", url, resp.StatusCode, time.Since(start), resp.StatusCode == 200, "", d.accountName)

	var apiResp struct {
		State bool   `json:"state"`
		ErrNo int    `json:"errno"`
		Error string `json:"error"`
		Data  string `json:"data"`
	}
	json.Unmarshal(respBody, &apiResp)

	if !apiResp.State {
		return "", fmt.Errorf("API errno=%d error=%s", apiResp.ErrNo, apiResp.Error)
	}

	decoded, err := decode115(apiResp.Data, key)
	if err != nil {
		return "", fmt.Errorf("decrypt failed: %w", err)
	}

	var downloadData map[string]struct {
		URL struct {
			URL string `json:"url"`
		} `json:"url"`
	}
	json.Unmarshal(decoded, &downloadData)

	for _, info := range downloadData {
		return info.URL.URL, nil
	}
	return "", fmt.Errorf("empty download info")
}

// httpDownloadFileContent 下载整份文件内容（如目录树导出文件）。
// 大文件传输不受 60s 整体超时限制，因此用 streaming client，body 传输时长由 ctx 的 deadline 约束；
// maxBytes 为读取上限（生产调用传 httpx.MaxFileDownloadBytes，抽成参数便于测试超限分支）。
func (d *Driver115) httpDownloadFileContent(ctx context.Context, downloadURL string, maxBytes int64) ([]byte, error) {
	cookie, accountName := d.currentCookieAndAccount()
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", downloadURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0 115disk/30.5.1")

	resp, err := d.directHTTPClient(true).Do(req)
	if err != nil {
		logDirectHTTPEvent("download_content", "download", "GET", downloadURL, 0, time.Since(start), false, err.Error(), accountName)
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		errMsg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		logDirectHTTPEvent("download_content", "download", "GET", downloadURL, resp.StatusCode, time.Since(start), false, errMsg, accountName)
		return nil, fmt.Errorf("download file content failed: %s", errMsg)
	}

	data, readErr := httpx.ReadAllLimited(resp.Body, maxBytes)
	success := readErr == nil
	errMsg := ""
	if readErr != nil {
		errMsg = readErr.Error()
	}
	logDirectHTTPEvent("download_content", "download", "GET", downloadURL, resp.StatusCode, time.Since(start), success, errMsg, accountName)
	if readErr != nil {
		return nil, fmt.Errorf("download file content read failed: %w", readErr)
	}
	return data, nil
}

func decodeUTF16LE(data []byte) string {
	if len(data) < 2 {
		return ""
	}
	if len(data)%2 != 0 {
		data = data[:len(data)-1]
	}
	u16s := make([]uint16, len(data)/2)
	for i := range u16s {
		u16s[i] = binary.LittleEndian.Uint16(data[i*2:])
	}
	runes := utf16.Decode(u16s)
	return string(runes)
}

func decodeUTF16BE(data []byte) string {
	if len(data) < 2 {
		return ""
	}
	if len(data)%2 != 0 {
		data = data[:len(data)-1]
	}
	u16s := make([]uint16, len(data)/2)
	for i := range u16s {
		u16s[i] = binary.BigEndian.Uint16(data[i*2:])
	}
	runes := utf16.Decode(u16s)
	return string(runes)
}

var treePrefixes = []string{"|——", "|-"}

func parseExportDirTree(content string, rootPath string) []string {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 {
		return nil
	}

	rootName := lines[0]
	for _, prefix := range treePrefixes {
		rootName = strings.TrimPrefix(rootName, prefix)
	}
	rootName = strings.TrimSpace(rootName)
	if rootName == "根目录" {
		rootName = ""
	}

	var paths []string
	stack := []string{}
	if rootName != "" {
		stack = []string{rootName}
	} else {
		stack = []string{""}
	}

	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}

		idx := -1
		nameStart := 0
		for _, prefix := range treePrefixes {
			if pos := strings.Index(line, prefix); pos >= 0 {
				if idx < 0 || pos < idx {
					idx = pos
					nameStart = pos + len(prefix)
				}
			}
		}
		if idx < 0 {
			if len(stack) > 0 {
				stack[len(stack)-1] += "\n" + strings.TrimSpace(line)
			}
			continue
		}

		name := line[nameStart:]
		name = strings.TrimRight(name, "\r\n")
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}

		depth := idx/2 + 1

		for len(stack) < depth {
			stack = append(stack, "")
		}
		stack = stack[:depth]

		path := ""
		for j := 0; j < depth-1; j++ {
			if stack[j] != "" {
				path += stack[j] + "/"
			}
		}
		path += name

		stack[depth-1] = name

		paths = append(paths, path)
	}

	return paths
}

func (d *Driver115) ListFilesRecursive(ctx context.Context, dirID, rootPath string, delayMs int) (<-chan models.File, error) {
	ch := make(chan models.File, 200)

	go func() {
		defer close(ch)

		var mu sync.Mutex
		cond := sync.NewCond(&mu)
		seenDirs := make(map[string]bool)
		pending := []workDir{{CID: dirID, Path: rootPath}}
		active := 0
		done := false

		go func() {
			<-ctx.Done()
			mu.Lock()
			done = true
			cond.Broadcast()
			mu.Unlock()
		}()

		workerCount := 6
		apiDelay := time.Duration(delayMs) * time.Millisecond
		var wg sync.WaitGroup

		for i := 0; i < workerCount; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					mu.Lock()
					for len(pending) == 0 && !done && active > 0 {
						cond.Wait()
					}
					if done || len(pending) == 0 {
						mu.Unlock()
						return
					}
					wd := pending[0]
					pending = pending[1:]
					if seenDirs[wd.CID] {
						if len(pending) == 0 && active == 0 {
							done = true
							cond.Broadcast()
						}
						mu.Unlock()
						continue
					}
					seenDirs[wd.CID] = true
					active++
					mu.Unlock()

					if apiDelay > 0 {
						timer := time.NewTimer(apiDelay)
						select {
						case <-ctx.Done():
							timer.Stop()
						case <-timer.C:
						}
					}

					var subDirs []workDir
					if ctx.Err() == nil {
						files, err := d.ListFiles(ctx, wd.CID)
						if err != nil {
							log.Warnf("ListFilesRecursive: list failed [%s]: %v", wd.Path, err)
						} else {
							for _, f := range files {
								f.Path = wd.Path + "/" + f.Name
								if f.IsDirFlag == 1 {
									subDirs = append(subDirs, workDir{CID: f.ID, Path: f.Path})
								} else {
									select {
									case ch <- f:
									case <-ctx.Done():
									}
								}
							}
						}
					}

					mu.Lock()
					if !done && len(subDirs) > 0 {
						pending = append(pending, subDirs...)
					}
					active--
					if len(pending) == 0 && active == 0 {
						done = true
					}
					cond.Broadcast()
					mu.Unlock()
				}
			}()
		}

		wg.Wait()
	}()

	return ch, nil
}

type workDir struct {
	CID  string
	Path string
}

func (d *Driver115) ListWithLimit(ctx context.Context, dirID string, limit int) ([]models.File, error) {
	if dirID == "" {
		dirID = "0"
	}
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	sdkFiles, err := client.ListWithLimit(dirID, int64(limit))
	if err != nil {
		return nil, fmt.Errorf("list files with limit failed: %w", err)
	}
	if sdkFiles == nil {
		return nil, nil
	}
	result := make([]models.File, 0, len(*sdkFiles))
	for _, f := range *sdkFiles {
		result = append(result, sdkFileToModel(f))
	}
	return result, nil
}

func (d *Driver115) ListPage(ctx context.Context, dirID string, offset, limit int) ([]models.File, error) {
	if dirID == "" {
		dirID = "0"
	}
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	sdkFiles, err := client.ListPage(dirID, int64(offset), int64(limit))
	if err != nil {
		return nil, fmt.Errorf("list files page failed: %w", err)
	}
	if sdkFiles == nil {
		return nil, nil
	}
	result := make([]models.File, 0, len(*sdkFiles))
	for _, f := range *sdkFiles {
		result = append(result, sdkFileToModel(f))
	}
	return result, nil
}

func (d *Driver115) GetFileInfo(ctx context.Context, fileID string) (*models.File, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	sdkFile, err := client.GetFile(fileID)
	if err != nil {
		return nil, fmt.Errorf("get file info failed: %w", err)
	}
	f := sdkFileToModel(*sdkFile)
	return &f, nil
}

func (d *Driver115) GetFileIDByPath(ctx context.Context, targetPath string) (string, error) {
	file, err := d.GetFileByPath(ctx, targetPath)
	if err != nil {
		return "", err
	}
	if file.ID == "" {
		return "", fmt.Errorf("empty file id for path: %s", targetPath)
	}
	return file.ID, nil
}

func (d *Driver115) GetFileByPath(ctx context.Context, targetPath string) (*models.File, error) {
	return d.getFileByPath(ctx, targetPath, true)
}

func (d *Driver115) GetFileByPathFresh(ctx context.Context, targetPath string) (*models.File, error) {
	return d.getFileByPath(ctx, targetPath, false)
}

func (d *Driver115) getFileByPath(ctx context.Context, targetPath string, useCache bool) (*models.File, error) {
	cleanPath := strings.Trim(filepath.Clean(targetPath), "/")
	if cleanPath == "" || cleanPath == "." {
		return &models.File{ID: "0", IsDirFlag: 1, Name: "/"}, nil
	}

	if useCache {
		if cid, ok := d.dirCache.Load(cleanPath); ok {
			if folderID, _ := cid.(string); folderID != "" {
				return &models.File{ID: folderID, IsDirFlag: 1, Name: filepath.Base(cleanPath)}, nil
			}
		}
	}

	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("sdk client not initialized: %w", err)
	}

	resp, err := client.DirName2CID(cleanPath)
	if err == nil {
		cid := string(resp.CategoryID)
		if cid != "" && cid != "0" {
			d.dirCache.Store(cleanPath, cid)
			return &models.File{ID: cid, IsDirFlag: 1, Name: filepath.Base(cleanPath)}, nil
		}
	}

	parentPath, fileName := filepath.Split(cleanPath)
	parentPath = strings.Trim(parentPath, "/")
	if fileName == "" {
		if err != nil {
			return nil, fmt.Errorf("DirName2CID failed: %w", err)
		}
		return nil, fmt.Errorf("file not found: %s", targetPath)
	}

	parentID := "0"
	if parentPath != "" {
		parentResp, parentErr := client.DirName2CID(parentPath)
		if parentErr != nil {
			return nil, fmt.Errorf("DirName2CID parent failed: %w", parentErr)
		}
		parentID = string(parentResp.CategoryID)
		if parentID == "" || parentID == "0" {
			return nil, fmt.Errorf("parent folder not found: %s", parentPath)
		}
	}

	files, listErr := d.ListFilesSearch(ctx, parentID, fileName)
	if listErr == nil {
		var fallback *models.File
		for i := range files {
			f := files[i]
			if f.Name != fileName {
				continue
			}
			if f.CID == parentID || (parentID == "0" && (f.CID == "" || f.CID == "0")) {
				f.Path = cleanPath
				return &f, nil
			}
			if fallback == nil && f.CID == "" {
				cp := f
				cp.Path = cleanPath
				fallback = &cp
			}
		}
		if fallback != nil {
			return fallback, nil
		}
	}
	// Search index can lag behind recent uploads or split punctuation-heavy filenames;
	// fall back to direct parent directory listing before reporting not found.
	dirFiles, dirErr := d.ListFiles(ctx, parentID)
	if dirErr != nil {
		if listErr != nil {
			return nil, fmt.Errorf("file lookup failed: %w", listErr)
		}
		return nil, fmt.Errorf("file lookup fallback failed: %w", dirErr)
	}
	for i := range dirFiles {
		f := dirFiles[i]
		if f.Name == fileName {
			f.Path = cleanPath
			return &f, nil
		}
	}
	return nil, fmt.Errorf("file not found: %s", targetPath)
}

func (d *Driver115) GetDownloadURL(ctx context.Context, pickCode string) (string, error) {
	return d.GetDownloadURLWithUA(ctx, pickCode, sdkdriver.UA115Disk)
}

func (d *Driver115) GetDownloadURLWithUA(ctx context.Context, pickCode string, ua string) (string, error) {
	// 按调用场景选通道：播放取链走高优先级，WithBackgroundPriority 标记的后台任务走低优先级。
	client, err := d.getSDKClientForDownload(ctx)
	if err != nil {
		return "", err
	}
	if ua == "" {
		ua = sdkdriver.UA115Disk
	}
	info, err := d.fetchDownloadInfo(ctx, pickCode, ua, sdkAndroidDownloadFetcher(client), sdkChromeDownloadFetcher(client))
	if err != nil {
		return "", err
	}
	if info.Url.Url == "" {
		return "", errors.New("empty download url")
	}
	return info.Url.Url, nil
}

func (d *Driver115) DownloadInfo(ctx context.Context, pickCode string) (*models.DownloadInfo, error) {
	return d.DownloadInfoWithUA(ctx, pickCode, sdkdriver.UA115Disk)
}

func (d *Driver115) DownloadInfoWithUA(ctx context.Context, pickCode string, ua string) (*models.DownloadInfo, error) {
	// 按调用场景选通道：播放取链走高优先级，WithBackgroundPriority 标记的后台任务走低优先级。
	client, err := d.getSDKClientForDownload(ctx)
	if err != nil {
		return nil, err
	}
	if ua == "" {
		ua = sdkdriver.UA115Disk
	}
	info, err := d.fetchDownloadInfo(ctx, pickCode, ua, sdkAndroidDownloadFetcher(client), sdkChromeDownloadFetcher(client))
	if err != nil {
		return nil, err
	}
	return &models.DownloadInfo{
		URL:      info.Url.Url,
		FileName: info.FileName,
		FileSize: int64(info.FileSize),
		PickCode: info.PickCode,
		Header:   info.Header,
	}, nil
}

func (d *Driver115) UploadFile(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	return d.uploadFile(ctx, dirID, localPath, true)
}

func (d *Driver115) UploadFileWithoutPickCode(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	return d.uploadFile(ctx, dirID, localPath, false)
}

func (d *Driver115) uploadFile(ctx context.Context, dirID, localPath string, resolvePickCode bool) (*models.UploadResult, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, fmt.Errorf("open file failed: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat file failed: %w", err)
	}

	result, err := d.uploadWithoutRapid(client, dirID, info.Name(), info.Size(), f, resolvePickCode)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %w", err)
	}
	return result, nil
}

func (d *Driver115) TryRapidUpload(ctx context.Context, dirID, localPath string) (*models.UploadResult, bool, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, false, err
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, false, fmt.Errorf("open file failed: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat file failed: %w", err)
	}

	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, false, fmt.Errorf("calculate sha1 failed: %w", err)
	}
	sha1Str := hex.EncodeToString(h.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false, fmt.Errorf("seek file failed: %w", err)
	}

	fastInfo, ok, err := d.tryRapidUpload(client, dirID, info.Name(), info.Size(), f)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	result := &models.UploadResult{
		Success:  true,
		Msg:      "rapid upload success",
		FileName: info.Name(),
		FileSize: info.Size(),
		Sha1:     sha1Str,
		IsRapid:  true,
	}
	if fastInfo != nil {
		result.PickCode = fastInfo.PickCode
		if fastInfo.FileID != 0 {
			result.FileID = strconv.Itoa(fastInfo.FileID)
		}
	}
	return result, true, nil
}

func (d *Driver115) tryRapidUpload(client *sdkdriver.Pan115Client, dirID, fileName string, fileSize int64, r io.ReadSeeker) (*sdkdriver.UploadInitResp, bool, error) {
	if ok, err := client.UploadAvailable(); err != nil || !ok {
		return nil, false, err
	}
	digest, err := client.GetDigestResult(r)
	if err != nil {
		return nil, false, err
	}
	fastInfo, err := client.RapidUpload(digest.Size, fileName, dirID, digest.PreID, digest.QuickID, r)
	if err != nil {
		return nil, false, err
	}
	if ok, err := fastInfo.Ok(); err != nil {
		return nil, false, err
	} else if ok {
		return fastInfo, true, nil
	}
	return fastInfo, false, nil
}

func (d *Driver115) uploadWithoutRapid(client *sdkdriver.Pan115Client, dirID, fileName string, fileSize int64, r io.ReadSeeker, resolvePickCode bool) (*models.UploadResult, error) {
	ok, err := client.UploadAvailable()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("115 upload unavailable")
	}
	digest, err := client.GetDigestResult(r)
	if err != nil {
		return nil, err
	}
	fastInfo, err := client.RapidUpload(digest.Size, fileName, dirID, digest.PreID, digest.QuickID, r)
	if err != nil {
		return nil, err
	}
	if ok, err := fastInfo.Ok(); err != nil {
		return nil, err
	} else if ok {
		result := &models.UploadResult{
			Success:  true,
			Msg:      "rapid upload success",
			FileName: fileName,
			FileSize: fileSize,
			PickCode: fastInfo.PickCode,
			Sha1:     digest.QuickID,
			IsRapid:  true,
		}
		if fastInfo.FileID != 0 {
			result.FileID = strconv.Itoa(fastInfo.FileID)
		}
		return result, nil
	}
	if _, err = r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	result := &models.UploadResult{
		Success:  true,
		Msg:      "upload success",
		FileName: fileName,
		FileSize: fileSize,
		Sha1:     digest.QuickID,
	}
	if !resolvePickCode {
		if err := client.UploadByOSSWithoutCheck(&fastInfo.UploadOSSParams, r); err != nil {
			return nil, err
		}
		return result, nil
	}
	uploaded, err := client.UploadByOSSResult(&fastInfo.UploadOSSParams, r, dirID, fileName)
	if err != nil {
		return nil, err
	}
	if uploaded != nil {
		result.FileID = uploaded.FileID
		result.PickCode = uploaded.PickCode
		result.Sha1 = uploaded.Sha1
		if uploaded.Name != "" {
			result.FileName = uploaded.Name
		}
	}
	return result, nil
}

func (d *Driver115) UploadReader(ctx context.Context, dirID, fileName string, fileSize int64, reader io.ReadSeeker) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	return client.RapidUploadOrByOSS(dirID, fileName, fileSize, reader)
}

func (d *Driver115) RapidUploadBySHA1(ctx context.Context, dirID, fileName string, fileSize int64, sha1Value string, rangeSignKey string, rangeSignValue string) (*models.File, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	sha1Value = strings.ToUpper(strings.TrimSpace(sha1Value))
	resp, err := client.RapidUploadBySHA1(fileSize, fileName, dirID, sha1Value, rangeSignKey, rangeSignValue)
	if err != nil {
		return nil, fmt.Errorf("rapid upload failed: %w", err)
	}
	ok, err := resp.Ok()
	if err != nil {
		return nil, fmt.Errorf("rapid upload unexpected response: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("rapid upload not accepted")
	}
	if resp.PickCode != "" {
		return &models.File{Name: fileName, Size: fileSize, PickCode: resp.PickCode, Sha1: sha1Value}, nil
	}
	return d.findFileInDirBySignature(ctx, dirID, fileName, fileSize, sha1Value)
}

func (d *Driver115) EnsureUploadAvailable(ctx context.Context) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	ok, err := client.UploadAvailable()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("upload unavailable")
	}
	return nil
}

func (d *Driver115) MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	dirID, err := client.Mkdir(parentID, dirName)
	if err != nil {
		return nil, fmt.Errorf("make dir failed: %w", err)
	}
	return &models.File{
		ID:        dirID,
		CID:       parentID,
		Name:      dirName,
		IsDirFlag: 1,
	}, nil
}

func (d *Driver115) Delete(ctx context.Context, fileIDs ...string) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	if err := client.Delete(fileIDs...); err != nil {
		return err
	}
	d.invalidateDirCache()
	return nil
}

func (d *Driver115) Move(ctx context.Context, dstDirID string, fileIDs ...string) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	if err := client.Move(dstDirID, fileIDs...); err != nil {
		return err
	}
	d.invalidateDirCache()
	return nil
}

func (d *Driver115) Copy(ctx context.Context, dstDirID string, fileIDs ...string) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	return client.Copy(dstDirID, fileIDs...)
}

func (d *Driver115) Rename(ctx context.Context, fileID, newName string) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	if err := client.Rename(fileID, newName); err != nil {
		return err
	}
	d.invalidateDirCache()
	return nil
}

func (d *Driver115) BatchRename(ctx context.Context, files map[string]string) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	if err := client.BatchRename(files); err != nil {
		return err
	}
	d.invalidateDirCache()
	return nil
}

func (d *Driver115) Search(ctx context.Context, keyword string, dirID string) ([]models.File, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}

	opts := &sdkdriver.SearchOption{
		SearchValue: keyword,
		Limit:       1150,
		Asc:         1,
	}
	if dirID != "" && dirID != "0" {
		opts.Cid = dirID
	}

	searchResult, err := client.Search(opts)
	if err != nil {
		return nil, fmt.Errorf("search failed: %w", err)
	}

	result := make([]models.File, 0, len(searchResult.Files))
	for _, f := range searchResult.Files {
		result = append(result, sdkFileToModel(f))
	}
	return result, nil
}

func (d *Driver115) GetFileByPickCode(ctx context.Context, pickCode string) (*models.File, error) {
	if fileID := pickCodeToIDString(pickCode); fileID != "" {
		file, err := d.GetFileInfo(ctx, fileID)
		if err == nil && file != nil {
			if file.PickCode == "" {
				file.PickCode = pickCode
			}
			return file, nil
		}
	}

	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	searchResult, err := client.Search(&sdkdriver.SearchOption{
		PickCode: pickCode,
		Limit:    1,
		Asc:      1,
	})
	if err != nil {
		return nil, fmt.Errorf("search by pickcode failed: %w", err)
	}
	if searchResult == nil || len(searchResult.Files) == 0 {
		return nil, fmt.Errorf("file not found by pickcode")
	}
	file := sdkFileToModel(searchResult.Files[0])
	return &file, nil
}

func (d *Driver115) findFileInDirBySignature(ctx context.Context, dirID, fileName string, fileSize int64, sha1Value string) (*models.File, error) {
	files, err := d.ListFiles(ctx, dirID)
	if err != nil {
		return nil, err
	}
	for i := range files {
		f := &files[i]
		if same115File(f, fileName, fileSize, sha1Value) {
			return f, nil
		}
	}
	return nil, fmt.Errorf("rapid uploaded file not found: %s", fileName)
}

func same115File(f *models.File, fileName string, fileSize int64, sha1Value string) bool {
	if f == nil || f.IsDirFlag == 1 {
		return false
	}
	if sha1Value != "" && f.Sha1 != "" && strings.EqualFold(f.Sha1, sha1Value) {
		return true
	}
	return f.Name == fileName && (fileSize <= 0 || f.Size == fileSize)
}

func (d *Driver115) Stat(ctx context.Context, fileID string) (*sdkdriver.FileStatInfo, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	return client.Stat(fileID)
}

func (d *Driver115) GetSpaceInfo(ctx context.Context) (*SpaceInfoResponse, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("sdk client not initialized: %w", err)
	}
	infoData, err := client.GetInfo()
	if err != nil {
		return nil, fmt.Errorf("get space info failed: %w", err)
	}
	return &SpaceInfoResponse{
		TotalSize: int64(infoData.SpaceInfo.AllTotal.Size),
		UsedSize:  int64(infoData.SpaceInfo.AllUse.Size),
	}, nil
}

func (d *Driver115) InitClients(cookie string) {
	d.mu.Lock()
	d.cookie = cookie
	proxy := d.proxy
	accountName := d.accountName
	d.mu.Unlock()

	var cr sdkdriver.Credential
	if err := cr.FromCookie(cookie); err != nil {
		log.Warnf("InitClients: FromCookie failed: %v", err)
		return
	}

	opts := []sdkdriver.Option{
		sdkdriver.WithClient(sdkHTTPClient(proxy)),
		sdkdriver.UA(sdkdriver.UA115Disk),
	}
	cli := sdkdriver.New(opts...).ImportCredential(&cr)

	cookieMap := parseCookieString(cookie)
	if len(cookieMap) > 0 {
		cli.ImportCookies(cookieMap, sdkdriver.CookieDomain115)
	}

	cli.Client.SetHeader("Referer", "https://115.com/")

	attachRestyMiddleware(cli, accountName)

	// 成功更换凭据后重置 Android 取链熔断：旧 cookie 造成的失败（失效/风控等）不应继续影响新凭据。
	d.androidHealth.reset()

	appVer := fetchLatestAppVerForClient(cli)

	d.mu.Lock()
	oldCli := d.client
	d.client = cli
	d.userID = cr.UID
	d.appVer = appVer
	d.mu.Unlock()
	if oldCli != nil && oldCli != cli {
		closeSDKClientIdle(oldCli)
	}
}

// sdkHTTPClient 是 115 SDK 共用的 HTTP client：
// 连接池按 host 复用（MaxIdleConnsPerHost=16），避免每次取链都重新做一次 TLS 握手。
// 不设整体超时——上传/下载由调用方的 ctx 控制时长，这里只调连接池参数。
func sdkHTTPClient(proxyURL string) *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	var tuned *http.Transport
	if ok {
		tuned = transport.Clone()
	} else {
		tuned = &http.Transport{}
	}
	tuned.MaxIdleConns = 128
	tuned.MaxIdleConnsPerHost = 16
	tuned.IdleConnTimeout = 90 * time.Second
	tuned.ForceAttemptHTTP2 = true
	if proxyURL != "" {
		if parsed, err := neturl.Parse(proxyURL); err == nil {
			tuned.Proxy = http.ProxyURL(parsed)
		}
	}
	return &http.Client{Transport: tuned}
}

func parseCookieString(cookie string) map[string]string {
	result := make(map[string]string)
	items := strings.Split(cookie, ";")
	for _, item := range items {
		parts := strings.SplitN(strings.TrimSpace(item), "=", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			value := strings.TrimSpace(parts[1])
			if key != "" && value != "" {
				result[key] = value
			}
		}
	}
	return result
}

func (d *Driver115) SignIn(ctx context.Context) (*PointsSignResponse, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("sdk client not initialized: %w", err)
	}

	if err := client.CookieCheck(); err != nil {
		log.Warnf("SignIn: CookieCheck warning [%s]: %v, will try sign in anyway", d.accountName, err)
	}

	data, err := client.SignIn()
	if err != nil {
		return &PointsSignResponse{
			Success: false,
			Points:  0,
			Msg:     fmt.Sprintf("签到失败: %v", err),
		}, nil
	}

	if data.IsSign == 1 {
		return &PointsSignResponse{
			Success: true,
			Points:  int(data.Points),
			Msg:     "今日已签到",
		}, nil
	}

	return &PointsSignResponse{
		Success: true,
		Points:  int(data.Points),
		Msg:     fmt.Sprintf("签到成功，获得%d枫叶", int(data.Points)),
	}, nil
}

func (d *Driver115) GetAllFilesWithChannel(ctx context.Context, dirID string) (<-chan models.File, error) {
	ch := make(chan models.File, 100)
	go func() {
		defer close(ch)
		files, err := d.ListFiles(ctx, dirID)
		if err != nil {
			log.Errorf("list files channel error: %v", err)
			return
		}
		for _, f := range files {
			select {
			case ch <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (d *Driver115) OfflineDownloadURLs(ctx context.Context, urls []string, dirID string) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	_, err = client.AddOfflineTaskURIs(urls, dirID)
	return err
}

func (d *Driver115) ListOfflineTasks(ctx context.Context, page int64) (*sdkdriver.OfflineTaskResp, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}
	result, err := client.ListOfflineTask(page)
	return &result, err
}

func (d *Driver115) DeleteOfflineTasks(ctx context.Context, hashes []string, deleteFiles bool) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	return client.DeleteOfflineTasks(hashes, deleteFiles)
}

func (d *Driver115) ClearOfflineTasks(ctx context.Context, clearFlag int64) error {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return err
	}
	return client.ClearOfflineTasks(clearFlag)
}

func (d *Driver115) QRCodeStart() (*sdkdriver.QRCodeSession, error) {
	return sdkdriver.Default().QRCodeStart()
}

func (d *Driver115) QRCodeStatus(session *sdkdriver.QRCodeSession) (*sdkdriver.QRCodeStatus, error) {
	return sdkdriver.Default().QRCodeStatus(session)
}

func (d *Driver115) QRCodeLogin(session *sdkdriver.QRCodeSession) (*sdkdriver.Credential, error) {
	return sdkdriver.Default().QRCodeLogin(session)
}

func (d *Driver115) QRCodeLoginWithApp(session *sdkdriver.QRCodeSession, app sdkdriver.LoginApp) (*sdkdriver.Credential, error) {
	return sdkdriver.Default().QRCodeLoginWithApp(session, app)
}

func (d *Driver115) DownloadByShareCode(shareCode, receiveCode, fileID string) (*sdkdriver.SharedDownloadInfo, error) {
	client, err := d.getSDKClientBG()
	if err != nil {
		return nil, err
	}
	return client.DownloadByShareCode(shareCode, receiveCode, fileID)
}

func (d *Driver115) ShareSend(_ context.Context, fileIDs ...string) (*sdkdriver.ShareSendInfo, error) {
	client, err := d.getSDKClientBG()
	if err != nil {
		return nil, err
	}
	return client.ShareSend(d.userID, fileIDs...)
}

func (d *Driver115) ShareReceive(_ context.Context, shareCode, receiveCode, dstDirID string, fileIDs ...string) (*sdkdriver.ShareReceiveResp, error) {
	client, err := d.getSDKClientBG()
	if err != nil {
		return nil, err
	}
	return client.ShareReceive(shareCode, receiveCode, dstDirID, fileIDs...)
}

func (d *Driver115) GetShareSnap(shareCode, receiveCode, dirID string, queries ...sdkdriver.Query) (*sdkdriver.ShareSnapResp, error) {
	client, err := d.getSDKClientBG()
	if err != nil {
		return nil, err
	}
	return client.GetShareSnap(shareCode, receiveCode, dirID, queries...)
}

func (d *Driver115) ListAllFiles(ctx context.Context, dirID string) ([]models.File, error) {
	return d.ListFiles(ctx, dirID)
}

func NewID() string {
	return xid.New().String()
}

var _ json.Marshaler = (*Driver115)(nil)
var _ json.Unmarshaler = (*Driver115)(nil)

func (d *Driver115) MarshalJSON() ([]byte, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return json.Marshal(map[string]string{
		"cookie":    d.cookie,
		"user_id":   d.userID,
		"user_name": d.userName,
		"app_ver":   d.appVer,
	})
}

func (d *Driver115) UnmarshalJSON(data []byte) error {
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cookie = m["cookie"]
	d.userID = m["user_id"]
	d.userName = m["user_name"]
	d.appVer = m["app_ver"]
	return nil
}

func (d *Driver115) FromJSON(data []byte) error {
	return d.UnmarshalJSON(data)
}

func (d *Driver115) ToJSON() []byte {
	b, _ := d.MarshalJSON()
	return b
}
