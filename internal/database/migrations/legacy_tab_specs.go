package migrations

// 本文件是「制表符建表 + AutoMigrate 重建」事故里 7 张受损表的检测配置
// （唯一事实来源）。框架在 legacy_v48_damage.go，体检评审见
// docs/reviews/2026-11-03-legacy-tab-damage-review.md。
//
// 为什么只检测这 7 张：实测 26 张制表符表里只有这 7 张真的被驱动的
// recreateTable 重建过；其余 19 张（files / system_logs / upload_records /
// 其余表）DDL 前缀从建表到 HEAD 一次都没变过，检测它们只会增加启动开销。
//
// 哨兵列（Sentinels）必须同时满足三条，否则会误判：
//  1. 出现在**原始建表 SQL** 里（排除 ALTER ADD COLUMN 追加的列：老行本来就是
//     NULL，如 email/avatar_url/theme、expires_at/never_expires/ip_threshold）；
//  2. Go 侧是**非指针**类型（排除 bound_at/last_login_at/used_at/cleared_at/
//     paid_at/account_expiry_date 这些合法 NULL）；
//  3. 业务代码**必然写入**（排除 role、enabled、各种 DEFAULT 数值列——重建后
//     它们拿到的是默认值而不是 NULL，既检测不出也区分不了）。
//
// 判定的安全性：哨兵列只在「DDL 是驱动 recreateTable 产物」的表上统计，而健康库
// 里的行（含 0.0.19~0.0.68 期间新装、在空表上被重建过的库）这些列都非 NULL，
// 因此 verdict 会落在 rebuilt_empty，不会误报 damaged。

// 5 张补充表的表名（emby_user_accounts / emby_invites 沿用 v48 的常量）。
// 导出供 internal/database 的清理层与管理端接口引用，避免各处散落字符串。
const (
	LegacyTabTableBanStates          = "emby_user_ban_states"
	LegacyTabTableShareTransferSnaps = "share_transfer_snapshots"
	LegacyTabTableRemoteFileCache    = "remote_file_cache"
	LegacyTabTableAPIRequestLogs     = "api_request_logs"
	LegacyTabTableOrganizerRecords   = "organizer_records"
)

// LegacyTabDamageSpecs 是 7 张被重建表的完整检测配置（表驱动）。
func LegacyTabDamageSpecs() []LegacyTabDamageSpec {
	return []LegacyTabDamageSpec{
		{
			// v8 建表。UpsertLogin 必然写 emby_user_id / emby_user_name /
			// display_name，GORM 必然写 created_at / updated_at；role 带
			// DEFAULT 'user'，重建后不会是 NULL，作为「必然写入」的非指针列
			// 一并观察（不会误报）。
			Table: legacyV48AccountsTable,
			Sentinels: []string{
				"emby_user_id", "emby_user_name", "display_name",
				"role", "created_at", "updated_at",
			},
			SampleKeys: []string{"id", "emby_user_name"},
		},
		{
			// v26 建表。Consume/Create 一定写 expires_at / created_at；
			// used_count / is_active 有 DEFAULT，重建后拿不到 NULL，不能当哨兵。
			// created_by 也故意不加：历史行合法可为空，加了会把健康行算成受损。
			Table:      legacyV48InvitesTable,
			Sentinels:  []string{"expires_at", "created_at"},
			SampleKeys: []string{"code", "used_count"},
		},
		{
			// v43 建表。recordEmbyUserBanState 必然写 emby_user_name / reason /
			// message，GORM 必然写 created_at / updated_at；cleared_at 是
			// *time.Time（合法 NULL），不能当哨兵。active 有 DEFAULT true，
			// 重建后是 1，同样不能当哨兵——它的损坏由清理动作 a) 的
			// 「active=1 AND cleared_at IS NOT NULL」矛盾条件检出。
			Table: LegacyTabTableBanStates,
			Sentinels: []string{
				"emby_user_name", "reason", "message", "created_at", "updated_at",
			},
			SampleKeys: []string{"emby_user_id", "reason"},
		},
		{
			// v6 建表。Create 时 share_code / save_path / status / top_level_json
			// 必写（LatestPending / ListPending / FindPending 全靠前两个匹配）；
			// created_at 由 GORM 自动写。files_json 故意不加：Prepare 之前
			// 合法为空串，历史行也可能是 NULL，加了容易误判。
			Table: LegacyTabTableShareTransferSnaps,
			Sentinels: []string{
				"share_code", "save_path", "status", "top_level_json", "created_at",
			},
			SampleKeys: []string{"id", "share_code", "save_path"},
		},
		{
			// v29 建表、v30 补列。Upsert 必然写 driver_name / path / file_id /
			// name，GORM 必然写 updated_at；这四个业务键正是缓存反查的键。
			// is_dir / size / modified_at 是数值列，0 与「正确值」不可区分，排除。
			Table: LegacyTabTableRemoteFileCache,
			Sentinels: []string{
				"driver_name", "path", "file_id", "name", "updated_at",
			},
			SampleKeys: []string{"driver_name", "path"},
		},
		{
			// v4 建表。api_request_log_store.Create 必然写 event_type / method /
			// url / status_code，GORM 必然写 created_at。is_success 在 SQLite 是
			// INTEGER、Go 侧是 bool，重建后可能 NULL，但「业务必然写入」在错误
			// 路径上不成立，故按评审只取前五列。
			Table: LegacyTabTableAPIRequestLogs,
			Sentinels: []string{
				"event_type", "created_at", "method", "url", "status_code",
			},
			SampleKeys: []string{"event_type", "url"},
		},
		{
			// v7 建表、v17 补 created_at/updated_at、v56 补 pipeline_job_id。
			//
			// 0.0.25 的损坏签名是「列被删」（AlterColumn 把 message 和尾部
			// created_at/updated_at 整段替换掉，随后建索引失败、启动失败），
			// 所以必须先判列存在：RequiredColumns 里的列都来自 v7 原始建表 SQL，
			// 缺任何一列只可能是事故留下的。
			Table: LegacyTabTableOrganizerRecords,
			Sentinels: []string{
				"created_at", "updated_at", "status", "task_name", "original_path", "target_name",
			},
			RequiredColumns: []string{
				"created_at", "updated_at", "status", "task_name", "original_path", "target_name",
			},
			SampleKeys: []string{"id", "task_name"},
		},
	}
}

// legacyTabSpecsFor 按给定表名（保持参数顺序）取检测配置，供 v48 等子集复用，
// 避免同一张表的哨兵列出现两份容易走样的定义。
func legacyTabSpecsFor(tables ...string) []LegacyTabDamageSpec {
	canonical := LegacyTabDamageSpecs()
	specs := make([]LegacyTabDamageSpec, 0, len(tables))
	for _, table := range tables {
		for _, spec := range canonical {
			if spec.Table == table {
				specs = append(specs, spec)
				break
			}
		}
	}
	return specs
}
