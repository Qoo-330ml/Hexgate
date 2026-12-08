package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v56AddMediaPipelineJobs() []migration.Migration {
	return []migration.Migration{{
		Version: 56,
		Name:    "add_media_pipeline_jobs",
		Up: func(db *gorm.DB) error {
			if err := db.Exec(`
CREATE TABLE IF NOT EXISTS media_pipeline_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    correlation_id TEXT NOT NULL,
    identity_mode TEXT NOT NULL DEFAULT 'infer',
    origin TEXT,
    subscription_id INTEGER NOT NULL DEFAULT 0,
    media_request_id INTEGER NOT NULL DEFAULT 0,
    media_type TEXT,
    tmdb_id INTEGER NOT NULL DEFAULT 0,
    canonical_title TEXT,
    original_title TEXT,
    media_year INTEGER NOT NULL DEFAULT 0,
    season_number INTEGER,
    start_episode_number INTEGER NOT NULL DEFAULT 0,
    total_episode_count INTEGER NOT NULL DEFAULT 0,
    organizer_task_index INTEGER NOT NULL DEFAULT 0,
    strm_task_indexes_json TEXT,
    auto_organize BOOLEAN NOT NULL DEFAULT false,
    auto_generate_strm BOOLEAN NOT NULL DEFAULT false,
    snapshot_id INTEGER NOT NULL DEFAULT 0,
    stage TEXT NOT NULL,
    status TEXT NOT NULL,
    error_code TEXT,
    error_message TEXT,
    attempts INTEGER NOT NULL DEFAULT 0,
    last_attempt_at DATETIME,
    created_at DATETIME,
    updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_media_pipeline_jobs_correlation ON media_pipeline_jobs(correlation_id);
CREATE INDEX IF NOT EXISTS idx_media_pipeline_jobs_subscription ON media_pipeline_jobs(subscription_id);
CREATE INDEX IF NOT EXISTS idx_media_pipeline_jobs_media_request ON media_pipeline_jobs(media_request_id);
CREATE INDEX IF NOT EXISTS idx_media_pipeline_jobs_media ON media_pipeline_jobs(media_type, tmdb_id);
CREATE INDEX IF NOT EXISTS idx_media_pipeline_jobs_snapshot ON media_pipeline_jobs(snapshot_id);
CREATE INDEX IF NOT EXISTS idx_media_pipeline_jobs_state ON media_pipeline_jobs(stage, status);
CREATE INDEX IF NOT EXISTS idx_media_pipeline_jobs_created ON media_pipeline_jobs(created_at);
`).Error; err != nil {
				return err
			}
			if db.Migrator().HasTable("share_transfer_snapshots") && !db.Migrator().HasColumn("share_transfer_snapshots", "pipeline_job_id") {
				if err := db.Exec("ALTER TABLE share_transfer_snapshots ADD COLUMN pipeline_job_id INTEGER NOT NULL DEFAULT 0").Error; err != nil {
					return err
				}
			}
			if db.Migrator().HasTable("organizer_records") && !db.Migrator().HasColumn("organizer_records", "pipeline_job_id") {
				if err := db.Exec("ALTER TABLE organizer_records ADD COLUMN pipeline_job_id INTEGER NOT NULL DEFAULT 0").Error; err != nil {
					return err
				}
			}
			if db.Migrator().HasTable("share_transfer_snapshots") {
				if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_share_transfer_snapshots_pipeline ON share_transfer_snapshots(pipeline_job_id) WHERE pipeline_job_id > 0").Error; err != nil {
					return err
				}
				if err := db.Exec("UPDATE share_transfer_snapshots SET status = 'needs_review' WHERE status = 'pending' AND pipeline_job_id = 0").Error; err != nil {
					return err
				}
			}
			if db.Migrator().HasTable("organizer_records") {
				if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_organizer_records_pipeline ON organizer_records(pipeline_job_id) WHERE pipeline_job_id > 0").Error; err != nil {
					return err
				}
			}
			return nil
		},
		Down: func(db *gorm.DB) error {
			return db.Exec("DROP TABLE IF EXISTS media_pipeline_jobs").Error
		},
	}}
}
