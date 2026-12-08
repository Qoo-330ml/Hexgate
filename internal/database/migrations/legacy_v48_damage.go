package migrations

import (
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// 本文件处理「制表符建表 + AutoMigrate 重建」事故的检测与「纯 SQL 补 NULL」层。
//
// 事故根因见 docs/reviews/2026-11-03-v48-backfill-review.md（v48）与后续体检报告：
// 本项目不少历史表用带制表符的多行 SQL 建表，sqlite 驱动的 DDL 解析器把 '\t' 当成
// 引号字符（见 gorm.io/driver/sqlite ddlmod.go），列定义两两合并；一旦 GORM 判定
// 需要 AlterColumn 就会 recreateTable：`INSERT INTO tmp(解析出的列) SELECT ...`，
// 于是被合并掉的列在重建后变成 NULL。这不是 v48 才开始的问题：从 0.0.19 起每次
// 启动的 RepairCurrentSchema(AutoMigrate) 就会反复重建这些表。
//
// 检测分两层（这是本轮修订的关键）：
//  1. 先看 sqlite_master.sql 的前缀：驱动 recreateTable 生成的是
//     `CREATE TABLE "表名" (...)`；原始建表语句被 sqlite 规范化后是
//     `CREATE TABLE 表名 (...)`。只有前者说明「这张表被重建过」；
//  2. 再对「被重建过」的表统计哨兵列的 NULL 行数。哨兵列必须同时满足：
//     出现在原始建表 SQL 里、Go 侧是非指针类型、业务代码必然写入。
//     新装库（空表上重建、随后正常写入）哨兵列都非 NULL，必须判为
//     「曾重建但无损失」，不能报受损。
//
// 表配置做成 LegacyTabDamageSpec 的切片，后续任务追加其它表只需加一条配置，
// 不用改检测框架。7 张受损表的完整配置见 legacy_tab_specs.go
// （LegacyTabDamageSpecs）；本文件的 LegacyV48DamageSpecs 只是其中的 v48 子集。

const (
	legacyV48AccountsTable = "emby_user_accounts"
	legacyV48InvitesTable  = "emby_invites"

	// legacyV48ExpiredAt 是老邀请统一失效时写入的「过去时间」。用固定常量而不是
	// updated_at 推导：updated_at 在未来（时钟漂移）时仍然满足「已过期」语义；
	// 而 expires_at 为 NULL 时 Consume 的 `expires_at > now` 恒为假，反而会挡住
	// 兑换，所以这里必须写过去时间，绝不能补成未来时间或 updated_at+24h。
	legacyV48ExpiredAt = "1970-01-01 00:00:00"
)

// LegacyTabDamageSpec 是「按表配置哨兵列」的检测配置项。
type LegacyTabDamageSpec struct {
	Table string
	// Sentinels 必须出现在原始建表 SQL 里、Go 侧非指针、业务代码必然写入。
	// 只有它们为 NULL 才说明数据被 recreateTable 丢失。
	Sentinels []string
	// RequiredColumns 可选：这些列必须存在，缺任何一列直接判 column_missing。
	// 只用于「重建的签名是列被删」的表（organizer_records 在 0.0.25 就是这样），
	// 列名同样取自原始建表 SQL，因此缺列一定是事故留下的，不会误判健康库。
	RequiredColumns []string
	// SampleKeys 可选：报告/dry-run 里用来标识受影响行的列（按顺序取，逐个脱敏）。
	// 只放业务键，不要放 cookie / 凭据原文。
	SampleKeys []string
}

// 检测结论（L0/L1/L2 三层判定的落点）。
const (
	// LegacyTabVerdictSafe：没被重建过（或表不存在），无需处理。
	LegacyTabVerdictSafe = "safe"
	// LegacyTabVerdictRebuiltEmpty：被驱动重建过但数据无损（新装库的空表重建）。
	LegacyTabVerdictRebuiltEmpty = "rebuilt_empty"
	// LegacyTabVerdictDamaged：被重建过且哨兵列出现 NULL，确有数据损失。
	LegacyTabVerdictDamaged = "damaged"
	// LegacyTabVerdictColumnMissing：列被删（0.0.25 的 organizer_records 签名）。
	LegacyTabVerdictColumnMissing = "column_missing"
)

// legacyTabSampleKeyLimit 是单表采样的最大行数：示例键只用于让管理员认出
// 「大概是哪几条」，不需要全量。
const legacyTabSampleKeyLimit = 5

// LegacyV48DamageSpecs 是 7 张受损表里的 v48 子集（emby_user_accounts /
// emby_invites）。
//
// 哨兵列的选取理由（必须同时满足：出现在原始建表 SQL 里、Go 侧非指针、业务代码
// 必然写入）写在 legacy_tab_specs.go 的 LegacyTabDamageSpecs 里，那里是唯一
// 事实来源；保留本函数是为了让 v48 的迁移（v59）与管理端接口继续只覆盖这两张表。
func LegacyV48DamageSpecs() []LegacyTabDamageSpec {
	return legacyTabSpecsFor(legacyV48AccountsTable, legacyV48InvitesTable)
}

// LegacyTabSentinelDamage 是单个哨兵列的 NULL 行数。
type LegacyTabSentinelDamage struct {
	Column   string `json:"column"`
	NullRows int64  `json:"null_rows"`
}

// LegacyTabRowsNotCounted 是「没有统计行数」的 Rows 取值。
//
// 只有被驱动重建过的表才值得做全表 COUNT（未重建的表一定安全，19 张安全表里
// 还有大表，启动体检不该为它们付出全表扫描的代价）。用 -1 而不是 0 明确区分
// 「没统计」和「确实是空表」，调用方必须先看 RowsCounted() 再展示行数。
const LegacyTabRowsNotCounted int64 = -1

// LegacyTabDamageTable 是单张表的检测结果。
type LegacyTabDamageTable struct {
	Table   string `json:"table"`
	Exists  bool   `json:"exists"`
	Rebuilt bool   `json:"rebuilt"`
	// Rows 是该表的行数；LegacyTabRowsNotCounted(-1) 表示未统计（表不存在或
	// 从未被重建，检测刻意跳过全表 COUNT），调用方不要当成 0 行。
	Rows        int64                     `json:"rows"`
	DamagedRows int64                     `json:"damaged_rows"`
	Sentinels   []LegacyTabSentinelDamage `json:"sentinels"`
	// Verdict 是三层判定的结论：safe / rebuilt_empty / damaged / column_missing。
	Verdict string `json:"verdict"`
	// MissingColumns 只在 verdict=column_missing 时有值。
	MissingColumns []string `json:"missing_columns,omitempty"`
	// SampleKeys 是受影响行的脱敏键摘要（最多 legacyTabSampleKeyLimit 条）。
	SampleKeys []string `json:"sample_keys"`
}

// Damaged 表示这张表确有数据损失。
func (t LegacyTabDamageTable) Damaged() bool {
	return t.Verdict == LegacyTabVerdictDamaged
}

// RowsCounted 表示 Rows 是否是真实统计值（false 时 Rows 为
// LegacyTabRowsNotCounted，展示层应显示「未统计」而不是 0 行）。
func (t LegacyTabDamageTable) RowsCounted() bool {
	return t.Rows >= 0
}

// LegacyTabDamageReport 是表驱动的检测报告。
type LegacyTabDamageReport struct {
	Tables []LegacyTabDamageTable `json:"tables"`
}

// DamageTable 按表名取结果；不存在时返回零值（Exists=false）。
func (r LegacyTabDamageReport) DamageTable(table string) LegacyTabDamageTable {
	for _, item := range r.Tables {
		if item.Table == table {
			return item
		}
	}
	return LegacyTabDamageTable{Table: table}
}

// Detected 表示是否有被重建且出现哨兵列 NULL 的表。
func (r LegacyTabDamageReport) Detected() bool {
	return r.DamagedRows() > 0
}

// DamagedRows 是所有表受损行数之和。
func (r LegacyTabDamageReport) DamagedRows() int64 {
	var total int64
	for _, item := range r.Tables {
		total += item.DamagedRows
	}
	return total
}

// RebuiltTables 列出所有「曾被驱动重建」的表（无论是否有数据损失）。
func (r LegacyTabDamageReport) RebuiltTables() []string {
	var tables []string
	for _, item := range r.Tables {
		if item.Rebuilt {
			tables = append(tables, item.Table)
		}
	}
	return tables
}

// DamagedTables 列出 verdict=damaged 的表（启动日志与清理门禁都用它）。
func (r LegacyTabDamageReport) DamagedTables() []string {
	var tables []string
	for _, item := range r.Tables {
		if item.Damaged() {
			tables = append(tables, item.Table)
		}
	}
	return tables
}

// DetectLegacyTabDamage 是表驱动的检测入口：按 specs 逐表判断是否重建过、哨兵列
// 是否有 NULL、必需列是否还在，并给出 verdict。只读，不写任何数据。
func DetectLegacyTabDamage(db *gorm.DB, specs []LegacyTabDamageSpec) (*LegacyTabDamageReport, error) {
	report := &LegacyTabDamageReport{Tables: make([]LegacyTabDamageTable, 0, len(specs))}
	for _, spec := range specs {
		table := LegacyTabDamageTable{
			Table:      spec.Table,
			Sentinels:  []LegacyTabSentinelDamage{},
			SampleKeys: []string{},
		}

		exists, ddl, err := legacyTabTableDDL(db, spec.Table)
		if err != nil {
			return nil, err
		}
		table.Exists = exists
		if !exists {
			// 表不存在：既没被重建也没数据，按 safe 处理（空库/还没跑迁移）。
			table.Rows = LegacyTabRowsNotCounted
			table.Verdict = LegacyTabVerdictSafe
			report.Tables = append(report.Tables, table)
			continue
		}
		// 第一层（L0）：只有驱动 recreateTable 生成的 DDL 才可能是丢数据的表。
		table.Rebuilt = legacyTabDDLRebuilt(ddl)
		if !table.Rebuilt {
			// 从未重建过的表一定没有丢数据：不再做全表 COUNT、不扫哨兵列、
			// 不采样（19 张安全表里有大表，启动体检不该为它们付出全表扫描的代价）。
			// Rows 用 LegacyTabRowsNotCounted 明确表示「未统计」。
			table.Rows = LegacyTabRowsNotCounted
			table.Verdict = LegacyTabVerdictSafe
			report.Tables = append(report.Tables, table)
			continue
		}
		if table.Rows, err = legacyTabCount(db, "SELECT COUNT(*) FROM "+spec.Table); err != nil {
			return nil, err
		}
		columns, _, err := legacyTabTableColumns(db, spec.Table)
		if err != nil {
			return nil, err
		}
		// 「列被删」优先于 NULL 计数：0.0.25 的签名是 AlterColumn 把整列删掉，
		// 这时哨兵列根本不在，再统计 NULL 只会得到 misleading 的 0。
		if table.MissingColumns = legacyTabMissingColumns(spec, columns); len(table.MissingColumns) > 0 {
			table.Verdict = LegacyTabVerdictColumnMissing
			report.Tables = append(report.Tables, table)
			continue
		}
		var conditions []string
		for _, sentinel := range spec.Sentinels {
			if !columns[sentinel] {
				continue
			}
			nulls, err := legacyTabCount(db, "SELECT COUNT(*) FROM "+spec.Table+" WHERE "+sentinel+" IS NULL")
			if err != nil {
				return nil, err
			}
			table.Sentinels = append(table.Sentinels, LegacyTabSentinelDamage{Column: sentinel, NullRows: nulls})
			conditions = append(conditions, sentinel+" IS NULL")
		}
		damagedCondition := strings.Join(conditions, " OR ")
		if damagedCondition != "" {
			query := "SELECT COUNT(*) FROM " + spec.Table + " WHERE " + damagedCondition
			if table.DamagedRows, err = legacyTabCount(db, query); err != nil {
				return nil, err
			}
		}
		// 示例键只在重建过的表上采样（只有这类表可能有脏行）。
		if table.SampleKeys, err = SampleLegacyTabKeys(db, spec.Table, spec.SampleKeys, damagedCondition, legacyTabSampleKeyLimit); err != nil {
			return nil, err
		}
		table.Verdict = legacyTabVerdict(table)
		report.Tables = append(report.Tables, table)
	}
	return report, nil
}

// legacyTabVerdict 把三层判定收敛成 verdict。
func legacyTabVerdict(table LegacyTabDamageTable) string {
	switch {
	case len(table.MissingColumns) > 0:
		return LegacyTabVerdictColumnMissing
	case table.Rebuilt && table.DamagedRows > 0:
		return LegacyTabVerdictDamaged
	case table.Rebuilt:
		// 曾重建但无损：新装库（0.0.19~0.0.68 的空表重建）必须落在这里。
		return LegacyTabVerdictRebuiltEmpty
	default:
		return LegacyTabVerdictSafe
	}
}

// legacyTabMissingColumns 返回 spec.RequiredColumns 里不存在的列。
func legacyTabMissingColumns(spec LegacyTabDamageSpec, columns map[string]bool) []string {
	missing := make([]string, 0, len(spec.RequiredColumns))
	for _, column := range spec.RequiredColumns {
		if !columns[column] {
			missing = append(missing, column)
		}
	}
	return missing
}

// SampleLegacyTabKeys 采样 where 命中的行，返回「列=脱敏值」形式的键摘要。
//
// 只读、最多 limit 行；where 为空时取全表前 limit 行。表名/列名都来自本包的
// 常量配置（不接受外部输入），不存在 SQL 注入面。
//
// 所有字符串值一律脱敏：示例键的作用是让管理员认出「大概是哪几条」，不该把
// 路径、URL、邀请码、cookie 这类内容写进报告或日志。
func SampleLegacyTabKeys(db *gorm.DB, table string, keyColumns []string, where string, limit int) ([]string, error) {
	result := []string{}
	if len(keyColumns) == 0 {
		return result, nil
	}
	exists, _, err := legacyTabTableDDL(db, table)
	if err != nil || !exists {
		return result, err
	}
	columns, _, err := legacyTabTableColumns(db, table)
	if err != nil {
		return result, err
	}
	keys := make([]string, 0, len(keyColumns))
	for _, column := range keyColumns {
		if columns[column] {
			keys = append(keys, column)
		}
	}
	if len(keys) == 0 {
		return result, nil
	}
	if limit <= 0 {
		limit = legacyTabSampleKeyLimit
	}
	query := "SELECT " + strings.Join(keys, ", ") + " FROM " + table
	if where != "" {
		query += " WHERE " + where
	}
	query += fmt.Sprintf(" ORDER BY rowid LIMIT %d", limit)
	rows, err := db.Raw(query).Rows()
	if err != nil {
		return nil, fmt.Errorf("sample keys of %s failed: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		values := make([]any, len(keys))
		pointers := make([]any, len(keys))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, fmt.Errorf("scan sample keys of %s failed: %w", table, err)
		}
		parts := make([]string, len(keys))
		for i, key := range keys {
			parts[i] = key + "=" + MaskLegacyTabSampleValue(values[i])
		}
		result = append(result, strings.Join(parts, ","))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sample keys of %s failed: %w", table, err)
	}
	return result, nil
}

// MaskLegacyTabSampleValue 把采样值转成脱敏摘要。
//
// 数值直接给（不是凭据），字符串只保留首尾各两字节，NULL 明确写出来——受损行
// 的哨兵列本来就是 NULL，这个信息对判读很重要。
func MaskLegacyTabSampleValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return "NULL"
	case []byte:
		return maskLegacyTabSampleString(string(typed))
	case string:
		return maskLegacyTabSampleString(typed)
	case bool:
		if typed {
			return "1"
		}
		return "0"
	case int64, int, float64:
		return fmt.Sprint(typed)
	default:
		return maskLegacyTabSampleString(fmt.Sprint(typed))
	}
}

func maskLegacyTabSampleString(value string) string {
	runes := []rune(value)
	switch {
	case len(runes) == 0:
		return ""
	case len(runes) <= 8:
		// 短值（邀请码片段、状态枚举一类）保留首尾也会暴露大半个内容，整体隐去。
		return "***"
	default:
		return string(runes[:2]) + "***" + string(runes[len(runes)-2:])
	}
}

// DetectLegacyV48Damage 是本次任务两张表的便捷入口（供管理端与将来的前端提示）。
func DetectLegacyV48Damage(db *gorm.DB) (*LegacyTabDamageReport, error) {
	return DetectLegacyTabDamage(db, LegacyV48DamageSpecs())
}

// legacyTabDDLRebuilt 判断建表语句是不是驱动 recreateTable 的产物。
// 驱动生成的是 `CREATE TABLE "name" (...)`（表名带双引号、通常单行）；
// sqlite 规范化后的原始语句是 `CREATE TABLE name (` 或反引号形式。
func legacyTabDDLRebuilt(ddl string) bool {
	return strings.HasPrefix(strings.TrimSpace(ddl), `CREATE TABLE "`)
}

// LegacyV48UnbreakStep 是一条 T0 语句的执行结果。
type LegacyV48UnbreakStep struct {
	Name         string `json:"name"`
	RowsAffected int64  `json:"rows_affected"`
}

// LegacyV48UnbreakResult 是 T0（解故障 + 本地可推断默认值）的结果。
// AccountRows/InviteRows 是各自所有语句受影响行数之和（同一行可能被多条语句修到）。
type LegacyV48UnbreakResult struct {
	AccountRows int64                  `json:"account_rows"`
	InviteRows  int64                  `json:"invite_rows"`
	Steps       []LegacyV48UnbreakStep `json:"steps"`
}

// UnbreakLegacyV48Damage 执行 T0：纯 SQL、只填 NULL、可反复执行。
//
// 除之前的 display_name / account_name / account_user_name / updated_at /
// invites 时间锚点外，这次按体检结论补齐所有「非指针 Go 类型但可能是 NULL」的列：
// v48 之后被重建过的表里，cookie / account_user_id / emby_user_name / granules /
// invite_quota / inviter_emby_user_id / checkin_streak / max_uses 等也可能是 NULL。
// 注意措辞：GORM 的 Find/First 对 NULL 是宽容的（扫成零值，不报错，见
// legacy_v48_tolerance_test.go）；只有裸 database/sql 扫描 *string / *time.Time
// 才会报 converting NULL。T0 的意义是保证这些非指针列不是 NULL，避免任何裸扫描
// 路径（报表、导出一类）踩坑。
//
// emby_user_id 是例外：它有唯一索引，不能填空串（多行空串会撞唯一约束），
// 也没有本地可推断来源，所以 T0 保留 NULL，需由管理端按配置/播放会话/Emby
// 回填（internal/database/legacy_v48_report.go）。
//
// 明确不碰：
//   - 可空指针列（expires_at@accounts / bound_at / last_login_at / used_at /
//     account_expiry_date）：NULL 是合法值；
//   - enabled 只在 NULL 时补 1（全仓没有代码写 false，非 NULL 一律不动）；
//   - emby_user_id / emby_user_name / cookie / account_user_id / account_name /
//     account_user_name 不回填业务值（需要配置/播放会话/Emby 推断，放管理端
//     apply），这里只保证它们不是 NULL；
//   - 其它表（emby_user_ban_states / remote_file_cache / api_request_logs /
//     share_transfer_snapshots / organizer_records 等）不在本任务范围。
func UnbreakLegacyV48Damage(db *gorm.DB) (LegacyV48UnbreakResult, error) {
	result := LegacyV48UnbreakResult{Steps: []LegacyV48UnbreakStep{}}

	accountColumns, accountExists, err := legacyTabTableColumns(db, legacyV48AccountsTable)
	if err != nil {
		return result, err
	}
	if accountExists {
		// 先补时间锚点：updated_at 依赖 created_at，created_at 再依赖 updated_at，
		// 两步即可保证两者都非 NULL。
		updatedAtSQL := "UPDATE " + legacyV48AccountsTable + " SET updated_at = CURRENT_TIMESTAMP WHERE updated_at IS NULL"
		if accountColumns["created_at"] {
			updatedAtSQL = "UPDATE " + legacyV48AccountsTable +
				" SET updated_at = COALESCE(created_at, CURRENT_TIMESTAMP) WHERE updated_at IS NULL"
		}
		createdAtSQL := "UPDATE " + legacyV48AccountsTable + " SET created_at = CURRENT_TIMESTAMP WHERE created_at IS NULL"
		if accountColumns["updated_at"] {
			createdAtSQL = "UPDATE " + legacyV48AccountsTable +
				" SET created_at = COALESCE(updated_at, CURRENT_TIMESTAMP) WHERE created_at IS NULL"
		}
		displayNameSQL := "UPDATE " + legacyV48AccountsTable + " SET display_name = '' WHERE display_name IS NULL"
		if accountColumns["emby_user_name"] {
			displayNameSQL = "UPDATE " + legacyV48AccountsTable +
				" SET display_name = COALESCE(emby_user_name, '') WHERE display_name IS NULL"
		}

		type unbreakStatement struct {
			name   string
			column string
			query  string
		}
		statements := []unbreakStatement{
			{name: "accounts.updated_at", column: "updated_at", query: updatedAtSQL},
			{name: "accounts.created_at", column: "created_at", query: createdAtSQL},
			{name: "accounts.display_name", column: "display_name", query: displayNameSQL},
		}
		for _, column := range []string{
			"emby_user_name", "cookie", "account_name", "account_user_name", "account_user_id",
			"email", "avatar_url", "theme", "ui_theme", "inviter_emby_user_id", "last_checkin_date",
		} {
			statements = append(statements, unbreakStatement{
				name:   "accounts." + column,
				column: column,
				query:  "UPDATE " + legacyV48AccountsTable + " SET " + column + " = '' WHERE " + column + " IS NULL",
			})
		}
		statements = append(statements,
			unbreakStatement{
				name:   "accounts.role",
				column: "role",
				query:  "UPDATE " + legacyV48AccountsTable + " SET role = 'user' WHERE role IS NULL",
			},
			unbreakStatement{
				name:   "accounts.enabled",
				column: "enabled",
				query:  "UPDATE " + legacyV48AccountsTable + " SET enabled = 1 WHERE enabled IS NULL",
			},
			unbreakStatement{
				name:   "accounts.never_expires",
				column: "never_expires",
				query:  "UPDATE " + legacyV48AccountsTable + " SET never_expires = 0 WHERE never_expires IS NULL",
			},
		)
		for _, column := range []string{"ip_threshold", "granules", "invite_quota", "checkin_streak"} {
			statements = append(statements, unbreakStatement{
				name:   "accounts." + column,
				column: column,
				query:  "UPDATE " + legacyV48AccountsTable + " SET " + column + " = 0 WHERE " + column + " IS NULL",
			})
		}

		for _, statement := range statements {
			if !accountColumns[statement.column] {
				continue
			}
			affected, err := legacyTabExec(db, statement.query)
			if err != nil {
				return result, err
			}
			result.AccountRows += affected
			result.Steps = append(result.Steps, LegacyV48UnbreakStep{Name: statement.name, RowsAffected: affected})
		}
	}

	inviteColumns, inviteExists, err := legacyTabTableColumns(db, legacyV48InvitesTable)
	if err != nil {
		return result, err
	}
	if inviteExists {
		type unbreakStatement struct {
			name   string
			column string
			query  string
		}
		createdAtSQL := "UPDATE " + legacyV48InvitesTable + " SET created_at = CURRENT_TIMESTAMP WHERE created_at IS NULL"
		if inviteColumns["updated_at"] {
			createdAtSQL = "UPDATE " + legacyV48InvitesTable +
				" SET created_at = COALESCE(updated_at, CURRENT_TIMESTAMP) WHERE created_at IS NULL"
		}
		updatedAtSQL := "UPDATE " + legacyV48InvitesTable + " SET updated_at = CURRENT_TIMESTAMP WHERE updated_at IS NULL"
		if inviteColumns["created_at"] {
			updatedAtSQL = "UPDATE " + legacyV48InvitesTable +
				" SET updated_at = COALESCE(created_at, CURRENT_TIMESTAMP) WHERE updated_at IS NULL"
		}

		statements := []unbreakStatement{
			// 先失效、再补时间：失效条件必须依赖 still-NULL 的 expires_at/created_at。
			{
				name:   "invites.is_active",
				column: "is_active",
				query:  "UPDATE " + legacyV48InvitesTable + " SET is_active = 0 WHERE expires_at IS NULL OR created_at IS NULL",
			},
			{
				name:   "invites.expires_at",
				column: "expires_at",
				query: "UPDATE " + legacyV48InvitesTable + " SET expires_at = '" + legacyV48ExpiredAt +
					"' WHERE expires_at IS NULL",
			},
			{name: "invites.created_at", column: "created_at", query: createdAtSQL},
			{name: "invites.updated_at", column: "updated_at", query: updatedAtSQL},
			{
				name:   "invites.is_active_null",
				column: "is_active",
				query:  "UPDATE " + legacyV48InvitesTable + " SET is_active = 0 WHERE is_active IS NULL",
			},
			{
				name:   "invites.max_uses",
				column: "max_uses",
				query:  "UPDATE " + legacyV48InvitesTable + " SET max_uses = 1 WHERE max_uses IS NULL",
			},
			{
				name:   "invites.used_count",
				column: "used_count",
				query:  "UPDATE " + legacyV48InvitesTable + " SET used_count = 0 WHERE used_count IS NULL",
			},
		}
		for _, column := range []string{"group_id", "created_by", "inviter_emby_user_id", "invitee_emby_user_id"} {
			statements = append(statements, unbreakStatement{
				name:   "invites." + column,
				column: column,
				query:  "UPDATE " + legacyV48InvitesTable + " SET " + column + " = '' WHERE " + column + " IS NULL",
			})
		}
		statements = append(statements, unbreakStatement{
			name:   "invites.cost_granules",
			column: "cost_granules",
			query:  "UPDATE " + legacyV48InvitesTable + " SET cost_granules = 0 WHERE cost_granules IS NULL",
		})

		for _, statement := range statements {
			if !inviteColumns[statement.column] {
				continue
			}
			if statement.name == "invites.is_active" && (!inviteColumns["expires_at"] || !inviteColumns["created_at"]) {
				// 失效条件依赖两列同时存在；列不全说明不是 v26 的表形态，跳过。
				continue
			}
			affected, err := legacyTabExec(db, statement.query)
			if err != nil {
				return result, err
			}
			result.InviteRows += affected
			result.Steps = append(result.Steps, LegacyV48UnbreakStep{Name: statement.name, RowsAffected: affected})
		}
	}

	return result, nil
}

// legacyTabExec 执行一条写语句并返回受影响行数。
func legacyTabExec(db *gorm.DB, query string) (int64, error) {
	tx := db.Exec(query)
	if tx.Error != nil {
		return 0, fmt.Errorf("legacy tab repair statement failed: %w", tx.Error)
	}
	return tx.RowsAffected, nil
}

// legacyTabCount 执行一条 COUNT 查询。
func legacyTabCount(db *gorm.DB, query string, args ...any) (int64, error) {
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		return 0, fmt.Errorf("legacy tab damage count failed: %w", err)
	}
	return count, nil
}

// legacyTabTableDDL 返回表是否存在及其 sqlite_master.sql。
func legacyTabTableDDL(db *gorm.DB, table string) (bool, string, error) {
	var ddl string
	err := db.Raw("SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&ddl).Error
	if err != nil {
		return false, "", fmt.Errorf("read ddl of %s failed: %w", table, err)
	}
	return ddl != "", ddl, nil
}

// legacyTabTableColumns 通过 pragma_table_info 读取真实列名，并返回表是否存在。
func legacyTabTableColumns(db *gorm.DB, table string) (map[string]bool, bool, error) {
	exists, _, err := legacyTabTableDDL(db, table)
	if err != nil || !exists {
		return map[string]bool{}, false, err
	}
	var names []string
	if err := db.Raw("SELECT name FROM pragma_table_info(?)", table).Scan(&names).Error; err != nil {
		return nil, false, fmt.Errorf("read columns of %s failed: %w", table, err)
	}
	columns := make(map[string]bool, len(names))
	for _, name := range names {
		columns[name] = true
	}
	return columns, true, nil
}
