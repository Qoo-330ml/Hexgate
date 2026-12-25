package database

import (
	"database/sql"
	"fmt"
	"net/url"
	"strings"
)

const (
	// defaultSQLiteMaxOpenConns 是文件库默认的连接池上限。
	//
	// 旧的单连接配置会让全站读写隐式串行：仪表盘、日志每 2~5 秒轮询的慢查询会
	// 直接堵住所有请求。WAL 允许「多读 + 单写」，所以放开到一个小值即可显著提升
	// 并发读吞吐，同时把写锁竞争控制在小范围内。
	defaultSQLiteMaxOpenConns = 4

	// sqliteBusyTimeoutMS 是读写锁等待窗口。多连接下写操作不再靠连接池排队，
	// 而是靠 SQLite 的 busy handler 排队，超时后才会返回 SQLITE_BUSY。
	sqliteBusyTimeoutMS = 15000

	// sqliteCacheSizeKB 为每条连接分配 32 MiB 页缓存（负值表示 KiB），
	// 避免默认 ~2 MiB 缓存在日志/资源/影库并发查询时频繁淘汰热页。
	sqliteCacheSizeKB = -32000

	// sqliteMmapSizeBytes 启用 128 MiB 内存映射读加速（不支持时 SQLite 会自动降级）。
	sqliteMmapSizeBytes = 128 * 1024 * 1024

	// sqliteWALAutoCheckpointPages 适当提高 WAL 自动 checkpoint 阈值（2000 页 ≈ 8 MiB），
	// 减少高频写入时的 checkpoint 抖动。
	sqliteWALAutoCheckpointPages = 2000
)

// buildSQLiteDSN 为 SQLite 生成 DSN。
//
// PRAGMA 必须在 DSN 里设置（而不是在 openDB 里对单条连接执行一次），否则新建的
// 连接不会带上这些设置。驱动由构建标签决定（cgo → mattn/go-sqlite3，
// 纯 Go → glebarez/sqlite 基于 modernc），两个驱动支持的参数名不同且都会静默
// 忽略对方的键，所以这里两种写法都带上：
//   - mattn/go-sqlite3 认 _journal_mode / _synchronous / _busy_timeout；
//   - glebarez/sqlite 只认 _pragma=name(value)（对 busy_timeout 有 5000ms 默认值）；
//   - _txlock=immediate 两个驱动都支持。
//
// _txlock=immediate 让事务在 BEGIN 时就取写锁。WAL 下如果事务先读后写，遇到别的
// 写者已提交时 SQLite 会立刻返回 SQLITE_BUSY_SNAPSHOT（busy handler 不会重试），
// 多个连接时这正是「database is locked」的主要来源；immediate 把排队提前到
// BEGIN，由 busy_timeout 等待，避免了读升级写失败。
func buildSQLiteDSN(path string) string {
	params := []string{
		"_journal_mode=WAL",
		"_synchronous=NORMAL",
		fmt.Sprintf("_busy_timeout=%d", sqliteBusyTimeoutMS),
		fmt.Sprintf("_cache_size=%d", sqliteCacheSizeKB),
		fmt.Sprintf("_pragma=busy_timeout(%d)", sqliteBusyTimeoutMS),
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
		fmt.Sprintf("_pragma=cache_size(%d)", sqliteCacheSizeKB),
		"_pragma=temp_store(MEMORY)",
		fmt.Sprintf("_pragma=mmap_size(%d)", sqliteMmapSizeBytes),
		fmt.Sprintf("_pragma=wal_autocheckpoint(%d)", sqliteWALAutoCheckpointPages),
		"_txlock=immediate",
	}

	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + strings.Join(params, "&")
}

// isMemorySQLitePath 判断 DSN 是否指向内存库。内存库的每个连接都是彼此独立的库，
// 所以连接池必须固定为 1，否则不同连接会看到不同的数据（新建连接是空库）。
func isMemorySQLitePath(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, ":memory:") || strings.HasPrefix(lower, "file::memory:") {
		return true
	}
	if idx := strings.Index(trimmed, "?"); idx >= 0 {
		if q, err := url.ParseQuery(trimmed[idx+1:]); err == nil {
			// file:name?mode=memory 也是内存库（file::memory: 已在上面命中）。
			if strings.EqualFold(strings.TrimSpace(q.Get("mode")), "memory") {
				return true
			}
			// vfs=memdb 走 SQLite 的 memdb 虚拟文件系统，文件路径只是名字，数据全在内存里。
			// 不识别它会让连接池放开后每条连接看到不同的「同名」内存库（或读到空库）。
			if strings.EqualFold(strings.TrimSpace(q.Get("vfs")), "memdb") {
				return true
			}
		}
	}
	return false
}

// applySQLitePoolConfig 配置连接池。
//
// maxOpen<=0（含负值）一律按 defaultSQLiteMaxOpenConns 处理，不静默当成 0/无限制；
// 内存库（:memory:、file::memory:、mode=memory、vfs=memdb）强制为 1。
func applySQLitePoolConfig(sqlDB *sql.DB, path string, maxOpen int) {
	if maxOpen <= 0 {
		maxOpen = defaultSQLiteMaxOpenConns
	}
	if isMemorySQLitePath(path) {
		// 内存库：多连接 = 多个独立的空库，必须保持单连接。
		maxOpen = 1
	}

	sqlDB.SetMaxOpenConns(maxOpen)
	// idle 与 open 对齐，让连接常驻：WAL / PRAGMA 是连接级状态，反复重开虽由 DSN
	// 保证正确，但常驻连接能省掉重复的 pragma 初始化和文件映射开销。
	sqlDB.SetMaxIdleConns(maxOpen)
}
