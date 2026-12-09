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

func (m *mockDriver) Kind() Kind                         { return Kind("mock") }
func (m *mockDriver) AccountName() string                { return m.name }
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
func (m *mockDriver) Move(_ context.Context, _ string, _ ...string) error { return nil }
func (m *mockDriver) Copy(_ context.Context, _ string, _ ...string) error { return nil }
func (m *mockDriver) Rename(_ context.Context, _, _ string) error         { return nil }
func (m *mockDriver) Delete(_ context.Context, _ ...string) error         { return nil }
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
func (m *mockDriver) ResolveStreamWithContext(_ context.Context, req StreamRequest) (*StreamResolution, error) {
	return &StreamResolution{
		URL:      fmt.Sprintf("https://cdn.example.com%s?uk=%s&ip=%s&fr=%t", req.Ref, req.UserKey, req.ClientIP, req.ForceRefresh),
		FileName: filepath.Base(req.Ref),
		Header:   http.Header{"User-Agent": []string{req.UserAgent}},
		Mode:     StreamModeRedirect,
		Account:  m.name,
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
func (m *mockDriver) ExecuteAction(_ context.Context, actionID string, params map[string]any) (*ActionResponse, error) {
	return &ActionResponse{
		OK:      true,
		Message: "ran " + actionID,
		Data:    params,
	}, nil
}

type mockPlugin struct{}

func (mockPlugin) Manifest() Manifest {
	return Manifest{
		ID:           "mock",
		DisplayName:  "Mock Storage",
		Version:      "1.0.0",
		APIVersion:   APIVersion,
		Capabilities: []Capability{CapVFSRead, CapTreeExport, CapUploadStream, CapStreamResolve},
		DefaultPolicy: &HostPolicyDefaults{
			APIQPS:        2,
			DownloadQPS:   1,
			MaxConcurrent: 4,
		},
		AuthFlows: []AuthFlowSpec{{ID: "qr", Title: "扫码登录", Kind: "qrcode"}},
		Actions:   []ActionSpec{{ID: "checkin", Title: "签到"}},
	}
}

func (mockPlugin) StartAuthFlow(_ context.Context, flowID string, _ map[string]any) (*AuthStartResponse, error) {
	return &AuthStartResponse{SessionID: "sess-" + flowID, Status: "pending", QRCodeURL: "https://auth.example.com/" + flowID}, nil
}

func (mockPlugin) PollAuthFlow(_ context.Context, flowID, sessionID string) (*AuthStatusResponse, error) {
	return &AuthStatusResponse{SessionID: sessionID, Status: "completed", Result: map[string]any{"token": "tok-" + flowID}}, nil
}

func (mockPlugin) ExecutePluginAction(_ context.Context, actionID string, _ map[string]any) (*ActionResponse, error) {
	return &ActionResponse{OK: true, Message: "plugin:" + actionID}, nil
}

func (mockPlugin) BuildInstance(_ context.Context, cfg InstanceConfig) (Instance, error) {
	return &mockDriver{name: cfg.Name, data: map[string][]byte{}}, nil
}

type mockPoolPlugin struct {
	mockPlugin
	mu         sync.Mutex
	poolCfg    StreamPoolConfig
	invalidate []StreamInvalidateRequest
	leases     []StreamLeaseRequest
}

func (p *mockPoolPlugin) SyncStreamPool(_ context.Context, cfg StreamPoolConfig) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.poolCfg = cfg
	return nil
}

func (p *mockPoolPlugin) ResolvePoolStream(_ context.Context, req StreamRequest) (*StreamResolution, error) {
	p.mu.Lock()
	target := p.poolCfg.UserKeyMap[req.UserKey]
	p.mu.Unlock()
	return &StreamResolution{
		URL:        fmt.Sprintf("https://cdn.example.com/%s?ip=%s&target=%s&fr=%t", req.Ref, req.ClientIP, target, req.ForceRefresh),
		FileName:   "Demo.mkv",
		Mode:       StreamModeRedirect,
		Account:    target,
		DriverType: "mock_pool",
	}, nil
}

func (p *mockPoolPlugin) InvalidateStreamCache(_ context.Context, req StreamInvalidateRequest) (*StreamInvalidateResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.invalidate = append(p.invalidate, req)
	return &StreamInvalidateResponse{Removed: 2, Status: "ok"}, nil
}

func (p *mockPoolPlugin) TouchStreamLease(_ context.Context, req StreamLeaseRequest) (*StreamLeaseResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.leases = append(p.leases, req)
	return &StreamLeaseResponse{OK: true, Account: req.Account, ExpiresAt: time.Now().Add(8 * time.Second).Unix()}, nil
}

func TestStreamPoolPluginRoundTrip(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-pool-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	plug := &mockPoolPlugin{}
	ln, srv, err := StartUDS(sock, plug)
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	client := NewClient(sock)
	if err := client.SyncStreamPool(ctx, StreamPoolConfig{
		TransferMode: "on",
		UserKeyMap:   map[string]string{"uk_42": "personal-42"},
	}); err != nil {
		t.Fatalf("SyncStreamPool error: %v", err)
	}
	res, err := client.ResolvePoolStream(ctx, StreamRequest{
		Ref:          "/Movies/Demo.mkv",
		ClientIP:     "10.0.0.5",
		UserAgent:    "Infuse/8",
		UserKey:      "uk_42",
		ForceRefresh: true,
	})
	if err != nil || res.Account != "personal-42" || res.DriverType != "mock_pool" {
		t.Fatalf("unexpected ResolvePoolStream response: %+v err=%v", res, err)
	}
	invResp, err := client.InvalidateStreamCache(ctx, StreamInvalidateRequest{PickCode: "pc123"})
	if err != nil || invResp.Removed != 2 || invResp.Status != "ok" {
		t.Fatalf("unexpected InvalidateStreamCache: %+v err=%v", invResp, err)
	}
	leaseResp, err := client.TouchStreamLease(ctx, StreamLeaseRequest{Account: "main-1", SourceKey: "pc123", ClientIP: "10.0.0.5"})
	if err != nil || !leaseResp.OK || leaseResp.Account != "main-1" {
		t.Fatalf("unexpected TouchStreamLease: %+v err=%v", leaseResp, err)
	}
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
	if m.DefaultPolicy == nil || m.DefaultPolicy.APIQPS != 2 || m.DefaultPolicy.DownloadQPS != 1 {
		t.Fatalf("unexpected default policy: %+v", m.DefaultPolicy)
	}

	resCtx, err := client.ResolveStreamWithContext(ctx, "m1", StreamRequest{
		Ref:          "/Movies/Demo.mkv",
		UserAgent:    "Infuse/8",
		ClientIP:     "10.1.1.2",
		UserKey:      "anon-user-9",
		ForceRefresh: true,
	})
	if err != nil || !resCtx.InsecureTLS || resCtx.Account != "mock-one" || resCtx.Header.Get("User-Agent") != "Infuse/8" {
		t.Fatalf("unexpected context stream resolution: %+v err=%v", resCtx, err)
	}

	authStart, err := client.StartAuthFlow(ctx, "qr", nil)
	if err != nil || authStart.SessionID != "sess-qr" {
		t.Fatalf("StartAuthFlow error: %+v err=%v", authStart, err)
	}
	authPoll, err := client.PollAuthFlow(ctx, "qr", authStart.SessionID)
	if err != nil || authPoll.Status != "completed" || authPoll.Result["token"] != "tok-qr" {
		t.Fatalf("PollAuthFlow error: %+v err=%v", authPoll, err)
	}
	actResp, err := client.ExecuteAction(ctx, "m1", "checkin", map[string]any{"dry_run": true})
	if err != nil || !actResp.OK || actResp.Message != "ran checkin" {
		t.Fatalf("ExecuteAction error: %+v err=%v", actResp, err)
	}
	plugActResp, err := client.ExecutePluginAction(ctx, "budgets", nil)
	if err != nil || !plugActResp.OK || plugActResp.Message != "plugin:budgets" {
		t.Fatalf("ExecutePluginAction error: %+v err=%v", plugActResp, err)
	}
}
