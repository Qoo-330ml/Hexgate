package migrations

import (
	"fmt"

	"gorm.io/gorm"
)

// autoMigrateModels 是迁移专用的「只增不改」AutoMigrate 替代实现。
//
// 为什么不能直接 db.AutoMigrate：GORM 在发现「已有表」的列定义与模型声明不一致
// （可空性 / 默认值 / 类型 / 长度）时会调用 AlterColumn，而 sqlite 驱动的
// AlterColumn 是 recreateTable：读 sqlite_master 里的原始建表语句 → 解析 →
// 改名重建 → `INSERT INTO tmp(cols) SELECT cols` → DROP → RENAME。
//
// 而本项目不少历史表是用「带制表符的多行手写 SQL」建的（v1/v3/v4/v5/v6/v7/v8/
// v9/v24/v26/v29/v31/v32/v43 等）。sqlite 驱动的 DDL 解析器把 '\t' 当成引号字符
// （见 gorm.io/driver/sqlite ddlmod.go 里的 sqliteSeparator），于是
// `\t` + 列定义会被两两合并成一个“字段”：解析出的列名只剩奇数位的列，合并后的
// 文本里还夹着下一列的定义。后果有两层：
//
//  1. 重建时的 `INSERT INTO tmp(...) SELECT ...` 只按“解析出来的列名”搬数据，
//     于是被合并掉的列（emby_user_id / display_name / enabled / account_name /
//     account_user_name / last_login_at / updated_at ...）在重建后变成 NULL —— 静默丢数据；
//  2. AlterColumn 会把命中的字段整段替换成模型的类型定义，连带丢掉合并进来的
//     下一列，极端情况下直接丢列。
//
// 所以这里统一改成「只增不改」：
//   - 表不存在 → AutoMigrate 只会建表 + 建索引（sqlite 驱动开了
//     CreateIndexAfterCreateTable），不会进入改列/重建表分支；
//   - 表已存在 → 只补缺失的列，再补缺失的索引，绝不重建表。
//
// 这套逻辑与 internal/database/schema_repair.go 里的 repairSchemaForModel 一致
// （那个包不能反向被 migrations 依赖，所以这里独立实现一份），重复执行幂等。
func autoMigrateModels(tx *gorm.DB, models ...any) error {
	// 第一遍只处理「表还不存在」的模型：交给 AutoMigrate 一起建表，让它按模型间
	// 的外键依赖排序（自己逐个建表会丢掉这个排序，例如 subscription → media）。
	var missing []any
	for _, model := range models {
		if !tx.Migrator().HasTable(model) {
			missing = append(missing, model)
		}
	}
	if len(missing) > 0 {
		if err := tx.AutoMigrate(missing...); err != nil {
			return fmt.Errorf("create missing tables failed: %w", err)
		}
	}

	// 第二遍给已存在的表补列、补索引，绝不重建表。
	for _, model := range models {
		if err := ensureModelSchema(tx, model); err != nil {
			return fmt.Errorf("ensure schema for %T failed: %w", model, err)
		}
	}
	return nil
}

// ensureModelSchema 保证单个模型的表、列、索引都存在，且不重建已有表。
func ensureModelSchema(db *gorm.DB, model any) error {
	if !db.Migrator().HasTable(model) {
		return db.AutoMigrate(model)
	}

	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return fmt.Errorf("parse model failed: %w", err)
	}
	schema := stmt.Schema
	if schema == nil {
		return fmt.Errorf("model has no schema")
	}

	existing, err := existingModelColumnNames(db, schema.Table)
	if err != nil {
		return err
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

// existingModelColumnNames 通过 pragma_table_info 读取表的真实列名。
//
// 不用驱动的 HasColumn：它是在 sqlite_master 的建表语句上做 LIKE 匹配
// （如 `%size %`），"file_size INTEGER" 会让 size 这类短列名误判为已存在；
// 而带制表符的建表语句还会命中 `%\tsize\t%` 之类的分支，行为更不可控。
// pragma_table_info 反映的是表上真实的列（含后续 ALTER TABLE 补的列）。
func existingModelColumnNames(db *gorm.DB, table string) (map[string]bool, error) {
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
