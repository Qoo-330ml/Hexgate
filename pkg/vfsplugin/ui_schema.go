package vfsplugin

import (
	"fmt"
	"path"
	"strings"
)

// MaxUIAssetBytes bounds the maximum size of a single plugin static UI asset (4 MiB).
const MaxUIAssetBytes = 4 << 20

// SanitizeUIAssetPath validates and normalizes a relative plugin UI asset path.
// It rejects traversal segments (".."), backslashes, null bytes, and hidden dot-segments.
func SanitizeUIAssetPath(raw, defaultEntry string) (string, error) {
	if strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", NewError(ErrCodeBadRequest, "invalid ui asset path")
	}
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimLeft(trimmed, "/")
	if trimmed == "" {
		trimmed = strings.TrimLeft(strings.TrimSpace(defaultEntry), "/")
	}
	if trimmed == "" {
		trimmed = "index.html"
	}
	if strings.ContainsRune(trimmed, 0) || strings.ContainsRune(trimmed, '\\') {
		return "", NewError(ErrCodeBadRequest, "invalid ui asset path")
	}
	rawParts := strings.Split(trimmed, "/")
	for _, seg := range rawParts {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return "", NewError(ErrCodeBadRequest, "invalid ui asset path segment: %q", seg)
		}
	}
	cleaned := path.Clean("/" + trimmed)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "..") {
		return "", NewError(ErrCodeBadRequest, "invalid ui asset path")
	}
	return cleaned, nil
}

// ParseOptionsFromActionResponse converts a legacy form_options ActionResponse into FormOptionsResponse.
func ParseOptionsFromActionResponse(fieldKey string, resp *ActionResponse) *FormOptionsResponse {
	out := &FormOptionsResponse{
		OK:       resp != nil && resp.OK,
		FieldKey: fieldKey,
		Options:  []SchemaOption{},
	}
	if resp == nil {
		return out
	}
	out.Message = resp.Message
	if len(resp.Data) == 0 {
		return out
	}
	rawList, ok := resp.Data["options"]
	if !ok || rawList == nil {
		return out
	}
	switch typed := rawList.(type) {
	case []SchemaOption:
		out.Options = append(out.Options, typed...)
	case []any:
		for _, item := range typed {
			switch v := item.(type) {
			case string:
				if s := strings.TrimSpace(v); s != "" {
					out.Options = append(out.Options, SchemaOption{Label: s, Value: s})
				}
			case map[string]any:
				val := strings.TrimSpace(fmt.Sprint(v["value"]))
				if v["value"] == nil {
					val = ""
				}
				label := strings.TrimSpace(fmt.Sprint(v["label"]))
				if v["label"] == nil || label == "" {
					label = val
				}
				if val == "" && label == "" {
					continue
				}
				if val == "" {
					val = label
				}
				opt := SchemaOption{Label: label, Value: val}
				if desc, ok := v["description"].(string); ok {
					opt.Description = strings.TrimSpace(desc)
				}
				if grp, ok := v["group"].(string); ok {
					opt.Group = strings.TrimSpace(grp)
				}
				out.Options = append(out.Options, opt)
			}
		}
	case []string:
		for _, s := range typed {
			s = strings.TrimSpace(s)
			if s != "" {
				out.Options = append(out.Options, SchemaOption{Label: s, Value: s})
			}
		}
	}
	return out
}
