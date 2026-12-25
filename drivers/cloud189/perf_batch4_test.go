package main

import (
	"sync"
	"testing"
)

func TestMatchFirstCachedAndInvalidPatternSafe(t *testing.T) {
	body := `var lt = "LT-123"; var reqId = "REQ-456";`
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := matchFirst(body, `lt = "(.+?)"`); got != "LT-123" {
				t.Errorf("matchFirst lt = %q, want LT-123", got)
			}
			if got := matchFirst(body, `reqId = "(.+?)"`); got != "REQ-456" {
				t.Errorf("matchFirst reqId = %q, want REQ-456", got)
			}
		}()
	}
	wg.Wait()

	if got := matchFirst(body, `([invalid`); got != "" {
		t.Fatalf("expected empty string on invalid regex without panic, got %q", got)
	}
}
