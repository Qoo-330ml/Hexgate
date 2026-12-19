package notification

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestPostRawJSONReusesKeepAliveConnection(t *testing.T) {
	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"message":"success","padding":"keepalive-check-payload"}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	sender := NewSender()
	body := []byte(`{"title":"test","body":"hello"}`)
	for i := 0; i < 6; i++ {
		if err := sender.postRawJSON(context.Background(), srv.URL, body); err != nil {
			t.Fatalf("postRawJSON #%d failed: %v", i, err)
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 reused keep-alive TCP connection across 6 calls, got %d new connections", got)
	}
}

func TestSenderSendConcurrentDispatchAndDeterministicErrorOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		if strings.Contains(r.URL.Path, "fail") {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"bad gateway"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Webhooks: []gcfg.WebhookNotificationConfig{
			{Name: "hook-a", Enabled: true, URL: srv.URL + "/ok1"},
			{Name: "hook-b", Enabled: true, URL: srv.URL + "/fail1"},
			{Name: "hook-c", Enabled: true, URL: srv.URL + "/fail2"},
		},
	}

	sender := NewSender()
	start := time.Now()
	err := sender.Send(context.Background(), cfg, Message{Title: "Hello", Content: "World"})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected combined error from failing hooks")
	}
	if !strings.Contains(err.Error(), "hook-b") || !strings.Contains(err.Error(), "hook-c") {
		t.Fatalf("unexpected error string: %v", err)
	}
	if strings.Index(err.Error(), "hook-b") > strings.Index(err.Error(), "hook-c") {
		t.Fatalf("expected deterministic error order (hook-b before hook-c), got: %v", err)
	}
	if elapsed >= 210*time.Millisecond {
		t.Fatalf("expected concurrent dispatch (<210ms for 3x80ms targets), took %v", elapsed)
	}
}
