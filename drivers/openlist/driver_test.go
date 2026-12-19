package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestOpenListDriverLoginResolveAndUDSPlugin(t *testing.T) {
	loginCount := 0
	var movePayload map[string]any
	var uploaded []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/login":
			loginCount++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"token": "jwt-tok-1"},
			})
		case "/api/fs/list":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if r.Header.Get("Authorization") != "jwt-tok-1" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "unauthorized"})
				return
			}
			switch body["path"] {
			case "/Cloud":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{
						"content": []map[string]any{
							{"name": "Shows", "is_dir": true},
						},
					},
				})
			case "/Cloud/Shows":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{
						"content": []map[string]any{
							{"name": "S01E01.mkv", "size": 2048, "is_dir": false},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "message": "unexpected path"})
			}
		case "/api/fs/get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"name":    "S01E01.mkv",
					"size":    2048,
					"is_dir":  false,
					"raw_url": "https://cdn.quark.example/file/123",
					"header": map[string]string{
						"User-Agent": "QuarkPlayer/1.0",
						"Referer":    "https://pan.quark.cn/",
					},
				},
			})
		case "/api/fs/move":
			_ = json.NewDecoder(r.Body).Decode(&movePayload)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success"})
		case "/api/fs/put":
			uploaded, _ = io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "not found"})
		}
	}))
	defer srv.Close()

	sock := filepath.Join("/tmp", fmt.Sprintf("hg-ol-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	ln, udsSrv, err := vfsplugin.StartUDS(sock, openlistPlugin{})
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = udsSrv.Serve(ln) }()
	defer udsSrv.Close()

	client := vfsplugin.NewClient(sock)
	ctx := context.Background()
	if err := client.UpsertInstance(ctx, vfsplugin.InstanceConfig{
		ID:       "ol-1",
		Name:     "quark-openlist",
		Type:     "openlist",
		Enabled:  true,
		BaseURL:  srv.URL,
		RootPath: "/Cloud",
		Username: "admin",
		Password: "pwd",
	}); err != nil {
		t.Fatalf("UpsertInstance error: %v", err)
	}

	tree, err := client.ExportTreeEntries(ctx, "ol-1", "0", "/", 5*time.Second)
	if err != nil {
		t.Fatalf("ExportTreeEntries error: %v", err)
	}
	if len(tree) != 2 || tree[0].Path != "/Shows" || tree[1].Path != "/Shows/S01E01.mkv" {
		t.Fatalf("unexpected tree: %+v", tree)
	}
	if loginCount != 1 {
		t.Fatalf("expected 1 cached login call, got %d", loginCount)
	}

	if err := client.Move(ctx, "ol-1", "/Archive", "/Shows/S01E01.mkv"); err != nil {
		t.Fatalf("Move error: %v", err)
	}
	if movePayload["src_dir"] != "/Cloud/Shows" || movePayload["dst_dir"] != "/Cloud/Archive" {
		t.Fatalf("unexpected move payload: %+v", movePayload)
	}

	if err := client.UploadStream(ctx, "ol-1", "/Shows", "sub.srt", 8, bytes.NewReader([]byte("sub-data"))); err != nil {
		t.Fatalf("UploadStream error: %v", err)
	}
	if string(uploaded) != "sub-data" {
		t.Fatalf("unexpected uploaded content: %q", string(uploaded))
	}

	res, err := client.ResolveStream(ctx, "ol-1", "/Shows/S01E01.mkv", "Emby/4.8")
	if err != nil {
		t.Fatalf("ResolveStream error: %v", err)
	}
	if res.URL != "https://cdn.quark.example/file/123" {
		t.Fatalf("unexpected raw_url: %q", res.URL)
	}
	// Non-UA header (Referer) triggers safe proxy mode automatically so Referer is preserved for upstream CDN.
	if res.Mode != vfsplugin.StreamModeProxy {
		t.Fatalf("expected StreamModeProxy when custom Referer header required, got %s", res.Mode)
	}
	if res.CacheTTLSec <= 0 {
		t.Fatalf("expected positive CacheTTLSec for OpenList stream resolution, got %d", res.CacheTTLSec)
	}
}

func TestOpenListHeaderStringAndUpstreamUAProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["path"] {
		case "/plain.mkv":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"name":    "plain.mkv",
					"size":    100,
					"is_dir":  false,
					"raw_url": "https://cdn.example/plain.mkv",
					"header":  "",
				},
			})
		case "/readme-dir":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"name":   "readme-dir",
					"is_dir": true,
					"header": "# Directory Readme",
				},
			})
		case "/ua-only.mkv":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"name":    "ua-only.mkv",
					"size":    200,
					"is_dir":  false,
					"raw_url": "https://cdn.example/ua-only.mkv",
					"header": map[string]string{
						"User-Agent": "SpecialCDN/2.0",
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "not found"})
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{
		Name:    "ol-test",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("NewDriver error: %v", err)
	}
	ctx := context.Background()

	res, err := drv.ResolveStream(ctx, "/plain.mkv", "Emby/4.8")
	if err != nil {
		t.Fatalf("ResolveStream with empty string header failed: %v", err)
	}
	if res.Mode != vfsplugin.StreamModeRedirect {
		t.Fatalf("expected redirect mode for string header, got %s", res.Mode)
	}

	dirEntry, err := drv.StatByPath(ctx, "/readme-dir")
	if err != nil || !dirEntry.IsDir {
		t.Fatalf("StatByPath with markdown string header failed: %v %+v", err, dirEntry)
	}

	uaRes, err := drv.ResolveStream(ctx, "/ua-only.mkv", "Emby/4.8")
	if err != nil {
		t.Fatalf("ResolveStream with upstream UA failed: %v", err)
	}
	if uaRes.Mode != vfsplugin.StreamModeProxy {
		t.Fatalf("expected StreamModeProxy when upstream sets custom User-Agent, got %s", uaRes.Mode)
	}
	if uaRes.Header.Get("User-Agent") != "SpecialCDN/2.0" {
		t.Fatalf("unexpected UA: %q", uaRes.Header.Get("User-Agent"))
	}

	if err := drv.UploadStream(ctx, "/", "../escape.txt", 1, bytes.NewReader([]byte("x"))); err == nil {
		t.Fatalf("expected error for traversal upload filename")
	}
}
