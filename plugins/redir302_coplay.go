package plugins

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

type coPlaySession struct {
	Path      string
	ClientIP  string
	Slot      int
	ClonePath string
	PickCode  string
	FileName  string
	ExpiresAt time.Time
}

type coPlayCopyExpiry struct {
	EntryName string
	FileID    string
	Path      string
	ExpiresAt time.Time
}

type coPlayDriver struct {
	entry  *driverEntry
	logger *zap.Logger
}

type coPlayFileOperator interface {
	ListFiles(ctx context.Context, dirID string) ([]models.File, error)
	GetFileByPath(ctx context.Context, path string) (*models.File, error)
	MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error)
	Copy(ctx context.Context, dstDirID string, fileIDs ...string) error
	Rename(ctx context.Context, fileID, newName string) error
}

func (r *Redir302) cleanExpiredCoPlayCopies(parentCtx context.Context) {
	now := time.Now()
	var expired []*coPlayCopyExpiry
	r.coPlayMu.Lock()
	for key, item := range r.coPlayCopies {
		if now.After(item.ExpiresAt) {
			expired = append(expired, item)
			delete(r.coPlayCopies, key)
		}
	}
	r.coPlayMu.Unlock()
	if len(expired) == 0 {
		return
	}

	for _, item := range expired {
		entry := r.findDriverEntry(item.EntryName)
		if entry == nil {
			r.logger.Warn("coplay copy cleanup skipped: driver not found", zap.String("driver", item.EntryName), zap.String("path", item.Path))
			item.ExpiresAt = time.Now().Add(time.Hour)
			r.coPlayMu.Lock()
			r.coPlayCopies[coPlayCopyKey(item.EntryName, item.FileID)] = item
			r.coPlayMu.Unlock()
			continue
		}
		ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
		err := (coPlayDriver{entry: entry, logger: r.logger}).Delete(ctx, item.FileID)
		cancel()
		if err != nil {
			r.logger.Warn("coplay copy cleanup failed", zap.String("path", item.Path), zap.String("file_id", item.FileID), zap.Error(err))
			r.scheduleCoPlayCopyCleanup(entry, item.FileID, item.Path, time.Hour)
			continue
		}
		r.removeCoPlaySessionsForCopy(item.Path)
		r.logger.Info("coplay copy cleaned", zap.String("path", item.Path), zap.String("file_id", item.FileID))
	}
}

func (r *Redir302) assignCoPlaySession(ctx context.Context, entry *driverEntry, path115, clientIP string, source *models.File) (*coPlaySession, error) {
	if source == nil || source.ID == "" {
		return nil, fmt.Errorf("source file is empty")
	}

	now := time.Now()
	ttl := r.CoPlaySessionTTL
	if ttl <= 0 {
		ttl = r.StickyTTL
	}
	if ttl <= 0 {
		ttl = 14400
	}
	sessionKey := coPlaySessionKey(path115, clientIP)

	r.coPlayMu.Lock()
	if existing, ok := r.coPlaySessions[sessionKey]; ok && now.Before(existing.ExpiresAt) {
		existing.ExpiresAt = now.Add(time.Duration(ttl) * time.Second)
		cp := *existing
		r.coPlayMu.Unlock()
		return &cp, nil
	}

	usedSlots := map[int]bool{}
	for key, session := range r.coPlaySessions {
		if now.After(session.ExpiresAt) {
			delete(r.coPlaySessions, key)
			continue
		}
		if session.Path == path115 {
			usedSlots[session.Slot] = true
		}
	}
	slot := 0
	for usedSlots[slot] {
		slot++
	}

	session := &coPlaySession{
		Path:      path115,
		ClientIP:  clientIP,
		Slot:      slot,
		PickCode:  source.PickCode,
		FileName:  source.Name,
		ExpiresAt: now.Add(time.Duration(ttl) * time.Second),
	}
	r.coPlaySessions[sessionKey] = session
	r.coPlayMu.Unlock()

	if slot == 0 {
		return session, nil
	}

	clonePath, cloneFile, err := r.ensureCoPlayCopy(ctx, entry, path115, slot, source)
	if err != nil {
		r.coPlayMu.Lock()
		delete(r.coPlaySessions, sessionKey)
		r.coPlayMu.Unlock()
		return nil, err
	}

	r.coPlayMu.Lock()
	session.ClonePath = clonePath
	session.PickCode = cloneFile.PickCode
	session.FileName = cloneFile.Name
	cp := *session
	r.coPlayMu.Unlock()
	return &cp, nil
}

func (r *Redir302) ensureCoPlayCopy(ctx context.Context, entry *driverEntry, sourcePath string, slot int, source *models.File) (string, *models.File, error) {
	drv := coPlayDriver{entry: entry, logger: r.logger}
	return r.ensureCoPlayCopyWithDriver(ctx, entry, drv, sourcePath, slot, source)
}

func (r *Redir302) ensureCoPlayCopyWithDriver(ctx context.Context, entry *driverEntry, drv coPlayFileOperator, sourcePath string, slot int, source *models.File) (string, *models.File, error) {
	parentPath := strings.Trim(filepath.Dir(strings.Trim(filepath.Clean(sourcePath), "/")), "/")
	targetDirPath := strings.Trim(filepath.Join(r.CoPlayCopyDir, parentPath), "/")
	targetDirID, err := r.getOrCreateCoPlayDir(ctx, drv, targetDirPath)
	if err != nil {
		return "", nil, err
	}
	existingFiles, err := drv.ListFiles(ctx, targetDirID)
	if err != nil {
		return "", nil, err
	}
	existingIDs := collectFileIDs(existingFiles)

	cloneName := coPlayCloneName(source.Name, slot)
	clonePath := strings.Trim(filepath.Join(targetDirPath, cloneName), "/")
	if existing, err := r.findCoPlayCopy(ctx, drv, targetDirID, cloneName, source); err == nil && existing != nil && existing.PickCode != "" {
		r.scheduleCoPlayCopyCleanup(entry, existing.ID, clonePath, coPlayCopyTTL)
		return clonePath, existing, nil
	}

	if err := drv.Copy(ctx, targetDirID, source.ID); err != nil {
		return "", nil, fmt.Errorf("copy source file failed: %w", err)
	}

	copied, err := r.findNewCopiedSource(ctx, drv, targetDirID, source, existingIDs)
	if err != nil {
		return "", nil, err
	}
	if copied.Name != cloneName {
		if err := drv.Rename(ctx, copied.ID, cloneName); err != nil {
			return "", nil, fmt.Errorf("rename copied file failed: %w", err)
		}
		copied.Name = cloneName
	}
	if copied.PickCode == "" {
		if refreshed, err := drv.GetFileByPath(ctx, clonePath); err == nil && refreshed != nil {
			copied = refreshed
		}
	}
	if copied.PickCode == "" {
		return "", nil, fmt.Errorf("coplay copy has empty pickCode: %s", clonePath)
	}
	r.scheduleCoPlayCopyCleanup(entry, copied.ID, clonePath, coPlayCopyTTL)
	return clonePath, copied, nil
}

func collectFileIDs(files []models.File) map[string]struct{} {
	ids := make(map[string]struct{}, len(files))
	for i := range files {
		if files[i].ID != "" {
			ids[files[i].ID] = struct{}{}
		}
	}
	return ids
}

func (r *Redir302) scheduleCoPlayCopyCleanup(entry *driverEntry, fileID, path string, ttl time.Duration) {
	if entry == nil || fileID == "" {
		return
	}
	if ttl <= 0 {
		ttl = coPlayCopyTTL
	}
	item := &coPlayCopyExpiry{
		EntryName: entry.name,
		FileID:    fileID,
		Path:      path,
		ExpiresAt: time.Now().Add(ttl),
	}
	r.coPlayMu.Lock()
	if r.coPlayCopies == nil {
		r.coPlayCopies = make(map[string]*coPlayCopyExpiry)
	}
	r.coPlayCopies[coPlayCopyKey(entry.name, fileID)] = item
	r.coPlayMu.Unlock()
}

func (r *Redir302) removeCoPlaySessionsForCopy(path string) {
	if path == "" {
		return
	}
	r.coPlayMu.Lock()
	for key, session := range r.coPlaySessions {
		if session.ClonePath == path {
			delete(r.coPlaySessions, key)
		}
	}
	r.coPlayMu.Unlock()
}

func (r *Redir302) findCoPlayCopy(ctx context.Context, drv coPlayFileOperator, targetDirID, cloneName string, source *models.File) (*models.File, error) {
	files, err := drv.ListFiles(ctx, targetDirID)
	if err != nil {
		return nil, err
	}
	for i := range files {
		f := &files[i]
		if f.Name == cloneName && fileMatchesSource(*f, source) {
			return f, nil
		}
	}
	return nil, fmt.Errorf("coplay copy not found: %s", cloneName)
}

func (r *Redir302) findNewCopiedSource(ctx context.Context, drv coPlayFileOperator, targetDirID string, source *models.File, existingIDs map[string]struct{}) (*models.File, error) {
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		files, err := drv.ListFiles(ctx, targetDirID)
		if err != nil {
			lastErr = err
			continue
		}
		for i := range files {
			f := &files[i]
			if f.ID == source.ID {
				continue
			}
			if _, ok := existingIDs[f.ID]; ok {
				continue
			}
			if fileMatchesSource(*f, source) {
				return f, nil
			}
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("find copied source failed: %w", lastErr)
	}
	return nil, fmt.Errorf("copied source not found")
}

func (r *Redir302) getOrCreateCoPlayDir(ctx context.Context, drv coPlayFileOperator, dirPath string) (string, error) {
	cleanPath := strings.Trim(filepath.Clean(dirPath), "/")
	if cleanPath == "" || cleanPath == "." {
		return "0", nil
	}
	cacheKey := coPlayOperatorCachePrefix(drv) + "|" + cleanPath
	if cached, ok := r.coPlayDirCache.Load(cacheKey); ok {
		return cached.(string), nil
	}

	currentDirID := "0"
	currentPath := ""
	for _, part := range strings.Split(cleanPath, "/") {
		if part == "" {
			continue
		}
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath += "/" + part
		}
		partCacheKey := coPlayOperatorCachePrefix(drv) + "|" + currentPath
		if cached, ok := r.coPlayDirCache.Load(partCacheKey); ok {
			currentDirID = cached.(string)
			continue
		}
		files, err := drv.ListFiles(ctx, currentDirID)
		if err != nil {
			return "", err
		}

		nextDirID := ""
		for _, f := range files {
			if f.Name == part && f.IsDirFlag == 1 {
				nextDirID = f.ID
				break
			}
		}
		if nextDirID == "" {
			dir, err := drv.MakeDir(ctx, currentDirID, part)
			if err != nil {
				return "", err
			}
			nextDirID = dir.ID
			r.logger.Info("created coplay directory", zap.String("name", part), zap.String("id", nextDirID))
		}
		currentDirID = nextDirID
		r.coPlayDirCache.Store(partCacheKey, currentDirID)
	}
	return currentDirID, nil
}

func coPlayOperatorCachePrefix(drv coPlayFileOperator) string {
	if d, ok := drv.(coPlayDriver); ok && d.entry != nil {
		return d.entry.name
	}
	if d, ok := drv.(*coPlayDriver); ok && d.entry != nil {
		return d.entry.name
	}
	return "coplay"
}

func coPlaySessionKey(path115, clientIP string) string {
	return path115 + "|" + clientIP
}

func coPlayCopyKey(entryName, fileID string) string {
	return entryName + "|" + fileID
}

func coPlayCloneName(name string, slot int) string {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	return fmt.Sprintf("%s 复制%d%s", base, slot, ext)
}

func (d coPlayDriver) ListFiles(ctx context.Context, dirID string) ([]models.File, error) {
	if cookie := d.entry.dualDriver.CookieDriver(); cookie != nil {
		return cookie.ListFiles(ctx, dirID)
	}
	return nil, fmt.Errorf("no available coplay list driver")
}

func (d coPlayDriver) GetFileByPath(ctx context.Context, path string) (*models.File, error) {
	if cookie := d.entry.dualDriver.CookieDriver(); cookie != nil {
		return cookie.GetFileByPath(ctx, path)
	}
	return nil, fmt.Errorf("no available coplay get file driver")
}

func (d coPlayDriver) MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error) {
	if cookie := d.entry.dualDriver.CookieDriver(); cookie != nil {
		return cookie.MakeDir(ctx, parentID, dirName)
	}
	return nil, fmt.Errorf("no available coplay mkdir driver")
}

func (d coPlayDriver) Copy(ctx context.Context, dstDirID string, fileIDs ...string) error {
	if cookie := d.entry.dualDriver.CookieDriver(); cookie != nil {
		return cookie.Copy(ctx, dstDirID, fileIDs...)
	}
	return fmt.Errorf("no available coplay copy driver")
}

func (d coPlayDriver) Rename(ctx context.Context, fileID, newName string) error {
	if cookie := d.entry.dualDriver.CookieDriver(); cookie != nil {
		return cookie.Rename(ctx, fileID, newName)
	}
	return fmt.Errorf("no available coplay rename driver")
}

func (d coPlayDriver) Delete(ctx context.Context, fileIDs ...string) error {
	if cookie := d.entry.dualDriver.CookieDriver(); cookie != nil {
		return cookie.Delete(ctx, fileIDs...)
	}
	return fmt.Errorf("no available coplay delete driver")
}

func (r *Redir302) getOrCreateGuestDir(ctx context.Context, guest *guestEntry, dirPath string, create bool) (string, error) {
	cleanPath := strings.Trim(filepath.Clean(dirPath), "/")
	if cleanPath == "" || cleanPath == "." {
		return "0", nil
	}
	cacheKey := guest.name + "|" + cleanPath
	if cached, ok := r.guestDirCache.Load(cacheKey); ok {
		return cached.(string), nil
	}

	currentDirID := "0"
	currentPath := ""
	for _, part := range strings.Split(cleanPath, "/") {
		if part == "" {
			continue
		}
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath += "/" + part
		}
		partCacheKey := guest.name + "|" + currentPath
		if cached, ok := r.guestDirCache.Load(partCacheKey); ok {
			currentDirID = cached.(string)
			continue
		}
		files, err := guest.driver.ListFiles(ctx, currentDirID)
		if err != nil {
			return "", err
		}

		nextDirID := ""
		for _, f := range files {
			if f.Name == part && f.IsDirFlag == 1 {
				nextDirID = f.ID
				break
			}
		}
		if nextDirID == "" {
			if !create {
				return "", fmt.Errorf("guest directory not found: %s", dirPath)
			}
			dir, err := guest.driver.MakeDir(ctx, currentDirID, part)
			if err != nil {
				return "", err
			}
			nextDirID = dir.ID
			r.logger.Info("created guest directory", zap.String("guest", guest.name), zap.String("name", part), zap.String("id", nextDirID))
		}
		currentDirID = nextDirID
		r.guestDirCache.Store(partCacheKey, currentDirID)
	}
	return currentDirID, nil
}

func fileMatchesSource(candidate models.File, source *models.File) bool {
	if source == nil {
		return false
	}
	if source.Sha1 != "" && candidate.Sha1 != "" && strings.EqualFold(source.Sha1, candidate.Sha1) {
		return true
	}
	return candidate.Name == source.Name && (source.Size <= 0 || candidate.Size == source.Size)
}
