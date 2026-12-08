package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestManaged115AccountsIncludesAdminAndGuestWithDistinctIDs(t *testing.T) {
	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			MainCookies:  []gcfg.CookieEntry{{Name: "same", Enabled: true, Cookie: "UID=admin"}},
			GuestCookies: []gcfg.CookieEntry{{Name: "same", Enabled: true, Cookie: "UID=guest"}},
		},
	}

	accounts := managed115Accounts(cfg)
	if len(accounts) != 2 {
		t.Fatalf("accounts = %d, want 2", len(accounts))
	}
	if accounts[0].Role != "admin" || accounts[1].Role != "guest" {
		t.Fatalf("roles = %q, %q", accounts[0].Role, accounts[1].Role)
	}
	if accounts[0].ID == accounts[1].ID {
		t.Fatalf("account IDs must be distinct: %q", accounts[0].ID)
	}
}

func TestFindManaged115AccountDefaultsToFirstActiveCookie(t *testing.T) {
	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			MainCookies: []gcfg.CookieEntry{{Name: "admin", Enabled: true, Cookie: "UID=admin"}},
		},
	}

	account := findManaged115Account(cfg, "")
	if account == nil {
		t.Fatal("account should not be nil")
	}
	if account.Name != "admin" {
		t.Fatalf("account name = %q, want admin", account.Name)
	}
}

func TestFindManaged115AccountDefaultDoesNotUseGuestCookie(t *testing.T) {
	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			GuestCookies: []gcfg.CookieEntry{{Name: "guest", Enabled: true, Cookie: "UID=guest"}},
		},
	}

	account := findManaged115Account(cfg, "")
	if account != nil {
		t.Fatalf("account = %#v, want nil without admin cookie", account)
	}
}

func TestRegisterProtectedRoutesWithRapidTransfer(t *testing.T) {
	router := gin.New()
	registerProtectedAPIRoutes(router.Group("/api"))
}

func TestShouldPauseRapidTransferOnlyForFolderBatches(t *testing.T) {
	for _, tc := range []struct {
		folder    bool
		processed int
		total     int
		want      bool
	}{
		{folder: false, processed: 10, total: 20, want: false},
		{folder: true, processed: 9, total: 20, want: false},
		{folder: true, processed: 10, total: 20, want: true},
		{folder: true, processed: 20, total: 20, want: false},
	} {
		if got := shouldPauseRapidTransfer(tc.folder, tc.processed, tc.total); got != tc.want {
			t.Fatalf("shouldPauseRapidTransfer(%t, %d, %d) = %t, want %t", tc.folder, tc.processed, tc.total, got, tc.want)
		}
	}
}

func TestDownload115URLToFileWritesContentWithHeaders(t *testing.T) {
	var gotUA, gotCookie, gotReferer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotCookie = r.Header.Get("Cookie")
		gotReferer = r.Header.Get("Referer")
		_, _ = w.Write([]byte("file-content"))
	}))
	defer server.Close()

	header := http.Header{}
	header.Set("User-Agent", "115disk/30.5.1")
	header.Set("Cookie", "UID=1")
	header.Set("Referer", "https://115.com/")
	info := &models.DownloadInfo{URL: server.URL, Header: header}
	targetPath := filepath.Join(t.TempDir(), "movie.mkv")

	if err := download115URLToFile(context.Background(), info, targetPath); err != nil {
		t.Fatalf("download115URLToFile() error = %v", err)
	}
	content, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(content) != "file-content" {
		t.Fatalf("content = %q, want %q", string(content), "file-content")
	}
	if gotUA != "115disk/30.5.1" || gotCookie != "UID=1" || gotReferer != "https://115.com/" {
		t.Fatalf("unexpected headers: ua=%q cookie=%q referer=%q", gotUA, gotCookie, gotReferer)
	}
}

func TestDownload115URLToFileRejectsNon2xx(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	info := &models.DownloadInfo{URL: server.URL}
	targetPath := filepath.Join(t.TempDir(), "movie.mkv")

	err := download115URLToFile(context.Background(), info, targetPath)
	if err == nil || !strings.Contains(err.Error(), "下载返回状态码 404") {
		t.Fatalf("err = %v, want status error", err)
	}
	if _, statErr := os.Stat(targetPath); !os.IsNotExist(statErr) {
		t.Fatalf("target file should not be created, err=%v", statErr)
	}
}

func TestDownload115URLToFileHonorsCanceledContext(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	info := &models.DownloadInfo{URL: server.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if err := download115URLToFile(ctx, info, filepath.Join(t.TempDir(), "movie.mkv")); err == nil {
		t.Fatal("download115URLToFile() error = nil, want context error")
	}
}
