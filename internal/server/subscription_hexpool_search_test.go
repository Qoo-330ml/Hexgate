package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/Qoo-330ml/Hexgate/internal/hexpool"
	"github.com/Qoo-330ml/Hexgate/internal/hexpoolserver"
	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func TestSearchHexPoolByTMDBIDWithoutTitleFilterAndFallbackToTitle(t *testing.T) {
	gwSrv, err := hexpoolserver.NewServer(hexpoolserver.Options{
		DBPath:             ":memory:",
		AdminToken:         "admin-secret",
		PerHolderTimeout:   2 * time.Second,
		TotalChallengeTime: 5 * time.Second,
		ChallengeCooldown:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new hexpool gateway: %v", err)
	}
	defer gwSrv.Close()
	ts := httptest.NewServer(gwSrv.Handler())
	defer ts.Close()

	// Create invite and register holder + requester
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/hexpool/admin/api/invites", bytes.NewReader([]byte(`{"max_uses":5}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", "admin-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	var inv struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&inv)
	_ = resp.Body.Close()

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		body, _ := json.Marshal(hexpoolproto.RegisterNodeRequest{InviteCode: inv.Code, NodeName: name})
		r, err := http.Post(ts.URL+"/hexpool/v1/nodes/register", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
		defer r.Body.Close()
		var out hexpoolproto.RegisterNodeResponse
		_ = json.NewDecoder(r.Body).Decode(&out)
		return out
	}

	holder := register("Holder")
	requester := register("Requester")

	// Connect holder WS so OnlineOnly=true sees it online.
	wsURL := strings.Replace(ts.URL, "http://", "ws://", 1) + "/hexpool/v1/ws"
	wsCfg, err := websocket.NewConfig(wsURL, "http://localhost/")
	if err != nil {
		t.Fatalf("ws config: %v", err)
	}
	wsCfg.Header.Set("Authorization", "Bearer "+holder.NodeToken)
	wsConn, err := websocket.DialConfig(wsCfg)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer wsConn.Close()
	time.Sleep(60 * time.Millisecond)

	// Publish:
	// 1. Movie with exact TMDBID=438631, English filename, and empty TMDBTitle (no Chinese text at all).
	// 2. Unscraped TV file with TMDBID=0 and Chinese filename.
	gwHolder := hexpool.NewGatewayClient(ts.URL, holder.NodeToken, ts.Client())
	_, err = gwHolder.BatchUpsert(context.Background(), []hexpoolproto.ResourceMetadata{
		{
			SHA1:      "1111111111111111111111111111111111111111",
			FileSize:  4 * 1024 * 1024 * 1024,
			FileName:  "Dune.2021.2160p.WEB-DL.H265.mkv",
			MediaType: "movie",
			TMDBID:    438631,
			TMDBTitle: "",
		},
		{
			SHA1:      "2222222222222222222222222222222222222222",
			FileSize:  2 * 1024 * 1024 * 1024,
			FileName:  "三体.S01E01.2160p.WEB-DL.mkv",
			MediaType: "tv",
			TMDBID:    0,
		},
	})
	if err != nil {
		t.Fatalf("batch upsert: %v", err)
	}

	gwReq := hexpool.NewGatewayClient(ts.URL, requester.NodeToken, ts.Client())

	// Case 1: Search with TMDBID=438631 and Chinese title "沙丘" -> MUST match English filename via TMDBID.
	items1, err := searchHexPoolWithClient(context.Background(), gwReq, 438631, "movie", "沙丘")
	if err != nil {
		t.Fatalf("search by tmdb_id failed: %v", err)
	}
	if len(items1) != 1 || items1[0].SHA1 != "1111111111111111111111111111111111111111" {
		t.Fatalf("expected English file matched via tmdb_id without Chinese title AND-exclusion, got %+v", items1)
	}

	// Case 2: Search with unindexed TMDBID=999999 and title "三体" -> falls back to title search and finds unscraped file.
	items2, err := searchHexPoolWithClient(context.Background(), gwReq, 999999, "tv", "三体")
	if err != nil {
		t.Fatalf("search fallback by title failed: %v", err)
	}
	if len(items2) != 1 || items2[0].SHA1 != "2222222222222222222222222222222222222222" {
		t.Fatalf("expected title fallback to find unscraped file, got %+v", items2)
	}
}
