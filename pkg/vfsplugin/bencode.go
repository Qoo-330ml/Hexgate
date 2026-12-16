package vfsplugin

import (
	"bytes"
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
)

const (
	// MaxTorrentBytes enforces an 8 MiB ceiling on .torrent bencode payloads.
	MaxTorrentBytes = 8 * 1024 * 1024
	maxBencodeDepth = 64
)

// TorrentFileInfo describes one file entry parsed from a .torrent info dictionary.
type TorrentFileInfo struct {
	Index int    `json:"index"`
	Path  string `json:"path"`
	Size  int64  `json:"size"`
}

// TorrentMeta summarizes validated metadata parsed from a .torrent payload.
type TorrentMeta struct {
	InfoHash  string            `json:"info_hash"`
	Name      string            `json:"name"`
	TotalSize int64             `json:"total_size"`
	Files     []TorrentFileInfo `json:"files,omitempty"`
}

// ParseTorrentMeta validates a raw .torrent payload (<= 8 MiB bounded bencode) and extracts
// its SHA-1 v1 info_hash, display name, total size, and file listing.
func ParseTorrentMeta(raw []byte) (*TorrentMeta, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty torrent payload")
	}
	if len(raw) > MaxTorrentBytes {
		return nil, fmt.Errorf("torrent payload exceeds %d bytes limit", MaxTorrentBytes)
	}
	if raw[0] != 'd' {
		return nil, fmt.Errorf("invalid torrent payload: root is not a bencode dictionary")
	}

	p := &bencodeParser{data: raw}
	rootVal, err := p.parseValue(0)
	if err != nil {
		return nil, fmt.Errorf("invalid torrent bencode: %w", err)
	}
	rootDict, ok := rootVal.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid torrent payload: root is not a dictionary")
	}
	if p.infoRaw == nil {
		return nil, fmt.Errorf("invalid torrent payload: missing info dictionary")
	}
	infoDict, ok := rootDict["info"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid torrent payload: info is not a dictionary")
	}

	sum := sha1.Sum(p.infoRaw)
	meta := &TorrentMeta{
		InfoHash: strings.ToLower(hex.EncodeToString(sum[:])),
	}
	if nameBytes, ok := infoDict["name.utf-8"].([]byte); ok && len(nameBytes) > 0 {
		meta.Name = string(nameBytes)
	} else if nameBytes, ok := infoDict["name"].([]byte); ok && len(nameBytes) > 0 {
		meta.Name = string(nameBytes)
	}

	if rawFiles, ok := infoDict["files"].([]any); ok && len(rawFiles) > 0 {
		var total int64
		files := make([]TorrentFileInfo, 0, len(rawFiles))
		for idx, item := range rawFiles {
			fd, ok := item.(map[string]any)
			if !ok {
				continue
			}
			length, _ := fd["length"].(int64)
			if length < 0 {
				length = 0
			}
			total += length
			var segs []string
			rawPath, ok := fd["path.utf-8"].([]any)
			if !ok {
				rawPath, _ = fd["path"].([]any)
			}
			for _, seg := range rawPath {
				if sb, ok := seg.([]byte); ok && len(sb) > 0 {
					s := strings.TrimSpace(string(sb))
					if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) {
						continue
					}
					segs = append(segs, s)
				}
			}
			relPath := path.Join(segs...)
			safeName := strings.TrimSpace(meta.Name)
			if safeName == "." || safeName == ".." || strings.ContainsAny(safeName, `/\`) {
				safeName = ""
			}
			if safeName != "" && relPath != "" {
				relPath = path.Join(safeName, relPath)
			}
			files = append(files, TorrentFileInfo{
				Index: idx,
				Path:  relPath,
				Size:  length,
			})
		}
		meta.TotalSize = total
		meta.Files = files
	} else if length, ok := infoDict["length"].(int64); ok && length >= 0 {
		meta.TotalSize = length
		if meta.Name != "" {
			meta.Files = []TorrentFileInfo{{Index: 0, Path: meta.Name, Size: length}}
		}
	}

	return meta, nil
}

// NormalizeInfoHash normalizes a BitTorrent v1 info_hash (40-char hex or 32-char base32)
// into a canonical lowercase 40-char hex string. Returns "" if invalid.
func NormalizeInfoHash(raw string) string {
	hashPart := strings.TrimSpace(raw)
	if len(hashPart) == 40 && isHexString(hashPart) {
		return strings.ToLower(hashPart)
	}
	if len(hashPart) == 32 {
		decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(hashPart))
		if err == nil && len(decoded) == 20 {
			return strings.ToLower(hex.EncodeToString(decoded))
		}
	}
	return ""
}

// ExtractMagnetInfoHash extracts the lowercase 40-char hex info_hash from a magnet URI.
func ExtractMagnetInfoHash(rawMagnet string) string {
	trimmed := strings.TrimSpace(rawMagnet)
	if !strings.HasPrefix(strings.ToLower(trimmed), "magnet:?") {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	for _, xt := range u.Query()["xt"] {
		lower := strings.ToLower(strings.TrimSpace(xt))
		if !strings.HasPrefix(lower, "urn:btih:") {
			continue
		}
		if normalized := NormalizeInfoHash(strings.TrimPrefix(lower, "urn:btih:")); normalized != "" {
			return normalized
		}
	}
	return ""
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

type bencodeParser struct {
	data    []byte
	pos     int
	infoRaw []byte
}

func (p *bencodeParser) parseValue(depth int) (any, error) {
	if depth > maxBencodeDepth {
		return nil, fmt.Errorf("nesting depth exceeds %d", maxBencodeDepth)
	}
	if p.pos >= len(p.data) {
		return nil, fmt.Errorf("unexpected EOF at %d", p.pos)
	}
	switch p.data[p.pos] {
	case 'i':
		return p.parseInt()
	case 'l':
		return p.parseList(depth + 1)
	case 'd':
		return p.parseDict(depth + 1)
	default:
		if p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			return p.parseBytes()
		}
		return nil, fmt.Errorf("unexpected token %q at %d", p.data[p.pos], p.pos)
	}
}

func (p *bencodeParser) parseInt() (int64, error) {
	p.pos++ // skip 'i'
	end := bytes.IndexByte(p.data[p.pos:], 'e')
	if end < 0 {
		return 0, fmt.Errorf("unterminated integer")
	}
	raw := string(p.data[p.pos : p.pos+end])
	p.pos += end + 1
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q: %w", raw, err)
	}
	return val, nil
}

func (p *bencodeParser) parseBytes() ([]byte, error) {
	colon := bytes.IndexByte(p.data[p.pos:], ':')
	if colon <= 0 {
		return nil, fmt.Errorf("invalid byte string length at %d", p.pos)
	}
	rawLen := string(p.data[p.pos : p.pos+colon])
	n, err := strconv.Atoi(rawLen)
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid byte string length %q", rawLen)
	}
	p.pos += colon + 1
	if p.pos+n > len(p.data) {
		return nil, fmt.Errorf("byte string out of bounds at %d (need %d)", p.pos, n)
	}
	out := p.data[p.pos : p.pos+n]
	p.pos += n
	return out, nil
}

func (p *bencodeParser) parseList(depth int) ([]any, error) {
	p.pos++ // skip 'l'
	var list []any
	for p.pos < len(p.data) && p.data[p.pos] != 'e' {
		val, err := p.parseValue(depth)
		if err != nil {
			return nil, err
		}
		list = append(list, val)
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'e' {
		return nil, fmt.Errorf("unterminated list")
	}
	p.pos++ // skip 'e'
	return list, nil
}

func (p *bencodeParser) parseDict(depth int) (map[string]any, error) {
	p.pos++ // skip 'd'
	dict := make(map[string]any)
	for p.pos < len(p.data) && p.data[p.pos] != 'e' {
		keyBytes, err := p.parseBytes()
		if err != nil {
			return nil, err
		}
		key := string(keyBytes)
		valStart := p.pos
		val, err := p.parseValue(depth)
		if err != nil {
			return nil, err
		}
		if depth == 1 && key == "info" {
			p.infoRaw = p.data[valStart:p.pos]
		}
		dict[key] = val
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'e' {
		return nil, fmt.Errorf("unterminated dictionary")
	}
	p.pos++ // skip 'e'
	return dict, nil
}
