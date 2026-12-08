package migrations

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// legacySeed 描述「某版迁移建出表后立刻写入的历史行」，用来在后续每一版迁移之后
// 回归「行数据还在、值没被清空」。
type legacySeed struct {
	version int
	table   string
	where   string
	args    []any
	values  map[string]string // 列名 -> 期望值（用 fmt.Sprint 归一化后比较）
}

// allowedColumnDrops 列出被迁移显式、刻意删除的列（v52 删除 aff_code）。
var allowedColumnDrops = map[int]map[string]map[string]bool{
	52: {
		"emby_user_accounts": {"aff_code": true},
		"emby_invites":       {"aff_code": true},
	},
}

func legacyEmbySeeds() []legacySeed {
	return []legacySeed{
		{
			version: 8,
			table:   "emby_user_accounts",
			where:   "emby_user_id = ?",
			args:    []any{"legacy-user"},
			values: map[string]string{
				"emby_user_id":      "legacy-user",
				"emby_user_name":    "legacy-name",
				"display_name":      "legacy-display",
				"role":              "admin",
				"enabled":           "1",
				"cookie":            "legacy-cookie",
				"account_name":      "legacy-account",
				"account_user_id":   "legacy-account-id",
				"account_user_name": "legacy-account-name",
				"created_at":        "2026-01-01 00:00:00",
				"updated_at":        "2026-01-02 00:00:00",
			},
		},
		{
			version: 26,
			table:   "emby_invites",
			where:   "code = ?",
			args:    []any{"legacy-code"},
			values: map[string]string{
				"code":       "legacy-code",
				"max_uses":   "5",
				"used_count": "3",
				"group_id":   "legacy-group",
				"is_active":  "1",
				"created_by": "legacy-operator",
				// v59 会把「expires_at/created_at 为 NULL」的历史邀请统一置失效；
				// 这里给的是健康行形态（两个时间锚点都有值），用来回归
				// 「健康的邀请不会被 v59 误伤」。
				"created_at": "2026-06-10 00:00:00",
				"expires_at": "2030-01-01 00:00:00",
				"updated_at": "2026-06-11 00:00:00",
			},
		},
	}
}

func insertLegacySeed(t *testing.T, db *gorm.DB, seed legacySeed) {
	t.Helper()
	columns := make([]string, 0, len(seed.values))
	for column := range seed.values {
		columns = append(columns, column)
	}
	sort.Strings(columns)
	placeholders := make([]string, len(columns))
	for i := range columns {
		placeholders[i] = "?"
	}
	statement := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
		seed.table, strings.Join(columns, ", "), strings.Join(placeholders, ", "))
	values := make([]any, len(columns))
	for i, column := range columns {
		values[i] = seed.values[column]
	}
	if err := db.Exec(statement, values...).Error; err != nil {
		t.Fatalf("seed %s: %v", seed.table, err)
	}
}

func formatSQLValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return "<null>"
	case []byte:
		return string(typed)
	case bool:
		// 驱动对 BOOLEAN 列会返回 bool，种入时用的是 1/0，统一成 1/0 再比较。
		if typed {
			return "1"
		}
		return "0"
	case time.Time:
		// 驱动会把 DATETIME 列的文本解析成 time.Time；种入时是 SQL 文本，
		// 统一按秒级 UTC 文本比较（快照比较也走这里）。
		return typed.UTC().Format("2006-01-02 15:04:05")
	default:
		return fmt.Sprint(typed)
	}
}

func assertLegacySeed(t *testing.T, db *gorm.DB, seed legacySeed, version int) {
	t.Helper()
	rows, err := db.Raw("SELECT * FROM "+seed.table+" WHERE "+seed.where, seed.args...).Rows()
	if err != nil {
		t.Fatalf("v%d: read %s: %v", version, seed.table, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("v%d: columns of %s: %v", version, seed.table, err)
	}
	if !rows.Next() {
		t.Fatalf("v%d: legacy row in %s disappeared", version, seed.table)
	}
	raw := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range raw {
		pointers[i] = &raw[i]
	}
	if err := rows.Scan(pointers...); err != nil {
		t.Fatalf("v%d: scan %s: %v", version, seed.table, err)
	}
	actual := make(map[string]string, len(columns))
	for i, column := range columns {
		actual[column] = formatSQLValue(raw[i])
	}
	for column, want := range seed.values {
		got, exists := actual[column]
		if !exists {
			// 列被迁移刻意删掉了（见 allowedColumnDrops），不再校验值。
			continue
		}
		if got != want {
			t.Fatalf("v%d: %s.%s = %q, want %q (legacy row was rewritten)", version, seed.table, column, got, want)
		}
	}
}

func snapshotTableColumns(t *testing.T, db *gorm.DB) map[string]map[string]bool {
	t.Helper()
	var tables []string
	if err := db.Raw("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'").Scan(&tables).Error; err != nil {
		t.Fatalf("list tables: %v", err)
	}
	snapshot := make(map[string]map[string]bool, len(tables))
	for _, table := range tables {
		snapshot[table] = columnSet(t, db, table)
	}
	return snapshot
}

// TestStepwiseMigrationsPreserveLegacyColumnsAndRows 从 v1 逐版迁移到最新，每版之后断言：
//  1. 之前存在的表都还在，且列集合不减少（唯一例外是 v52 刻意删除的 aff_code）；
//  2. v8 / v26 建表后写入的历史行，在之后每一版迁移里都还在、值没被清空；
//
// 这条用例覆盖所有 AutoMigrate 调用点（v10/v11/v13/v14/v16/v19/v22/v25/v28/v36/
// v38/v41/v46/v48/v51/v54/v55 等）：「制表符建表 + 列漂移 → 重建表」一旦回归，
// 会在这里以丢列或丢值的形式失败。
func TestStepwiseMigrationsPreserveLegacyColumnsAndRows(t *testing.T) {
	db := openMigrationsTestDB(t)
	seeds := legacyEmbySeeds()

	previousVersion := 0
	for _, mg := range All() {
		if mg.Version <= previousVersion {
			t.Fatalf("migrations are not ordered: v%d after v%d", mg.Version, previousVersion)
		}
		previousVersion = mg.Version

		before := snapshotTableColumns(t, db)
		if err := mg.Up(db); err != nil {
			t.Fatalf("migration v%d (%s) failed: %v", mg.Version, mg.Name, err)
		}

		after := snapshotTableColumns(t, db)
		for table, beforeColumns := range before {
			afterColumns, exists := after[table]
			if !exists {
				t.Fatalf("migration v%d (%s) dropped table %s", mg.Version, mg.Name, table)
			}
			for column := range beforeColumns {
				if afterColumns[column] {
					continue
				}
				if allowedColumnDrops[mg.Version][table][column] {
					continue
				}
				t.Fatalf("migration v%d (%s) dropped column %s.%s (before: %v, after: %v)",
					mg.Version, mg.Name, table, column, sortedKeys(beforeColumns), sortedKeys(afterColumns))
			}
		}

		for _, seed := range seeds {
			if seed.version == mg.Version {
				insertLegacySeed(t, db, seed)
			}
		}
		for _, seed := range seeds {
			if mg.Version > seed.version {
				assertLegacySeed(t, db, seed, mg.Version)
			}
		}
	}
}

func assertSnapshotUnchanged(t *testing.T, context string, beforeSchema, beforeRows, afterSchema, afterRows map[string]string) {
	t.Helper()
	if len(beforeSchema) != len(afterSchema) {
		t.Fatalf("%s: schema objects changed on a re-run: %d -> %d", context, len(beforeSchema), len(afterSchema))
	}
	for name, ddl := range beforeSchema {
		if afterSchema[name] != ddl {
			t.Fatalf("%s: %s changed on a re-run:\nbefore: %s\nafter:  %s", context, name, ddl, afterSchema[name])
		}
	}
	if len(beforeRows) != len(afterRows) {
		t.Fatalf("%s: table set changed on a re-run: %d -> %d", context, len(beforeRows), len(afterRows))
	}
	for table, rows := range beforeRows {
		if afterRows[table] != rows {
			t.Fatalf("%s: rows of %s changed on a re-run:\nbefore: %s\nafter:  %s", context, table, rows, afterRows[table])
		}
	}
}

// snapshotDatabase 同时拍下 sqlite_master（表/索引 DDL）与每张表的行内容。
func snapshotDatabase(t *testing.T, db *gorm.DB) (map[string]string, map[string]string) {
	t.Helper()
	schema := schemaSnapshot(t, db)
	rows := make(map[string]string, len(schema))
	for name := range schema {
		if !strings.HasPrefix(name, "table ") {
			continue
		}
		table := strings.TrimPrefix(name, "table ")
		rows[table] = rowSnapshotText(t, db, table)
	}
	return schema, rows
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// TestAllMigrationsOnEmptyDatabaseAreIdempotent 覆盖「空库一键迁移」：
// 迁移后的表必须同时保留历史列与后续迁移补的列，并且重复执行不会改动任何
// DDL、也不会丢行数据。
//
// 这里只验证「迁移器层面不重复执行 + 一键迁移后列齐全」；真正的「重复执行 Up
// 不产生任何副作用」由 TestRerunningAutoMigrateMigrationsKeepsSchemaAndRows 覆盖。
// （RepairCurrentSchema 的幂等由 internal/database 的
// TestInitStoreOnEmptyDatabaseSucceeds 覆盖，本包不能反向 import 那个包。）
func TestAllMigrationsOnEmptyDatabaseAreIdempotent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	runAll := func() {
		migrator := migration.NewMigrator(db, nil)
		migrator.Register(All()...)
		if err := migrator.Run(); err != nil {
			t.Fatalf("run migrations: %v", err)
		}
	}

	runAll()

	for _, want := range []struct {
		table   string
		columns []string
	}{
		{
			table: "emby_user_accounts",
			columns: []string{
				// v8 建表时的历史列
				"emby_user_id", "emby_user_name", "display_name", "role", "enabled", "cookie",
				"account_name", "account_user_id", "account_user_name", "bound_at", "last_login_at",
				"created_at", "updated_at",
				// v42 / v45 / v48 / v50 / v51 后续补的列
				"expires_at", "never_expires", "ip_threshold", "granules", "inviter_emby_user_id",
				"last_checkin_date", "checkin_streak", "invite_quota", "email", "avatar_url",
				"theme", "ui_theme",
			},
		},
		{
			table: "emby_invites",
			columns: []string{
				"code", "expires_at", "max_uses", "used_count", "group_id", "is_active",
				"created_by", "created_at", "updated_at", "used_at",
				// v44 / v48 后续补的列
				"account_expiry_date", "inviter_emby_user_id", "invitee_emby_user_id", "cost_granules",
			},
		},
	} {
		columns := columnSet(t, db, want.table)
		for _, column := range want.columns {
			if !columns[column] {
				t.Fatalf("%s.%s is missing after a one-shot migration (columns: %v)", want.table, column, sortedKeys(columns))
			}
		}
	}
	if columnSet(t, db, "emby_user_accounts")["aff_code"] {
		t.Fatal("emby_user_accounts.aff_code should be removed by v52")
	}

	// 迁移器层面：已应用版本会被跳过，第二次 Run() 不重复跑迁移、不改 schema。
	// （真正的「重复执行 Up」由 TestRerunningAutoMigrateMigrationsKeepsSchemaAndRows 覆盖。）
	beforeSchema, beforeRows := snapshotDatabase(t, db)
	runAll()
	afterSchema, afterRows := snapshotDatabase(t, db)
	assertSnapshotUnchanged(t, "migrator re-run", beforeSchema, beforeRows, afterSchema, afterRows)
}

// TestRerunningAutoMigrateMigrationsKeepsSchemaAndRows 是「真正重复执行」的回归：
// 对各建一个干净库跑到该版本（因此每版都处于自己正常的 schema 状态），写入历史行，
// 再原地重跑该版本 Up，要求 sqlite_master 与全库行数据一字不差。
//
// 这几版就是排查中要盯的 AutoMigrate 调用点：v48 改 v8/v26 用制表符建的
// emby_user_accounts / emby_invites，v51 再补 emby_user_accounts，v54 补
// download_history，v55 补 subscription 关键字列。v48 子用例在修复前（临时改回
// tx.AutoMigrate 验证过）会以「emby_user_accounts changed on a re-run」失败；
// v51/v54/v55 今天没有漂移，子用例主要钉住「重跑无副作用」，它们的丢列/丢索引
// 回归分别由 TestStepwiseMigrationsPreserveLegacyColumnsAndRows 与
// TestV55KeepsSubscriptionIndexes 覆盖。
func TestRerunningAutoMigrateMigrationsKeepsSchemaAndRows(t *testing.T) {
	cases := []struct {
		version int
		seed    func(t *testing.T, db *gorm.DB)
	}{
		{version: 48, seed: seedLegacyEmbyRowsForRerun},
		{version: 51, seed: seedLegacyEmbyRowsForRerun},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("v%d", tc.version), func(t *testing.T) {
			db := openMigrationsTestDB(t)
			for _, mg := range All() {
				if mg.Version > tc.version {
					break
				}
				if err := mg.Up(db); err != nil {
					t.Fatalf("migration v%d (%s) failed: %v", mg.Version, mg.Name, err)
				}
			}
			tc.seed(t, db)

			beforeSchema, beforeRows := snapshotDatabase(t, db)
			mg := migrationByVersion(t, tc.version)
			if mg.Up == nil {
				t.Fatalf("migration v%d has no Up", tc.version)
			}
			if err := mg.Up(db); err != nil {
				t.Fatalf("re-running migration v%d (%s) failed: %v", tc.version, mg.Name, err)
			}
			afterSchema, afterRows := snapshotDatabase(t, db)
			assertSnapshotUnchanged(t, fmt.Sprintf("v%d re-run", tc.version), beforeSchema, beforeRows, afterSchema, afterRows)
		})
	}
}

func seedLegacyEmbyRowsForRerun(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec(`INSERT INTO emby_user_accounts
		(emby_user_id, emby_user_name, display_name, role, enabled, cookie, account_name, account_user_id, account_user_name)
		VALUES ('rerun-user', 'rerun-name', 'rerun-display', 'admin', 1, 'rerun-cookie',
		        'rerun-account', 'rerun-account-id', 'rerun-account-name')`).Error; err != nil {
		t.Fatalf("seed emby_user_accounts: %v", err)
	}
	if err := db.Exec(`INSERT INTO emby_invites
		(code, max_uses, used_count, group_id, is_active, created_by)
		VALUES ('rerun-code', 5, 3, 'rerun-group', 1, 'rerun-operator')`).Error; err != nil {
		t.Fatalf("seed emby_invites: %v", err)
	}
}

func rowSnapshotText(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	rows, err := db.Raw("SELECT * FROM " + table + " ORDER BY rowid").Rows()
	if err != nil {
		t.Fatalf("read rows of %s: %v", table, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("read columns of %s: %v", table, err)
	}
	var lines []string
	for rows.Next() {
		raw := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range raw {
			pointers[i] = &raw[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatalf("scan rows of %s: %v", table, err)
		}
		values := make([]string, len(columns))
		for i, column := range columns {
			values[i] = column + "=" + formatSQLValue(raw[i])
		}
		lines = append(lines, strings.Join(values, ","))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate rows of %s: %v", table, err)
	}
	return strings.Join(lines, "\n")
}

func schemaSnapshot(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	type row struct {
		Type string
		Name string
		SQL  string
	}
	var rows []row
	if err := db.Raw("SELECT type, name, COALESCE(sql, '') AS sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'").Scan(&rows).Error; err != nil {
		t.Fatalf("snapshot schema: %v", err)
	}
	snapshot := make(map[string]string, len(rows))
	for _, item := range rows {
		snapshot[item.Type+" "+item.Name] = item.SQL
	}
	return snapshot
}

// TestV55KeepsSubscriptionIndexes 覆盖 v55 的次生问题：v55 的模型只声明了
// ID + 两个关键字列，此前用 db.AutoMigrate 会因默认值不一致触发
// AlterColumn → recreateTable，重建后模型没声明的索引全部消失
// （v10 建的 idx_subscription_media_id / _rule_group_id / _status /
// _downloader_id / _next_check_at 五个索引）。
