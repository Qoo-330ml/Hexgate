package mediasegments

import (
	"bytes"
	"encoding/json"
	"strconv"
)

func skipJSONWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func skipJSONString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	i++
	for i < len(b) {
		c := b[i]
		if c == '"' {
			return i + 1, true
		}
		if c == '\\' {
			i += 2
			continue
		}
		if c < 0x20 {
			return i, false
		}
		i++
	}
	return i, false
}

func skipJSONValue(b []byte, i int) (int, bool) {
	i = skipJSONWS(b, i)
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		return skipJSONString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				next, ok := skipJSONString(b, i)
				if !ok {
					return i, false
				}
				i = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		start := i
		for i < len(b) {
			switch b[i] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				if i == start {
					return i, false
				}
				return i, true
			}
			i++
		}
		if i == start {
			return i, false
		}
		return i, true
	}
}

func jsonKeyEquals(rawKey []byte, target string) bool {
	if len(rawKey) < 2 || rawKey[0] != '"' || rawKey[len(rawKey)-1] != '"' {
		return false
	}
	inner := rawKey[1 : len(rawKey)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return len(inner) == len(target) && string(inner) == target
	}
	var decoded string
	if err := json.Unmarshal(rawKey, &decoded); err != nil {
		return false
	}
	return decoded == target
}

func decodeJSONStringFast(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return string(inner), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func decodeJSONInt64Fast(raw []byte) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	v, err := strconv.ParseInt(string(raw), 10, 64)
	if err == nil {
		return v, true
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return int64(f), true
	}
	return 0, false
}

// findTopLevelJSONField 在顶层 JSON 对象中线性定位指定键的值字节区间 [valStart, valEnd)，
// 同时返回对象闭合右大括号索引 closeBrace 以及对象是否至少包含一个键。全程零 map 分配。
func findTopLevelJSONField(obj []byte, target string) (valStart, valEnd, closeBrace int, hasAnyField, found, ok bool) {
	i := skipJSONWS(obj, 0)
	if i >= len(obj) || obj[i] != '{' {
		return 0, 0, 0, false, false, false
	}
	i = skipJSONWS(obj, i+1)
	if i < len(obj) && obj[i] == '}' {
		return 0, 0, i, false, false, true
	}

	for i < len(obj) {
		keyStart := i
		keyEnd, keyOK := skipJSONString(obj, i)
		if !keyOK {
			return 0, 0, 0, false, false, false
		}
		hasAnyField = true
		i = skipJSONWS(obj, keyEnd)
		if i >= len(obj) || obj[i] != ':' {
			return 0, 0, 0, false, false, false
		}
		vs := skipJSONWS(obj, i+1)
		ve, valOK := skipJSONValue(obj, vs)
		if !valOK {
			return 0, 0, 0, false, false, false
		}
		if jsonKeyEquals(obj[keyStart:keyEnd], target) {
			valStart = vs
			valEnd = ve
			found = true
		}
		i = skipJSONWS(obj, ve)
		if i >= len(obj) {
			return 0, 0, 0, false, false, false
		}
		if obj[i] == ',' {
			i = skipJSONWS(obj, i+1)
			continue
		}
		if obj[i] == '}' {
			return valStart, valEnd, i, hasAnyField, found, true
		}
		return 0, 0, 0, false, false, false
	}
	return 0, 0, 0, false, false, false
}

// scanJSONArrayElementSpans 扫描顶层 JSON 数组，返回每个元素在 arr 中的精确字节区间 [start, end)。
func scanJSONArrayElementSpans(arr []byte) ([][2]int, bool) {
	i := skipJSONWS(arr, 0)
	if i >= len(arr) || arr[i] != '[' {
		return nil, false
	}
	i = skipJSONWS(arr, i+1)
	if i < len(arr) && arr[i] == ']' {
		return nil, true
	}
	spans := make([][2]int, 0, 16)
	for i < len(arr) {
		es := skipJSONWS(arr, i)
		ee, ok := skipJSONValue(arr, es)
		if !ok {
			return nil, false
		}
		spans = append(spans, [2]int{es, ee})
		i = skipJSONWS(arr, ee)
		if i >= len(arr) {
			return nil, false
		}
		if arr[i] == ',' {
			i = skipJSONWS(arr, i+1)
			continue
		}
		if arr[i] == ']' {
			return spans, true
		}
		return nil, false
	}
	return nil, false
}

// parseEmbyItemHeadFast 单遍线性扫描顶层 JSON 字段，仅提取 9 个轻量元数据键，
// 直接跳过 People / MediaSources / Overview / Chapters 等庞大子树。
func parseEmbyItemHeadFast(obj []byte) (EmbyItemHead, bool) {
	var head EmbyItemHead
	i := skipJSONWS(obj, 0)
	if i >= len(obj) || obj[i] != '{' {
		return head, false
	}
	i = skipJSONWS(obj, i+1)
	if i < len(obj) && obj[i] == '}' {
		return head, true
	}

	for i < len(obj) {
		keyStart := i
		keyEnd, keyOK := skipJSONString(obj, i)
		if !keyOK {
			return EmbyItemHead{}, false
		}
		i = skipJSONWS(obj, keyEnd)
		if i >= len(obj) || obj[i] != ':' {
			return EmbyItemHead{}, false
		}
		vs := skipJSONWS(obj, i+1)
		ve, valOK := skipJSONValue(obj, vs)
		if !valOK {
			return EmbyItemHead{}, false
		}

		rawKey := obj[keyStart:keyEnd]
		rawVal := obj[vs:ve]
		// 快速按未转义键长度分流，避免绝大部分大字段触发任何字符串比较或解码
		if len(rawKey) >= 4 && bytes.IndexByte(rawKey[1:len(rawKey)-1], '\\') < 0 {
			switch len(rawKey) - 2 {
			case 2:
				if string(rawKey[1:3]) == "Id" {
					head.ID, _ = decodeJSONStringFast(rawVal)
				}
			case 4:
				switch string(rawKey[1:5]) {
				case "Type":
					head.Type, _ = decodeJSONStringFast(rawVal)
				case "Name":
					head.Name, _ = decodeJSONStringFast(rawVal)
				}
			case 8:
				if string(rawKey[1:9]) == "SeriesId" {
					head.SeriesID, _ = decodeJSONStringFast(rawVal)
				}
			case 10:
				if string(rawKey[1:11]) == "SeriesName" {
					head.SeriesName, _ = decodeJSONStringFast(rawVal)
				}
			case 11:
				switch string(rawKey[1:12]) {
				case "IndexNumber":
					if v, ok := decodeJSONInt64Fast(rawVal); ok {
						head.IndexNumber = int(v)
					}
				case "ProviderIds":
					if len(rawVal) > 0 && rawVal[0] == '{' {
						_ = json.Unmarshal(rawVal, &head.ProviderIds)
					}
				}
			case 12:
				if string(rawKey[1:13]) == "RunTimeTicks" {
					if v, ok := decodeJSONInt64Fast(rawVal); ok {
						head.RunTimeTicks = v
					}
				}
			case 17:
				if string(rawKey[1:18]) == "ParentIndexNumber" {
					if v, ok := decodeJSONInt64Fast(rawVal); ok {
						head.ParentIndexNumber = int(v)
					}
				}
			}
		} else {
			switch {
			case jsonKeyEquals(rawKey, "Id"):
				head.ID, _ = decodeJSONStringFast(rawVal)
			case jsonKeyEquals(rawKey, "Type"):
				head.Type, _ = decodeJSONStringFast(rawVal)
			case jsonKeyEquals(rawKey, "Name"):
				head.Name, _ = decodeJSONStringFast(rawVal)
			case jsonKeyEquals(rawKey, "SeriesId"):
				head.SeriesID, _ = decodeJSONStringFast(rawVal)
			case jsonKeyEquals(rawKey, "SeriesName"):
				head.SeriesName, _ = decodeJSONStringFast(rawVal)
			case jsonKeyEquals(rawKey, "ParentIndexNumber"):
				if v, ok := decodeJSONInt64Fast(rawVal); ok {
					head.ParentIndexNumber = int(v)
				}
			case jsonKeyEquals(rawKey, "IndexNumber"):
				if v, ok := decodeJSONInt64Fast(rawVal); ok {
					head.IndexNumber = int(v)
				}
			case jsonKeyEquals(rawKey, "RunTimeTicks"):
				if v, ok := decodeJSONInt64Fast(rawVal); ok {
					head.RunTimeTicks = v
				}
			case jsonKeyEquals(rawKey, "ProviderIds"):
				if len(rawVal) > 0 && rawVal[0] == '{' {
					_ = json.Unmarshal(rawVal, &head.ProviderIds)
				}
			}
		}

		i = skipJSONWS(obj, ve)
		if i >= len(obj) {
			return EmbyItemHead{}, false
		}
		if obj[i] == ',' {
			i = skipJSONWS(obj, i+1)
			continue
		}
		if obj[i] == '}' {
			return head, true
		}
		return EmbyItemHead{}, false
	}
	return EmbyItemHead{}, false
}
