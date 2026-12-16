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

func TestTransmissionManagementActionsAndTrackers(t *testing.T) {
	var mu sync.Mutex
	status := 4
	labels := []string{"old"}
	dlLimited := false
	dlLimitKB := int64(0)
	reannounced := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Transmission-Session-Id") != "tr-sid-2" {
			w.Header().Set("X-Transmission-Session-Id", "tr-sid-2")
			w.WriteHeader(http.StatusConflict)
			return
		}
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "torrent-stop":
			mu.Lock()
			status = 0
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		case "torrent-reannounce":
			mu.Lock()
			reannounced = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		case "torrent-set":
			mu.Lock()
			if rawLabels, ok := req.Arguments["labels"].([]any); ok {
				next := make([]string, 0, len(rawLabels))
				for _, item := range rawLabels {
					next = append(next, item.(string))
				}
				labels = next
			}
			if v, ok := req.Arguments["downloadLimited"].(bool); ok {
				dlLimited = v
			}
			if v, ok := req.Arguments["downloadLimit"].(float64); ok {
				dlLimitKB = int64(v)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		case "torrent-get":
			mu.Lock()
			st, lb, lim, limKB := status, append([]string(nil), labels...), dlLimited, dlLimitKB
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{
							"id":              1,
							"hashString":      "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
							"name":            "Anime.Pack",
							"status":          st,
							"percentDone":     0.5,
							"totalSize":       1000,
							"downloadedEver":  500,
							"uploadedEver":    250,
							"downloadDir":     "/downloads",
							"downloadLimited": lim,
							"downloadLimit":   limKB,
							"labels":          lb,
							"trackers":        []map[string]any{{"announce": "https://pt.example.org/announce"}},
							"trackerStats":    []map[string]any{{"announce": "https://pt.example.org/announce", "lastAnnounceSucceeded": true, "seederCount": 8, "leecherCount": 2, "lastAnnouncePeerCount": 10, "lastAnnounceResult": "Success"}},
						},
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		}
	}))
	defer srv.Close()

	plug := &trPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "tr-mgmt",
		Name:    "TR Mgmt",
		Type:    "transmission",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*trInstance)
	hash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	if err := inst.PauseTasks(context.Background(), vfsplugin.DownloaderHashesRequest{Hashes: []string{hash}}); err != nil {
		t.Fatalf("PauseTasks: %v", err)
	}
	if err := inst.UpdateTags(context.Background(), vfsplugin.DownloaderTagsRequest{Hashes: []string{hash}, Tags: []string{"hexgate"}, Mode: "add"}); err != nil {
		t.Fatalf("UpdateTags: %v", err)
	}
	dl := int64(2000000)
	if err := inst.SetTaskLimits(context.Background(), vfsplugin.DownloaderTaskLimitsRequest{Hashes: []string{hash}, DownloadBPS: &dl}); err != nil {
		t.Fatalf("SetTaskLimits: %v", err)
	}
	if err := inst.ReannounceTasks(context.Background(), vfsplugin.DownloaderHashesRequest{Hashes: []string{hash}}); err != nil {
		t.Fatalf("ReannounceTasks: %v", err)
	}
	got, err := inst.GetTorrent(context.Background(), vfsplugin.DownloaderGetRequest{InfoHash: hash, IncludeTrackers: true})
	if err != nil || got == nil {
		t.Fatalf("GetTorrent: %+v err=%v", got, err)
	}
	if got.State != "paused" || len(got.Tags) != 2 || got.DownloadLimit != 2000000 || len(got.Trackers) != 1 || got.Trackers[0].Status != "working" || !reannounced {
		t.Fatalf("unexpected TR task after management ops: %+v reannounced=%v", got, reannounced)
	}
}

func TestTransmissionAdvancedFeatures(t *testing.T) {
	var mu sync.Mutex
	seqDL := false
	startedNow := false
	queueMoved := ""
	seedRatioMode := 0
	seedRatioLimit := 0.0
	seedIdleMode := 0
	seedIdleLimit := int64(0)
	trackers := []map[string]any{
		{"id": 0, "announce": "https://old.tr.example/announce?key=1"},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Transmission-Session-Id") != "tr-sid-adv" {
			w.Header().Set("X-Transmission-Session-Id", "tr-sid-adv")
			w.WriteHeader(http.StatusConflict)
			return
		}
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "torrent-start-now":
			mu.Lock()
			startedNow = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		case "queue-move-top":
			mu.Lock()
			queueMoved = "top"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		case "torrent-set":
			mu.Lock()
			if v, ok := req.Arguments["sequentialDownload"].(bool); ok {
				seqDL = v
			}
			if v, ok := req.Arguments["seedRatioMode"].(float64); ok {
				seedRatioMode = int(v)
			}
			if v, ok := req.Arguments["seedRatioLimit"].(float64); ok {
				seedRatioLimit = v
			}
			if v, ok := req.Arguments["seedIdleMode"].(float64); ok {
				seedIdleMode = int(v)
			}
			if v, ok := req.Arguments["seedIdleLimit"].(float64); ok {
				seedIdleLimit = int64(v)
			}
			if adds, ok := req.Arguments["trackerAdd"].([]any); ok {
				for _, u := range adds {
					trackers = append(trackers, map[string]any{"id": len(trackers), "announce": u.(string)})
				}
			}
			if repl, ok := req.Arguments["trackerReplace"].([]any); ok {
				for i := 0; i+1 < len(repl); i += 2 {
					id := int(repl[i].(float64))
					nu := repl[i+1].(string)
					for _, tr := range trackers {
						if tr["id"].(int) == id {
							tr["announce"] = nu
						}
					}
				}
			}
			if rms, ok := req.Arguments["trackerRemove"].([]any); ok {
				rmSet := map[int]bool{}
				for _, x := range rms {
					rmSet[int(x.(float64))] = true
				}
				var kept []map[string]any
				for _, tr := range trackers {
					if !rmSet[tr["id"].(int)] {
						kept = append(kept, tr)
					}
				}
				trackers = kept
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		case "torrent-get":
			mu.Lock()
			sq, srm, srl, sim, sil := seqDL, seedRatioMode, seedRatioLimit, seedIdleMode, seedIdleLimit
			trs := append([]map[string]any(nil), trackers...)
			mu.Unlock()
			stats := make([]map[string]any, 0, len(trs))
			for _, tr := range trs {
				stats = append(stats, map[string]any{
					"announce": tr["announce"], "lastAnnounceSucceeded": true, "seederCount": 5,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{
							"id":                 1,
							"hashString":         "dddddddddddddddddddddddddddddddddddddddd",
							"name":               "TR.Adv",
							"status":             4,
							"percentDone":        0.4,
							"totalSize":          1000,
							"downloadDir":        "/downloads",
							"queuePosition":      1,
							"sequentialDownload": sq,
							"seedRatioMode":      srm,
							"seedRatioLimit":     srl,
							"seedIdleMode":       sim,
							"seedIdleLimit":      sil,
							"trackers":           trs,
							"trackerStats":       stats,
							"peers": []map[string]any{
								{
									"address":      "5.6.7.8",
									"port":         51413,
									"clientName":   "Transmission 4.0.5",
									"progress":     0.75,
									"rateToClient": 8192,
									"rateToPeer":   2048,
									"flagStr":      "D E",
									"isUTP":        true,
									"isEncrypted":  true,
								},
							},
						},
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		}
	}))
	defer srv.Close()

	plug := &trPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "tr-adv",
		Name:    "TR Adv",
		Type:    "transmission",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*trInstance)
	hash := "dddddddddddddddddddddddddddddddddddddddd"

	trBool := true
	if err := inst.SetTaskOptions(context.Background(), vfsplugin.DownloaderTaskOptionsRequest{
		Hashes:             []string{hash},
		ForceStart:         &trBool,
		SequentialDownload: &trBool,
	}); err != nil {
		t.Fatalf("SetTaskOptions: %v", err)
	}
	if err := inst.SetQueuePosition(context.Background(), vfsplugin.DownloaderQueueRequest{Hashes: []string{hash}, Action: "top"}); err != nil {
		t.Fatalf("SetQueuePosition: %v", err)
	}
	rl, sm := 3.0, int64(720)
	if err := inst.SetShareLimits(context.Background(), vfsplugin.DownloaderShareLimitsRequest{Hashes: []string{hash}, RatioLimit: &rl, SeedingTimeLimitMin: &sm}); err != nil {
		t.Fatalf("SetShareLimits: %v", err)
	}
	if err := inst.ManageTrackers(context.Background(), vfsplugin.DownloaderTrackersRequest{
		InfoHash: hash, Action: "add", URLs: []string{"https://extra.tr.example/announce"},
	}); err != nil {
		t.Fatalf("ManageTrackers add: %v", err)
	}
	rep, err := inst.ReplaceTrackers(context.Background(), vfsplugin.DownloaderReplaceTrackerRequest{
		Find: "old.tr.example", Replace: "new.tr.example",
	})
	if err != nil || rep.MatchedTasks != 1 || rep.UpdatedTracks != 1 {
		t.Fatalf("ReplaceTrackers: %+v err=%v", rep, err)
	}
	if err := inst.ManageTrackers(context.Background(), vfsplugin.DownloaderTrackersRequest{
		InfoHash: hash, Action: "remove", URLs: []string{"https://extra.tr.example/announce"},
	}); err != nil {
		t.Fatalf("ManageTrackers remove: %v", err)
	}
	got, err := inst.GetTorrent(context.Background(), vfsplugin.DownloaderGetRequest{
		InfoHash: hash, IncludeTrackers: true, IncludePeers: true,
	})
	if err != nil || got == nil {
		t.Fatalf("GetTorrent: %+v err=%v", got, err)
	}
	if !startedNow || !got.SequentialDownload || queueMoved != "top" || got.RatioLimit == nil || *got.RatioLimit != 3.0 || got.SeedingTimeLimitMin == nil || *got.SeedingTimeLimitMin != 720 {
		t.Fatalf("unexpected TR advanced state: %+v startedNow=%v queue=%s", got, startedNow, queueMoved)
	}
	if len(got.Peers) != 1 || got.Peers[0].IP != "5.6.7.8" || got.Peers[0].Connection != "uTP (Enc)" {
		t.Fatalf("unexpected TR peers: %+v", got.Peers)
	}
	if len(got.Trackers) != 1 || got.Trackers[0].URL != "https://new.tr.example/announce?key=1" {
		t.Fatalf("unexpected TR trackers: %+v", got.Trackers)
	}
}
