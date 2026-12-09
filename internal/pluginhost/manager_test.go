package pluginhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type stubDriver struct{ name string }

func (s *stubDriver) Kind() vfsplugin.Kind               { return "webdav" }
func (s *stubDriver) AccountName() string                { return s.name }
func (s *stubDriver) LoginCheck(_ context.Context) error { return nil }
func (s *stubDriver) List(_ context.Context, _ string) ([]vfsplugin.Entry, error) {
	return []vfsplugin.Entry{{ID: "/Demo.mkv", Name: "Demo.mkv", Path: "/Demo.mkv", Size: 42}}, nil
}
func (s *stubDriver) StatByPath(_ context.Context, cleanPath string) (*vfsplugin.Entry, error) {
	return &vfsplugin.Entry{ID: cleanPath, Name: filepath.Base(cleanPath), Path: cleanPath, Size: 42}, nil
}
func (s *stubDriver) StatByID(_ context.Context, id string) (*vfsplugin.Entry, error) {
	return &vfsplugin.Entry{ID: id, Name: filepath.Base(id), Path: id}, nil
}
func (s *stubDriver) MakeDir(_ context.Context, parentRef, dirName string) (*vfsplugin.Entry, error) {
	return &vfsplugin.Entry{ID: parentRef + "/" + dirName, Name: dirName, Path: parentRef + "/" + dirName, IsDir: true}, nil
}
func (s *stubDriver) Move(_ context.Context, _ string, _ ...string) error   { return nil }
func (s *stubDriver) Copy(_ context.Context, _ string, _ ...string) error   { return nil }
func (s *stubDriver) Rename(_ context.Context, _, _ string) error           { return nil }
func (s *stubDriver) Delete(_ context.Context, _ ...string) error           { return nil }
func (s *stubDriver) ResolveStream(_ context.Context, ref, _ string) (*vfsplugin.StreamResolution, error) {
	return &vfsplugin.StreamResolution{URL: "https://cdn.example.com" + ref, Mode: vfsplugin.StreamModeRedirect}, nil
}

type stubPlugin struct{}

func (stubPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{ID: "webdav", DisplayName: "Stub WebDAV", Version: "1.0.0", APIVersion: vfsplugin.APIVersion}
}

func (stubPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	return &stubDriver{name: cfg.Name}, nil
}

func TestRemoteVFSDriverAutoSyncsAndRecoversInstance(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-ph-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	ln, srv, err := vfsplugin.StartUDS(sock, stubPlugin{})
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	mgr := NewManager(Options{})
	mgr.RegisterSocket("webdav", sock)

	drv, err := NewRemoteVFSDriver(mgr, vfsplugin.InstanceConfig{
		Name:        "dav-test",
		Type:        "webdav",
		BaseURL:     "https://dav.example.com/root",
		InsecureTLS: true,
	})
	if err != nil {
		t.Fatalf("NewRemoteVFSDriver error: %v", err)
	}

	ctx := context.Background()
	if err := drv.LoginCheck(ctx); err != nil {
		t.Fatalf("LoginCheck error: %v", err)
	}
	entries, err := drv.List(ctx, "/")
	if err != nil || len(entries) != 1 || entries[0].Path != "/Demo.mkv" {
		t.Fatalf("unexpected entries: %+v err=%v", entries, err)
	}

	// Simulate plugin restart clearing instance state: RemoteVFSDriver should re-upsert transparently.
	client, _ := mgr.EnsureClient(ctx, "webdav")
	_ = client.DeleteInstance(ctx, drv.cfg.ID)

	res, err := drv.ResolveStream(ctx, "/Demo.mkv", "Infuse")
	if err != nil || res.Mode != vfs.StreamModeRedirect || res.URL != "https://cdn.example.com/Demo.mkv" {
		t.Fatalf("expected transparent recovery after instance loss, got res=%+v err=%v", res, err)
	}
	if tr, ok := drv.CDNClient().Transport.(interface{}); !ok || tr == nil {
		t.Fatal("expected non-nil CDNClient transport")
	}
}
