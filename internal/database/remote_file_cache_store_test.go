package database

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestRemoteFileCacheStoreCachesEmptyAndPopulatedDirectories(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&RemoteFileDirCache{}, &RemoteFileCache{}); err != nil {
		t.Fatal(err)
	}
	cache := NewRemoteFileCacheStore()
	dir := RemoteFileDirCache{DriverName: "cookie:0", Path: "media", FolderID: "dir-media"}

	if err := cache.ReplaceChildren(db, dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.GetDir(db, "cookie:0", "media"); err != nil {
		t.Fatalf("empty directory should still be cached: %v", err)
	}

	files := []RemoteFileCache{
		{DriverName: "cookie:0", ParentPath: "media", Path: "media/movie.mkv", FileID: "file-1", Name: "movie.mkv", Size: 10},
		{DriverName: "cookie:0", ParentPath: "media", Path: "media/tv", FileID: "dir-tv", Name: "tv", IsDir: true},
	}
	if err := cache.ReplaceChildren(db, dir, files); err != nil {
		t.Fatal(err)
	}
	got, err := cache.ListChildren(db, "cookie:0", "media")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "tv" || got[1].Name != "movie.mkv" {
		t.Fatalf("cached files = %+v", got)
	}
}

func TestRemoteFileCacheStoreSeparatesAccounts(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&RemoteFileDirCache{}, &RemoteFileCache{}); err != nil {
		t.Fatal(err)
	}
	cache := NewRemoteFileCacheStore()
	for _, driver := range []string{"cookie:0", "cookie:1"} {
		if err := cache.ReplaceChildren(db,
			RemoteFileDirCache{DriverName: driver, Path: "", FolderID: "0"},
			[]RemoteFileCache{{DriverName: driver, Path: driver + ".mkv", FileID: driver, Name: driver + ".mkv"}},
		); err != nil {
			t.Fatal(err)
		}
	}
	for _, driver := range []string{"cookie:0", "cookie:1"} {
		files, err := cache.ListChildren(db, driver, "")
		if err != nil || len(files) != 1 || files[0].FileID != driver {
			t.Fatalf("driver %s files=%+v err=%v", driver, files, err)
		}
	}
}

func TestRemoteFileCacheStoreUpsertsTransferredFileMetadata(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&RemoteFileCache{}); err != nil {
		t.Fatal(err)
	}
	cache := NewRemoteFileCacheStore()
	path := "Hexgate/video/movie/movie.mkv"
	if err := cache.Upsert(db, RemoteFileCache{
		DriverName: "guest-a",
		ParentPath: "Hexgate/video/movie",
		Path:       path,
		FileID:     "file-1",
		Name:       "movie.mkv",
		Size:       123,
		PickCode:   "pc-1",
		SHA1:       "ABC",
	}); err != nil {
		t.Fatal(err)
	}
	if err := cache.Upsert(db, RemoteFileCache{
		DriverName: "guest-a",
		ParentPath: "Hexgate/video/movie",
		Path:       path,
		FileID:     "file-2",
		Name:       "movie.mkv",
		Size:       123,
		PickCode:   "pc-2",
		SHA1:       "DEF",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := cache.GetByPath(db, "guest-a", path)
	if err != nil {
		t.Fatal(err)
	}
	if got.FileID != "file-2" || got.PickCode != "pc-2" || got.SHA1 != "DEF" {
		t.Fatalf("unexpected cached file: %#v", got)
	}
}

func TestRemoteFileCacheStoreListsAndDeletesNestedFilesUnderPath(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&RemoteFileCache{}); err != nil {
		t.Fatal(err)
	}
	cache := NewRemoteFileCacheStore()
	files := []RemoteFileCache{
		{DriverName: "guest-a", Path: "Hexgate/root.mkv", FileID: "root", Size: 10},
		{DriverName: "guest-a", Path: "Hexgate/tv/show.mkv", FileID: "nested", Size: 20},
		{DriverName: "guest-a", Path: "Other/keep.mkv", FileID: "outside", Size: 30},
		{DriverName: "guest-b", Path: "Hexgate/keep.mkv", FileID: "other-account", Size: 40},
	}
	for _, file := range files {
		if err := cache.Upsert(db, file); err != nil {
			t.Fatal(err)
		}
	}

	got, err := cache.ListFilesUnderPath(db, "guest-a", "Hexgate")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].FileID != "nested" || got[1].FileID != "root" {
		t.Fatalf("files under Hexgate = %#v", got)
	}
	if err := cache.DeleteByFileIDs(db, "guest-a", []string{"root", "nested"}); err != nil {
		t.Fatal(err)
	}
	got, err = cache.ListFilesUnderPath(db, "guest-a", "Hexgate")
	if err != nil || len(got) != 0 {
		t.Fatalf("files after delete = %#v, err=%v", got, err)
	}
}

// buildRemoteFiles 生成一批某目录下的文件条目，用于并发/重试测试。
func buildRemoteFiles(driverName, parent string, count int) []RemoteFileCache {
	files := make([]RemoteFileCache, 0, count)
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("file-%04d.mkv", i)
		files = append(files, RemoteFileCache{
			DriverName: driverName,
			ParentPath: parent,
			Path:       parent + "/" + name,
			FileID:     fmt.Sprintf("%s-%d", parent, i),
			Name:       name,
			Size:       int64(i + 1),
		})
	}
	return files
}

// TestRemoteFileCacheStoreReplaceChildrenDedupesDuplicatePaths 确保事务外的去重
// 不改变语义：同一 (driver_name, path) 重复出现时，仍然是「后写覆盖先写」。
func TestRemoteFileCacheStoreReplaceChildrenDedupesDuplicatePaths(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&RemoteFileDirCache{}, &RemoteFileCache{}); err != nil {
		t.Fatal(err)
	}
	cache := NewRemoteFileCacheStore()
	dir := RemoteFileDirCache{DriverName: "cookie:0", Path: "media", FolderID: "dir-media"}
	files := []RemoteFileCache{
		{DriverName: "cookie:0", ParentPath: "media", Path: "media/a.mkv", FileID: "old", Name: "a.mkv", Size: 1},
		{DriverName: "cookie:0", ParentPath: "media", Path: "media/b.mkv", FileID: "b", Name: "b.mkv", Size: 2},
		{DriverName: "cookie:0", ParentPath: "media", Path: "media/a.mkv", FileID: "new", Name: "a.mkv", Size: 3},
	}
	if err := cache.ReplaceChildren(db, dir, files); err != nil {
		t.Fatal(err)
	}
	got, err := cache.ListChildren(db, "cookie:0", "media")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("重复 path 应只落一行，得到 %d 行: %+v", len(got), got)
	}
	for _, file := range got {
		if file.Path == "media/a.mkv" && (file.FileID != "new" || file.Size != 3) {
			t.Fatalf("重复 path 应保留最后一条，得到 %+v", file)
		}
	}
}

// TestRemoteFileCacheStoreReplaceChildrenConcurrentWithSystemLogWrites 是核心回归
// 测试：长写事务 ReplaceChildren 与普通 system_logs 写入并发时，两边都必须成功，
// 且不能出现 SQLITE_BUSY / database is locked。
//
// 用文件库 + 4 连接（与生产默认一致），因为内存库只有 1 条连接，根本不会争锁。
func TestRemoteFileCacheStoreReplaceChildrenConcurrentWithSystemLogWrites(t *testing.T) {
	db := openTestFileDB(t, 4)
	if err := db.AutoMigrate(&RemoteFileDirCache{}, &RemoteFileCache{}, &SystemLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	cache := NewRemoteFileCacheStore()
	dir := RemoteFileDirCache{DriverName: "cookie:0", Path: "media", FolderID: "dir-media"}

	const (
		rounds        = 3
		filesPerRound = 600
		logWriters    = 3
		logsPerWriter = 40
	)

	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
		errs  []error
	)
	record := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		defer errMu.Unlock()
		errs = append(errs, err)
	}

	// 日志写入方：只做单条 INSERT，不做任何重试 —— 能不能成功完全依赖 SQLite 的
	// busy_timeout 排队 + ReplaceChildren 缩短的持锁时间。
	for writer := 0; writer < logWriters; writer++ {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			for i := 0; i < logsPerWriter; i++ {
				err := NewSystemLogStore().Create(db, "info", "concurrency",
					fmt.Sprintf("writer %d log %d", writer, i), nil)
				if err != nil {
					record(fmt.Errorf("日志写入 writer=%d i=%d: %w", writer, i, err))
					return
				}
			}
		}(writer)
	}

	// 目录替换方：多轮整目录替换，模拟真实同步中的长写事务。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for round := 0; round < rounds; round++ {
			files := buildRemoteFiles("cookie:0", "media", filesPerRound)
			if err := cache.ReplaceChildren(db, dir, files); err != nil {
				record(fmt.Errorf("第 %d 轮 ReplaceChildren: %w", round, err))
				return
			}
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(120 * time.Second):
		t.Fatal("ReplaceChildren 与日志写入并发超时（疑似死锁）")
	}

	errMu.Lock()
	defer errMu.Unlock()
	for _, err := range errs {
		if IsSQLiteBusy(err) {
			t.Fatalf("并发写入出现 SQLITE_BUSY/locked: %v", err)
		}
	}
	if len(errs) > 0 {
		t.Fatalf("并发写入出现 %d 个错误，首个: %v", len(errs), errs[0])
	}

	// 最终状态：最后一次替换的 600 行完整落库，日志一条不少。
	got, err := cache.ListChildren(db, "cookie:0", "media")
	if err != nil {
		t.Fatalf("list children failed: %v", err)
	}
	if len(got) != filesPerRound {
		t.Fatalf("替换后行数 = %d, want %d", len(got), filesPerRound)
	}
	var logCount int64
	if err := db.Model(&SystemLog{}).Where("category = ?", "concurrency").Count(&logCount).Error; err != nil {
		t.Fatalf("count system logs failed: %v", err)
	}
	if want := int64(logWriters * logsPerWriter); logCount != want {
		t.Fatalf("system_logs 行数 = %d, want %d（写入丢失）", logCount, want)
	}
}

// openShortBusyTimeoutTestDB 打开一个 busy_timeout 只有 30ms 的文件库。
//
// 生产是 15s 等待窗口，沿用这个值要复现 SQLITE_BUSY 得让写锁被独占 15s 以上，
// 测试根本没法跑。把等待窗口压到 30ms 就能在几百毫秒内复现「锁被占满 → busy」，
// 从而真正走到重试路径（而不是靠 15s 的等待「自然通过」）。
//
// 注意：这只影响本测试自建的库，生产 DSN / 连接池参数（见 sqlite_dsn.go）未改动。
func openShortBusyTimeoutTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hexgate_short_busy.db")
	dsn := fmt.Sprintf(
		"%s?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=30"+
			"&_pragma=busy_timeout(30)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"+
			"&_txlock=immediate", path)
	db, err := gorm.Open(getSQLiteDialector(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open short busy db failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(4)
	sqlDB.SetMaxIdleConns(4)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// writeLockHolder 是一个「一直持有写锁，直到显式 Release」的事务。
//
// 用显式 release 而不是 sleep，是为了让测试既不依赖机器速度，又不会白等固定时长。
type writeLockHolder struct {
	started chan struct{}
	release chan struct{}
	done    chan error
	once    sync.Once
}

func holdWriteLock(t *testing.T, db *gorm.DB) *writeLockHolder {
	t.Helper()
	h := &writeLockHolder{
		started: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan error, 1),
	}
	go func() {
		h.done <- db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&SystemLog{Level: "info", Category: "lock-holder", Message: "hold"}).Error; err != nil {
				return err
			}
			close(h.started)
			<-h.release
			return nil
		})
	}()
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("持锁事务没有开始")
	}
	return h
}

// releaseAfter 在 d 之后放锁；到点后调用 Release 仍会等待事务结束。
func (h *writeLockHolder) releaseAfter(d time.Duration) *time.Timer {
	return time.AfterFunc(d, func() {
		h.once.Do(func() { close(h.release) })
	})
}

func (h *writeLockHolder) Release(t *testing.T) {
	t.Helper()
	h.once.Do(func() { close(h.release) })
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("持锁事务失败: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("持锁事务没有结束")
	}
}

// TestShortBusyTimeoutHasNoRetryBaseline 是对照组：证明这个库配置下不开重试就真的会
// 拿到 SQLITE_BUSY，否则下面「重试后成功」的测试可能只是空转通过。
func TestShortBusyTimeoutHasNoRetryBaseline(t *testing.T) {
	db := openShortBusyTimeoutTestDB(t)
	if err := db.AutoMigrate(&SystemLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	holder := holdWriteLock(t, db)
	err := db.Exec("DELETE FROM system_logs").Error
	holder.Release(t)
	if !IsSQLiteBusy(err) {
		t.Fatalf("对照组应拿到 busy 错误，得到 %v", err)
	}
}

// patientBusyPolicy 是测试专用的「耐心」策略：尝试次数多、退避短。
// 目的是让「真实 busy 重试」的时序变得确定 —— 只要写锁一直占着，它就会持续重试，
// 直到某个尝试正好在一次锁释放之后拿到锁，从而不依赖任何固定的 sleep/比值假设。
func patientBusyPolicy() BusyRetryPolicy {
	return BusyRetryPolicy{
		MaxAttempts: 40,
		BaseDelay:   5 * time.Millisecond,
		MaxDelay:    20 * time.Millisecond,
		MaxBackoff:  3 * time.Second,
	}
}

// TestRemoteFileCacheStoreReplaceChildrenRetriesThroughBusy 验证 ReplaceChildren 的
// 事务体在真实 SQLITE_BUSY 下靠整体重放成功。
//
// 时序设计（不依赖竞速）：
//   - 持锁事务一直占着写锁，测试在 350ms 后放锁；
//   - 用「耐心」策略跑同一段事务体：每次尝试都会等满 busy_timeout 后失败，
//     40 次尝试的总时长（≥ 30ms×40）远大于 350ms，所以必然有某次尝试在放锁后
//     拿到锁并成功；
//   - 断言耗时 ≥ 300ms，说明它确实被写锁挡住过，而不是空转通过。
func TestRemoteFileCacheStoreReplaceChildrenRetriesThroughBusy(t *testing.T) {
	db := openShortBusyTimeoutTestDB(t)
	if err := db.AutoMigrate(&RemoteFileDirCache{}, &RemoteFileCache{}, &SystemLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	cache := NewRemoteFileCacheStore()
	dir := RemoteFileDirCache{DriverName: "cookie:0", Path: "media", FolderID: "dir-media"}
	files := buildRemoteFiles("cookie:0", "media", 300)

	holder := holdWriteLock(t, db)
	timer := holder.releaseAfter(350 * time.Millisecond)
	defer timer.Stop()

	start := time.Now()
	err := cache.replaceChildren(db, dir, files, patientBusyPolicy())
	elapsed := time.Since(start)
	holder.Release(t)

	if err != nil {
		t.Fatalf("ReplaceChildren 应在 busy 重试后成功，得到 %v", err)
	}
	if elapsed < 300*time.Millisecond {
		t.Fatalf("耗时 %v 太短，说明没有真正被占住的写锁挡住", elapsed)
	}

	got, err := cache.ListChildren(db, "cookie:0", "media")
	if err != nil {
		t.Fatalf("list children failed: %v", err)
	}
	if len(got) != len(files) {
		t.Fatalf("行数 = %d, want %d", len(got), len(files))
	}
}

// TestRemoteFileCacheStoreReplaceChildrenRequestPathGivesUpQuickly 固化「同步请求
// 路径只用保守策略」：ReplaceChildren 走 InteractiveBusyRetryPolicy（最多 1 次重试），
// 所以写锁被长时间占住时，它会在 ~2 次 busy 等待之后就把错误交出去，而不是一直重试到
// 接口超时。error 会被调用方记为 warn 日志，缓存下次访问再重建。
func TestRemoteFileCacheStoreReplaceChildrenRequestPathGivesUpQuickly(t *testing.T) {
	db := openShortBusyTimeoutTestDB(t)
	if err := db.AutoMigrate(&RemoteFileDirCache{}, &RemoteFileCache{}, &SystemLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	cache := NewRemoteFileCacheStore()
	dir := RemoteFileDirCache{DriverName: "cookie:0", Path: "media", FolderID: "dir-media"}
	files := buildRemoteFiles("cookie:0", "media", 100)

	holder := holdWriteLock(t, db)
	// 写锁至少占住 1.5s：远大于「1 次重试」所需的时间，保证失败不是偶然。
	timer := holder.releaseAfter(1500 * time.Millisecond)
	defer timer.Stop()

	start := time.Now()
	err := cache.ReplaceChildren(db, dir, files)
	elapsed := time.Since(start)
	holder.Release(t)

	if !IsSQLiteBusy(err) {
		t.Fatalf("写锁一直占着时应返回 busy 错误，得到 %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("同步请求路径不应长时间重试，耗时 %v", elapsed)
	}
}
