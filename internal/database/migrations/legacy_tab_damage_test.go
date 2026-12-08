package migrations

import (
	"strings"
	"testing"
)

// 这组用例覆盖「其余 5 张被重建表」的体检（emby_user_accounts / emby_invites
// 已在 legacy_v48_damage_test.go 覆盖）。
//
// 与 v48 的用例一样，损坏形态用直接 SQL 构造：先把表替换成驱动 recreateTable
// 留下的引号 DDL 形态（`CREATE TABLE "name" (...)`），再按「被合并掉的列变 NULL」
// 写入值。DDL 的列与原始建表语句一一对应，来源在每条常量上注明。

// rebuiltBanStatesDDL 来源 internal/database/migrations/v43_add_viewer_billing.go
// 的 emby_user_ban_states 建表语句；表名改成驱动 recreateTable 的双引号形态。
const rebuiltBanStatesDDL = `
CREATE TABLE "emby_user_ban_states" (
	emby_user_id TEXT PRIMARY KEY,
	emby_user_name TEXT,
	reason TEXT,
	active BOOLEAN DEFAULT true,
	message TEXT,
	created_at DATETIME,
	updated_at DATETIME,
	cleared_at DATETIME
);`

// rebuiltShareTransferSnapshotsDDL 来源 v6_add_share_transfer_snapshots.go，
// 加上 v56 追加的 pipeline_job_id。
const rebuiltShareTransferSnapshotsDDL = `
CREATE TABLE "share_transfer_snapshots" (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	share_code TEXT,
	receive_code TEXT,
	save_path TEXT,
	task_index INTEGER,
	top_level_json TEXT,
	files_json TEXT,
	status TEXT,
	skipped_count INTEGER,
	pending_count INTEGER,
	created_at DATETIME,
	updated_at DATETIME,
	pipeline_job_id INTEGER
);`

// rebuiltRemoteFileCacheDDL 来源 v29_add_remote_file_cache.go。
const rebuiltRemoteFileCacheDDL = `
CREATE TABLE "remote_file_cache" (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	driver_name TEXT,
	parent_path TEXT,
	path TEXT,
	file_id TEXT,
	parent_id TEXT,
	name TEXT,
	is_dir BOOLEAN,
	size INTEGER,
	modified_at INTEGER,
	pick_code TEXT,
	sha1 TEXT,
	updated_at DATETIME
);`

// rebuiltAPIRequestLogsDDL 来源 v4_add_api_request_logs.go。
const rebuiltAPIRequestLogsDDL = `
CREATE TABLE "api_request_logs" (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	event_type TEXT,
	category TEXT,
	method TEXT,
	url TEXT,
	status_code INTEGER,
	driver_type TEXT,
	account_name TEXT,
	duration INTEGER,
	is_success INTEGER,
	error_msg TEXT,
	request_size INTEGER,
	response_size INTEGER,
	client_ip TEXT,
	extra TEXT,
	created_at DATETIME
);`

// rebuiltOrganizerRecordsDDL 来源 v7_add_organizer_records.go，加上 v56/v57
// 追加的 pipeline_job_id / remote_file_id / pick_code / sha1 / file_size。
const rebuiltOrganizerRecordsDDL = `
CREATE TABLE "organizer_records" (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	pipeline_job_id INTEGER,
	task_index INTEGER,
	task_name TEXT,
	media_type TEXT,
	status TEXT,
	original_name TEXT,
	original_path TEXT,
	current_path TEXT,
	remote_file_id TEXT,
	pick_code TEXT,
	sha1 TEXT,
	file_size INTEGER,
	target_name TEXT,
	target_path TEXT,
	tmdb_id INTEGER,
	tmdb_title TEXT,
	tmdb_year INTEGER,
	season INTEGER,
	episode INTEGER,
	quality TEXT,
	source TEXT,
	video_codec TEXT,
	message TEXT,
	manual_override BOOLEAN DEFAULT false,
	created_at DATETIME,
	updated_at DATETIME
);`

// rebuiltOrganizerRecordsColumnMissingDDL 是 0.0.25 的签名：AlterColumn 把
// message 与尾部 created_at/updated_at 整段删掉后留下的形态（启动在建索引时失败）。
const rebuiltOrganizerRecordsColumnMissingDDL = `
CREATE TABLE "organizer_records" (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_index INTEGER,
	task_name TEXT,
	media_type TEXT,
	status TEXT,
	original_name TEXT,
	original_path TEXT,
	current_path TEXT,
	target_name TEXT,
	target_path TEXT,
	manual_override BOOLEAN DEFAULT false
);`

func TestLegacyTabDamageSpecsCoverSevenRebuiltTablesOnly(t *testing.T) {
	specs := LegacyTabDamageSpecs()
	want := []string{
		"emby_user_accounts", "emby_invites", "emby_user_ban_states",
		"share_transfer_snapshots", "remote_file_cache", "api_request_logs",
		"organizer_records",
	}
	if len(specs) != len(want) {
		t.Fatalf("specs = %d tables, want %d (其余 19 张安全表不检测)", len(specs), len(want))
	}
	for i, table := range want {
		if specs[i].Table != table {
			t.Fatalf("specs[%d] = %q, want %q", i, specs[i].Table, table)
		}
	}

	// v48 子集保持原样（v59 迁移与管理端 v48-repair 依赖它）。
	v48 := LegacyV48DamageSpecs()
	if len(v48) != 2 || v48[0].Table != "emby_user_accounts" || v48[1].Table != "emby_invites" {
		t.Fatalf("LegacyV48DamageSpecs = %+v, want accounts + invites", v48)
	}

	// 哨兵列白名单 = 各表原始建表 SQL 里的非指针业务列。任何「ALTER ADD COLUMN
	// 追加的列」或「合法可空的指针列」都不允许出现在这里：它们的 NULL 与损坏
	// 不可区分，会误判。这条断言是给将来加表/改列的人看的护栏。
	allowed := map[string][]string{
		"emby_user_accounts":       {"emby_user_id", "emby_user_name", "display_name", "role", "created_at", "updated_at"},
		"emby_invites":             {"expires_at", "created_at"},
		"emby_user_ban_states":     {"emby_user_name", "reason", "message", "created_at", "updated_at"},
		"share_transfer_snapshots": {"share_code", "save_path", "status", "top_level_json", "created_at"},
		"remote_file_cache":        {"driver_name", "path", "file_id", "name", "updated_at"},
		"api_request_logs":         {"event_type", "created_at", "method", "url", "status_code"},
		"organizer_records":        {"created_at", "updated_at", "status", "task_name", "original_path", "target_name"},
	}
	// 这些列在 Go 侧是指针（合法 NULL），永远不能当哨兵。
	pointerColumns := map[string]bool{
		"bound_at": true, "last_login_at": true, "used_at": true, "cleared_at": true,
		"account_expiry_date": true, "paid_at": true,
	}
	for _, spec := range specs {
		valid := map[string]bool{}
		for _, column := range allowed[spec.Table] {
			valid[column] = true
		}
		if len(spec.Sentinels) == 0 {
			t.Fatalf("%s has no sentinels", spec.Table)
		}
		for _, sentinel := range spec.Sentinels {
			if pointerColumns[sentinel] {
				t.Fatalf("%s.%s is a nullable pointer column and must not be a sentinel", spec.Table, sentinel)
			}
			if !valid[sentinel] {
				t.Fatalf("%s.%s is not part of the original CREATE TABLE column set", spec.Table, sentinel)
			}
		}
		if len(spec.SampleKeys) == 0 {
			t.Fatalf("%s has no sample keys (dry-run 需要示例 key)", spec.Table)
		}
	}

	// 只有 organizer_records 需要「先判列是否存在」（0.0.25 的签名是列被删）。
	for _, spec := range specs {
		if spec.Table != "organizer_records" && len(spec.RequiredColumns) > 0 {
			t.Fatalf("%s should not declare required columns", spec.Table)
		}
	}
}

func TestDetectLegacyTabDamageDetectsRemainingRebuiltTables(t *testing.T) {
	db := openMigrationsTestDB(t)
	for _, ddl := range []string{
		rebuiltBanStatesDDL, rebuiltShareTransferSnapshotsDDL, rebuiltRemoteFileCacheDDL,
		rebuiltAPIRequestLogsDDL, rebuiltOrganizerRecordsDDL,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("create rebuilt table: %v", err)
		}
	}

	// 每张表一条「重建后」的行：被合并掉的列全是 NULL。
	if err := db.Exec(`INSERT INTO emby_user_ban_states
		(emby_user_id, emby_user_name, reason, active, message, created_at, updated_at, cleared_at)
		VALUES ('uid-banned', NULL, NULL, 1, NULL, NULL, NULL, '2026-05-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed ban state: %v", err)
	}
	if err := db.Exec(`INSERT INTO share_transfer_snapshots
		(share_code, save_path, task_index, top_level_json, files_json, status, created_at, updated_at)
		VALUES (NULL, NULL, 0, NULL, '[]', NULL, NULL, '2026-06-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	if err := db.Exec(`INSERT INTO remote_file_cache
		(driver_name, path, file_id, name, is_dir, size, updated_at)
		VALUES (NULL, NULL, NULL, NULL, 0, 1024, NULL)`).Error; err != nil {
		t.Fatalf("seed remote cache: %v", err)
	}
	if err := db.Exec(`INSERT INTO api_request_logs
		(event_type, category, method, url, status_code, duration, created_at)
		VALUES (NULL, NULL, NULL, NULL, NULL, 42, NULL)`).Error; err != nil {
		t.Fatalf("seed api log: %v", err)
	}
	if err := db.Exec(`INSERT INTO organizer_records
		(task_index, task_name, media_type, status, original_path, target_name, message,
		 manual_override, created_at, updated_at)
		VALUES (0, NULL, NULL, NULL, NULL, NULL, NULL, 0, NULL, NULL)`).Error; err != nil {
		t.Fatalf("seed organizer record: %v", err)
	}

	report, err := DetectLegacyTabDamage(db, LegacyTabDamageSpecs())
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	for _, table := range []string{
		"emby_user_ban_states", "share_transfer_snapshots", "remote_file_cache",
		"api_request_logs", "organizer_records",
	} {
		item := report.DamageTable(table)
		if item.Verdict != LegacyTabVerdictDamaged {
			t.Fatalf("%s verdict = %q (%+v), want damaged", table, item.Verdict, item)
		}
		if item.DamagedRows != 1 {
			t.Fatalf("%s damaged rows = %d, want 1", table, item.DamagedRows)
		}
		if len(item.SampleKeys) != 1 {
			t.Fatalf("%s sample keys = %v, want 1", table, item.SampleKeys)
		}
		// 重建过的表才统计行数（真实值），未重建/不存在的表是「未统计」。
		if !item.RowsCounted() || item.Rows != 1 {
			t.Fatalf("%s rows = %d (counted=%v), want 1 counted", table, item.Rows, item.RowsCounted())
		}
	}
	if got := report.DamagedTables(); len(got) != 5 {
		t.Fatalf("damaged tables = %v, want 5", got)
	}
	// 未创建的两张 v48 表：既不存在，也不该被算成受损。
	for _, table := range []string{"emby_user_accounts", "emby_invites"} {
		item := report.DamageTable(table)
		if item.Exists || item.Verdict != LegacyTabVerdictSafe {
			t.Fatalf("%s = %+v, want absent + safe", table, item)
		}
		if item.RowsCounted() || item.Rows != LegacyTabRowsNotCounted {
			t.Fatalf("%s rows = %d (counted=%v), want not-counted(-1)", table, item.Rows, item.RowsCounted())
		}
	}
}

func TestDetectLegacyTabDamageTreatsFreshInstallAsRebuiltEmpty(t *testing.T) {
	db := openMigrationsTestDB(t)
	for _, ddl := range []string{
		rebuiltBanStatesDDL, rebuiltShareTransferSnapshotsDDL, rebuiltRemoteFileCacheDDL,
		rebuiltAPIRequestLogsDDL, rebuiltOrganizerRecordsDDL,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("create rebuilt table: %v", err)
		}
	}

	// 0.0.19~0.0.68 期间的新装库：DDL 是引号形态（重建过），但重建发生在空表上，
	// 之后由应用正常写入的行所有哨兵列都非 NULL → 必须判 rebuilt_empty。
	if err := db.Exec(`INSERT INTO emby_user_ban_states
		(emby_user_id, emby_user_name, reason, active, message, created_at, updated_at)
		VALUES ('uid-1', 'neo', 'risk', 1, 'msg', '2026-06-01 00:00:00', '2026-06-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed ban state: %v", err)
	}
	if err := db.Exec(`INSERT INTO share_transfer_snapshots
		(share_code, save_path, task_index, top_level_json, status, created_at, updated_at)
		VALUES ('share-1', '/media/tv', 0, '{}', 'completed', '2026-06-01 00:00:00', '2026-06-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	if err := db.Exec(`INSERT INTO remote_file_cache
		(driver_name, path, file_id, name, is_dir, size, updated_at)
		VALUES ('cookie:0', '/media', 'file-1', 'media', 1, 0, '2026-06-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed remote cache: %v", err)
	}
	if err := db.Exec(`INSERT INTO api_request_logs
		(event_type, category, method, url, status_code, duration, created_at)
		VALUES ('api', 'transfer', 'GET', '/api/files', 200, 42, '2026-06-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed api log: %v", err)
	}
	if err := db.Exec(`INSERT INTO organizer_records
		(task_index, task_name, media_type, status, original_path, target_name, message,
		 manual_override, created_at, updated_at)
		VALUES (0, 'task', 'tv', 'done', '/media/in', 'show', 'ok', 0,
		        '2026-06-01 00:00:00', '2026-06-01 00:00:00')`).Error; err != nil {
		t.Fatalf("seed organizer record: %v", err)
	}

	report, err := DetectLegacyTabDamage(db, LegacyTabDamageSpecs())
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if report.Detected() || len(report.DamagedTables()) != 0 {
		t.Fatalf("fresh install reported damage: %+v", report.DamagedTables())
	}
	for _, table := range []string{
		"emby_user_ban_states", "share_transfer_snapshots", "remote_file_cache",
		"api_request_logs", "organizer_records",
	} {
		item := report.DamageTable(table)
		if !item.Rebuilt || item.Verdict != LegacyTabVerdictRebuiltEmpty {
			t.Fatalf("%s = %+v, want rebuilt + rebuilt_empty", table, item)
		}
		if item.DamagedRows != 0 {
			t.Fatalf("%s damaged rows = %d, want 0", table, item.DamagedRows)
		}
		if !item.RowsCounted() || item.Rows != 1 {
			t.Fatalf("%s rows = %d (counted=%v), want 1 counted", table, item.Rows, item.RowsCounted())
		}
	}
}

func TestDetectLegacyTabDamageSkipsTablesWithOriginalDDL(t *testing.T) {
	db := openMigrationsTestDB(t)

	// 原始建表形态（不带双引号、带制表符）：19 张安全表就是这样，即使数据里
	// 有 NULL 也一律 safe——我们只检测「被驱动重建过」的表。
	if err := db.Exec(`
CREATE TABLE IF NOT EXISTS remote_file_cache (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	driver_name TEXT,
	path TEXT,
	file_id TEXT,
	name TEXT,
	updated_at DATETIME
);`).Error; err != nil {
		t.Fatalf("create original table: %v", err)
	}
	if err := db.Exec(`INSERT INTO remote_file_cache (driver_name, path, file_id, name)
		VALUES (NULL, NULL, NULL, NULL)`).Error; err != nil {
		t.Fatalf("seed row: %v", err)
	}

	report, err := DetectLegacyTabDamage(db, LegacyTabDamageSpecs())
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	item := report.DamageTable("remote_file_cache")
	if item.Rebuilt || item.Verdict != LegacyTabVerdictSafe || item.DamagedRows != 0 {
		t.Fatalf("non-rebuilt table = %+v, want safe", item)
	}
	// 关键性能约束：从未重建的表不做全表 COUNT，Rows 必须是「未统计」而不是 0，
	// 否则调用方（管理端报告/前端）会把大表显示成 0 行。
	if item.RowsCounted() || item.Rows != LegacyTabRowsNotCounted {
		t.Fatalf("non-rebuilt table rows = %d (counted=%v), want not-counted(-1)",
			item.Rows, item.RowsCounted())
	}
	if len(item.Sentinels) != 0 || len(item.SampleKeys) != 0 {
		t.Fatalf("non-rebuilt table must not be scanned: %+v", item)
	}
	if report.Detected() {
		t.Fatal("non-rebuilt table must never be reported as damaged")
	}
}

func TestDetectLegacyTabDamageReportsColumnMissingWithoutError(t *testing.T) {
	db := openMigrationsTestDB(t)
	if err := db.Exec(rebuiltOrganizerRecordsColumnMissingDDL).Error; err != nil {
		t.Fatalf("create organizer_records without created_at/updated_at: %v", err)
	}
	if err := db.Exec(`INSERT INTO organizer_records (task_index, status, target_name)
		VALUES (0, 'done', 'show')`).Error; err != nil {
		t.Fatalf("seed organizer record: %v", err)
	}

	// 列被删时检测必须不报错，并给出 column_missing。
	report, err := DetectLegacyTabDamage(db, LegacyTabDamageSpecs())
	if err != nil {
		t.Fatalf("detect on column-missing table returned error: %v", err)
	}
	item := report.DamageTable("organizer_records")
	if item.Verdict != LegacyTabVerdictColumnMissing {
		t.Fatalf("organizer_records verdict = %q, want column_missing (%+v)", item.Verdict, item)
	}
	if len(item.MissingColumns) != 2 || item.MissingColumns[0] != "created_at" || item.MissingColumns[1] != "updated_at" {
		t.Fatalf("missing columns = %v, want [created_at updated_at]", item.MissingColumns)
	}
	if item.Damaged() {
		t.Fatal("column_missing must not be counted as damaged")
	}
	if !item.RowsCounted() || item.Rows != 1 {
		t.Fatalf("column_missing rows = %d (counted=%v), want 1 counted", item.Rows, item.RowsCounted())
	}
	if len(report.DamagedTables()) != 0 {
		t.Fatalf("damaged tables = %v, want none", report.DamagedTables())
	}
}

func TestSampleLegacyTabKeysMasksValues(t *testing.T) {
	db := openMigrationsTestDB(t)
	if err := db.Exec(rebuiltRemoteFileCacheDDL).Error; err != nil {
		t.Fatalf("create remote_file_cache: %v", err)
	}
	if err := db.Exec(`INSERT INTO remote_file_cache (driver_name, path, file_id, name, size)
		VALUES ('cookie:0', '/媒体/电影/秘密文件.mkv', NULL, '秘密文件', 1024)`).Error; err != nil {
		t.Fatalf("seed row: %v", err)
	}

	keys, err := SampleLegacyTabKeys(db, "remote_file_cache", []string{"driver_name", "path", "file_id"}, "file_id IS NULL", 5)
	if err != nil {
		t.Fatalf("sample keys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("sample keys = %v, want 1 row", keys)
	}
	if strings.Contains(keys[0], "秘密文件") || strings.Contains(keys[0], "/媒体") {
		t.Fatalf("sample key leaks raw path/name: %q", keys[0])
	}
	if !strings.Contains(keys[0], "***") || !strings.Contains(keys[0], "file_id=NULL") {
		t.Fatalf("sample key is not masked as expected: %q", keys[0])
	}
	// 不存在的列被静默跳过，不报错。
	if keys, err = SampleLegacyTabKeys(db, "remote_file_cache", []string{"not_a_column"}, "", 5); err != nil || len(keys) != 0 {
		t.Fatalf("sample keys with unknown column = %v, %v; want empty, nil", keys, err)
	}
}
