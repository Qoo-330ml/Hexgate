package cookiesync

import (
	"fmt"
	"net/http"
	"testing"
)

func TestCookieCloudHTTPClientPoolReuseAndEviction(t *testing.T) {
	cookieCloudClientMu.Lock()
	cookieCloudClients = map[string]*http.Client{}
	cookieCloudClientOrder = nil
	cookieCloudClientMu.Unlock()

	c1 := getCookieCloudHTTPClient("")
	c2 := getCookieCloudHTTPClient("   ")
	if c1 != c2 {
		t.Fatalf("expected identical pooled *http.Client for equivalent empty proxy")
	}

	p1 := getCookieCloudHTTPClient("http://127.0.0.1:7890")
	p2 := getCookieCloudHTTPClient("http://127.0.0.1:7890")
	if p1 != p2 || p1 == c1 {
		t.Fatalf("expected proxy-keyed *http.Client reuse distinct from direct client")
	}

	for i := 0; i < maxCookieCloudClientCache+5; i++ {
		_ = getCookieCloudHTTPClient(fmt.Sprintf("http://127.0.0.1:%d", 18000+i))
	}

	cookieCloudClientMu.Lock()
	gotLen := len(cookieCloudClients)
	cookieCloudClientMu.Unlock()
	if gotLen > maxCookieCloudClientCache {
		t.Fatalf("expected client cache bounded at %d, got %d", maxCookieCloudClientCache, gotLen)
	}
}
