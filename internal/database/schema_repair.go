package database

import (
	"fmt"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

// RepairCurrentSchema keeps existing databases compatible with the current code.
// Versioned migrations still own data transformations; this pass only adds
// missing tables, columns, and indexes that may be absent in older local DBs.
//
// 这里刻意不对「表已存在」的模型调用 db.AutoMigrate：GORM 的 AutoMigrate 在
// 发现列定义与模型不一致（可空性/默认值/类型）时会走 sqlite 驱动的
// AlterColumn → recreateTable 分支，而 recreateTable 是拿 sqlite_master 里
// 保存的原始建表语句重建表的。历史迁移（如 v7 建 organizer_records）的建表
// SQL 带制表符，驱动的 DDL 解析器把 '\t' 当成引号字符（见 ddlmod 里的
// sqliteSeparator），解析会在中途错位，把语句尾部的列整段丢掉。
// 结果是：重建后的 organizer_records 少了 created_at / updated_at /
// pipeline_job_id / remote_file_id 等列，紧接着 AutoMigrate 建索引就报
// "no such column: pipeline_job_id"，全新库启动直接失败。
//
// 所以修复路径统一改成「只增不改」：表缺失就建表建索引，表已存在就只补缺失
// 的列（先补列）和缺失的索引（后建索引），绝不重建表，因而既不会丢列丢数据，
// 也不会因为 DDL 解析问题失败。重复执行是幂等的。
func RepairCurrentSchema(db *gorm.DB) error {
	for _, model := range currentSchemaModels() {
		if err := repairSchemaForModel(db, model); err != nil {
			return fmt.Errorf("repair schema for %T failed: %w", model, err)
		}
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
	}
}

// repairSchemaForModel 保证单个模型的表、列、索引都存在，且不重建已有表。
func repairSchemaForModel(db *gorm.DB, model any) error {
	if !db.Migrator().HasTable(model) {
		// 表不存在时 AutoMigrate 只会建表并补建索引
		// （sqlite 驱动设置了 CreateIndexAfterCreateTable），不会进入改列/重建表分支。
		if err := db.AutoMigrate(model); err != nil {
			return fmt.Errorf("create table failed: %w", err)
		}
		return nil
	}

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

	if schema.Table == "hexpool_published_files" {
		// Drop legacy single-column unique index idx_hexpool_pub_driver_sha1 (on sha1 only)
		// so the composite unique index (driver_name, sha1) is recreated cleanly.
		type idxInfo struct {
			Name string `gorm:"column:name"`
		}
		var cols []idxInfo
		if err := db.Raw("PRAGMA index_info('idx_hexpool_pub_driver_sha1')").Scan(&cols).Error; err == nil && len(cols) == 1 && cols[0].Name == "sha1" {
			_ = db.Exec("DROP INDEX IF EXISTS idx_hexpool_pub_driver_sha1").Error
		}
	}

	// 先补列：建索引依赖列已经存在，顺序不能反过来。
	for _, dbName := range schema.DBNames {
		field := schema.FieldsByDBName[dbName]
		if field == nil || field.IgnoreMigration || existing[dbName] {
			continue
		}
		if err := db.Migrator().AddColumn(model, dbName); err != nil {
			return fmt.Errorf("add column %s.%s failed: %w", schema.Table, dbName, err)
		}
	}

	// 再补索引。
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

// existingColumnNames 通过 pragma_table_info 读取表的真实列名。
//
// 不能用 sqlite 驱动的 HasColumn：它是在 sqlite_master 的建表语句上做 LIKE
// 匹配（如 `%size %`），"file_size INTEGER" 会让 size 这类短列名误判为已存在，
// 从而漏补列。pragma_table_info 反映的是 ALTER TABLE 之后的实际列。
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
