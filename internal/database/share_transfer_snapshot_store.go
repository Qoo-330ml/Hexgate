package database

import (
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ShareTransferSnapshotStore struct{}

func NewShareTransferSnapshotStore() *ShareTransferSnapshotStore {
	return &ShareTransferSnapshotStore{}
}

func (s *ShareTransferSnapshotStore) Create(db *gorm.DB, snapshot *ShareTransferSnapshot) error {
	return db.Create(snapshot).Error
}

func (s *ShareTransferSnapshotStore) Get(db *gorm.DB, id uint) (*ShareTransferSnapshot, error) {
	var snapshot ShareTransferSnapshot
	if err := db.First(&snapshot, id).Error; err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (s *ShareTransferSnapshotStore) LatestPending(db *gorm.DB, savePath string, taskIndex int) (*ShareTransferSnapshot, error) {
	var snapshot ShareTransferSnapshot
	if err := db.Where("save_path = ? AND task_index = ? AND status = ?", savePath, taskIndex, "pending").
		Order("created_at DESC, id DESC").
		First(&snapshot).Error; err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (s *ShareTransferSnapshotStore) ListPending(db *gorm.DB, savePath string, taskIndex int) ([]ShareTransferSnapshot, error) {
	var snapshots []ShareTransferSnapshot
	if err := db.Where("save_path = ? AND task_index = ? AND status = ? AND pipeline_job_id = 0", savePath, taskIndex, "pending").
		Order("created_at ASC, id ASC").
		Find(&snapshots).Error; err != nil {
		return nil, err
	}
	return snapshots, nil
}

func (s *ShareTransferSnapshotStore) FindPending(db *gorm.DB, id uint, savePath string, taskIndex int) (*ShareTransferSnapshot, error) {
	var snapshot ShareTransferSnapshot
	if err := db.Where("id = ? AND save_path = ? AND task_index = ? AND status IN ?", id, savePath, taskIndex, []string{"pending", "processing"}).
		First(&snapshot).Error; err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (s *ShareTransferSnapshotStore) Prepare(db *gorm.DB, id uint, filesJSON string, skippedCount, pendingCount int) error {
	return db.Model(&ShareTransferSnapshot{}).Where("id = ?", id).Updates(map[string]any{
		"files_json":    filesJSON,
		"status":        "processing",
		"skipped_count": skippedCount,
		"pending_count": pendingCount,
	}).Error
}

func (s *ShareTransferSnapshotStore) LatestCompletedBefore(db *gorm.DB, shareCode, savePath string, beforeID uint) (*ShareTransferSnapshot, error) {
	var snapshot ShareTransferSnapshot
	tx := db.Where("share_code = ? AND save_path = ? AND status = ?", shareCode, savePath, "completed")
	if beforeID > 0 {
		tx = tx.Where("id < ?", beforeID)
	}
	if err := tx.Order("created_at DESC, id DESC").First(&snapshot).Error; err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (s *ShareTransferSnapshotStore) Complete(db *gorm.DB, id uint, filesJSON string, skippedCount, pendingCount int) error {
	values := map[string]any{
		"status":        "completed",
		"skipped_count": skippedCount,
		"pending_count": pendingCount,
	}
	if strings.TrimSpace(filesJSON) != "" {
		values["files_json"] = filesJSON
	}
	return db.Model(&ShareTransferSnapshot{}).Where("id = ?", id).Updates(values).Error
}

func (s *ShareTransferSnapshotStore) ExistingOriginalNames(db *gorm.DB, names []string) (map[string]bool, error) {
	normalized := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, name := range names {
		name = NormalizeShareTransferOriginalName(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		normalized = append(normalized, name)
	}
	if len(normalized) == 0 {
		return map[string]bool{}, nil
	}
	var rows []ShareTransferOriginalName
	if err := db.Where("normalized_name IN ?", normalized).Find(&rows).Error; err != nil {
		return nil, err
	}
	existing := make(map[string]bool, len(rows))
	for _, row := range rows {
		existing[row.NormalizedName] = true
	}
	return existing, nil
}

func (s *ShareTransferSnapshotStore) BatchRecordOriginalNames(db *gorm.DB, records []ShareTransferOriginalName) error {
	if len(records) == 0 {
		return nil
	}
	cleaned := make([]ShareTransferOriginalName, 0, len(records))
	seen := map[string]bool{}
	for _, record := range records {
		record.NormalizedName = NormalizeShareTransferOriginalName(record.OriginalName)
		if record.NormalizedName == "" || seen[record.NormalizedName] {
			continue
		}
		seen[record.NormalizedName] = true
		cleaned = append(cleaned, record)
	}
	if len(cleaned) == 0 {
		return nil
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "normalized_name"}},
		DoNothing: true,
	}).CreateInBatches(cleaned, 100).Error
}

func NormalizeShareTransferOriginalName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
