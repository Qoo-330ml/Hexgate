package database

import (
	"strings"
)

// IsSQLiteBusy 判断错误是否属于 SQLite 的「数据库被占/被锁」类错误
// （SQLITE_BUSY / SQLITE_BUSY_SNAPSHOT / SQLITE_LOCKED）。
//
// 连接池放开之后，写锁不再由 database/sql 的连接池排队，而是由 SQLite 的 busy
// handler 等待，等待超过 busy_timeout 就会把 SQLITE_BUSY 抛给调用方。这里只提供
// 判定工具，不做自动重试：是否重试、重试多少次取决于该业务操作是否幂等。
//
// 说明：驱动错误没有跨构建标签稳定统一的类型（cgo 构建是 mattn 的
// sqlite3.Error，纯 Go 构建是 glebarez/modernc 的 *sqlite.Error），为了同时兼容
// 两种构建，这里按错误文本判定，并且对包装错误（fmt.Errorf %w）同样有效。
func IsSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || // SQLITE_BUSY
		strings.Contains(msg, "database table is locked") || // SQLITE_LOCKED
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked")
}
