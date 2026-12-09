package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestOpenListUploadSpaceEncoding_401InvalidatesToken_AndNoLoginStorm(t *testing.T) {
	var loginCalls atomic.Int32
	var gotFilePath string
	var rejectFirstUpload atomic.Bool
	rejectFirstUpload.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			n := loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    200,
				"message": "success",
				"data":    map[string]any{"token": "tok-" + string(rune('0'+n))},
			})
		case "/api/fs/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    200,
				"message": "success",
				"data":    map[string]any{"content": []any{}, "total": 0},
			})
		case "/api/fs/put":
			gotFilePath = r.Header.Get("File-Path")
			if rejectFirstUpload.Swap(false) {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "token expired"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{
		Name:     "ol",
		BaseURL:  srv.URL + "?foo=bar",
		Username: "admin",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("NewDriver error: %v", err)
	}
	defer drv.Close()

	// Concurrent cold requests must trigger only one login call.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = drv.List(context.Background(), "/")
		}()
	}
	wg.Wait()
	if loginCalls.Load() != 1 {
		t.Fatalf("expected single login under concurrent startup, got %d", loginCalls.Load())
	}

	// First upload returns 401 -> must return ErrCodeAuth and clear cachedToken.
	err = drv.UploadStream(context.Background(), "/Movies", "Test Film.mkv", 4, bytes.NewReader([]byte("data")))
	if !vfsplugin.IsAuthExpired(err) {
		t.Fatalf("expected ErrCodeAuth on 401 upload, got %v", err)
	}
	if gotFilePath != "/Movies/Test%20Film.mkv" {
		t.Fatalf("expected %%20 space encoding in File-Path, got %q", gotFilePath)
	}

	// Next upload must re-login and succeed.
	if err := drv.UploadStream(context.Background(), "/Movies", "Test Film.mkv", 4, bytes.NewReader([]byte("data"))); err != nil {
		t.Fatalf("second upload after token refresh failed: %v", err)
	}
	if loginCalls.Load() != 2 {
		t.Fatalf("expected token re-login after 401 upload, got %d logins", loginCalls.Load())
	}
}
