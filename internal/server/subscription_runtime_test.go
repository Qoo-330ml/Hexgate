package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"github.com/gin-gonic/gin"
)

func TestEffectiveFeedPollIntervalMinutes(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{name: "unset falls back to default 20m", in: 0, want: 20},
		{name: "negative falls back to default 20m", in: -3, want: 20},
		{name: "1 minute allowed", in: 1, want: 1},
		{name: "2 minutes allowed", in: 2, want: 2},
		{name: "4 minutes allowed", in: 4, want: 4},
		{name: "15 minutes preserved", in: 15, want: 15},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := gcfg.SubscriptionConfig{FeedPollIntervalMinutes: tc.in}
			if got := cfg.EffectiveFeedPollIntervalMinutes(); got != tc.want {
				t.Fatalf("EffectiveFeedPollIntervalMinutes(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestSubscriptionDue(t *testing.T) {
	now := time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC)

	if !subscriptionDue(now, time.Time{}, time.Minute) {
		t.Fatalf("expected zero last timestamp to be immediately due")
	}
	if !subscriptionDue(now, now.Add(-59*time.Second-500*time.Millisecond), time.Minute) {
		t.Fatalf("expected 59.5s elapsed to satisfy 1m interval within ticker jitter tolerance")
	}
	if subscriptionDue(now, now.Add(-45*time.Second), time.Minute) {
		t.Fatalf("expected 45s elapsed not to satisfy 1m interval")
	}
	if !subscriptionDue(now, now.Add(-5*time.Minute), 5*time.Minute) {
		t.Fatalf("expected exact 5m elapsed to satisfy 5m interval")
	}
}

func TestSubscriptionSchedulerEnabledDefaultAndToggleAPI(t *testing.T) {
	// Legacy config with zero-value Enabled: false and nil SchedulerEnabled must default to true.
	legacyCfg := gcfg.SubscriptionConfig{Enabled: false}
	if !legacyCfg.EffectiveSchedulerEnabled() {
		t.Fatalf("expected legacy config without explicit scheduler_enabled to default to enabled=true")
	}
	explicitFalse := false
	pausedCfg := gcfg.SubscriptionConfig{Enabled: false, SchedulerEnabled: &explicitFalse}
	if pausedCfg.EffectiveSchedulerEnabled() {
		t.Fatalf("expected explicit scheduler_enabled=false to disable scheduler")
	}

	tmpCfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := gcfg.Save(tmpCfgPath, &gcfg.Config{
		Subscription: gcfg.SubscriptionConfig{
			Enabled:                 false, // simulate legacy serialized false
			FeedPollIntervalMinutes: 5,
		},
	}); err != nil {
		t.Fatalf("save temp config: %v", err)
	}
	oldConfigPath := configPath
	configPath = tmpCfgPath
	t.Cleanup(func() { configPath = oldConfigPath })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/subscriptions/settings", getSubscriptionSettingsHandler)
	r.PUT("/api/subscriptions/settings", putSubscriptionSettingsHandler)

	// 1. GET defaults to scheduler_enabled=true even though legacy enabled was false.
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/api/subscriptions/settings", nil))
	if w1.Code != http.StatusOK {
		t.Fatalf("GET settings status = %d, body = %s", w1.Code, w1.Body.String())
	}
	var resp1 struct {
		Data struct {
			SchedulerEnabled bool `json:"scheduler_enabled"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal GET 1: %v", err)
	}
	if !resp1.Data.SchedulerEnabled {
		t.Fatalf("expected GET settings scheduler_enabled=true by default")
	}

	// 2. PUT scheduler_enabled=false disables and persists to config.yaml.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPut, "/api/subscriptions/settings", bytes.NewBufferString(`{"scheduler_enabled":false}`))
	req2.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("PUT settings false status = %d, body = %s", w2.Code, w2.Body.String())
	}
	loadedFalse, err := gcfg.Load(tmpCfgPath)
	if err != nil {
		t.Fatalf("load config after disable: %v", err)
	}
	if loadedFalse.Subscription.EffectiveSchedulerEnabled() {
		t.Fatalf("expected scheduler to be disabled after PUT false")
	}

	// 3. PUT scheduler_enabled=true re-enables and persists to config.yaml.
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPut, "/api/subscriptions/settings", bytes.NewBufferString(`{"scheduler_enabled":true}`))
	req3.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("PUT settings true status = %d, body = %s", w3.Code, w3.Body.String())
	}
	loadedTrue, err := gcfg.Load(tmpCfgPath)
	if err != nil {
		t.Fatalf("load config after enable: %v", err)
	}
	if !loadedTrue.Subscription.EffectiveSchedulerEnabled() {
		t.Fatalf("expected scheduler to be enabled after PUT true")
	}
}

type stubInnerVFSActionDriver struct {
	vfs.Driver
}

func (s *stubInnerVFSActionDriver) ExecuteAction(context.Context, string, map[string]any) (*vfsplugin.ActionResponse, error) {
	return &vfsplugin.ActionResponse{OK: true}, nil
}

func (s *stubInnerVFSActionDriver) ExecuteActionLong(context.Context, string, map[string]any) (*vfsplugin.ActionResponse, error) {
	return &vfsplugin.ActionResponse{OK: true}, nil
}

type stubDualWrapper struct {
	inner vfs.Driver
}

func (w *stubDualWrapper) VFS() vfs.Driver { return w.inner }

func (w *stubDualWrapper) ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	return &vfsplugin.ActionResponse{OK: true}, nil
}

func TestUnwrapActionStorageDriver_ExposesUnderlyingVFSAndLongAction(t *testing.T) {
	inner := &stubInnerVFSActionDriver{}
	wrapped := &stubDualWrapper{inner: inner}

	// Wrapper itself does not implement vfs.Driver or ExecuteActionLong (same as *dualdriver.DualDriver).
	if _, ok := any(wrapped).(vfs.Driver); ok {
		t.Fatalf("expected wrapper not to implement vfs.Driver directly")
	}

	got := unwrapActionStorageDriver(wrapped)
	if got != inner {
		t.Fatalf("expected unwrapActionStorageDriver to return underlying VFS action driver")
	}
	if _, ok := got.(vfs.Driver); !ok {
		t.Fatalf("expected unwrapped driver to satisfy vfs.Driver")
	}
	if _, ok := got.(interface {
		ExecuteActionLong(context.Context, string, map[string]any) (*vfsplugin.ActionResponse, error)
	}); !ok {
		t.Fatalf("expected unwrapped driver to satisfy ExecuteActionLong")
	}
}

func TestRunManualPTPoll_DetachesFromRequestCancelAndSerializes(t *testing.T) {
	reqCtx, cancelReq := context.WithCancel(context.Background())

	started := make(chan struct{})
	release := make(chan struct{})
	var sawCtxErr error

	done := make(chan struct{})
	go func() {
		defer close(done)
		rep, busy, err := runManualPTPoll(reqCtx, func(ctx context.Context) (*subscription.PTPollReport, error) {
			close(started)
			<-release
			sawCtxErr = ctx.Err()
			return &subscription.PTPollReport{CheckedAttempts: 1, StagedUploaded: 1}, nil
		})
		if busy || err != nil || rep == nil || rep.StagedUploaded != 1 {
			t.Errorf("unexpected first poll result: rep=%+v busy=%v err=%v", rep, busy, err)
		}
	}()

	<-started
	// Cancel the HTTP request context mid-flight (simulating client disconnect / proxy timeout).
	cancelReq()

	// Concurrent manual poll must report busy without invoking pollFn.
	calledConcurrent := false
	_, busy, err := runManualPTPoll(context.Background(), func(ctx context.Context) (*subscription.PTPollReport, error) {
		calledConcurrent = true
		return &subscription.PTPollReport{}, nil
	})
	if err != nil || !busy || calledConcurrent {
		t.Fatalf("expected concurrent poll to be rejected as busy, busy=%v called=%v err=%v", busy, calledConcurrent, err)
	}

	close(release)
	<-done

	if sawCtxErr != nil {
		t.Fatalf("expected detached PT poll context to ignore HTTP request cancel, got %v", sawCtxErr)
	}

	// When a worker context exists, graceful shutdown cancels subscriptionDetachedContext.
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	subWorkerMu.Lock()
	prevWorker := subWorker
	subWorker = &subscriptionWorker{ctx: workerCtx, cancel: cancelWorker}
	subWorkerMu.Unlock()
	defer func() {
		subWorkerMu.Lock()
		subWorker = prevWorker
		subWorkerMu.Unlock()
	}()

	detached := subscriptionDetachedContext(context.Background())
	if detached.Err() != nil {
		t.Fatalf("expected active worker context, got %v", detached.Err())
	}
	cancelWorker()
	if detached.Err() != context.Canceled {
		t.Fatalf("expected worker shutdown to cancel detached context, got %v", detached.Err())
	}
}

func TestTriggerSubscriptionSearchAsync_NonBlockingDetachedAndDeduplicated(t *testing.T) {
	prevBus := defaultEventBus
	defaultEventBus = NewEventBus(0)
	t.Cleanup(func() { defaultEventBus = prevBus })

	_, ch, unsub := defaultEventBus.Subscribe([]string{"subscriptions"})
	defer unsub()

	reqCtx, cancelReq := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	var sawCtxErr error

	const subID uint = 9001
	queued, alreadyRunning := triggerSubscriptionSearchAsync(reqCtx, subID, "测试剧集", func(ctx context.Context, id uint) (*subscription.SearchDispatchReport, error) {
		close(started)
		<-release
		sawCtxErr = ctx.Err()
		return &subscription.SearchDispatchReport{
			SubscriptionID:  id,
			Title:           "测试剧集",
			QueriedSources:  3,
			FetchedItems:    12,
			MatchedItems:    4,
			DispatchedUnits: 2,
		}, nil
	})
	if !queued || alreadyRunning {
		t.Fatalf("expected first trigger queued=true alreadyRunning=false, got queued=%v alreadyRunning=%v", queued, alreadyRunning)
	}

	<-started
	// Cancel caller HTTP request immediately — background search must continue unaffected.
	cancelReq()

	if !isSubscriptionSearching(subID) {
		t.Fatalf("expected subscription %d to be marked searching while running", subID)
	}
	ids := listSearchingSubscriptionIDs()
	found := false
	for _, id := range ids {
		if id == subID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %d in listSearchingSubscriptionIDs(), got %v", subID, ids)
	}

	// Duplicate trigger while in-flight must be deduplicated.
	dupCalled := false
	q2, running2 := triggerSubscriptionSearchAsync(context.Background(), subID, "测试剧集", func(ctx context.Context, id uint) (*subscription.SearchDispatchReport, error) {
		dupCalled = true
		return &subscription.SearchDispatchReport{}, nil
	})
	if q2 || !running2 || dupCalled {
		t.Fatalf("expected duplicate trigger to be skipped: queued=%v alreadyRunning=%v dupCalled=%v", q2, running2, dupCalled)
	}

	close(release)

	// Wait for search_finished SSE event and verify searching state is cleared.
	deadline := time.After(3 * time.Second)
	var finishedEv *ServerChangeEvent
	for finishedEv == nil {
		select {
		case ev := <-ch:
			if ev.Detail != nil && ev.Detail["action"] == "search_finished" {
				copyEv := ev
				finishedEv = &copyEv
			}
		case <-deadline:
			t.Fatalf("timed out waiting for search_finished SSE event")
		}
	}

	if sawCtxErr != nil {
		t.Fatalf("expected detached context not to be cancelled by request cancel, got %v", sawCtxErr)
	}
	if isSubscriptionSearching(subID) {
		t.Fatalf("expected searching flag cleared after completion")
	}
	if finishedEv.Detail["matched_items"] != 4 || finishedEv.Detail["dispatched_units"] != 2 {
		t.Fatalf("unexpected search_finished detail: %+v", finishedEv.Detail)
	}
}
