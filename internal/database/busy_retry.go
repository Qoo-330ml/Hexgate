package database

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"gorm.io/gorm"
)

// SQLite 写锁重试的默认参数。
//
// 背景：连接池放开到 4 个连接后，写操作不再由 database/sql 的连接池排队，而是由
// SQLite 的 busy handler 在 _busy_timeout（15s）窗口内等待。窗口一旦耗尽，调用方
// 拿到的是 SQLITE_BUSY →「database is locked」。对长写事务（比如整个目录替换）来说，
// 别的写入方可能刚好卡在这 15s 之外，所以需要一个上层的、有界的重试兜底。
//
// 这里只提供「判定 + 退避重试」的工具，是否可重试仍由调用方按幂等性决定：
// 只有确认「整体重放安全」的操作（例如整段事务自己开、要么全成要么全不生效）才应该
// 用 RetryOnBusy 包起来。
//
// 关于预算（重要）：MaxBackoff 只统计「我们自己的退避等待」之和，不包含 fn 自身的
// 耗时。fn 里的一次尝试本身可能已经在 SQLite 的 busy handler 上等了很久（生产上
// _busy_timeout=15s，实测驱动内部的等待放大后单次可达数十秒），如果把 fn 耗时也算进
// 预算，那么「第一次 busy 失败」往往直接把预算耗光，重试就永远不会发生 —— 这正是本
// 参数按「退避等待累计」而非「墙钟时间」统计的原因。
//
// 关于最坏耗时：总耗时约为 尝试次数 × 单次 busy 等待 + 退避等待。默认策略是 3 次
// 尝试（最多重试 2 次），单次 busy 等待在生产上约 15s 量级，所以最坏会到 ~45s 左右。
// 因此：
//   - 默认策略（DefaultBusyRetryPolicy）只建议用在后台任务、同步任务、尽力而为的
//     缓存写入这类「慢一点没关系、失败也无所谓」的路径；
//   - 同步用户请求路径请用 InteractiveBusyRetryPolicy（最多 1 次重试），把最坏耗时
//     压到 ~2 次 busy 等待；
//   - 不能接受任何额外等待的路径，就不要包重试，直接把 busy 错误交给调用方降级。
const (
	// defaultBusyRetryMaxAttempts 是默认最多的尝试次数（含第一次），即最多重试 2 次。
	defaultBusyRetryMaxAttempts = 3
	// interactiveBusyRetryMaxAttempts 是同步请求路径的尝试次数：只重试 1 次。
	interactiveBusyRetryMaxAttempts = 2
	// defaultBusyRetryBaseDelay 是第一次退避基数，之后每次翻倍。
	defaultBusyRetryBaseDelay = 50 * time.Millisecond
	// defaultBusyRetryMaxDelay 是单次退避上限（含抖动）。
	defaultBusyRetryMaxDelay = time.Second
	// defaultBusyRetryMaxBackoff 是「退避等待」的累计时长预算（不含 fn 执行耗时），
	// 超过就不再继续重试。按默认尝试次数算，实际退避总和只有 ~150ms 量级，
	// 这个上限主要是给显式加大了尝试次数的调用方兜底。
	defaultBusyRetryMaxBackoff = 3 * time.Second
)

// BusyRetryPolicy 描述 SQLite 写锁重试的退避策略。
//
// 零值字段会按默认值补齐（见 withDefaults），所以零值 Policy 就是「默认策略」。
// 只有确实需要不同节奏的调用方（例如后台同步任务想更耐心）才需要显式覆盖。
type BusyRetryPolicy struct {
	// MaxAttempts 是最多尝试次数（含第一次），<=0 用默认值。
	MaxAttempts int
	// BaseDelay 是第一次退避基数，之后指数增长直到 MaxDelay，<=0 用默认值。
	BaseDelay time.Duration
	// MaxDelay 是单次退避上限，<=0 用默认值。
	MaxDelay time.Duration
	// MaxBackoff 是「累计退避等待」的上限（只算我们自己的 sleep，不含 fn 耗时），
	// <=0 用默认值。
	MaxBackoff time.Duration

	// 以下两个钩子只为测试注入确定性，生产路径留空走默认实现。
	sleep func(ctx context.Context, d time.Duration) error
	rand  func() float64
}

// DefaultBusyRetryPolicy 返回后台 / 尽力而为路径使用的默认重试策略：
// 最多 3 次尝试（重试 2 次），退避 50ms 起、单次上限 1s、累计退避预算 3s。
//
// 最坏总耗时约 3 × 单次 busy 等待（生产上约 15s 量级 → ~45s），所以不要用在
// 同步用户请求路径上，那种场景用 InteractiveBusyRetryPolicy。
func DefaultBusyRetryPolicy() BusyRetryPolicy {
	return BusyRetryPolicy{
		MaxAttempts: defaultBusyRetryMaxAttempts,
		BaseDelay:   defaultBusyRetryBaseDelay,
		MaxDelay:    defaultBusyRetryMaxDelay,
		MaxBackoff:  defaultBusyRetryMaxBackoff,
	}
}

// InteractiveBusyRetryPolicy 返回同步用户请求路径使用的保守策略：
// 最多 2 次尝试（只重试 1 次），把最坏耗时压到约 2 × 单次 busy 等待。
//
// 用于「请求里顺手写缓存、失败只记日志」这类调用点：重试一次刚好能吃掉
// 「别的写事务刚好在这一刻提交」的瞬时冲突，又不至于让接口多等几十秒。
func InteractiveBusyRetryPolicy() BusyRetryPolicy {
	return BusyRetryPolicy{
		MaxAttempts: interactiveBusyRetryMaxAttempts,
		BaseDelay:   defaultBusyRetryBaseDelay,
		MaxDelay:    defaultBusyRetryMaxDelay,
		MaxBackoff:  defaultBusyRetryMaxBackoff,
	}
}

func (p BusyRetryPolicy) withDefaults() BusyRetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = defaultBusyRetryMaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = defaultBusyRetryBaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = defaultBusyRetryMaxDelay
	}
	if p.MaxDelay < p.BaseDelay {
		p.MaxDelay = p.BaseDelay
	}
	if p.MaxBackoff <= 0 {
		p.MaxBackoff = defaultBusyRetryMaxBackoff
	}
	if p.sleep == nil {
		p.sleep = sleepWithContext
	}
	if p.rand == nil {
		p.rand = rand.Float64
	}
	return p
}

// backoff 返回第 attempt 次重试前的等待时长。
//
// 采用「等量抖动」：指数上界 d 已知，实际等待取 [d/2, d] 的随机值。抖动的作用是
// 让同时被锁住的多个写入方错开重试时刻，避免它们同拍重试（再次撞在一起）。
func (p BusyRetryPolicy) backoff(attempt int) time.Duration {
	d := p.BaseDelay
	for i := 1; i < attempt; i++ {
		if d >= p.MaxDelay {
			break
		}
		d *= 2
	}
	if d > p.MaxDelay {
		d = p.MaxDelay
	}
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + time.Duration(p.rand()*float64(half))
}

// RetryOnBusy 用默认策略执行 fn，仅在错误是 SQLite busy/locked 时重试。
//
// 语义：
//   - fn 返回 nil 立即返回 nil；
//   - 非 busy 错误立即原样返回（绝不吞错、绝不重试）；
//   - busy 错误按指数退避 + 抖动重试，尝试次数与累计退避时长有界；
//   - ctx 取消时立即停止，返回包装后的 ctx.Err()（errors.Is 可判定）；
//   - 重试耗尽或退避预算用尽时返回最后一次的 busy 错误，交给调用方决定如何降级。
//
// 最坏耗时 ≈ MaxAttempts × 单次 busy 等待 + 退避总和：默认策略下生产约 3 × 15s
// ≈ 45s，交互策略下约 2 × 15s。只想用在后台/尽力而为的路径上；同步请求路径请用
// InteractiveBusyRetryPolicy。
//
// 注意：fn 可能是被重复执行的，必须自己保证幂等。最容易写对的形式是让 fn 内部
// 自己开一个事务（每次重试都是全新事务），这样失败的尝试不会留下半成品；已经部分
// 执行的语句不会跨尝试残留。多数情况下直接用 RetryTransactionOnBusy /
// RetryTransactionOnBusyWithPolicy。
func RetryOnBusy(ctx context.Context, fn func() error) error {
	return RetryOnBusyWithPolicy(ctx, DefaultBusyRetryPolicy(), fn)
}

// RetryOnBusyWithPolicy 与 RetryOnBusy 相同，但可指定退避策略。
func RetryOnBusyWithPolicy(ctx context.Context, policy BusyRetryPolicy, fn func() error) error {
	if fn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	policy = policy.withDefaults()

	var lastErr error
	attemptsMade := 0
	var backoffSpent time.Duration
	for attemptsMade < policy.MaxAttempts {
		if err := ctx.Err(); err != nil {
			// ctx 已结束：不再发起新的尝试（避免在已取消的请求上继续写库）。
			return fmt.Errorf("sqlite busy 重试被取消（已尝试 %d 次）: %w", attemptsMade, err)
		}
		attemptsMade++
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !IsSQLiteBusy(lastErr) {
			return lastErr
		}
		if attemptsMade == policy.MaxAttempts {
			break
		}
		delay := policy.backoff(attemptsMade)
		if backoffSpent+delay > policy.MaxBackoff {
			// 退避预算不够再等一轮了：直接返回最后一次的 busy 错误，别让调用方白等。
			// 注意这里只累计退避等待，fn 自己花掉的时间（可能包含 SQLite busy handler
			// 的漫长等待）不计入，否则第一次失败就会把预算耗光、重试永远不发生。
			break
		}
		backoffSpent += delay
		if err := policy.sleep(ctx, delay); err != nil {
			return fmt.Errorf("sqlite busy 重试被取消（已尝试 %d 次）: %w", attemptsMade, err)
		}
	}
	return lastErr
}

// RetryTransactionOnBusy 把「一个完整的 gorm 事务」当作可重试单元：
// 每次尝试都新开事务执行 fn，busy 时整体重放。
//
// 之所以强调「自己开事务」：busy 只可能发生在事务内部（BEGIN 或写语句），一旦
// 在外层套重试而事务由更外层持有，重试会往已经部分执行的事务里继续追加语句，
// 既不幂等也无法回滚到干净状态。
func RetryTransactionOnBusy(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return RetryTransactionOnBusyWithPolicy(ctx, DefaultBusyRetryPolicy(), db, fn)
}

// RetryTransactionOnBusyWithPolicy 与 RetryTransactionOnBusy 相同，但可指定退避策略。
//
// 同步用户请求路径应当传 InteractiveBusyRetryPolicy（最多 1 次重试），避免接口
// 因为几次 busy 等待被拖长到几十秒。
func RetryTransactionOnBusyWithPolicy(ctx context.Context, policy BusyRetryPolicy, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	if db == nil {
		return fmt.Errorf("sqlite busy 重试：db 为空")
	}
	if fn == nil {
		return nil
	}
	return RetryOnBusyWithPolicy(ctx, policy, func() error {
		return db.WithContext(ctx).Transaction(fn)
	})
}

// sleepWithContext 等待 d，期间 ctx 被取消会立刻返回。
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// contextFromDB 取出挂在 gorm.DB 上的 context，取不到时退回 context.Background()。
//
// 如实说明它的能力边界：这个分支只有在调用方**显式**用 `db.WithContext(ctx)` 派生出
// *gorm.DB 时才有意义。现有的 store 方法签名只有 *gorm.DB，调用点基本都直接传根
// DB（gorm.Open 时写入的是 context.Background()），所以生产上这里拿到的几乎总是
// Background，重试循环实际上收不到请求取消信号。它只是为将来上游愿意传 ctx 时留的
// 通路，不要据此认为「取消信号已经透传」；真要支持取消，需要给 store 方法加 ctx 参数
// （本次不做）。
func contextFromDB(db *gorm.DB) context.Context {
	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		return db.Statement.Context
	}
	return context.Background()
}
