package vfsplugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlightGroup_CallerCancelDoesNotAbortOtherWaiters(t *testing.T) {
	var fg FlightGroup[string]
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2 := context.Background()

	var wg sync.WaitGroup
	var err1, err2 error
	var val2 string

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = fg.Do(ctx1, "k1", func(fctx context.Context) (string, error) {
			runs.Add(1)
			close(started)
			select {
			case <-release:
				return "ok", nil
			case <-fctx.Done():
				return "", fctx.Err()
			}
		})
	}()

	<-started
	go func() {
		defer wg.Done()
		val2, err2 = fg.Do(ctx2, "k1", func(fctx context.Context) (string, error) {
			runs.Add(1)
			return "unexpected", nil
		})
	}()

	time.Sleep(15 * time.Millisecond)
	cancel1()
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err1)
	}
	if err2 != nil || val2 != "ok" {
		t.Fatalf("caller 2 = (%q, %v), want (\"ok\", nil)", val2, err2)
	}
	if runs.Load() != 1 {
		t.Fatalf("expected 1 flight run, got %d", runs.Load())
	}
}

func TestFlightGroup_AllCallersCancelAbortsFlight(t *testing.T) {
	var fg FlightGroup[string]
	started := make(chan struct{})
	flightCanceled := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := fg.Do(ctx, "k-cancel-all", func(fctx context.Context) (string, error) {
			close(started)
			<-fctx.Done()
			close(flightCanceled)
			return "", fctx.Err()
		})
		errCh <- err
	}()

	<-started
	cancel()

	select {
	case <-flightCanceled:
	case <-time.After(time.Second):
		t.Fatal("expected shared flight context to cancel when all waiters leave")
	}
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestFlightGroup_PanicReturnsErrorAndUnblocksWaiters(t *testing.T) {
	var fg FlightGroup[string]
	val, err := fg.Do(context.Background(), "k-panic", func(context.Context) (string, error) {
		panic("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected panic error, got val=%q err=%v", val, err)
	}
}
