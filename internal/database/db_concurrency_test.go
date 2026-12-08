package database

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

const (
	concurrencyReaders         = 8
	concurrencyReadIterations  = 60
	concurrencyWriters         = 4
	concurrencyWriteIterations = 20
)

// TestConcurrentReadWriteOnFileDB 在文件库上并发跑多个读 goroutine 和少量写 goroutine，
// 验证多连接配置下不会出现 SQLITE_BUSY / locked、不会死锁，且数据保持一致。
func TestConcurrentReadWriteOnFileDB(t *testing.T) {
	db := openTestFileDB(t, 0)
	if err := db.AutoMigrate(&ApiRequestLog{}, &EmbyUserAccount{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	const seedRows = 200
	seed := make([]ApiRequestLog, 0, seedRows)
	for i := 0; i < seedRows; i++ {
		seed = append(seed, ApiRequestLog{
			EventType:   "request",
			Category:    "test",
			Method:      "GET",
			URL:         fmt.Sprintf("/api/seed/%d", i),
			StatusCode:  200,
			IsSuccess:   true,
			Duration:    int64(i),
			AccountName: "seed",
		})
	}
	if err := db.CreateInBatches(seed, 100).Error; err != nil {
		t.Fatalf("seed failed: %v", err)
	}
	if err := db.Create(&EmbyUserAccount{EmbyUserID: "concurrent-user", EmbyUserName: "concurrent", Granules: 0}).Error; err != nil {
		t.Fatalf("seed account failed: %v", err)
	}

	var (
		errMu  sync.Mutex
		errs   []error
		wg     sync.WaitGroup
		done   = make(chan struct{})
		record = func(err error) {
			if err == nil {
				return
			}
			errMu.Lock()
			defer errMu.Unlock()
			errs = append(errs, err)
		}
	)

	for i := 0; i < concurrencyReaders; i++ {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for j := 0; j < concurrencyReadIterations; j++ {
				var logs []ApiRequestLog
				if err := db.Where("is_success = ?", true).
					Order("id DESC").
					Limit(20).
					Find(&logs).Error; err != nil {
					record(fmt.Errorf("reader %d find: %w", readerID, err))
					return
				}
				var count int64
				if err := db.Model(&ApiRequestLog{}).Where("event_type = ?", "request").Count(&count).Error; err != nil {
					record(fmt.Errorf("reader %d count: %w", readerID, err))
					return
				}
				// 模拟仪表盘轮询的聚合查询。
				var average float64
				if err := db.Model(&ApiRequestLog{}).
					Where("created_at > ?", time.Time{}).
					Select("COALESCE(AVG(duration), 0)").
					Scan(&average).Error; err != nil {
					record(fmt.Errorf("reader %d aggregate: %w", readerID, err))
					return
				}
			}
		}(i)
	}

	for i := 0; i < concurrencyWriters; i++ {
		wg.Add(1)
		go func(writerID int) {
			defer wg.Done()
			for j := 0; j < concurrencyWriteIterations; j++ {
				if err := db.Create(&ApiRequestLog{
					EventType:  "request",
					Category:   "test",
					Method:     "POST",
					URL:        fmt.Sprintf("/api/write/%d/%d", writerID, j),
					StatusCode: 200,
					IsSuccess:  true,
				}).Error; err != nil {
					record(fmt.Errorf("writer %d insert: %w", writerID, err))
					return
				}
				// 与 adjustWalletTx 同样的「事务内先读后写」模式：
				// WAL + 默认 deferred 事务在此时会拿不到写锁并直接返回 SQLITE_BUSY。
				if err := db.Transaction(func(tx *gorm.DB) error {
					var account EmbyUserAccount
					if err := tx.Where("emby_user_id = ?", "concurrent-user").First(&account).Error; err != nil {
						return err
					}
					return tx.Model(&EmbyUserAccount{}).
						Where("emby_user_id = ?", "concurrent-user").
						Update("granules", account.Granules+1).Error
				}); err != nil {
					record(fmt.Errorf("writer %d transaction: %w", writerID, err))
					return
				}
			}
		}(i)
	}

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(120 * time.Second):
		t.Fatalf("并发读写超时（疑似死锁）：readers=%d writers=%d", concurrencyReaders, concurrencyWriters)
	}

	errMu.Lock()
	defer errMu.Unlock()
	if len(errs) > 0 {
		var busy []string
		for _, err := range errs {
			if IsSQLiteBusy(err) {
				busy = append(busy, err.Error())
			}
		}
		if len(busy) > 0 {
			t.Fatalf("出现 SQLITE_BUSY/locked 错误 %d 个，首个: %v", len(busy), busy[0])
		}
		t.Fatalf("并发读写出现 %d 个错误，首个: %v", len(errs), errs[0])
	}

	// 数据一致性：写入行数、钱包累加值都必须精确等于预期。
	var logCount int64
	if err := db.Model(&ApiRequestLog{}).Where("category = ?", "test").Count(&logCount).Error; err != nil {
		t.Fatalf("count logs failed: %v", err)
	}
	wantLogs := int64(seedRows + concurrencyWriters*concurrencyWriteIterations)
	if logCount != wantLogs {
		t.Fatalf("api_request_logs 行数 = %d, want %d（写入丢失）", logCount, wantLogs)
	}

	var account EmbyUserAccount
	if err := db.Where("emby_user_id = ?", "concurrent-user").First(&account).Error; err != nil {
		t.Fatalf("load account failed: %v", err)
	}
	wantGranules := int64(concurrencyWriters * concurrencyWriteIterations)
	if account.Granules != wantGranules {
		t.Fatalf("granules = %d, want %d（丢更新）", account.Granules, wantGranules)
	}
}

// TestReadsNotBlockedByOpenWriteTransaction 复现原问题的关键场景：写事务未提交时，
// 读请求不应该被全站唯一的数据库连接阻塞。
func TestReadsNotBlockedByOpenWriteTransaction(t *testing.T) {
	db := openTestFileDB(t, 0)
	if err := db.AutoMigrate(&ApiRequestLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	if err := db.Create(&ApiRequestLog{EventType: "request", Category: "test", URL: "/api/before", IsSuccess: true}).Error; err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	writeDone := make(chan error, 1)

	go func() {
		writeDone <- db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&ApiRequestLog{EventType: "request", Category: "test", URL: "/api/open-tx", IsSuccess: true}).Error; err != nil {
				return err
			}
			close(writeStarted)
			<-releaseWrite
			return nil
		})
	}()

	select {
	case <-writeStarted:
	case <-time.After(30 * time.Second):
		close(releaseWrite)
		t.Fatal("写事务没有开始（疑似死锁）")
	}

	readDone := make(chan error, 1)
	go func() {
		var count int64
		readDone <- db.Model(&ApiRequestLog{}).Where("category = ?", "test").Count(&count).Error
	}()

	select {
	case err := <-readDone:
		if err != nil {
			close(releaseWrite)
			t.Fatalf("写事务开启期间读失败: %v", err)
		}
	case <-time.After(15 * time.Second):
		close(releaseWrite)
		t.Fatal("写事务开启期间读被阻塞：连接池需要大于 1 才能让读不被慢写阻塞")
	}

	close(releaseWrite)
	if err := <-writeDone; err != nil {
		t.Fatalf("写事务失败: %v", err)
	}

	var total int64
	if err := db.Model(&ApiRequestLog{}).Where("category = ?", "test").Count(&total).Error; err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if total != 2 {
		t.Fatalf("rows = %d, want 2", total)
	}
}
