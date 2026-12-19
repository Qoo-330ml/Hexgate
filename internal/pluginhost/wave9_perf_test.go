package pluginhost

import (
	"context"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestGetOrFetchManifestServesCachedWithoutRPC(t *testing.T) {
	mgr := NewManager(Options{
		RunDir:   t.TempDir(),
		StateDir: t.TempDir(),
	})

	// Point at a non-existent socket so any actual UDS RPC would fail immediately.
	cli := vfsplugin.NewClient("/nonexistent-wave9-test.sock")
	mgr.mu.Lock()
	mgr.procs["115"] = &managedProcess{
		pluginID: "115",
		client:   cli,
		adopted:  true,
		manifest: vfsplugin.Manifest{
			ID:          "115",
			DisplayName: "115 网盘",
			APIVersion:  vfsplugin.APIVersion,
		},
	}
	mgr.mu.Unlock()

	got, err := mgr.getOrFetchManifest(context.Background(), "115", cli)
	if err != nil {
		t.Fatalf("expected cached manifest with zero UDS RPC, got err: %v", err)
	}
	if got == nil || got.ID != "115" || got.DisplayName != "115 网盘" {
		t.Fatalf("unexpected cached manifest: %+v", got)
	}
}

func BenchmarkPluginHost_GetOrFetchManifest_Cached(b *testing.B) {
	mgr := NewManager(Options{
		RunDir:   b.TempDir(),
		StateDir: b.TempDir(),
	})
	cli := vfsplugin.NewClient("/nonexistent-wave9-bench.sock")
	mgr.mu.Lock()
	mgr.procs["115"] = &managedProcess{
		pluginID: "115",
		client:   cli,
		adopted:  true,
		manifest: vfsplugin.Manifest{
			ID:          "115",
			DisplayName: "115 网盘",
			APIVersion:  vfsplugin.APIVersion,
		},
	}
	mgr.mu.Unlock()

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m, err := mgr.getOrFetchManifest(ctx, "115", cli)
		if err != nil || m == nil || m.ID != "115" {
			b.Fatalf("unexpected manifest result: %+v %v", m, err)
		}
	}
}
