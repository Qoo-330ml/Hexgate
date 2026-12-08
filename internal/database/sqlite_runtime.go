package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

const sqliteRuntimeInfoTimeout = 5 * time.Second

// logSQLiteRuntimeInfo 把当前连接的 SQLite 运行参数打进启动日志。
//
// DSN 里的参数可能被驱动静默忽略（纯 Go 驱动只认 _pragma=，会忽略 mattn 风格的
// _journal_mode 等键），所以这里读回真实生效的值，而不是相信 DSN 字符串。
// 任何读取失败都只降级成 warn，不影响启动（绝不 fatal）。
func logSQLiteRuntimeInfo(db *gorm.DB, log *zap.SugaredLogger) {
	if db == nil || log == nil {
		return
	}

	sqlDB, err := db.DB()
	if err != nil {
		log.Warnf("sqlite runtime: 获取 sql.DB 失败: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), sqliteRuntimeInfoTimeout)
	defer cancel()

	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		log.Warnf("sqlite runtime: 获取连接失败: %v", err)
		return
	}
	defer conn.Close()

	var journalMode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		log.Warnf("sqlite runtime: 读取 journal_mode 失败: %v", err)
		return
	}

	var synchronous int64
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		log.Warnf("sqlite runtime: 读取 synchronous 失败: %v", err)
		return
	}

	dbFile := sqliteMainDatabaseFile(ctx, conn)

	stats := sqlDB.Stats()
	log.Infof(
		"sqlite runtime: journal_mode=%s synchronous=%s(%d) max_open_conns=%d open_conns=%d in_use=%d idle=%d file=%s",
		journalMode,
		sqliteSynchronousName(synchronous),
		synchronous,
		stats.MaxOpenConnections,
		stats.OpenConnections,
		stats.InUse,
		stats.Idle,
		dbFile,
	)

	// 只有文件库才有「没开 WAL」的问题（内存库的 journal_mode 自然是 memory）。
	if dbFile != "" && !strings.EqualFold(journalMode, "wal") {
		log.Warnf(
			"sqlite 文件库未启用 WAL（journal_mode=%s）：并发读会被写事务阻塞，备份时也会多出 -journal 文件；请检查 DSN 参数是否被当前驱动识别",
			journalMode,
		)
	}
}

// sqliteMainDatabaseFile 返回 main 数据库对应的文件路径；内存库返回空字符串。
func sqliteMainDatabaseFile(ctx context.Context, conn *sql.Conn) string {
	rows, err := conn.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return ""
	}
	defer rows.Close()

	file := ""
	for rows.Next() {
		var (
			seq  int
			name string
			path string
		)
		if err := rows.Scan(&seq, &name, &path); err != nil {
			return file
		}
		if strings.EqualFold(name, "main") {
			file = path
		}
	}
	return file
}

func sqliteSynchronousName(mode int64) string {
	switch mode {
	case 0:
		return "OFF"
	case 1:
		return "NORMAL"
	case 2:
		return "FULL"
	case 3:
		return "EXTRA"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", mode)
	}
}
