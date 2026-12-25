package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestStateStoreSaveOpenTokenIsolatedFlushAndCaps(t *testing.T) {
	dir := t.TempDir()
	st := newStateStore(dir)
	st.maxPathPickCodes = 20
	st.maxGuestFiles = 20

	for i := 0; i < 25; i++ {
		st.SetPickCode(fmt.Sprintf("/video/%02d.mkv", i), fmt.Sprintf("pc%02d", i))
		st.UpsertGuestFile(guestFileRecord{
			DriverName: "guest1",
			ParentPath: "/video",
			Path:       fmt.Sprintf("/video/%02d.mkv", i),
			FileID:     fmt.Sprintf("fid%02d", i),
			Name:       fmt.Sprintf("%02d.mkv", i),
			UpdatedAt:  int64(1000 + i),
		})
	}

	st.mu.RLock()
	pcLen := len(st.pathPickCodes)
	gfLen := len(st.guestFiles)
	st.mu.RUnlock()
	if pcLen > 20 {
		t.Fatalf("expected pathPickCodes capped <= 20, got %d", pcLen)
	}
	if gfLen > 20 {
		t.Fatalf("expected guestFiles capped <= 20, got %d", gfLen)
	}

	// SaveOpenToken must persist ONLY open_tokens.json, not path_pickcode.json or guest_files.json.
	st.SaveOpenToken("acc-1", openTokenRecord{
		RefreshToken: "rt-1",
		AccessToken:  "at-1",
	})
	if _, err := os.Stat(filepath.Join(dir, "open_tokens.json")); err != nil {
		t.Fatalf("expected open_tokens.json to be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "path_pickcode.json")); !os.IsNotExist(err) {
		t.Fatalf("SaveOpenToken should not flush path_pickcode.json synchronously, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "guest_files.json")); !os.IsNotExist(err) {
		t.Fatalf("SaveOpenToken should not flush guest_files.json synchronously, err=%v", err)
	}

	// Full Flush should then persist the remaining dirty files.
	st.Flush()
	if _, err := os.Stat(filepath.Join(dir, "path_pickcode.json")); err != nil {
		t.Fatalf("expected path_pickcode.json after Flush: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "guest_files.json")); err != nil {
		t.Fatalf("expected guest_files.json after Flush: %v", err)
	}
}

func TestCopyWithContextPooledAndCDNClientPooling(t *testing.T) {
	payload := bytes.Repeat([]byte("hexgate-115-"), 60000) // ~720KB > 256KB buffer
	var dst bytes.Buffer
	n, err := copyWithContext(context.Background(), &dst, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("copyWithContext error: %v", err)
	}
	if n != int64(len(payload)) || !bytes.Equal(dst.Bytes(), payload) {
		t.Fatalf("copied payload mismatch: n=%d want=%d", n, len(payload))
	}

	cli := newCDNHTTPClient("", "")
	tr, ok := cli.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport on CDN client")
	}
	if tr.MaxIdleConns < 64 || tr.MaxIdleConnsPerHost < 16 {
		t.Fatalf("expected pooled idle limits (>=64 / >=16), got %d / %d", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
}
