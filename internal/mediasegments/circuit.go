package mediasegments

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

const (
	CircuitCategoryTransient = "transient"
	CircuitCategoryRateLimit = "rate_limit"
	CircuitCategoryAuth      = "auth"

	transientFailureThreshold    = 3
	authOpenWindow               = 30 * time.Minute
	rateLimitDefaultWindow       = 10 * time.Minute
	healthySuccessPersistWindow  = 30 * time.Second
)

// CircuitBreaker 为 introdb / todb 等外部片头数据源独立维护熔断状态。
type CircuitBreaker struct {
	store *database.Store
}

func NewCircuitBreaker(store *database.Store) *CircuitBreaker {
	return &CircuitBreaker{store: store}
}

func (cb *CircuitBreaker) Allow(source string, now time.Time) (bool, *database.SegmentSourceCircuitState) {
	if cb == nil || cb.store == nil || cb.store.DB == nil || cb.store.MediaSegments == nil {
		return true, nil
	}
	st, err := cb.store.MediaSegments.GetCircuitState(cb.store.DB, source)
	if err != nil || st == nil {
		return true, nil
	}
	if st.OpenUntil != nil && st.OpenUntil.After(now) {
		return false, st
	}
	return true, st
}

func (cb *CircuitBreaker) RecordSuccess(source string, now time.Time) {
	if cb == nil || cb.store == nil || cb.store.DB == nil || cb.store.MediaSegments == nil {
		return
	}
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		return
	}
	// 当数据源已处于健康关闭态且距上次成功落库未满 30 秒时，跳过重复 SQLite 写入。
	if prev, err := cb.store.MediaSegments.GetCircuitState(cb.store.DB, source); err == nil && prev != nil {
		if prev.ConsecutiveFailures == 0 &&
			prev.OpenUntil == nil &&
			prev.Category == "" &&
			prev.LastStatusCode == http.StatusOK &&
			prev.LastSuccessAt != nil {
			elapsed := now.Sub(*prev.LastSuccessAt)
			if elapsed >= 0 && elapsed < healthySuccessPersistWindow {
				return
			}
		}
	}
	t := now
	_ = cb.store.MediaSegments.UpsertCircuitState(cb.store.DB, &database.SegmentSourceCircuitState{
		Source:              source,
		Category:            "",
		ConsecutiveFailures: 0,
		OpenUntil:           nil,
		LastError:           "",
		LastStatusCode:      http.StatusOK,
		LastSuccessAt:       &t,
		UpdatedAt:           now,
	})
}

func (cb *CircuitBreaker) RecordFailure(source string, statusCode int, errMsg string, retryAfter time.Duration, now time.Time) *database.SegmentSourceCircuitState {
	source = strings.ToLower(strings.TrimSpace(source))
	if cb == nil || cb.store == nil || cb.store.DB == nil || cb.store.MediaSegments == nil {
		return nil
	}
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	cleanErr := strings.TrimSpace(errMsg)
	st, _ := cb.store.MediaSegments.UpdateCircuitStateAtomic(cb.store.DB, source, func(prev *database.SegmentSourceCircuitState) *database.SegmentSourceCircuitState {
		failures := 1
		var lastSuccess *time.Time
		if prev != nil {
			failures = prev.ConsecutiveFailures + 1
			lastSuccess = prev.LastSuccessAt
		}

		category := classifyFailureCategory(statusCode)
		var openUntil *time.Time
		switch category {
		case CircuitCategoryAuth:
			t := now.Add(authOpenWindow)
			openUntil = &t
		case CircuitCategoryRateLimit:
			win := rateLimitDefaultWindow
			if retryAfter > win {
				win = retryAfter
			}
			if win > 60*time.Minute {
				win = 60 * time.Minute
			}
			t := now.Add(win)
			openUntil = &t
		default:
			if failures >= transientFailureThreshold {
				win := transientBackoff(failures)
				t := now.Add(win)
				openUntil = &t
			}
		}

		// 绝不因并发瞬态错误覆写/缩短另一进程已打开的更长熔断窗口（如 401/429 的 30m/10m 熔断）。
		if prev != nil && prev.OpenUntil != nil && prev.OpenUntil.After(now) {
			if openUntil == nil || prev.OpenUntil.After(*openUntil) {
				t := *prev.OpenUntil
				openUntil = &t
				if prev.Category != "" && category == CircuitCategoryTransient {
					category = prev.Category
				}
			}
		}

		failTime := now
		return &database.SegmentSourceCircuitState{
			Source:              source,
			Category:            category,
			ConsecutiveFailures: failures,
			OpenUntil:           openUntil,
			LastError:           cleanErr,
			LastStatusCode:      statusCode,
			LastFailureAt:       &failTime,
			LastSuccessAt:       lastSuccess,
			UpdatedAt:           now,
		}
	})
	return st
}

func classifyFailureCategory(statusCode int) string {
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return CircuitCategoryAuth
	case http.StatusTooManyRequests:
		return CircuitCategoryRateLimit
	default:
		return CircuitCategoryTransient
	}
}

func transientBackoff(failures int) time.Duration {
	switch {
	case failures <= 3:
		return 2 * time.Minute
	case failures == 4:
		return 5 * time.Minute
	case failures == 5:
		return 15 * time.Minute
	default:
		return 30 * time.Minute
	}
}

func parseRetryAfterHeader(val string, now time.Time) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
