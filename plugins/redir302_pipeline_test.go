package plugins

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

func newPlaybackInfoPipelineTestEntry(resolve func(context.Context, string) (*models.DownloadInfo, error)) *driverEntry {
	return &driverEntry{
		name:            "pipeline-test",
		downloadLimiter: rate.NewLimiter(rate.Inf, 1),
		downloadInfoWithUAFunc: func(ctx context.Context, pickCode, _ string) (*models.DownloadInfo, error) {
			return resolve(ctx, pickCode)
		},
	}
}

func TestPlaybackInfoPipelinesKnownSourceWithEmby(t *testing.T) {
	const (
		itemID   = "91001"
		pickCode = "pipeline-pick-code"
		strmURL  = "http://hexgate.local:2083/strm/api/302?pickcode=pipeline-pick-code"
		cdnURL   = "https://cdn.example.test/pipelined.mkv"
	)
	resolveStarted := make(chan struct{})
	var resolveOnce sync.Once
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-resolveStarted:
		case <-time.After(2 * time.Second):
			t.Error("115 resolve did not start while Emby PlaybackInfo was in flight")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"MediaSources":[{"Path":%q}]}`, strmURL)
	}))
	defer upstream.Close()

	entry := newPlaybackInfoPipelineTestEntry(func(_ context.Context, gotPickCode string) (*models.DownloadInfo, error) {
		calls.Add(1)
		if gotPickCode != pickCode {
			t.Errorf("pickCode = %q, want %q", gotPickCode, pickCode)
		}
		resolveOnce.Do(func() { close(resolveStarted) })
		return &models.DownloadInfo{URL: cdnURL, FileName: "pipelined.mkv"}, nil
	})
	r := &Redir302{
		CacheTTL:         1800,
		EmbyURL:          upstream.URL,
		StandardSTRMHost: "hexgate.local:2083",
		PlaybackPreheat:  true,
		driverEntries:    []*driverEntry{entry},
		logger:           zap.NewNop(),
	}
	r.rememberEmbySource(itemID, embyPickCodeCacheValue(pickCode))
	req := httptest.NewRequest(http.MethodPost, "http://hexgate.local:2083/emby/Items/"+itemID+"/PlaybackInfo?IsPlayback=true", nil)
	req.Header.Set("User-Agent", "VidHub/test")
	rec := httptest.NewRecorder()

	handled, err := r.rewriteEmbyPlaybackInfo(rec, req, itemID, entry, "127.0.0.1")
	if err != nil || !handled {
		t.Fatalf("rewriteEmbyPlaybackInfo() handled=%v err=%v", handled, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("115 resolve calls = %d, want 1", calls.Load())
	}
	if !strings.Contains(rec.Body.String(), cdnURL) || strings.Contains(rec.Body.String(), strmURL) {
		t.Fatalf("PlaybackInfo was not rewritten to pipelined CDN URL: %s", rec.Body.String())
	}
}

func TestPlaybackInfoPipelineRejectsChangedSource(t *testing.T) {
	const (
		itemID      = "91002"
		oldPickCode = "old-pick-code"
		newPickCode = "new-pick-code"
		newSTRMURL  = "http://hexgate.local:2083/strm/api/302?pickcode=new-pick-code"
		newCDNURL   = "https://cdn.example.test/new.mkv"
	)
	oldResolveStarted := make(chan struct{})
	var oldResolveOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-oldResolveStarted:
		case <-time.After(2 * time.Second):
			t.Error("speculative resolve did not start")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"MediaSources":[{"Path":%q}]}`, newSTRMURL)
	}))
	defer upstream.Close()

	entry := newPlaybackInfoPipelineTestEntry(func(_ context.Context, pickCode string) (*models.DownloadInfo, error) {
		switch pickCode {
		case oldPickCode:
			oldResolveOnce.Do(func() { close(oldResolveStarted) })
			return &models.DownloadInfo{URL: "https://cdn.example.test/old.mkv"}, nil
		case newPickCode:
			return &models.DownloadInfo{URL: newCDNURL, FileName: "new.mkv"}, nil
		default:
			return nil, fmt.Errorf("unexpected pickCode %q", pickCode)
		}
	})
	r := &Redir302{
		CacheTTL:         1800,
		EmbyURL:          upstream.URL,
		StandardSTRMHost: "hexgate.local:2083",
		PlaybackPreheat:  true,
		driverEntries:    []*driverEntry{entry},
		logger:           zap.NewNop(),
	}
	r.rememberEmbySource(itemID, embyPickCodeCacheValue(oldPickCode))
	req := httptest.NewRequest(http.MethodPost, "http://hexgate.local:2083/emby/Items/"+itemID+"/PlaybackInfo?IsPlayback=true", nil)
	rec := httptest.NewRecorder()

	if handled, err := r.rewriteEmbyPlaybackInfo(rec, req, itemID, entry, "127.0.0.1"); err != nil || !handled {
		t.Fatalf("rewriteEmbyPlaybackInfo() handled=%v err=%v", handled, err)
	}
	if !strings.Contains(rec.Body.String(), newCDNURL) || strings.Contains(rec.Body.String(), "old.mkv") {
		t.Fatalf("changed source reused stale pipeline result: %s", rec.Body.String())
	}
}

func TestNonPlaybackPlaybackInfoPreheatDoesNotBlockResponse(t *testing.T) {
	const (
		itemID   = "91003"
		pickCode = "async-pick-code"
		strmURL  = "http://hexgate.local:2083/strm/api/302?pickcode=async-pick-code"
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"MediaSources":[{"Path":%q}]}`, strmURL)
	}))
	defer upstream.Close()

	resolveStarted := make(chan struct{})
	releaseResolve := make(chan struct{})
	resolveFinished := make(chan struct{})
	var startOnce, finishOnce sync.Once
	entry := newPlaybackInfoPipelineTestEntry(func(ctx context.Context, _ string) (*models.DownloadInfo, error) {
		startOnce.Do(func() { close(resolveStarted) })
		select {
		case <-releaseResolve:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		finishOnce.Do(func() { close(resolveFinished) })
		return &models.DownloadInfo{URL: "https://cdn.example.test/async.mkv"}, nil
	})
	r := &Redir302{
		CacheTTL:         1800,
		EmbyURL:          upstream.URL,
		StandardSTRMHost: "hexgate.local:2083",
		PlaybackPreheat:  true,
		driverEntries:    []*driverEntry{entry},
		logger:           zap.NewNop(),
	}
	req := httptest.NewRequest(http.MethodPost, "http://hexgate.local:2083/emby/Items/"+itemID+"/PlaybackInfo?IsPlayback=false", nil)
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() {
		_, err := r.rewriteEmbyPlaybackInfo(rec, req, itemID, entry, "127.0.0.1")
		done <- err
	}()

	select {
	case <-resolveStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("background preheat did not start")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(250 * time.Millisecond):
		close(releaseResolve)
		t.Fatal("non-playback PlaybackInfo blocked on 115 resolve")
	}
	if !strings.Contains(rec.Body.String(), strmURL) {
		t.Fatalf("non-playback response should keep STRM URL: %s", rec.Body.String())
	}
	close(releaseResolve)
	select {
	case <-resolveFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("background preheat did not finish")
	}
}
