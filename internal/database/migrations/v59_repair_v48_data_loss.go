package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

// v59RepairV48DataLoss 是 v48 丢数据事故（0.0.45，2026-06-29）的前向修复：
// 把被 recreateTable 清成 NULL 的非空列填回可用值，并把受损的老邀请统一置失效。
//
// 设计要点：
//   - T0 全部是纯 SQL、只匹配 `IS NULL`、先经 pragma_table_info 判列存在，
//     幂等且绝不覆盖任何非空值，详见 legacy_v48_damage.go 的
//     UnbreakLegacyV48Damage；
//   - emby_user_id 因唯一索引不能填空串、也没有本地可推断来源，T0 保留 NULL，
//     由管理端按配置/播放会话/Emby 回填（GORM Find 对 NULL 宽容，不会因此 500，
//     见 internal/database/legacy_v48_tolerance_test.go）；
//   - 需要配置 / emby_playback_sessions / Emby /Users 推断的 emby_user_id 回填
//     与孤儿行合并**不进迁移**（迁移在事务里，联网会长时间持写锁，且合并会删行），
//     改由管理端 /api/maintenance/v48-repair/apply 在备份后执行；
//   - Down 为 nil：修复的是被清空的历史数据，原值已不可还原，属于前向归一
//     （与 v58 的分类回填同类），不提供回滚。
func v59RepairV48DataLoss() []migration.Migration {
	return []migration.Migration{{
		Version: 59,
		Name:    "repair_v48_data_loss",
		Up: func(db *gorm.DB) error {
			_, err := UnbreakLegacyV48Damage(db)
			return err
		},
		Down: nil,
	}}
}
