package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

func TestGetPlaybackDirectCacheEnrichesFromDBAndSearchesDisplayName(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dbPath := filepath.Join(t.TempDir(), "direct_cache_test.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.OrganizerRecord{},
		&database.File{},
		&database.RemoteFileCache{},
		&database.PathPickCode{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	now := time.Now()
	// 1. 整理记录：有 TMDB 片名与目标文件名
	if err := db.Create(&database.OrganizerRecord{
		PickCode:     "pc_org",
		TMDBTitle:    "三体",
		Season:       1,
		Episode:      2,
		TargetName:   "Three.Body.S01E02.2160p.mkv",
		OriginalName: "raw.mkv",
		UpdatedAt:    now,
	}).Error; err != nil {
		t.Fatalf("seed organizer_records: %v", err)
	}
	// 2. files 表：只有文件名
	if err := db.Create(&database.File{
		ID:       "fid_1",
		Name:     "沙丘2.2024.2160p.HDR.mkv",
		Path:     "/Movies/沙丘2/沙丘2.2024.2160p.HDR.mkv",
		PickCode: "pc_file",
	}).Error; err != nil {
		t.Fatalf("seed files: %v", err)
	}
	// 3. remote_file_cache 表
	if err := db.Create(&database.RemoteFileCache{
		DriverName: "115",
		ParentPath: "/Anime",
		Path:       "/Anime/葬送的芙莉莲.S01E01.mkv",
		Name:       "葬送的芙莉莲.S01E01.mkv",
		PickCode:   "pc_rfc",
	}).Error; err != nil {
		t.Fatalf("seed remote_file_cache: %v", err)
	}
	// 4. path_pickcode 表
	if err := db.Create(&database.PathPickCode{
		Path:     "/Doc/行星地球.E01.4K.mkv",
		PickCode: "pc_pp",
	}).Error; err != nil {
		t.Fatalf("seed path_pickcode: %v", err)
	}

	prevStore := store
	store = &database.Store{DB: db}
	defer func() { store = prevStore }()

	mock302 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/direct-cache" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(redir302DirectCacheResp{
			Count: 5,
			Items: []directCacheItemView{
				{
					Key:             "__pickcode:pc_org|ua=SenPlayer/6.4.3",
					Source:          "pickcode:pc_org",
					PickCode:        "pc_org",
					AccountName:     "Qoo",
					DriverType:      "cookie",
					CreatedAt:       now,
					ExpiresAt:       now.Add(time.Hour),
					TTLRemainingSec: 3600,
				},
				{
					Key:             "__pickcode:pc_file|ua=SenPlayer/6.4.3",
					Source:          "pickcode:pc_file",
					PickCode:        "pc_file",
					AccountName:     "Qoo",
					DriverType:      "cookie",
					CreatedAt:       now.Add(-time.Second),
					ExpiresAt:       now.Add(time.Hour),
					TTLRemainingSec: 3600,
				},
				{
					Key:             "__pickcode:pc_rfc|ua=SenPlayer/6.4.3",
					Source:          "pickcode:pc_rfc",
					PickCode:        "pc_rfc",
					AccountName:     "Qoo",
					DriverType:      "cookie",
					CreatedAt:       now.Add(-2 * time.Second),
					ExpiresAt:       now.Add(time.Hour),
					TTLRemainingSec: 3600,
				},
				{
					Key:             "__pickcode:pc_pp|ua=SenPlayer/6.4.3",
					Source:          "pickcode:pc_pp",
					PickCode:        "pc_pp",
					AccountName:     "Qoo",
					DriverType:      "cookie",
					CreatedAt:       now.Add(-3 * time.Second),
					ExpiresAt:       now.Add(time.Hour),
					TTLRemainingSec: 3600,
				},
				{
					Key:             "__pickcode:pc_emby|ua=SenPlayer/6.4.3",
					DisplayName:     "Emby 实时片名",
					FileName:        "emby.live.mkv",
					Source:          "pickcode:pc_emby",
					PickCode:        "pc_emby",
					AccountName:     "Qoo",
					DriverType:      "cookie",
					CreatedAt:       now.Add(-4 * time.Second),
					ExpiresAt:       now.Add(time.Hour),
					TTLRemainingSec: 3600,
				},
			},
			CacheTTL: 300,
		})
	}))
	defer mock302.Close()

	restore := setRedir302AdminEndpointsForTest([]string{mock302.URL})
	defer restore()

	r := gin.New()
	r.GET("/api/playback/direct-cache", getPlaybackDirectCacheHandler)

	// 全量查询：校验每条补全结果
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/playback/direct-cache", nil)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Count int                   `json:"count"`
		Items []directCacheItemView `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Count != 5 {
		t.Fatalf("count = %d, want 5", resp.Count)
	}
	byPC := make(map[string]directCacheItemView, len(resp.Items))
	for _, it := range resp.Items {
		byPC[it.PickCode] = it
	}

	if got := byPC["pc_org"]; got.DisplayName != "三体 S01E02" || got.FileName != "Three.Body.S01E02.2160p.mkv" {
		t.Fatalf("pc_org = %+v", got)
	}
	if got := byPC["pc_file"]; got.FileName != "沙丘2.2024.2160p.HDR.mkv" {
		t.Fatalf("pc_file = %+v", got)
	}
	if got := byPC["pc_rfc"]; got.FileName != "葬送的芙莉莲.S01E01.mkv" {
		t.Fatalf("pc_rfc = %+v", got)
	}
	if got := byPC["pc_pp"]; got.FileName != "行星地球.E01.4K.mkv" {
		t.Fatalf("pc_pp = %+v", got)
	}
	if got := byPC["pc_emby"]; got.DisplayName != "Emby 实时片名" || got.FileName != "emby.live.mkv" {
		t.Fatalf("pc_emby = %+v", got)
	}

	// 按数据库补全后的中文片名搜索
	recSearch := httptest.NewRecorder()
	reqSearch := httptest.NewRequest(http.MethodGet, "/api/playback/direct-cache?q=%E4%B8%89%E4%BD%93", nil)
	r.ServeHTTP(recSearch, reqSearch)
	if recSearch.Code != http.StatusOK {
		t.Fatalf("search status = %d", recSearch.Code)
	}
	var searchResp struct {
		Count int                   `json:"count"`
		Items []directCacheItemView `json:"items"`
	}
	if err := json.Unmarshal(recSearch.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("unmarshal search: %v", err)
	}
	if searchResp.Count != 1 || searchResp.Items[0].PickCode != "pc_org" {
		t.Fatalf("searchResp = %+v, want single match pc_org", searchResp)
	}
}
