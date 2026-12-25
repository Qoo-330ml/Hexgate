package database

import (
	"fmt"
	stdlog "log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
)

var (
	globalDB *gorm.DB
	dbMu     sync.RWMutex
)

type Config struct {
	DBPath string
	Debug  bool
	// MaxOpenConns 可覆盖 SQLite 连接池上限。
	// 0 和负值都按默认值（defaultSQLiteMaxOpenConns）处理，不会被当成「无限制」或「0 连接」；
	// 内存库（:memory: / file::memory: / mode=memory / vfs=memdb）始终是单连接。
	MaxOpenConns int
}

func Init(cfg Config) (*gorm.DB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if globalDB != nil {
		return globalDB, nil
	}
	db, err := openDB(cfg)
	if err != nil {
		return nil, err
	}
	globalDB = db
	return globalDB, nil
}

func baselineMigrations() []migration.Migration {
	return []migration.Migration{
		{
			Version: 1,
			Name:    "baseline_schema",
			Up: func(db *gorm.DB) error {
				return ensureBaselineSchema(db)
			},
		},
	}
}

func RunMigrations(db *gorm.DB, log *zap.SugaredLogger) error {
	// 启动时先把实际的 SQLite 运行参数打进日志：DSN 参数可能被驱动静默忽略
	// （纯 Go 驱动只认 _pragma=），出现「以为开了 WAL 其实没开」时可以第一时间发现。
	// 放在这里是因为它紧随 openDB 之后、且是 package 内第一个拿得到 logger 的位置。
	logSQLiteRuntimeInfo(db, log)

	m := migration.NewMigrator(db, log)
	m.Register(baselineMigrations()...)
	if err := m.Run(); err != nil {
		return err
	}
	if err := RepairCurrentSchema(db); err != nil {
		return fmt.Errorf("repair current database schema failed: %w", err)
	}
	if log != nil {
		log.Info("数据库表结构校验完成")
	}
	return nil
}

func MigratorStatus(db *gorm.DB, log *zap.SugaredLogger) ([]migration.MigrationStatus, error) {
	m := migration.NewMigrator(db, log)
	m.Register(baselineMigrations()...)
	return m.Status()
}

func MigratorRollback(db *gorm.DB, log *zap.SugaredLogger, steps int) error {
	m := migration.NewMigrator(db, log)
	m.Register(baselineMigrations()...)
	return m.Rollback(steps)
}

func openDB(cfg Config) (*gorm.DB, error) {
	if cfg.DBPath == "" {
		cfg.DBPath = "/data/hexgate.db"
	}

	dir := filepath.Dir(cfg.DBPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create db directory failed: %w", err)
	}

	gormLogLevel := logger.Warn
	if cfg.Debug {
		gormLogLevel = logger.Info
	}
	gormLogger := newCleanGORMLogger(gormLogLevel)

	db, err := gorm.Open(getSQLiteDialector(buildSQLiteDSN(cfg.DBPath)), &gorm.Config{
		Logger: gormLogger,
		// 单条 Create/Update/Delete 语句在 SQLite 中天然具备原子性；
		// 关闭 GORM 默认隐式事务可消除每条单写的额外 BEGIN IMMEDIATE/COMMIT 往返，
		// 显著降低多连接/双进程下的写锁争用（多语句原子操作仍通过显式 db.Transaction 保护）。
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open database failed: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get sql.DB failed: %w", err)
	}

	// WAL 允许并发读 + 单写，所以这里放开少量连接；写冲突由 _busy_timeout +
	// _txlock=immediate（见 buildSQLiteDSN）在 SQLite 内部排队处理。
	applySQLitePoolConfig(sqlDB, cfg.DBPath, cfg.MaxOpenConns)

	return db, nil
}

func GetDB() *gorm.DB {
	dbMu.RLock()
	defer dbMu.RUnlock()
	return globalDB
}

func Close() error {
	if st := globalStore.Swap(nil); st != nil {
		st.stopLogBatcher()
	}
	dbMu.Lock()
	defer dbMu.Unlock()
	if globalDB == nil {
		return nil
	}
	sqlDB, err := globalDB.DB()
	if err != nil {
		return err
	}
	err = sqlDB.Close()
	globalDB = nil
	return err
}

func SetLogger(l *zap.Logger) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if globalDB == nil {
		return
	}
	globalDB.Logger = newCleanGORMLogger(logger.Warn)
}

func newCleanGORMLogger(level logger.LogLevel) logger.Interface {
	return logger.New(
		stdlog.New(os.Stdout, "[db] ", stdlog.Ldate|stdlog.Ltime),
		logger.Config{
			SlowThreshold:             500 * time.Millisecond,
			LogLevel:                  level,
			IgnoreRecordNotFoundError: true,
			ParameterizedQueries:      false,
			Colorful:                  false,
		},
	)
}
