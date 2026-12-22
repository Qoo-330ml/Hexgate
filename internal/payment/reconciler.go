package payment

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Backoff intervals for automatic grant retry attempts 1..4 (stops after 5 attempts).
var grantRetryBackoffs = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	60 * time.Minute,
}

const MaxAutoGrantAttempts = 5

type Reconciler struct {
	svc       *Service
	mu        sync.Mutex
	stopCh    chan struct{}
	doneCh    chan struct{}
	running   bool
	lastRunAt *time.Time
	lastDurMs int64
	lastSum   ReconcileSummary
	runCount  int64
}

type ReconcileSummary struct {
	ExpiredChecked  int `json:"expired_checked"`
	ExpiredClosed   int `json:"expired_closed"`
	StaleChecked    int `json:"stale_checked"`
	PaidRecovered   int `json:"paid_recovered"`
	GrantsRetried   int `json:"grants_retried"`
	GrantsExhausted int `json:"grants_exhausted"`
	FeeErrors       int `json:"fee_errors"`
}

type ReconcilerStatus struct {
	Running         bool             `json:"running"`
	IntervalSeconds int              `json:"interval_seconds"`
	LastRunAt       *time.Time       `json:"last_run_at,omitempty"`
	LastDurationMs  int64            `json:"last_duration_ms"`
	RunCount        int64            `json:"run_count"`
	LastSummary     ReconcileSummary `json:"last_summary"`
}

func NewReconciler(svc *Service) *Reconciler {
	return &Reconciler{svc: svc}
}

func (r *Reconciler) Start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopCh != nil {
		return
	}
	r.stopCh = make(chan struct{})
	r.doneCh = make(chan struct{})
	r.running = true
	go r.loop(r.stopCh, r.doneCh)
}

func (r *Reconciler) Stop() {
	r.mu.Lock()
	stopCh := r.stopCh
	doneCh := r.doneCh
	r.stopCh = nil
	r.doneCh = nil
	r.running = false
	r.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
		<-doneCh
	}
}

func (r *Reconciler) Status() ReconcilerStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lastCopy *time.Time
	if r.lastRunAt != nil {
		t := *r.lastRunAt
		lastCopy = &t
	}
	interval := 60
	if r.svc != nil {
		interval = r.svc.Config().Payment.XorPay.EffectiveQueryIntervalSeconds()
	}
	return ReconcilerStatus{
		Running:         r.running,
		IntervalSeconds: interval,
		LastRunAt:       lastCopy,
		LastDurationMs:  r.lastDurMs,
		RunCount:        r.runCount,
		LastSummary:     r.lastSum,
	}
}

func (r *Reconciler) loop(stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)
	for {
		interval := time.Duration(r.svc.Config().Payment.XorPay.EffectiveQueryIntervalSeconds()) * time.Second
		if interval < 15*time.Second {
			interval = 60 * time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-stopCh:
			timer.Stop()
			return
		case <-timer.C:
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			r.RunOnce(ctx, time.Now())
			cancel()
		}
	}
}

// RunOnce performs one pass of:
//  1. Final query + expiration of overdue unpaid orders (releasing reserved stock & wiping encrypted credentials).
//  2. Fallback query2 reconciliation for unpaid orders older than 60s.
//  3. Exponential backoff retry for paid orders with failed grants (up to MaxAutoGrantAttempts).
func (r *Reconciler) RunOnce(ctx context.Context, now time.Time) ReconcileSummary {
	started := time.Now()
	if now.IsZero() {
		now = started
	}
	var sum ReconcileSummary
	cfg := r.svc.Config()
	if !cfg.Payment.Enabled {
		r.recordRun(now, time.Since(started), sum)
		return sum
	}

	store := r.svc.Store()

	// 1. Overdue unpaid orders: final query before marking expired.
	if overdue, err := store.ListExpiredUnpaid(ctx, now, 50); err == nil {
		for _, ord := range overdue {
			sum.ExpiredChecked++
			if ord.ProviderOrderID != "" {
				qResp, qErr := r.svc.Provider().QueryOrder(ctx, ord.OrderID)
				if qErr == nil && qResp != nil {
					if qResp.Status == RemoteStatusFeeError {
						sum.FeeErrors++
						r.svc.emitAlert("payment.fee_error", "支付通道手续费余额不足",
							fmt.Sprintf("对账查询订单 %s 返回 fee_error，请尽快充值通道手续费余额", ord.OrderID))
					}
					if qResp.Status == RemoteStatusPaid {
						_, transitioned, _, mErr := store.MarkPaidCAS(ctx, ord.OrderID, qResp.ProviderOrderID, "query", now, qResp.Raw)
						if mErr == nil && transitioned {
							sum.PaidRecovered++
							r.svc.dispatchFulfill(ord.OrderID)
						}
						continue
					}
				}
			}
			if ok, err := store.ExpireOrderCAS(ctx, ord.OrderID, "reconciler", "订单支付超时自动过期并释放预占库存"); err == nil && ok {
				r.svc.releaseHeldPointsIfNeeded(ctx, ord.OrderID, "订单超时自动过期")
				sum.ExpiredClosed++
			}
		}
	}

	// 2. Stale in-flight unpaid orders (> 60s old): fallback query2 for dropped webhooks.
	if stale, err := store.ListStaleUnpaid(ctx, now.Add(-60*time.Second), now, 50); err == nil {
		for _, ord := range stale {
			if ord.ProviderOrderID == "" {
				continue
			}
			sum.StaleChecked++
			updated, err := r.svc.RefreshOrder(ctx, ord.OrderID, "reconciler", false)
			if err == nil && updated != nil && updated.PayStatus == PayStatusPaid {
				sum.PaidRecovered++
			}
		}
	}

	// 3. Failed grants with backoff retry (< MaxAutoGrantAttempts).
	if failed, err := store.ListRetryableFailedGrants(ctx, MaxAutoGrantAttempts, 30); err == nil {
		for _, ord := range failed {
			backoffIdx := ord.GrantAttempts - 1
			if backoffIdx < 0 {
				backoffIdx = 0
			}
			if backoffIdx >= len(grantRetryBackoffs) {
				backoffIdx = len(grantRetryBackoffs) - 1
			}
			if now.Sub(ord.UpdatedAt) < grantRetryBackoffs[backoffIdx] {
				continue
			}
			sum.GrantsRetried++
			if err := r.svc.Grant().Fulfill(ctx, ord.OrderID); err != nil {
				if latest, gErr := store.GetOrder(ctx, ord.OrderID); gErr == nil && latest != nil &&
					latest.GrantStatus == GrantStatusFailed && latest.GrantAttempts >= MaxAutoGrantAttempts {
					sum.GrantsExhausted++
					r.svc.emitAlert("payment.grant_exhausted", "订单权益自动重试已耗尽",
						fmt.Sprintf("订单 %s（用户 %s）自动重试发放已达上限 %d 次仍失败：%s，请前往支付控制台人工处理",
							latest.OrderID, latest.EmbyUserName, MaxAutoGrantAttempts, latest.LastError))
				}
			}
		}
	}

	r.recordRun(now, time.Since(started), sum)
	return sum
}

func (r *Reconciler) recordRun(now time.Time, dur time.Duration, sum ReconcileSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := now
	r.lastRunAt = &t
	r.lastDurMs = dur.Milliseconds()
	r.lastSum = sum
	r.runCount++
}
