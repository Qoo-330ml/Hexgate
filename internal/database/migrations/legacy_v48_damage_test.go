package migrations

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// 这组用例覆盖「制表符建表 + AutoMigrate 重建」事故的检测与 T0 解故障。
//
// 损坏形态都用直接 SQL 构造，不依赖 GORM 的 recreateTable 复现——我们复现的是
// 「驱动重建之后留在库里的值形态」：被合并掉的列变成 NULL、invites 的时间锚点
// 变成 NULL 且 is_active 被 DEFAULT true 复活。检测的第一层依赖 sqlite_master.sql
// 前缀，所以「重建过」的表必须用 `CREATE TABLE "name" (...)` 的引号形态创建，
// 这正是驱动 recreateTable 生成的 DDL 形态。

// rebuiltEmbyUserAccountsDDL 是驱动 recreateTable 之后的形态（表名带双引号、
// 单行扁平化），列覆盖到 v51；全部可空以便构造损坏值。
const rebuiltEmbyUserAccountsDDL = `
CREATE TABLE "emby_user_accounts" (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	emby_user_id TEXT,
	emby_user_name TEXT,
	display_name TEXT,
	role TEXT DEFAULT 'user',
	enabled BOOLEAN DEFAULT true,
	cookie TEXT,
	account_name TEXT,
	account_user_id TEXT,
	account_user_name TEXT,
	bound_at DATETIME,
	last_login_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME,
	expires_at DATETIME,
	never_expires BOOLEAN DEFAULT false,
	ip_threshold INTEGER DEFAULT 0,
	granules INTEGER DEFAULT 0,
	inviter_emby_user_id TEXT,
	last_checkin_date TEXT,
	checkin_streak INTEGER DEFAULT 0,
	invite_quota INTEGER DEFAULT 0,
	email TEXT,
	avatar_url TEXT,
	theme TEXT,
	ui_theme TEXT
);`

const rebuiltEmbyInvitesDDL = `
CREATE TABLE "emby_invites" (
	code TEXT PRIMARY KEY,
	expires_at DATETIME,
	max_uses INTEGER,
	used_count INTEGER DEFAULT 0,
	group_id TEXT,
	is_active BOOLEAN DEFAULT true,
	created_by TEXT,
	created_at DATETIME,
	updated_at DATETIME,
	used_at DATETIME,
	account_expiry_date DATETIME,
	inviter_emby_user_id TEXT,
	invitee_emby_user_id TEXT,
	cost_granules INTEGER DEFAULT 0
);`

func createRebuiltLegacyV48Tables(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, ddl := range []string{rebuiltEmbyUserAccountsDDL, rebuiltEmbyInvitesDDL} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("create rebuilt legacy table: %v", err)
		}
	}
}

func legacyV48Text(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Raw(query, args...).Rows()
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("query %q returned no rows", query)
	}
	var value any
	if err := rows.Scan(&value); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	switch typed := value.(type) {
	case nil:
		return ""
	case bool:
		if typed {
			return "1"
		}
		return "0"
	case []byte:
		return string(typed)
	case string:
		return typed
	default:
		return fmt.Sprint(typed)
	}
}

func legacyV48Int(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	value := legacyV48Text(t, db, query, args...)
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		t.Fatalf("query %q returned %q, not an integer", query, value)
	}
	return parsed
}

func legacyV48IsNull(t *testing.T, db *gorm.DB, table, column, where string, args ...any) bool {
	t.Helper()
	query := "SELECT COUNT(*) FROM " + table + " WHERE " + column + " IS NULL"
	if where != "" {
		query += " AND " + where
	}
	return legacyV48Int(t, db, query, args...) > 0
}

func TestDetectLegacyTabDamageIsTableDrivenAndNeedsRebuiltDDL(t *testing.T) {
	db := openMigrationsTestDB(t)

	// 空库：表都不存在，检测不能报错或误报。
	report, err := DetectLegacyV48Damage(db)
	if err != nil {
		t.Fatalf("detect on empty database: %v", err)
	}
	if report.Detected() || len(report.RebuiltTables()) != 0 {
		t.Fatalf("empty database reported damage: %+v", report)
	}
	accountsTable := report.DamageTable(legacyV48AccountsTable)
	if accountsTable.Exists {
		t.Fatal("emby_user_accounts should not exist on an empty database")
	}

	// 非重建表（原始 DDL 形态）：即使数据里有 NULL 也不进入数据检测。
	if err := db.Exec(`CREATE TABLE emby_user_accounts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		emby_user_id TEXT,
		emby_user_name TEXT,
		display_name TEXT,
		role TEXT,
		created_at DATETIME,
		updated_at DATETIME
	)`).Error; err != nil {
		t.Fatalf("create non-rebuilt table: %v", err)
	}
	if err := db.Exec(`INSERT INTO emby_user_accounts (emby_user_id, emby_user_name, display_name)
		VALUES (NULL, NULL, NULL)`).Error; err != nil {
		t.Fatalf("seed non-rebuilt row: %v", err)
	}
	report, err = DetectLegacyV48Damage(db)
	if err != nil {
		t.Fatalf("detect on non-rebuilt table: %v", err)
	}
	accountsTable = report.DamageTable(legacyV48AccountsTable)
	if accountsTable.Rebuilt || accountsTable.DamagedRows != 0 {
		t.Fatalf("non-rebuilt table must be skipped, got %+v", accountsTable)
	}

	// 重建过但数据健康（新装库）：必须判为「曾重建但无损失」。
	if err := db.Exec(`DROP TABLE emby_user_accounts`).Error; err != nil {
		t.Fatalf("drop table: %v", err)
	}
	createRebuiltLegacyV48Tables(t, db)
	if err := db.Exec(`INSERT INTO emby_user_accounts
		(emby_user_id, emby_user_name, display_name, role, created_at, updated_at, never_expires, ip_threshold, granules)
		VALUES ('uid-1', 'neo', 'neo', 'user', '2026-01-01 00:00:00', '2026-01-02 00:00:00', 0, 0, 0)`).Error; err != nil {
		t.Fatalf("seed healthy row: %v", err)
	}
	if err := db.Exec(`INSERT INTO emby_invites
		(code, expires_at, max_uses, used_count, is_active, created_at, updated_at)
		VALUES ('inv-healthy', '2030-01-01 00:00:00', 1, 0, 1, '2029-01-01 00:00:00', '2029-01-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed healthy invite: %v", err)
	}
	report, err = DetectLegacyV48Damage(db)
	if err != nil {
		t.Fatalf("detect on rebuilt healthy database: %v", err)
	}
	if report.Detected() {
		t.Fatalf("new-install (rebuilt but healthy) database reported damage: %+v", report)
	}
	if len(report.RebuiltTables()) != 2 {
		t.Fatalf("rebuilt tables = %v, want both v48 tables", report.RebuiltTables())
	}

	// 表驱动：追加一张自定义表只需加一条 spec。
	if err := db.Exec(`CREATE TABLE "custom_legacy_table" (id INTEGER PRIMARY KEY, sentinel TEXT, note TEXT)`).Error; err != nil {
		t.Fatalf("create custom table: %v", err)
	}
	if err := db.Exec(`INSERT INTO custom_legacy_table (sentinel) VALUES (NULL)`).Error; err != nil {
		t.Fatalf("seed custom table: %v", err)
	}
	custom, err := DetectLegacyTabDamage(db, append(LegacyV48DamageSpecs(), LegacyTabDamageSpec{
		Table: "custom_legacy_table", Sentinels: []string{"sentinel"},
	}))
	if err != nil {
		t.Fatalf("detect with custom spec: %v", err)
	}
	customTable := custom.DamageTable("custom_legacy_table")
	if !customTable.Rebuilt || customTable.DamagedRows != 1 {
		t.Fatalf("custom table detection = %+v, want rebuilt with 1 damaged row", customTable)
	}
}

func TestDetectLegacyV48DamageReportsDamagedRows(t *testing.T) {
	db := openMigrationsTestDB(t)
	createRebuiltLegacyV48Tables(t, db)

	if err := db.Exec(`INSERT INTO emby_user_accounts
		(emby_user_id, emby_user_name, display_name, role, created_at, updated_at)
		VALUES ('uid-healthy', 'healthy', 'Healthy', 'user', '2026-01-01 00:00:00', '2026-01-02 00:00:00'),
		       (NULL, NULL, NULL, 'admin', '2026-01-01 00:00:00', NULL)`).Error; err != nil {
		t.Fatalf("seed accounts: %v", err)
	}
	if err := db.Exec(`INSERT INTO emby_invites
		(code, expires_at, max_uses, used_count, is_active, created_at, updated_at)
		VALUES ('inv-healthy', '2030-01-01 00:00:00', 1, 0, 1, '2029-01-01 00:00:00', '2029-01-01 00:00:00'),
		       ('inv-damaged', NULL, 1, 0, 1, NULL, '2026-06-11 00:00:00')`).Error; err != nil {
		t.Fatalf("seed invites: %v", err)
	}

	report, err := DetectLegacyV48Damage(db)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	accounts := report.DamageTable(legacyV48AccountsTable)
	if accounts.DamagedRows != 1 {
		t.Fatalf("accounts damaged rows = %d, want 1 (%+v)", accounts.DamagedRows, accounts)
	}
	nulls := map[string]int64{}
	for _, sentinel := range accounts.Sentinels {
		nulls[sentinel.Column] = sentinel.NullRows
	}
	if nulls["emby_user_id"] != 1 || nulls["emby_user_name"] != 1 || nulls["display_name"] != 1 || nulls["updated_at"] != 1 {
		t.Fatalf("account sentinel nulls = %+v", nulls)
	}
	invites := report.DamageTable(legacyV48InvitesTable)
	if invites.DamagedRows != 1 || invites.Exists != true || !invites.Rebuilt {
		t.Fatalf("invites damage = %+v", invites)
	}
	if !report.Detected() || report.DamagedRows() != 2 {
		t.Fatalf("report = %+v, want detected with 2 damaged rows", report)
	}
}

func TestUnbreakLegacyV48DamageIsIdempotentAndPreservesValues(t *testing.T) {
	db := openMigrationsTestDB(t)
	createRebuiltLegacyV48Tables(t, db)

	// 行 A：display_name 是用户自定义的（非 NULL），其余若干列按重建后的形态丢成 NULL。
	if err := db.Exec(`INSERT INTO emby_user_accounts
		(id, emby_user_id, emby_user_name, display_name, role, enabled, cookie, account_name,
		 account_user_id, account_user_name, bound_at, created_at, updated_at,
		 expires_at, never_expires, ip_threshold, granules, invite_quota, checkin_streak)
		VALUES (1, NULL, NULL, 'Neo自定义', 'admin', 0, NULL, NULL, NULL, NULL,
		        '2026-01-02 03:04:05', '2025-12-01 00:00:00', NULL,
		        '2026-07-01 00:00:00', 1, 3, NULL, NULL, NULL)`).Error; err != nil {
		t.Fatalf("seed account A: %v", err)
	}
	// 行 B：连 display_name 也被清空，T0 应回填 emby_user_name（这里也为空 → 空串）。
	if err := db.Exec(`INSERT INTO emby_user_accounts
		(id, emby_user_id, emby_user_name, display_name, role, enabled, cookie, account_name,
		 account_user_id, account_user_name, created_at, updated_at,
		 expires_at, never_expires, ip_threshold)
		VALUES (2, NULL, 'trinity', NULL, 'user', NULL, NULL, NULL, NULL, NULL,
		        NULL, NULL, NULL, NULL, NULL)`).Error; err != nil {
		t.Fatalf("seed account B: %v", err)
	}
	// 老邀请：时间锚点被清空、is_active 被 DEFAULT true 复活、可空 int 列变 NULL。
	if err := db.Exec(`INSERT INTO emby_invites
		(code, expires_at, max_uses, used_count, group_id, is_active, created_by, created_at,
		 updated_at, used_at, inviter_emby_user_id, invitee_emby_user_id, cost_granules)
		VALUES ('INV-old', NULL, NULL, NULL, NULL, 1, NULL, NULL, '2026-06-11 00:00:00', NULL,
		        NULL, NULL, NULL)`).Error; err != nil {
		t.Fatalf("seed damaged invite: %v", err)
	}
	// 健康邀请：不能被 T0 碰。
	if err := db.Exec(`INSERT INTO emby_invites
		(code, expires_at, max_uses, used_count, group_id, is_active, created_by, created_at, updated_at, used_at)
		VALUES ('INV-new', '2030-01-01 00:00:00', 1, 0, 'grp-1', 1, 'admin',
		        '2029-01-01 00:00:00', '2029-01-01 00:00:00', NULL)`).Error; err != nil {
		t.Fatalf("seed healthy invite: %v", err)
	}

	result, err := UnbreakLegacyV48Damage(db)
	if err != nil {
		t.Fatalf("unbreak: %v", err)
	}
	if len(result.Steps) == 0 || result.AccountRows == 0 || result.InviteRows == 0 {
		t.Fatalf("unexpected unbreak result: %+v", result)
	}

	// 自定义 display_name 未被覆盖；NULL display_name 回填 emby_user_name。
	if got := legacyV48Text(t, db, "SELECT display_name FROM emby_user_accounts WHERE id = 1"); got != "Neo自定义" {
		t.Fatalf("custom display_name was overwritten: %q", got)
	}
	if got := legacyV48Text(t, db, "SELECT display_name FROM emby_user_accounts WHERE id = 2"); got != "trinity" {
		t.Fatalf("null display_name = %q, want emby_user_name fallback", got)
	}

	// 所有非指针列都不再是 NULL（否则 database/sql 扫描会报错）。
	// emby_user_id 故意不填：需要配置/播放会话/Emby 推断，交给管理端 apply。
	for _, column := range []string{
		"emby_user_name", "display_name", "role", "enabled", "cookie",
		"account_name", "account_user_id", "account_user_name", "created_at", "updated_at",
		"never_expires", "ip_threshold", "granules", "inviter_emby_user_id",
		"last_checkin_date", "checkin_streak", "invite_quota", "email", "avatar_url", "theme", "ui_theme",
	} {
		if legacyV48IsNull(t, db, "emby_user_accounts", column, "") {
			t.Fatalf("emby_user_accounts.%s is still NULL after T0", column)
		}
	}
	// 明确不动的列。
	if got := legacyV48Int(t, db, "SELECT enabled FROM emby_user_accounts WHERE id = 1"); got != 0 {
		t.Fatalf("enabled was changed to %d, want untouched 0", got)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(expires_at AS TEXT),'') FROM emby_user_accounts WHERE id = 1"); got != "2026-07-01 00:00:00" {
		t.Fatalf("accounts.expires_at = %q, want untouched", got)
	}
	if got := legacyV48Int(t, db, "SELECT never_expires FROM emby_user_accounts WHERE id = 1"); got != 1 {
		t.Fatalf("never_expires = %d, want untouched 1", got)
	}
	if got := legacyV48Int(t, db, "SELECT ip_threshold FROM emby_user_accounts WHERE id = 1"); got != 3 {
		t.Fatalf("ip_threshold = %d, want untouched 3", got)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(updated_at AS TEXT),'') FROM emby_user_accounts WHERE id = 2"); got == "" {
		t.Fatal("updated_at is still NULL")
	}

	// 老邀请：is_active=0 + expires_at 过去时间 + created_at 用 updated_at 近似。
	if got := legacyV48Int(t, db, "SELECT is_active FROM emby_invites WHERE code = 'INV-old'"); got != 0 {
		t.Fatalf("damaged invite is_active = %d, want 0", got)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(expires_at AS TEXT),'') FROM emby_invites WHERE code = 'INV-old'"); got != legacyV48ExpiredAt {
		t.Fatalf("damaged invite expires_at = %q, want %q", got, legacyV48ExpiredAt)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(created_at AS TEXT),'') FROM emby_invites WHERE code = 'INV-old'"); got != "2026-06-11 00:00:00" {
		t.Fatalf("damaged invite created_at = %q, want updated_at", got)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(used_at AS TEXT),'<null>') FROM emby_invites WHERE code = 'INV-old'"); got != "<null>" {
		t.Fatalf("used_at = %q, want still NULL", got)
	}
	for _, column := range []string{"max_uses", "used_count", "group_id", "created_by", "created_at", "updated_at", "inviter_emby_user_id", "invitee_emby_user_id", "cost_granules", "is_active"} {
		if legacyV48IsNull(t, db, "emby_invites", column, "code = 'INV-old'") {
			t.Fatalf("emby_invites.%s is still NULL after T0", column)
		}
	}
	// 健康邀请一字未改。
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(expires_at AS TEXT),'') FROM emby_invites WHERE code = 'INV-new'"); got != "2030-01-01 00:00:00" {
		t.Fatalf("healthy invite expires_at was changed: %q", got)
	}
	if got := legacyV48Int(t, db, "SELECT is_active FROM emby_invites WHERE code = 'INV-new'"); got != 1 {
		t.Fatalf("healthy invite is_active was changed: %d", got)
	}

	// 修复后的老邀请一定不可兑换：Consume 的三条件同时不满足。
	consumable := legacyV48Int(t, db, `SELECT COUNT(*) FROM emby_invites
		WHERE code = 'INV-old' AND is_active = 1 AND used_count < max_uses AND expires_at > datetime('now')`)
	if consumable != 0 {
		t.Fatalf("repaired old invite is still consumable (count=%d)", consumable)
	}

	// 幂等：第二次执行 byte-for-byte 不改任何 schema/行数据，affected 全为 0。
	beforeSchema, beforeRows := snapshotDatabase(t, db)
	second, err := UnbreakLegacyV48Damage(db)
	if err != nil {
		t.Fatalf("second unbreak: %v", err)
	}
	afterSchema, afterRows := snapshotDatabase(t, db)
	assertSnapshotUnchanged(t, "T0 re-run", beforeSchema, beforeRows, afterSchema, afterRows)
	for _, step := range second.Steps {
		if step.RowsAffected != 0 {
			t.Fatalf("second run of %s affected %d rows, want 0", step.Name, step.RowsAffected)
		}
	}
}

// TestV59RepairV48DataLossMigration 走真实迁移链：先跑到 v58，再把两张表替换成
// 「被驱动重建过」的 DDL 与损坏值形态（模拟从 ≤0.0.18 升级上来的库），再跑 v59。
func TestV59RepairV48DataLossMigration(t *testing.T) {
	db := openMigrationsTestDB(t)
	for _, mg := range All() {
		if mg.Version >= 59 {
			break
		}
		if err := mg.Up(db); err != nil {
			t.Fatalf("migration v%d (%s) failed: %v", mg.Version, mg.Name, err)
		}
	}

	// 用 recreateTable 的 DDL 形态替换两张表（真实事故里就是被重建过）。
	if err := db.Exec(`DROP TABLE emby_user_accounts`).Error; err != nil {
		t.Fatalf("drop accounts: %v", err)
	}
	if err := db.Exec(`DROP TABLE emby_invites`).Error; err != nil {
		t.Fatalf("drop invites: %v", err)
	}
	createRebuiltLegacyV48Tables(t, db)

	if err := db.Exec(`INSERT INTO emby_user_accounts
		(emby_user_id, emby_user_name, display_name, role, enabled, cookie, account_name,
		 account_user_id, account_user_name, bound_at, created_at, updated_at,
		 expires_at, never_expires, ip_threshold, granules)
		VALUES (NULL, NULL, 'Neo自定义', 'admin', 1, NULL, NULL, NULL, NULL,
		        '2026-01-02 03:04:05', '2025-12-01 00:00:00', NULL,
		        '2026-07-01 00:00:00', 1, 3, NULL)`).Error; err != nil {
		t.Fatalf("seed account A: %v", err)
	}
	if err := db.Exec(`INSERT INTO emby_user_accounts
		(emby_user_id, emby_user_name, display_name, role, enabled, cookie, account_name,
		 account_user_id, account_user_name, created_at, updated_at)
		VALUES (NULL, 'trinity', NULL, 'user', 1, NULL, NULL, NULL, NULL, NULL, NULL)`).Error; err != nil {
		t.Fatalf("seed account B: %v", err)
	}
	if err := db.Exec(`INSERT INTO emby_invites
		(code, expires_at, max_uses, used_count, group_id, is_active, created_by, created_at, updated_at, used_at)
		VALUES ('INV-old', NULL, 1, 0, 'grp-1', 1, 'admin', NULL, '2026-06-11 00:00:00', NULL)`).Error; err != nil {
		t.Fatalf("seed damaged invite: %v", err)
	}
	if err := db.Exec(`INSERT INTO emby_invites
		(code, expires_at, max_uses, used_count, group_id, is_active, created_by, created_at, updated_at, used_at)
		VALUES ('INV-new', '2030-01-01 00:00:00', 1, 0, 'grp-1', 1, 'admin',
		        '2029-01-01 00:00:00', '2029-01-01 00:00:00', NULL)`).Error; err != nil {
		t.Fatalf("seed healthy invite: %v", err)
	}

	beforeDDL := tableDDLText(t, db, "emby_user_accounts")
	mg := migrationByVersion(t, 59)
	if mg.Down != nil {
		t.Fatal("v59.Down must be nil (前向归一，不提供回滚)")
	}
	if err := mg.Up(db); err != nil {
		t.Fatalf("migration v59 failed: %v", err)
	}
	afterDDL := tableDDLText(t, db, "emby_user_accounts")
	if afterDDL != beforeDDL {
		t.Fatalf("v59 must not touch table DDL:\nbefore: %s\nafter:  %s", beforeDDL, afterDDL)
	}

	if got := legacyV48Text(t, db, "SELECT display_name FROM emby_user_accounts WHERE role = 'admin'"); got != "Neo自定义" {
		t.Fatalf("custom display_name was overwritten by v59: %q", got)
	}
	if got := legacyV48Text(t, db, "SELECT display_name FROM emby_user_accounts WHERE emby_user_name = 'trinity'"); got != "trinity" {
		t.Fatalf("display_name fallback = %q, want trinity", got)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(expires_at AS TEXT),'') FROM emby_user_accounts WHERE role = 'admin'"); got != "2026-07-01 00:00:00" {
		t.Fatalf("neo.expires_at = %q, want untouched", got)
	}
	if got := legacyV48Int(t, db, "SELECT never_expires FROM emby_user_accounts WHERE role = 'admin'"); got != 1 {
		t.Fatalf("neo.never_expires = %d, want 1", got)
	}
	if got := legacyV48Int(t, db, "SELECT ip_threshold FROM emby_user_accounts WHERE role = 'admin'"); got != 3 {
		t.Fatalf("neo.ip_threshold = %d, want 3", got)
	}
	if got := legacyV48Int(t, db, "SELECT is_active FROM emby_invites WHERE code = 'INV-old'"); got != 0 {
		t.Fatalf("INV-old.is_active = %d, want 0", got)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(expires_at AS TEXT),'') FROM emby_invites WHERE code = 'INV-old'"); got != legacyV48ExpiredAt {
		t.Fatalf("INV-old.expires_at = %q, want %q", got, legacyV48ExpiredAt)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(created_at AS TEXT),'') FROM emby_invites WHERE code = 'INV-old'"); got != "2026-06-11 00:00:00" {
		t.Fatalf("INV-old.created_at = %q, want updated_at", got)
	}
	if got := legacyV48Text(t, db, "SELECT COALESCE(CAST(expires_at AS TEXT),'') FROM emby_invites WHERE code = 'INV-new'"); got != "2030-01-01 00:00:00" {
		t.Fatalf("healthy invite expires_at was changed: %q", got)
	}
	if got := legacyV48Int(t, db, "SELECT is_active FROM emby_invites WHERE code = 'INV-new'"); got != 1 {
		t.Fatalf("healthy invite is_active was changed: %d", got)
	}

	report, err := DetectLegacyV48Damage(db)
	if err != nil {
		t.Fatalf("detect after v59: %v", err)
	}
	accounts := report.DamageTable(legacyV48AccountsTable)
	if accounts.DamagedRows != 2 {
		// emby_user_id 仍为 NULL 是预期的：迁移只做 T0，回填由管理端 apply 执行。
		t.Fatalf("accounts damaged rows after v59 = %d, want 2 (emby_user_id still NULL)", accounts.DamagedRows)
	}

	// 重复执行 v59 幂等。
	beforeSchema, beforeRows := snapshotDatabase(t, db)
	if err := mg.Up(db); err != nil {
		t.Fatalf("re-running v59 failed: %v", err)
	}
	afterSchema, afterRows := snapshotDatabase(t, db)
	assertSnapshotUnchanged(t, "v59 migration re-run", beforeSchema, beforeRows, afterSchema, afterRows)

	if !strings.HasPrefix(legacyV48ExpiredAt, "1970") {
		t.Fatal("legacyV48ExpiredAt is expected to be a past timestamp")
	}
	if time.Now().Before(time.Date(1970, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("system clock is before 1970; test assumption broken")
	}
}
