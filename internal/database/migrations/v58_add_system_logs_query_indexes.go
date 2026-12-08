package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

// v58AddSystemLogsQueryIndexes prepares system_logs for the log list API:
//   - composite indexes for category/level filters combined with created_at DESC
//   - a partial index for the default list, which hides playback_route noise
//   - a backfill that moves legacy "播放 (Emby direct)" rows into category
//     playback_route, so the default list can drop its message NOT LIKE filter
//
// All statements are idempotent so the migration can run on existing databases.
func v58AddSystemLogsQueryIndexes() []migration.Migration {
	return []migration.Migration{{
		Version: 58,
		Name:    "add_system_logs_query_indexes",
		Up: func(db *gorm.DB) error {
			if !db.Migrator().HasTable("system_logs") {
				return nil
			}
			for _, stmt := range []string{
				`CREATE INDEX IF NOT EXISTS idx_system_logs_category_created ON system_logs(category, created_at)`,
				`CREATE INDEX IF NOT EXISTS idx_system_logs_level_created ON system_logs(level, created_at)`,
				`CREATE INDEX IF NOT EXISTS idx_system_logs_visible_created ON system_logs(created_at) WHERE category <> 'playback_route'`,
				// 回填历史噪音：早期（2026-06-22 之前）部分播放直连日志写入时分类不是
				// playback_route，去掉 message NOT LIKE 后需要在写入侧口径上补齐。
				`UPDATE system_logs SET category = 'playback_route' WHERE category <> 'playback_route' AND message LIKE '播放 (Emby direct)%'`,
			} {
				if err := db.Exec(stmt).Error; err != nil {
					return err
				}
			}
			return nil
		},
		Down: func(db *gorm.DB) error {
			if !db.Migrator().HasTable("system_logs") {
				return nil
			}
			// 分类回填是前向的数据归一，不随 Down 回滚（原始分类已不可还原）。
			for _, name := range []string{
				"idx_system_logs_visible_created",
				"idx_system_logs_level_created",
				"idx_system_logs_category_created",
			} {
				if err := db.Exec("DROP INDEX IF EXISTS " + name).Error; err != nil {
					return err
				}
			}
			return nil
		},
	}}
}
