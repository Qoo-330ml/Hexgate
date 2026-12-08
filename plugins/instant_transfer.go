package plugins

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"go.uber.org/zap"
)

type Cloud115Adapter interface {
	GetFileInfo(ctx context.Context, accountName, path string) (*models.File, error)
	EnsureDir(ctx context.Context, accountName, dirPath string) (*models.File, error)
	InstantTransferToAccount(ctx context.Context, opts InstantTransferOptions) (*models.File, error)
	GetDownloadInfo(ctx context.Context, accountName, pathOrPickCode, userAgent string) (*models.DownloadInfo, error)
}

type cloud115AccountLookup interface {
	GetAccountFileInfo(ctx context.Context, accountName, path string) (*models.File, error)
}

type InstantTransferOptions struct {
	SourceAccount     string
	TargetAccount     string
	SourcePath        string
	SourcePickCode    string
	TargetDir         string
	TargetDirID       string
	Filename          string
	Size              int64
	Sha1              string
	RangeSignKey      string
	RangeSignValue    string
	SkipExistingCheck bool
	ReusePolicy       string
}

type instantRedirectCacheEntry struct {
	downloadURL   string
	header        http.Header
	expireAt      time.Time
	targetPath    string
	targetAccount string
	pickCode      string
	fileName      string
}

type instantSourceCacheEntry struct {
	file     *models.File
	expireAt time.Time
}

type instantSourceDownloadCacheEntry struct {
	info     *models.DownloadInfo
	expireAt time.Time
}

type instantTransferSystemLogKey struct{}
type instantTransferLogModeKey struct{}
type instantTransferLogDedupeKey struct{}

type instantTransferResult struct {
	entry       *driverEntry
	targetURL   string
	header      http.Header
	trace       string
	fileName    string
	accountName string
}

type redir302Cloud115Adapter struct {
	drivers map[string]*driverEntry
	guests  map[string]*guestEntry
	redir   *Redir302
}

func newRedir302Cloud115Adapter(r *Redir302) *redir302Cloud115Adapter {
	a := &redir302Cloud115Adapter{
		drivers: make(map[string]*driverEntry),
		guests:  make(map[string]*guestEntry),
		redir:   r,
	}
	for _, e := range r.driverEntries {
		if e != nil && e.name != "" {
			a.drivers[e.name] = e
		}
	}
	for _, g := range r.guestEntries {
		if g != nil && g.name != "" {
			a.guests[g.name] = g
		}
	}
	for _, g := range r.embyUserGuests {
		if g != nil && g.name != "" {
			a.guests[g.name] = g
		}
	}
	return a
}

func (a *redir302Cloud115Adapter) GetFileInfo(ctx context.Context, accountName, path string) (*models.File, error) {
	entry := a.drivers[accountName]
	var file *models.File
	var err error
	if entry != nil && entry.dualDriver != nil {
		if pickCode, ok := embyPickCodeFromCacheValue(path); ok {
			file, err = entry.dualDriver.GetFileByPickCode(ctx, pickCode)
		} else {
			file, err = entry.dualDriver.GetFileByPath(ctx, path)
		}
	} else {
		guest := a.guests[accountName]
		if guest == nil || guest.driver == nil {
			return nil, fmt.Errorf("source account not found: %s", accountName)
		}
		if pickCode, ok := embyPickCodeFromCacheValue(path); ok {
			file, err = guest.driver.GetFileByPickCode(ctx, pickCode)
		} else {
			file, err = guest.driver.GetFileByPathFresh(ctx, path)
		}
	}
	if err != nil {
		return nil, err
	}
	if file != nil {
		file.Path = clean115Path(path)
	}
	return file, nil
}

func (a *redir302Cloud115Adapter) GetAccountFileInfo(ctx context.Context, accountName, path string) (*models.File, error) {
	return a.GetFileInfo(ctx, accountName, path)
}

func (a *redir302Cloud115Adapter) EnsureDir(ctx context.Context, accountName, dirPath string) (*models.File, error) {
	guest := a.guests[accountName]
	if guest == nil || guest.driver == nil {
		return nil, fmt.Errorf("target account not found: %s", accountName)
	}
	dirID, err := a.redir.getOrCreateGuestDir(ctx, guest, dirPath, true)
	if err != nil {
		return nil, err
	}
	if dirID == "" || dirID == "0" {
		return nil, fmt.Errorf("instant transfer target directory must not be root")
	}
	return &models.File{
		ID:        dirID,
		Name:      filepath.Base(clean115Path(dirPath)),
		Path:      clean115Path(dirPath),
		IsDirFlag: 1,
	}, nil
}

func (a *redir302Cloud115Adapter) InstantTransferToAccount(ctx context.Context, opts InstantTransferOptions) (*models.File, error) {
	guest := a.guests[opts.TargetAccount]
	if guest == nil || guest.driver == nil {
		return nil, fmt.Errorf("target account not found: %s", opts.TargetAccount)
	}
	targetDirID := opts.TargetDirID
	if targetDirID == "" {
		targetDir, err := a.EnsureDir(ctx, opts.TargetAccount, opts.TargetDir)
		if err != nil {
			return nil, err
		}
		targetDirID = targetDir.ID
	}
	targetPath := clean115Path(filepath.Join(opts.TargetDir, opts.Filename))
	if !opts.SkipExistingCheck {
		if existing, err := guest.driver.GetFileByPathFresh(ctx, targetPath); err == nil && existing != nil && fileMatchesInstant(existing, opts.Filename, opts.Size, opts.Sha1) {
			return existing, nil
		}
	}
	if opts.SkipExistingCheck {
		a.redir.logInstantTransferStepContext(ctx, "快速秒传跳过目标文件检查", opts.SourcePath, opts.SourceAccount, opts.TargetAccount, targetPath)
	}
	created, err := guest.driver.RapidUploadBySHA1(ctx, targetDirID, opts.Filename, opts.Size, opts.Sha1, opts.RangeSignKey, opts.RangeSignValue)
	if err != nil && opts.SkipExistingCheck {
		if existing, lookupErr := guest.driver.GetFileByPathFresh(ctx, targetPath); lookupErr == nil && existing != nil && fileMatchesInstant(existing, opts.Filename, opts.Size, opts.Sha1) {
			return existing, nil
		}
	}
	if err != nil {
		var rangeErr *sdkdriver.RapidUploadRangeRequiredError
		if !errors.As(err, &rangeErr) || rangeErr.SignKey == "" || rangeErr.SignCheck == "" {
			return nil, err
		}
		a.redir.logInstantTransferStepContext(ctx, "秒传需要range校验", opts.SourcePath, opts.SourceAccount, opts.TargetAccount, rangeErr.SignCheck)
		signVal, signErr := a.sourceRangeSHA1(ctx, opts.SourceAccount, opts.SourcePath, opts.SourcePickCode, rangeErr.SignCheck)
		if signErr != nil {
			return nil, fmt.Errorf("calculate range signature failed: %w", signErr)
		}
		created, err = guest.driver.RapidUploadBySHA1(ctx, targetDirID, opts.Filename, opts.Size, opts.Sha1, rangeErr.SignKey, signVal)
		if err != nil && opts.SkipExistingCheck {
			if existing, lookupErr := guest.driver.GetFileByPathFresh(ctx, targetPath); lookupErr == nil && existing != nil && fileMatchesInstant(existing, opts.Filename, opts.Size, opts.Sha1) {
				return existing, nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if created == nil {
		return nil, fmt.Errorf("instant transfer returned empty file")
	}
	if created.PickCode == "" {
		if refreshed, err := guest.driver.GetFileByPathFresh(ctx, targetPath); err == nil && refreshed != nil {
			created = refreshed
		}
	}
	created.Path = targetPath
	return created, nil
}

func (a *redir302Cloud115Adapter) prewarmUploadInfo(ctx context.Context, accountName string) error {
	guest := a.guests[accountName]
	if guest == nil || guest.driver == nil {
		return fmt.Errorf("target account not found: %s", accountName)
	}
	return guest.driver.EnsureUploadAvailable(ctx)
}

func (a *redir302Cloud115Adapter) sourceRangeSHA1(ctx context.Context, accountName, sourcePath, sourcePickCode, rangeSpec string) (string, error) {
	entry := a.drivers[accountName]
	pickCode := strings.TrimSpace(sourcePickCode)
	if pickCode == "" {
		sourceFile, err := a.GetFileInfo(ctx, accountName, sourcePath)
		if err != nil {
			return "", err
		}
		if sourceFile != nil {
			pickCode = sourceFile.PickCode
		}
	}
	if pickCode == "" {
		return "", fmt.Errorf("source file pickCode empty")
	}
	var dlInfo *models.DownloadInfo
	var client *http.Client
	var err error
	if entry != nil && entry.dualDriver != nil {
		dlInfo, err = a.redir.getInstantSourceDownloadInfo(ctx, entry, pickCode)
		client = entry.dualDriver.CDNClient()
	} else if guest := a.guests[accountName]; guest != nil && guest.driver != nil {
		dlInfo, err = guest.driver.DownloadInfoWithUA(ctx, pickCode, sdkdriver.UA115Disk)
		client = guest.cdnClient
	} else {
		return "", fmt.Errorf("source account not found: %s", accountName)
	}
	if err != nil {
		return "", err
	}
	if dlInfo == nil || dlInfo.URL == "" {
		return "", fmt.Errorf("source download url empty")
	}
	return sha1RangeFromDownloadURL(ctx, client, dlInfo.URL, dlInfo.Header, rangeSpec)
}

func sha1RangeFromDownloadURL(ctx context.Context, client *http.Client, downloadURL string, dlHeader http.Header, rangeSpec string) (string, error) {
	var start, end int64
	if _, err := fmt.Sscanf(rangeSpec, "%d-%d", &start, &end); err != nil {
		return "", fmt.Errorf("invalid range spec: %w", err)
	}
	if start < 0 || end < start {
		return "", fmt.Errorf("invalid range spec")
	}
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", err
	}
	if dlHeader != nil {
		if ua := dlHeader.Get("User-Agent"); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		if cookieVal := dlHeader.Get("Cookie"); cookieVal != "" {
			req.Header.Set("Cookie", cookieVal)
		}
		if referer := dlHeader.Get("Referer"); referer != "" {
			req.Header.Set("Referer", referer)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", sdkdriver.UA115Disk)
	}
	if req.Header.Get("Referer") == "" {
		req.Header.Set("Referer", "https://115.com/")
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("range request status %d", resp.StatusCode)
	}
	h := sha1.New()
	if _, err = io.CopyN(h, resp.Body, end-start+1); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))), nil
}

func (a *redir302Cloud115Adapter) GetDownloadInfo(ctx context.Context, accountName, pathOrPickCode, userAgent string) (*models.DownloadInfo, error) {
	guest := a.guests[accountName]
	if guest == nil || guest.driver == nil {
		return nil, fmt.Errorf("target account not found: %s", accountName)
	}
	pickCode := pathOrPickCode
	if !looksLikePickCode(pathOrPickCode) {
		file, err := guest.driver.GetFileByPathFresh(ctx, pathOrPickCode)
		if err != nil {
			return nil, err
		}
		pickCode = file.PickCode
	}
	if pickCode == "" {
		return nil, fmt.Errorf("target file pickCode empty")
	}
	return guest.driver.DownloadInfoWithUA(ctx, pickCode, userAgent)
}

func (r *Redir302) getRedirectUrlByInstantTransfer(ctx context.Context, sourceAccount string, targetAccounts []*guestEntry, sourcePath, filename, userAgent string, forceRefresh ...bool) (*instantTransferResult, error) {
	return r.getRedirectUrlByInstantTransferWithAdapter(ctx, newRedir302Cloud115Adapter(r), sourceAccount, targetAccounts, sourcePath, filename, userAgent, forceRefresh...)
}

func (r *Redir302) getRedirectUrlByInstantTransferWithAdapter(ctx context.Context, adapter Cloud115Adapter, sourceAccount string, targetAccounts []*guestEntry, sourcePath, filename, userAgent string, forceRefresh ...bool) (*instantTransferResult, error) {
	if adapter == nil {
		return nil, fmt.Errorf("instant transfer adapter is nil")
	}
	if sourceAccount == "" {
		return nil, fmt.Errorf("source account is empty")
	}
	if len(targetAccounts) == 0 {
		return nil, fmt.Errorf("no target guest account configured")
	}

	sourceFile, err := r.getInstantSourceFileInfo(ctx, adapter, sourceAccount, sourcePath)
	if err != nil {
		return nil, fmt.Errorf("get source file info failed: %w", err)
	}
	if sourceFile == nil || sourceFile.Size <= 0 || strings.TrimSpace(sourceFile.Sha1) == "" {
		return nil, fmt.Errorf("source file metadata incomplete")
	}
	if filename == "" {
		filename = sourceFile.Name
	}
	if filename == "" {
		return nil, fmt.Errorf("source file filename empty")
	}
	r.logInstantTransferStepContext(ctx, "源账号获取文件信息成功", sourcePath, sourceAccount, "", fmt.Sprintf("name=%s size=%d sha1=%s", sourceFile.Name, sourceFile.Size, maskLogValue(sourceFile.Sha1)))

	ordered := orderedGuestEntries(targetAccounts)
	force := len(forceRefresh) > 0 && forceRefresh[0]
	r.logInstantTransferStepContext(ctx, "候选小号列表", sourcePath, sourceAccount, "", guestNames(ordered))

	var failures []string
	for i, guest := range ordered {
		if guest == nil || guest.name == "" {
			continue
		}
		cacheKey := instantRedirectCacheKey(sourcePath, sourceFile.Size, sourceFile.Sha1, guest.name)
		if cached, ok := r.getInstantRedirectCache(cacheKey); ok {
			if !force && time.Now().Before(cached.expireAt) && cached.downloadURL != "" {
				r.logInstantTransferStepContext(ctx, "使用缓存的重定向URL", sourcePath, sourceAccount, guest.name, fmt.Sprintf("target=%s", cached.targetPath))
				return &instantTransferResult{targetURL: cached.downloadURL, header: cached.header, trace: "instant cache hit", fileName: cached.fileName, accountName: guest.name}, nil
			}
			if cached.pickCode != "" || cached.targetPath != "" {
				r.logInstantTransferStepContext(ctx, "缓存URL过期，复用小号文件取链", sourcePath, sourceAccount, guest.name, fmt.Sprintf("target=%s", cached.targetPath))
				dlInfo, err := adapter.GetDownloadInfo(ctx, guest.name, firstNonEmptyString(cached.pickCode, cached.targetPath), userAgent)
				if err == nil && dlInfo != nil && dlInfo.URL != "" {
					unchanged := force && cached.downloadURL != "" && dlInfo.URL == cached.downloadURL
					if unchanged && i < len(ordered)-1 {
						r.logInstantTransferStepContext(ctx, "强刷返回相同URL，尝试下一个小号", sourcePath, sourceAccount, guest.name, "")
						continue
					}
					r.storeInstantRedirectCache(cacheKey, sourcePath, sourceFile, guest.name, cached.targetPath, cached.pickCode, dlInfo)
					trace := "instant file cache hit"
					if force {
						trace = "instant refresh ok"
						if unchanged {
							trace = "instant refresh unchanged"
						}
					}
					return &instantTransferResult{targetURL: dlInfo.URL, header: dlInfo.Header, trace: trace, fileName: firstNonEmptyString(dlInfo.FileName, filename), accountName: guest.name}, nil
				}
				failures = append(failures, fmt.Sprintf("%s cached download: %v", guest.name, err))
				r.logInstantTransferStepContext(ctx, "小号缓存取链失败，尝试秒传", sourcePath, sourceAccount, guest.name, fmt.Sprint(err))
			}
		}

		targetDir, targetPath := r.instantTransferTargetPath(sourcePath, filename)
		lookup, canLookupAccounts := adapter.(cloud115AccountLookup)
		if canLookupAccounts {
			if existing, lookupErr := lookup.GetAccountFileInfo(ctx, guest.name, targetPath); lookupErr == nil && fileMatchesInstant(existing, filename, sourceFile.Size, sourceFile.Sha1) {
				dlInfo, dlErr := adapter.GetDownloadInfo(ctx, guest.name, existing.PickCode, userAgent)
				if dlErr == nil && dlInfo != nil && dlInfo.URL != "" {
					r.saveGuestFileToDB(guest.name, targetDir, targetPath, existing)
					r.storeInstantRedirectCache(cacheKey, sourcePath, sourceFile, guest.name, targetPath, existing.PickCode, dlInfo)
					return &instantTransferResult{targetURL: dlInfo.URL, header: dlInfo.Header, trace: "target file hit", fileName: firstNonEmptyString(dlInfo.FileName, filename), accountName: guest.name}, nil
				}
			}
		}

		effectiveSourceAccount := sourceAccount
		effectiveSourcePath := sourcePath
		effectiveSourceFile := sourceFile
		if canLookupAccounts {
			if poolSource, poolFile := r.findPublicPoolSource(ctx, lookup, guest.name, targetPath, sourceFile); poolSource != "" {
				effectiveSourceAccount = poolSource
				effectiveSourcePath = targetPath
				effectiveSourceFile = poolFile
			}
		}

		result, err, _ := r.instantTransferGroup.Do(cacheKey, func() (any, error) {
			return r.instantTransferOnce(ctx, adapter, effectiveSourceAccount, guest.name, effectiveSourcePath, sourcePath, filename, effectiveSourceFile, userAgent)
		})
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", guest.name, err))
			r.logInstantTransferStepContext(ctx, "某个小号失败，尝试下一个", sourcePath, sourceAccount, guest.name, err.Error())
			continue
		}
		if res, _ := result.(*instantTransferResult); res != nil && res.targetURL != "" {
			return res, nil
		}
		failures = append(failures, guest.name+": empty result")
	}

	return nil, fmt.Errorf("all target accounts failed: %s", strings.Join(failures, "; "))
}

func (r *Redir302) instantTransferOnce(ctx context.Context, adapter Cloud115Adapter, sourceAccount, targetAccount, sourcePath, originalSourcePath, filename string, sourceFile *models.File, userAgent string) (*instantTransferResult, error) {
	targetDir, targetPath := r.instantTransferTargetPath(originalSourcePath, filename)
	r.logInstantTransferStepContext(ctx, "准备目标目录", sourcePath, sourceAccount, targetAccount, targetDir)
	dir, err := adapter.EnsureDir(ctx, targetAccount, targetDir)
	if err != nil {
		return nil, fmt.Errorf("ensure target dir failed: %w", err)
	}
	r.logInstantTransferStepContext(ctx, "目标目录可用", sourcePath, sourceAccount, targetAccount, fmt.Sprintf("dir=%s id=%s", targetDir, dir.ID))

	r.logInstantTransferStepContext(ctx, "秒传开始", sourcePath, sourceAccount, targetAccount, fmt.Sprintf("%s/%s", targetDir, filename))
	targetFile, err := adapter.InstantTransferToAccount(ctx, InstantTransferOptions{
		SourceAccount:     sourceAccount,
		TargetAccount:     targetAccount,
		SourcePath:        sourcePath,
		SourcePickCode:    sourceFile.PickCode,
		TargetDir:         targetDir,
		TargetDirID:       dir.ID,
		Filename:          filename,
		Size:              sourceFile.Size,
		Sha1:              sourceFile.Sha1,
		SkipExistingCheck: true,
		ReusePolicy:       "same_name_size_sha1",
	})
	if err != nil {
		return nil, fmt.Errorf("instant transfer failed: %w", err)
	}
	if targetFile == nil || targetFile.PickCode == "" {
		return nil, fmt.Errorf("instant transfer target pickCode empty")
	}
	r.logInstantTransferStepContext(ctx, "秒传成功", sourcePath, sourceAccount, targetAccount, fmt.Sprintf("%s -> %s", sourcePath, targetPath))
	r.saveGuestFileToDB(targetAccount, targetDir, targetPath, targetFile)

	dlInfo, err := adapter.GetDownloadInfo(ctx, targetAccount, targetFile.PickCode, userAgent)
	if err != nil {
		return nil, fmt.Errorf("get target download url failed: %w", err)
	}
	if dlInfo == nil || dlInfo.URL == "" {
		return nil, fmt.Errorf("target download url empty")
	}
	r.logInstantTransferStepContext(ctx, "获取小号下载链接成功", sourcePath, sourceAccount, targetAccount, "download_info_ready")
	cacheKey := instantRedirectCacheKey(sourcePath, sourceFile.Size, sourceFile.Sha1, targetAccount)
	r.storeInstantRedirectCache(cacheKey, sourcePath, sourceFile, targetAccount, targetPath, targetFile.PickCode, dlInfo)
	return &instantTransferResult{targetURL: dlInfo.URL, header: dlInfo.Header, trace: "ok instant transfer", fileName: firstNonEmptyString(dlInfo.FileName, filename), accountName: targetAccount}, nil
}

func (r *Redir302) instantTransferTargetPath(sourcePath, filename string) (string, string) {
	targetRoot := clean115Path(r.InstantTransferDir)
	if targetRoot == "" || targetRoot == "." {
		targetRoot = "Hexgate"
	}
	cleanSource := clean115Path(sourcePath)
	if _, ok := embyPickCodeFromCacheValue(sourcePath); ok || cleanSource == "" {
		targetDir := targetRoot
		return targetDir, clean115Path(filepath.Join(targetDir, filename))
	}
	targetPath := clean115Path(filepath.Join(targetRoot, cleanSource))
	if filename != "" && filepath.Base(targetPath) != filename {
		targetPath = clean115Path(filepath.Join(filepath.Dir(targetPath), filename))
	}
	return clean115Path(filepath.Dir(targetPath)), targetPath
}

func (r *Redir302) findPublicPoolSource(ctx context.Context, lookup cloud115AccountLookup, targetAccount, targetPath string, expected *models.File) (string, *models.File) {
	var selected *guestEntry
	var selectedFile *models.File
	var selectedAt time.Time
	for _, guest := range r.guestEntries {
		if guest == nil || guest.name == "" || guest.name == targetAccount {
			continue
		}
		file, err := lookup.GetAccountFileInfo(ctx, guest.name, targetPath)
		if err == nil && fileMatchesInstant(file, expected.Name, expected.Size, expected.Sha1) {
			r.guestUseMu.Lock()
			usedAt := r.guestLastUsed[guest.name]
			r.guestUseMu.Unlock()
			if selected == nil || usedAt.Before(selectedAt) {
				selected = guest
				selectedFile = file
				selectedAt = usedAt
			}
		}
	}
	if selected == nil {
		return "", nil
	}
	return selected.name, selectedFile
}

func (r *Redir302) saveGuestFileToDB(accountName, parentPath, targetPath string, file *models.File) {
	if r.store == nil || r.store.RemoteFiles == nil || file == nil {
		return
	}
	record := database.RemoteFileCache{
		DriverName: accountName,
		ParentPath: clean115Path(parentPath),
		Path:       clean115Path(targetPath),
		FileID:     file.ID,
		ParentID:   file.CID,
		Name:       file.Name,
		IsDir:      file.IsDirFlag == 1,
		Size:       file.Size,
		ModifiedAt: file.ModTime,
		PickCode:   file.PickCode,
		SHA1:       strings.ToUpper(strings.TrimSpace(file.Sha1)),
	}
	if err := r.store.RemoteFiles.Upsert(r.store.DB, record); err != nil && r.logger != nil {
		r.logger.Warn("failed to save guest file to DB", zap.String("account", accountName), zap.String("path", targetPath), zap.Error(err))
	}
}

func (r *Redir302) getInstantRedirectCache(cacheKey string) (*instantRedirectCacheEntry, bool) {
	if cached, ok := r.instantRedirectCache.Load(cacheKey); ok {
		entry, _ := cached.(*instantRedirectCacheEntry)
		if entry != nil {
			return entry, true
		}
	}
	return nil, false
}

func (r *Redir302) getInstantSourceFileInfo(ctx context.Context, adapter Cloud115Adapter, sourceAccount, sourcePath string) (*models.File, error) {
	cacheKey := instantSourceCacheKey(sourceAccount, sourcePath)
	if cached, ok := r.instantSourceCache.Load(cacheKey); ok {
		entry, _ := cached.(*instantSourceCacheEntry)
		if entry != nil && entry.file != nil && time.Now().Before(entry.expireAt) {
			cp := *entry.file
			r.logInstantTransferStepContext(ctx, "使用缓存的源文件信息", sourcePath, sourceAccount, "", fmt.Sprintf("name=%s size=%d sha1=%s", cp.Name, cp.Size, maskLogValue(cp.Sha1)))
			return &cp, nil
		}
	}
	file, err := adapter.GetFileInfo(ctx, sourceAccount, sourcePath)
	if err != nil {
		return nil, err
	}
	if file != nil {
		cp := *file
		r.instantSourceCache.Store(cacheKey, &instantSourceCacheEntry{
			file:     &cp,
			expireAt: time.Now().Add(time.Duration(r.instantCacheTTLSeconds()) * time.Second),
		})
	}
	return file, nil
}

func (r *Redir302) getInstantSourceDownloadInfo(ctx context.Context, entry *driverEntry, pickCode string) (*models.DownloadInfo, error) {
	if entry == nil || entry.dualDriver == nil || pickCode == "" {
		return nil, fmt.Errorf("source download info unavailable")
	}
	cacheKey := entry.name + "|" + pickCode
	if cached, ok := r.instantSourceDLCache.Load(cacheKey); ok {
		item, _ := cached.(*instantSourceDownloadCacheEntry)
		if item != nil && item.info != nil && item.info.URL != "" && time.Now().Before(item.expireAt) {
			cp := cloneDownloadInfo(item.info)
			return cp, nil
		}
	}
	info, err := entry.dualDriver.DownloadInfoWithUA(ctx, pickCode, sdkdriver.UA115Disk)
	if err != nil {
		return nil, err
	}
	if info != nil && info.URL != "" {
		// 这是秒传源文件的取链缓存：沿用较短的固定上限，但链接临近过期时按 t= 缩短，
		// 避免缓存一条即将失效的直链。
		now := time.Now()
		ttl := r.downloadCacheTTL(info.URL, now)
		if limit := time.Duration(minInt(r.instantCacheTTLSeconds(), 300)) * time.Second; ttl > limit {
			ttl = limit
		}
		r.instantSourceDLCache.Store(cacheKey, &instantSourceDownloadCacheEntry{
			info:     cloneDownloadInfo(info),
			expireAt: now.Add(ttl),
		})
	}
	return info, nil
}

func cloneDownloadInfo(info *models.DownloadInfo) *models.DownloadInfo {
	if info == nil {
		return nil
	}
	cp := *info
	cp.Header = cloneHeader(info.Header)
	return &cp
}

func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	cp := make(http.Header, len(h))
	for k, values := range h {
		cp[k] = append([]string(nil), values...)
	}
	return cp
}

func (r *Redir302) instantCacheTTLSeconds() int {
	if r.CacheTTL > 0 {
		return r.CacheTTL
	}
	return 300
}

func (r *Redir302) storeInstantRedirectCache(cacheKey, sourcePath string, sourceFile *models.File, targetAccount, targetPath, pickCode string, dlInfo *models.DownloadInfo) {
	if dlInfo == nil || dlInfo.URL == "" {
		return
	}
	// 缓存时长按直链自带的过期时间 t= 计算（最长 12h），无法解析时回落到 cache_ttl。
	now := time.Now()
	r.instantRedirectCache.Store(cacheKey, &instantRedirectCacheEntry{
		downloadURL:   dlInfo.URL,
		header:        dlInfo.Header,
		expireAt:      now.Add(r.downloadCacheTTL(dlInfo.URL, now)),
		targetPath:    targetPath,
		targetAccount: targetAccount,
		pickCode:      firstNonEmptyString(pickCode, dlInfo.PickCode),
		fileName:      firstNonEmptyString(dlInfo.FileName, sourceFile.Name),
	})
}

func instantRedirectCacheKey(sourcePath string, size int64, sha1Value string, targetAccount string) string {
	return strings.Join([]string{"instant", clean115Path(sourcePath), fmt.Sprintf("%d", size), strings.ToUpper(strings.TrimSpace(sha1Value)), targetAccount}, "|")
}

func instantSourceCacheKey(sourceAccount, sourcePath string) string {
	return strings.Join([]string{"source", sourceAccount, clean115Path(sourcePath)}, "|")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func orderedGuestEntries(in []*guestEntry) []*guestEntry {
	out := append([]*guestEntry(nil), in...)
	return out
}

func guestNames(entries []*guestEntry) string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e != nil && e.name != "" {
			names = append(names, e.name)
		}
	}
	return strings.Join(names, ",")
}

func fileMatchesInstant(file *models.File, name string, size int64, sha1Value string) bool {
	if file == nil || file.IsDirFlag == 1 {
		return false
	}
	if sha1Value != "" && file.Sha1 != "" && strings.EqualFold(file.Sha1, sha1Value) {
		return true
	}
	return file.Name == name && (size <= 0 || file.Size == size)
}

func looksLikePickCode(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.Contains(value, "/")
}

func clean115Path(path string) string {
	return strings.Trim(filepath.Clean(strings.TrimSpace(path)), "/")
}

func (r *Redir302) logInstantTransferStep(step, source, sourceAccount, targetAccount, detail string) {
	r.logInstantTransferStepContext(context.Background(), step, source, sourceAccount, targetAccount, detail)
}

func (r *Redir302) logInstantTransferStepContext(ctx context.Context, step, source, sourceAccount, targetAccount, detail string) {
	if r.logger != nil {
		fields := []zap.Field{
			zap.String("step", step),
			zap.String("source", source),
			zap.String("source_account", sourceAccount),
		}
		if targetAccount != "" {
			fields = append(fields, zap.String("target_account", targetAccount))
		}
		if detail != "" {
			fields = append(fields, zap.String("detail", detail))
		}
		r.logger.Info("instant transfer step", fields...)
	}
	if r.store == nil || shouldSkipInstantTransferSystemStep(ctx, step) || !r.shouldLogInstantTransferStep(ctx, step, source, sourceAccount) {
		return
	}
	parts := []string{"秒传播放", fmt.Sprintf("步骤=%s", step)}
	if source != "" {
		parts = append(parts, fmt.Sprintf("来源=%s", source))
	}
	if sourceAccount != "" {
		parts = append(parts, fmt.Sprintf("源账号=%s", sourceAccount))
	}
	if targetAccount != "" {
		parts = append(parts, fmt.Sprintf("小号=%s", targetAccount))
	}
	if detail != "" {
		parts = append(parts, fmt.Sprintf("详情=%s", detail))
	}
	r.store.LogSystem("info", "instant_transfer", strings.Join(parts, " | "))
}

func quietInstantTransferSystemLog(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, instantTransferSystemLogKey{}, false)
}

func summaryInstantTransferLog(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, instantTransferSystemLogKey{}, true)
	return context.WithValue(ctx, instantTransferLogModeKey{}, "summary")
}

func dedupeInstantTransferLog(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, instantTransferLogDedupeKey{}, true)
}

func instantTransferSystemLogEnabled(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	enabled, ok := ctx.Value(instantTransferSystemLogKey{}).(bool)
	return !ok || enabled
}

func shouldSkipInstantTransferSystemStep(ctx context.Context, step string) bool {
	if !instantTransferSystemLogEnabled(ctx) {
		return true
	}
	switch step {
	case "候选小号列表", "准备目标目录", "目标目录可用", "秒传开始", "快速秒传跳过目标文件检查", "秒传需要range校验":
		return true
	}
	mode, _ := ctx.Value(instantTransferLogModeKey{}).(string)
	if mode != "summary" {
		return false
	}
	switch step {
	case "使用缓存的重定向URL", "缓存URL过期，复用小号文件取链", "小号缓存取链失败，尝试秒传", "某个小号失败，尝试下一个", "获取小号下载链接成功", "使用缓存的源文件信息":
		return true
	default:
		return false
	}
}

func instantTransferLogDedupeEnabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(instantTransferLogDedupeKey{}).(bool)
	return enabled
}
