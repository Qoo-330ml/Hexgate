package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestQBittorrentSubmitFileSelectResumeAndDelete(t *testing.T) {
	infoMulti := "d5:filesld6:lengthi500e4:pathl7:E01.mkveed6:lengthi600e4:pathl7:E02.mkveee4:name6:ShowS112:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoMulti + "e")
	meta, _ := vfsplugin.ParseTorrentMeta(rawTorrent)

	var mu sync.Mutex
	var exists bool
	var paused bool
	filePrios := map[int]int{0: 1, 1: 1}
	var deletedHashes []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "test-sid", Path: "/"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			if c, err := r.Cookie("SID"); err != nil || c.Value != "test-sid" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("v5.0.3"))
		case "/api/v2/app/preferences":
			_ = json.NewEncoder(w).Encode(map[string]any{"save_path": "/downloads", "dl_limit": 0, "up_limit": 5242880})
		case "/api/v2/sync/maindata":
			_ = json.NewEncoder(w).Encode(map[string]any{"server_state": map[string]any{"free_space_on_disk": 999999999}})
		case "/api/v2/torrents/add":
			_ = r.ParseMultipartForm(4 << 20)
			mu.Lock()
			exists = true
			paused = r.FormValue("paused") == "true" || r.FormValue("stopped") == "true"
			mu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			mu.Lock()
			ok := exists
			st := "downloading"
			if paused {
				st = "stoppedDL"
			}
			mu.Unlock()
			if !ok {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":         meta.InfoHash,
					"name":         "ShowS1",
					"state":        st,
					"progress":     0.1,
					"total_size":   1100,
					"downloaded":   110,
					"save_path":    "/downloads/tv",
					"content_path": "/downloads/tv/ShowS1",
					"category":     "hexgate",
					"tags":         "hexgate,sub-1",
				},
			})
		case "/api/v2/torrents/files":
			mu.Lock()
			p0, p1 := filePrios[0], filePrios[1]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"index": 0, "name": "ShowS1/E01.mkv", "size": 500, "progress": 0, "priority": p0},
				{"index": 1, "name": "ShowS1/E02.mkv", "size": 600, "progress": 0, "priority": p1},
			})
		case "/api/v2/torrents/filePrio":
			_ = r.ParseForm()
			prio := 0
			if r.FormValue("priority") != "0" {
				prio = 1
			}
			mu.Lock()
			for _, part := range strings.Split(r.FormValue("id"), "|") {
				if part == "0" {
					filePrios[0] = prio
				} else if part == "1" {
					filePrios[1] = prio
				}
			}
			mu.Unlock()
		case "/api/v2/torrents/start":
			mu.Lock()
			paused = false
			mu.Unlock()
		case "/api/v2/torrents/delete":
			_ = r.ParseForm()
			mu.Lock()
			deletedHashes = strings.Split(r.FormValue("hashes"), "|")
			exists = false
			mu.Unlock()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &qbPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:       "qb-main",
		Name:     "qB Main",
		Type:     "qbittorrent",
		BaseURL:  srv.URL,
		Username: "admin",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*qbInstance)

	status, err := inst.GetDownloaderStatus(context.Background())
	if err != nil || !status.OK || status.Version != "v5.0.3" || status.FreeSpaceBytes != 999999999 {
		t.Fatalf("unexpected status: %+v err=%v", status, err)
	}

	subResp, err := inst.SubmitDownload(context.Background(), vfsplugin.DownloaderSubmitRequest{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(rawTorrent),
		SavePath:   "/downloads/tv",
		Category:   "hexgate",
		Tags:       []string{"hexgate", "sub-1"},
		Paused:     true,
	})
	if err != nil || subResp.InfoHash != meta.InfoHash || subResp.AlreadyExists {
		t.Fatalf("SubmitDownload unexpected: %+v err=%v", subResp, err)
	}

	// Idempotent duplicate submit must report AlreadyExists.
	dupResp, err := inst.SubmitDownload(context.Background(), vfsplugin.DownloaderSubmitRequest{
		Kind:       "torrent",
		PayloadB64: base64.StdEncoding.EncodeToString(rawTorrent),
	})
	if err != nil || !dupResp.AlreadyExists {
		t.Fatalf("expected AlreadyExists on duplicate submit: %+v err=%v", dupResp, err)
	}

	// Select only file 1 (E02.mkv) -> file 0 must become priority 0.
	selResp, err := inst.SetFileSelection(context.Background(), vfsplugin.DownloaderSelectFilesRequest{
		InfoHash:        meta.InfoHash,
		SelectedIndices: []int{1},
	})
	if err != nil || !selResp.Changed {
		t.Fatalf("SetFileSelection unexpected: %+v err=%v", selResp, err)
	}
	task, err := inst.GetTorrent(context.Background(), vfsplugin.DownloaderGetRequest{InfoHash: meta.InfoHash, IncludeFiles: true})
	if err != nil || task == nil || len(task.Files) != 2 || task.Files[0].Selected || !task.Files[1].Selected {
		t.Fatalf("unexpected file selection result: %+v err=%v", task, err)
	}

	if err := inst.ResumeTask(context.Background(), vfsplugin.DownloaderHashRequest{InfoHash: meta.InfoHash}); err != nil {
		t.Fatalf("ResumeTask failed: %v", err)
	}
	taskAfter, _ := inst.GetTorrent(context.Background(), vfsplugin.DownloaderGetRequest{InfoHash: meta.InfoHash})
	if taskAfter.State != "downloading" {
		t.Fatalf("expected downloading after resume, got %s", taskAfter.State)
	}

	delResp, err := inst.DeleteTasks(context.Background(), vfsplugin.DownloaderDeleteRequest{Hashes: []string{meta.InfoHash}, DeleteFiles: true})
	if err != nil || delResp.Deleted != 1 || len(deletedHashes) != 1 {
		t.Fatalf("DeleteTasks failed: %+v err=%v", delResp, err)
	}
}

func TestQBittorrentManagementActionsAndTrackers(t *testing.T) {
	var mu sync.Mutex
	var paused bool
	var category = "old"
	var createdCategory string
	var tags = []string{"hexgate"}
	var dlLimit int64
	var upLimit int64
	var reannounced bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			mu.Lock()
			st := "downloading"
			if paused {
				st = "stoppedDL"
			}
			cat := category
			tg := strings.Join(tags, ", ")
			dl := dlLimit
			up := upLimit
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"name":       "Movie.2160p",
					"state":      st,
					"progress":   0.5,
					"total_size": 2000,
					"downloaded": 1000,
					"uploaded":   500,
					"eta":        120,
					"num_seeds":  12,
					"num_leechs": 3,
					"tracker":    "https://tracker.example.org/announce",
					"dl_limit":   dl,
					"up_limit":   up,
					"category":   cat,
					"tags":       tg,
				},
			})
		case "/api/v2/torrents/trackers":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"url": "https://tracker.example.org/announce", "status": 2, "num_peers": 15, "num_seeds": 12, "num_leeches": 3, "msg": "ok"},
			})
		case "/api/v2/torrents/stop":
			mu.Lock()
			paused = true
			mu.Unlock()
		case "/api/v2/torrents/start":
			mu.Lock()
			paused = false
			mu.Unlock()
		case "/api/v2/torrents/reannounce":
			mu.Lock()
			reannounced = true
			mu.Unlock()
		case "/api/v2/torrents/setCategory":
			mu.Lock()
			want := r.FormValue("category")
			if want == "brand-new" && createdCategory != "brand-new" {
				mu.Unlock()
				w.WriteHeader(http.StatusConflict)
				return
			}
			category = want
			mu.Unlock()
		case "/api/v2/torrents/createCategory":
			mu.Lock()
			createdCategory = r.FormValue("category")
			mu.Unlock()
		case "/api/v2/torrents/addTags":
			mu.Lock()
			for _, p := range strings.Split(r.FormValue("tags"), ",") {
				if p != "" {
					tags = append(tags, p)
				}
			}
			mu.Unlock()
		case "/api/v2/torrents/removeTags":
			mu.Lock()
			rm := map[string]bool{}
			for _, p := range strings.Split(r.FormValue("tags"), ",") {
				rm[p] = true
			}
			var next []string
			for _, cur := range tags {
				if !rm[cur] {
					next = append(next, cur)
				}
			}
			tags = next
			mu.Unlock()
		case "/api/v2/torrents/setDownloadLimit":
			mu.Lock()
			dlLimit = 1048576
			mu.Unlock()
		case "/api/v2/torrents/setUploadLimit":
			mu.Lock()
			upLimit = 524288
			mu.Unlock()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &qbPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "qb-mgmt",
		Name:    "qB Mgmt",
		Type:    "qbittorrent",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*qbInstance)
	hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	if err := inst.PauseTasks(context.Background(), vfsplugin.DownloaderHashesRequest{Hashes: []string{hash}}); err != nil {
		t.Fatalf("PauseTasks: %v", err)
	}
	if err := inst.SetCategory(context.Background(), vfsplugin.DownloaderSetCategoryRequest{Hashes: []string{hash}, Category: "brand-new"}); err != nil {
		t.Fatalf("SetCategory: %v", err)
	}
	if err := inst.UpdateTags(context.Background(), vfsplugin.DownloaderTagsRequest{Hashes: []string{hash}, Tags: []string{"4k", "keep"}, Mode: "set"}); err != nil {
		t.Fatalf("UpdateTags: %v", err)
	}
	dl, up := int64(1048576), int64(524288)
	if err := inst.SetTaskLimits(context.Background(), vfsplugin.DownloaderTaskLimitsRequest{Hashes: []string{hash}, DownloadBPS: &dl, UploadBPS: &up}); err != nil {
		t.Fatalf("SetTaskLimits: %v", err)
	}
	if err := inst.ReannounceTasks(context.Background(), vfsplugin.DownloaderHashesRequest{Hashes: []string{hash}}); err != nil {
		t.Fatalf("ReannounceTasks: %v", err)
	}
	got, err := inst.GetTorrent(context.Background(), vfsplugin.DownloaderGetRequest{InfoHash: hash, IncludeTrackers: true})
	if err != nil || got == nil {
		t.Fatalf("GetTorrent: %+v err=%v", got, err)
	}
	if got.State != "paused" || got.Category != "brand-new" || len(got.Tags) != 2 || got.DownloadLimit != 1048576 || got.UploadLimit != 524288 || len(got.Trackers) != 1 || got.Trackers[0].Status != "working" || !reannounced {
		t.Fatalf("unexpected task after management ops: %+v reannounced=%v", got, reannounced)
	}
}

func TestQBittorrentAdvancedFeatures(t *testing.T) {
	var mu sync.Mutex
	forceStart := false
	seqDL := false
	flPrio := false
	superSeed := false
	autoTMM := false
	queueMoved := ""
	ratioLimit := -2.0
	seedMin := int64(-2)
	trackers := []string{"https://old.pt.example/announce?passkey=abc"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			mu.Lock()
			fs, sq, fl, ss, tm, rl, sm := forceStart, seqDL, flPrio, superSeed, autoTMM, ratioLimit, seedMin
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":               "cccccccccccccccccccccccccccccccccccccccc",
					"name":               "Advanced.Pack",
					"state":              "downloading",
					"progress":           0.3,
					"total_size":         5000,
					"priority":           2,
					"force_start":        fs,
					"seq_dl":             sq,
					"f_l_piece_prio":     fl,
					"super_seeding":      ss,
					"auto_tmm":           tm,
					"ratio_limit":        rl,
					"seeding_time_limit": sm,
				},
			})
		case "/api/v2/sync/torrentPeers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"peers": map[string]any{
					"1.2.3.4:51413": map[string]any{
						"ip":           "1.2.3.4",
						"port":         51413,
						"client":       "qBittorrent 5.0.1",
						"country":      "Japan",
						"country_code": "jp",
						"progress":     0.9,
						"dl_speed":     4096,
						"up_speed":     1024,
						"flags":        "D H E",
						"connection":   "uTP",
					},
				},
			})
		case "/api/v2/torrents/trackers":
			mu.Lock()
			list := make([]map[string]any, 0, len(trackers))
			for _, u := range trackers {
				list = append(list, map[string]any{"url": u, "status": 2, "num_seeds": 10})
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(list)
		case "/api/v2/torrents/setForceStart":
			mu.Lock()
			forceStart = r.FormValue("value") == "true"
			mu.Unlock()
		case "/api/v2/torrents/setSuperSeeding":
			mu.Lock()
			superSeed = r.FormValue("value") == "true"
			mu.Unlock()
		case "/api/v2/torrents/setAutoManagement":
			mu.Lock()
			autoTMM = r.FormValue("enable") == "true"
			mu.Unlock()
		case "/api/v2/torrents/toggleSequentialDownload":
			mu.Lock()
			seqDL = !seqDL
			mu.Unlock()
		case "/api/v2/torrents/toggleFirstLastPiecePrio":
			mu.Lock()
			flPrio = !flPrio
			mu.Unlock()
		case "/api/v2/torrents/topPrio":
			mu.Lock()
			queueMoved = "top"
			mu.Unlock()
		case "/api/v2/torrents/setShareLimits":
			mu.Lock()
			ratioLimit = 2.5
			seedMin = 1440
			mu.Unlock()
		case "/api/v2/torrents/addTrackers":
			mu.Lock()
			trackers = append(trackers, strings.Split(r.FormValue("urls"), "\n")...)
			mu.Unlock()
		case "/api/v2/torrents/editTracker":
			mu.Lock()
			orig, next := r.FormValue("origUrl"), r.FormValue("newUrl")
			for i, u := range trackers {
				if u == orig {
					trackers[i] = next
				}
			}
			mu.Unlock()
		case "/api/v2/torrents/removeTrackers":
			mu.Lock()
			rm := r.FormValue("urls")
			var kept []string
			for _, u := range trackers {
				if u != rm {
					kept = append(kept, u)
				}
			}
			trackers = kept
			mu.Unlock()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &qbPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "qb-adv",
		Name:    "qB Adv",
		Type:    "qbittorrent",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*qbInstance)
	hash := "cccccccccccccccccccccccccccccccccccccccc"

	tr := true
	if err := inst.SetTaskOptions(context.Background(), vfsplugin.DownloaderTaskOptionsRequest{
		Hashes:             []string{hash},
		ForceStart:         &tr,
		SequentialDownload: &tr,
		FirstLastPiecePrio: &tr,
		SuperSeeding:       &tr,
		AutoTMM:            &tr,
	}); err != nil {
		t.Fatalf("SetTaskOptions: %v", err)
	}
	if err := inst.SetQueuePosition(context.Background(), vfsplugin.DownloaderQueueRequest{Hashes: []string{hash}, Action: "top"}); err != nil {
		t.Fatalf("SetQueuePosition: %v", err)
	}
	rl, sm := 2.5, int64(1440)
	if err := inst.SetShareLimits(context.Background(), vfsplugin.DownloaderShareLimitsRequest{Hashes: []string{hash}, RatioLimit: &rl, SeedingTimeLimitMin: &sm}); err != nil {
		t.Fatalf("SetShareLimits: %v", err)
	}
	if err := inst.ManageTrackers(context.Background(), vfsplugin.DownloaderTrackersRequest{
		InfoHash: hash, Action: "add", URLs: []string{"https://extra.pt.example/announce"},
	}); err != nil {
		t.Fatalf("ManageTrackers add: %v", err)
	}
	rep, err := inst.ReplaceTrackers(context.Background(), vfsplugin.DownloaderReplaceTrackerRequest{
		Find: "old.pt.example", Replace: "new.pt.example",
	})
	if err != nil || rep.MatchedTasks != 1 || rep.UpdatedTracks != 1 {
		t.Fatalf("ReplaceTrackers: %+v err=%v", rep, err)
	}
	if err := inst.ManageTrackers(context.Background(), vfsplugin.DownloaderTrackersRequest{
		InfoHash: hash, Action: "remove", URLs: []string{"https://extra.pt.example/announce"},
	}); err != nil {
		t.Fatalf("ManageTrackers remove: %v", err)
	}

	got, err := inst.GetTorrent(context.Background(), vfsplugin.DownloaderGetRequest{
		InfoHash: hash, IncludeTrackers: true, IncludePeers: true,
	})
	if err != nil || got == nil {
		t.Fatalf("GetTorrent: %+v err=%v", got, err)
	}
	if !got.ForceStart || !got.SequentialDownload || !got.FirstLastPiecePrio || !got.SuperSeeding || !got.AutoTMM || queueMoved != "top" {
		t.Fatalf("unexpected task options: %+v queue=%s", got, queueMoved)
	}
	if got.RatioLimit == nil || *got.RatioLimit != 2.5 || got.SeedingTimeLimitMin == nil || *got.SeedingTimeLimitMin != 1440 {
		t.Fatalf("unexpected share limits: %+v", got)
	}
	if len(got.Peers) != 1 || got.Peers[0].CountryCode != "JP" || got.Peers[0].DownloadSpeed != 4096 {
		t.Fatalf("unexpected peers: %+v", got.Peers)
	}
	if len(got.Trackers) != 1 || got.Trackers[0].URL != "https://new.pt.example/announce?passkey=abc" {
		t.Fatalf("unexpected trackers: %+v", got.Trackers)
	}
}
