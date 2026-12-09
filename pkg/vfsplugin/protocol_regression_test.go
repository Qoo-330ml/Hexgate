package vfsplugin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type regressionTestInstance struct {
	name      string
	closeHits *atomic.Int32
}

func (r *regressionTestInstance) Kind() Kind          { return KindWebDAV }
func (r *regressionTestInstance) AccountName() string { return r.name }
func (r *regressionTestInstance) LoginCheck(context.Context) error {
	return nil
}
func (r *regressionTestInstance) List(context.Context, string) ([]Entry, error) {
	return []Entry{{ID: "/ok.mkv", Name: "ok.mkv", Path: "/ok.mkv"}}, nil
}
func (r *regressionTestInstance) StatByPath(ctx context.Context, p string) (*Entry, error) {
	if p == "/timeout" {
		return nil, context.DeadlineExceeded
	}
	if p == "/cancel" {
		return nil, context.Canceled
	}
	return &Entry{ID: p, Name: "ok.mkv", Path: p}, nil
}
func (r *regressionTestInstance) StatByID(context.Context, string) (*Entry, error) { return nil, nil }
func (r *regressionTestInstance) MakeDir(context.Context, string, string) (*Entry, error) {
	return nil, nil
}
func (r *regressionTestInstance) Move(context.Context, string, ...string) error { return nil }
func (r *regressionTestInstance) Copy(context.Context, string, ...string) error { return nil }
func (r *regressionTestInstance) Rename(context.Context, string, string) error  { return nil }
func (r *regressionTestInstance) Delete(context.Context, ...string) error       { return nil }
func (r *regressionTestInstance) ResolveStream(context.Context, string, string) (*StreamResolution, error) {
	return &StreamResolution{URL: "http://example.com/a.mkv", Mode: StreamModeRedirect}, nil
}
func (r *regressionTestInstance) Close() error {
	r.closeHits.Add(1)
	return nil
}

type regressionTestPlugin struct {
	buildHits atomic.Int32
	closeHits atomic.Int32
}

func (p *regressionTestPlugin) Manifest() Manifest {
	return Manifest{ID: "webdav", DisplayName: "Test", Version: "0.1.0", APIVersion: APIVersion}
}

func (p *regressionTestPlugin) BuildInstance(_ context.Context, cfg InstanceConfig) (Instance, error) {
	p.buildHits.Add(1)
	return &regressionTestInstance{name: cfg.Name, closeHits: &p.closeHits}, nil
}

func TestServerBootID_EscapedInstanceID_IdempotentUpsert_AndContextErrorBridge(t *testing.T) {
	plug := &regressionTestPlugin{}
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-vfs-reg-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	ln, srv, err := StartUDS(sock, plug)
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := NewClient(sock)
	defer cli.Close()
	ctx := context.Background()

	h, err := cli.Health(ctx)
	if err != nil {
		t.Fatalf("Health error: %v", err)
	}
	if h.BootID == "" {
		t.Fatalf("expected non-empty BootID in health response")
	}

	// InstanceID containing '/' and '%20' must route cleanly without 404 or double-unescape corruption.
	trickyID := "webdav-NAS/影视%20库"
	cfg := InstanceConfig{ID: trickyID, Name: "NAS/影视%20库", Type: "webdav", Enabled: true}
	if err := cli.UpsertInstance(ctx, cfg); err != nil {
		t.Fatalf("first UpsertInstance failed: %v", err)
	}
	// Repeating identical UpsertInstance must reuse the active instance instead of calling Close().
	if err := cli.UpsertInstance(ctx, cfg); err != nil {
		t.Fatalf("second UpsertInstance failed: %v", err)
	}
	if plug.buildHits.Load() != 1 || plug.closeHits.Load() != 0 {
		t.Fatalf("expected idempotent reuse (builds=1 closes=0), got builds=%d closes=%d", plug.buildHits.Load(), plug.closeHits.Load())
	}

	entries, err := cli.List(ctx, trickyID, "/")
	if err != nil || len(entries) != 1 {
		t.Fatalf("List with tricky ID failed: entries=%+v err=%v", entries, err)
	}

	if _, err := cli.StatByPath(ctx, trickyID, "/timeout"); !IsTimeout(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout error bridging to context.DeadlineExceeded, got %v", err)
	}
	if _, err := cli.StatByPath(ctx, trickyID, "/cancel"); !IsCanceled(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancel error bridging to context.Canceled, got %v", err)
	}

	if err := cli.DeleteInstance(ctx, trickyID); err != nil {
		t.Fatalf("DeleteInstance failed: %v", err)
	}
	if plug.closeHits.Load() != 1 {
		t.Fatalf("expected instance Close on delete, got %d", plug.closeHits.Load())
	}
	if HTTPStatusForCode(ErrCodeRateLimited) != http.StatusTooManyRequests {
		t.Fatalf("unexpected HTTPStatusForCode for rate_limited")
	}
}
