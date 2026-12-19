package database

import (
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

// baselineCustomIndexes defines composite and partial SQLite indexes that
// cannot be expressed cleanly via GORM struct tags alone.
var baselineCustomIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_files_cid_name ON files(cid, name)`,
	`CREATE INDEX IF NOT EXISTS idx_files_is_dir ON files(is_dir)`,
	`CREATE INDEX IF NOT EXISTS idx_share_transfer_snapshots_pipeline ON share_transfer_snapshots(pipeline_job_id) WHERE pipeline_job_id > 0`,
	`CREATE INDEX IF NOT EXISTS idx_organizer_records_pipeline ON organizer_records(pipeline_job_id) WHERE pipeline_job_id > 0`,
	`CREATE INDEX IF NOT EXISTS idx_system_logs_category_created ON system_logs(category, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_system_logs_level_created ON system_logs(level, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_system_logs_visible_created ON system_logs(created_at) WHERE category <> 'playback_route'`,
	`CREATE INDEX IF NOT EXISTS idx_candidates_last_seen ON resource_candidates(last_seen_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_candidates_created ON resource_candidates(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_attempts_sub_bl_fp ON subscription_attempts(subscription_id, blacklisted, candidate_fingerprint)`,
	`CREATE INDEX IF NOT EXISTS idx_attempts_sub_method_hash ON subscription_attempts(subscription_id, delivery_method, info_hash)`,
	`CREATE INDEX IF NOT EXISTS idx_activities_sub_dedupe_updated ON subscription_activities(subscription_id, dedupe_key, updated_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_activities_sub_updated ON subscription_activities(subscription_id, updated_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_activities_created ON subscription_activities(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_organizer_records_tmdb_type_status ON organizer_records(tmdb_id, media_type, status, updated_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_organizer_records_pick_code ON organizer_records(pick_code, updated_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_remote_file_cache_pick_code ON remote_file_cache(pick_code, updated_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_upload_records_created ON upload_records(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_strm_task_records_created ON strm_task_records(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_transfer_logs_created ON transfer_logs(created_at)`,
}

// RepairCurrentSchema ensures all current tables, columns, and indexes exist
// without recreating existing SQLite tables.
func RepairCurrentSchema(db *gorm.DB) error {
	return ensureBaselineSchema(db)
}

func ensureBaselineSchema(db *gorm.DB) error {
	models := currentSchemaModels()

	// Create missing tables in one AutoMigrate batch so foreign-key order is preserved.
	var missing []any
	for _, model := range models {
		if !db.Migrator().HasTable(model) {
			missing = append(missing, model)
		}
	}
	if len(missing) > 0 {
		if err := db.AutoMigrate(missing...); err != nil {
			return fmt.Errorf("create baseline tables failed: %w", err)
		}
	}

	// For already-existing tables, only add missing columns and missing indexes.
	for _, model := range models {
		if err := ensureModelColumnsAndIndexes(db, model); err != nil {
			return fmt.Errorf("ensure schema for %T failed: %w", model, err)
		}
	}

	for _, stmt := range baselineCustomIndexes {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("ensure custom index failed: %w", err)
		}
	}
	if err := ensureEmbyShadowItemIndexNonUnique(db); err != nil {
		return err
	}
	return nil
}

// ensureEmbyShadowItemIndexNonUnique 将旧版库中 emby_shadow_episodes.item_id 的唯一索引
// 幂等降级为普通索引，使多集连播文件（IndexNumber..IndexNumberEnd）可以展开为多条集数记录。
func ensureEmbyShadowItemIndexNonUnique(db *gorm.DB) error {
	var ddl string
	if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_emby_shadow_episode_item'").Scan(&ddl).Error; err != nil {
		return fmt.Errorf("inspect idx_emby_shadow_episode_item failed: %w", err)
	}
	if !strings.Contains(strings.ToUpper(ddl), "UNIQUE") {
		return nil
	}
	if err := db.Exec(`DROP INDEX IF EXISTS idx_emby_shadow_episode_item`).Error; err != nil {
		return fmt.Errorf("drop unique idx_emby_shadow_episode_item failed: %w", err)
	}
	if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_shadow_episode_item ON emby_shadow_episodes(item_id)`).Error; err != nil {
		return fmt.Errorf("recreate non-unique idx_emby_shadow_episode_item failed: %w", err)
	}
	return nil
}

func currentSchemaModels() []any {
	return []any{
		&migration.SchemaMigration{},
		&File{},
		&RemoteDirCache{},
		&RemoteFolderCache{},
		&RemoteFileDirCache{},
		&RemoteFileCache{},
		&PathPickCode{},
		&EmbyPathCache{},
		&EmbyShadowEpisode{},
		&EmbyShadowSyncState{},
		&TransferLog{},
		&ShareTransferSnapshot{},
		&ShareTransferOriginalName{},
		&OrganizerRecord{},
		&MediaPipelineJob{},
		&UploadRecord{},
		&SystemLog{},
		&EmbyRiskEvent{},
		&EmbyPlaybackSession{},
		&EmbyClientCandidateIgnore{},
		&StrmTaskRecord{},
		&ApiRequestLog{},
		&IPLocationCache{},
		&EmbyUserAccount{},
		&EmbyUserBanState{},
		&EmbyPlaybackOrder{},
		&EmbyUserGroup{},
		&EmbyUserGroupMember{},
		&EmbyInvite{},
		&WalletTransaction{},
		&ShopProduct{},
		&ShopOrder{},
		&CheckinRecord{},
		&WalletTopupOrder{},
		&EconomySetting{},
		&PendingDeletion{},
		&OrganizerCorrection{},
		&OrganizerRecordMeta{},
		&MediaItem{},
		&MediaSeason{},
		&SubscriptionRuleSet{},
		&SmartSubscriptionMemory{},
		&Subscription{},
		&SubscriptionWantedItem{},
		&ResourceCandidate{},
		&SubscriptionAttempt{},
		&SubscriptionActivity{},
		&SubscriptionNotice{},
		&HexPoolPublishedFile{},
		&HexPoolTransferLog{},
		&UserPreference{},
		&LogAnomalyThrottle{},
		&CustomPTSiteAdapter{},
		&BindingGenerationState{},
		&StrmLifeEventState{},
		&StrmLifeEventProcessed{},
		&MediaSegment{},
		&MediaSeasonIntroMark{},
		&SegmentSourceCircuitState{},
		&SegmentBackfillQueue{},
		&SubscriptionScheduleObligation{},
		&MovieSearchSchedule{},
		&DownloadEpisodeClaim{},
		&DownloadEpisodePlan{},
	}
}

func ensureModelColumnsAndIndexes(db *gorm.DB, model any) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return fmt.Errorf("parse model failed: %w", err)
	}
	schema := stmt.Schema
	if schema == nil {
		return fmt.Errorf("model has no schema")
	}

	existing, err := existingColumnNames(db, schema.Table)
	if err != nil {
		return err
	}

	for _, dbName := range schema.DBNames {
		field := schema.FieldsByDBName[dbName]
		if field == nil || field.IgnoreMigration || existing[dbName] {
			continue
		}
		if err := db.Migrator().AddColumn(model, dbName); err != nil {
			return fmt.Errorf("add column %s.%s failed: %w", schema.Table, dbName, err)
		}
	}

	for _, idx := range schema.ParseIndexes() {
		if db.Migrator().HasIndex(model, idx.Name) {
			continue
		}
		if err := db.Migrator().CreateIndex(model, idx.Name); err != nil {
			return fmt.Errorf("create index %s on %s failed: %w", idx.Name, schema.Table, err)
		}
	}

	return nil
}

func existingColumnNames(db *gorm.DB, table string) (map[string]bool, error) {
	var names []string
	if err := db.Raw("SELECT name FROM pragma_table_info(?)", table).Scan(&names).Error; err != nil {
		return nil, fmt.Errorf("read columns of %s failed: %w", table, err)
	}
	columns := make(map[string]bool, len(names))
	for _, name := range names {
		columns[name] = true
	}
	return columns, nil
}
