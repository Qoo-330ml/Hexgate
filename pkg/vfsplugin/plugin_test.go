package vfsplugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type mockDriver struct {
	name string
	mu   sync.Mutex
	data map[string][]byte
}

func (m *mockDriver) Kind() Kind                        { return Kind("mock") }
func (m *mockDriver) AccountName() string               { return m.name }
func (m *mockDriver) LoginCheck(_ context.Context) error { return nil }
func (m *mockDriver) List(_ context.Context, _ string) ([]Entry, error) {
	return []Entry{{ID: "/a.mkv", Name: "a.mkv", Path: "/a.mkv", Size: 5}}, nil
}
func (m *mockDriver) StatByPath(_ context.Context, cleanPath string) (*Entry, error) {
	if cleanPath == "/missing" {
		return nil, NewError(ErrCodeNotFound, "not found: %s", cleanPath)
	}
	return &Entry{ID: cleanPath, Name: filepath.Base(cleanPath), Path: cleanPath, Size: 5}, nil
}
func (m *mockDriver) StatByID(_ context.Context, id string) (*Entry, error) {
	return &Entry{ID: id, Name: filepath.Base(id), Path: id}, nil
}
func (m *mockDriver) MakeDir(_ context.Context, parentRef, dirName string) (*Entry, error) {
	p := filepath.Join(parentRef, dirName)
	return &Entry{ID: p, Name: dirName, Path: p, IsDir: true}, nil
}
func (m *mockDriver) Move(_ context.Context, _ string, _ ...string) error   { return nil }
func (m *mockDriver) Copy(_ context.Context, _ string, _ ...string) error   { return nil }
func (m *mockDriver) Rename(_ context.Context, _, _ string) error           { return nil }
func (m *mockDriver) Delete(_ context.Context, _ ...string) error           { return nil }
func (m *mockDriver) Search(_ context.Context, kw, _ string) ([]Entry, error) {
	return []Entry{{ID: "/" + kw, Name: kw, Path: "/" + kw}}, nil
}
func (m *mockDriver) GetSpaceInfo(_ context.Context) (*SpaceInfo, error) {
	return &SpaceInfo{TotalSize: 1000, UsedSize: 250}, nil
}
func (m *mockDriver) ExportTreeEntries(_ context.Context, _ string, _ string, _ time.Duration) ([]Entry, error) {
	return []Entry{
		{ID: "/Movies", Name: "Movies", Path: "/Movies", IsDir: true},
		{ID: "/Movies/Demo.mkv", Name: "Demo.mkv", Path: "/Movies/Demo.mkv", Size: 123},
	}, nil
}
func (m *mockDriver) ResolveStream(_ context.Context, ref, ua string) (*StreamResolution, error) {
	return &StreamResolution{
		URL:      "https://cdn.example.com" + ref,
		FileName: filepath.Base(ref),
		Header:   http.Header{"User-Agent": []string{ua}},
		Mode:     StreamModeRedirect,
	}, nil
}
func (m *mockDriver) UploadStream(_ context.Context, dstDirRef, fileName string, fileSize int64, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if fileSize >= 0 && int64(len(raw)) != fileSize {
		return fmt.Errorf("size mismatch: got %d want %d", len(raw), fileSize)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[dstDirRef+"/"+fileName] = raw
	return nil
}

type mockPlugin struct{}

func (mockPlugin) Manifest() Manifest {
	return Manifest{
		ID:           "mock",
		DisplayName:  "Mock Storage",
		Version:      "1.0.0",
		APIVersion:   APIVersion,
		Capabilities: []Capability{CapVFSRead, CapTreeExport, CapUploadStream, CapStreamResolve},
	}
}

func (mockPlugin) BuildInstance(_ context.Context, cfg InstanceConfig) (Instance, error) {
	return &mockDriver{name: cfg.Name, data: map[string][]byte{}}, nil
}

func TestUDSPluginRoundTrip(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-vp-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ln, srv, err := StartUDS(sock, mockPlugin{})
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	client := NewClient(sock)
	if err := client.UpsertInstance(ctx, InstanceConfig{ID: "m1", Name: "mock-one", Type: "mock", Enabled: true, InsecureTLS: true}); err != nil {
		t.Fatalf("UpsertInstance error: %v", err)
	}

	m, err := client.Manifest(ctx)
	if err != nil || m.ID != "mock" {
		t.Fatalf("unexpected manifest: %+v err=%v", m, err)
	}
	h, err := client.Health(ctx)
	if err != nil || h.Instances != 1 {
		t.Fatalf("unexpected health: %+v err=%v", h, err)
	}

	if _, err := client.StatByPath(ctx, "m1", "/missing"); err == nil {
		t.Fatal("expected not_found error")
	} else {
		var pe *PluginError
		if !errors.As(err, &pe) || pe.Code != ErrCodeNotFound {
			t.Fatalf("expected PluginError(not_found), got %#v", err)
		}
	}

	tree, err := client.ExportTreeEntries(ctx, "m1", "/", "/", time.Second)
	if err != nil || len(tree) != 2 || tree[1].Path != "/Movies/Demo.mkv" {
		t.Fatalf("unexpected tree: %+v err=%v", tree, err)
	}

	payload := []byte("hello-stream-upload")
	if err := client.UploadStream(ctx, "m1", "/Movies", "note.txt", int64(len(payload)), bytes.NewReader(payload)); err != nil {
		t.Fatalf("UploadStream error: %v", err)
	}

	res, err := client.ResolveStream(ctx, "m1", "/Movies/Demo.mkv", "Infuse/8")
	if err != nil || res.Mode != StreamModeRedirect || !res.InsecureTLS || res.Header.Get("User-Agent") != "Infuse/8" {
		t.Fatalf("unexpected stream resolution: %+v err=%v", res, err)
	}
}
