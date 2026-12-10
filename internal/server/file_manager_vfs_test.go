package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestFileManagerVFSEndpointsAndBridgeCopy(t *testing.T) {
	var mu sync.Mutex
	files := map[string][]byte{
		"/Movies/demo.mkv": []byte("video-data"),
	}
	dirs := map[string]bool{
		"/":       true,
		"/Movies": true,
	}

	openSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/fs/get":
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			p := "/" + strings.Trim(body.Path, "/")
			if p == "//" {
				p = "/"
			}
			mu.Lock()
			isDir := dirs[p]
			content, isFile := files[p]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if isDir {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{"name": filepath.Base(p), "is_dir": true},
				})
				return
			}
			if isFile {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{
						"name":    filepath.Base(p),
						"is_dir":  false,
						"size":    len(content),
						"raw_url": "/raw" + p,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "not found"})
		case "/api/fs/list":
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			p := "/" + strings.Trim(body.Path, "/")
			if body.Path == "/" || body.Path == "" {
				p = "/"
			}
			mu.Lock()
			content := make([]map[string]any, 0)
			for d := range dirs {
				if d != "/" && filepath.ToSlash(filepath.Dir(d)) == p {
					content = append(content, map[string]any{"name": filepath.Base(d), "is_dir": true})
				}
			}
			for f, data := range files {
				if filepath.ToSlash(filepath.Dir(f)) == p {
					content = append(content, map[string]any{"name": filepath.Base(f), "is_dir": false, "size": len(data)})
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"content": content},
			})
		case "/api/fs/mkdir":
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			dirs["/"+strings.Trim(body.Path, "/")] = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200})
		case "/api/fs/rename":
			var body struct {
				Path string `json:"path"`
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			oldPath := "/" + strings.Trim(body.Path, "/")
			newPath := filepath.ToSlash(filepath.Join(filepath.Dir(oldPath), body.Name))
			mu.Lock()
			if data, ok := files[oldPath]; ok {
				delete(files, oldPath)
				files[newPath] = data
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200})
		case "/api/fs/put":
			targetPath, _ := url.QueryUnescape(r.Header.Get("File-Path"))
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(r.Body)
			mu.Lock()
			files["/"+strings.Trim(targetPath, "/")] = buf.Bytes()
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200})
		default:
			if strings.HasPrefix(r.URL.Path, "/raw/") {
				p := strings.TrimPrefix(r.URL.Path, "/raw")
				mu.Lock()
				data, ok := files[p]
				mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write(data)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "unknown: " + r.URL.Path})
		}
	}))
	defer openSrv.Close()

	// Rewrite raw_url dynamically to point back to openSrv.URL in /api/fs/get? Wait:
	// ResolveStream on OpenList returns raw_url verbatim if full URL or passes back relative path.
	// Wrap server to return full URL for raw_url.
	wrapper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/fs/get" {
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			p := "/" + strings.Trim(body.Path, "/")
			if p == "//" {
				p = "/"
			}
			mu.Lock()
			isDir := dirs[p]
			content, isFile := files[p]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if isDir {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{"name": filepath.Base(p), "is_dir": true},
				})
				return
			}
			if isFile {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{
						"name":    filepath.Base(p),
						"is_dir":  false,
						"size":    len(content),
						"raw_url": openSrv.URL + "/raw" + p,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "not found"})
			return
		}
		openSrv.Config.Handler.ServeHTTP(w, r)
	}))
	defer wrapper.Close()

	localRoot := t.TempDir()
	localUploadSrc := filepath.Join(localRoot, "local.txt")
	if err := os.WriteFile(localUploadSrc, []byte("from-local"), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	cfg := &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "openlist-alist-main",
					Name:     "alist-main",
					Type:     "openlist",
					Category: "storage",
					Enabled:  true,
					BaseURL:  wrapper.URL,
					Token:    "tok",
				},
			},
		},
		FileManager: gcfg.FileManagerConfig{
			LocalRoots: []gcfg.FileManagerRoot{
				{Name: "本地测试", Path: localRoot},
			},
		},
	}

	prevCfgPath := configPath
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	raw, _ := yaml.Marshal(cfg)
	if err := os.WriteFile(cfgPath, raw, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	configPath = cfgPath
	defer func() { configPath = prevCfgPath }()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/files/roots", getFileManagerRoots)
	r.GET("/api/files/:source/list", listManagedFiles)
	r.POST("/api/files/:source/mkdir", makeManagedDir)
	r.POST("/api/files/:source/rename", renameManagedFile)
	r.POST("/api/files/bridge-copy", bridgeCopyManagedFiles)

	// 1. roots includes cloud_storages
	req := httptest.NewRequest(http.MethodGet, "/api/files/roots", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"storage:alist-main"`) {
		t.Fatalf("unexpected roots response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. list OpenList root via source=cloud
	req = httptest.NewRequest(http.MethodGet, "/api/files/cloud/list?driver_name=storage:alist-main&refresh=1", nil)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Movies"`) {
		t.Fatalf("unexpected list response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. rename /Movies/demo.mkv -> renamed.mkv
	body, _ := json.Marshal(map[string]any{
		"driver_name": "storage:alist-main",
		"ids":         []string{"/Movies/demo.mkv"},
		"name":        "renamed.mkv",
	})
	req = httptest.NewRequest(http.MethodPost, "/api/files/cloud/rename", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. bridge-copy cloud -> local
	body, _ = json.Marshal(map[string]any{
		"source":             "cloud",
		"target":             "local",
		"source_driver_name": "storage:alist-main",
		"target_root":        "本地测试",
		"source_items": []map[string]any{
			{"id": "/Movies/renamed.mkv", "name": "renamed.mkv", "path": "Movies/renamed.mkv", "is_dir": false},
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/api/files/bridge-copy", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bridge-copy cloud->local failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(localRoot, "renamed.mkv"))
	if err != nil || string(got) != "video-data" {
		t.Fatalf("downloaded file mismatch: %q err=%v", string(got), err)
	}

	// 5. bridge-copy local -> cloud
	body, _ = json.Marshal(map[string]any{
		"source":             "local",
		"target":             "cloud",
		"source_root":        "本地测试",
		"target_driver_name": "storage:alist-main",
		"paths":              []string{"local.txt"},
		"destination":        "Movies",
	})
	req = httptest.NewRequest(http.MethodPost, "/api/files/bridge-copy", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bridge-copy local->cloud failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	uploaded := string(files["/Movies/local.txt"])
	mu.Unlock()
	if uploaded != "from-local" {
		t.Fatalf("uploaded file mismatch: %q", uploaded)
	}
}
