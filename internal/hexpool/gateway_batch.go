package hexpool

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

const (
	defaultGatewayBatchTimeout      = 45 * time.Second
	defaultGatewayBatchMaxAttempts  = 3
	defaultGatewayBatchRetryBackoff = 1 * time.Second
	defaultGatewayPhaseMinTimeout   = 3 * time.Minute
	minAdaptiveGatewayBatchSize     = 25
)

func (m *Manager) effectiveGatewayBatchTimeout() time.Duration {
	if m.gatewayBatchTimeout > 0 {
		return m.gatewayBatchTimeout
	}
	return defaultGatewayBatchTimeout
}

func (m *Manager) effectiveGatewayBatchMaxAttempts() int {
	if m.gatewayBatchMaxAttempts > 0 {
		return m.gatewayBatchMaxAttempts
	}
	return defaultGatewayBatchMaxAttempts
}

func (m *Manager) effectiveGatewayBatchRetryBackoff() time.Duration {
	if m.gatewayBatchRetryBackoff > 0 {
		return m.gatewayBatchRetryBackoff
	}
	return defaultGatewayBatchRetryBackoff
}

func (m *Manager) effectiveGatewayPhaseMinTimeout() time.Duration {
	if m.gatewayPhaseMinTimeout > 0 {
		return m.gatewayPhaseMinTimeout
	}
	return defaultGatewayPhaseMinTimeout
}

// deriveGatewayPhaseContext ensures a gateway reconciliation phase (BatchDelete / BatchUpsert)
// still gets a guaranteed minimum time budget after a long 115 directory scan, while still
// honoring explicit parent cancellation (e.g. Manager.Stop or HTTP client disconnect) immediately.
func (m *Manager) deriveGatewayPhaseContext(parentCtx context.Context, syncStart time.Time) (context.Context, context.CancelFunc) {
	if parentCtx == nil {
		return context.Background(), func() {}
	}
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return parentCtx, func() {}
	}
	dl, hasDeadline := parentCtx.Deadline()
	if !hasDeadline {
		return parentCtx, func() {}
	}
	minBudget := m.effectiveGatewayPhaseMinTimeout()
	initialBudget := dl.Sub(syncStart)
	remaining := time.Until(dl)
	if initialBudget < minBudget || remaining >= minBudget {
		return parentCtx, func() {}
	}

	phaseCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), minBudget)
	done := make(chan struct{})
	go func() {
		select {
		case <-parentCtx.Done():
			if errors.Is(parentCtx.Err(), context.Canceled) {
				cancel()
			}
		case <-done:
		}
	}()
	return phaseCtx, func() {
		close(done)
		cancel()
	}
}

func isGatewayTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var statusErr *GatewayHTTPStatusError
	if errors.As(err, &statusErr) {
		return statusErr.StatusCode == http.StatusGatewayTimeout || statusErr.StatusCode == http.StatusRequestTimeout
	}
	return false
}

func isRetryableGatewayBatchErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if isGatewayTimeoutErr(err) {
		return true
	}
	var statusErr *GatewayHTTPStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case http.StatusTooManyRequests,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout,
			http.StatusRequestTimeout:
			return true
		default:
			return false
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr)
}

func (m *Manager) batchDeleteWithRetry(ctx context.Context, gw *GatewayClient, sha1s []string) (*hexpoolproto.BatchDeleteResponse, error) {
	if len(sha1s) == 0 {
		return &hexpoolproto.BatchDeleteResponse{}, nil
	}
	maxAttempts := m.effectiveGatewayBatchMaxAttempts()
	attemptTimeout := m.effectiveGatewayBatchTimeout()
	baseBackoff := m.effectiveGatewayBatchRetryBackoff()

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		res, err := gw.BatchDelete(attemptCtx, sha1s)
		cancel()
		if err == nil {
			if res == nil {
				res = &hexpoolproto.BatchDeleteResponse{}
			}
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil || !isRetryableGatewayBatchErr(err) {
			return nil, err
		}
		if attempt < maxAttempts {
			wait := baseBackoff << (attempt - 1)
			if m.logger != nil {
				m.logger.Warnf("[HexPool] 网关批量删除失败(%d条, 第%d/%d次)，%v后重试: %v",
					len(sha1s), attempt, maxAttempts, wait, err)
			}
			if serr := sleepWithContext(ctx, wait); serr != nil {
				return nil, lastErr
			}
		}
	}
	return nil, lastErr
}

// deleteSHA1sAdaptive deletes SHA1s from the gateway in chunks of up to MaxBatchSize.
// Each chunk uses an independent per-attempt timeout with retry; if a large chunk times out,
// it is adaptively halved (down to minAdaptiveGatewayBatchSize) so the gateway can finish
// smaller DB transactions cleanly. onChunkDeleted is invoked only AFTER each chunk succeeds
// on the gateway, preventing orphaned gateway records if a later chunk fails.
func (m *Manager) deleteSHA1sAdaptive(
	ctx context.Context,
	gw *GatewayClient,
	sha1s []string,
	onChunkDeleted func(chunk []string, deleted int),
) error {
	if len(sha1s) == 0 {
		return nil
	}
	for i := 0; i < len(sha1s); i += hexpoolproto.MaxBatchSize {
		end := i + hexpoolproto.MaxBatchSize
		if end > len(sha1s) {
			end = len(sha1s)
		}
		if err := m.deleteChunkAdaptive(ctx, gw, sha1s[i:end], onChunkDeleted); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) deleteChunkAdaptive(
	ctx context.Context,
	gw *GatewayClient,
	chunk []string,
	onChunkDeleted func(chunk []string, deleted int),
) error {
	if len(chunk) == 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	attemptTimeout := m.effectiveGatewayBatchTimeout()
	// When chunk can still be split on timeout, do a single probe at current size first so
	// a timeout immediately splits into smaller batches instead of waiting 3x full timeouts.
	if len(chunk) > minAdaptiveGatewayBatchSize {
		maxAttempts := m.effectiveGatewayBatchMaxAttempts()
		baseBackoff := m.effectiveGatewayBatchRetryBackoff()
		var lastErr error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
			res, err := gw.BatchDelete(attemptCtx, chunk)
			cancel()
			if err == nil {
				deleted := 0
				if res != nil {
					deleted = res.Deleted
				}
				if onChunkDeleted != nil {
					onChunkDeleted(chunk, deleted)
				}
				return nil
			}
			lastErr = err
			if ctx.Err() != nil {
				return err
			}
			if isGatewayTimeoutErr(err) {
				mid := len(chunk) / 2
				if m.logger != nil {
					m.logger.Warnf("[HexPool] 网关批量删除超时(%d条)，自动拆分为 %d+%d 重试: %v",
						len(chunk), mid, len(chunk)-mid, err)
				}
				if serr := sleepWithContext(ctx, baseBackoff); serr != nil {
					return lastErr
				}
				if err := m.deleteChunkAdaptive(ctx, gw, chunk[:mid], onChunkDeleted); err != nil {
					return err
				}
				return m.deleteChunkAdaptive(ctx, gw, chunk[mid:], onChunkDeleted)
			}
			if !isRetryableGatewayBatchErr(err) {
				return err
			}
			if attempt < maxAttempts {
				wait := baseBackoff << (attempt - 1)
				if m.logger != nil {
					m.logger.Warnf("[HexPool] 网关批量删除失败(%d条, 第%d/%d次)，%v后重试: %v",
						len(chunk), attempt, maxAttempts, wait, err)
				}
				if serr := sleepWithContext(ctx, wait); serr != nil {
					return lastErr
				}
			}
		}
		return lastErr
	}

	res, err := m.batchDeleteWithRetry(ctx, gw, chunk)
	if err != nil {
		return err
	}
	deleted := 0
	if res != nil {
		deleted = res.Deleted
	}
	if onChunkDeleted != nil {
		onChunkDeleted(chunk, deleted)
	}
	return nil
}

func (m *Manager) batchUpsertWithRetry(ctx context.Context, gw *GatewayClient, items []hexpoolproto.ResourceMetadata) (*hexpoolproto.BatchUpsertResponse, error) {
	if len(items) == 0 {
		return &hexpoolproto.BatchUpsertResponse{}, nil
	}
	maxAttempts := m.effectiveGatewayBatchMaxAttempts()
	attemptTimeout := m.effectiveGatewayBatchTimeout()
	baseBackoff := m.effectiveGatewayBatchRetryBackoff()

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		res, err := gw.BatchUpsert(attemptCtx, items)
		cancel()
		if err == nil {
			if res == nil {
				res = &hexpoolproto.BatchUpsertResponse{}
			}
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil || !isRetryableGatewayBatchErr(err) {
			return nil, err
		}
		if attempt < maxAttempts {
			wait := baseBackoff << (attempt - 1)
			if m.logger != nil {
				m.logger.Warnf("[HexPool] 网关批量上报失败(%d条, 第%d/%d次)，%v后重试: %v",
					len(items), attempt, maxAttempts, wait, err)
			}
			if serr := sleepWithContext(ctx, wait); serr != nil {
				return nil, lastErr
			}
		}
	}
	return nil, lastErr
}

func (m *Manager) upsertChunkAdaptive(
	ctx context.Context,
	gw *GatewayClient,
	chunk []hexpoolproto.ResourceMetadata,
	onChunkUpserted func(upserted, skipped int),
) error {
	if len(chunk) == 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	attemptTimeout := m.effectiveGatewayBatchTimeout()
	if len(chunk) > minAdaptiveGatewayBatchSize {
		maxAttempts := m.effectiveGatewayBatchMaxAttempts()
		baseBackoff := m.effectiveGatewayBatchRetryBackoff()
		var lastErr error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
			res, err := gw.BatchUpsert(attemptCtx, chunk)
			cancel()
			if err == nil {
				if res != nil && onChunkUpserted != nil {
					onChunkUpserted(res.Upserted, res.Skipped)
				}
				return nil
			}
			lastErr = err
			if ctx.Err() != nil {
				return err
			}
			if isGatewayTimeoutErr(err) {
				mid := len(chunk) / 2
				if m.logger != nil {
					m.logger.Warnf("[HexPool] 网关批量上报超时(%d条)，自动拆分为 %d+%d 重试: %v",
						len(chunk), mid, len(chunk)-mid, err)
				}
				if serr := sleepWithContext(ctx, baseBackoff); serr != nil {
					return lastErr
				}
				if err := m.upsertChunkAdaptive(ctx, gw, chunk[:mid], onChunkUpserted); err != nil {
					return err
				}
				return m.upsertChunkAdaptive(ctx, gw, chunk[mid:], onChunkUpserted)
			}
			if !isRetryableGatewayBatchErr(err) {
				return err
			}
			if attempt < maxAttempts {
				wait := baseBackoff << (attempt - 1)
				if m.logger != nil {
					m.logger.Warnf("[HexPool] 网关批量上报失败(%d条, 第%d/%d次)，%v后重试: %v",
						len(chunk), attempt, maxAttempts, wait, err)
				}
				if serr := sleepWithContext(ctx, wait); serr != nil {
					return lastErr
				}
			}
		}
		return lastErr
	}

	res, err := m.batchUpsertWithRetry(ctx, gw, chunk)
	if err != nil {
		return err
	}
	if res != nil && onChunkUpserted != nil {
		onChunkUpserted(res.Upserted, res.Skipped)
	}
	return nil
}
