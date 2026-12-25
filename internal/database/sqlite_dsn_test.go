package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func openTestFileDB(t *testing.T, maxOpen int) *gorm.DB {
	t.Helper()
	db, err := openDB(Config{
		DBPath:       filepath.Join(t.TempDir(), "hexgate_test.db"),
		MaxOpenConns: maxOpen,
	})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB failed: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestBuildSQLiteDSNCarriesParamsForBothDrivers(t *testing.T) {
	dsn := buildSQLiteDSN("/tmp/hexgate.db")

	// 两个驱动的参数名都在，且每个连接都能拿到这些设置。
	for _, want := range []string{
		"_journal_mode=WAL",
		"_synchronous=NORMAL",
		"_busy_timeout=15000",
		"_cache_size=-32000",
		"_pragma=busy_timeout(15000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
		"_pragma=cache_size(-32000)",
		"_pragma=temp_store(MEMORY)",
		"_txlock=immediate",
	} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("dsn %q missing %q", dsn, want)
		}
	}
	if !strings.HasPrefix(dsn, "/tmp/hexgate.db?") {
		t.Fatalf("dsn should keep path prefix, got %q", dsn)
	}

	withQuery := buildSQLiteDSN("/tmp/hexgate.db?cache=private")
	if !strings.HasPrefix(withQuery, "/tmp/hexgate.db?cache=private&") {
		t.Fatalf("dsn should append params to existing query, got %q", withQuery)
	}
}

func TestIsMemorySQLitePath(t *testing.T) {
	cases := map[string]bool{
		":memory:":                           true,
		":memory:?cache=shared":              true,
		"file::memory:?cache=shared":         true,
		"file:test?mode=memory&cache=shared": true,
		// memdb VFS 也是内存库（文件路径只是名字，数据在内存里）。
		"/data/hexgate.db?vfs=memdb":        true,
		"file:hexgate.db?vfs=MEMDB":         true,
		":memory:?vfs=memdb&cache=shared":   true,
		"/data/hexgate.db":                  false,
		"/data/hexgate.db?vfs=unix-dotfile": false,
		"/data/hexgate.db?mode=rwc":         false,
		"":                                  false,
	}
	for path, want := range cases {
		if got := isMemorySQLitePath(path); got != want {
			t.Fatalf("isMemorySQLitePath(%q) = %v, want %v", path, got, want)
		}
	}
}

// newRawSQLDB 返回一个走当前构建标签对应驱动的 *sql.DB（用于单独测试连接池配置）。
func newRawSQLDB(t *testing.T) *sql.DB {
	t.Helper()
	gdb, err := gorm.Open(getSQLiteDialector(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open raw db failed: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("get sql.DB failed: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return sqlDB
}

func TestApplySQLitePoolConfigPinsMemoryDatabaseToSingleConn(t *testing.T) {
	t.Run("file db uses small pool", func(t *testing.T) {
		sqlDB := newRawSQLDB(t)
		applySQLitePoolConfig(sqlDB, "/data/hexgate.db", 0)
		if got := sqlDB.Stats().MaxOpenConnections; got != defaultSQLiteMaxOpenConns {
			t.Fatalf("file db max open conns = %d, want %d", got, defaultSQLiteMaxOpenConns)
		}
	})

	t.Run("explicit override", func(t *testing.T) {
		sqlDB := newRawSQLDB(t)
		applySQLitePoolConfig(sqlDB, "/data/hexgate.db", 2)
		if got := sqlDB.Stats().MaxOpenConnections; got != 2 {
			t.Fatalf("max open conns = %d, want 2", got)
		}
	})

	t.Run("memory db stays single conn", func(t *testing.T) {
		sqlDB := newRawSQLDB(t)
		applySQLitePoolConfig(sqlDB, ":memory:", 0)
		if got := sqlDB.Stats().MaxOpenConnections; got != 1 {
			t.Fatalf("memory db max open conns = %d, want 1", got)
		}
	})

	t.Run("memdb vfs stays single conn", func(t *testing.T) {
		sqlDB := newRawSQLDB(t)
		applySQLitePoolConfig(sqlDB, "/data/hexgate.db?vfs=memdb", 0)
		if got := sqlDB.Stats().MaxOpenConnections; got != 1 {
			t.Fatalf("memdb vfs max open conns = %d, want 1", got)
		}
	})

	t.Run("negative override falls back to default", func(t *testing.T) {
		sqlDB := newRawSQLDB(t)
		applySQLitePoolConfig(sqlDB, "/data/hexgate.db", -3)
		if got := sqlDB.Stats().MaxOpenConnections; got != defaultSQLiteMaxOpenConns {
			t.Fatalf("negative override max open conns = %d, want %d", got, defaultSQLiteMaxOpenConns)
		}
	})
}

// TestSQLitePragmasApplyToEveryConnection 验证 pragma 来自 DSN，对新建连接同样生效，
// 而不是只在第一条连接上被设置过一次。
func TestSQLitePragmasApplyToEveryConnection(t *testing.T) {
	db := openTestFileDB(t, 0)
	if err := db.AutoMigrate(&ApiRequestLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB failed: %v", err)
	}

	ctx := context.Background()
	conns := make([]*sql.Conn, 0, defaultSQLiteMaxOpenConns)
	for i := 0; i < defaultSQLiteMaxOpenConns; i++ {
		conn, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire conn %d failed: %v", i, err)
		}
		conns = append(conns, conn)
	}
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()

	for i, conn := range conns {
		var journalMode string
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("conn %d journal_mode failed: %v", i, err)
		}
		if !strings.EqualFold(journalMode, "wal") {
			t.Fatalf("conn %d journal_mode = %q, want wal", i, journalMode)
		}

		var busyTimeout int64
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatalf("conn %d busy_timeout failed: %v", i, err)
		}
		if busyTimeout != sqliteBusyTimeoutMS {
			t.Fatalf("conn %d busy_timeout = %d, want %d", i, busyTimeout, sqliteBusyTimeoutMS)
		}

		var synchronous int64
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Fatalf("conn %d synchronous failed: %v", i, err)
		}
		if synchronous != 1 { // 1 = NORMAL
			t.Fatalf("conn %d synchronous = %d, want 1 (NORMAL)", i, synchronous)
		}
	}
}
