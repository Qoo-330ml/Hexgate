package organizer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"gorm.io/gorm"
)

type organizerRecordRemoteDriver interface {
	organizerRemoteDriver
	GetFileInfo(ctx context.Context, fileID string) (*vfs.File, error)
	GetFileByPickCode(ctx context.Context, pickCode string) (*vfs.File, error)
}

type organizerRecordIdentityStore interface {
	GetPickCodeByPath(path string) (string, error)
}

func isPathBasedFileID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), "/")
}

func resolveRemoteOrganizerRecordFile(ctx context.Context, pathCache *organizerPathCache, drv organizerRecordRemoteDriver, record *database.OrganizerRecord, identityStore organizerRecordIdentityStore) (*vfs.File, error) {
	paths := organizerRecordPaths(record)
	identityAttempted := false
	pathBasedIdentity := false
	var identityErrors []error
	if record != nil && strings.TrimSpace(record.RemoteFileID) != "" {
		fileID := strings.TrimSpace(record.RemoteFileID)
		if isPathBasedFileID(fileID) {
			pathBasedIdentity = true
		} else {
			identityAttempted = true
		}
		file, err := drv.GetFileInfo(ctx, fileID)
		if err == nil {
			err = validateOrganizerRecordFileIdentity(record, file)
		}
		if err == nil {
			return file, nil
		}
		identityErrors = append(identityErrors, fmt.Errorf("file_id %s: %w", fileID, err))
	}
	if record != nil && strings.TrimSpace(record.PickCode) != "" {
		pickCode := strings.TrimSpace(record.PickCode)
		if isPathBasedFileID(pickCode) {
			pathBasedIdentity = true
		} else {
			identityAttempted = true
		}
		file, err := drv.GetFileByPickCode(ctx, pickCode)
		if err == nil && file != nil && file.PickCode == "" {
			file.PickCode = pickCode
		}
		if err == nil {
			err = validateOrganizerRecordFileIdentity(record, file)
		}
		if err == nil {
			return file, nil
		}
		identityErrors = append(identityErrors, fmt.Errorf("pickcode 定位失败: %w", err))
	}
	// For opaque numeric ID backends (115), identity mismatch/missing means the file was deleted.
	// For path-based VFS backends (WebDAV/OpenList), ID changes whenever a file is moved or renamed,
	// so fall through to CurrentPath resolution below.
	if identityAttempted && !pathBasedIdentity {
		return nil, fmt.Errorf("115 文件已删除、不可用或身份不一致: %w", errors.Join(identityErrors...))
	}

	seenPickCodes := make(map[string]bool)
	legacyIdentityAttempted := false
	identityErrors = nil
	if identityStore != nil {
		for _, path := range paths {
			pickCode, err := identityStore.GetPickCodeByPath(path)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					continue
				}
				return nil, fmt.Errorf("读取历史文件身份失败 [%s]: %w", path, err)
			}
			pickCode = strings.TrimSpace(pickCode)
			if pickCode == "" || seenPickCodes[pickCode] {
				continue
			}
			seenPickCodes[pickCode] = true
			if !isPathBasedFileID(pickCode) {
				legacyIdentityAttempted = true
			}
			file, err := drv.GetFileByPickCode(ctx, pickCode)
			if err == nil && file != nil && file.PickCode == "" {
				file.PickCode = pickCode
			}
			if err == nil {
				err = validateOrganizerRecordFileIdentity(record, file)
			}
			if err == nil {
				return file, nil
			}
			identityErrors = append(identityErrors, fmt.Errorf("历史 pickcode 定位失败: %w", err))
		}
	}
	if legacyIdentityAttempted {
		return nil, fmt.Errorf("115 文件已删除或不可用（历史文件身份无法定位）: %w", errors.Join(identityErrors...))
	}

	var pathErrors []error
	for _, path := range paths {
		file, err := pathCache.resolveFile(ctx, path)
		if err == nil {
			err = validateOrganizerRecordFileIdentity(record, file)
		}
		if err == nil {
			return file, nil
		}
		pathErrors = append(pathErrors, err)
	}
	if len(pathErrors) == 0 {
		return nil, fmt.Errorf("file not found: empty organizer record path")
	}
	return nil, fmt.Errorf("file not found in organizer record paths: %w", errors.Join(pathErrors...))
}

func validateOrganizerRecordFileIdentity(record *database.OrganizerRecord, file *vfs.File) error {
	if file == nil || file.ID == "" || file.IsDir() {
		return fmt.Errorf("返回的文件身份无效")
	}
	if record == nil {
		return nil
	}
	if expected := strings.TrimSpace(record.RemoteFileID); expected != "" && file.ID != expected {
		if !(isPathBasedFileID(expected) && isPathBasedFileID(file.ID)) {
			return fmt.Errorf("file_id 不一致: got %s, want %s", file.ID, expected)
		}
	}
	if expected := strings.TrimSpace(record.PickCode); expected != "" && file.PickCode != "" && file.PickCode != expected {
		if !(isPathBasedFileID(expected) && isPathBasedFileID(file.PickCode)) {
			return fmt.Errorf("pickcode 不一致")
		}
	}
	if expected := strings.TrimSpace(record.SHA1); expected != "" && file.Sha1 != "" && !strings.EqualFold(file.Sha1, expected) {
		return fmt.Errorf("SHA1 不一致")
	}
	if record.FileSize > 0 && file.Size > 0 && file.Size != record.FileSize {
		return fmt.Errorf("文件大小不一致: got %d, want %d", file.Size, record.FileSize)
	}
	return nil
}

func organizerRecordPaths(record *database.OrganizerRecord) []string {
	if record == nil {
		return nil
	}
	values := []string{record.CurrentPath, record.TargetPath, record.OriginalPath}
	paths := make([]string, 0, len(values))
	seen := make(map[string]bool)
	for _, value := range values {
		path := cleanRemotePath(value)
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	return paths
}
