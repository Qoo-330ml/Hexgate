package database

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type RemoteFolderCacheStore struct{}

func NewRemoteFolderCacheStore() *RemoteFolderCacheStore { return &RemoteFolderCacheStore{} }

func (s *RemoteFolderCacheStore) GetLoadedDir(db *gorm.DB, driverName, path string) (*RemoteDirCache, error) {
	var dir RemoteDirCache
	if err := db.Where("driver_name = ? AND path = ?", driverName, path).First(&dir).Error; err != nil {
		return nil, err
	}
	return &dir, nil
}

func (s *RemoteFolderCacheStore) SaveDirCache(db *gorm.DB, dir RemoteDirCache) error {
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "driver_name"}, {Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"driver_type",
			"folder_id",
			"updated_at",
		}),
	}).Create(&dir).Error
}

func (s *RemoteFolderCacheStore) GetFolderByPath(db *gorm.DB, driverName, path string) (*RemoteFolderCache, error) {
	var folder RemoteFolderCache
	if err := db.Where("driver_name = ? AND path = ?", driverName, path).First(&folder).Error; err != nil {
		return nil, err
	}
	return &folder, nil
}

func (s *RemoteFolderCacheStore) ListChildren(db *gorm.DB, driverName, parentPath string) ([]RemoteFolderCache, error) {
	var folders []RemoteFolderCache
	if err := db.Where("driver_name = ? AND parent_path = ?", driverName, parentPath).
		Order("lower(name) ASC").
		Find(&folders).Error; err != nil {
		return nil, err
	}
	return folders, nil
}

func (s *RemoteFolderCacheStore) ReplaceChildren(db *gorm.DB, dir RemoteDirCache, folders []RemoteFolderCache) error {
	// 事务外把派生数据算好（dirs 只是 folders 的投影）：这段循环原来在事务里跑，
	// 会白白延长写锁持有时间。
	dirs := make([]RemoteDirCache, 0, len(folders))
	for _, folder := range folders {
		dirs = append(dirs, RemoteDirCache{
			DriverName: folder.DriverName,
			DriverType: folder.DriverType,
			Path:       folder.Path,
			FolderID:   folder.FolderID,
		})
	}
	ctx := contextFromDB(db)

	// 整体替换是幂等的（每次重试都是全新事务，删旧+写新要么全成要么全不生效），
	// 所以可以安全地用 busy 重试兜住 SQLITE_BUSY。
	//
	// 策略选择：调用点是同步 HTTP 请求路径（server/account115.go 的
	// saveFolderBrowserCache，失败只记 warn 日志），因此用保守的
	// InteractiveBusyRetryPolicy（最多 1 次重试）。
	return RetryTransactionOnBusyWithPolicy(ctx, InteractiveBusyRetryPolicy(), db, func(tx *gorm.DB) error {
		dirRow := dir
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "driver_name"}, {Name: "path"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"driver_type",
				"folder_id",
				"updated_at",
			}),
		}).Create(&dirRow).Error; err != nil {
			return err
		}

		if err := tx.Where("driver_name = ? AND parent_path = ?", dir.DriverName, dir.Path).
			Delete(&RemoteFolderCache{}).Error; err != nil {
			return err
		}

		if len(folders) == 0 {
			return nil
		}

		batch := make([]RemoteFolderCache, len(folders))
		copy(batch, folders)
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "driver_name"}, {Name: "path"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"driver_type",
				"parent_path",
				"folder_id",
				"name",
				"updated_at",
			}),
		}).CreateInBatches(batch, 100).Error; err != nil {
			return err
		}

		dirBatch := make([]RemoteDirCache, len(dirs))
		copy(dirBatch, dirs)
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "driver_name"}, {Name: "path"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"driver_type",
				"folder_id",
				"updated_at",
			}),
		}).CreateInBatches(dirBatch, 100).Error
	})
}
