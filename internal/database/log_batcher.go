package database

import (
	"sync"
	"time"

	"gorm.io/gorm"
)

const (
	defaultLogBatchSize      = 64
	defaultLogBatchMaxBuffer = 2048
	defaultLogFlushInterval  = 250 * time.Millisecond
)

// logBatcher 将高频系统日志与接口请求日志聚合成微批后在单个 SQLite 事务中落盘，
// 显著降低高并发播放、刮削与 API 轮询时的写锁争用与 WAL fsync 次数。
type logBatcher struct {
	store         *Store
	maxBatch      int
	maxBuffer     int
	flushInterval time.Duration

	mu       sync.Mutex
	sysBuf   []SystemLog
	apiBuf   []ApiRequestLog
	closed   bool
	notifyCh chan struct{}
	stopCh   chan struct{}
	doneCh   chan struct{}

	flushMu sync.Mutex
}

func newLogBatcher(store *Store, maxBatch int, flushInterval time.Duration) *logBatcher {
	if maxBatch <= 0 {
		maxBatch = defaultLogBatchSize
	}
	if flushInterval <= 0 {
		flushInterval = defaultLogFlushInterval
	}
	b := &logBatcher{
		store:         store,
		maxBatch:      maxBatch,
		maxBuffer:     defaultLogBatchMaxBuffer,
		flushInterval: flushInterval,
		notifyCh:      make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go b.loop()
	return b
}

func (b *logBatcher) enqueueSystem(entry SystemLog) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	if len(b.sysBuf) >= b.maxBuffer {
		b.mu.Unlock()
		return true
	}
	b.sysBuf = append(b.sysBuf, entry)
	shouldFlush := len(b.sysBuf) >= b.maxBatch
	b.mu.Unlock()

	if shouldFlush {
		b.signalFlush()
	}
	return true
}

func (b *logBatcher) enqueueApi(entry ApiRequestLog) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	if len(b.apiBuf) >= b.maxBuffer {
		b.mu.Unlock()
		return true
	}
	b.apiBuf = append(b.apiBuf, entry)
	shouldFlush := len(b.apiBuf) >= b.maxBatch
	b.mu.Unlock()

	if shouldFlush {
		b.signalFlush()
	}
	return true
}

func (b *logBatcher) signalFlush() {
	select {
	case b.notifyCh <- struct{}{}:
	default:
	}
}

func (b *logBatcher) loop() {
	defer close(b.doneCh)
	ticker := time.NewTicker(b.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.notifyCh:
			b.flush()
		case <-ticker.C:
			b.flush()
		case <-b.stopCh:
			b.flush()
			return
		}
	}
}

func (b *logBatcher) flush() {
	if b == nil {
		return
	}
	b.flushMu.Lock()
	defer b.flushMu.Unlock()

	b.mu.Lock()
	sysBatch := b.sysBuf
	b.sysBuf = nil
	apiBatch := b.apiBuf
	b.apiBuf = nil
	b.mu.Unlock()

	if len(sysBatch) == 0 && len(apiBatch) == 0 {
		return
	}
	if b.store == nil || b.store.DB == nil {
		return
	}

	writeBatches := func(db *gorm.DB) error {
		if len(sysBatch) > 0 {
			if err := b.store.SystemLogs.BatchCreate(db, sysBatch); err != nil {
				return err
			}
		}
		if len(apiBatch) > 0 {
			if err := b.store.ApiRequestLogs.BatchCreate(db, apiBatch); err != nil {
				return err
			}
		}
		return nil
	}

	var err error
	if len(sysBatch)+len(apiBatch) == 1 {
		err = writeBatches(b.store.DB)
	} else {
		err = b.store.DB.Transaction(writeBatches)
	}
	if err != nil && b.store.logger != nil {
		b.store.logger.Warnf("批量写入日志失败 (system=%d api=%d): %v", len(sysBatch), len(apiBatch), err)
	}
}

func (b *logBatcher) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	close(b.stopCh)
	b.mu.Unlock()

	<-b.doneCh
}
