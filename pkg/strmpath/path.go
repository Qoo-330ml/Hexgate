package strmpath

import (
	"crypto/sha1"
	"fmt"
	"path/filepath"
	"strings"
)

const MaxOutputNameBytes = 240

func RelativeOutputPath(path, cleanRoot string, stripPrefix int) string {
	relPath := path
	if cleanRoot != "" {
		if relPath == cleanRoot {
			relPath = ""
		} else if strings.HasPrefix(relPath, cleanRoot+"/") {
			relPath = relPath[len(cleanRoot)+1:]
		} else if relPath == "/"+cleanRoot {
			relPath = ""
		} else if strings.HasPrefix(relPath, "/"+cleanRoot+"/") {
			relPath = relPath[len("/"+cleanRoot)+1:]
		}
	}
	relPath = strings.TrimLeft(relPath, "/")

	if stripPrefix > 0 {
		parts := strings.SplitN(relPath, "/", stripPrefix+1)
		if len(parts) > stripPrefix {
			relPath = parts[stripPrefix]
		}
	}

	return relPath
}

func ExpectedStrmRelPath(path, cleanRoot string, stripPrefix int) (string, error) {
	relPath := RelativeOutputPath(path, cleanRoot, stripPrefix)
	if relPath == "" || filepath.Ext(relPath) == "" {
		return "", nil
	}
	ext := filepath.Ext(relPath)
	strmRelPath := ShortenOutputRelPath(relPath[:len(relPath)-len(ext)] + ".strm")
	cleanRel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(strmRelPath)))
	if cleanRel == "." || cleanRel == "" {
		return "", fmt.Errorf("输出路径为空")
	}
	if filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("拒绝不安全的输出路径: %s", strmRelPath)
	}
	return filepath.ToSlash(cleanRel), nil
}

func ShortenOutputRelPath(relPath string) string {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(relPath), "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		parts[i] = shortenOutputName(part, MaxOutputNameBytes, i == len(parts)-1)
	}
	return strings.Join(parts, "/")
}

func shortenOutputName(name string, maxBytes int, preserveExt bool) string {
	if maxBytes <= 0 || len([]byte(name)) <= maxBytes {
		return name
	}

	sum := sha1.Sum([]byte(name))
	suffix := "~" + fmt.Sprintf("%x", sum[:5])
	ext := ""
	stem := name
	if preserveExt {
		ext = filepath.Ext(name)
		if ext != "" && len([]byte(ext))+len([]byte(suffix)) < maxBytes {
			stem = strings.TrimSuffix(name, ext)
		} else {
			ext = ""
		}
	}

	budget := maxBytes - len([]byte(suffix)) - len([]byte(ext))
	if budget < 1 {
		budget = maxBytes - len([]byte(suffix))
		ext = ""
	}
	if budget < 1 {
		return truncateUTF8Bytes(suffix, maxBytes)
	}
	return truncateUTF8Bytes(stem, budget) + suffix + ext
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len([]byte(s)) <= maxBytes {
		return s
	}
	var b strings.Builder
	b.Grow(maxBytes)
	used := 0
	for _, r := range s {
		runeBytes := len(string(r))
		if used+runeBytes > maxBytes {
			break
		}
		b.WriteRune(r)
		used += runeBytes
	}
	return b.String()
}
