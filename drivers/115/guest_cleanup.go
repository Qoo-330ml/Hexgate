package main

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
	"go.uber.org/zap"
)

func (p *Plugin115) cleanGuestPoolBySpace(parent context.Context) {
	if !p.guestCleanupMu.TryLock() {
		return
	}
	defer p.guestCleanupMu.Unlock()

	p.poolMu.RLock()
	guests := append([]*poolGuestEntry(nil), p.guestEntries...)
	targetDir := clean115Path(p.instantTransferDir)
	p.poolMu.RUnlock()

	for _, guest := range guests {
		if guest == nil || guest.driver == nil || !guest.cleanupEnabled {
			continue
		}
		if guest.cleanupLow <= 0 || guest.cleanupHigh <= guest.cleanupLow || guest.cleanupHigh > 100 {
			continue
		}
		ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
		err := p.cleanGuestAccountBySpace(ctx, guest, targetDir, guest.cleanupLow, guest.cleanupHigh)
		cancel()
		if err != nil && p.logger != nil {
			p.logger.Warn("public guest space cleanup failed", zap.String("account", guest.name), zap.Error(err))
		}
	}
}

func (p *Plugin115) cleanGuestAccountBySpace(ctx context.Context, guest *poolGuestEntry, targetDir string, low, high int) error {
	space, err := guest.driver.GetSpaceInfo(ctx)
	if err != nil || space.TotalSize <= 0 {
		return err
	}
	if float64(space.UsedSize) < float64(space.TotalSize)*float64(high)/100.0 {
		return nil
	}
	if p.state == nil {
		return fmt.Errorf("guest cleanup state store unavailable")
	}
	records := p.state.ListGuestFilesUnderPath(guest.name, targetDir)
	targetUsed := int64(float64(space.TotalSize) * float64(low) / 100.0)
	selected := guestCleanupCachedFiles(records, space.UsedSize, targetUsed)
	fileIDs := make([]string, 0, len(selected))
	for _, file := range selected {
		fileIDs = append(fileIDs, file.ID)
	}
	if len(fileIDs) == 0 {
		return nil
	}
	const batchSize = 100
	for start := 0; start < len(fileIDs); start += batchSize {
		end := start + batchSize
		if end > len(fileIDs) {
			end = len(fileIDs)
		}
		batch := fileIDs[start:end]
		if err := guest.driver.Delete(ctx, batch...); err != nil {
			p.purgeDownloadCachesForAccount(guest.name)
			return err
		}
		p.state.DeleteGuestFilesByIDs(guest.name, batch)
	}
	p.purgeDownloadCachesForAccount(guest.name)
	return nil
}

func guestCleanupCachedFiles(files []guestFileRecord, used, targetUsed int64) []models.File {
	candidates := make([]models.File, 0, len(files))
	for _, file := range files {
		modifiedAt := file.ModifiedAt
		if modifiedAt <= 0 {
			modifiedAt = file.UpdatedAt
		}
		candidates = append(candidates, models.File{ID: file.FileID, Size: file.Size, ModTime: modifiedAt})
	}
	return guestCleanupFiles(candidates, used, targetUsed)
}

func guestCleanupFiles(files []models.File, used, targetUsed int64) []models.File {
	candidates := make([]models.File, 0, len(files))
	for _, file := range files {
		if file.ID != "" && !file.IsDir() {
			candidates = append(candidates, file)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := guestFileTime(candidates[i]), guestFileTime(candidates[j])
		if left == right {
			return candidates[i].ID < candidates[j].ID
		}
		return left < right
	})
	selected := make([]models.File, 0, len(candidates))
	for _, file := range candidates {
		if used <= targetUsed {
			break
		}
		selected = append(selected, file)
		used -= file.Size
	}
	return selected
}

func guestFileTime(file models.File) int64 {
	if file.CreateTime > 0 {
		return file.CreateTime
	}
	return file.ModTime
}
