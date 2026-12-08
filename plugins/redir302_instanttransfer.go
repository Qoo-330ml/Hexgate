package plugins

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

func (r *Redir302) shouldUseInstantTransfer() bool {
	return strings.EqualFold(strings.TrimSpace(r.TransferMode), "on")
}

func (r *Redir302) canQueryEmbyItemSource() bool {
	return strings.TrimSpace(r.EmbyURL) != "" && strings.TrimSpace(r.EmbyAPIKey) != ""
}

func (r *Redir302) instantTransferTargetGuests(preferred *guestEntry) []*guestEntry {
	if preferred != nil {
		return []*guestEntry{preferred}
	}
	if selected := r.pickLeastRecentlyUsedGuest(); selected != nil {
		return []*guestEntry{selected}
	}
	return nil
}

func (r *Redir302) instantTransferAllTargetGuests(preferred *guestEntry) []*guestEntry {
	return r.instantTransferTargetGuests(preferred)
}

func (r *Redir302) warmupInstantTransferByPickCode(parent context.Context, pickCode string, selected *driverEntry, userAgent string) {
	if !r.shouldUseInstantTransfer() || selected == nil || pickCode == "" {
		return
	}
	targetGuests := r.instantTransferAllTargetGuests(nil)
	if len(targetGuests) == 0 {
		return
	}
	source := embyPickCodeCacheValue(pickCode)
	cacheKey := "warmup|" + selected.name + "|" + source
	_, _, _ = r.instantTransferGroup.Do(cacheKey, func() (any, error) {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 45*time.Second)
			defer cancel()
			logCtx := dedupeInstantTransferLog(summaryInstantTransferLog(ctx))
			r.logInstantTransferStepContext(logCtx, "开始预先准备播放链接", source, selected.name, "", "")
			result, err := r.getRedirectUrlByInstantTransfer(logCtx, selected.name, targetGuests, source, "", userAgent)
			if err != nil {
				r.logInstantTransferStepContext(logCtx, "预先准备失败，播放时再重试", source, selected.name, "", err.Error())
				return
			}
			accountName := ""
			if result != nil {
				accountName = result.accountName
			}
			r.logInstantTransferStepContext(logCtx, "预先准备完成", source, selected.name, accountName, "")
		}()
		return nil, nil
	})
}

func instantTransferFilename(source string) string {
	if _, ok := embyPickCodeFromCacheValue(source); ok {
		return ""
	}
	return filepath.Base(source)
}

func (r *Redir302) guestReceivePathForPickCodeSource(source *models.File) string {
	filename := "pickcode"
	if source != nil && strings.TrimSpace(source.Name) != "" {
		filename = source.Name
	}
	targetDir := clean115Path(r.InstantTransferDir)
	if targetDir == "" || targetDir == "." {
		targetDir = "Hexgate"
	}
	return clean115Path(filepath.Join(targetDir, filename))
}
