package pluginhost

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestDownloaderPluginUDSLifecycleAndOperations(t *testing.T) {
	infoSingle := "d6:lengthi1048576e4:name9:movie.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoSingle + "e")
	meta, _ := vfsplugin.ParseTorrentMeta(rawTorrent)

	var added bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v5.0.0"))
		case "/api/v2/app/preferences":
			_ = json.NewEncoder(w).Encode(map[string]any{"save_path": "/downloads"})
		case "/api/v2/sync/maindata":
			_ = json.NewEncoder(w).Encode(map[string]any{"server_state": map[string]any{"free_space_on_disk": 123456789}})
		case "/api/v2/torrents/add":
			added = true
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			if !added {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"hash": meta.InfoHash, "name": "movie.mkv", "state": "downloading", "progress": 0.5, "total_size": 1048576, "downloaded": 524288, "save_path": "/downloads"},
			})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	runDir, err := os.MkdirTemp("/tmp", "hg-dl-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })

	mgr := NewManager(Options{
		RunDir:      runDir,
		StateDir:    filepath.Join(runDir, "state"),
		SocketsFile: filepath.Join(runDir, "sockets.json"),
	})
	t.Cleanup(mgr.StopAll)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := vfsplugin.InstanceConfig{
		ID:      "qb-e2e",
		Name:    "qB E2E",
		Type:    "qbittorrent",
		Enabled: true,
		BaseURL: srv.URL,
	}
	if _, manifest, err := mgr.TestEphemeralInstance(ctx, cfg); err != nil {
		t.Fatalf("TestEphemeralInstance failed: %v", err)
	} else if manifest.NormalizedCategory() != vfsplugin.CategoryDownloader {
		t.Fatalf("expected downloader category, got %q", manifest.NormalizedCategory())
	}

	dl, err := mgr.AcquireDownloaderClient(cfg, HostPolicy{APIQPS: 10, MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("AcquireDownloaderClient: %v", err)
	}
	st, err := dl.GetStatus(ctx)
	if err != nil || !st.OK || st.Version != "v5.0.0" {
		t.Fatalf("GetStatus unexpected: %+v err=%v", st, err)
	}
	sub, err := dl.Submit(ctx, vfsplugin.DownloaderSubmitRequest{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(rawTorrent),
	})
	if err != nil || sub.InfoHash != meta.InfoHash {
		t.Fatalf("Submit failed: %+v err=%v", sub, err)
	}
	task, err := dl.GetTorrent(ctx, vfsplugin.DownloaderGetRequest{InfoHash: meta.InfoHash})
	if err != nil || task == nil || task.DownloadedBytes != 524288 {
		t.Fatalf("GetTorrent unexpected: %+v err=%v", task, err)
	}
}
