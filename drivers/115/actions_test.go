package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"go.uber.org/zap"
)

func TestPlugin115ManifestDeclaresAuthFlowsAndActions(t *testing.T) {
	plug := NewPlugin115("", zap.NewNop())
	defer plug.Close()

	m := plug.Manifest()
	if m.ID != "115" {
		t.Fatalf("Manifest.ID = %q, want 115", m.ID)
	}
	wantCaps := []vfsplugin.Capability{
		vfsplugin.CapRapidUpload,
		vfsplugin.CapShareTransfer,
		vfsplugin.CapOfflineDownload,
		vfsplugin.CapPickCodeLookup,
	}
	capSet := make(map[vfsplugin.Capability]bool, len(m.Capabilities))
	for _, c := range m.Capabilities {
		capSet[c] = true
	}
	for _, want := range wantCaps {
		if !capSet[want] {
			t.Fatalf("missing capability %q in %v", want, m.Capabilities)
		}
	}
	if len(m.AuthFlows) != 3 {
		t.Fatalf("len(AuthFlows) = %d, want 3", len(m.AuthFlows))
	}
	if len(m.Actions) < 4 {
		t.Fatalf("len(Actions) = %d, want >= 4", len(m.Actions))
	}
}

func TestParse115ShareLink(t *testing.T) {
	tests := []struct {
		link        string
		shareCode   string
		receiveCode string
	}{
		{"https://115.com/s/swabc123?password=w816", "swabc123", "w816"},
		{"https://115cdn.com/s/swabc123?pwd=w816", "swabc123", "w816"},
		{"115.com/s/swabc123?receive_code=w816", "swabc123", "w816"},
		{"https://115.com/s/swabc123#w816", "swabc123", "w816"},
		{"115网盘分享 s/swabc123 提取码: w816", "swabc123", "w816"},
	}
	for _, tt := range tests {
		sc, rc, err := parse115ShareLink(tt.link)
		if err != nil {
			t.Fatalf("parse115ShareLink(%q) error = %v", tt.link, err)
		}
		if sc != tt.shareCode || rc != tt.receiveCode {
			t.Fatalf("parse115ShareLink(%q) = (%q,%q), want (%q,%q)", tt.link, sc, rc, tt.shareCode, tt.receiveCode)
		}
	}
}

func TestUDSPlugin115PluginActionsAndAuthURL(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "hg115-act-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "p.sock")
	plug := NewPlugin115("", zap.NewNop())
	defer plug.Close()

	ln, srv, err := vfsplugin.StartUDS(sock, plug)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		srv.Close()
		ln.Close()
	}()
	go func() { _ = srv.Serve(ln) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("unix", sock, 50*time.Millisecond)
		if dialErr == nil {
			conn.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	client := vfsplugin.NewClient(sock)
	ctx := context.Background()

	if _, err := client.ExecutePluginAction(ctx, "set_daily_budget", map[string]any{
		"account_name": "acct-test",
		"daily_budget": 5000,
	}); err != nil {
		t.Fatalf("set_daily_budget error: %v", err)
	}
	budResp, err := client.ExecutePluginAction(ctx, "budget_snapshots", map[string]any{
		"account_name": "acct-test",
	})
	if err != nil || !budResp.OK {
		t.Fatalf("budget_snapshots failed: %+v err=%v", budResp, err)
	}
	if _, err := client.ExecutePluginAction(ctx, "set_daily_budget", map[string]any{
		"account_name": "acct-test",
		"daily_budget": 0,
	}); err != nil {
		t.Fatalf("set_daily_budget unlimited reset error: %v", err)
	}
	budResp, err = client.ExecutePluginAction(ctx, "budget_snapshots", map[string]any{
		"account_name": "acct-test",
	})
	if err != nil || !budResp.OK {
		t.Fatalf("budget_snapshots after unlimited reset failed: %+v err=%v", budResp, err)
	}

	if _, err := client.ExecutePluginAction(ctx, "debug_mode", map[string]any{"enabled": true}); err != nil {
		t.Fatalf("debug_mode enable failed: %v", err)
	}
	dbgResp, err := client.ExecutePluginAction(ctx, "debug_mode", nil)
	if err != nil || dbgResp.Data["enabled"] != true {
		t.Fatalf("debug_mode check failed: %+v err=%v", dbgResp, err)
	}

	authStart, err := client.StartAuthFlow(ctx, "open_oauth", map[string]any{
		"client_id":    "100195135",
		"redirect_uri": "http://localhost:8080/api/115/open/callback",
		"state":        "teststate",
	})
	if err != nil || authStart.Status != "pending" || !strings.Contains(authStart.AuthURL, "100195135") {
		t.Fatalf("open_oauth StartAuthFlow failed: %+v err=%v", authStart, err)
	}
}

func TestNormalizeOfflineURLsSplitsEmbeddedNewlines(t *testing.T) {
	got := normalizeOfflineURLs([]string{
		"ed2k://|file|A.mkv|100|8dd8de383f11aaea9d818587c21665ea|/\r\n\ned2k://|file|B.mkv|200|11111111111111111111111111111111|/",
		"  ",
		"ed2k://|file|C.mkv|300|22222222222222222222222222222222|/\n",
	})
	if len(got) != 3 {
		t.Fatalf("normalizeOfflineURLs len=%d, want 3: %#v", len(got), got)
	}
	if got[0] != "ed2k://|file|A.mkv|100|8dd8de383f11aaea9d818587c21665ea|/" ||
		got[1] != "ed2k://|file|B.mkv|200|11111111111111111111111111111111|/" ||
		got[2] != "ed2k://|file|C.mkv|300|22222222222222222222222222222222|/" {
		t.Fatalf("unexpected normalized URLs: %#v", got)
	}
}
