package hexpoolserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdminHiddenRootAndPasswordGate(t *testing.T) {
	gw, err := NewServer(Options{
		DBPath:           ":memory:",
		AdminToken:       "api-secret-tok",
		AdminUsername:    "admin",
		AdminPassword:    "InitPass1234!",
		LoginMaxFailures: 3,
		LoginWindow:      time.Minute,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gw.Close()

	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	// 1. Root "/" must return 404 to keep admin hidden on public domains.
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected GET / to return 404, got %d", resp.StatusCode)
	}

	// 2. /healthz should not expose online_nodes count anonymously.
	resp, err = http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	healthBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(healthBody), "online_nodes") {
		t.Fatalf("unexpected /healthz response: status=%d body=%s", resp.StatusCode, string(healthBody))
	}

	// 3. Unauthenticated GET /admin must only render login page, zero console HTML.
	resp, err = http.Get(ts.URL + "/admin")
	if err != nil {
		t.Fatalf("GET /admin: %v", err)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /admin login page, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing security headers on /admin: %+v", resp.Header)
	}
	loginStr := string(loginHTML)
	if !strings.Contains(loginStr, "私密网关登录") {
		t.Fatalf("expected login page title in unauthenticated /admin")
	}
	for _, leaked := range []string{"节点审批与管理", "一次性邀请码", "算签中转审计"} {
		if strings.Contains(loginStr, leaked) {
			t.Fatalf("unauthenticated /admin leaked console fragment %q", leaked)
		}
	}

	// 4. Unauthenticated admin API must return 401.
	resp, err = http.Get(ts.URL + "/hexpool/admin/api/overview")
	if err != nil {
		t.Fatalf("GET overview unauth: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated overview, got %d", resp.StatusCode)
	}

	// 5. Brute-force rate limiter triggers 429 after LoginMaxFailures wrong attempts.
	badClient := &http.Client{}
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/hexpool/admin/api/login", bytes.NewBufferString(`{"username":"admin","password":"wrong"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		r, err := badClient.Do(req)
		if err != nil {
			t.Fatalf("login attempt %d: %v", i, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i, r.StatusCode)
		}
	}
	req429, _ := http.NewRequest(http.MethodPost, ts.URL+"/hexpool/admin/api/login", bytes.NewBufferString(`{"username":"admin","password":"wrong"}`))
	req429.Header.Set("Content-Type", "application/json")
	req429.Header.Set("X-Forwarded-For", "203.0.113.9")
	r429, err := badClient.Do(req429)
	if err != nil {
		t.Fatalf("4th login attempt: %v", err)
	}
	r429.Body.Close()
	if r429.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 rate limit, got %d", r429.StatusCode)
	}

	// 6. Valid login sets HttpOnly cookie (and Secure when X-Forwarded-Proto=https).
	jarA, _ := cookiejar.New(nil)
	clientA := &http.Client{Jar: jarA}
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/hexpool/admin/api/login", bytes.NewBufferString(`{"username":"admin","password":"InitPass1234!"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	loginResp, err := clientA.Do(loginReq)
	if err != nil {
		t.Fatalf("valid login: %v", err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid login, got %d", loginResp.StatusCode)
	}
	var sessionCookie *http.Cookie
	for _, ck := range loginResp.Cookies() {
		if ck.Name == adminSessionCookieName {
			sessionCookie = ck
			break
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || !sessionCookie.Secure {
		t.Fatalf("expected HttpOnly+Secure session cookie under https proxy, got %+v", sessionCookie)
	}

	// Re-login over plain HTTP (for cookiejar to send cookie on httptest http:// URL)
	jarB, _ := cookiejar.New(nil)
	clientB := &http.Client{Jar: jarB}
	rB, err := clientB.Post(ts.URL+"/hexpool/admin/api/login", "application/json", bytes.NewBufferString(`{"username":"admin","password":"InitPass1234!"}`))
	if err != nil || rB.StatusCode != http.StatusOK {
		t.Fatalf("clientB login failed: err=%v resp=%v", err, rB)
	}
	rB.Body.Close()

	// Separate session C to verify password change revokes other sessions
	jarC, _ := cookiejar.New(nil)
	clientC := &http.Client{Jar: jarC}
	rC, err := clientC.Post(ts.URL+"/hexpool/admin/api/login", "application/json", bytes.NewBufferString(`{"username":"admin","password":"InitPass1234!"}`))
	if err != nil || rC.StatusCode != http.StatusOK {
		t.Fatalf("clientC login failed: err=%v resp=%v", err, rC)
	}
	rC.Body.Close()

	// Authenticated GET /admin renders full console
	resp, err = clientB.Get(ts.URL + "/admin")
	if err != nil {
		t.Fatalf("authed GET /admin: %v", err)
	}
	consoleHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(consoleHTML), "节点审批与管理") {
		t.Fatalf("expected authenticated /admin to render full console")
	}

	// Authenticated /hexpool/admin/api/me returns username
	resp, err = clientB.Get(ts.URL + "/hexpool/admin/api/me")
	if err != nil {
		t.Fatalf("GET /me: %v", err)
	}
	var me map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || me["username"] != "admin" {
		t.Fatalf("unexpected /me response: status=%d body=%+v", resp.StatusCode, me)
	}

	// 7. Change password via clientB: clientB stays logged in, clientC is revoked.
	resp, err = clientB.Post(ts.URL+"/hexpool/admin/api/password", "application/json",
		bytes.NewBufferString(`{"old_password":"InitPass1234!","new_password":"NewStrongPass99!"}`))
	if err != nil {
		t.Fatalf("change password: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on password change, got %d", resp.StatusCode)
	}

	resp, err = clientB.Get(ts.URL + "/hexpool/admin/api/overview")
	if err != nil {
		t.Fatalf("clientB overview after pwd change: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected clientB to remain authenticated after pwd change, got %d", resp.StatusCode)
	}

	resp, err = clientC.Get(ts.URL + "/hexpool/admin/api/overview")
	if err != nil {
		t.Fatalf("clientC overview after pwd change: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected clientC session to be revoked after pwd change, got %d", resp.StatusCode)
	}

	// 8. Logout clears session; subsequent /admin returns login page again.
	resp, err = clientB.Post(ts.URL+"/hexpool/admin/api/logout", "application/json", nil)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	resp.Body.Close()
	resp, err = clientB.Get(ts.URL + "/hexpool/admin/api/overview")
	if err != nil {
		t.Fatalf("overview after logout: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", resp.StatusCode)
	}

	// 9. X-Admin-Token header remains backward-compatible.
	tokReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/hexpool/admin/api/overview", nil)
	tokReq.Header.Set("X-Admin-Token", "api-secret-tok")
	tokResp, err := http.DefaultClient.Do(tokReq)
	if err != nil {
		t.Fatalf("token overview: %v", err)
	}
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("expected X-Admin-Token backward compatibility, got %d", tokResp.StatusCode)
	}
}
