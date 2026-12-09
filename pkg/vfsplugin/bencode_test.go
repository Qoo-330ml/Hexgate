package vfsplugin

import (
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"testing"
)

func TestParseTorrentMetaSingleAndMultiFile(t *testing.T) {
	infoSingle := "d6:lengthi1048576e4:name10:movie.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	// Fix byte lengths: movie.mkv is 9 bytes.
	infoSingle = "d6:lengthi1048576e4:name9:movie.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawSingle := []byte("d8:announce19:http://tracker/test4:info" + infoSingle + "e")
	meta, err := ParseTorrentMeta(rawSingle)
	if err != nil {
		t.Fatalf("ParseTorrentMeta single failed: %v", err)
	}
	wantSum := sha1.Sum([]byte(infoSingle))
	wantHash := hex.EncodeToString(wantSum[:])
	if meta.InfoHash != wantHash {
		t.Fatalf("info_hash = %s, want %s", meta.InfoHash, wantHash)
	}
	if meta.Name != "movie.mkv" || meta.TotalSize != 1048576 || len(meta.Files) != 1 {
		t.Fatalf("unexpected single meta: %+v", meta)
	}

	infoMulti := "d5:filesld6:lengthi500e4:pathl7:E01.mkveed6:lengthi600e4:pathl7:E02.mkveee4:name6:ShowS112:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawMulti := []byte("d4:info" + infoMulti + "e")
	metaMulti, err := ParseTorrentMeta(rawMulti)
	if err != nil {
		t.Fatalf("ParseTorrentMeta multi failed: %v", err)
	}
	if metaMulti.TotalSize != 1100 || len(metaMulti.Files) != 2 {
		t.Fatalf("unexpected multi meta: %+v", metaMulti)
	}
	if metaMulti.Files[0].Path != "ShowS1/E01.mkv" || metaMulti.Files[1].Path != "ShowS1/E02.mkv" {
		t.Fatalf("unexpected multi files: %+v", metaMulti.Files)
	}

	// Reject HTML error pages or oversized payloads.
	if _, err := ParseTorrentMeta([]byte("<html>login required</html>")); err == nil {
		t.Fatalf("expected HTML payload to fail")
	}
	if _, err := ParseTorrentMeta(make([]byte, MaxTorrentBytes+1)); err == nil {
		t.Fatalf("expected oversized payload to fail")
	}
}

func TestExtractMagnetInfoHash(t *testing.T) {
	hexHash := strings.Repeat("a1", 20)
	if got := ExtractMagnetInfoHash("magnet:?xt=urn:btih:" + strings.ToUpper(hexHash) + "&dn=test"); got != hexHash {
		t.Fatalf("hex magnet hash = %q, want %q", got, hexHash)
	}
	// Base32 of 20 zero bytes is 32 'A's.
	if got := ExtractMagnetInfoHash("magnet:?xt=urn:btih:" + strings.Repeat("A", 32)); got != strings.Repeat("00", 20) {
		t.Fatalf("base32 magnet hash = %q, want 40 zeros", got)
	}
	if got := ExtractMagnetInfoHash("https://example.com/file.torrent"); got != "" {
		t.Fatalf("non-magnet should return empty, got %q", got)
	}
}
