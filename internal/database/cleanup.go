package database

import (
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

const (
	defaultCleanupBatchSize  = 1000
	defaultCleanupBatchYield = 15 * time.Millisecond
)

// cleanupBatchYield 控制分片清理批次间的短暂让出时间，测试中可调小以加速执行。
var cleanupBatchYield = defaultCleanupBatchYield

// deleteOlderThanBatched 按主键分批删除过期记录，避免大表全表 DELETE 长时间占用 SQLite 写锁，
// 同时使用 Go time.Time 作为截止时间，规避 SQLite datetime('now') 与本地时区字段的偏差。
func deleteOlderThanBatched(
	db *gorm.DB,
	table string,
	pkCol string,
	timeCol string,
	cutoff time.Time,
	extraWhere string,
	batchSize int,
) (int64, error) {
	if db == nil {
		return 0, nil
	}
	if pkCol == "" {
		pkCol = "id"
	}
	if batchSize <= 0 {
		batchSize = defaultCleanupBatchSize
	}

	var stmt string
	if strings.TrimSpace(extraWhere) != "" {
		stmt = fmt.Sprintf(
			"DELETE FROM %s WHERE %s IN (SELECT %s FROM %s WHERE %s < ? AND (%s) LIMIT ?)",
			table, pkCol, pkCol, table, timeCol, extraWhere,
		)
	} else {
		stmt = fmt.Sprintf(
			"DELETE FROM %s WHERE %s IN (SELECT %s FROM %s WHERE %s < ? LIMIT ?)",
			table, pkCol, pkCol, table, timeCol,
		)
	}

	var total int64
	for {
		res := db.Exec(stmt, cutoff, batchSize)
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
		if res.RowsAffected < int64(batchSize) {
			break
		}
		if cleanupBatchYield > 0 {
			time.Sleep(cleanupBatchYield)
		}
	}
	return total, nil
}
