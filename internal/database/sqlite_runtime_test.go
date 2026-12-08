package database

import (
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"
)

func TestLogSQLiteRuntimeInfoReportsRuntimeForWALFileDB(t *testing.T) {
	db := openTestFileDB(t, 0)

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core).Sugar()

	logSQLiteRuntimeInfo(db, logger)

	entries := logs.All()
	if len(entries) == 0 {
		t.Fatal("没有输出任何日志")
	}
	first := entries[0]
	if first.Level != zap.InfoLevel {
		t.Fatalf("首条日志级别 = %v, 期望 info", first.Level)
	}
	for _, want := range []string{
		"journal_mode=wal",
		"synchronous=NORMAL(1)",
		"max_open_conns=",
		"open_conns=",
		"file=",
		"hexgate_test.db",
	} {
		if !strings.Contains(first.Message, want) {
			t.Fatalf("日志 %q 缺少 %q", first.Message, want)
		}
	}

	// 已启用 WAL 的文件库不应该有 warn。
	if warns := logs.FilterLevelExact(zap.WarnLevel).All(); len(warns) != 0 {
		t.Fatalf("意外的 warn 日志: %s", warns[0].Message)
	}
}

func TestLogSQLiteRuntimeInfoWarnsWhenFileDBIsNotWAL(t *testing.T) {
	// 不带任何 pragma 参数打开文件库：journal_mode 会保持默认的 delete。
	path := filepath.Join(t.TempDir(), "no-wal.db")
	db, err := gorm.Open(getSQLiteDialector(path), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB failed: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core).Sugar()

	logSQLiteRuntimeInfo(db, logger)

	warns := logs.FilterLevelExact(zap.WarnLevel).All()
	if len(warns) != 1 {
		t.Fatalf("warn 日志条数 = %d, 期望 1（日志: %+v）", len(warns), logs.All())
	}
	if !strings.Contains(warns[0].Message, "未启用 WAL") {
		t.Fatalf("warn 日志内容不符合预期: %q", warns[0].Message)
	}
	// 只是 warn，不能中断流程（函数返回后连接仍然可用）。
	var one int
	if err := db.Raw("SELECT 1").Scan(&one).Error; err != nil || one != 1 {
		t.Fatalf("warn 之后数据库不可用: one=%d err=%v", one, err)
	}
}

func TestLogSQLiteRuntimeInfoDoesNotWarnForMemoryDB(t *testing.T) {
	db, err := gorm.Open(getSQLiteDialector(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB failed: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core).Sugar()

	logSQLiteRuntimeInfo(db, logger)

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("日志条数 = %d, 期望 1", len(entries))
	}
	if entries[0].Level != zap.InfoLevel {
		t.Fatalf("内存库不应该 warn，实际: %v %q", entries[0].Level, entries[0].Message)
	}
}

func TestLogSQLiteRuntimeInfoToleratesNilInputs(t *testing.T) {
	logSQLiteRuntimeInfo(nil, nil)

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core).Sugar()
	logSQLiteRuntimeInfo(nil, logger)

	if len(logs.All()) != 0 {
		t.Fatalf("nil db 应该直接返回，实际日志: %+v", logs.All())
	}
}

func TestSQLiteSynchronousName(t *testing.T) {
	cases := map[int64]string{
		0: "OFF",
		1: "NORMAL",
		2: "FULL",
		3: "EXTRA",
		9: "UNKNOWN(9)",
	}
	for mode, want := range cases {
		if got := sqliteSynchronousName(mode); got != want {
			t.Fatalf("sqliteSynchronousName(%d) = %q, want %q", mode, got, want)
		}
	}
}
