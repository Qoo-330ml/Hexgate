package ed2k

import (
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ChunkSize is the standard eDonkey2000 chunk size: 9,728,000 bytes (9500 * 1024).
const ChunkSize int64 = 9728000

// Hasher computes standard eD2k (blue/aMule-compatible) file hashes in a single streaming pass.
type Hasher struct {
	chunkHash   hash.Hash
	chunkHashes []byte
	chunkBytes  int64
	totalBytes  int64
}

func New() *Hasher {
	return &Hasher{
		chunkHash: NewMD4(),
	}
}

func (h *Hasher) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		remain := ChunkSize - h.chunkBytes
		take := int64(len(p))
		if take > remain {
			take = remain
		}
		n, _ := h.chunkHash.Write(p[:take])
		h.chunkBytes += int64(n)
		h.totalBytes += int64(n)
		written += n
		p = p[take:]

		if h.chunkBytes == ChunkSize {
			h.chunkHashes = h.chunkHash.Sum(h.chunkHashes)
			h.chunkHash.Reset()
			h.chunkBytes = 0
		}
	}
	return written, nil
}

// TotalSize returns the total bytes written so far.
func (h *Hasher) TotalSize() int64 {
	return h.totalBytes
}

// Sum returns the 16-byte eD2k digest.
// Following standard eMule/115 convention:
//   - If totalBytes < ChunkSize: MD4 of the entire file.
//   - If totalBytes >= ChunkSize: MD4 of the concatenated chunk MD4s
//     (including a trailing empty-chunk MD4 when totalBytes is an exact multiple of ChunkSize).
func (h *Hasher) Sum() []byte {
	if h.totalBytes < ChunkSize {
		return h.chunkHash.Sum(nil)
	}
	combined := make([]byte, len(h.chunkHashes), len(h.chunkHashes)+md4Size)
	copy(combined, h.chunkHashes)
	// Either partial trailing chunk or empty-chunk MD4 when exact multiple of ChunkSize.
	combined = h.chunkHash.Sum(combined)
	final := NewMD4()
	_, _ = final.Write(combined)
	return final.Sum(nil)
}

// SumHex returns the uppercase 32-character hexadecimal eD2k hash.
func (h *Hasher) SumHex() string {
	return strings.ToUpper(hex.EncodeToString(h.Sum()))
}

// FormatLink formats an eD2k URI ("ed2k://|file|<name>|<size>|<hash>|/").
func FormatLink(fileName string, fileSize int64, hashHex string) string {
	cleanName := strings.ReplaceAll(strings.TrimSpace(filepath.Base(fileName)), "|", "_")
	return fmt.Sprintf("ed2k://|file|%s|%d|%s|/", cleanName, fileSize, strings.ToUpper(strings.TrimSpace(hashHex)))
}

// HashReader streams r and returns (hashHex, totalBytes, error).
func HashReader(r io.Reader) (string, int64, error) {
	h := New()
	if _, err := io.Copy(h, r); err != nil {
		return "", 0, err
	}
	return h.SumHex(), h.TotalSize(), nil
}

// HashFile computes the eD2k hash and full ed2k:// link for a local file.
func HashFile(path string) (hashHex string, link string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", 0, err
	}
	defer f.Close()
	hashHex, size, err = HashReader(f)
	if err != nil {
		return "", "", 0, err
	}
	return hashHex, FormatLink(filepath.Base(path), size, hashHex), size, nil
}
