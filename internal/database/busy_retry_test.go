package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// newTestBusyError 造一个和真实驱动文本一致的 busy 错误（IsSQLiteBusy 靠文本判定，
// 两种构建标签下驱动错误类型不同，所以测试也用文本模拟）。
func newTestBusyError(tag string) error {
	return fmt.Errorf("%s: database is locked", tag)
}

// fastBusyPolicy 是测试用的小退避策略：语义和默认策略一致，只是把毫秒级等待压到
// 微秒级，避免单元测试被退避时间拖慢。
func fastBusyPolicy(maxAttempts int) BusyRetryPolicy {
	return BusyRetryPolicy{
		MaxAttempts: maxAttempts,
		BaseDelay:   time.Microsecond,
		MaxDelay:    4 * time.Microsecond,
		MaxBackoff:  time.Second,
	}
}

func TestRetryOnBusyRetriesBusyThenSucceeds(t *testing.T) {
	var calls int
	err := RetryOnBusyWithPolicy(context.Background(), fastBusyPolicy(5), func() error {
		calls++
		if calls < 3 {
			// 用 %w 包装：真实调用链里 busy 错误也常被上层包装过。
			return fmt.Errorf("replace children: %w", newTestBusyError("attempt"))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("busy 后恢复应该成功，得到 %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

func TestRetryOnBusyReturnsNonBusyErrorImmediately(t *testing.T) {
	sentinel := errors.New("UNIQUE constraint failed: remote_file_cache.path")
	var calls int
	err := RetryOnBusyWithPolicy(context.Background(), fastBusyPolicy(5), func() error {
		calls++
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("非 busy 错误应原样返回，得到 %v", err)
	}
	if calls != 1 {
		t.Fatalf("非 busy 错误不应重试，calls = %d", calls)
	}
}

func TestRetryOnBusyReturnsLastErrorWhenExhausted(t *testing.T) {
	const maxAttempts = 4
	var calls int
	err := RetryOnBusyWithPolicy(context.Background(), fastBusyPolicy(maxAttempts), func() error {
		calls++
		return newTestBusyError(fmt.Sprintf("attempt-%d", calls))
	})
	if calls != maxAttempts {
		t.Fatalf("calls = %d, want %d", calls, maxAttempts)
	}
	if err == nil || !IsSQLiteBusy(err) {
		t.Fatalf("耗尽后应返回最后一次 busy 错误，得到 %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("attempt-%d", maxAttempts)) {
		t.Fatalf("应返回最后一次错误（attempt-%d），得到 %v", maxAttempts, err)
	}
}

func TestRetryOnBusyStopsWhenContextCanceledDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	policy := BusyRetryPolicy{
		MaxAttempts: 5,
		BaseDelay:   10 * time.Millisecond,
		MaxDelay:    20 * time.Millisecond,
		MaxBackoff:  time.Second,
	}
	var calls int
	err := RetryOnBusyWithPolicy(ctx, policy, func() error {
		calls++
		// 第一次失败后请求被取消：退避等待期间必须立刻放弃，不能再写库。
		cancel()
		return newTestBusyError("attempt")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 取消应返回 context.Canceled 包装错误，得到 %v", err)
	}
	if calls != 1 {
		t.Fatalf("ctx 取消后不应继续尝试，calls = %d", calls)
	}
	if IsSQLiteBusy(err) {
		t.Fatalf("取消错误不应被识别成 busy（否则外层可能再套一层重试）：%v", err)
	}
}

func TestRetryOnBusyDoesNotRunWhenContextAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var calls int
	err := RetryOnBusy(ctx, func() error {
		calls++
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 已取消应直接返回 context.Canceled，得到 %v", err)
	}
	if calls != 0 {
		t.Fatalf("ctx 已取消时不应执行 fn，calls = %d", calls)
	}
}

// TestRetryOnBusyHonorsBackoffBudget 验证退避预算：预算比第一次退避还小时不应继续等待。
func TestRetryOnBusyHonorsBackoffBudget(t *testing.T) {
	policy := BusyRetryPolicy{
		MaxAttempts: 10,
		BaseDelay:   time.Hour,
		MaxDelay:    time.Hour,
		MaxBackoff:  time.Millisecond,
	}
	var calls int
	start := time.Now()
	err := RetryOnBusyWithPolicy(context.Background(), policy, func() error {
		calls++
		return newTestBusyError("attempt")
	})
	if calls != 1 {
		t.Fatalf("退避预算不足时不应继续重试，calls = %d", calls)
	}
	if !IsSQLiteBusy(err) {
		t.Fatalf("应返回最后一次 busy 错误，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("预算生效时不应真的等待 %v", elapsed)
	}
}

// TestRetryOnBusyRetriesDespiteSlowFn 是预算语义的回归测试：预算只统计「退避等待」，
// fn 自身耗时（生产上可能是一次漫长的 busy handler 等待）不计入，否则第一次失败就会
// 把预算花光、重试永远不发生。
func TestRetryOnBusyRetriesDespiteSlowFn(t *testing.T) {
	policy := BusyRetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   time.Millisecond,
		MaxDelay:    2 * time.Millisecond,
		MaxBackoff:  5 * time.Millisecond,
	}
	const fnDuration = 50 * time.Millisecond // 远大于 MaxBackoff
	var calls int
	err := RetryOnBusyWithPolicy(context.Background(), policy, func() error {
		calls++
		time.Sleep(fnDuration) // 模拟「一次尝试自己就等了很久」
		if calls < 3 {
			return newTestBusyError("slow attempt")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("fn 很慢也应当继续重试直到成功，得到 %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3（fn 耗时不应消耗退避预算）", calls)
	}
}

// TestRetryOnBusyRetriesWithProductionLikeBusyWindow 用接近生产比例的默认策略 +
// 单次尝试耗时≈busy 等待窗口，证明「第一次 busy 失败后仍然会发生重试」。
// 这是审查发现的 P1 问题的直接回归测试（旧实现按墙钟时间算预算，首次失败即放弃）。
func TestRetryOnBusyRetriesWithProductionLikeBusyWindow(t *testing.T) {
	policy := DefaultBusyRetryPolicy()
	if policy.MaxAttempts != 3 {
		t.Fatalf("默认策略尝试次数 = %d, want 3", policy.MaxAttempts)
	}
	const busyWindow = 100 * time.Millisecond // 模拟单次 busy 等待（按比例缩小）
	var calls int
	err := RetryOnBusyWithPolicy(context.Background(), policy, func() error {
		calls++
		time.Sleep(busyWindow)
		if calls < policy.MaxAttempts {
			return newTestBusyError("busy window")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("应在重试后成功，得到 %v", err)
	}
	if calls != policy.MaxAttempts {
		t.Fatalf("calls = %d, want %d（首次 busy 失败后必须还能重试）", calls, policy.MaxAttempts)
	}
}

// TestBusyRetryPoliciesDifferForBackgroundAndRequestPaths 固化两套策略的差异：
// 后台路径 3 次尝试、同步请求路径 2 次尝试（只重试 1 次）。用注入的 sleep 去掉真实等待。
func TestBusyRetryPoliciesDifferForBackgroundAndRequestPaths(t *testing.T) {
	attemptsWith := func(policy BusyRetryPolicy) int {
		policy.sleep = func(context.Context, time.Duration) error { return nil }
		var calls int
		err := RetryOnBusyWithPolicy(context.Background(), policy, func() error {
			calls++
			return newTestBusyError("policy")
		})
		if !IsSQLiteBusy(err) {
			t.Fatalf("耗尽后应返回 busy 错误，得到 %v", err)
		}
		return calls
	}

	if got := attemptsWith(DefaultBusyRetryPolicy()); got != 3 {
		t.Fatalf("后台默认策略尝试次数 = %d, want 3", got)
	}
	if got := attemptsWith(InteractiveBusyRetryPolicy()); got != 2 {
		t.Fatalf("同步请求路径策略尝试次数 = %d, want 2（最多 1 次重试）", got)
	}
}

func TestBusyRetryBackoffGrowsCapsAndJitters(t *testing.T) {
	const base = 100 * time.Millisecond
	const maxDelay = 250 * time.Millisecond

	for _, tc := range []struct {
		name string
		rand float64
	}{
		{name: "jitter-low", rand: 0},
		{name: "jitter-high", rand: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := BusyRetryPolicy{
				MaxAttempts: 5,
				BaseDelay:   base,
				MaxDelay:    maxDelay,
			}.withDefaults()
			policy.rand = func() float64 { return tc.rand }

			// 期望的指数上界：100ms, 200ms, 250ms（封顶）, 250ms。
			wantUpper := []time.Duration{base, 2 * base, maxDelay, maxDelay}
			for i, upper := range wantUpper {
				delay := policy.backoff(i + 1)
				lower := upper / 2
				if delay < lower || delay > upper {
					t.Fatalf("attempt %d backoff = %v, want [%v, %v]", i+1, delay, lower, upper)
				}
				if tc.rand == 0 && delay != lower {
					t.Fatalf("jitter=0 时 attempt %d backoff = %v, want %v", i+1, delay, lower)
				}
				if tc.rand == 1 && delay != upper {
					t.Fatalf("jitter=1 时 attempt %d backoff = %v, want %v", i+1, delay, upper)
				}
			}
		})
	}
}

func TestRetryOnBusyIgnoresNilFunc(t *testing.T) {
	if err := RetryOnBusy(context.Background(), nil); err != nil {
		t.Fatalf("nil fn 应返回 nil，得到 %v", err)
	}
}

// TestRetryOnBusyRollsBackPartialTransaction 验证「已部分执行的事务必须整体重试」：
// 第一次尝试在事务里写成功后才返回 busy，回滚后重放不应留下重复行。
func TestRetryOnBusyRollsBackPartialTransaction(t *testing.T) {
	db := openTestFileDB(t, 4)
	if err := db.AutoMigrate(&SystemLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	var attempts int
	err := RetryOnBusyWithPolicy(context.Background(), fastBusyPolicy(3), func() error {
		attempts++
		return db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&SystemLog{Level: "info", Category: "test", Message: "replayed"}).Error; err != nil {
				return err
			}
			if attempts == 1 {
				return newTestBusyError("commit")
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("重试后应成功，得到 %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}

	var count int64
	if err := db.Model(&SystemLog{}).Count(&count).Error; err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("system_logs 行数 = %d, want 1（第一次尝试必须整体回滚）", count)
	}
}
