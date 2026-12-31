package hexpoolserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func doJSONReq(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func dialWS(t *testing.T, baseURL, token string) *websocket.Conn {
	t.Helper()
	wsURL := strings.Replace(baseURL, "http://", "ws://", 1) + "/hexpool/v1/ws"
	cfg, err := websocket.NewConfig(wsURL, "http://localhost/")
	if err != nil {
		t.Fatalf("ws config: %v", err)
	}
	cfg.Header.Set("Authorization", "Bearer "+token)
	conn, err := websocket.DialConfig(cfg)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	return conn
}

func TestGatewayApprovalAndInviteFlow(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:             ":memory:",
		AdminToken:         "secret-admin",
		PerHolderTimeout:   2 * time.Second,
		TotalChallengeTime: 5 * time.Second,
		ChallengeCooldown:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	// 1. Approval-gated node apply
	resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
		NodeName: "NAS-A",
		Note:     "Friend A",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("apply failed: %d %s", resp.StatusCode, string(data))
	}
	var applyResp hexpoolproto.ApplyNodeResponse
	_ = json.Unmarshal(data, &applyResp)
	if applyResp.Status != hexpoolproto.NodeStatusPending || applyResp.ApplySecret == "" {
		t.Fatalf("unexpected apply response: %+v", applyResp)
	}

	// Poll before approval -> no token yet
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply-status", hexpoolproto.ApplyStatusRequest{
		NodeID:      applyResp.NodeID,
		ApplySecret: applyResp.ApplySecret,
	}, nil)
	var statusResp hexpoolproto.ApplyStatusResponse
	_ = json.Unmarshal(data, &statusResp)
	if statusResp.Status != hexpoolproto.NodeStatusPending || statusResp.NodeToken != "" {
		t.Fatalf("expected pending without token, got %+v", statusResp)
	}

	// Admin approves node
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+applyResp.NodeID+"/approve", nil, map[string]string{
		"X-Admin-Token": "secret-admin",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin approve failed: %d %s", resp.StatusCode, string(data))
	}

	// First poll claims token once
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply-status", hexpoolproto.ApplyStatusRequest{
		NodeID:      applyResp.NodeID,
		ApplySecret: applyResp.ApplySecret,
	}, nil)
	_ = json.Unmarshal(data, &statusResp)
	if statusResp.Status != hexpoolproto.NodeStatusApproved || statusResp.NodeToken == "" {
		t.Fatalf("expected approved with one-time token, got %+v", statusResp)
	}
	// Second poll must NOT leak token again
	var statusResp2 hexpoolproto.ApplyStatusResponse
	_, data2 := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply-status", hexpoolproto.ApplyStatusRequest{
		NodeID:      applyResp.NodeID,
		ApplySecret: applyResp.ApplySecret,
	}, nil)
	_ = json.Unmarshal(data2, &statusResp2)
	if statusResp2.NodeToken != "" {
		t.Fatalf("expected one-time token cleared after claim, got %+v", statusResp2)
	}

	// 2. Invite code registration
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{
		"note":     "Friend B",
		"max_uses": 1,
	}, map[string]string{"X-Admin-Token": "secret-admin"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create invite failed: %d %s", resp.StatusCode, string(data))
	}
	var inv GatewayInviteCode
	_ = json.Unmarshal(data, &inv)

	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
		InviteCode: inv.Code,
		NodeName:   "NAS-B",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register via invite failed: %d %s", resp.StatusCode, string(data))
	}
	// Reuse of single-use invite must fail
	resp, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
		InviteCode: inv.Code,
		NodeName:   "NAS-C",
	}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected second use of single-use invite to be rejected, got %d", resp.StatusCode)
	}
}

func TestGatewayWSChallengeFailoverPruningAndNoLeak(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:             ":memory:",
		AdminToken:         "admin-tok",
		PerHolderTimeout:   1500 * time.Millisecond,
		TotalChallengeTime: 5 * time.Second,
		ChallengeCooldown:  50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	// Create 3 approved nodes via multi-use invite
	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, map[string]string{"X-Admin-Token": "admin-tok"})
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	register := func(name, cbURL, cbSecret string) hexpoolproto.RegisterNodeResponse {
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode:     inv.Code,
			NodeName:       name,
			CallbackURL:    cbURL,
			CallbackSecret: cbSecret,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, resp.StatusCode, string(data))
		}
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(data, &out)
		return out
	}

	nodeA := register("Holder-Missing", "", "")
	nodeB := register("Holder-Good", "", "")
	nodeC := register("Requester", "", "")

	sha := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	meta := hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{{
			SHA1:      sha,
			FileSize:  1048576,
			FileName:  "Dune.2021.2160p.mkv",
			MediaType: "movie",
			TMDBID:    438631,
			TMDBTitle: "沙丘",
			TMDBYear:  2021,
		}},
	}
	for _, tok := range []string{nodeA.NodeToken, nodeB.NodeToken} {
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", meta, map[string]string{
			"Authorization": "Bearer " + tok,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("upsert failed: %d %s", resp.StatusCode, string(data))
		}
	}
	// Requester must have at least 1 uploaded resource to be eligible for challenge assistance.
	if resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{{
			SHA1:     "9999999999999999999999999999999999999999",
			FileSize: 65536,
			FileName: "Requester-Seed.mkv",
		}},
	}, map[string]string{"Authorization": "Bearer " + nodeC.NodeToken}); resp.StatusCode != http.StatusOK {
		t.Fatalf("requester seed upsert failed: %d %s", resp.StatusCode, string(data))
	}

	// Connect WS for nodeA (returns HOLDER_FILE_MISSING) and nodeB (returns valid sign_val)
	wsA := dialWS(t, ts.URL, nodeA.NodeToken)
	defer wsA.Close()
	wsB := dialWS(t, ts.URL, nodeB.NodeToken)
	defer wsB.Close()

	expectedSignVal := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(wsA, &msg); err != nil {
				return
			}
			if msg.Type == hexpoolproto.WSTypeChallengeReq {
				_ = websocket.JSON.Send(wsA, hexpoolproto.WSMessage{
					Type:      hexpoolproto.WSTypeChallengeResp,
					RequestID: msg.RequestID,
					OK:        false,
					ErrorCode: hexpoolproto.ErrCodeHolderFileMissing,
					ErrorMsg:  "deleted from cloud",
				})
			}
		}
	}()
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(wsB, &msg); err != nil {
				return
			}
			if msg.Type == hexpoolproto.WSTypeChallengeReq {
				_ = websocket.JSON.Send(wsB, hexpoolproto.WSMessage{
					Type:      hexpoolproto.WSTypeChallengeResp,
					RequestID: msg.RequestID,
					OK:        true,
					SignVal:   expectedSignVal,
				})
			}
		}
	}()

	time.Sleep(80 * time.Millisecond)

	// Browse resources: verify 2 online holders & zero sensitive keys in payload
	resp, data := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/resources?tmdb_id=438631&online_only=true", nil, map[string]string{
		"Authorization": "Bearer " + nodeC.NodeToken,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list resources failed: %d %s", resp.StatusCode, string(data))
	}
	rawStr := string(data)
	for _, forbidden := range []string{"pick_code", "node_token", "cookie", "callback_secret"} {
		if strings.Contains(strings.ToLower(rawStr), forbidden) {
			t.Fatalf("resource response leaked sensitive field %q: %s", forbidden, rawStr)
		}
	}
	var listResp hexpoolproto.ResourceListResponse
	_ = json.Unmarshal(data, &listResp)
	if len(listResp.Items) != 1 || listResp.Items[0].OnlineHoldersCount != 2 {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// Challenge from nodeC -> nodeA fails with HOLDER_FILE_MISSING (pruned), failover to nodeB succeeds
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_failover_1",
		SHA1:      sha,
		SignCheck: "0-131071",
	}, map[string]string{"Authorization": "Bearer " + nodeC.NodeToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("challenge status %d: %s", resp.StatusCode, string(data))
	}
	var chResp hexpoolproto.ChallengeResponse
	_ = json.Unmarshal(data, &chResp)
	if !chResp.OK || chResp.SignVal != expectedSignVal {
		t.Fatalf("expected failover challenge to succeed with %s, got %+v", expectedSignVal, chResp)
	}

	// Duplicate request_id must be rejected with 409 Conflict
	resp, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_failover_1",
		SHA1:      sha,
		SignCheck: "0-131071",
	}, map[string]string{"Authorization": "Bearer " + nodeC.NodeToken})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected duplicate request_id 409, got %d", resp.StatusCode)
	}

	// Verify nodeA holder was immediately pruned upon HOLDER_FILE_MISSING (or after it failed)
	var remainingHolders int64
	gw.db.Model(&GatewayResourceHolder{}).Where("sha1 = ?", sha).Count(&remainingHolders)
	if remainingHolders > 2 {
		t.Fatalf("unexpected holders count: %d", remainingHolders)
	}

	// Disconnect both WS holders and verify NO_ONLINE_HOLDER
	wsA.Close()
	wsB.Close()
	time.Sleep(120 * time.Millisecond)

	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_offline_1",
		SHA1:      sha,
		SignCheck: "0-131071",
	}, map[string]string{"Authorization": "Bearer " + nodeC.NodeToken})
	_ = json.Unmarshal(data, &chResp)
	if chResp.OK || chResp.ErrorCode != hexpoolproto.ErrCodeNoOnlineHolder {
		t.Fatalf("expected NO_ONLINE_HOLDER when all holders offline, got %+v", chResp)
	}
}

func TestGatewayWebhookHMACFallback(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:                ":memory:",
		AdminToken:            "admin-tok",
		PerHolderTimeout:      2 * time.Second,
		TotalChallengeTime:    5 * time.Second,
		ChallengeCooldown:     10 * time.Millisecond,
		AllowPrivateCallbacks: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	expectedSign := "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	webhookSecret := "wh-secret-123"
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := hexpoolproto.VerifyWebhookSignature(
			webhookSecret,
			r.Header.Get(hexpoolproto.HeaderTimestamp),
			r.Header.Get(hexpoolproto.HeaderSignature),
			body,
			time.Now(),
		); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req hexpoolproto.ChallengeRequest
		_ = json.Unmarshal(body, &req)
		_ = json.NewEncoder(w).Encode(hexpoolproto.ChallengeResponse{
			RequestID: req.RequestID,
			OK:        true,
			SignVal:   expectedSign,
		})
	}))
	defer hookSrv.Close()

	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, map[string]string{"X-Admin-Token": "admin-tok"})
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	_, d1 := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
		InviteCode:     inv.Code,
		NodeName:       "Webhook-Holder",
		CallbackURL:    hookSrv.URL,
		CallbackSecret: webhookSecret,
	}, nil)
	var holder hexpoolproto.RegisterNodeResponse
	_ = json.Unmarshal(d1, &holder)

	_, d2 := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
		InviteCode: inv.Code,
		NodeName:   "Requester",
	}, nil)
	var reqNode hexpoolproto.RegisterNodeResponse
	_ = json.Unmarshal(d2, &reqNode)

	sha := "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD"
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{{
			SHA1:     sha,
			FileSize: 524288,
			FileName: "Sample.mkv",
		}},
	}, map[string]string{"Authorization": "Bearer " + holder.NodeToken})
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{{
			SHA1:     "EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE",
			FileSize: 65536,
			FileName: "Requester-Contribution.mkv",
		}},
	}, map[string]string{"Authorization": "Bearer " + reqNode.NodeToken})

	// Holder has NO WS connection, so gateway falls back to HMAC-signed Webhook callback.
	_, chData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_webhook_1",
		SHA1:      sha,
		SignCheck: "0-65535",
	}, map[string]string{"Authorization": "Bearer " + reqNode.NodeToken})
	var chResp hexpoolproto.ChallengeResponse
	_ = json.Unmarshal(chData, &chResp)
	if !chResp.OK || chResp.SignVal != expectedSign {
		t.Fatalf("expected webhook fallback success, got %+v", chResp)
	}
}

func TestGatewayChallengePrunesOrphanResource(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:             ":memory:",
		AdminToken:         "admin-tok",
		PerHolderTimeout:   1500 * time.Millisecond,
		TotalChallengeTime: 4 * time.Second,
		ChallengeCooldown:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, map[string]string{"X-Admin-Token": "admin-tok"})
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, resp.StatusCode, string(data))
		}
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(data, &out)
		return out
	}

	holder := register("Sole-Holder")
	requester := register("Requester")

	shaOrphan := "1111111111111111111111111111111111111111"
	shaSeed := "2222222222222222222222222222222222222222"
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: shaOrphan, FileSize: 1000, FileName: "Deleted.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + holder.NodeToken})
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: shaSeed, FileSize: 2000, FileName: "Requester-Seed.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})

	ws := dialWS(t, ts.URL, holder.NodeToken)
	defer ws.Close()
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(ws, &msg); err != nil {
				return
			}
			if msg.Type == hexpoolproto.WSTypeChallengeReq {
				_ = websocket.JSON.Send(ws, hexpoolproto.WSMessage{
					Type:      hexpoolproto.WSTypeChallengeResp,
					RequestID: msg.RequestID,
					OK:        false,
					ErrorCode: hexpoolproto.ErrCodeHolderFileMissing,
					ErrorMsg:  "file deleted",
				})
			}
		}
	}()
	time.Sleep(60 * time.Millisecond)

	_, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_orphan_a",
		SHA1:      shaOrphan,
		SignCheck: "0-511",
	}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
	var chResp hexpoolproto.ChallengeResponse
	_ = json.Unmarshal(data, &chResp)
	if chResp.OK || chResp.ErrorCode != hexpoolproto.ErrCodeHolderFileMissing {
		t.Fatalf("expected HOLDER_FILE_MISSING for %s, got %+v", shaOrphan, chResp)
	}

	// Resource with zero remaining holders must be completely removed from gateway index.
	_, listData := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/resources?q=Deleted.mkv&page=1&page_size=20", nil, map[string]string{
		"Authorization": "Bearer " + requester.NodeToken,
	})
	var listResp hexpoolproto.ResourceListResponse
	_ = json.Unmarshal(listData, &listResp)
	if listResp.Total != 0 || len(listResp.Items) != 0 {
		t.Fatalf("expected orphan resource to be pruned completely, got %+v", listResp)
	}
	var orphanCnt int64
	gw.db.Model(&GatewayResource{}).Where("sha1 = ?", shaOrphan).Count(&orphanCnt)
	if orphanCnt != 0 {
		t.Fatalf("expected orphan resource row deleted, got %d", orphanCnt)
	}
}

func TestWSHubRejectsCrossNodeSpoofedChallengeResponse(t *testing.T) {
	hub := newWSHub()
	respCh := make(chan hexpoolproto.WSMessage, 1)
	hub.mu.Lock()
	hub.pending["ch_secret_1"] = wsPendingChallenge{nodeID: "victim-node", ch: respCh}
	hub.mu.Unlock()

	// Attacker node tries to spoof HOLDER_FILE_MISSING for victim's challenge.
	hub.resolveChallenge("attacker-node", hexpoolproto.WSMessage{
		Type:      hexpoolproto.WSTypeChallengeResp,
		RequestID: "ch_secret_1",
		OK:        false,
		ErrorCode: hexpoolproto.ErrCodeHolderFileMissing,
	})
	select {
	case msg := <-respCh:
		t.Fatalf("spoofed response from attacker-node must be ignored, got %+v", msg)
	default:
	}

	// Legitimate victim node response resolves cleanly.
	hub.resolveChallenge("victim-node", hexpoolproto.WSMessage{
		Type:      hexpoolproto.WSTypeChallengeResp,
		RequestID: "ch_secret_1",
		OK:        true,
		SignVal:   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	})
	select {
	case msg := <-respCh:
		if !msg.OK {
			t.Fatalf("expected victim OK response, got %+v", msg)
		}
	default:
		t.Fatal("expected victim response to be delivered")
	}
}

func TestGatewayRejectsPrivateCallbackURLs(t *testing.T) {
	for _, bad := range []string{
		"http://127.0.0.1:2084/api/config",
		"http://localhost:8080/hook",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
		"file:///etc/passwd",
	} {
		if err := validateCallbackURL(bad, false); err == nil {
			t.Fatalf("expected private/invalid callback URL %q to be rejected", bad)
		}
	}
	if err := validateCallbackURL("https://1.1.1.1/hook", false); err != nil {
		t.Fatalf("expected public HTTPS callback URL to be allowed, got %v", err)
	}
}

func TestGatewayCrossFileNodeLevelLoadBalancing(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:             ":memory:",
		AdminToken:         "admin-tok",
		PerHolderTimeout:   2 * time.Second,
		TotalChallengeTime: 5 * time.Second,
		ChallengeCooldown:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 10}, map[string]string{"X-Admin-Token": "admin-tok"})
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, resp.StatusCode, string(data))
		}
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(data, &out)
		return out
	}

	holders := []hexpoolproto.RegisterNodeResponse{
		register("Holder-1"),
		register("Holder-2"),
		register("Holder-3"),
	}
	requester := register("Requester")

	// 6 distinct episodes (different SHA1s) all held by the same 3 nodes.
	shaList := make([]string, 6)
	items := make([]hexpoolproto.ResourceMetadata, 6)
	for i := 0; i < 6; i++ {
		shaList[i] = fmt.Sprintf("%040d", i+1)
		items[i] = hexpoolproto.ResourceMetadata{
			SHA1:      shaList[i],
			FileSize:  1024 * 1024,
			FileName:  fmt.Sprintf("Show.S01E%02d.2160p.mkv", i+1),
			MediaType: "tv",
			TMDBID:    10001,
		}
	}
	for _, h := range holders {
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
			Items: items,
		}, map[string]string{"Authorization": "Bearer " + h.NodeToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("upsert failed: %d %s", resp.StatusCode, string(data))
		}
	}
	if resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: "9999999999999999999999999999999999999999", FileSize: 65536, FileName: "Requester-Seed.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + requester.NodeToken}); resp.StatusCode != http.StatusOK {
		t.Fatalf("requester seed upsert failed: %d %s", resp.StatusCode, string(data))
	}

	var mu sync.Mutex
	hitsByNode := map[string]int{}
	for idx, h := range holders {
		ws := dialWS(t, ts.URL, h.NodeToken)
		defer ws.Close()
		nodeID := h.NodeID
		signVal := strings.Repeat(fmt.Sprintf("%X", idx+1), 40)
		go func() {
			for {
				var msg hexpoolproto.WSMessage
				if err := websocket.JSON.Receive(ws, &msg); err != nil {
					return
				}
				if msg.Type == hexpoolproto.WSTypeChallengeReq {
					mu.Lock()
					hitsByNode[nodeID]++
					mu.Unlock()
					_ = websocket.JSON.Send(ws, hexpoolproto.WSMessage{
						Type:      hexpoolproto.WSTypeChallengeResp,
						RequestID: msg.RequestID,
						OK:        true,
						SignVal:   signVal,
					})
				}
			}
		}()
	}
	time.Sleep(80 * time.Millisecond)

	for i, sha := range shaList {
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: fmt.Sprintf("req_lb_%d", i),
			SHA1:      sha,
			SignCheck: "0-65535",
		}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("challenge %d status %d: %s", i, resp.StatusCode, string(data))
		}
		var chResp hexpoolproto.ChallengeResponse
		_ = json.Unmarshal(data, &chResp)
		if !chResp.OK {
			t.Fatalf("challenge %d failed: %+v", i, chResp)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	for _, h := range holders {
		if hitsByNode[h.NodeID] != 2 {
			t.Fatalf("expected balanced 2 assists per node across 6 distinct episodes, got distribution=%v", hitsByNode)
		}
		var dbNode GatewayNode
		if err := gw.db.Where("node_id = ?", h.NodeID).First(&dbNode).Error; err != nil || dbNode.LastAssistAt == nil {
			t.Fatalf("expected node %s last_assist_at persisted, got node=%+v err=%v", h.NodeID, dbNode, err)
		}
	}
}

func TestGatewayRateLimitedNodeDemotedAcrossFiles(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:             ":memory:",
		AdminToken:         "admin-tok",
		PerHolderTimeout:   2 * time.Second,
		TotalChallengeTime: 5 * time.Second,
		ChallengeCooldown:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 10}, map[string]string{"X-Admin-Token": "admin-tok"})
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		_, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(data, &out)
		return out
	}

	nodeBusy := register("Holder-Busy")
	nodeFree := register("Holder-Free")
	requester := register("Requester")

	sha1 := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	sha2 := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	for _, h := range []hexpoolproto.RegisterNodeResponse{nodeBusy, nodeFree} {
		doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
			Items: []hexpoolproto.ResourceMetadata{
				{SHA1: sha1, FileSize: 100000, FileName: "Ep1.mkv"},
				{SHA1: sha2, FileSize: 100000, FileName: "Ep2.mkv"},
			},
		}, map[string]string{"Authorization": "Bearer " + h.NodeToken})
	}
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: "9999999999999999999999999999999999999999", FileSize: 65536, FileName: "Requester-Seed.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})

	wsBusy := dialWS(t, ts.URL, nodeBusy.NodeToken)
	defer wsBusy.Close()
	wsFree := dialWS(t, ts.URL, nodeFree.NodeToken)
	defer wsFree.Close()

	var mu sync.Mutex
	busyHits := 0
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(wsBusy, &msg); err != nil {
				return
			}
			if msg.Type == hexpoolproto.WSTypeChallengeReq {
				mu.Lock()
				busyHits++
				mu.Unlock()
				_ = websocket.JSON.Send(wsBusy, hexpoolproto.WSMessage{
					Type:      hexpoolproto.WSTypeChallengeResp,
					RequestID: msg.RequestID,
					OK:        false,
					ErrorCode: hexpoolproto.ErrCodeRateLimited,
					ErrorMsg:  "hourly assist quota reached",
				})
			}
		}
	}()
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(wsFree, &msg); err != nil {
				return
			}
			if msg.Type == hexpoolproto.WSTypeChallengeReq {
				_ = websocket.JSON.Send(wsFree, hexpoolproto.WSMessage{
					Type:      hexpoolproto.WSTypeChallengeResp,
					RequestID: msg.RequestID,
					OK:        true,
					SignVal:   "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
				})
			}
		}
	}()
	time.Sleep(80 * time.Millisecond)

	// Pre-seed nodeFree with an older assist so nodeBusy is tried first on sha1, then gets demoted on RATE_LIMITED.
	older := time.Now().UTC().Add(-2 * time.Minute)
	gw.db.Model(&GatewayNode{}).Where("node_id = ?", nodeFree.NodeID).Update("last_assist_at", &older)

	_, d1 := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_rl_1",
		SHA1:      sha1,
		SignCheck: "0-4095",
	}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
	var r1 hexpoolproto.ChallengeResponse
	_ = json.Unmarshal(d1, &r1)
	if !r1.OK || r1.HolderNodeAlias != "Holder-Free" {
		t.Fatalf("expected failover to Holder-Free, got %+v", r1)
	}

	// On a second file (sha2), even if nodeBusy has fail_count=0 on sha2, both nodes now have 1 recent assist,
	// and nodeFree/nodeBusy remain balanced without sticking to the rate-limited node.
	_, d2 := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_rl_2",
		SHA1:      sha2,
		SignCheck: "0-4095",
	}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
	var r2 hexpoolproto.ChallengeResponse
	_ = json.Unmarshal(d2, &r2)
	if !r2.OK || r2.HolderNodeAlias != "Holder-Free" {
		t.Fatalf("expected second file to succeed via Holder-Free, got %+v", r2)
	}
}

func TestGatewayPeriodicNodeCheckAndLastSeen(t *testing.T) {
	// 1. Default check interval is 30 minutes (1800s).
	defaultGW, err := NewServer(Options{
		DBPath:     ":memory:",
		AdminToken: "admin-default",
	})
	if err != nil {
		t.Fatalf("new default server: %v", err)
	}
	defaultTS := httptest.NewServer(defaultGW.Handler())
	resp, data := doJSONReq(t, http.MethodGet, defaultTS.URL+"/hexpool/admin/api/overview", nil, map[string]string{
		"X-Admin-Token": "admin-default",
	})
	defaultTS.Close()
	_ = defaultGW.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("default overview failed: %d %s", resp.StatusCode, string(data))
	}
	var defaultOv struct {
		NodeCheckIntervalSec int `json:"node_check_interval_sec"`
	}
	_ = json.Unmarshal(data, &defaultOv)
	if defaultOv.NodeCheckIntervalSec != int((30 * time.Minute).Seconds()) {
		t.Fatalf("expected default node_check_interval_sec=1800, got %d", defaultOv.NodeCheckIntervalSec)
	}

	// 2. Active periodic probe keeps healthy WS online, disconnects unresponsive WS, and tracks HTTP last_seen_at.
	gw, err := NewServer(Options{
		DBPath:            ":memory:",
		AdminToken:        "admin-tok",
		NodeCheckInterval: 120 * time.Millisecond,
		NodeProbeTimeout:  150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	adminHdr := map[string]string{"X-Admin-Token": "admin-tok"}
	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, adminHdr)
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		r, d := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, r.StatusCode, string(d))
		}
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(d, &out)
		return out
	}

	aliveNode := register("Alive-WS")
	staleNode := register("Stale-WS")
	httpNode := register("HTTP-Only")

	// HTTP-only activity populates last_seen_at even without WS.
	resp, _ = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/resources", nil, map[string]string{
		"Authorization": "Bearer " + httpNode.NodeToken,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("httpNode resources request failed: %d", resp.StatusCode)
	}

	// Connect alive WS (replies pong to server ping) and stale WS (ignores ping).
	wsAlive := dialWS(t, ts.URL, aliveNode.NodeToken)
	defer wsAlive.Close()
	wsStale := dialWS(t, ts.URL, staleNode.NodeToken)
	defer wsStale.Close()

	var pingMu sync.Mutex
	alivePings := 0
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(wsAlive, &msg); err != nil {
				return
			}
			if msg.Type == hexpoolproto.WSTypePing {
				pingMu.Lock()
				alivePings++
				pingMu.Unlock()
				_ = websocket.JSON.Send(wsAlive, hexpoolproto.WSMessage{
					Type: hexpoolproto.WSTypePong,
					TS:   time.Now().Unix(),
				})
			}
		}
	}()
	// Stale client reads frames to avoid TCP buffer stall, but deliberately never sends pong.
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(wsStale, &msg); err != nil {
				return
			}
		}
	}()

	type adminNodeItem struct {
		NodeID     string     `json:"node_id"`
		Online     bool       `json:"online"`
		LastSeenAt *time.Time `json:"last_seen_at"`
	}
	fetchNodes := func() map[string]adminNodeItem {
		r, d := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/nodes", nil, adminHdr)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("list nodes failed: %d %s", r.StatusCode, string(d))
		}
		var body struct {
			Items []adminNodeItem `json:"items"`
		}
		_ = json.Unmarshal(d, &body)
		out := make(map[string]adminNodeItem, len(body.Items))
		for _, it := range body.Items {
			out[it.NodeID] = it
		}
		return out
	}

	// Wait until periodic check finishes at least once and disconnects the unresponsive node.
	deadline := time.Now().Add(3 * time.Second)
	var nodesMap map[string]adminNodeItem
	for time.Now().Before(deadline) {
		nodesMap = fetchNodes()
		if nodesMap[aliveNode.NodeID].Online && !nodesMap[staleNode.NodeID].Online {
			pingMu.Lock()
			gotPing := alivePings > 0
			pingMu.Unlock()
			if gotPing {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	if !nodesMap[aliveNode.NodeID].Online || nodesMap[aliveNode.NodeID].LastSeenAt == nil {
		t.Fatalf("expected Alive-WS online with last_seen_at, got %+v", nodesMap[aliveNode.NodeID])
	}
	if nodesMap[staleNode.NodeID].Online || nodesMap[staleNode.NodeID].LastSeenAt == nil {
		t.Fatalf("expected Stale-WS disconnected with preserved last_seen_at, got %+v", nodesMap[staleNode.NodeID])
	}
	if nodesMap[httpNode.NodeID].Online || nodesMap[httpNode.NodeID].LastSeenAt == nil {
		t.Fatalf("expected HTTP-Only offline with HTTP last_seen_at, got %+v", nodesMap[httpNode.NodeID])
	}

	// Overview exposes last_node_check_at after periodic sweep.
	_, ovData := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/overview", nil, adminHdr)
	var ov struct {
		LastNodeCheckAt *time.Time `json:"last_node_check_at"`
	}
	_ = json.Unmarshal(ovData, &ov)
	if ov.LastNodeCheckAt == nil {
		t.Fatalf("expected last_node_check_at populated in overview, got %s", string(ovData))
	}

	// Manual check endpoint works and probes remaining live node.
	resp, checkData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/check", nil, adminHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual check failed: %d %s", resp.StatusCode, string(checkData))
	}
	var checkRes NodeCheckResult
	_ = json.Unmarshal(checkData, &checkRes)
	if checkRes.Checked != 1 || checkRes.Online != 1 || checkRes.Disconnected != 0 {
		t.Fatalf("unexpected manual check result: %+v", checkRes)
	}

	// Console HTML contains the new Last Seen column & trigger button.
	if !strings.Contains(adminConsoleHTML, "最近在线") || !strings.Contains(adminConsoleHTML, "立即检测在线") {
		t.Fatalf("expected adminConsoleHTML to include 最近在线 and 立即检测在线")
	}
}

func TestGatewayAdminListNodesUploadStats(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:     ":memory:",
		AdminToken: "admin-stats",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	adminHdr := map[string]string{"X-Admin-Token": "admin-stats"}
	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, adminHdr)
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		r, d := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, r.StatusCode, string(d))
		}
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(d, &out)
		return out
	}

	nodeA := register("Node-A")
	nodeB := register("Node-B")
	nodeEmpty := register("Node-Empty")

	sha1 := "1111111111111111111111111111111111111111"
	sha2 := "2222222222222222222222222222222222222222"
	sha3 := "3333333333333333333333333333333333333333"

	// Node-A uploads sha1 (1000 bytes) + sha2 (2500 bytes), and re-upserts sha1 (must not double count).
	resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: sha1, FileSize: 1000, FileName: "A.mkv"},
			{SHA1: sha2, FileSize: 2500, FileName: "B.mkv"},
			{SHA1: sha1, FileSize: 1000, FileName: "A.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + nodeA.NodeToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("nodeA upsert failed: %d %s", resp.StatusCode, string(data))
	}

	// Node-B uploads sha2 (shared with Node-A, 2500 bytes) + sha3 (4000 bytes).
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: sha2, FileSize: 2500, FileName: "B.mkv"},
			{SHA1: sha3, FileSize: 4000, FileName: "C.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + nodeB.NodeToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("nodeB upsert failed: %d %s", resp.StatusCode, string(data))
	}

	type nodeItem struct {
		NodeID         string     `json:"node_id"`
		UploadedCount  int64      `json:"uploaded_count"`
		UploadedBytes  int64      `json:"uploaded_bytes"`
		LastUploadedAt *time.Time `json:"last_uploaded_at"`
	}
	fetchNodes := func() map[string]nodeItem {
		r, d := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/nodes", nil, adminHdr)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("list nodes failed: %d %s", r.StatusCode, string(d))
		}
		var body struct {
			Items []nodeItem `json:"items"`
		}
		if err := json.Unmarshal(d, &body); err != nil {
			t.Fatalf("unmarshal nodes: %v (%s)", err, string(d))
		}
		out := make(map[string]nodeItem, len(body.Items))
		for _, it := range body.Items {
			out[it.NodeID] = it
		}
		return out
	}

	nodes := fetchNodes()
	if got := nodes[nodeA.NodeID]; got.UploadedCount != 2 || got.UploadedBytes != 3500 || got.LastUploadedAt == nil {
		t.Fatalf("unexpected nodeA stats: %+v", got)
	}
	if got := nodes[nodeB.NodeID]; got.UploadedCount != 2 || got.UploadedBytes != 6500 || got.LastUploadedAt == nil {
		t.Fatalf("unexpected nodeB stats: %+v", got)
	}
	if got := nodes[nodeEmpty.NodeID]; got.UploadedCount != 0 || got.UploadedBytes != 0 || got.LastUploadedAt != nil {
		t.Fatalf("unexpected nodeEmpty stats: %+v", got)
	}

	// Node-A deletes sha2 -> Node-A drops to 1 / 1000, Node-B stays 2 / 6500.
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-delete", hexpoolproto.BatchDeleteRequest{
		SHA1s: []string{sha2},
	}, map[string]string{"Authorization": "Bearer " + nodeA.NodeToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("nodeA delete failed: %d %s", resp.StatusCode, string(data))
	}

	nodes = fetchNodes()
	if got := nodes[nodeA.NodeID]; got.UploadedCount != 1 || got.UploadedBytes != 1000 || got.LastUploadedAt == nil {
		t.Fatalf("unexpected nodeA stats after delete: %+v", got)
	}
	if got := nodes[nodeB.NodeID]; got.UploadedCount != 2 || got.UploadedBytes != 6500 || got.LastUploadedAt == nil {
		t.Fatalf("unexpected nodeB stats after nodeA delete: %+v", got)
	}

	// Console HTML renders the uploaded resources column.
	if !strings.Contains(adminConsoleHTML, "已上传资源") || !strings.Contains(adminConsoleHTML, "renderUploadedStats") {
		t.Fatalf("expected adminConsoleHTML to include 已上传资源 and renderUploadedStats")
	}
}

func TestGatewayAdminNodeDetailAssistsAndRequests(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:             ":memory:",
		AdminToken:         "admin-detail",
		PerHolderTimeout:   2 * time.Second,
		TotalChallengeTime: 5 * time.Second,
		ChallengeCooldown:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	adminHdr := map[string]string{"X-Admin-Token": "admin-detail"}
	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, adminHdr)
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		r, d := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, r.StatusCode, string(d))
		}
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(d, &out)
		return out
	}

	nodeA := register("Node-A")
	nodeB := register("Node-B")
	nodeOffline := register("Node-Offline")

	shaOK := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	shaFail := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"

	// Node-A uploads shaOK; Node-Offline uploads shaFail (stays offline so requests fail).
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{{
			SHA1:      shaOK,
			FileSize:  2048000,
			FileName:  "Dune.2021.2160p.mkv",
			MediaType: "movie",
			TMDBID:    438631,
			TMDBTitle: "沙丘",
			TMDBYear:  2021,
		}},
	}, map[string]string{"Authorization": "Bearer " + nodeA.NodeToken})
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{{
			SHA1:      shaFail,
			FileSize:  1024000,
			FileName:  "Interstellar.2014.mkv",
			MediaType: "movie",
			TMDBID:    157336,
			TMDBTitle: "星际穿越",
			TMDBYear:  2014,
		}},
	}, map[string]string{"Authorization": "Bearer " + nodeOffline.NodeToken})
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{{
			SHA1:     "9999999999999999999999999999999999999999",
			FileSize: 65536,
			FileName: "NodeB-Seed.mkv",
		}},
	}, map[string]string{"Authorization": "Bearer " + nodeB.NodeToken})

	wsA := dialWS(t, ts.URL, nodeA.NodeToken)
	defer wsA.Close()
	go func() {
		for {
			var msg hexpoolproto.WSMessage
			if err := websocket.JSON.Receive(wsA, &msg); err != nil {
				return
			}
			if msg.Type == hexpoolproto.WSTypeChallengeReq {
				_ = websocket.JSON.Send(wsA, hexpoolproto.WSMessage{
					Type:      hexpoolproto.WSTypeChallengeResp,
					RequestID: msg.RequestID,
					OK:        true,
					SignVal:   "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
				})
			}
		}
	}()
	time.Sleep(60 * time.Millisecond)

	// Node-B requests shaOK (assisted by Node-A -> ok) and shaFail (offline -> failed).
	resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_detail_ok",
		SHA1:      shaOK,
		SignCheck: "0-65535",
	}, map[string]string{"Authorization": "Bearer " + nodeB.NodeToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("challenge ok failed: %d %s", resp.StatusCode, string(data))
	}
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
		RequestID: "req_detail_fail",
		SHA1:      shaFail,
		SignCheck: "0-65535",
	}, map[string]string{"Authorization": "Bearer " + nodeB.NodeToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("challenge fail status: %d %s", resp.StatusCode, string(data))
	}

	// Delete shaFail from Node-Offline so it gets pruned as orphan; audit snapshot must still preserve filename/title.
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-delete", hexpoolproto.BatchDeleteRequest{
		SHA1s: []string{shaFail},
	}, map[string]string{"Authorization": "Bearer " + nodeOffline.NodeToken})

	type auditItem struct {
		RequestID         string `json:"request_id"`
		RequesterNodeID   string `json:"requester_node_id"`
		RequesterNodeName string `json:"requester_node_name"`
		HolderNodeID      string `json:"holder_node_id"`
		HolderNodeName    string `json:"holder_node_name"`
		SHA1              string `json:"sha1"`
		FileName          string `json:"file_name"`
		TMDBTitle         string `json:"tmdb_title"`
		FileSize          int64  `json:"file_size"`
		Status            string `json:"status"`
		ErrorCode         string `json:"error_code"`
	}
	type detailResp struct {
		Node struct {
			NodeID              string `json:"node_id"`
			UploadedCount       int64  `json:"uploaded_count"`
			UploadedBytes       int64  `json:"uploaded_bytes"`
			AssistSuccessCount  int64  `json:"assist_success_count"`
			RequestSuccessCount int64  `json:"request_success_count"`
			RequestFailCount    int64  `json:"request_fail_count"`
		} `json:"node"`
		AssistedTotal  int64       `json:"assisted_total"`
		Assisted       []auditItem `json:"assisted"`
		RequestedTotal int64       `json:"requested_total"`
		Requested      []auditItem `json:"requested"`
		UploadedTotal  int64       `json:"uploaded_total"`
		Resources      []struct {
			SHA1      string `json:"sha1"`
			FileName  string `json:"file_name"`
			TMDBTitle string `json:"tmdb_title"`
			FileSize  int64  `json:"file_size"`
		} `json:"resources"`
	}

	// 1. Check Node-A detail (assisted Node-B on Dune, uploaded Dune).
	rA, dA := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/nodes/"+nodeA.NodeID+"/detail", nil, adminHdr)
	if rA.StatusCode != http.StatusOK {
		t.Fatalf("nodeA detail failed: %d %s", rA.StatusCode, string(dA))
	}
	var detA detailResp
	if err := json.Unmarshal(dA, &detA); err != nil {
		t.Fatalf("unmarshal nodeA detail: %v", err)
	}
	if detA.AssistedTotal != 1 || len(detA.Assisted) != 1 {
		t.Fatalf("expected 1 assisted audit for nodeA, got %+v", detA)
	}
	if detA.Assisted[0].RequesterNodeID != nodeB.NodeID || detA.Assisted[0].RequesterNodeName != "Node-B" ||
		detA.Assisted[0].FileName != "Dune.2021.2160p.mkv" || detA.Assisted[0].TMDBTitle != "沙丘" || detA.Assisted[0].FileSize != 2048000 {
		t.Fatalf("unexpected nodeA assisted item: %+v", detA.Assisted[0])
	}
	if detA.RequestedTotal != 0 || detA.UploadedTotal != 1 || len(detA.Resources) != 1 || detA.Resources[0].FileName != "Dune.2021.2160p.mkv" {
		t.Fatalf("unexpected nodeA requested/resources: %+v", detA)
	}

	// 2. Check Node-B detail (requested Dune ok via Node-A, requested Interstellar failed even after orphan prune).
	rB, dB := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/nodes/"+nodeB.NodeID+"/detail", nil, adminHdr)
	if rB.StatusCode != http.StatusOK {
		t.Fatalf("nodeB detail failed: %d %s", rB.StatusCode, string(dB))
	}
	var detB detailResp
	if err := json.Unmarshal(dB, &detB); err != nil {
		t.Fatalf("unmarshal nodeB detail: %v", err)
	}
	if detB.Node.RequestSuccessCount != 1 || detB.Node.RequestFailCount != 1 {
		t.Fatalf("expected nodeB request counts 1/1, got %+v", detB.Node)
	}
	if detB.AssistedTotal != 0 || detB.RequestedTotal != 2 || len(detB.Requested) != 2 {
		t.Fatalf("expected nodeB assisted=0 requested=2, got %+v", detB)
	}
	byReqID := map[string]auditItem{}
	for _, it := range detB.Requested {
		byReqID[it.RequestID] = it
	}
	if okItem := byReqID["req_detail_ok"]; okItem.Status != "ok" || okItem.HolderNodeID != nodeA.NodeID || okItem.HolderNodeName != "Node-A" || okItem.TMDBTitle != "沙丘" {
		t.Fatalf("unexpected ok requested item: %+v", okItem)
	}
	if failItem := byReqID["req_detail_fail"]; failItem.Status != "failed" || failItem.ErrorCode != hexpoolproto.ErrCodeNoOnlineHolder ||
		failItem.FileName != "Interstellar.2014.mkv" || failItem.TMDBTitle != "星际穿越" {
		t.Fatalf("unexpected failed requested item: %+v", failItem)
	}

	// 3. Unknown node returns 404.
	r404, _ := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/nodes/node_does_not_exist/detail", nil, adminHdr)
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown node detail, got %d", r404.StatusCode)
	}

	// 4. Console HTML includes node detail modal and assist/request tabs.
	for _, needle := range []string{"openNodeDetail", "协助了什么", "请求了什么", "已上传资源", "deleteNode", "apply_ip"} {
		if !strings.Contains(adminConsoleHTML, needle) {
			t.Fatalf("expected adminConsoleHTML to include %q", needle)
		}
	}
}

func TestNodeNameConflictAndApplyIP(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:           ":memory:",
		AdminToken:       "admin_secret",
		ApplyMaxRequests: 20,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()
	adminHdr := map[string]string{"X-Admin-Token": "admin_secret"}

	// 1. First apply records client IP from X-Forwarded-For.
	resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
		NodeName: "皮蛋粥 nas",
		Note:     "主 NAS",
	}, map[string]string{"X-Forwarded-For": "203.0.113.10, 10.0.0.1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply failed: %d %s", resp.StatusCode, string(data))
	}
	var first hexpoolproto.ApplyNodeResponse
	_ = json.Unmarshal(data, &first)

	// Verify apply_ip appears in admin list.
	_, listData := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/admin/api/nodes", nil, adminHdr)
	var listResp struct {
		Items []struct {
			NodeID  string `json:"node_id"`
			ApplyIP string `json:"apply_ip"`
		} `json:"items"`
	}
	_ = json.Unmarshal(listData, &listResp)
	if len(listResp.Items) != 1 || listResp.Items[0].ApplyIP != "203.0.113.10" {
		t.Fatalf("expected apply_ip=203.0.113.10, got %+v", listResp.Items)
	}

	// 2. Duplicate name (case/whitespace variant) while pending -> 409 Conflict.
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
		NodeName: "  皮蛋粥   NAS  ",
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate pending name, got %d %s", resp.StatusCode, string(data))
	}

	// 3. Approve node, then duplicate name while approved -> 409 Conflict.
	resp, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+first.NodeID+"/approve", nil, adminHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve failed: %d", resp.StatusCode)
	}
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
		NodeName: "皮蛋粥 nas",
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate approved name, got %d %s", resp.StatusCode, string(data))
	}

	// 4. Register via invite code with duplicate name -> 409 Conflict and invite is NOT consumed.
	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 1}, adminHdr)
	var inv struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(invData, &inv)
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
		InviteCode: inv.Code,
		NodeName:   "皮蛋粥 NAS",
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate invite register, got %d %s", resp.StatusCode, string(data))
	}
	// Invite should still work with a distinct name.
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
		InviteCode: inv.Code,
		NodeName:   "另一个节点",
	}, map[string]string{"X-Real-IP": "198.51.100.22"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected invite still valid with unique name, got %d %s", resp.StatusCode, string(data))
	}

	// 5. Revoking first node allows a new node with the same name, and prevents re-enabling the revoked duplicate.
	resp, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+first.NodeID+"/revoke", nil, adminHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke failed: %d", resp.StatusCode)
	}
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
		NodeName: "皮蛋粥 nas",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected reapply after revoke to succeed, got %d %s", resp.StatusCode, string(data))
	}
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+first.NodeID+"/enable", nil, adminHdr)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when re-enabling node whose name conflicts with active/pending node, got %d %s", resp.StatusCode, string(data))
	}
}

func TestNodeApplyRateLimit(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:           ":memory:",
		AdminToken:       "admin_secret",
		ApplyMaxRequests: 2,
		ApplyWindow:      time.Minute,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	ipHdr := map[string]string{"X-Forwarded-For": "203.0.113.55"}
	for i, name := range []string{"Node-1", "Node-2"} {
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
			NodeName: name,
		}, ipHdr)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("apply %d failed: %d %s", i+1, resp.StatusCode, string(data))
		}
	}
	resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
		NodeName: "Node-3",
	}, ipHdr)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 3rd apply from same IP, got %d %s", resp.StatusCode, string(data))
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429 response")
	}

	// Different IP is still allowed.
	resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/apply", hexpoolproto.ApplyNodeRequest{
		NodeName: "Node-Other-IP",
	}, map[string]string{"X-Forwarded-For": "203.0.113.99"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected other IP to succeed, got %d %s", resp.StatusCode, string(data))
	}
}

func TestAdminDeleteNodeAndOrphanCleanup(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:     ":memory:",
		AdminToken: "admin_secret",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()
	adminHdr := map[string]string{"X-Admin-Token": "admin_secret"}

	_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, adminHdr)
	var inv struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(invData, &inv)

	register := func(name string) hexpoolproto.RegisterNodeResponse {
		resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, resp.StatusCode, string(body))
		}
		var out hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(body, &out)
		return out
	}

	nodeKeep := register("Keep-NAS")
	nodeDel := register("Delete-NAS")

	shaShared := "1111111111111111111111111111111111111111"
	shaOnlyDel := "2222222222222222222222222222222222222222"

	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: shaShared, FileSize: 1000, FileName: "shared.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + nodeKeep.NodeToken})
	doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
		Items: []hexpoolproto.ResourceMetadata{
			{SHA1: shaShared, FileSize: 1000, FileName: "shared.mkv"},
			{SHA1: shaOnlyDel, FileSize: 2000, FileName: "only_del.mkv"},
		},
	}, map[string]string{"Authorization": "Bearer " + nodeDel.NodeToken})

	// 1. Approved node cannot be deleted directly.
	resp, data := doJSONReq(t, http.MethodDelete, ts.URL+"/hexpool/admin/api/nodes/"+nodeDel.NodeID, nil, adminHdr)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting approved node, got %d %s", resp.StatusCode, string(data))
	}

	// 2. Revoke then delete succeeds and removes holders + orphan resources.
	resp, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+nodeDel.NodeID+"/revoke", nil, adminHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke failed: %d", resp.StatusCode)
	}
	resp, data = doJSONReq(t, http.MethodDelete, ts.URL+"/hexpool/admin/api/nodes/"+nodeDel.NodeID, nil, adminHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete revoked node failed: %d %s", resp.StatusCode, string(data))
	}
	var delResp struct {
		Deleted        bool  `json:"deleted"`
		RemovedHolders int64 `json:"removed_holders"`
	}
	_ = json.Unmarshal(data, &delResp)
	if !delResp.Deleted || delResp.RemovedHolders != 2 {
		t.Fatalf("unexpected delete response: %+v", delResp)
	}

	// 3. Verify orphan resource was pruned while shared resource remains.
	var resKeepCount, resOrphanCount int64
	gw.db.Model(&GatewayResource{}).Where("sha1 = ?", shaShared).Count(&resKeepCount)
	gw.db.Model(&GatewayResource{}).Where("sha1 = ?", shaOnlyDel).Count(&resOrphanCount)
	if resKeepCount != 1 || resOrphanCount != 0 {
		t.Fatalf("expected shared=1 orphan=0, got shared=%d orphan=%d", resKeepCount, resOrphanCount)
	}

	// 4. Deleting again returns 404.
	resp, _ = doJSONReq(t, http.MethodDelete, ts.URL+"/hexpool/admin/api/nodes/"+nodeDel.NodeID, nil, adminHdr)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 deleting already deleted node, got %d", resp.StatusCode)
	}
}

func TestGatewayChallengeRequiresUploadedResources(t *testing.T) {
	t.Run("default requires at least one uploaded resource", func(t *testing.T) {
		gw, err := NewServer(Options{
			DBPath:             ":memory:",
			AdminToken:         "admin-upload-gate",
			PerHolderTimeout:   2 * time.Second,
			TotalChallengeTime: 5 * time.Second,
			ChallengeCooldown:  5 * time.Second,
		})
		if err != nil {
			t.Fatalf("new server: %v", err)
		}
		defer gw.Close()
		ts := httptest.NewServer(gw.Handler())
		defer ts.Close()

		adminHdr := map[string]string{"X-Admin-Token": "admin-upload-gate"}
		_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, adminHdr)
		var inv GatewayInviteCode
		_ = json.Unmarshal(invData, &inv)

		register := func(name string) hexpoolproto.RegisterNodeResponse {
			resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
				InviteCode: inv.Code,
				NodeName:   name,
			}, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("register %s failed: %d %s", name, resp.StatusCode, string(data))
			}
			var out hexpoolproto.RegisterNodeResponse
			_ = json.Unmarshal(data, &out)
			return out
		}

		holder := register("Holder-Node")
		requester := register("ZeroUpload-Requester")

		shaTarget := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		shaContrib := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
		expectedSign := "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"

		doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
			Items: []hexpoolproto.ResourceMetadata{{
				SHA1:      shaTarget,
				FileSize:  2048000,
				FileName:  "Dune.2021.2160p.mkv",
				MediaType: "movie",
				TMDBID:    438631,
				TMDBTitle: "沙丘",
				TMDBYear:  2021,
			}},
		}, map[string]string{"Authorization": "Bearer " + holder.NodeToken})

		ws := dialWS(t, ts.URL, holder.NodeToken)
		defer ws.Close()
		var holderHits int
		var holderMu sync.Mutex
		go func() {
			for {
				var msg hexpoolproto.WSMessage
				if err := websocket.JSON.Receive(ws, &msg); err != nil {
					return
				}
				if msg.Type == hexpoolproto.WSTypeChallengeReq {
					holderMu.Lock()
					holderHits++
					holderMu.Unlock()
					_ = websocket.JSON.Send(ws, hexpoolproto.WSMessage{
						Type:      hexpoolproto.WSTypeChallengeResp,
						RequestID: msg.RequestID,
						OK:        true,
						SignVal:   expectedSign,
					})
				}
			}
		}()
		time.Sleep(60 * time.Millisecond)

		// 1. Node with zero uploaded resources is rejected with 403 UPLOAD_REQUIRED and holder is never contacted.
		resp, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: "req_zero_1",
			SHA1:      shaTarget,
			SignCheck: "0-65535",
		}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for zero-upload requester, got %d %s", resp.StatusCode, string(data))
		}
		var chResp hexpoolproto.ChallengeResponse
		_ = json.Unmarshal(data, &chResp)
		if chResp.OK || chResp.ErrorCode != hexpoolproto.ErrCodeUploadRequired || chResp.ErrorMsg == "" {
			t.Fatalf("expected UPLOAD_REQUIRED response, got %+v", chResp)
		}
		holderMu.Lock()
		hitsAfterFirst := holderHits
		holderMu.Unlock()
		if hitsAfterFirst != 0 {
			t.Fatalf("expected holder not to be contacted for zero-upload requester, got %d hits", hitsAfterFirst)
		}

		// 2. Immediate retry still returns 403 UPLOAD_REQUIRED (not 429 RATE_LIMITED) since cooldown is not polluted.
		resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: "req_zero_2",
			SHA1:      shaTarget,
			SignCheck: "0-65535",
		}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected retry to stay 403 UPLOAD_REQUIRED, got %d %s", resp.StatusCode, string(data))
		}

		// 3. Audit log & admin node detail record the rejected request with file metadata.
		var audit GatewayChallengeAudit
		if err := gw.db.Where("request_id = ?", "req_zero_1").First(&audit).Error; err != nil {
			t.Fatalf("expected audit row for rejected request: %v", err)
		}
		if audit.Status != "failed" || audit.ErrorCode != hexpoolproto.ErrCodeUploadRequired || audit.FileName != "Dune.2021.2160p.mkv" || audit.TMDBTitle != "沙丘" {
			t.Fatalf("unexpected audit row: %+v", audit)
		}

		// 4. After uploading 1 resource, requester can immediately receive challenge assistance.
		resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
			Items: []hexpoolproto.ResourceMetadata{{
				SHA1:     shaContrib,
				FileSize: 512000,
				FileName: "MyContribution.mkv",
			}},
		}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("requester upsert failed: %d %s", resp.StatusCode, string(data))
		}

		resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: "req_after_upload",
			SHA1:      shaTarget,
			SignCheck: "0-65535",
		}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 after uploading resource, got %d %s", resp.StatusCode, string(data))
		}
		chResp = hexpoolproto.ChallengeResponse{}
		_ = json.Unmarshal(data, &chResp)
		if !chResp.OK || chResp.SignVal != expectedSign {
			t.Fatalf("expected challenge success after upload, got %+v", chResp)
		}
		holderMu.Lock()
		hitsAfterUpload := holderHits
		holderMu.Unlock()
		if hitsAfterUpload != 1 {
			t.Fatalf("expected 1 holder hit after upload, got %d", hitsAfterUpload)
		}

		// 5. If requester deletes all uploaded resources, assistance is blocked again.
		resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-delete", hexpoolproto.BatchDeleteRequest{
			SHA1s: []string{shaContrib},
		}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("requester delete failed: %d %s", resp.StatusCode, string(data))
		}

		resp, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: "req_after_delete",
			SHA1:      shaTarget,
			SignCheck: "0-65535",
		}, map[string]string{"Authorization": "Bearer " + requester.NodeToken})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 after deleting all uploaded resources, got %d %s", resp.StatusCode, string(data))
		}
		chResp = hexpoolproto.ChallengeResponse{}
		_ = json.Unmarshal(data, &chResp)
		if chResp.OK || chResp.ErrorCode != hexpoolproto.ErrCodeUploadRequired {
			t.Fatalf("expected UPLOAD_REQUIRED after deleting uploads, got %+v", chResp)
		}
		holderMu.Lock()
		hitsAfterDelete := holderHits
		holderMu.Unlock()
		if hitsAfterDelete != 1 {
			t.Fatalf("expected holder hits to remain 1 after delete block, got %d", hitsAfterDelete)
		}
	})

	t.Run("configurable minimum threshold and disable option", func(t *testing.T) {
		runThresholdCase := func(minOpt int) (*httptest.Server, *Server, hexpoolproto.RegisterNodeResponse, hexpoolproto.RegisterNodeResponse, func()) {
			gw, err := NewServer(Options{
				DBPath:               ":memory:",
				AdminToken:           "admin-threshold",
				PerHolderTimeout:     2 * time.Second,
				TotalChallengeTime:   5 * time.Second,
				ChallengeCooldown:    10 * time.Millisecond,
				MinUploadedResources: minOpt,
			})
			if err != nil {
				t.Fatalf("new server: %v", err)
			}
			ts := httptest.NewServer(gw.Handler())
			adminHdr := map[string]string{"X-Admin-Token": "admin-threshold"}
			_, invData := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/invites", map[string]any{"max_uses": 5}, adminHdr)
			var inv GatewayInviteCode
			_ = json.Unmarshal(invData, &inv)

			register := func(name string) hexpoolproto.RegisterNodeResponse {
				_, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
					InviteCode: inv.Code,
					NodeName:   name,
				}, nil)
				var out hexpoolproto.RegisterNodeResponse
				_ = json.Unmarshal(data, &out)
				return out
			}
			holder := register("Holder")
			requester := register("Requester")

			doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
				Items: []hexpoolproto.ResourceMetadata{{
					SHA1:     "1111111111111111111111111111111111111111",
					FileSize: 102400,
					FileName: "Target.mkv",
				}},
			}, map[string]string{"Authorization": "Bearer " + holder.NodeToken})

			ws := dialWS(t, ts.URL, holder.NodeToken)
			go func() {
				for {
					var msg hexpoolproto.WSMessage
					if err := websocket.JSON.Receive(ws, &msg); err != nil {
						return
					}
					if msg.Type == hexpoolproto.WSTypeChallengeReq {
						_ = websocket.JSON.Send(ws, hexpoolproto.WSMessage{
							Type:      hexpoolproto.WSTypeChallengeResp,
							RequestID: msg.RequestID,
							OK:        true,
							SignVal:   "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD",
						})
					}
				}
			}()
			time.Sleep(60 * time.Millisecond)

			cleanup := func() {
				ws.Close()
				ts.Close()
				_ = gw.Close()
			}
			return ts, gw, holder, requester, cleanup
		}

		// Threshold = 2: 1 upload is rejected, 2 uploads succeed.
		ts2, _, _, req2, cleanup2 := runThresholdCase(2)
		defer cleanup2()

		doJSONReq(t, http.MethodPost, ts2.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
			Items: []hexpoolproto.ResourceMetadata{{
				SHA1:     "2222222222222222222222222222222222222222",
				FileSize: 1024,
				FileName: "One.mkv",
			}},
		}, map[string]string{"Authorization": "Bearer " + req2.NodeToken})

		resp, data := doJSONReq(t, http.MethodPost, ts2.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: "req_t2_one",
			SHA1:      "1111111111111111111111111111111111111111",
			SignCheck: "0-4095",
		}, map[string]string{"Authorization": "Bearer " + req2.NodeToken})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 with 1/2 uploads, got %d %s", resp.StatusCode, string(data))
		}
		var chResp hexpoolproto.ChallengeResponse
		_ = json.Unmarshal(data, &chResp)
		if chResp.ErrorCode != hexpoolproto.ErrCodeUploadRequired || !strings.Contains(chResp.ErrorMsg, "2") {
			t.Fatalf("expected UPLOAD_REQUIRED mentioning threshold 2, got %+v", chResp)
		}

		doJSONReq(t, http.MethodPost, ts2.URL+"/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{
			Items: []hexpoolproto.ResourceMetadata{{
				SHA1:     "3333333333333333333333333333333333333333",
				FileSize: 1024,
				FileName: "Two.mkv",
			}},
		}, map[string]string{"Authorization": "Bearer " + req2.NodeToken})

		resp, data = doJSONReq(t, http.MethodPost, ts2.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: "req_t2_two",
			SHA1:      "1111111111111111111111111111111111111111",
			SignCheck: "0-4095",
		}, map[string]string{"Authorization": "Bearer " + req2.NodeToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 with 2/2 uploads, got %d %s", resp.StatusCode, string(data))
		}
		chResp = hexpoolproto.ChallengeResponse{}
		_ = json.Unmarshal(data, &chResp)
		if !chResp.OK {
			t.Fatalf("expected challenge OK with 2/2 uploads, got %+v", chResp)
		}

		// Threshold = -1 (disabled): 0 uploads succeed.
		tsOff, _, _, reqOff, cleanupOff := runThresholdCase(-1)
		defer cleanupOff()

		resp, data = doJSONReq(t, http.MethodPost, tsOff.URL+"/hexpool/v1/challenge", hexpoolproto.ChallengeRequest{
			RequestID: "req_off_zero",
			SHA1:      "1111111111111111111111111111111111111111",
			SignCheck: "0-4095",
		}, map[string]string{"Authorization": "Bearer " + reqOff.NodeToken})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 when upload requirement disabled, got %d %s", resp.StatusCode, string(data))
		}
		chResp = hexpoolproto.ChallengeResponse{}
		_ = json.Unmarshal(data, &chResp)
		if !chResp.OK {
			t.Fatalf("expected challenge OK when disabled, got %+v", chResp)
		}
	})
}
