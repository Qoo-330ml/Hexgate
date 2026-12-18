package p115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/httpx"
	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
)

const (
	chatSendURL     = "https://pmsg.115.com/api/1.0/web/1.0/chat/send"
	chatForwardURL  = "https://pmsg.115.com/api/1.0/web/26.0/chat/m_send"
	chatReceiveURL  = "https://pmsg.115.com/api/1.0/web/26.0/chat_history/receive_files"
	chatHistoryPath = "/api/1.0/web/1.0/chat_history/ls"
)

var ErrChatSendLimitReached = errors.New("115 聊天文件发送次数已达今日上限")

type ChatSendResult struct {
	MID     string
	SnapIDs []string
}

type ChatReceiveParts struct {
	FileIDs   any
	FolderIDs any
}

func (d *Driver115) SendChatFiles(ctx context.Context, contactID string, files []models.File) (*ChatSendResult, error) {
	contactID = normalizeChatContactID(contactID)
	if contactID == "" {
		return nil, fmt.Errorf("聊天接收账号 ID 为空")
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("没有可发送的文件")
	}
	entries := make([]map[string]any, 0, len(files))
	for _, file := range files {
		if strings.TrimSpace(file.PickCode) == "" {
			return nil, fmt.Errorf("源文件缺少 PickCode: %s", file.Name)
		}
		entries = append(entries, chatFileEntry(file))
	}
	message := map[string]any{
		"file": entries,
	}
	sessionID := strconv.FormatInt(time.Now().UnixMilli(), 10)
	resp, err := d.chatForm(ctx, http.MethodPost, chatSendURL, neturl.Values{
		"contact_id": {contactID},
		"message":    {mustJSON(message)},
		"from":       {"0"},
		"session_id": {sessionID},
	})
	if err != nil {
		return nil, err
	}
	result := &ChatSendResult{
		MID:     firstDeepString(resp, "mid"),
		SnapIDs: collectDeepStrings(resp, "snap_id", "snapId", "snapid", "snap_ids"),
	}
	if result.MID == "" {
		return nil, fmt.Errorf("聊天发送成功但未返回 MID")
	}
	return result, nil
}

func (d *Driver115) ForwardChatMessages(ctx context.Context, fromContactID string, targetContactIDs, mids []string) error {
	fromContactID = normalizeChatContactID(fromContactID)
	targetContactIDs = normalizeChatContactIDs(targetContactIDs)
	mids = nonEmptyStrings(mids)
	if fromContactID == "" || len(targetContactIDs) == 0 || len(mids) == 0 {
		return fmt.Errorf("聊天转发参数不完整")
	}
	resp, err := d.chatForm(ctx, http.MethodPost, chatForwardURL, neturl.Values{
		"contact_id":   {strings.Join(targetContactIDs, ",")},
		"from":         {"0"},
		"session_id":   {strconv.FormatInt(time.Now().UnixMilli(), 10)},
		"from_contact": {fromContactID},
		"mids":         {strings.Join(mids, ",")},
	})
	if err != nil {
		return err
	}
	if !chatResponseOK(resp) {
		return fmt.Errorf("聊天转发失败: %s", compactJSON(resp))
	}
	return nil
}

func (d *Driver115) RecentChatMessageIDs(ctx context.Context, contactID string, limit int) ([]string, error) {
	contactID = normalizeChatContactID(contactID)
	if contactID == "" {
		return nil, fmt.Errorf("聊天联系人 ID 为空")
	}
	if limit <= 0 {
		limit = 20
	}
	resp, err := d.chatHistory(ctx, contactID, chatHistoryPath, limit)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0)
	for _, item := range chatHistoryItems(resp, contactID) {
		if mid := firstDeepString(item, "mid", "message_id", "msg_id"); mid != "" {
			ids = append(ids, mid)
		}
	}
	return ids, nil
}

func chatHistoryItems(resp map[string]any, contactID string) []any {
	data, _ := resp["data"].(map[string]any)
	contact, _ := data[contactID].(map[string]any)
	items, _ := contact["list"].([]any)
	return items
}

func (d *Driver115) ChatFileSnapIDs(ctx context.Context, contactID, mid string) ([]string, error) {
	contactID = normalizeChatContactID(contactID)
	mid = strings.TrimSpace(mid)
	if contactID == "" || mid == "" {
		return nil, fmt.Errorf("联系人或 MID 为空")
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		resp, err := d.chatHistory(ctx, contactID, chatHistoryPath, 30)
		if err != nil {
			if skipExportDirTreeHTTPFallback(ctx, err) {
				return nil, fmt.Errorf("读取聊天记录中止: %w", err)
			}
			lastErr = err
			continue
		}
		if snaps := snapIDsForMID(resp, contactID, mid); len(snaps) > 0 {
			return snaps, nil
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("读取聊天记录失败: %w", lastErr)
	}
	return nil, fmt.Errorf("聊天记录中未找到 MID=%s 的 snap_ids", mid)
}

func (d *Driver115) ReceiveChatFiles(ctx context.Context, contactID, mid string, snapIDs []string, targetDirID string) error {
	return d.ReceiveChatFilesPart(ctx, contactID, mid, snapIDs, targetDirID, nil)
}

func (d *Driver115) ReceiveChatFilesPart(ctx context.Context, contactID, mid string, snapIDs []string, targetDirID string, parts *ChatReceiveParts) error {
	contactID = normalizeChatContactID(contactID)
	mid = strings.TrimSpace(mid)
	targetDirID = strings.TrimSpace(targetDirID)
	form, err := chatReceiveForm(contactID, mid, snapIDs, targetDirID, parts)
	if err != nil {
		return err
	}
	resp, err := d.chatForm(ctx, http.MethodPost, chatReceiveURL, form)
	if err != nil {
		return err
	}
	if !chatResponseOK(resp) {
		return fmt.Errorf("聊天接收失败: %s", compactJSON(resp))
	}
	return nil
}

func chatReceiveForm(contactID, mid string, snapIDs []string, targetDirID string, parts *ChatReceiveParts) (neturl.Values, error) {
	if contactID == "" || mid == "" || len(snapIDs) == 0 || targetDirID == "" {
		return nil, fmt.Errorf("接收参数不完整")
	}
	form := neturl.Values{
		"contact_id": {contactID},
		"mid":        {mid},
		"snap_ids":   {strings.Join(snapIDs, ",")},
		"target":     {"U_1_" + targetDirID},
	}
	if parts != nil {
		if parts.FileIDs != nil {
			raw, err := json.Marshal(parts.FileIDs)
			if err != nil {
				return nil, fmt.Errorf("part_file_ids 编码失败: %w", err)
			}
			form.Set("part_file_ids", string(raw))
		}
		if parts.FolderIDs != nil {
			raw, err := json.Marshal(parts.FolderIDs)
			if err != nil {
				return nil, fmt.Errorf("part_folder_ids 编码失败: %w", err)
			}
			form.Set("part_folder_ids", string(raw))
		}
	}
	return form, nil
}

func normalizeChatContactID(value string) string {
	return strings.SplitN(strings.TrimSpace(value), "_", 2)[0]
}

func normalizeChatContactIDs(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = normalizeChatContactID(value); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func nonEmptyStrings(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func (d *Driver115) chatHistory(ctx context.Context, contactID, path string, limit int) (map[string]any, error) {
	contacts, _ := json.Marshal(map[string][]int64{contactID: {0, 0}})
	u := "https://pmsg.115.com" + path
	q := neturl.Values{}
	q.Set("contacts", string(contacts))
	q.Set("limit", strconv.Itoa(limit))
	q.Set("order", "0")
	q.Set("include", "1")
	return d.chatForm(ctx, http.MethodGet, u+"?"+q.Encode(), nil)
}

func (d *Driver115) chatForm(ctx context.Context, method, endpoint string, form neturl.Values) (map[string]any, error) {
	if err := d.waitDirectAPILimit(ctx); err != nil {
		return nil, fmt.Errorf("聊天接口限速等待失败: %w", err)
	}
	cookie, _ := d.currentCookieAndAccount()
	var body io.Reader
	if form != nil && method != http.MethodGet {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0 Safari/537.36")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Origin", "https://115.com")
	req.Header.Set("Referer", "https://115.com/chat")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := d.directHTTPClient(false).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, readErr := httpx.ReadAllLimited(resp.Body, httpx.MaxResponseBytes)
	if readErr != nil {
		return nil, fmt.Errorf("聊天接口响应读取失败: %w", readErr)
	}
	if obsErr := d.observeDirectHTTPResponse(resp.StatusCode, raw); obsErr != nil {
		return nil, fmt.Errorf("聊天接口受阻: %w", obsErr)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("聊天接口返回非 JSON: %s", string(raw[:min(len(raw), 160)]))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("聊天接口 HTTP %d: %s", resp.StatusCode, compactJSON(parsed))
	}
	if state, ok := parsed["state"].(bool); ok && !state {
		if chatSendLimitReached(parsed) {
			return nil, fmt.Errorf("%w: %s", ErrChatSendLimitReached, compactJSON(parsed))
		}
		return nil, fmt.Errorf("聊天接口失败: %s", compactJSON(parsed))
	}
	return parsed, nil
}

func chatFileEntry(file models.File) map[string]any {
	isDir := file.IsDir()
	typ := strings.TrimPrefix(strings.ToLower(filepath.Ext(file.Name)), ".")
	if isDir {
		typ = "folder"
	}
	if typ == "" {
		typ = "file"
	}
	size := file.Size
	sha1Value := file.Sha1
	folder := 0
	if isDir {
		size = 0
		sha1Value = ""
		folder = 1
	}
	return map[string]any{
		"pickcode": file.PickCode,
		"pid":      file.CID,
		"t":        typ,
		"n":        file.Name,
		"s":        size,
		"folder":   folder,
		"sha1":     sha1Value,
		"video":    -1,
	}
}

func snapIDsForMID(resp map[string]any, contactID, mid string) []string {
	items := chatHistoryItems(resp, contactID)
	if len(items) == 0 {
		items = pickChatItems(resp)
	}
	for _, item := range items {
		if firstDeepString(item, "mid", "message_id", "msg_id", "id") != mid {
			continue
		}
		return collectDeepStrings(item, "snap_id", "snapId", "snapid", "snap_ids")
	}
	return nil
}

func pickChatItems(obj any) []any {
	switch value := obj.(type) {
	case []any:
		return value
	case map[string]any:
		for _, key := range []string{"messages", "list", "records", "items", "data"} {
			if rows := pickChatItems(value[key]); len(rows) > 0 {
				return rows
			}
		}
		for _, child := range value {
			if rows := pickChatItems(child); len(rows) > 0 {
				return rows
			}
		}
	}
	return nil
}

func firstDeepString(obj any, keys ...string) string {
	values := collectDeepStrings(obj, keys...)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func collectDeepStrings(obj any, keys ...string) []string {
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[key] = struct{}{}
	}
	seen := map[string]struct{}{}
	result := make([]string, 0)
	var walk func(any)
	walk = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for key, child := range v {
				if _, ok := wanted[key]; ok {
					for _, part := range splitChatValue(child) {
						if _, exists := seen[part]; !exists {
							seen[part] = struct{}{}
							result = append(result, part)
						}
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		case string:
			text := strings.TrimSpace(v)
			if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
				var decoded any
				if json.Unmarshal([]byte(text), &decoded) == nil {
					walk(decoded)
				}
			}
		}
	}
	walk(obj)
	return result
}

func splitChatValue(value any) []string {
	switch v := value.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, splitChatValue(item)...)
		}
		return out
	case string:
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if text := strings.TrimSpace(part); text != "" {
				out = append(out, text)
			}
		}
		return out
	case json.Number:
		return []string{v.String()}
	case float64:
		return []string{strconv.FormatInt(int64(v), 10)}
	default:
		text := strings.TrimSpace(fmt.Sprint(v))
		if text == "" || text == "<nil>" {
			return nil
		}
		return []string{text}
	}
}

func chatResponseOK(resp map[string]any) bool {
	if state, ok := resp["state"].(bool); ok && !state {
		return false
	}
	code := strings.TrimSpace(fmt.Sprint(resp["code"]))
	return code == "" || code == "0" || code == "<nil>"
}

func chatSendLimitReached(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if code := strings.TrimSpace(fmt.Sprint(v["code"])); code == "43400012" {
			return true
		}
		if message := strings.TrimSpace(fmt.Sprint(v["message"])); strings.Contains(message, "次数已达上限") || strings.Contains(message, "明天再试") {
			return true
		}
		for _, child := range v {
			if chatSendLimitReached(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if chatSendLimitReached(child) {
				return true
			}
		}
	}
	return false
}

func mustJSON(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func compactJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	if len(raw) > 500 {
		raw = raw[:500]
	}
	return string(raw)
}
