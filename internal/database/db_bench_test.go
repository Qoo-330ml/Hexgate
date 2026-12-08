package database

import (
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"
)

func seedBenchDB(b *testing.B, maxOpen, rows int) *gorm.DB {
	b.Helper()
	db, err := openDB(Config{
		DBPath:       filepath.Join(b.TempDir(), "bench.db"),
		MaxOpenConns: maxOpen,
	})
	if err != nil {
		b.Fatalf("open db failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		b.Fatalf("get sql.DB failed: %v", err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })

	if err := db.AutoMigrate(&ApiRequestLog{}); err != nil {
		b.Fatalf("migrate failed: %v", err)
	}
	batch := make([]ApiRequestLog, 0, 200)
	for i := 0; i < rows; i++ {
		batch = append(batch, ApiRequestLog{
			EventType:   "request",
			Category:    "bench",
			Method:      "GET",
			URL:         fmt.Sprintf("/api/bench/%d", i),
			StatusCode:  200,
			IsSuccess:   i%7 != 0,
			Duration:    int64(i % 300),
			AccountName: "bench",
		})
		if len(batch) == 200 {
			if err := db.CreateInBatches(batch, 200).Error; err != nil {
				b.Fatalf("seed failed: %v", err)
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := db.CreateInBatches(batch, 200).Error; err != nil {
			b.Fatalf("seed failed: %v", err)
		}
	}
	return db
}

// BenchmarkReadThroughput 对比旧的单连接配置和新的小连接池在并发读下的吞吐。
// 查询模拟仪表盘/日志轮询：按时间倒序取一页 + 一次计数聚合。
func BenchmarkReadThroughput(b *testing.B) {
	cases := []struct {
		name    string
		maxOpen int
	}{
		{name: "max_conns_1", maxOpen: 1},
		{name: "max_conns_default", maxOpen: 0},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			db := seedBenchDB(b, tc.maxOpen, 2000)

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					var logs []ApiRequestLog
					if err := db.Where("is_success = ?", true).
						Order("id DESC").
						Limit(50).
						Find(&logs).Error; err != nil {
						b.Error(err)
						return
					}
					var count int64
					if err := db.Model(&ApiRequestLog{}).Where("category = ?", "bench").Count(&count).Error; err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// BenchmarkReadThroughputWithWrites 在并发读里混入低频写（模拟 API 日志落库），
// 观察写锁对读吞吐的影响，以及多连接下是否会出现 SQLITE_BUSY。
func BenchmarkReadThroughputWithWrites(b *testing.B) {
	cases := []struct {
		name    string
		maxOpen int
	}{
		{name: "max_conns_1", maxOpen: 1},
		{name: "max_conns_default", maxOpen: 0},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			db := seedBenchDB(b, tc.maxOpen, 2000)
			var seq atomic.Int64

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					var logs []ApiRequestLog
					if err := db.Where("is_success = ?", true).
						Order("id DESC").
						Limit(20).
						Find(&logs).Error; err != nil {
						b.Error(err)
						return
					}
					// 每 20 次读写一条日志。
					if seq.Add(1)%20 == 0 {
						if err := db.Create(&ApiRequestLog{
							EventType:  "request",
							Category:   "bench-write",
							Method:     "POST",
							URL:        "/api/bench/write",
							StatusCode: 200,
							IsSuccess:  true,
						}).Error; err != nil {
							b.Error(err)
							return
						}
					}
				}
			})
		})
	}
}
