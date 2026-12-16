package pluginhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type diskFallbackPlugin struct {
	staticDir string
	withRPC   bool
}

func (p diskFallbackPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          "diskui",
		DisplayName: "Disk UI Plugin",
		Version:     "1.0.0",
		APIVersion:  vfsplugin.APIVersion,
		UIEntry: &vfsplugin.PluginUIEntry{
			Enabled:   true,
			Title:     "Disk UI",
			EntryPath: "index.html",
			StaticDir: p.staticDir,
		},
	}
}

func (p diskFallbackPlugin) BuildInstance(_ context.Context, _ vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "unused")
}

func (p diskFallbackPlugin) ReadUIAsset(_ context.Context, assetPath string) (*vfsplugin.UIAsset, error) {
	if !p.withRPC {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "use static dir")
	}
	if assetPath == "index.html" {
		return &vfsplugin.UIAsset{ContentType: "text/html; charset=utf-8", Data: []byte("<h1>from-rpc</h1>")}, nil
	}
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "not found")
}

func TestResolveUIAssetRPCAndDiskFallbackWithSymlinkGuard(t *testing.T) {
	stateDir := t.TempDir()
	mgr := NewManager(Options{
		RunDir:   t.TempDir(),
		StateDir: stateDir,
	})

	// 1. RPC-served asset takes priority
	sockRPC := filepath.Join("/tmp", fmt.Sprintf("hg-ph-ui-rpc-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sockRPC) })
	ln1, srv1, err := vfsplugin.StartUDS(sockRPC, diskFallbackPlugin{staticDir: "ui", withRPC: true})
	if err != nil {
		t.Fatalf("StartUDS rpc failed: %v", err)
	}
	go func() { _ = srv1.Serve(ln1) }()
	defer srv1.Close()

	mgr.RegisterSocket("diskui", sockRPC)
	asset, err := mgr.ResolveUIAsset(context.Background(), "diskui", "")
	if err != nil || string(asset.Data) != "<h1>from-rpc</h1>" {
		t.Fatalf("expected RPC asset, got asset=%+v err=%v", asset, err)
	}

	// 2. Fallback to static dir under stateDir/<plugin>/ui with symlink escape guard
	uiDir := filepath.Join(stateDir, "diskui", "ui")
	if err := os.MkdirAll(uiDir, 0o755); err != nil {
		t.Fatalf("mkdir uiDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "index.html"), []byte("<h1>from-disk</h1>"), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	outsideFile := filepath.Join(stateDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret-outside"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(uiDir, "escape.txt")); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}

	sockDisk := filepath.Join("/tmp", fmt.Sprintf("hg-ph-ui-disk-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sockDisk) })
	ln2, srv2, err := vfsplugin.StartUDS(sockDisk, diskFallbackPlugin{staticDir: "ui", withRPC: false})
	if err != nil {
		t.Fatalf("StartUDS disk failed: %v", err)
	}
	go func() { _ = srv2.Serve(ln2) }()
	defer srv2.Close()

	mgr.RegisterSocket("diskui", sockDisk)
	asset, err = mgr.ResolveUIAsset(context.Background(), "diskui", "index.html")
	if err != nil || string(asset.Data) != "<h1>from-disk</h1>" {
		t.Fatalf("expected disk fallback asset, got asset=%+v err=%v", asset, err)
	}
	if !strings.Contains(asset.ContentType, "text/html") {
		t.Fatalf("unexpected content-type: %q", asset.ContentType)
	}

	if _, err := mgr.ResolveUIAsset(context.Background(), "diskui", "escape.txt"); err == nil {
		t.Fatalf("expected symlink escape to be blocked")
	}
	if _, err := mgr.ResolveUIAsset(context.Background(), "diskui", "../outside.txt"); err == nil {
		t.Fatalf("expected path traversal to be blocked")
	}
}
