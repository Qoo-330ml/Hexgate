package driver115

import (
	"context"
	"errors"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"golang.org/x/time/rate"
)

type waitResult struct {
	name string
	at   time.Time
	err  error
}

// collectWaitResults 收集两个等待结果，返回 high/low 的完成时间。
func collectWaitResults(t *testing.T, results <-chan waitResult) (highAt, lowAt time.Time) {
	t.Helper()
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("%s 等待令牌失败: %v", r.name, r.err)
			}
			if r.name == "high" {
				highAt = r.at
			} else {
				lowAt = r.at
			}
		case <-time.After(5 * time.Second):
			t.Fatal("等待令牌超时")
		}
	}
	if highAt.IsZero() || lowAt.IsZero() {
		t.Fatalf("未收到完整的等待结果: high=%v low=%v", highAt, lowAt)
	}
	return highAt, lowAt
}

func TestPriorityLimiterHighPriorityServedBeforeLow(t *testing.T) {
	// 4 QPS burst 1：一个令牌要等 250ms。
	p := newPriorityLimiter(rate.NewLimiter(rate.Limit(4), 1))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if !p.limiter.Allow() {
		t.Fatal("初始令牌应当可用")
	}

	results := make(chan waitResult, 2)
	// 播放取链先到：登记 highWaiters 并排上下一个令牌。
	go func() {
		err := p.WaitPriority(ctx)
		results <- waitResult{name: "high", at: time.Now(), err: err}
	}()
	// 同步等待播放取链完成登记（而不是 sleep 猜测时间点），再让后台任务发起请求。
	waitForHighWaiters(t, p, 1)
	// 后台任务后到：必须先让出，等 highWaiters 归零后才去排队。
	go func() {
		err := p.Wait(ctx)
		results <- waitResult{name: "low", at: time.Now(), err: err}
	}()

	highAt, lowAt := collectWaitResults(t, results)
	if !highAt.Before(lowAt) {
		t.Fatalf("取链请求应先拿到令牌: high=%v low=%v (low-high=%v)", highAt, lowAt, lowAt.Sub(highAt))
	}
	// 宽松上界：只要求整体在可控时间内完成，不依赖精确的令牌间隔。
	if total := lowAt.Sub(highAt); total > 3*time.Second {
		t.Fatalf("低优先级等待过久: %v", total)
	}
}

// waitForHighWaiters 轮询等待高优先级等待者数量达到 want，避免用 sleep 猜测调度时序。
func waitForHighWaiters(t *testing.T, p *priorityLimiter, want int32) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p.highWaiters.Load() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待高优先级等待者达到 %d 超时", want)
}

func TestPriorityLimiterLowPriorityYieldsToPendingHighPriority(t *testing.T) {
	// 令牌充足，但存在播放取链等待者时，后台任务必须先让出；
	// 等待者消失后应能在短时间内拿到令牌（不依赖精确的 sleep 时点）。
	p := newPriorityLimiter(rate.NewLimiter(rate.Limit(1000), 1))
	p.highWaiters.Store(1)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- p.Wait(ctx) }()

	// 给后台任务足够时间进入让出循环；让出期间它不可能拿到令牌。
	select {
	case err := <-done:
		p.highWaiters.Store(0)
		t.Fatalf("存在取链等待者时后台任务不应拿到令牌: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	p.highWaiters.Store(0)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("让出结束后后台任务应拿到令牌: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("让出结束后后台任务仍未拿到令牌")
	}
}

func TestPriorityLimiterLowPriorityNotStarved(t *testing.T) {
	p := newPriorityLimiter(rate.NewLimiter(rate.Limit(1000), 1))
	p.maxYield = 100 * time.Millisecond
	// 模拟始终有取链请求在排队。
	p.highWaiters.Store(1)
	defer p.highWaiters.Store(0)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	if err := p.Wait(ctx); err != nil {
		t.Fatalf("低优先级不应被饿死: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < p.maxYield {
		t.Fatalf("低优先级让出时长不足: %v < %v", elapsed, p.maxYield)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("低优先级被饿死: %v", elapsed)
	}
}

func TestPriorityLimiterLowPriorityReturnsOnContextCancel(t *testing.T) {
	p := newPriorityLimiter(rate.NewLimiter(rate.Limit(1), 1))
	p.highWaiters.Store(1)
	defer p.highWaiters.Store(0)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := p.Wait(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("低优先级应返回 ctx 错误, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("ctx 取消后应立刻返回, 实际耗时 %v", elapsed)
	}
}

func TestPriorityLimiterHighPriorityReturnsOnContextCancel(t *testing.T) {
	p := newPriorityLimiter(rate.NewLimiter(rate.Limit(1), 1))
	if !p.limiter.Allow() {
		t.Fatal("初始令牌应当可用")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := p.WaitPriority(ctx)
	// rate.Limiter.Wait 会返回 "would exceed context deadline" 包装错误，这里只要求及时返回。
	if err == nil {
		t.Fatal("高优先级在 ctx 到期时应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("ctx 取消后应立刻返回, 实际耗时 %v", elapsed)
	}
}

func TestPriorityLimiterDoesNotRaiseTotalRate(t *testing.T) {
	// 高优先级只改变排队顺序，不额外放行：连续 3 次取链仍要按令牌桶间隔完成。
	p := newPriorityLimiter(rate.NewLimiter(rate.Limit(10), 1))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	for i := 0; i < 3; i++ {
		if err := p.WaitPriority(ctx); err != nil {
			t.Fatalf("第 %d 次等待令牌失败: %v", i+1, err)
		}
	}
	// burst=1、10 QPS：第 1 次立即，第 2 次 100ms，第 3 次 200ms 之后。
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("高优先级通道提高了总速率: %v", elapsed)
	}
}

func TestPriorityLimiterLowPriorityDoesNotRaiseTotalRate(t *testing.T) {
	// 后台任务只改变“让出”时机，令牌消耗仍由同一个桶决定，不能比配置更快。
	p := newPriorityLimiter(rate.NewLimiter(rate.Limit(10), 1))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	for i := 0; i < 3; i++ {
		if err := p.Wait(ctx); err != nil {
			t.Fatalf("第 %d 次等待令牌失败: %v", i+1, err)
		}
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("低优先级通道提高了总速率: %v", elapsed)
	}
}

func TestSetQPSSharesPriorityLimiterInstance(t *testing.T) {
	resetSharedAPILimitersForTest()

	a := &Driver115{client: sdkdriver.New()}
	a.SetAccountName("shared")
	a.SetQPS(2)
	b := &Driver115{client: sdkdriver.New()}
	b.SetAccountName("shared")
	b.SetQPS(2)

	if a.apiLimiter == nil || b.apiLimiter == nil {
		t.Fatal("SetQPS 后 apiLimiter 不应为空")
	}
	if a.apiLimiter != b.apiLimiter {
		t.Fatal("同账号同 qps 应共享同一个 priorityLimiter（同一个令牌桶）")
	}
	if a.apiLimiter.limiter != b.apiLimiter.limiter {
		t.Fatal("共享的 priorityLimiter 必须包同一个令牌桶")
	}
}

func TestBackgroundPriorityContextMarker(t *testing.T) {
	if ctx := WithBackgroundPriority(nil); ctx == nil {
		t.Fatal("nil ctx 也应返回非 nil ctx")
	}
	if isBackgroundPriority(nil) {
		t.Fatal("nil ctx 不应带后台标记")
	}
	if isBackgroundPriority(context.Background()) {
		t.Fatal("普通 ctx 不应带后台标记")
	}
	ctx := WithBackgroundPriority(context.Background())
	if !isBackgroundPriority(ctx) {
		t.Fatal("WithBackgroundPriority 标记未生效")
	}
	child, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if !isBackgroundPriority(child) {
		t.Fatal("派生 ctx 应保留后台标记")
	}
}

func TestGetSDKClientForDownloadUsesScenarioPriority(t *testing.T) {
	resetSharedAPILimitersForTest()

	d := &Driver115{client: sdkdriver.New()}
	d.SetAccountName("scenario")
	d.SetQPS(1000)

	// 播放取链（无标记）走高优先级：即使有取链等待者，令牌充足时立即返回。
	if _, err := d.getSDKClientForDownload(context.Background()); err != nil {
		t.Fatalf("播放取链应走高优先级: %v", err)
	}

	d.apiLimiter.highWaiters.Store(1)
	defer d.apiLimiter.highWaiters.Store(0)

	highCtx, highCancel := context.WithTimeout(context.Background(), time.Second)
	defer highCancel()
	if _, err := d.getSDKClientForDownload(highCtx); err != nil {
		t.Fatalf("高优先级不应受取链等待者计数影响: %v", err)
	}

	// 带后台标记的取链走低优先级：必须先让出，直到 ctx 到期。
	bgCtx, bgCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer bgCancel()
	start := time.Now()
	if _, err := d.getSDKClientForDownload(WithBackgroundPriority(bgCtx)); err == nil {
		t.Fatal("后台批量取链应走低优先级并被让出逻辑挡住")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("后台批量取链失败应快速返回, 实际耗时 %v", elapsed)
	}
}

func TestGetSDKClientForDownloadWithoutLimiter(t *testing.T) {
	d := &Driver115{client: sdkdriver.New()}
	if _, err := d.getSDKClientForDownload(context.Background()); err != nil {
		t.Fatalf("未设置 QPS 时播放取链应直接返回: %v", err)
	}
	if _, err := d.getSDKClientForDownload(WithBackgroundPriority(context.Background())); err != nil {
		t.Fatalf("未设置 QPS 时后台取链应直接返回: %v", err)
	}
	if _, err := d.getSDKClientBG(); err != nil {
		t.Fatalf("未设置 QPS 时后台通道应直接返回: %v", err)
	}
}
