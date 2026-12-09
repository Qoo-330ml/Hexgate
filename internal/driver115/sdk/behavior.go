package sdk

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// BehaviorEvent 表示 115 操作动态接口返回的单条动态事件。
type BehaviorEvent struct {
	ID         int64  `json:"id"`
	Type       int    `json:"type"`
	FileID     string `json:"file_id"`
	ParentID   string `json:"parent_id"`
	FileName   string `json:"file_name"`
	PickCode   string `json:"pick_code"`
	Sha1       string `json:"sha1"`
	UpdateTime int64  `json:"update_time"`
}

// BehaviorDetailResp 表示 /behavior/detail 的解析结果。
type BehaviorDetailResp struct {
	State bool            `json:"state"`
	ErrNo int             `json:"errno"`
	Error string          `json:"error"`
	List  []BehaviorEvent `json:"list"`
}

// UnmarshalJSON 兼容 115 返回字段类型在字符串/数字间的差异，以及 data 外层包裹。
func (r *BehaviorDetailResp) UnmarshalJSON(raw []byte) error {
	var envelope struct {
		State bool   `json:"state"`
		ErrNo int    `json:"errno"`
		Error string `json:"error"`
		Data  struct {
			List []json.RawMessage `json:"list"`
		} `json:"data"`
		List []json.RawMessage `json:"list"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	r.State = envelope.State
	r.ErrNo = envelope.ErrNo
	r.Error = envelope.Error

	rawList := envelope.Data.List
	if len(rawList) == 0 {
		rawList = envelope.List
	}
	r.List = make([]BehaviorEvent, 0, len(rawList))
	for _, item := range rawList {
		var fields map[string]any
		if err := json.Unmarshal(item, &fields); err != nil {
			continue
		}
		ev := BehaviorEvent{
			ID:         anyToInt64(fields["id"]),
			Type:       int(anyToInt64(fields["type"])),
			FileID:     anyToString(fields["file_id"]),
			ParentID:   anyToString(fields["parent_id"]),
			FileName:   anyToString(fields["file_name"]),
			PickCode:   anyToString(fields["pick_code"]),
			Sha1:       anyToString(fields["sha1"]),
			UpdateTime: anyToInt64(fields["update_time"]),
		}
		r.List = append(r.List, ev)
	}
	return nil
}

func anyToString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	default:
		return ""
	}
}

func anyToInt64(v any) int64 {
	switch val := v.(type) {
	case float64:
		return int64(val)
	case int64:
		return val
	case int:
		return int64(val)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
		return n
	default:
		return 0
	}
}

// GetBehaviorDetail 拉取 115 操作动态列表（新事件在前）。
func (c *Pan115Client) GetBehaviorDetail(offset, limit int) (*BehaviorDetailResp, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	result := BehaviorDetailResp{}
	req := c.NewRequest().
		SetQueryParams(map[string]string{
			"type":   "",
			"offset": strconv.Itoa(offset),
			"limit":  strconv.Itoa(limit),
		}).
		ForceContentType("application/json;charset=UTF-8").
		SetResult(&result)
	resp, err := req.Get(ApiBehaviorDetail)
	if err != nil {
		return nil, err
	}
	if resp != nil && resp.StatusCode() >= 400 {
		return nil, fmt.Errorf("115 behavior 接口返回 HTTP %d", resp.StatusCode())
	}
	if !result.State && result.ErrNo != 0 {
		return nil, fmt.Errorf("115 behavior 接口失败 (errno=%d): %s", result.ErrNo, result.Error)
	}
	return &result, nil
}
