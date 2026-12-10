package cookiesync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCookieCloudEncryptDecryptAndFetch(t *testing.T) {
	uuid := "test-uuid-1234"
	password := "super-secret-pass"
	now := time.Now()

	payload := CookieCloudData{
		UpdateTime: now.Format(time.RFC3339),
		CookieData: map[string][]BrowserCookie{
			"hdsky.me": {
				{Name: "c_secure_uid", Value: "10086", Domain: ".hdsky.me", ExpirationDate: float64(now.Add(24 * time.Hour).Unix())},
				{Name: "c_secure_pass", Value: "abcdef", Domain: "hdsky.me", ExpirationDate: 0},
				{Name: "expired_cookie", Value: "old", Domain: "hdsky.me", ExpirationDate: float64(now.Add(-1 * time.Hour).Unix())},
			},
			"www.hdhome.org": {
				{Name: "c_secure_login", Value: "bm9wZQ==", Domain: ".hdhome.org"},
			},
		},
	}
	rawPlain, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	encrypted, err := EncryptCookieCloudPayload(uuid, password, rawPlain)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/get/"+uuid {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"encrypted": encrypted,
		})
	}))
	defer srv.Close()

	// Wrong password must fail
	if _, err := FetchCookieCloud(context.Background(), srv.URL, uuid, "wrong-pass", ""); err == nil {
		t.Fatalf("expected error on wrong password")
	}

	got, err := FetchCookieCloud(context.Background(), srv.URL, uuid, password, "")
	if err != nil {
		t.Fatalf("FetchCookieCloud failed: %v", err)
	}

	header, dom, count := ExtractCookiesForDomains(got.CookieData, []string{"hdsky.me"}, now)
	if count != 2 || dom != "hdsky.me" {
		t.Fatalf("unexpected hdsky extraction: header=%q dom=%q count=%d", header, dom, count)
	}
	if header != "c_secure_pass=abcdef; c_secure_uid=10086" {
		t.Fatalf("unexpected header: %q", header)
	}
	if strings.Contains(header, "expired_cookie") {
		t.Fatalf("expired cookie should have been filtered out")
	}

	hdhomeHeader, _, hdhomeCount := ExtractCookiesForDomains(got.CookieData, []string{"hdhome.org", "www.hdhome.org"}, now)
	if hdhomeCount != 1 || hdhomeHeader != "c_secure_login=bm9wZQ==" {
		t.Fatalf("unexpected hdhome extraction: %q (%d)", hdhomeHeader, hdhomeCount)
	}
}

func TestLoadSiteCatalogCustomOverride(t *testing.T) {
	tmp := t.TempDir()
	customDir := filepath.Join(tmp, "site-configs")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "mypt.yaml"), []byte("id: mypt\nname: MyPT\ndriver: nexusphp\nbase_url: https://mypt.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	list := LoadSiteCatalog(tmp)
	if _, err := os.Stat(filepath.Join(customDir, "_template.yaml")); err != nil {
		t.Fatalf("expected template seeded: %v", err)
	}
	found := false
	for _, s := range list {
		if s.ID == "mypt" && s.Source == "custom" && s.BaseURL == "https://mypt.example" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected custom site mypt in catalog")
	}
}
