package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestTransmissionSessionHandshakeSelectFilesAndResume(t *testing.T) {
	infoMulti := "d5:filesld6:lengthi500e4:pathl7:E01.mkveed6:lengthi600e4:pathl7:E02.mkveee4:name6:ShowS112:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoMulti + "e")
	meta, _ := vfsplugin.ParseTorrentMeta(rawTorrent)

	var mu sync.Mutex
	wanted := []bool{true, true}
	status := 0 // paused

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Transmission-Session-Id") != "tr-sid-1" {
			w.Header().Set("X-Transmission-Session-Id", "tr-sid-1")
			w.WriteHeader(http.StatusConflict)
			return
		}
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		switch req.Method {
		case "session-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"version":      "4.0.6",
					"download-dir": "/downloads",
				},
			})
		case "free-space":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":    "success",
				"arguments": map[string]any{"size-bytes": 555555},
			})
		case "torrent-add":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrent-added": map[string]any{
						"id":         1,
						"name":       "ShowS1",
						"hashString": meta.InfoHash,
					},
				},
			})
		case "torrent-get":
			mu.Lock()
			w0, w1, st := wanted[0], wanted[1], status
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{
							"id":          1,
							"hashString":  meta.InfoHash,
							"name":        "ShowS1",
							"status":      st,
							"percentDone": 0.25,
							"totalSize":   1100,
							"downloadDir": "/downloads",
							"files": []map[string]any{
								{"name": "ShowS1/E01.mkv", "length": 500, "bytesCompleted": 0},
								{"name": "ShowS1/E02.mkv", "length": 600, "bytesCompleted": 275},
							},
							"fileStats": []map[string]any{
								{"wanted": w0, "priority": 0},
								{"wanted": w1, "priority": 0},
							},
						},
					},
				},
			})
		case "torrent-set":
			mu.Lock()
			if rawUn, ok := req.Arguments["files-unwanted"].([]any); ok {
				for _, v := range rawUn {
					if int(v.(float64)) == 0 {
						wanted[0] = false
					}
				}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		case "torrent-start":
			mu.Lock()
			status = 4 // downloading
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		}
	}))
	defer srv.Close()

	plug := &trPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "tr-1",
		Name:    "TR Main",
		Type:    "transmission",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*trInstance)

	st, err := inst.GetDownloaderStatus(context.Background())
	if err != nil || !st.OK || st.Version != "4.0.6" || st.FreeSpaceBytes != 555555 {
		t.Fatalf("GetDownloaderStatus unexpected: %+v err=%v", st, err)
	}

	sub, err := inst.SubmitDownload(context.Background(), vfsplugin.DownloaderSubmitRequest{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(rawTorrent),
		Paused:     true,
	})
	if err != nil || sub.InfoHash != meta.InfoHash {
		t.Fatalf("SubmitDownload failed: %+v err=%v", sub, err)
	}

	sel, err := inst.SetFileSelection(context.Background(), vfsplugin.DownloaderSelectFilesRequest{
		InfoHash:        meta.InfoHash,
		SelectedIndices: []int{1},
	})
	if err != nil || !sel.Changed {
		t.Fatalf("SetFileSelection failed: %+v err=%v", sel, err)
	}

	if err := inst.ResumeTask(context.Background(), vfsplugin.DownloaderHashRequest{InfoHash: meta.InfoHash}); err != nil {
		t.Fatalf("ResumeTask failed: %v", err)
	}
	got, _ := inst.GetTorrent(context.Background(), vfsplugin.DownloaderGetRequest{InfoHash: meta.InfoHash, IncludeFiles: true})
	if got == nil || got.State != "downloading" || got.Files[0].Selected || !got.Files[1].Selected {
		t.Fatalf("unexpected torrent state after select+resume: %+v", got)
	}
}
