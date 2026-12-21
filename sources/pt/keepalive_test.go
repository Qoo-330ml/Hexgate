package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func buildTestPTInstance(t *testing.T, id, siteID, baseURL, token string, extra map[string]any) *ptInstance {
	t.Helper()
	if extra == nil {
		extra = map[string]any{}
	}
	extra["site_id"] = siteID
	plug := &ptPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      id,
		Name:    siteID,
		Type:    "pt",
		BaseURL: baseURL,
		Token:   token,
		Extra:   extra,
	})
	if err != nil {
		t.Fatalf("BuildInstance(%s) failed: %v", siteID, err)
	}
	inst, ok := rawInst.(*ptInstance)
	if !ok {
		t.Fatalf("expected *ptInstance, got %T", rawInst)
	}
	return inst
}

func TestKeepaliveAndCheckinMTeamManualOnlyNeverRequests(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	inst := buildTestPTInstance(t, "pt-mteam", "mteam", srv.URL, "fake-api-key", map[string]any{
		"api_url": srv.URL,
	})

	resp, err := inst.ExecuteAction(context.Background(), "keepalive", nil)
	if err != nil {
		t.Fatalf("keepalive error: %v", err)
	}
	if !resp.OK || resp.Data["status"] != "manual_only" || resp.Data["skipped"] != true {
		t.Fatalf("unexpected mteam keepalive resp: %+v", resp)
	}

	ckResp, err := inst.ExecuteAction(context.Background(), "checkin", nil)
	if err != nil {
		t.Fatalf("checkin error: %v", err)
	}
	if ckResp.OK || ckResp.Data["status"] != "unsupported" {
		t.Fatalf("unexpected mteam checkin resp: %+v", ckResp)
	}

	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("expected 0 HTTP requests for mteam manual_only, got %d", got)
	}
}

func TestKeepaliveWebVisitScenarios(t *testing.T) {
	var mode string
	var confirmed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "ok":
			if r.URL.Path != "/index.php" {
				t.Errorf("expected /index.php, got %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="usercp.php">控制面板</a><a href="logout.php">退出</a><a href="torrents.php">种子</a></body></html>`))
		case "redirect_login":
			if r.URL.Path != "/login.php" {
				http.Redirect(w, r, "/login.php?returnto=%2Findex.php", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><form action="takelogin.php"><input name="username"/></form></body></html>`))
		case "login_page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><form action="takelogin.php"><input name="username"/></form></body></html>`))
		case "cloudflare":
			w.Header().Set("Server", "cloudflare")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title></head><body>Checking your browser before accessing</body></html>`))
		case "announcement":
			if r.URL.Path == "/confirm_news.php" && r.Method == http.MethodPost {
				confirmed.Store(true)
				http.Redirect(w, r, "/index.php", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			if !confirmed.Load() {
				_, _ = w.Write([]byte(`<html><body><h2>强制公告</h2><p>请阅读完公告后点击确认，我已知悉以上公告内容</p><form method="post" action="confirm_news.php"><input type="hidden" name="id" value="99"/><input type="submit" value="确认已读"/></form></body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><body><a href="usercp.php">CP</a><a href="logout.php">Logout</a></body></html>`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	t.Run("no_cookie", func(t *testing.T) {
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "", map[string]any{"passkey": "pk123"})
		resp, err := inst.ExecuteAction(context.Background(), "keepalive", nil)
		if err != nil {
			t.Fatalf("keepalive error: %v", err)
		}
		if resp.OK || resp.Data["status"] != "no_cookie" {
			t.Fatalf("expected no_cookie, got %+v", resp)
		}
	})

	t.Run("logged_in_ok", func(t *testing.T) {
		mode = "ok"
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=1", nil)
		resp, err := inst.ExecuteAction(context.Background(), "keepalive", nil)
		if err != nil {
			t.Fatalf("keepalive error: %v", err)
		}
		if !resp.OK || resp.Data["status"] != "ok" {
			t.Fatalf("expected ok, got %+v", resp)
		}
	})

	t.Run("redirect_to_login_expired", func(t *testing.T) {
		mode = "redirect_login"
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=expired", nil)
		resp, err := inst.ExecuteAction(context.Background(), "keepalive", nil)
		if err != nil {
			t.Fatalf("keepalive error: %v", err)
		}
		if resp.OK || resp.Data["status"] != "cookie_expired" {
			t.Fatalf("expected cookie_expired, got %+v", resp)
		}
	})

	t.Run("cloudflare_challenge_aborts", func(t *testing.T) {
		mode = "cloudflare"
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=1", nil)
		resp, err := inst.ExecuteAction(context.Background(), "keepalive", nil)
		if err != nil {
			t.Fatalf("keepalive error: %v", err)
		}
		if resp.OK || resp.Data["status"] != "challenge" {
			t.Fatalf("expected challenge, got %+v", resp)
		}
	})

	t.Run("mandatory_announcement_auto_confirm", func(t *testing.T) {
		mode = "announcement"
		confirmed.Store(false)
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=1", map[string]any{
			"auto_confirm_announcement": true,
		})
		resp, err := inst.ExecuteAction(context.Background(), "keepalive", nil)
		if err != nil {
			t.Fatalf("keepalive error: %v", err)
		}
		if !resp.OK || resp.Data["status"] != "ok" || resp.Data["announcement_confirmed"] != true {
			t.Fatalf("expected ok with announcement_confirmed=true, got %+v", resp)
		}
	})
}

func TestCheckinScenarios(t *testing.T) {
	var mode string
	var formPostCount int32
	var unsupportedHits int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "unsupported":
			atomic.AddInt32(&unsupportedHits, 1)
			w.WriteHeader(http.StatusOK)
		case "html_ok":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="usercp.php">CP</a><a href="logout.php">退出</a><p>这是您的第 18 次签到，已连续签到 7 天，本次签到获得 120 个魔力值。</p></body></html>`))
		case "html_already":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="usercp.php">CP</a><a href="logout.php">退出</a><p>您今天已经签到过了，已连续签到 12 天，请勿重复签到。</p></body></html>`))
		case "pter_json":
			if r.URL.Path != "/attendance-ajax.php" {
				t.Errorf("expected /attendance-ajax.php for pter, got %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"1","message":"这是您的第 5 次签到，已连续签到 5 天，本次签到获得 50 克猫粮。"}`))
		case "captcha":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><form action="attendance.php"><img src="image.php?action=regimage"/><input name="imagestring"/></form></body></html>`))
		case "simple_form":
			w.Header().Set("Content-Type", "text/html")
			if r.Method == http.MethodPost {
				atomic.AddInt32(&formPostCount, 1)
				_, _ = w.Write([]byte(`<html><body><a href="usercp.php">CP</a><a href="logout.php">退出</a><p>签到成功，本次签到获得 88 魔力值，连续签到 3 天。</p></body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><body><a href="usercp.php">CP</a><a href="logout.php">退出</a><form method="post" action="attendance.php"><input type="hidden" name="action" value="attend"/><button type="submit">点击签到</button></form></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Run("unsupported_sites_rejected_without_http", func(t *testing.T) {
		mode = "unsupported"
		for _, sid := range []string{"hdsky", "audiences", "ssd", "ttg", "chdbits"} {
			inst := buildTestPTInstance(t, "pt-"+sid, sid, srv.URL, "c_secure_uid=1", nil)
			resp, err := inst.ExecuteAction(context.Background(), "checkin", nil)
			if err != nil {
				t.Fatalf("site %s checkin error: %v", sid, err)
			}
			if resp.OK || resp.Data["status"] != "unsupported" {
				t.Fatalf("site %s expected unsupported, got %+v", sid, resp)
			}
		}
		if got := atomic.LoadInt32(&unsupportedHits); got != 0 {
			t.Fatalf("expected 0 HTTP requests for unsupported checkin sites, got %d", got)
		}
	})

	t.Run("html_success", func(t *testing.T) {
		mode = "html_ok"
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=1", nil)
		resp, err := inst.ExecuteAction(context.Background(), "checkin", nil)
		if err != nil {
			t.Fatalf("checkin error: %v", err)
		}
		if !resp.OK || resp.Data["status"] != "ok" {
			t.Fatalf("expected ok, got %+v", resp)
		}
		if resp.Data["points_delta"] != 120 || resp.Data["consecutive_signin"] != 7 {
			t.Fatalf("expected points=120 streak=7, got %+v", resp.Data)
		}
	})

	t.Run("html_already_signed", func(t *testing.T) {
		mode = "html_already"
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=1", nil)
		resp, err := inst.ExecuteAction(context.Background(), "checkin", nil)
		if err != nil {
			t.Fatalf("checkin error: %v", err)
		}
		if !resp.OK || resp.Data["status"] != "already_signed" || resp.Data["already_signed"] != true {
			t.Fatalf("expected already_signed, got %+v", resp)
		}
		if resp.Data["consecutive_signin"] != 12 {
			t.Fatalf("expected streak=12, got %+v", resp.Data)
		}
	})

	t.Run("pter_json_ajax", func(t *testing.T) {
		mode = "pter_json"
		inst := buildTestPTInstance(t, "pt-pter", "pter", srv.URL, "c_secure_uid=1", nil)
		resp, err := inst.ExecuteAction(context.Background(), "checkin", nil)
		if err != nil {
			t.Fatalf("checkin error: %v", err)
		}
		if !resp.OK || resp.Data["status"] != "ok" || resp.Data["points_delta"] != 50 {
			t.Fatalf("expected pter ok with 50 points, got %+v", resp)
		}
	})

	t.Run("captcha_aborts_immediately", func(t *testing.T) {
		mode = "captcha"
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=1", nil)
		resp, err := inst.ExecuteAction(context.Background(), "checkin", nil)
		if err != nil {
			t.Fatalf("checkin error: %v", err)
		}
		if resp.OK || resp.Data["status"] != "challenge" {
			t.Fatalf("expected challenge, got %+v", resp)
		}
	})

	t.Run("simple_captcha_free_form_submit", func(t *testing.T) {
		mode = "simple_form"
		atomic.StoreInt32(&formPostCount, 0)
		inst := buildTestPTInstance(t, "pt-ourbits", "ourbits", srv.URL, "c_secure_uid=1", nil)
		resp, err := inst.ExecuteAction(context.Background(), "checkin", nil)
		if err != nil {
			t.Fatalf("checkin error: %v", err)
		}
		if !resp.OK || resp.Data["status"] != "ok" || resp.Data["points_delta"] != 88 || resp.Data["consecutive_signin"] != 3 {
			t.Fatalf("expected form checkin ok, got %+v", resp)
		}
		if got := atomic.LoadInt32(&formPostCount); got != 1 {
			t.Fatalf("expected 1 form POST, got %d", got)
		}
	})
}
