package plugins

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"go.uber.org/zap"
)

func (r *Redir302) cleanGuestPoolBySpace(parent context.Context) {
	if !r.guestCleanupMu.TryLock() {
		return
	}
	defer r.guestCleanupMu.Unlock()

	r.configMu.Lock()
	guests := append([]*guestEntry(nil), r.guestEntries...)
	targetDir := clean115Path(r.InstantTransferDir)
	r.configMu.Unlock()

	for _, guest := range guests {
		if guest == nil || guest.driver == nil || !guest.cleanupEnabled {
			continue
		}
		if guest.cleanupLow <= 0 || guest.cleanupHigh <= guest.cleanupLow || guest.cleanupHigh > 100 {
			continue
		}
		ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
		err := r.cleanGuestAccountBySpace(ctx, guest, targetDir, guest.cleanupLow, guest.cleanupHigh)
		cancel()
		if err != nil {
			r.logger.Warn("public guest space cleanup failed", zap.String("account", guest.name), zap.Error(err))
		}
	}
}

func (r *Redir302) cleanGuestAccountBySpace(ctx context.Context, guest *guestEntry, targetDir string, low, high int) error {
	space, err := guest.driver.GetSpaceInfo(ctx)
	if err != nil || space.TotalSize <= 0 {
		return err
	}
	if space.UsedSize*100 < space.TotalSize*int64(high) {
		return nil
	}

	if r.store == nil || r.store.DB == nil || r.store.RemoteFiles == nil {
		return fmt.Errorf("guest cleanup cache unavailable")
	}
	files, err := r.store.RemoteFiles.ListFilesUnderPath(r.store.DB, guest.name, targetDir)
	if err != nil {
		return err
	}
	targetUsed := space.TotalSize * int64(low) / 100
	selected := guestCleanupCachedFiles(files, space.UsedSize, targetUsed)
	fileIDs := make([]string, 0, len(selected))
	for _, file := range selected {
		fileIDs = append(fileIDs, file.ID)
	}
	if len(fileIDs) == 0 {
		return nil
	}
	if err := guest.driver.Delete(ctx, fileIDs...); err != nil {
		return err
	}
	return r.store.RemoteFiles.DeleteByFileIDs(r.store.DB, guest.name, fileIDs)
}

func guestCleanupCachedFiles(files []database.RemoteFileCache, used, targetUsed int64) []models.File {
	candidates := make([]models.File, 0, len(files))
	for _, file := range files {
		modifiedAt := file.ModifiedAt
		if modifiedAt <= 0 {
			modifiedAt = file.UpdatedAt.Unix()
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
