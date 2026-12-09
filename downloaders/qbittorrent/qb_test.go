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
