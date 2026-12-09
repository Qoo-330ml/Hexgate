package pluginhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type bootStubPlugin struct {
	upserts atomic.Int32
}

func (p *bootStubPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{ID: "webdav", DisplayName: "Stub", Version: "0.1.0", APIVersion: vfsplugin.APIVersion}
}

func (p *bootStubPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	p.upserts.Add(1)
	return &bootStubInstance{name: cfg.Name}, nil
}

type bootStubInstance struct{ name string }

func (b *bootStubInstance) Kind() vfsplugin.Kind                                    { return vfsplugin.KindWebDAV }
func (b *bootStubInstance) AccountName() string                                     { return b.name }
func (b *bootStubInstance) LoginCheck(context.Context) error                        { return nil }
func (b *bootStubInstance) List(context.Context, string) ([]vfsplugin.Entry, error) { return nil, nil }
func (b *bootStubInstance) StatByPath(context.Context, string) (*vfsplugin.Entry, error) {
	return &vfsplugin.Entry{ID: "/a.mkv", Name: "a.mkv", Path: "/a.mkv"}, nil
}
func (b *bootStubInstance) StatByID(context.Context, string) (*vfsplugin.Entry, error) {
	return nil, nil
}
func (b *bootStubInstance) MakeDir(context.Context, string, string) (*vfsplugin.Entry, error) {
	return nil, nil
}
func (b *bootStubInstance) Move(context.Context, string, ...string) error { return nil }
func (b *bootStubInstance) Copy(context.Context, string, ...string) error { return nil }
func (b *bootStubInstance) Rename(context.Context, string, string) error  { return nil }
func (b *bootStubInstance) Delete(context.Context, ...string) error       { return nil }
func (b *bootStubInstance) ResolveStream(context.Context, string, string) (*vfsplugin.StreamResolution, error) {
	return &vfsplugin.StreamResolution{URL: "http://example.com/a.mkv", Mode: vfsplugin.StreamModeRedirect}, nil
}

func TestManagerRegistryReusesDriverAndReSyncsOnSameSocketRestart(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-reg-boot-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	p1 := &bootStubPlugin{}
	ln1, srv1, err := vfsplugin.StartUDS(sock, p1)
	if err != nil {
		t.Fatalf("StartUDS 1 error: %v", err)
	}
	go func() { _ = srv1.Serve(ln1) }()

	mgr := NewManager(Options{RunDir: t.TempDir()})
	mgr.RegisterSocket("webdav", sock)
	defer mgr.StopAll()

	cfg := vfsplugin.InstanceConfig{
		ID:      "webdav-home",
		Name:    "home",
		Type:    "webdav",
		Enabled: true,
		BaseURL: "http://127.0.0.1:8080/dav",
	}
	d1, err := mgr.AcquireDriver(cfg, HostPolicy{APIQPS: 5, MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("AcquireDriver 1 error: %v", err)
	}
	d2, err := mgr.AcquireDriver(cfg, HostPolicy{APIQPS: 5, MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("AcquireDriver 2 error: %v", err)
	}
	if d1 != d2 {
		t.Fatalf("expected AcquireDriver to return shared RemoteVFSDriver instance")
	}

	// External socket client must be cached across concurrent calls.
	var wg sync.WaitGroup
	clients := make([]*vfsplugin.Client, 6)
	for i := range clients {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := mgr.EnsureClient(context.Background(), "webdav")
			if err != nil {
				t.Errorf("EnsureClient failed: %v", err)
				return
			}
			clients[idx] = c
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(clients); i++ {
		if clients[i] != clients[0] {
			t.Fatalf("expected cached external UDS client reuse")
		}
	}

	if _, err := d1.StatByPath(context.Background(), "/a.mkv"); err != nil {
		t.Fatalf("StatByPath before restart failed: %v", err)
	}
	if p1.upserts.Load() != 1 {
		t.Fatalf("expected 1 upsert on server 1, got %d", p1.upserts.Load())
	}

	// Simulate plugin crash & restart on the EXACT SAME socket path (new BootID).
	srv1.Close()
	_ = os.Remove(sock)
	p2 := &bootStubPlugin{}
	ln2, srv2, err := vfsplugin.StartUDS(sock, p2)
	if err != nil {
		t.Fatalf("StartUDS 2 error: %v", err)
	}
	go func() { _ = srv2.Serve(ln2) }()
	defer srv2.Close()

	// Calling idempotent StatByPath must automatically recover, detect new BootID, re-upsert, and succeed.
	if _, err := d1.StatByPath(context.Background(), "/a.mkv"); err != nil {
		t.Fatalf("StatByPath after plugin restart on same socket failed: %v", err)
	}
	if p2.upserts.Load() != 1 {
		t.Fatalf("expected automatic re-upsert on restarted plugin, got %d", p2.upserts.Load())
	}
}
