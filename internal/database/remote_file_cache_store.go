package database

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type RemoteFileCacheStore struct{}

func NewRemoteFileCacheStore() *RemoteFileCacheStore { return &RemoteFileCacheStore{} }

func (s *RemoteFileCacheStore) GetDir(db *gorm.DB, driverName, path string) (*RemoteFileDirCache, error) {
	var dir RemoteFileDirCache
	if err := db.Where("driver_name = ? AND path = ?", driverName, path).First(&dir).Error; err != nil {
		return nil, err
	}
	return &dir, nil
}

func (s *RemoteFileCacheStore) ListChildren(db *gorm.DB, driverName, parentPath string) ([]RemoteFileCache, error) {
	var files []RemoteFileCache
	if err := db.Where("driver_name = ? AND parent_path = ?", driverName, parentPath).
		Order("is_dir DESC, lower(name) ASC").
		Find(&files).Error; err != nil {
		return nil, err
	}
	return files, nil
}

func (s *RemoteFileCacheStore) GetByPath(db *gorm.DB, driverName, path string) (*RemoteFileCache, error) {
	var file RemoteFileCache
	if err := db.Where("driver_name = ? AND path = ?", driverName, path).First(&file).Error; err != nil {
		return nil, err
	}
	return &file, nil
}

func (s *RemoteFileCacheStore) ListFilesUnderPath(db *gorm.DB, driverName, path string) ([]RemoteFileCache, error) {
	var files []RemoteFileCache
	// 使用 [path+"/", path+"0") 范围扫描（ASCII '/'=47, '0'=48），命中 (driver_name, path) 唯一索引，
	// 避免 substr(path, 1, length(?)) = ? 导致索引失效与全表扫描。
	prefix := path + "/"
	upper := path + "0"
	if err := db.Where("driver_name = ? AND is_dir = ? AND file_id <> ? AND (path = ? OR (path >= ? AND path < ?))",
		driverName, false, "", path, prefix, upper).
		Order("modified_at ASC, file_id ASC").
		Find(&files).Error; err != nil {
		return nil, err
	}
	return files, nil
}

func (s *RemoteFileCacheStore) DeleteByFileIDs(db *gorm.DB, driverName string, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	return db.Where("driver_name = ? AND file_id IN ?", driverName, fileIDs).Delete(&RemoteFileCache{}).Error
}

func (s *RemoteFileCacheStore) Upsert(db *gorm.DB, file RemoteFileCache) error {
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "driver_name"}, {Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"parent_path",
			"file_id",
			"parent_id",
			"name",
			"is_dir",
			"size",
			"modified_at",
			"pick_code",
			"sha1",
			"updated_at",
		}),
	}).Create(&file).Error
}

// remoteFileCacheReplaceBatchSize 控制在事务里每条 INSERT 的批量行数。
// 100 行一条语句既能摊薄 SQL 解析/往返开销，又不会让单条语句过长。
const remoteFileCacheReplaceBatchSize = 100

var (
	// remoteFileCacheDirUpsert 与会话无关（只含列名），可跨事务/重试复用；
	// 放在事务外构造，避免在持有写锁时重复做取列表这类纯内存工作。
	remoteFileCacheDirUpsert = clause.OnConflict{
		Columns:   []clause.Column{{Name: "driver_name"}, {Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{"folder_id", "updated_at"}),
	}
	remoteFileCacheFileUpsert = clause.OnConflict{
		Columns: []clause.Column{{Name: "driver_name"}, {Name: "path"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"parent_path",
			"file_id",
			"parent_id",
			"name",
			"is_dir",
			"size",
			"modified_at",
			"pick_code",
			"sha1",
			"updated_at",
		}),
	}
)

// dedupeRemoteFileCacheRows 在事务外整理待写入的行。
//
// 唯一键是 (driver_name, path)，同一批数据里出现重复 path 时，事务内逐条 upsert 的
// 效果是「后出现的覆盖先出现的」；这里提前合并成一条，既保持同样结果，又减少了写锁
// 持有期间的语句数和页写入量。
func dedupeRemoteFileCacheRows(files []RemoteFileCache) []RemoteFileCache {
	if len(files) == 0 {
		return nil
	}
	rows := make([]RemoteFileCache, 0, len(files))
	index := make(map[string]int, len(files))
	for _, file := range files {
		key := file.DriverName + "\x00" + file.Path
		if at, ok := index[key]; ok {
			rows[at] = file
			continue
		}
		index[key] = len(rows)
		rows = append(rows, file)
	}
	return rows
}

// ReplaceChildren 用给定文件列表整体替换某目录的缓存，语义是「要么全部替换成功，
// 要么保持原状」（dir 的 upsert、旧行删除、新行写入在同一个事务里）。
//
// 这是已知的长写事务：行数多、持锁久，会挡住日志/钱包等其它写入。所以这里做两件事：
//  1. 把能挪到事务外的工作（去重、冲突子句构造）全部挪出去，只有纯写入留在锁内；
//  2. 用 RetryTransactionOnBusyWithPolicy 包住整个事务 —— 整体替换是幂等的，busy 时
//     重放得到同样的结果，不会产生重复行（每次重试都是全新事务，前一次已回滚）。
//
// 策略选择：本方法的调用点都是同步 HTTP 请求路径（server/file_manager.go 的
// saveManaged115FileCache、文件管理等目录缓存刷新），写失败只会被记一条
// warn 日志、下次访问会重新拉取，所以用保守的 InteractiveBusyRetryPolicy（最多 1 次
// 重试），避免接口因为几次 busy 等待被拖长到几十秒。
func (s *RemoteFileCacheStore) ReplaceChildren(db *gorm.DB, dir RemoteFileDirCache, files []RemoteFileCache) error {
	return s.replaceChildren(db, dir, files, InteractiveBusyRetryPolicy())
}

// replaceChildren 是 ReplaceChildren 的实际实现，重试策略由调用方给出。
// 单独拆出来是为了让测试能注入更宽松的策略，从而用确定的时序复现「真实 SQLITE_BUSY
// 被重试掉」；生产入口只允许 InteractiveBusyRetryPolicy。
func (s *RemoteFileCacheStore) replaceChildren(db *gorm.DB, dir RemoteFileDirCache, files []RemoteFileCache, policy BusyRetryPolicy) error {
	rows := dedupeRemoteFileCacheRows(files)
	ctx := contextFromDB(db)

	return RetryTransactionOnBusyWithPolicy(ctx, policy, db, func(tx *gorm.DB) error {
		// 按值复制：gorm 会往传入的结构体里回填自增 ID / 更新时间戳，重试时如果复用
		// 同一个变量，第二次尝试就会带上一次（已回滚）事务里的主键。
		dirRow := dir
		if err := tx.Clauses(remoteFileCacheDirUpsert).Create(&dirRow).Error; err != nil {
			return err
		}
		if err := tx.Where("driver_name = ? AND parent_path = ?", dir.DriverName, dir.Path).
			Delete(&RemoteFileCache{}).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		batch := make([]RemoteFileCache, len(rows))
		copy(batch, rows)
		return tx.Clauses(remoteFileCacheFileUpsert).
			CreateInBatches(batch, remoteFileCacheReplaceBatchSize).Error
	})
}
