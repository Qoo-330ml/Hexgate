package driver115

import (
	"context"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const (
	// priorityYieldInterval 是低优先级调用检查“是否有取链请求在排队”的轮询间隔。
	priorityYieldInterval = 10 * time.Millisecond
	// priorityMaxYield 是低优先级调用为取链请求让出的最长时间，超过后恢复正常排队，避免饥饿。
	priorityMaxYield = 5 * time.Second
)

// priorityLimiter 在共享令牌桶外面加一层“取链优先”策略：
//   - 令牌桶本身不变（同账号同 qps 仍共享同一个桶），因此总速率、请求频率不提高；
//   - 高优先级（播放取链）调用直接排队等桶；
//   - 低优先级（后台扫库/整理/STRM 等）发现存在高优先级等待者时先让出令牌，
//     让出最长 priorityMaxYield，ctx 取消立即返回。
type priorityLimiter struct {
	limiter *rate.Limiter

	// highWaiters 记录当前正在等待令牌的高优先级调用数。
	highWaiters atomic.Int32

	yieldInterval time.Duration
	maxYield      time.Duration
}

func newPriorityLimiter(limiter *rate.Limiter) *priorityLimiter {
	return &priorityLimiter{
		limiter:       limiter,
		yieldInterval: priorityYieldInterval,
		maxYield:      priorityMaxYield,
	}
}

// Wait 以低优先级获取一个令牌（后台任务使用）。
func (p *priorityLimiter) Wait(ctx context.Context) error {
	return p.wait(ctx, false)
}

// WaitPriority 以高优先级获取一个令牌（播放取链使用）。
func (p *priorityLimiter) WaitPriority(ctx context.Context) error {
	return p.wait(ctx, true)
}

func (p *priorityLimiter) wait(ctx context.Context, highPriority bool) error {
	if p == nil || p.limiter == nil {
		return nil
	}
	if highPriority {
		p.highWaiters.Add(1)
		defer p.highWaiters.Add(-1)
		return p.limiter.Wait(ctx)
	}
	return p.waitLowPriority(ctx)
}

func (p *priorityLimiter) waitLowPriority(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// 先让出：只要有取链（高优先级）请求在等令牌，就小间隔轮询等它归零，
	// 最多让出 maxYield，超过后回到正常排队，保证低优先级不会被饿死。
	//
	// 这里刻意只轮询、不预占令牌（ReserveN 会把令牌的可用时间点固定下来，
	// 撤销预占时 rate.CancelAt 遇到更晚的预留不会把令牌还回来，会白白浪费一个令牌，
	// 使实际有效速率低于配置的 QPS）。让出后再走 limiter.Wait，令牌消耗与配置速率一致。
	yieldDeadline := time.Now().Add(p.maxYield)
	for p.highWaiters.Load() > 0 && time.Now().Before(yieldDeadline) {
		if err := sleepWithContext(ctx, p.yieldInterval); err != nil {
			return err
		}
	}
	return p.limiter.Wait(ctx)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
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

// backgroundPriorityKey 是 ctx 中“后台批量取链”标记的私有 key 类型。
type backgroundPriorityKey struct{}

// WithBackgroundPriority 把 ctx 标记为后台批量取链（例如 STRM 元数据批量下载）。
//
// 带该标记的 DownloadInfo / DownloadInfoWithUA / GetDownloadURLWithUA 会走低优先级令牌通道，
// 不与播放取链抢限速队列；播放链路调用时不要带这个标记（默认即高优先级）。
func WithBackgroundPriority(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, backgroundPriorityKey{}, true)
}

// isBackgroundPriority 报告 ctx 是否带有后台批量取链标记。
func isBackgroundPriority(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	background, _ := ctx.Value(backgroundPriorityKey{}).(bool)
	return background
}
