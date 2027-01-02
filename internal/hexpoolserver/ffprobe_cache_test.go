package hexpoolserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func strPtr(s string) *string { return &s }
func i64Ptr(v int64) *int64   { return &v }

func makeMinimalFFProbeMedia(fileSize int64) hexpoolproto.FFProbeMedia {
	return hexpoolproto.FFProbeMedia{
		Container:     strPtr("matroska,webm"),
		SourceSize:    i64Ptr(fileSize),
		DurationTicks: i64Ptr(52290000000),
		Streams: []hexpoolproto.FFProbeStream{
			{
				StreamIndex: 0,
				StreamType:  "VIDEO",
				Codec:       strPtr("hevc"),
				Details:     map[string]any{"width": 1920, "height": 1080},
			},
		},
	}
}

func makeRichFFProbeMedia(fileSize int64) hexpoolproto.FFProbeMedia {
	return hexpoolproto.FFProbeMedia{
		Container:     strPtr("matroska,webm"),
		SourceSize:    i64Ptr(fileSize),
		DurationTicks: i64Ptr(52290000000),
		Bitrate:       i64Ptr(7967332),
		Streams: []hexpoolproto.FFProbeStream{
			{
				StreamIndex: 0,
				StreamType:  "VIDEO",
				Codec:       strPtr("hevc"),
				IsDefault:   true,
				Details: map[string]any{
					"width":          3840,
					"height":         2160,
					"bitDepth":       10,
					"videoRange":     "HDR",
					"videoRangeType": "HDR10",
					"frameRate":      23.976,
				},
			},
			{
				StreamIndex: 1,
				StreamType:  "AUDIO",
				Codec:       strPtr("eac3"),
				Language:    strPtr("chi"),
				Title:       strPtr("Mandarin 5.1"),
				IsDefault:   true,
				Details: map[string]any{
					"channels":   6,
					"sampleRate": 48000,
					"bitrate":    640000,
				},
			},
			{
				StreamIndex: 2,
				StreamType:  "AUDIO",
				Codec:       strPtr("truehd"),
				Language:    strPtr("eng"),
				Title:       strPtr("English Atmos"),
				Details: map[string]any{
					"channels":   8,
					"sampleRate": 48000,
				},
			},
			{
				StreamIndex: 3,
				StreamType:  "SUBTITLE",
				Codec:       strPtr("subrip"),
				Language:    strPtr("chi"),
				Title:       strPtr("Simplified Chinese"),
				Details: map[string]any{
					"isTextSubtitleStream": true,
				},
			},
		},
	}
}

func registerTestNodes(t *testing.T, tsURL, adminToken string, names ...string) []hexpoolproto.RegisterNodeResponse {
	t.Helper()
	resp, invData := doJSONReq(t, http.MethodPost, tsURL+"/hexpool/admin/api/invites", map[string]any{
		"max_uses": len(names) + 2,
	}, map[string]string{"X-Admin-Token": adminToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create invite failed: %d %s", resp.StatusCode, string(invData))
	}
	var inv GatewayInviteCode
	_ = json.Unmarshal(invData, &inv)

	out := make([]hexpoolproto.RegisterNodeResponse, 0, len(names))
	for _, name := range names {
		r, d := doJSONReq(t, http.MethodPost, tsURL+"/hexpool/v1/nodes/register", hexpoolproto.RegisterNodeRequest{
			InviteCode: inv.Code,
			NodeName:   name,
		}, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("register %s failed: %d %s", name, r.StatusCode, string(d))
		}
		var n hexpoolproto.RegisterNodeResponse
		_ = json.Unmarshal(d, &n)
		out = append(out, n)
	}
	return out
}

func doRawReq(t *testing.T, method, url string, body []byte, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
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

func TestFFProbeAuthAndDecoupling(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:               ":memory:",
		AdminToken:           "admin-tok",
		MinUploadedResources: 5, // High challenge threshold must NOT affect ffprobe endpoints
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	nodes := registerTestNodes(t, ts.URL, "admin-tok", "Approved-ZeroUpload", "Revoked-Node")
	approved := nodes[0]
	revoked := nodes[1]

	// Revoke second node
	resp, _ := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+revoked.NodeID+"/revoke", nil, map[string]string{
		"X-Admin-Token": "admin-tok",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke failed: %d", resp.StatusCode)
	}

	// Simulate a pending node that happens to hold a token in DB
	pendingTok := "hpt_pending_test_token_123456"
	if err := gw.db.Create(&GatewayNode{
		NodeID:        "node_pending_ff",
		NodeName:      "Pending-Node",
		Status:        hexpoolproto.NodeStatusPending,
		NodeTokenHash: hashSecret(pendingTok),
	}).Error; err != nil {
		t.Fatalf("create pending node: %v", err)
	}

	sha := "BC62053D52E4EAF09D126BE37F7F364E8B8A1078"
	submitBody := hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items: []hexpoolproto.FFProbeSubmitItem{{
			SHA1:     sha,
			FileSize: 5207647846,
			Media:    makeRichFFProbeMedia(5207647846),
		}},
	}

	// 1. Unauthenticated requests -> 401
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/hexpool/v1/ffprobe/stats", nil},
		{http.MethodGet, "/hexpool/v1/ffprobe/lookup?sha1=" + sha, nil},
		{http.MethodPost, "/hexpool/v1/ffprobe/batch-lookup", hexpoolproto.FFProbeBatchLookupRequest{Items: []hexpoolproto.FFProbeBatchLookupItem{{SHA1: sha}}}},
		{http.MethodPost, "/hexpool/v1/ffprobe/submit", submitBody},
	} {
		r, _ := doJSONReq(t, tc.method, ts.URL+tc.path, tc.body, nil)
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthenticated %s %s, got %d", tc.method, tc.path, r.StatusCode)
		}
	}

	// 2. Revoked node -> 403
	for _, path := range []string{"/hexpool/v1/ffprobe/stats", "/hexpool/v1/ffprobe/lookup?sha1=" + sha} {
		r, _ := doJSONReq(t, http.MethodGet, ts.URL+path, nil, map[string]string{"Authorization": "Bearer " + revoked.NodeToken})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for revoked node on %s, got %d", path, r.StatusCode)
		}
	}
	r, _ := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", submitBody, map[string]string{"Authorization": "Bearer " + revoked.NodeToken})
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for revoked submit, got %d", r.StatusCode)
	}

	// 3. Pending node cannot lookup or submit when FFProbeAllowPendingRead=false
	r, _ = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1="+sha, nil, map[string]string{"Authorization": "Bearer " + pendingTok})
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for pending lookup by default, got %d", r.StatusCode)
	}
	r, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", submitBody, map[string]string{"Authorization": "Bearer " + pendingTok})
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for pending submit, got %d", r.StatusCode)
	}

	// 4. Approved node with ZERO uploaded resources & offline WS succeeds across all ffprobe endpoints
	authHdr := map[string]string{"Authorization": "Bearer " + approved.NodeToken}
	r, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", submitBody, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("approved zero-upload submit failed: %d %s", r.StatusCode, string(data))
	}
	var subResp hexpoolproto.FFProbeSubmitResponse
	_ = json.Unmarshal(data, &subResp)
	if subResp.Inserted != 1 {
		t.Fatalf("expected 1 inserted, got %+v", subResp)
	}

	r, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1="+sha, nil, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("approved zero-upload lookup failed: %d %s", r.StatusCode, string(data))
	}
	r, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/stats", nil, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("approved zero-upload stats failed: %d %s", r.StatusCode, string(data))
	}
	var stats hexpoolproto.FFProbeStatsResponse
	_ = json.Unmarshal(data, &stats)
	if stats.TotalRecords != 1 || stats.SchemaVersion != 1 || stats.ProtocolVersion != "v1" {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// 5. Optional flags: PublicStats + AllowPendingRead (submit still strictly forbidden for pending)
	gw.ffprobePublicStats = true
	gw.ffprobeAllowPendingRead = true

	r, _ = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/stats", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for public stats, got %d", r.StatusCode)
	}
	r, _ = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1="+sha, nil, map[string]string{"Authorization": "Bearer " + pendingTok})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for pending lookup when allowed, got %d", r.StatusCode)
	}
	r, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", submitBody, map[string]string{"Authorization": "Bearer " + pendingTok})
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected pending submit to remain 403 even when allowPendingRead=true, got %d", r.StatusCode)
	}
}

func TestFFProbeCaseNormalizationAndSizeGuard(t *testing.T) {
	gw, err := NewServer(Options{DBPath: ":memory:", AdminToken: "admin-tok"})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	node := registerTestNodes(t, ts.URL, "admin-tok", "Node-1")[0]
	authHdr := map[string]string{"Authorization": "Bearer " + node.NodeToken}

	lowerSHA := "bc62053d52e4eaf09d126be37f7f364e8b8a1078"
	upperSHA := strings.ToUpper(lowerSHA)
	const fileSize int64 = 5207647846

	r, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items: []hexpoolproto.FFProbeSubmitItem{{
			SHA1:     lowerSHA,
			FileSize: fileSize,
			Media:    makeMinimalFFProbeMedia(fileSize),
		}},
	}, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("submit failed: %d %s", r.StatusCode, string(data))
	}
	var subResp hexpoolproto.FFProbeSubmitResponse
	_ = json.Unmarshal(data, &subResp)
	if subResp.Inserted != 1 || len(subResp.Details) != 1 || subResp.Details[0].SHA1 != upperSHA {
		t.Fatalf("expected normalized uppercase sha1 detail, got %+v", subResp)
	}

	// Uppercase lookup + exact size -> hit
	r, data = doJSONReq(t, http.MethodGet, fmt.Sprintf("%s/hexpool/v1/ffprobe/lookup?sha1=%s&size=%d", ts.URL, upperSHA, fileSize), nil, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected hit, got %d %s", r.StatusCode, string(data))
	}
	var lookResp hexpoolproto.FFProbeLookupResponse
	_ = json.Unmarshal(data, &lookResp)
	if !lookResp.Hit || lookResp.SHA1 != upperSHA || lookResp.Media == nil || len(lookResp.Media.Streams) != 1 {
		t.Fatalf("unexpected lookup response: %+v", lookResp)
	}

	// Within 4096-byte tolerance -> hit
	r, _ = doJSONReq(t, http.MethodGet, fmt.Sprintf("%s/hexpool/v1/ffprobe/lookup?sha1=%s&size=%d", ts.URL, lowerSHA, fileSize+4096), nil, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected hit within 4096B tolerance, got %d", r.StatusCode)
	}

	// Exceeding 4096-byte tolerance -> 404 Not Found
	r, data = doJSONReq(t, http.MethodGet, fmt.Sprintf("%s/hexpool/v1/ffprobe/lookup?sha1=%s&size=%d", ts.URL, upperSHA, fileSize+4097), nil, authHdr)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on size mismatch, got %d %s", r.StatusCode, string(data))
	}
	var missResp hexpoolproto.FFProbeLookupResponse
	_ = json.Unmarshal(data, &missResp)
	if missResp.Hit || missResp.ErrorCode != hexpoolproto.ErrCodeNotFound {
		t.Fatalf("unexpected mismatch response: %+v", missResp)
	}

	// Invalid sha1 -> 400 INVALID_SHA1
	r, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1=not-a-sha1", nil, authHdr)
	if r.StatusCode != http.StatusBadRequest || !strings.Contains(string(data), hexpoolproto.ErrCodeInvalidSHA1) {
		t.Fatalf("expected 400 INVALID_SHA1, got %d %s", r.StatusCode, string(data))
	}

	// Non-positive size -> 400
	r, _ = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1="+upperSHA+"&size=-10", nil, authHdr)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative size, got %d", r.StatusCode)
	}
}

func TestFFProbeSanitizationAndRejection(t *testing.T) {
	gw, err := NewServer(Options{DBPath: ":memory:", AdminToken: "admin-tok"})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	node := registerTestNodes(t, ts.URL, "admin-tok", "Sanitize-Node")[0]
	authHdr := map[string]string{"Authorization": "Bearer " + node.NodeToken}

	validSHA := "1111111111111111111111111111111111111111"
	thumbSHA := "2222222222222222222222222222222222222222"
	unknownSHA := "3333333333333333333333333333333333333333"
	zeroDurSHA := "4444444444444444444444444444444444444444"
	subOnlySHA := "5555555555555555555555555555555555555555"
	tooManySHA := "6666666666666666666666666666666666666666"
	oversizeSHA := "7777777777777777777777777777777777777777"

	// Build 129 streams payload
	tooManyStreams := make([]hexpoolproto.FFProbeStream, 129)
	for i := range tooManyStreams {
		tooManyStreams[i] = hexpoolproto.FFProbeStream{StreamIndex: i, StreamType: "AUDIO", Codec: strPtr("aac"), Details: map[string]any{}}
	}

	// Build > 64 KiB canonical JSON payload (120 streams * ~650 bytes title/codec/language)
	bigStreams := make([]hexpoolproto.FFProbeStream, 120)
	longTitle := strings.Repeat("T", 250)
	longLang := strings.Repeat("L", 250)
	longCodec := strings.Repeat("C", 150)
	for i := range bigStreams {
		bigStreams[i] = hexpoolproto.FFProbeStream{
			StreamIndex: i,
			StreamType:  "AUDIO",
			Codec:       strPtr(longCodec),
			Language:    strPtr(longLang),
			Title:       strPtr(longTitle),
			Details:     map[string]any{"channels": 6},
		}
	}

	// Send mixed batch with 1 valid (having extra non-whitelisted details & unsorted streams) + 6 invalid items
	rawPayload := fmt.Sprintf(`{
		"schema_version": 1,
		"items": [
			{
				"sha1": %q,
				"file_size": 1000000,
				"media": {
					"container": "matroska,webm",
					"sourceSize": 1000000,
					"durationTicks": 36000000000,
					"bitrate": 4000000,
					"streams": [
						{
							"streamIndex": 2,
							"streamType": "AUDIO",
							"codec": "eac3",
							"language": "chi",
							"title": "Mandarin\u0007 5.1",
							"isDefault": true,
							"isForced": false,
							"details": {
								"channels": 6,
								"secretPickCode": "SHOULD_BE_STRIPPED",
								"filePath": "/mnt/private/movie.mkv"
							}
						},
						{
							"streamIndex": 0,
							"streamType": "VIDEO",
							"codec": "hevc",
							"isDefault": true,
							"isForced": false,
							"details": {
								"width": 3840,
								"height": 2160,
								"nestedObj": {"bad": true},
								"cookies": "uid=123"
							}
						}
					]
				}
			},
			{
				"sha1": %q,
				"file_size": 1000000,
				"media": {
					"container": "mp4",
					"durationTicks": 36000000000,
					"thumbnailJpegBase64": "/9j/4AAQSkZJRg==",
					"streams": [{"streamIndex": 0, "streamType": "VIDEO", "details": {}}]
				}
			},
			{
				"sha1": %q,
				"file_size": 1000000,
				"media": {
					"container": "mp4",
					"durationTicks": 36000000000,
					"filePath": "/secret/path.mkv",
					"streams": [{"streamIndex": 0, "streamType": "VIDEO", "details": {}}]
				}
			},
			{
				"sha1": %q,
				"file_size": 1000000,
				"media": {
					"container": "mp4",
					"durationTicks": 0,
					"streams": [{"streamIndex": 0, "streamType": "VIDEO", "details": {}}]
				}
			},
			{
				"sha1": %q,
				"file_size": 1000000,
				"media": {
					"container": "matroska",
					"durationTicks": 36000000000,
					"streams": [{"streamIndex": 0, "streamType": "SUBTITLE", "details": {}}]
				}
			}
		]
	}`, validSHA, thumbSHA, unknownSHA, zeroDurSHA, subOnlySHA)

	r, data := doRawReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", []byte(rawPayload), authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("mixed submit failed: %d %s", r.StatusCode, string(data))
	}
	var subResp hexpoolproto.FFProbeSubmitResponse
	_ = json.Unmarshal(data, &subResp)
	if subResp.Inserted != 1 || subResp.Rejected != 4 {
		t.Fatalf("expected 1 inserted + 4 rejected, got %+v", subResp)
	}
	if !strings.Contains(subResp.Details[1].Reason, "thumbnail") {
		t.Fatalf("expected thumbnail rejection reason, got %+v", subResp.Details[1])
	}

	// Verify >128 streams and >64KiB canonical JSON are rejected
	r, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items: []hexpoolproto.FFProbeSubmitItem{
			{
				SHA1:     tooManySHA,
				FileSize: 1000000,
				Media: hexpoolproto.FFProbeMedia{
					Container:     strPtr("matroska"),
					DurationTicks: i64Ptr(10000000),
					Streams:       tooManyStreams,
				},
			},
			{
				SHA1:     oversizeSHA,
				FileSize: 1000000,
				Media: hexpoolproto.FFProbeMedia{
					Container:     strPtr("matroska"),
					DurationTicks: i64Ptr(10000000),
					Streams:       bigStreams,
				},
			},
		},
	}, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 partial settlement, got %d %s", r.StatusCode, string(data))
	}
	_ = json.Unmarshal(data, &subResp)
	if subResp.Rejected != 2 {
		t.Fatalf("expected 2 rejected (tooManyStreams + oversize payload), got %+v", subResp)
	}

	// Verify stored valid record had non-whitelisted details stripped, control chars stripped, and streams sorted
	r, data = doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1="+validSHA, nil, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("lookup valid record failed: %d %s", r.StatusCode, string(data))
	}
	bodyStr := string(data)
	for _, forbidden := range []string{"secretPickCode", "filePath", "nestedObj", "cookies", "SHOULD_BE_STRIPPED", "thumbnailJpegBase64"} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("lookup leaked stripped field %q: %s", forbidden, bodyStr)
		}
	}
	var lookResp hexpoolproto.FFProbeLookupResponse
	_ = json.Unmarshal(data, &lookResp)
	if lookResp.Media == nil || len(lookResp.Media.Streams) != 2 {
		t.Fatalf("unexpected media: %+v", lookResp)
	}
	if lookResp.Media.Streams[0].StreamIndex != 0 || lookResp.Media.Streams[1].StreamIndex != 2 {
		t.Fatalf("expected streams sorted by streamIndex, got %+v", lookResp.Media.Streams)
	}
	if lookResp.Media.Streams[1].Title == nil || *lookResp.Media.Streams[1].Title != "Mandarin 5.1" {
		t.Fatalf("expected control char stripped from title, got %+v", lookResp.Media.Streams[1].Title)
	}

	// Oversized HTTP body (>64 KiB on batch-lookup) -> 413
	hugeBody := bytes.Repeat([]byte("a"), int(hexpoolproto.FFProbeMaxLookupBodyBytes)+16)
	r, _ = doRawReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/batch-lookup", hugeBody, authHdr)
	if r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized batch-lookup body, got %d", r.StatusCode)
	}
}

func TestFFProbeArbitrationAndConsensusLock(t *testing.T) {
	gw, err := NewServer(Options{DBPath: ":memory:", AdminToken: "admin-tok"})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	nodes := registerTestNodes(t, ts.URL, "admin-tok", "Node-A", "Node-B", "Node-C", "Node-D")
	auth := func(idx int) map[string]string {
		return map[string]string{"Authorization": "Bearer " + nodes[idx].NodeToken}
	}

	const fileSize int64 = 8000000000
	shaConsensus := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	rich := makeRichFFProbeMedia(fileSize)

	submit := func(nodeIdx int, sha string, sz int64, media hexpoolproto.FFProbeMedia) hexpoolproto.FFProbeSubmitResponse {
		r, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
			SchemaVersion: 1,
			Items:         []hexpoolproto.FFProbeSubmitItem{{SHA1: sha, FileSize: sz, Media: media}},
		}, auth(nodeIdx))
		if r.StatusCode != http.StatusOK {
			t.Fatalf("submit failed: %d %s", r.StatusCode, string(data))
		}
		var out hexpoolproto.FFProbeSubmitResponse
		_ = json.Unmarshal(data, &out)
		return out
	}

	// 1. Node A inserts
	res := submit(0, shaConsensus, fileSize, rich)
	if res.Inserted != 1 {
		t.Fatalf("expected inserted=1, got %+v", res)
	}

	// 2. Node A repeats identical submit -> skipped (cannot self-inflate confirm_count)
	res = submit(0, shaConsensus, fileSize, rich)
	if res.Skipped != 1 {
		t.Fatalf("expected same-node repeat to be skipped, got %+v", res)
	}

	// 3. Node B submits identical content with streams in reversed order -> canonical hash matches -> confirmed (2)
	richReversed := makeRichFFProbeMedia(fileSize)
	for i, j := 0, len(richReversed.Streams)-1; i < j; i, j = i+1, j-1 {
		richReversed.Streams[i], richReversed.Streams[j] = richReversed.Streams[j], richReversed.Streams[i]
	}
	res = submit(1, shaConsensus, fileSize, richReversed)
	if res.Confirmed != 1 {
		t.Fatalf("expected node B to confirm canonical match, got %+v", res)
	}

	// 4. Node C submits -> confirmed (3)
	res = submit(2, shaConsensus, fileSize, rich)
	if res.Confirmed != 1 {
		t.Fatalf("expected node C to confirm, got %+v", res)
	}

	// Verify stats reports 1 total & 1 confirmed
	_, statsData := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/stats", nil, auth(0))
	var stats hexpoolproto.FFProbeStatsResponse
	_ = json.Unmarshal(statsData, &stats)
	if stats.TotalRecords != 1 || stats.ConfirmedRecords != 1 {
		t.Fatalf("expected 1 total & 1 confirmed, got %+v", stats)
	}

	// 5. Node D tries to overwrite with low-score degraded probe -> skipped
	res = submit(3, shaConsensus, fileSize, makeMinimalFFProbeMedia(fileSize))
	if res.Skipped != 1 {
		t.Fatalf("expected low-score overwrite to be skipped, got %+v", res)
	}

	// 6. Node D tries to submit mismatched file_size against confirmed record -> rejected
	res = submit(3, shaConsensus, fileSize+99999, rich)
	if res.Rejected != 1 || len(res.Details) != 1 || res.Details[0].Reason != "size_mismatch_with_confirmed_record" {
		t.Fatalf("expected size_mismatch_with_confirmed_record rejection, got %+v", res)
	}

	// 7. Upgrade test: low-score record gets upgraded by higher-score record
	shaUpgrade := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	low := makeMinimalFFProbeMedia(fileSize)
	res = submit(0, shaUpgrade, fileSize, low)
	if res.Inserted != 1 {
		t.Fatalf("expected insert for shaUpgrade, got %+v", res)
	}
	res = submit(1, shaUpgrade, fileSize, rich)
	if res.Upgraded != 1 {
		t.Fatalf("expected upgrade when rich score > minimal score, got %+v", res)
	}

	// 8. Consensus lock blocks small-delta overwrite (+40 bitrate only <= +150 threshold) when confirm_count >= 3
	shaLocked := "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	base := makeMinimalFFProbeMedia(fileSize)
	_ = submit(0, shaLocked, fileSize, base)
	_ = submit(1, shaLocked, fileSize, base)
	_ = submit(2, shaLocked, fileSize, base)

	slightlyBetter := makeMinimalFFProbeMedia(fileSize)
	slightlyBetter.Bitrate = i64Ptr(5000000) // +40 score (<= 150 threshold)
	res = submit(3, shaLocked, fileSize, slightlyBetter)
	if res.Skipped != 1 {
		t.Fatalf("expected consensus lock to skip small +40 score delta, got %+v", res)
	}

	// Whereas a full rich record (delta >> 150) breaks consensus lock and upgrades
	res = submit(3, shaLocked, fileSize, rich)
	if res.Upgraded != 1 {
		t.Fatalf("expected dramatic quality jump (>150) to upgrade locked minimal record, got %+v", res)
	}
}

func TestFFProbeBatchBoundariesAndDedup(t *testing.T) {
	gw, err := NewServer(Options{DBPath: ":memory:", AdminToken: "admin-tok"})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	node := registerTestNodes(t, ts.URL, "admin-tok", "Batch-Node")[0]
	authHdr := map[string]string{"Authorization": "Bearer " + node.NodeToken}

	sha1 := "1010101010101010101010101010101010101010"
	sha2 := "2020202020202020202020202020202020202020"
	sha3 := "3030303030303030303030303030303030303030"

	// Insert sha1 and sha2
	r, _ := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items: []hexpoolproto.FFProbeSubmitItem{
			{SHA1: sha1, FileSize: 100000, Media: makeMinimalFFProbeMedia(100000)},
			{SHA1: sha2, FileSize: 200000, Media: makeRichFFProbeMedia(200000)},
		},
	}, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("seed submit failed: %d", r.StatusCode)
	}

	// batch-lookup > 100 -> 400
	over100 := make([]hexpoolproto.FFProbeBatchLookupItem, 101)
	for i := range over100 {
		over100[i] = hexpoolproto.FFProbeBatchLookupItem{SHA1: sha1}
	}
	r, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/batch-lookup", hexpoolproto.FFProbeBatchLookupRequest{Items: over100}, authHdr)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for >100 batch-lookup, got %d", r.StatusCode)
	}

	// submit > 20 -> 400
	over20 := make([]hexpoolproto.FFProbeSubmitItem, 21)
	for i := range over20 {
		over20[i] = hexpoolproto.FFProbeSubmitItem{SHA1: sha1, FileSize: 100000, Media: makeMinimalFFProbeMedia(100000)}
	}
	r, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items:         over20,
	}, authHdr)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for >20 submit, got %d", r.StatusCode)
	}

	// unsupported schema_version -> 400
	r, data := doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 99,
		Items:         []hexpoolproto.FFProbeSubmitItem{{SHA1: sha1, FileSize: 100000, Media: makeMinimalFFProbeMedia(100000)}},
	}, authHdr)
	if r.StatusCode != http.StatusBadRequest || !strings.Contains(string(data), hexpoolproto.ErrCodeUnsupportedSchema) {
		t.Fatalf("expected 400 UNSUPPORTED_SCHEMA, got %d %s", r.StatusCode, string(data))
	}

	// Mixed batch-lookup with duplicate case-variant sha1, size-mismatched sha2, and missing sha3
	r, data = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/batch-lookup", hexpoolproto.FFProbeBatchLookupRequest{
		Items: []hexpoolproto.FFProbeBatchLookupItem{
			{SHA1: strings.ToLower(sha1), FileSize: 100000},
			{SHA1: sha1, FileSize: 100000},
			{SHA1: sha2, FileSize: 999999}, // size mismatch -> missed
			{SHA1: sha3},                   // nonexistent -> missed
		},
	}, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("batch-lookup failed: %d %s", r.StatusCode, string(data))
	}
	var batchResp hexpoolproto.FFProbeBatchLookupResponse
	_ = json.Unmarshal(data, &batchResp)
	if len(batchResp.Results) != 1 {
		t.Fatalf("expected 1 hit in results, got %+v", batchResp)
	}
	if _, ok := batchResp.Results[sha1]; !ok {
		t.Fatalf("expected %s in results, got %+v", sha1, batchResp.Results)
	}
	if len(batchResp.Missed) != 2 || batchResp.Missed[0] != sha2 || batchResp.Missed[1] != sha3 {
		t.Fatalf("expected missed=[sha2, sha3], got %+v", batchResp.Missed)
	}
}

func TestFFProbeBloomColdReloadAcrossRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "hexpool-ffprobe.db")

	// Server instance 1
	gw1, err := NewServer(Options{DBPath: dbPath, AdminToken: "admin-tok"})
	if err != nil {
		t.Fatalf("new server 1: %v", err)
	}
	ts1 := httptest.NewServer(gw1.Handler())
	node := registerTestNodes(t, ts1.URL, "admin-tok", "Persist-Node")[0]
	authHdr := map[string]string{"Authorization": "Bearer " + node.NodeToken}

	shaA := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA1"
	shaB := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB2"
	shaC := "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC3"

	r, _ := doJSONReq(t, http.MethodPost, ts1.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items:         []hexpoolproto.FFProbeSubmitItem{{SHA1: shaA, FileSize: 123456, Media: makeRichFFProbeMedia(123456)}},
	}, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("seed submit failed: %d", r.StatusCode)
	}
	ts1.Close()
	if err := gw1.Close(); err != nil {
		t.Fatalf("close server 1: %v", err)
	}

	// Server instance 2 reopens the same SQLite DB -> Bloom filter cold-loads shaA
	gw2, err := NewServer(Options{DBPath: dbPath, AdminToken: "admin-tok"})
	if err != nil {
		t.Fatalf("new server 2: %v", err)
	}
	defer gw2.Close()
	ts2 := httptest.NewServer(gw2.Handler())
	defer ts2.Close()

	if !gw2.ffprobeBloom.mightContain(shaA) {
		t.Fatal("expected cold-loaded Bloom filter to contain shaA")
	}

	r, _ = doJSONReq(t, http.MethodGet, ts2.URL+"/hexpool/v1/ffprobe/lookup?sha1="+shaA, nil, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected shaA hit after restart, got %d", r.StatusCode)
	}
	r, _ = doJSONReq(t, http.MethodGet, ts2.URL+"/hexpool/v1/ffprobe/lookup?sha1="+shaB, nil, authHdr)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("expected shaB miss after restart, got %d", r.StatusCode)
	}

	// Newly submitted shaC immediately updates Bloom filter and hits
	r, _ = doJSONReq(t, http.MethodPost, ts2.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items:         []hexpoolproto.FFProbeSubmitItem{{SHA1: shaC, FileSize: 654321, Media: makeMinimalFFProbeMedia(654321)}},
	}, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("submit shaC failed: %d", r.StatusCode)
	}
	r, _ = doJSONReq(t, http.MethodGet, ts2.URL+"/hexpool/v1/ffprobe/lookup?sha1="+shaC, nil, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected shaC hit immediately after submit, got %d", r.StatusCode)
	}
}

func TestFFProbeRateLimitingAndDailyQuota(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:                  ":memory:",
		AdminToken:              "admin-tok",
		FFProbeLookupRPS:        0.01,
		FFProbeLookupBurst:      2,
		FFProbeSubmitRPS:        100,
		FFProbeSubmitBurst:      100,
		FFProbeSubmitDailyLimit: 2,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	node := registerTestNodes(t, ts.URL, "admin-tok", "Rate-Node")[0]
	authHdr := map[string]string{"Authorization": "Bearer " + node.NodeToken}
	sha := "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD1"

	// First 2 lookups consume burst; 3rd returns 429 RATE_LIMITED with Retry-After
	for i := 0; i < 2; i++ {
		r, _ := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1="+sha, nil, authHdr)
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("lookup %d expected 404, got %d", i, r.StatusCode)
		}
	}
	r, data := doJSONReq(t, http.MethodGet, ts.URL+"/hexpool/v1/ffprobe/lookup?sha1="+sha, nil, authHdr)
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" || !strings.Contains(string(data), hexpoolproto.ErrCodeRateLimited) {
		t.Fatalf("expected 429 RATE_LIMITED with Retry-After, got %d hdr=%q body=%s", r.StatusCode, r.Header.Get("Retry-After"), string(data))
	}

	// Daily submit quota = 2 items: first batch of 2 succeeds, next batch of 1 returns 429
	r, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items: []hexpoolproto.FFProbeSubmitItem{
			{SHA1: "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD1", FileSize: 1000, Media: makeMinimalFFProbeMedia(1000)},
			{SHA1: "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD2", FileSize: 1000, Media: makeMinimalFFProbeMedia(1000)},
		},
	}, authHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("first submit within daily quota failed: %d", r.StatusCode)
	}
	r, _ = doJSONReq(t, http.MethodPost, ts.URL+"/hexpool/v1/ffprobe/submit", hexpoolproto.FFProbeSubmitRequest{
		SchemaVersion: 1,
		Items: []hexpoolproto.FFProbeSubmitItem{
			{SHA1: "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD3", FileSize: 1000, Media: makeMinimalFFProbeMedia(1000)},
		},
	}, authHdr)
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when exceeding daily submit quota, got %d", r.StatusCode)
	}
}
