package driver115open

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestLoginWithCookieFromEnv(t *testing.T) {
	cookie := os.Getenv("TEST_115_COOKIE")
	if cookie == "" {
		t.Skip("set TEST_115_COOKIE to run the 115 Open cookie login integration test")
	}

	clientID := os.Getenv("TEST_115_OPEN_CLIENT_ID")
	if clientID == "" {
		clientID = "100195125"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	d := NewDriver115Open(clientID, "", "")
	resp, err := d.LoginWithCookie(ctx, cookie)
	if err != nil {
		t.Fatalf("LoginWithCookie failed: %v", err)
	}
	if resp.Data.AccessToken == "" || resp.Data.RefreshToken == "" {
		t.Fatalf("expected non-empty tokens")
	}

	t.Logf("got 115 Open token: access_token_len=%d refresh_token_len=%d expires_in=%d",
		len(resp.Data.AccessToken), len(resp.Data.RefreshToken), resp.Data.ExpiresIn)
}
