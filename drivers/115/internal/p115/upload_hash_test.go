package p115

import (
	"crypto/sha1"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type countingReadSeeker struct {
	rs        io.ReadSeeker
	readBytes int64
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	n, err := c.rs.Read(p)
	c.readBytes += int64(n)
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return c.rs.Seek(offset, whence)
}

func TestResolveUploadFileSHA1_HintAndCache(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "video.mkv")
	content := []byte("hexgate-sha1-cache-test-payload")
	if err := os.WriteFile(filePath, content, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(content)
	wantUpper := strings.ToUpper(hex.EncodeToString(sum[:]))

	drv := &Driver115{}

	// 1. Valid hint avoids all disk reads and populates cache.
	f1, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	info1, _ := f1.Stat()
	cr1 := &countingReadSeeker{rs: f1}
	got, err := drv.resolveUploadFileSHA1(filePath, info1, cr1, strings.ToLower(wantUpper))
	f1.Close()
	if err != nil {
		t.Fatalf("resolveUploadFileSHA1 with hint failed: %v", err)
	}
	if got != wantUpper {
		t.Fatalf("got %q want %q", got, wantUpper)
	}
	if cr1.readBytes != 0 {
		t.Fatalf("expected 0 disk bytes read when valid hint provided, read %d", cr1.readBytes)
	}

	// 2. Subsequent call without hint reuses digest cache with 0 disk reads.
	f2, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	info2, _ := f2.Stat()
	cr2 := &countingReadSeeker{rs: f2}
	got, err = drv.resolveUploadFileSHA1(filePath, info2, cr2, "")
	f2.Close()
	if err != nil {
		t.Fatalf("resolveUploadFileSHA1 from cache failed: %v", err)
	}
	if got != wantUpper || cr2.readBytes != 0 {
		t.Fatalf("expected cached hit with 0 reads, got=%q reads=%d", got, cr2.readBytes)
	}

	// 3. Cold driver hashes once on first call, then 0 reads on second call.
	coldDrv := &Driver115{}
	f3, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	info3, _ := f3.Stat()
	cr3 := &countingReadSeeker{rs: f3}
	got, err = coldDrv.resolveUploadFileSHA1(filePath, info3, cr3, "")
	if err != nil {
		f3.Close()
		t.Fatalf("cold hash failed: %v", err)
	}
	if got != wantUpper || cr3.readBytes != int64(len(content)) {
		f3.Close()
		t.Fatalf("expected single full read (%d), got=%q reads=%d", len(content), got, cr3.readBytes)
	}
	cr3.readBytes = 0
	got, err = coldDrv.resolveUploadFileSHA1(filePath, info3, cr3, "")
	f3.Close()
	if err != nil || got != wantUpper || cr3.readBytes != 0 {
		t.Fatalf("expected 0 reads on second call, got=%q reads=%d err=%v", got, cr3.readBytes, err)
	}

	// 4. Modifying file invalidates cache and recomputes SHA1.
	updatedContent := []byte("hexgate-sha1-cache-updated-content-longer")
	if err := os.WriteFile(filePath, updatedContent, 0644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filePath, future, future)
	updatedSum := sha1.Sum(updatedContent)
	wantUpdated := strings.ToUpper(hex.EncodeToString(updatedSum[:]))

	f4, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	info4, _ := f4.Stat()
	cr4 := &countingReadSeeker{rs: f4}
	got, err = coldDrv.resolveUploadFileSHA1(filePath, info4, cr4, "")
	f4.Close()
	if err != nil {
		t.Fatalf("recompute after modify failed: %v", err)
	}
	if got != wantUpdated || cr4.readBytes != int64(len(updatedContent)) {
		t.Fatalf("expected recomputed sha1 %q with %d reads, got %q with %d reads", wantUpdated, len(updatedContent), got, cr4.readBytes)
	}
}
