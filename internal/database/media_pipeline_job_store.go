package database

import "gorm.io/gorm"

type MediaPipelineJobStore struct{}

func NewMediaPipelineJobStore() *MediaPipelineJobStore { return &MediaPipelineJobStore{} }

func (s *MediaPipelineJobStore) Create(db *gorm.DB, job *MediaPipelineJob) error {
	return db.Create(job).Error
}

func (s *MediaPipelineJobStore) Get(db *gorm.DB, id uint) (*MediaPipelineJob, error) {
	var job MediaPipelineJob
	if err := db.First(&job, id).Error; err != nil {
		return nil, err
	}
	return &job, nil
}

func (s *MediaPipelineJobStore) Update(db *gorm.DB, id uint, values map[string]any) error {
	return db.Model(&MediaPipelineJob{}).Where("id = ?", id).Updates(values).Error
}

func (s *MediaPipelineJobStore) ListRecoverable(db *gorm.DB) ([]MediaPipelineJob, error) {
	var jobs []MediaPipelineJob
	err := db.Where("status IN ?", []string{MediaPipelineStatusPending, MediaPipelineStatusRunning}).
		Where("(stage = ? AND snapshot_id > 0) OR stage = ?", MediaPipelineStageOrganize, MediaPipelineStageSTRM).
		Order("created_at ASC, id ASC").Find(&jobs).Error
	return jobs, err
}

func (s *MediaPipelineJobStore) MarkInterruptedTransfersNeedsReview(db *gorm.DB) error {
	return db.Model(&MediaPipelineJob{}).
		Where("stage = ? AND status IN ?", MediaPipelineStageTransfer, []string{MediaPipelineStatusPending, MediaPipelineStatusRunning}).
		Updates(map[string]any{
			"status":        MediaPipelineStatusNeedsReview,
			"error_code":    "TRANSFER_INTERRUPTED",
			"error_message": "服务在转存完成确认前重启，请人工确认资源后重试",
		}).Error
}
