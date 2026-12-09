package vfsplugin

import (
	"path"
	"strings"
)

// CleanPath normalizes a remote path to "/a/b" form, returning "/" for the root.
func CleanPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if trimmed == "" || trimmed == "/" || trimmed == "0" {
		return "/"
	}
	cleaned := path.Clean("/" + trimmed)
	if cleaned == "." {
		return "/"
	}
	return cleaned
}

// JoinPath joins a normalized parent path and child name.
func JoinPath(parent, child string) string {
	base := CleanPath(parent)
	part := strings.Trim(strings.TrimSpace(strings.ReplaceAll(child, "\\", "/")), "/")
	if part == "" {
		return base
	}
	if base == "/" {
		return "/" + part
	}
	return base + "/" + part
}

// ParentPath returns the clean parent path for a remote path.
func ParentPath(raw string) string {
	clean := CleanPath(raw)
	if clean == "/" {
		return "/"
	}
	dir := path.Dir(clean)
	if dir == "." {
		return "/"
	}
	return dir
}

// ResolveRefAsPath converts either a path or root alias ("0", "") to a normalized slash path.
func ResolveRefAsPath(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || trimmed == "0" {
		return "/"
	}
	return CleanPath(trimmed)
}
