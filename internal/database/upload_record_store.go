package database

import (
	"strings"
	"time"

	"gorm.io/gorm"
)

type UploadRecordStore struct{}

func NewUploadRecordStore() *UploadRecordStore { return &UploadRecordStore{} }

type UploadRecordQuery struct {
	TaskName      string
	Status        string
	ExcludeStatus string
	Page          int
	Limit         int
}

func (s *UploadRecordStore) Create(db *gorm.DB, r *UploadRecord) error {
	return db.Create(r).Error
}

func (s *UploadRecordStore) BatchCreate(db *gorm.DB, records []UploadRecord) error {
	if len(records) == 0 {
		return nil
	}
	return db.CreateInBatches(records, 100).Error
}

func (s *UploadRecordStore) UpdateStatus(db *gorm.DB, id uint, status, message string) error {
	return db.Model(&UploadRecord{}).Where("id = ?", id).Updates(map[string]any{
		"status":  status,
		"message": message,
	}).Error
}

func (s *UploadRecordStore) Get(db *gorm.DB, id uint) (*UploadRecord, error) {
	var r UploadRecord
	if err := db.Where("id = ?", id).First(&r).Error; err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *UploadRecordStore) List(db *gorm.DB, q UploadRecordQuery) ([]UploadRecord, int64, error) {
	var records []UploadRecord
	var total int64

	tx := db.Model(&UploadRecord{})
	if q.TaskName != "" {
		tx = tx.Where("task_name = ?", q.TaskName)
	}
	if q.Status != "" {
		tx = tx.Where("status = ?", q.Status)
	}
	if q.ExcludeStatus != "" {
		tx = tx.Where("status <> ?", q.ExcludeStatus)
	}

	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	page := q.Page
	if page < 1 {
		page = 1
	}
	limit := q.Limit
	if limit < 1 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	offset := (page - 1) * limit

	if err := tx.Order("created_at DESC").Offset(offset).Limit(limit).Find(&records).Error; err != nil {
		return nil, 0, err
	}
	return records, total, nil
}

func (s *UploadRecordStore) GetByTaskAndPath(db *gorm.DB, taskName, filePath string) (*UploadRecord, error) {
	var r UploadRecord
	if err := db.Where("task_name = ? AND file_path = ?", taskName, filePath).First(&r).Error; err != nil {
		return nil, err
	}
	return &r, nil
}

func normalizeUploadRecordRemotePath(path string) string {
	clean := strings.Trim(strings.ReplaceAll(strings.TrimSpace(path), "\\", "/"), "/")
	if clean == "." {
		return ""
	}
	return clean
}

func (s *UploadRecordStore) GetLatestReusable(db *gorm.DB, taskName, filePath string, fileSize int64) (*UploadRecord, error) {
	return s.getLatestReusable(db, taskName, "", filePath, "", false, fileSize)
}

func (s *UploadRecordStore) GetLatestReusableForRemote(db *gorm.DB, taskName, filePath, remotePath string, fileSize int64) (*UploadRecord, error) {
	return s.getLatestReusable(db, taskName, "", filePath, remotePath, true, fileSize)
}

func (s *UploadRecordStore) GetLatestReusableForTarget(db *gorm.DB, taskName, driverName, filePath, remotePath string, fileSize int64) (*UploadRecord, error) {
	return s.getLatestReusable(db, taskName, driverName, filePath, remotePath, true, fileSize)
}

// ListLatestReusableForTarget 批量查询多个本地路径对应的最新可复用上传记录，消除大目录上传时的 N+1 查询。
func (s *UploadRecordStore) ListLatestReusableForTarget(db *gorm.DB, taskName, driverName, remotePath string, fileSizes map[string]int64) (map[string]*UploadRecord, error) {
	result := make(map[string]*UploadRecord)
	if db == nil || len(fileSizes) == 0 {
		return result, nil
	}
	paths := make([]string, 0, len(fileSizes))
	for p := range fileSizes {
		paths = append(paths, p)
	}
	wantRemote := normalizeUploadRecordRemotePath(remotePath)
	wantDriver := strings.TrimSpace(driverName)

	const chunkSize = 200
	for start := 0; start < len(paths); start += chunkSize {
		end := start + chunkSize
		if end > len(paths) {
			end = len(paths)
		}
		var records []UploadRecord
		err := db.Where(
			"task_name = ? AND file_path IN ? AND sha1 <> ? AND (status = ? OR (status = ? AND message LIKE ?))",
			taskName, paths[start:end], "", "uploaded", "skipped", "%SHA1匹配%",
		).Order("created_at DESC, id DESC").Find(&records).Error
		if err != nil {
			return nil, err
		}
		for i := range records {
			r := records[i]
			if _, exists := result[r.FilePath]; exists {
				continue
			}
			wantSize, ok := fileSizes[r.FilePath]
			if !ok || r.FileSize != wantSize {
				continue
			}
			if normalizeUploadRecordRemotePath(r.RemotePath) != wantRemote {
				continue
			}
			if wantDriver != "" && !strings.EqualFold(strings.TrimSpace(r.DriverName), wantDriver) {
				continue
			}
			cp := r
			result[r.FilePath] = &cp
		}
	}
	return result, nil
}

func (s *UploadRecordStore) getLatestReusable(db *gorm.DB, taskName, driverName, filePath, remotePath string, matchRemote bool, fileSize int64) (*UploadRecord, error) {
	var records []UploadRecord
	err := db.Where(
		"task_name = ? AND file_path = ? AND file_size = ? AND sha1 <> ? AND (status = ? OR (status = ? AND message LIKE ?))",
		taskName, filePath, fileSize, "", "uploaded", "skipped", "%SHA1匹配%",
	).Order("created_at DESC, id DESC").Limit(50).Find(&records).Error
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, nil
	}
	wantRemote := normalizeUploadRecordRemotePath(remotePath)
	wantDriver := strings.TrimSpace(driverName)
	for i := range records {
		if matchRemote && normalizeUploadRecordRemotePath(records[i].RemotePath) != wantRemote {
			continue
		}
		if wantDriver != "" && !strings.EqualFold(strings.TrimSpace(records[i].DriverName), wantDriver) {
			continue
		}
		return &records[i], nil
	}
	return nil, nil
}

func (s *UploadRecordStore) DeleteOlderThan(db *gorm.DB, days int) (int64, error) {
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	return deleteOlderThanBatched(db, "upload_records", "id", "created_at", cutoff, "", defaultCleanupBatchSize)
}

func (s *UploadRecordStore) DeleteByStatus(db *gorm.DB, status string) (int64, error) {
	tx := db.Model(&UploadRecord{})
	if status != "" {
		tx = tx.Where("status = ?", status)
	} else {
		tx = tx.Session(&gorm.Session{AllowGlobalUpdate: true})
	}
	result := tx.Delete(&UploadRecord{})
	return result.RowsAffected, result.Error
}
