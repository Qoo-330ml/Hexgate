package driver115

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
)

func TestAccountBudgetCutoffAndPriorityBypass(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
	st := &accountBudgetState{
		accountName: "test-budget",
		dailyBudget: 10,
		now:         func() time.Time { return now },
	}
	// 70% of 10 = 7: first 7 background calls succeed, 8th fails
	for i := 0; i < 7; i++ {
		if err := st.acquire(false); err != nil {
			t.Fatalf("background acquire #%d failed: %v", i+1, err)
		}
	}
	if err := st.acquire(false); !errors.Is(err, ErrDailyBudgetExceeded) {
		t.Fatalf("8th background acquire = %v, want ErrDailyBudgetExceeded", err)
	}
	// Priority (playback) still succeeds past 70% cutoff
	if err := st.acquire(true); err != nil {
		t.Fatalf("priority acquire should bypass background cutoff, got %v", err)
	}

	// Next calendar day resets budget
	now = now.Add(24 * time.Hour)
	if err := st.acquire(false); err != nil {
		t.Fatalf("next day background acquire failed: %v", err)
	}
}

func TestAccountBudget405CooldownExponential(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	st := &accountBudgetState{
		accountName: "test-cooldown",
		dailyBudget: 1000,
		now:         func() time.Time { return now },
	}
	if d := st.recordRateLimit(); d != 1*time.Minute {
		t.Fatalf("1st cooldown = %v, want 1m", d)
	}
	if err := st.acquire(false); !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("background acquire during cooldown = %v, want ErrRateLimitCooldown", err)
	}
	if err := st.acquire(true); err != nil {
		t.Fatalf("priority acquire during cooldown should pass, got %v", err)
	}

	now = now.Add(30 * time.Second)
	if d := st.recordRateLimit(); d != 5*time.Minute {
		t.Fatalf("2nd cooldown = %v, want 5m", d)
	}
	now = now.Add(6 * time.Minute)
	if err := st.acquire(false); err != nil {
		t.Fatalf("background acquire after cooldown expired failed: %v", err)
	}
}

func TestDriver115ChangesCursorAndMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"data":{"list":[
			{"id":50,"type":24,"file_id":"f3","parent_id":"d1","file_name":"Renamed.mkv","pick_code":"pk3","sha1":"s3"},
			{"id":40,"type":22,"file_id":"f2","parent_id":"d1","file_name":"Deleted.mkv","pick_code":"","sha1":"s2"},
			{"id":30,"type":14,"file_id":"f1","parent_id":"d1","file_name":"Added.mkv","pick_code":"pk1","sha1":"s1"},
			{"id":20,"type":14,"file_id":"f0","parent_id":"d1","file_name":"Old.mkv","pick_code":"pk0","sha1":"s0"}
		]}}`))
	}))
	defer srv.Close()

	c := sdkdriver.New()
	c.Client.SetTransport(&rewriteURLTransport{target: srv.URL, base: http.DefaultTransport})
	d := &Driver115{client: c, accountName: "test-changes"}

	page, err := d.Changes(context.Background(), "20")
	if err != nil {
		t.Fatalf("Changes() error = %v", err)
	}
	if page.Cursor != "50" {
		t.Fatalf("Cursor = %q, want 50", page.Cursor)
	}
	if len(page.Changes) != 3 {
		t.Fatalf("len(Changes) = %d, want 3 (chronological after cursor 20)", len(page.Changes))
	}
	if page.Changes[0].Kind != ChangeAdded || page.Changes[1].Kind != ChangeRemoved || page.Changes[2].Kind != ChangeRenamed {
		t.Fatalf("unexpected change order/kinds: %+v", page.Changes)
	}
}

type rewriteURLTransport struct {
	target string
	base   http.RoundTripper
}

func (t *rewriteURLTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = t.target[len("http://"):]
	return t.base.RoundTrip(clone)
}
