package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// flexInt decodes JSON integers, floats, numeric strings, empty strings, or null.
type flexInt int

func unquoteSimpleJSONString(trimmed []byte) (string, bool) {
	if len(trimmed) < 2 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
		return "", false
	}
	inner := trimmed[1 : len(trimmed)-1]
	if bytes.IndexByte(inner, '\\') >= 0 {
		return "", false
	}
	return string(inner), true
}

func parseASCIIInt64(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
		if len(b) == 1 {
			return 0, false
		}
	}
	var n uint64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if n > (1<<63-1)/10 {
			return 0, false
		}
		n = n*10 + uint64(c-'0')
	}
	if neg {
		if n > 1<<63 {
			return 0, false
		}
		return -int64(n), true
	}
	if n > 1<<63-1 {
		return 0, false
	}
	return int64(n), true
}

func (f *flexInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		s, ok := unquoteSimpleJSONString(trimmed)
		if !ok {
			if err := json.Unmarshal(trimmed, &s); err != nil {
				*f = 0
				return nil
			}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		if iv, err := strconv.Atoi(s); err == nil {
			*f = flexInt(iv)
			return nil
		}
		if fv, err := strconv.ParseFloat(s, 64); err == nil {
			*f = flexInt(int(fv))
			return nil
		}
		*f = 0
		return nil
	}
	if iv, ok := parseASCIIInt64(trimmed); ok {
		*f = flexInt(iv)
		return nil
	}
	if fv, err := strconv.ParseFloat(string(trimmed), 64); err == nil {
		*f = flexInt(int(fv))
		return nil
	}
	*f = 0
	return nil
}

// flexInt64 decodes JSON int64, floats, numeric strings, empty strings, or null.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		s, ok := unquoteSimpleJSONString(trimmed)
		if !ok {
			if err := json.Unmarshal(trimmed, &s); err != nil {
				*f = 0
				return nil
			}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			*f = flexInt64(iv)
			return nil
		}
		if fv, err := strconv.ParseFloat(s, 64); err == nil {
			*f = flexInt64(int64(fv))
			return nil
		}
		*f = 0
		return nil
	}
	if iv, ok := parseASCIIInt64(trimmed); ok {
		*f = flexInt64(iv)
		return nil
	}
	if fv, err := strconv.ParseFloat(string(trimmed), 64); err == nil {
		*f = flexInt64(int64(fv))
		return nil
	}
	*f = 0
	return nil
}

// flexBool decodes JSON booleans, 0/1 numbers, or "true"/"false"/"1"/"0" strings.
type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = false
		return nil
	}
	switch {
	case bytes.Equal(trimmed, []byte("true")), bytes.Equal(trimmed, []byte("1")):
		*f = true
		return nil
	case bytes.Equal(trimmed, []byte("false")), bytes.Equal(trimmed, []byte("0")):
		*f = false
		return nil
	}
	if trimmed[0] == '"' {
		s, ok := unquoteSimpleJSONString(trimmed)
		if !ok {
			if err := json.Unmarshal(trimmed, &s); err != nil {
				*f = false
				return nil
			}
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "1", "true", "yes", "on":
			*f = true
		default:
			*f = false
		}
		return nil
	}
	if iv, ok := parseASCIIInt64(trimmed); ok {
		*f = flexBool(iv != 0)
		return nil
	}
	*f = false
	return nil
}

// flexString decodes JSON strings, numbers, booleans, or null into a string.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		if s, ok := unquoteSimpleJSONString(trimmed); ok {
			*f = flexString(s)
			return nil
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			*f = flexString(s)
			return nil
		}
		*f = ""
		return nil
	}
	if bytes.Equal(trimmed, []byte("true")) {
		*f = "true"
		return nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		*f = ""
		return nil
	}
	c := trimmed[0]
	if (c >= '0' && c <= '9') || c == '-' {
		*f = flexString(trimmed)
		return nil
	}
	*f = ""
	return nil
}

// flexIntSlice decodes JSON []int, []string, CSV string, or single integer.
type flexIntSlice []int

func (f *flexIntSlice) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = nil
		return nil
	}
	if trimmed[0] == '[' {
		var direct []int
		if err := json.Unmarshal(trimmed, &direct); err == nil {
			*f = direct
			return nil
		}
		var arr []flexInt
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			out := make([]int, len(arr))
			for idx, v := range arr {
				out[idx] = int(v)
			}
			*f = out
			return nil
		}
		*f = nil
		return nil
	}
	if trimmed[0] != '"' {
		if iv, ok := parseASCIIInt64(trimmed); ok {
			*f = []int{int(iv)}
			return nil
		}
		*f = nil
		return nil
	}
	s, ok := unquoteSimpleJSONString(trimmed)
	if !ok {
		if err := json.Unmarshal(trimmed, &s); err != nil {
			*f = nil
			return nil
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		*f = nil
		return nil
	}
	if strings.HasPrefix(s, "[") {
		var direct []int
		if err := json.Unmarshal([]byte(s), &direct); err == nil {
			*f = direct
			return nil
		}
		var nested []flexInt
		if err := json.Unmarshal([]byte(s), &nested); err == nil {
			out := make([]int, len(nested))
			for idx, v := range nested {
				out[idx] = int(v)
			}
			*f = out
			return nil
		}
	}
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '/'
	})
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		if iv, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
			out = append(out, iv)
		}
	}
	*f = out
	return nil
}

// flexFileList decodes file_list as []string, []object (extracting name/file_name/path/title),
// JSON-encoded string, or newline-delimited string.
type flexFileList []string

func (f *flexFileList) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = nil
		return nil
	}
	if trimmed[0] == '[' {
		var direct []string
		if err := json.Unmarshal(trimmed, &direct); err == nil {
			out := direct[:0]
			for _, s := range direct {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
			*f = out
			return nil
		}
		var rawItems []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			*f = nil
			return nil
		}
		out := make([]string, 0, len(rawItems))
		for _, elem := range rawItems {
			e := bytes.TrimSpace(elem)
			if len(e) == 0 || bytes.Equal(e, []byte("null")) {
				continue
			}
			if e[0] == '"' {
				s, ok := unquoteSimpleJSONString(e)
				if !ok {
					if err := json.Unmarshal(e, &s); err != nil {
						continue
					}
				}
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
				continue
			}
			var obj struct {
				Name     flexString `json:"name"`
				FileName flexString `json:"file_name"`
				Filename flexString `json:"filename"`
				Path     flexString `json:"path"`
				Title    flexString `json:"title"`
			}
			if err := json.Unmarshal(e, &obj); err == nil {
				name := firstNonEmpty(string(obj.Name), string(obj.FileName), string(obj.Filename), string(obj.Path), string(obj.Title))
				if name != "" {
					out = append(out, name)
				}
			}
		}
		*f = out
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			*f = nil
			return nil
		}
		if strings.HasPrefix(s, "[") {
			var nested flexFileList
			if err := json.Unmarshal([]byte(s), &nested); err == nil {
				*f = nested
				return nil
			}
		}
		lines := strings.Split(s, "\n")
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			if line = strings.TrimSpace(line); line != "" {
				out = append(out, line)
			}
		}
		*f = out
		return nil
	}
	*f = nil
	return nil
}

// UnmarshalJSON for portalTagDecoded tolerates null, empty string, empty array,
// JSON-encoded string, or object with mixed value types.
func (t *portalTagDecoded) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte(`""`)) {
		*t = portalTagDecoded{}
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			s = strings.TrimSpace(s)
			if strings.HasPrefix(s, "{") {
				return t.UnmarshalJSON([]byte(s))
			}
		}
		*t = portalTagDecoded{}
		return nil
	}
	if trimmed[0] != '{' {
		*t = portalTagDecoded{}
		return nil
	}
	var raw struct {
		Resolution flexString `json:"resolution"`
		Source     flexString `json:"source"`
		VideoCodec flexString `json:"video_codec"`
		AudioCodec flexString `json:"audio_codec"`
		HDR        flexString `json:"hdr"`
		FrameRate  flexString `json:"frame_rate"`
		ChnSub     flexString `json:"chn_sub"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		*t = portalTagDecoded{}
		return nil
	}
	*t = portalTagDecoded{
		Resolution: strings.TrimSpace(string(raw.Resolution)),
		Source:     strings.TrimSpace(string(raw.Source)),
		VideoCodec: strings.TrimSpace(string(raw.VideoCodec)),
		AudioCodec: strings.TrimSpace(string(raw.AudioCodec)),
		HDR:        strings.TrimSpace(string(raw.HDR)),
		FrameRate:  strings.TrimSpace(string(raw.FrameRate)),
		ChnSub:     strings.TrimSpace(string(raw.ChnSub)),
	}
	return nil
}

func truncateBodySnippet(body []byte, maxLen int) string {
	s := strings.TrimSpace(string(body))
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if maxLen > 0 && len(s) > maxLen {
		return fmt.Sprintf("%s...", s[:maxLen])
	}
	return s
}
