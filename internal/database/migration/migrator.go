package migration

import (
	"fmt"
	"sort"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

type Migrator struct {
	db         *gorm.DB
	migrations []Migration
	logger     *zap.SugaredLogger
}

func NewMigrator(db *gorm.DB, logger *zap.SugaredLogger) *Migrator {
	return &Migrator{
		db:     db,
		logger: logger,
	}
}

func (m *Migrator) Register(migrations ...Migration) {
	m.migrations = append(m.migrations, migrations...)
	sort.Slice(m.migrations, func(i, j int) bool {
		return m.migrations[i].Version < m.migrations[j].Version
	})
}

func (m *Migrator) Run() error {
	if err := m.db.AutoMigrate(&SchemaMigration{}); err != nil {
		return fmt.Errorf("create schema_migrations table failed: %w", err)
	}

	applied, err := m.getAppliedVersions()
	if err != nil {
		return fmt.Errorf("get applied migrations failed: %w", err)
	}

	pending := m.getPendingMigrations(applied)
	if len(pending) == 0 {
		if m.logger != nil {
			m.logger.Info("数据库无待执行迁移")
		}
		return nil
	}

	batch, err := m.getNextBatchNumber()
	if err != nil {
		return fmt.Errorf("get next batch number failed: %w", err)
	}

	for _, mg := range pending {
		if m.logger != nil {
			m.logger.Infof("正在执行数据库迁移 v%d: %s", mg.Version, mg.Name)
		}

		if err := m.runMigration(mg, batch); err != nil {
			return fmt.Errorf("migration v%d (%s) failed: %w", mg.Version, mg.Name, err)
		}

		if m.logger != nil {
			m.logger.Infof("数据库迁移 v%d 已完成: %s", mg.Version, mg.Name)
		}
	}

	if m.logger != nil {
		m.logger.Infof("数据库迁移全部完成，本次共执行 %d 项", len(pending))
	}
	return nil
}

func (m *Migrator) Rollback(steps int) error {
	if steps <= 0 {
		steps = 1
	}

	applied, err := m.getAppliedMigrationsDesc()
	if err != nil {
		return fmt.Errorf("get applied migrations failed: %w", err)
	}

	if len(applied) == 0 {
		if m.logger != nil {
			m.logger.Info("没有可回滚的数据库迁移")
		}
		return nil
	}

	if steps > len(applied) {
		steps = len(applied)
	}

	toRollback := applied[:steps]
	latestBatch := toRollback[0].Batch

	var batchMigrations []SchemaMigration
	for _, sm := range toRollback {
		if sm.Batch == latestBatch {
			batchMigrations = append(batchMigrations, sm)
		}
	}

	for _, sm := range batchMigrations {
		mg := m.findMigration(sm.Version)
		if mg == nil {
			if m.logger != nil {
				m.logger.Warnf("未在迁移清单中找到 v%d，跳过回滚", sm.Version)
			}
			continue
		}

		if mg.Down == nil {
			if m.logger != nil {
				m.logger.Warnf("数据库迁移 v%d (%s) 未定义回滚方法，已跳过", mg.Version, mg.Name)
			}
			continue
		}

		if m.logger != nil {
			m.logger.Infof("正在回滚数据库迁移 v%d: %s", mg.Version, mg.Name)
		}

		if err := m.db.Transaction(func(tx *gorm.DB) error {
			if err := mg.Down(tx); err != nil {
				return err
			}
			return tx.Where("version = ?", sm.Version).Delete(&SchemaMigration{}).Error
		}); err != nil {
			return fmt.Errorf("rollback migration v%d (%s) failed: %w", mg.Version, mg.Name, err)
		}

		if m.logger != nil {
			m.logger.Infof("数据库迁移 v%d 已回滚: %s", mg.Version, mg.Name)
		}
	}

	return nil
}

func (m *Migrator) Status() ([]MigrationStatus, error) {
	applied, err := m.getAppliedVersions()
	if err != nil {
		return nil, err
	}

	var statuses []MigrationStatus
	for _, mg := range m.migrations {
		s := MigrationStatus{
			Version: mg.Version,
			Name:    mg.Name,
			Applied: applied[mg.Version],
		}
		statuses = append(statuses, s)
	}
	return statuses, nil
}

func (m *Migrator) getAppliedVersions() (map[int]bool, error) {
	var migrations []SchemaMigration
	if err := m.db.Order("version ASC").Find(&migrations).Error; err != nil {
		return nil, err
	}
	applied := make(map[int]bool, len(migrations))
	for _, mg := range migrations {
		applied[mg.Version] = true
	}
	return applied, nil
}

func (m *Migrator) getAppliedMigrationsDesc() ([]SchemaMigration, error) {
	var migrations []SchemaMigration
	if err := m.db.Order("batch DESC, version DESC").Find(&migrations).Error; err != nil {
		return nil, err
	}
	return migrations, nil
}

func (m *Migrator) getPendingMigrations(applied map[int]bool) []Migration {
	var pending []Migration
	for _, mg := range m.migrations {
		if !applied[mg.Version] {
			pending = append(pending, mg)
		}
	}
	return pending
}

func (m *Migrator) getNextBatchNumber() (int, error) {
	var maxBatch *int
	if err := m.db.Model(&SchemaMigration{}).Select("COALESCE(MAX(batch), 0)").Row().Scan(&maxBatch); err != nil {
		return 0, err
	}
	if maxBatch == nil {
		return 1, nil
	}
	return *maxBatch + 1, nil
}

func (m *Migrator) runMigration(mg Migration, batch int) error {
	return m.db.Transaction(func(tx *gorm.DB) error {
		if err := mg.Up(tx); err != nil {
			return err
		}
		return tx.Create(&SchemaMigration{
			Version:   mg.Version,
			Name:      mg.Name,
			Batch:     batch,
			AppliedAt: time.Now(),
		}).Error
	})
}

func (m *Migrator) findMigration(version int) *Migration {
	for i := range m.migrations {
		if m.migrations[i].Version == version {
			return &m.migrations[i]
		}
	}
	return nil
}
