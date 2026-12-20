package hexpoolserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func registerTestNode(t *testing.T, baseURL, adminToken, name string) (nodeID, nodeToken string) {
	t.Helper()
	resp, data := doJSONReq(t, http.MethodPost, baseURL+"/hexpool/admin/api/invites", map[string]any{
		"note":     name,
		"max_uses": 1,
	}, map[string]string{"X-Admin-Token": adminToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create invite for %s failed: %d %s", name, resp.StatusCode, string(data))
	}
	var inv GatewayInviteCode
	if err := json.Unmarshal(data, &inv); err != nil {
		t.Fatalf("unmarshal invite: %v", err)
	}

	resp, data = doJSONReq(t, http.MethodPost, baseURL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
		InviteCode: inv.Code,
		NodeName:   name,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register node %s failed: %d %s", name, resp.StatusCode, string(data))
	}
	var reg hexpoolproto.RegisterNodeResponse
	if err := json.Unmarshal(data, &reg); err != nil {
		t.Fatalf("unmarshal register: %v", err)
	}
	return reg.NodeID, reg.NodeToken
}

func upsertNodeResources(t *testing.T, baseURL, nodeToken string, items []hexpoolproto.ResourceMetadata) {
	t.Helper()
	resp, data := doJSONReq(t, http.MethodPost, baseURL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: items,
	}, map[string]string{"Authorization": "Bearer " + nodeToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch-upsert failed: %d %s", resp.StatusCode, string(data))
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fn()
}

func TestAdminMediaWallAggregationAndDetail(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:     ":memory:",
		AdminToken: "wall-admin",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	nodeAID, nodeAToken := registerTestNode(t, ts.URL, "wall-admin", "NAS-Alpha")
	nodeBID, nodeBToken := registerTestNode(t, ts.URL, "wall-admin", "NAS-Beta")
	_, nodeCToken := registerTestNode(t, ts.URL, "wall-admin", "NAS-Gamma")

	// Bring NAS-Alpha online via WebSocket; keep NAS-Beta & NAS-Gamma offline.
	wsA := dialWS(t, ts.URL, nodeAToken)
	defer wsA.Close()
	if !waitForCondition(t, 2*time.Second, func() bool {
		return gw.hub.onlineNodeIDs()[nodeAID]
	}) {
		t.Fatalf("node A did not become online")
	}

	// Movie (tmdb_id=27205, Inception):
	// - SHA1 M1 (4K): held by Alpha (online) + Beta (offline)
	// - SHA1 M2 (1080p): held by Beta (offline) + Gamma (offline)
	shaM1 := strings.Repeat("A", 40)
	shaM2 := strings.Repeat("B", 40)

	// TV Show (tmdb_id=1396, Breaking Bad):
	// - S01E01 has TWO versions: T1 (4K, Alpha online + Beta offline) and T2 (1080p, Gamma offline)
	// - S01E02 has ONE version: T3 (1080p, Alpha online)
	// - S02E01 has ONE version with blank media_type (inferred as tv via season/episode): T4 (720p, Beta offline)
	// - Unknown S00E00 special/unparsed file on same TV show: T5 (1080p, Gamma offline)
	shaT1 := strings.Repeat("C", 40)
	shaT2 := strings.Repeat("D", 40)
	shaT3 := strings.Repeat("E", 40)
	shaT4 := strings.Repeat("F", 40)
	shaT5 := strings.Repeat("1", 40)

	// Unmatched resource (tmdb_id=0)
	shaU1 := strings.Repeat("9", 40)

	upsertNodeResources(t, ts.URL, nodeAToken, []hexpoolproto.ResourceMetadata{
		{
			SHA1:       shaM1,
			FileName:   "Inception.2010.2160p.REMUX.mkv",
			FileSize:   60_000_000_000,
			MediaType:  "movie",
			TMDBID:     27205,
			TMDBTitle:  "盗梦空间",
			TMDBYear:   2010,
			Quality:    "2160p",
			Source:     "REMUX",
			VideoCodec: "HEVC",
		},
		{
			SHA1:      shaT1,
			FileName:  "Breaking.Bad.S01E01.2160p.mkv",
			FileSize:  8_000_000_000,
			MediaType: "tv",
			TMDBID:    1396,
			TMDBTitle: "绝命毒师",
			TMDBYear:  2008,
			Season:    1,
			Episode:   1,
			Quality:   "4K",
		},
		{
			SHA1:      shaT3,
			FileName:  "Breaking.Bad.S01E02.1080p.mkv",
			FileSize:  3_000_000_000,
			MediaType: "tv",
			TMDBID:    1396,
			TMDBTitle: "绝命毒师",
			TMDBYear:  2008,
			Season:    1,
			Episode:   2,
			Quality:   "1080p",
		},
		{
			SHA1:     shaU1,
			FileName: "Unmatched.Home.Video.mkv",
			FileSize: 500_000_000,
			TMDBID:   0,
		},
	})

	upsertNodeResources(t, ts.URL, nodeBToken, []hexpoolproto.ResourceMetadata{
		{
			// Same SHA1 as M1 -> merges into same resource, adds Beta as 2nd holder
			SHA1:      shaM1,
			FileName:  "Inception.2010.2160p.REMUX.mkv",
			FileSize:  60_000_000_000,
			MediaType: "movie",
			TMDBID:    27205,
			TMDBTitle: "盗梦空间",
			TMDBYear:  2010,
			Quality:   "4K",
		},
		{
			// Second version of Inception
			SHA1:      shaM2,
			FileName:  "Inception.2010.1080p.BluRay.mkv",
			FileSize:  12_000_000_000,
			MediaType: "movie",
			TMDBID:    27205,
			TMDBTitle: "盗梦空间",
			TMDBYear:  2010,
			Quality:   "1080p",
		},
		{
			// Same SHA1 as T1 -> 2nd holder of S01E01 4K
			SHA1:      shaT1,
			FileName:  "Breaking.Bad.S01E01.2160p.mkv",
			FileSize:  8_000_000_000,
			MediaType: "tv",
			TMDBID:    1396,
			TMDBTitle: "绝命毒师",
			TMDBYear:  2008,
			Season:    1,
			Episode:   1,
			Quality:   "4K",
		},
		{
			// Blank media_type with season/episode should infer "tv" and aggregate into tmdb_id=1396
			SHA1:      shaT4,
			FileName:  "Breaking.Bad.S02E01.720p.mkv",
			FileSize:  1_500_000_000,
			MediaType: "",
			TMDBID:    1396,
			TMDBTitle: "绝命毒师",
			TMDBYear:  2008,
			Season:    2,
			Episode:   1,
			Quality:   "720p",
		},
	})

	upsertNodeResources(t, ts.URL, nodeCToken, []hexpoolproto.ResourceMetadata{
		{
			SHA1:      shaM2,
			FileName:  "Inception.2010.1080p.BluRay.mkv",
			FileSize:  12_000_000_000,
			MediaType: "movie",
			TMDBID:    27205,
			TMDBTitle: "盗梦空间",
			TMDBYear:  2010,
			Quality:   "1080p",
		},
		{
			SHA1:      shaT2,
			FileName:  "Breaking.Bad.S01E01.1080p.mkv",
			FileSize:  3_200_000_000,
			MediaType: "tv",
			TMDBID:    1396,
			TMDBTitle: "绝命毒师",
			TMDBYear:  2008,
			Season:    1,
			Episode:   1,
			Quality:   "1080p",
		},
		{
			SHA1:      shaT5,
			FileName:  "Breaking.Bad.Bonus.Feature.mkv",
			FileSize:  900_000_000,
			MediaType: "tv",
			TMDBID:    1396,
			TMDBTitle: "绝命毒师",
			TMDBYear:  2008,
			Season:    0,
			Episode:   0,
			Quality:   "1080p",
		},
	})

	adminHeaders := map[string]string{"X-Admin-Token": "wall-admin"}

	// 1. Overview should report total_titles=2 and unmatched_resources=1
	resp, data := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/overview", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overview failed: %d %s", resp.StatusCode, string(data))
	}
	var ov struct {
		TotalResources     int64 `json:"total_resources"`
		TotalTitles        int64 `json:"total_titles"`
		UnmatchedResources int64 `json:"unmatched_resources"`
		TMDBConfigured     bool  `json:"tmdb_configured"`
	}
	if err := json.Unmarshal(data, &ov); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	if ov.TotalResources != 8 || ov.TotalTitles != 2 || ov.UnmatchedResources != 1 || ov.TMDBConfigured {
		t.Fatalf("unexpected overview: %+v", ov)
	}

	// 2. Media wall list (all)
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?sort=size", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media-wall failed: %d %s", resp.StatusCode, string(data))
	}
	var wallResp struct {
		Items          []mediaWallCardView `json:"items"`
		Total          int64               `json:"total"`
		UnmatchedCount int64               `json:"unmatched_count"`
		TMDBConfigured bool                `json:"tmdb_configured"`
		PosterBaseURL  string              `json:"poster_base_url"`
	}
	if err := json.Unmarshal(data, &wallResp); err != nil {
		t.Fatalf("unmarshal media-wall: %v", err)
	}
	if wallResp.Total != 2 || len(wallResp.Items) != 2 || wallResp.UnmatchedCount != 1 {
		t.Fatalf("unexpected media-wall counts: total=%d len=%d unmatched=%d", wallResp.Total, len(wallResp.Items), wallResp.UnmatchedCount)
	}
	// Sorted by size DESC: Inception (72GB) > Breaking Bad (16.6GB)
	movieCard := wallResp.Items[0]
	tvCard := wallResp.Items[1]
	if movieCard.MediaType != "movie" || movieCard.TMDBID != 27205 {
		t.Fatalf("expected movie first by size, got %+v", movieCard)
	}
	if movieCard.FileCount != 2 || movieCard.TotalSize != 72_000_000_000 || movieCard.OnlineFiles != 1 || movieCard.OnlineHolders != 1 || movieCard.TotalHolders != 3 {
		t.Fatalf("unexpected movie card stats: %+v", movieCard)
	}
	if len(movieCard.Qualities) != 2 || movieCard.Qualities[0] != "4K" || movieCard.Qualities[1] != "1080P" {
		t.Fatalf("unexpected movie qualities: %+v", movieCard.Qualities)
	}

	if tvCard.MediaType != "tv" || tvCard.TMDBID != 1396 {
		t.Fatalf("expected tv second by size, got %+v", tvCard)
	}
	if tvCard.FileCount != 5 || tvCard.SeasonCount != 2 || tvCard.EpisodeCount != 3 || tvCard.OnlineFiles != 2 || tvCard.OnlineHolders != 1 || tvCard.TotalHolders != 3 {
		t.Fatalf("unexpected tv card stats: %+v", tvCard)
	}

	// 3. Sort by files DESC -> TV (5 files) before Movie (2 files)
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?sort=files", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media-wall sort=files failed: %d %s", resp.StatusCode, string(data))
	}
	_ = json.Unmarshal(data, &wallResp)
	if len(wallResp.Items) != 2 || wallResp.Items[0].TMDBID != 1396 {
		t.Fatalf("expected tv first when sorted by files, got %+v", wallResp.Items)
	}

	// 3b. Sort by year DESC -> Inception (2010) before Breaking Bad (2008)
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?sort=year", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media-wall sort=year failed: %d %s", resp.StatusCode, string(data))
	}
	_ = json.Unmarshal(data, &wallResp)
	if len(wallResp.Items) != 2 || wallResp.Items[0].TMDBID != 27205 {
		t.Fatalf("expected movie (2010) first when sorted by year, got %+v", wallResp.Items)
	}

	// 3c. Sort by holders DESC -> both have 3 distinct holders, tiebreaker COUNT(DISTINCT sha1) puts TV (5 files) first
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?sort=holders", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media-wall sort=holders failed: %d %s", resp.StatusCode, string(data))
	}
	_ = json.Unmarshal(data, &wallResp)
	if len(wallResp.Items) != 2 || wallResp.Items[0].TMDBID != 1396 {
		t.Fatalf("expected tv first on holders tiebreaker, got %+v", wallResp.Items)
	}

	// 4. Filter by media_type=movie & numeric TMDB ID search & online_only=true
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?media_type=movie&q=27205&online_only=true", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media-wall filter failed: %d %s", resp.StatusCode, string(data))
	}
	_ = json.Unmarshal(data, &wallResp)
	if wallResp.Total != 1 || len(wallResp.Items) != 1 || wallResp.Items[0].TMDBID != 27205 {
		t.Fatalf("expected only movie 27205, got %+v", wallResp.Items)
	}

	// 5. Unmatched filter on flat resources endpoint
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/resources?unmatched_only=true", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unmatched resources failed: %d %s", resp.StatusCode, string(data))
	}
	var resList struct {
		Items []struct {
			SHA1   string `json:"sha1"`
			TMDBID int    `json:"tmdb_id"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	_ = json.Unmarshal(data, &resList)
	if resList.Total != 1 || len(resList.Items) != 1 || resList.Items[0].SHA1 != shaU1 {
		t.Fatalf("unexpected unmatched resources: %+v", resList)
	}

	// 6. TV Detail endpoint: seasons -> episodes -> files -> holders
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall/tv/1396", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tv detail failed: %d %s", resp.StatusCode, string(data))
	}
	var tvDetail struct {
		Media   mediaWallCardView      `json:"media"`
		Files   []mediaWallFileView    `json:"files"`
		Seasons []mediaWallSeasonGroup `json:"seasons"`
	}
	if err := json.Unmarshal(data, &tvDetail); err != nil {
		t.Fatalf("unmarshal tv detail: %v", err)
	}
	// Seasons should be ordered: S1, S2, then unknown S0 at the end
	if len(tvDetail.Seasons) != 3 || tvDetail.Seasons[0].Season != 1 || tvDetail.Seasons[1].Season != 2 || tvDetail.Seasons[2].Season != 0 {
		t.Fatalf("unexpected season ordering: %+v", tvDetail.Seasons)
	}
	s1 := tvDetail.Seasons[0]
	if len(s1.Episodes) != 2 || s1.Episodes[0].Episode != 1 || s1.Episodes[1].Episode != 2 {
		t.Fatalf("unexpected S1 episodes: %+v", s1.Episodes)
	}
	ep1 := s1.Episodes[0]
	if ep1.FileCount != 2 || ep1.OnlineFiles != 1 || ep1.TotalHolders != 3 {
		t.Fatalf("unexpected S01E01 stats: %+v", ep1)
	}
	// S01E01 first file should be the online 4K one (shaT1) with online holder Alpha first, then offline Beta
	if ep1.Files[0].SHA1 != shaT1 || ep1.Files[0].OnlineHoldersCount != 1 || len(ep1.Files[0].Holders) != 2 {
		t.Fatalf("unexpected S01E01 first file: %+v", ep1.Files[0])
	}
	if ep1.Files[0].Holders[0].NodeID != nodeAID || !ep1.Files[0].Holders[0].Online || ep1.Files[0].Holders[1].NodeID != nodeBID || ep1.Files[0].Holders[1].Online {
		t.Fatalf("unexpected S01E01 holders ordering: %+v", ep1.Files[0].Holders)
	}

	// 7. Movie Detail endpoint & 404 check
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall/movie/27205", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("movie detail failed: %d %s", resp.StatusCode, string(data))
	}
	var movieDetail struct {
		Media mediaWallCardView   `json:"media"`
		Files []mediaWallFileView `json:"files"`
	}
	_ = json.Unmarshal(data, &movieDetail)
	if len(movieDetail.Files) != 2 || movieDetail.Files[0].SHA1 != shaM1 || movieDetail.Files[1].SHA1 != shaM2 {
		t.Fatalf("unexpected movie detail files: %+v", movieDetail.Files)
	}

	resp, _ = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall/movie/999999", nil, adminHeaders)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing movie, got %d", resp.StatusCode)
	}

	// 8. Admin UI HTML renders with poster wall and TMDB settings elements
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin", nil)
	req.AddCookie(&http.Cookie{Name: "hexpool_admin", Value: "wall-admin"})
	htmlResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get /admin failed: %v", err)
	}
	defer htmlResp.Body.Close()
	if htmlResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /admin, got %d", htmlResp.StatusCode)
	}
}

func TestTMDBSettingsCacheAndSync(t *testing.T) {
	var movieFetchCount atomic.Int32
	var tvFetchCount atomic.Int32
	v4Token := "eyJhbGciOiJIUzI1NiJ9.eyJhdWQiOiJ0ZXN0LXRva2VuLXBheWxvYWQtZm9yLWhleHBvb2wifQ.signature"

	fakeTMDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		apiKey := r.URL.Query().Get("api_key")
		validAuth := apiKey == "v3-valid-key" || auth == "Bearer "+v4Token
		if !validAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status_code":7,"status_message":"Invalid API key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/configuration":
			_, _ = w.Write([]byte(`{"images":{"secure_base_url":"https://image.tmdb.org/t/p/"}}`))
		case "/3/movie/603":
			movieFetchCount.Add(1)
			_, _ = w.Write([]byte(`{
				"id": 603,
				"title": "黑客帝国",
				"original_title": "The Matrix",
				"release_date": "1999-03-31",
				"poster_path": "/matrix.jpg",
				"backdrop_path": "/matrix-bg.jpg",
				"overview": "红药丸还是蓝药丸。",
				"vote_average": 8.2
			}`))
		case "/3/tv/1399":
			tvFetchCount.Add(1)
			_, _ = w.Write([]byte(`{
				"id": 1399,
				"name": "权力的游戏",
				"original_name": "Game of Thrones",
				"first_air_date": "2011-04-17",
				"poster_path": "/got.jpg",
				"overview": "凛冬将至。",
				"vote_average": 8.4
			}`))
		case "/3/movie/404404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status_code":34,"status_message":"not found"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeTMDB.Close()

	gw, err := NewServer(Options{
		DBPath:         ":memory:",
		AdminToken:     "tmdb-admin",
		TMDBAPIBase:    fakeTMDB.URL + "/3",
		TMDBImageBase:  "https://img.example.test/t/p/w500",
		TMDBHTTPClient: fakeTMDB.Client(),
		TMDBFetchDelay: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	adminHeaders := map[string]string{"X-Admin-Token": "tmdb-admin"}

	_, nodeToken := registerTestNode(t, ts.URL, "tmdb-admin", "NAS-TMDB")
	upsertNodeResources(t, ts.URL, nodeToken, []hexpoolproto.ResourceMetadata{
		{
			SHA1:      strings.Repeat("2", 40),
			FileName:  "The.Matrix.1999.4K.mkv",
			FileSize:  40_000_000_000,
			MediaType: "movie",
			TMDBID:    603,
			TMDBTitle: "The Matrix",
			TMDBYear:  1999,
			Quality:   "4K",
		},
		{
			SHA1:      strings.Repeat("3", 40),
			FileName:  "Game.of.Thrones.S01E01.mkv",
			FileSize:  5_000_000_000,
			MediaType: "tv",
			TMDBID:    1399,
			TMDBTitle: "Game of Thrones",
			TMDBYear:  2011,
			Season:    1,
			Episode:   1,
			Quality:   "1080p",
		},
		{
			SHA1:      strings.Repeat("4", 40),
			FileName:  "Ghost.Movie.mkv",
			FileSize:  1_000_000_000,
			MediaType: "movie",
			TMDBID:    404404,
			TMDBTitle: "Ghost Movie",
		},
	})

	// 1. Initially unconfigured
	resp, data := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/settings/tmdb", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get tmdb settings failed: %d %s", resp.StatusCode, string(data))
	}
	var cfgView tmdbSettingsView
	_ = json.Unmarshal(data, &cfgView)
	if cfgView.APIKeySet || cfgView.TotalTitles != 3 || cfgView.PendingCount != 3 {
		t.Fatalf("unexpected initial tmdb settings: %+v", cfgView)
	}

	// 2. Test connection with invalid key -> 502
	resp, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/settings/tmdb/test", map[string]any{
		"api_key":  "bad-key",
		"api_base": fakeTMDB.URL + "/3",
	}, adminHeaders)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 for bad key, got %d", resp.StatusCode)
	}

	// 3. Test connection with v4 Bearer Token -> 200
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/settings/tmdb/test", map[string]any{
		"api_key":  v4Token,
		"api_base": fakeTMDB.URL + "/3",
	}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for v4 token test, got %d %s", resp.StatusCode, string(data))
	}

	// 4. Reject invalid URL on PUT
	resp, _ = doJSONReq(t, http.MethodPut, ts.URL+"/hexpool/admin/api/settings/tmdb", map[string]any{
		"api_base": "ftp://invalid.example",
	}, adminHeaders)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid api_base, got %d", resp.StatusCode)
	}

	// 5. Save valid v3 API key -> triggers background sync for all 3 titles
	resp, data = doJSONReq(t, http.MethodPut, ts.URL+"/hexpool/admin/api/settings/tmdb", map[string]any{
		"api_key":    "v3-valid-key",
		"api_base":   fakeTMDB.URL + "/3",
		"image_base": "https://img.example.test",
	}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put tmdb settings failed: %d %s", resp.StatusCode, string(data))
	}

	// Wait for background worker to hydrate 603 (ok), 1399 (ok), and 404404 (not_found)
	if !waitForCondition(t, 3*time.Second, func() bool {
		_, d := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/settings/tmdb", nil, adminHeaders)
		var v tmdbSettingsView
		_ = json.Unmarshal(d, &v)
		return v.CachedOK == 2 && v.CachedNotFound == 1 && v.PendingCount == 0
	}) {
		_, d := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/settings/tmdb", nil, adminHeaders)
		t.Fatalf("TMDB cache did not finish hydrating: %s", string(d))
	}

	// 6. Media wall should now show Chinese TMDB titles, poster_path, vote_average, and support searching by Chinese TMDB title
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?q=黑客帝国", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media-wall search by cached title failed: %d %s", resp.StatusCode, string(data))
	}
	var wallResp struct {
		Items                []mediaWallCardView `json:"items"`
		Total                int64               `json:"total"`
		PosterBaseURL        string              `json:"poster_base_url"`
		TMDBConfigured       bool                `json:"tmdb_configured"`
		PendingMetadataCount int                 `json:"pending_metadata_count"`
	}
	_ = json.Unmarshal(data, &wallResp)
	if wallResp.Total != 1 || len(wallResp.Items) != 1 || wallResp.Items[0].Title != "黑客帝国" || wallResp.Items[0].PosterPath != "/matrix.jpg" || wallResp.Items[0].VoteAverage < 8.0 {
		t.Fatalf("unexpected hydrated movie card: %+v", wallResp)
	}
	if wallResp.PosterBaseURL != "https://img.example.test/t/p/w342" || !wallResp.TMDBConfigured || wallResp.PendingMetadataCount != 0 {
		t.Fatalf("unexpected poster_base_url or flags: %+v", wallResp)
	}

	// 7. Sort by rating DESC -> Game of Thrones (8.4) before The Matrix (8.2)
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?sort=rating", nil, adminHeaders)
	_ = json.Unmarshal(data, &wallResp)
	if len(wallResp.Items) < 2 || wallResp.Items[0].TMDBID != 1399 || wallResp.Items[1].TMDBID != 603 {
		t.Fatalf("expected rating sort 1399 then 603, got %+v", wallResp.Items)
	}

	// 8. Saving settings with empty api_key keeps existing key; clear_api_key clears it
	resp, data = doJSONReq(t, http.MethodPut, ts.URL+"/hexpool/admin/api/settings/tmdb", map[string]any{
		"api_key": "",
	}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty api_key update failed: %d %s", resp.StatusCode, string(data))
	}
	var putResp struct {
		Settings tmdbSettingsView `json:"settings"`
	}
	_ = json.Unmarshal(data, &putResp)
	if !putResp.Settings.APIKeySet {
		t.Fatalf("expected empty api_key update to preserve existing key")
	}

	// 9. Force sync increments fetch counts
	beforeMovies := movieFetchCount.Load()
	beforeTV := tvFetchCount.Load()
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/tmdb/sync", map[string]any{
		"force": true,
	}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("force sync failed: %d %s", resp.StatusCode, string(data))
	}
	if !waitForCondition(t, 3*time.Second, func() bool {
		return movieFetchCount.Load() > beforeMovies && tvFetchCount.Load() > beforeTV
	}) {
		t.Fatalf("force sync did not re-fetch movie/tv")
	}

	// 10. Clear API key
	resp, data = doJSONReq(t, http.MethodPut, ts.URL+"/hexpool/admin/api/settings/tmdb", map[string]any{
		"clear_api_key": true,
	}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear_api_key failed: %d %s", resp.StatusCode, string(data))
	}
	_ = json.Unmarshal(data, &putResp)
	if putResp.Settings.APIKeySet || putResp.Settings.APIKeyMasked != "" {
		t.Fatalf("expected api key cleared, got %+v", putResp.Settings)
	}
}

func TestTMDBLocalInheritanceAndDisambiguation(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:     ":memory:",
		AdminToken: "inherit-admin",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	_, nodeToken := registerTestNode(t, ts.URL, "inherit-admin", "NAS-Inherit")
	adminHeaders := map[string]string{"X-Admin-Token": "inherit-admin"}

	shaUnmatchedTV := strings.Repeat("A", 40)
	shaMatchedTV := strings.Repeat("B", 40)
	shaDune1984 := strings.Repeat("C", 40)
	shaDune2021 := strings.Repeat("D", 40)
	shaDuneNoYear := strings.Repeat("E", 40)
	shaInterstellarMatched := strings.Repeat("F", 40)
	shaInterstellarNoYear := strings.Repeat("1", 40)
	shaLaterUpsertTV := strings.Repeat("2", 40)

	// Upload unmatched resource FIRST, then matched resources so initial upsert cannot inherit yet.
	upsertNodeResources(t, ts.URL, nodeToken, []hexpoolproto.ResourceMetadata{
		{
			SHA1:      shaUnmatchedTV,
			FileName:  "庆余年.S01E02.mkv",
			FileSize:  2_000_000_000,
			MediaType: "tv",
			TMDBID:    0,
			TMDBTitle: "庆余年",
			TMDBYear:  2019,
			Season:    1,
			Episode:   2,
		},
		{
			SHA1:      shaDuneNoYear,
			FileName:  "沙丘.mkv",
			FileSize:  5_000_000_000,
			MediaType: "movie",
			TMDBID:    0,
			TMDBTitle: "沙丘",
			TMDBYear:  0,
		},
		{
			SHA1:      shaInterstellarNoYear,
			FileName:  "星际穿越.mkv",
			FileSize:  8_000_000_000,
			MediaType: "movie",
			TMDBID:    0,
			TMDBTitle: "星际穿越",
			TMDBYear:  0,
		},
	})

	// Now upload matched references (including two different Dune years for ambiguity test).
	upsertNodeResources(t, ts.URL, nodeToken, []hexpoolproto.ResourceMetadata{
		{
			SHA1:      shaMatchedTV,
			FileName:  "庆余年.S01E01.mkv",
			FileSize:  2_000_000_000,
			MediaType: "tv",
			TMDBID:    95605,
			TMDBTitle: "庆余年",
			TMDBYear:  2019,
			Season:    1,
			Episode:   1,
		},
		{
			SHA1:      shaDune1984,
			FileName:  "Dune.1984.mkv",
			FileSize:  4_000_000_000,
			MediaType: "movie",
			TMDBID:    841,
			TMDBTitle: "沙丘",
			TMDBYear:  1984,
		},
		{
			SHA1:      shaDune2021,
			FileName:  "Dune.2021.mkv",
			FileSize:  9_000_000_000,
			MediaType: "movie",
			TMDBID:    438631,
			TMDBTitle: "沙丘",
			TMDBYear:  2021,
		},
		{
			SHA1:      shaInterstellarMatched,
			FileName:  "Interstellar.2014.mkv",
			FileSize:  12_000_000_000,
			MediaType: "movie",
			TMDBID:    157336,
			TMDBTitle: "星际穿越",
			TMDBYear:  2014,
		},
	})

	// Trigger resolve-unmatched even without TMDB API key -> runs local inheritance!
	resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/tmdb/resolve-unmatched", map[string]any{}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolve-unmatched failed: %d %s", resp.StatusCode, string(data))
	}
	var resBody struct {
		InheritedFiles  int64 `json:"inherited_files"`
		InheritedGroups int64 `json:"inherited_groups"`
	}
	_ = json.Unmarshal(data, &resBody)
	if resBody.InheritedFiles != 2 || resBody.InheritedGroups != 2 {
		t.Fatalf("expected 2 inherited files across 2 groups, got %+v", resBody)
	}

	var rTV, rDune, rInter GatewayResource
	if err := gw.db.Where("sha1 = ?", shaUnmatchedTV).First(&rTV).Error; err != nil {
		t.Fatalf("query rTV: %v", err)
	}
	if err := gw.db.Where("sha1 = ?", shaDuneNoYear).First(&rDune).Error; err != nil {
		t.Fatalf("query rDune: %v", err)
	}
	if err := gw.db.Where("sha1 = ?", shaInterstellarNoYear).First(&rInter).Error; err != nil {
		t.Fatalf("query rInter: %v", err)
	}
	if rTV.TMDBID != 95605 {
		t.Fatalf("expected 庆余年 S01E02 to inherit 95605, got %d", rTV.TMDBID)
	}
	if rInter.TMDBID != 157336 {
		t.Fatalf("expected unambiguous 星际穿越 (year=0) to inherit 157336, got %d", rInter.TMDBID)
	}
	if rDune.TMDBID != 0 {
		t.Fatalf("expected ambiguous 沙丘 (year=0) NOT to inherit, got %d", rDune.TMDBID)
	}

	// Subsequent batch-upsert with tmdb_id=0 and matching title+year should inherit immediately on ingest!
	upsertNodeResources(t, ts.URL, nodeToken, []hexpoolproto.ResourceMetadata{
		{
			SHA1:      shaLaterUpsertTV,
			FileName:  "庆余年.S01E03.mkv",
			FileSize:  2_100_000_000,
			MediaType: "tv",
			TMDBID:    0,
			TMDBTitle: "庆余年",
			TMDBYear:  2019,
			Season:    1,
			Episode:   3,
		},
	})
	var rLater GatewayResource
	_ = gw.db.Where("sha1 = ?", shaLaterUpsertTV).First(&rLater).Error
	if rLater.TMDBID != 95605 {
		t.Fatalf("expected real-time upsert inheritance to set 95605, got %d", rLater.TMDBID)
	}
}

func TestTMDBSearchResolverAndErrorSanitization(t *testing.T) {
	var snookerQueries atomic.Int32
	var onePieceQueries atomic.Int32
	const secretKey = "super-secret-tmdb-key-9988"

	fakeTMDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != secretKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/search/tv":
			q := r.URL.Query().Get("query")
			y := r.URL.Query().Get("first_air_date_year")
			if q == "海贼王" && y == "1999" {
				onePieceQueries.Add(1)
				// TMDB zh-CN returns official title "航海王" for alias query "海贼王"
				_, _ = w.Write([]byte(`{"results":[{"id":37854,"name":"航海王","original_name":"ワンピース","first_air_date":"1999-10-20","poster_path":"/onepiece.jpg","overview":"寻找大秘宝","vote_average":8.7,"vote_count":4500}]}`))
				return
			}
			if q == "哆啦A梦" && y == "1979" {
				_, _ = w.Write([]byte(`{"results":[{"id":65733,"name":"哆啦A梦","original_name":"ドラえもん","first_air_date":"1979-04-02","poster_path":"/doraemon.jpg","overview":"来自未来的蓝胖子","vote_average":8.1,"vote_count":800}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"results":[]}`))
		case "/3/search/movie":
			q := r.URL.Query().Get("query")
			if strings.Contains(q, "奥利弗") {
				snookerQueries.Add(1)
				// Return an unrelated movie to prove year=0 strict matching rejects false positives
				_, _ = w.Write([]byte(`{"results":[{"id":999001,"title":"Totally Unrelated Movie","release_date":"2020-01-01","vote_count":50}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"results":[]}`))
		case "/3/movie/603":
			_, _ = w.Write([]byte(`{"id":603,"title":"黑客帝国","release_date":"1999-03-31","poster_path":"/matrix.jpg","vote_average":8.2}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeTMDB.Close()

	// Verify sanitizeTMDBError never leaks api_key
	rawErr := `Get "https://api.themoviedb.org/3/tv/123?api_key=` + secretKey + `&language=zh-CN": dial tcp timeout`
	sanitized := sanitizeTMDBError(rawErr, secretKey)
	if strings.Contains(sanitized, secretKey) || !strings.Contains(sanitized, "api_key=***") {
		t.Fatalf("sanitizeTMDBError leaked key or failed to mask: %s", sanitized)
	}

	gw, err := NewServer(Options{
		DBPath:         ":memory:",
		AdminToken:     "resolve-admin",
		TMDBAPIBase:    fakeTMDB.URL + "/3",
		TMDBHTTPClient: fakeTMDB.Client(),
		TMDBFetchDelay: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	_, nodeToken := registerTestNode(t, ts.URL, "resolve-admin", "NAS-Resolve")
	adminHeaders := map[string]string{"X-Admin-Token": "resolve-admin"}

	shaOP1 := strings.Repeat("3", 40)
	shaOP2 := strings.Repeat("4", 40)
	shaDora := strings.Repeat("5", 40)
	shaSnooker := strings.Repeat("6", 40)
	shaMatrix := strings.Repeat("7", 40)

	upsertNodeResources(t, ts.URL, nodeToken, []hexpoolproto.ResourceMetadata{
		{SHA1: shaOP1, FileName: "OnePiece.S01E01.mkv", FileSize: 1_000_000_000, MediaType: "tv", TMDBID: 0, TMDBTitle: "海贼王", TMDBYear: 1999, Season: 1, Episode: 1},
		{SHA1: shaOP2, FileName: "OnePiece.S01E02.mkv", FileSize: 1_000_000_000, MediaType: "tv", TMDBID: 0, TMDBTitle: "海贼王", TMDBYear: 1999, Season: 1, Episode: 2},
		{SHA1: shaDora, FileName: "Doraemon.S01E01.mkv", FileSize: 500_000_000, MediaType: "tv", TMDBID: 0, TMDBTitle: "哆啦A梦", TMDBYear: 1979, Season: 1, Episode: 1},
		{SHA1: shaSnooker, FileName: "奥利弗·莱恩斯VS阿什利·卡蒂 - 清流.mp4", FileSize: 300_000_000, MediaType: "movie", TMDBID: 0, TMDBTitle: "奥利弗·莱恩斯VS阿什利·卡蒂 - 清流.mp4", TMDBYear: 0},
		{SHA1: shaMatrix, FileName: "The.Matrix.1999.mkv", FileSize: 9_000_000_000, MediaType: "movie", TMDBID: 603, TMDBTitle: "The Matrix", TMDBYear: 1999},
	})

	// Seed a fresh status='error' cache row for movie 603 to verify settings update / sync retries it immediately.
	gw.saveTMDBCacheEntry(&GatewayTMDBCache{
		MediaType: "movie",
		TMDBID:    603,
		Status:    "error",
		LastError: "old network failure",
		FetchedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	})

	// Configure TMDB API key -> clears error cache, retries movie 603, AND automatically triggers background resolver!
	resp, data := doJSONReq(t, http.MethodPut, ts.URL+"/hexpool/admin/api/settings/tmdb", map[string]any{
		"api_key":  secretKey,
		"api_base": fakeTMDB.URL + "/3",
	}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put tmdb settings failed: %d %s", resp.StatusCode, string(data))
	}

	// Wait until resolver finishes matching 海贼王 (2 files), 哆啦A梦 (1 file), caching snooker as not_found, AND retrying movie 603 to ok.
	if !waitForCondition(t, 4*time.Second, func() bool {
		_, d := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/settings/tmdb", nil, adminHeaders)
		var v tmdbSettingsView
		_ = json.Unmarshal(d, &v)
		return v.TotalTitles == 3 && v.CachedOK == 3 && v.UnmatchedFiles == 1 && v.ResolverMatched == 2 && v.ResolverNotFound == 1 && !v.ResolverRunning
	}) {
		_, d := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/settings/tmdb", nil, adminHeaders)
		t.Fatalf("resolver did not reach expected state: %s", string(d))
	}

	// Verify both One Piece episodes were updated with ONLY 1 search request, and poster was hydrated directly from search.
	if onePieceQueries.Load() != 1 {
		t.Fatalf("expected deduplicated 1 search query for 海贼王, got %d", onePieceQueries.Load())
	}
	var op1, op2, snk GatewayResource
	_ = gw.db.Where("sha1 = ?", shaOP1).First(&op1).Error
	_ = gw.db.Where("sha1 = ?", shaOP2).First(&op2).Error
	_ = gw.db.Where("sha1 = ?", shaSnooker).First(&snk).Error
	if op1.TMDBID != 37854 || op2.TMDBID != 37854 {
		t.Fatalf("expected both One Piece episodes resolved to 37854, got %d and %d", op1.TMDBID, op2.TMDBID)
	}
	if snk.TMDBID != 0 {
		t.Fatalf("expected snooker clip to remain unmatched (0), got %d", snk.TMDBID)
	}

	// Verify media wall already shows 航海王 with poster /onepiece.jpg
	resp, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/media-wall?q=航海王", nil, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media-wall query failed: %d %s", resp.StatusCode, string(data))
	}
	var wallResp struct {
		Items []mediaWallCardView `json:"items"`
		Total int64               `json:"total"`
	}
	_ = json.Unmarshal(data, &wallResp)
	if wallResp.Total != 1 || len(wallResp.Items) != 1 || wallResp.Items[0].PosterPath != "/onepiece.jpg" || wallResp.Items[0].FileCount != 2 {
		t.Fatalf("expected 航海王 on poster wall with 2 files and poster, got %+v", wallResp)
	}

	// Re-trigger resolve-unmatched without retry_not_found -> cached snooker clip must NOT re-query TMDB!
	snookerBefore := snookerQueries.Load()
	resp, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/tmdb/resolve-unmatched", map[string]any{
		"retry_errors":    true,
		"retry_not_found": false,
	}, adminHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-trigger resolve-unmatched failed: %d", resp.StatusCode)
	}
	time.Sleep(120 * time.Millisecond)
	if snookerQueries.Load() != snookerBefore {
		t.Fatalf("expected cached not_found clip not to be re-queried, before=%d after=%d", snookerBefore, snookerQueries.Load())
	}
}
