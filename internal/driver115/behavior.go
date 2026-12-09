package driver115

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
)

// ChangeKind 统一表示 115 操作动态的事件类别。
type ChangeKind string

const (
	ChangeAdded      ChangeKind = "added"
	ChangeMoved      ChangeKind = "moved"
	ChangeRemoved    ChangeKind = "removed"
	ChangeDirCreated ChangeKind = "dir_created"
	ChangeRenamed    ChangeKind = "renamed"
)

// Change 表示一条经归一化的 115 操作动态记录。
type Change struct {
	EventID  int64      `json:"event_id"`
	Kind     ChangeKind `json:"kind"`
	RemoteID string     `json:"remote_id"`
	ParentID string     `json:"parent_id,omitempty"`
	Name     string     `json:"name"`
	PickCode string     `json:"pick_code,omitempty"`
	Sha1     string     `json:"sha1,omitempty"`
	IsDir    bool       `json:"is_dir"`
}

// ChangePage 表示一次增量操作动态拉取结果。
type ChangePage struct {
	Cursor    string   `json:"cursor"`
	Changes   []Change `json:"changes"`
	Truncated bool     `json:"truncated"`
}

var behaviorEventKinds = map[int]ChangeKind{
	1:  ChangeAdded,      // 上传图片
	2:  ChangeAdded,      // 上传文件
	14: ChangeAdded,      // 接收文件（转存）
	23: ChangeAdded,      // 复制文件
	5:  ChangeMoved,      // 移动图片
	6:  ChangeMoved,      // 移动文件
	22: ChangeRemoved,    // 删除
	17: ChangeDirCreated, // 新建目录
	18: ChangeDirCreated, // 复制目录
	20: ChangeRenamed,    // 目录改名
	24: ChangeRenamed,    // 文件改名
}

const (
	behaviorPageSize = 500
	behaviorMaxPages = 10
)

// Changes 基于 115 /behavior/detail 接口增量拉取操作动态；
// cursor 为空时只取最新一条事件 ID 作为起始游标。
// 同时把动态里附带的 file_id/pick_code 顺带写入内存和数据库缓存（若可用），减少后续取直链反查。
func (d *Driver115) Changes(ctx context.Context, cursor string) (*ChangePage, error) {
	client, err := d.getSDKClient(ctx)
	if err != nil {
		return nil, err
	}

	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		resp, err := client.GetBehaviorDetail(0, 1)
		if err != nil {
			return nil, fmt.Errorf("初始化 115 操作动态游标失败: %w", err)
		}
		nextCursor := "0"
		if len(resp.List) > 0 && resp.List[0].ID > 0 {
			nextCursor = strconv.FormatInt(resp.List[0].ID, 10)
		}
		return &ChangePage{Cursor: nextCursor}, nil
	}

	lastID, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		lastID = 0
	}
	newestID := lastID
	var collected []sdkdriver.BehaviorEvent
	reached := false

	for page := 0; page < behaviorMaxPages; page++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if page > 0 {
			client, err = d.getSDKClient(ctx)
			if err != nil {
				return nil, err
			}
		}
		resp, err := client.GetBehaviorDetail(page*behaviorPageSize, behaviorPageSize)
		if err != nil {
			return nil, fmt.Errorf("拉取 115 操作动态失败: %w", err)
		}
		for _, ev := range resp.List {
			if ev.ID <= lastID {
				reached = true
				break
			}
			if ev.ID > newestID {
				newestID = ev.ID
			}
			collected = append(collected, ev)
		}
		if reached || len(resp.List) < behaviorPageSize {
			break
		}
	}

	changes := make([]Change, 0, len(collected))
	var cachedPickCodes []database.PathPickCode
	// 倒序还原时间先后顺序
	for i := len(collected) - 1; i >= 0; i-- {
		ev := collected[i]
		kind, ok := behaviorEventKinds[ev.Type]
		if !ok || strings.TrimSpace(ev.FileID) == "" {
			continue
		}
		isDir := ev.Type == 17 || ev.Type == 18 || ev.Type == 20 || strings.TrimSpace(ev.Sha1) == ""
		ch := Change{
			EventID:  ev.ID,
			Kind:     kind,
			RemoteID: ev.FileID,
			ParentID: ev.ParentID,
			Name:     html.UnescapeString(ev.FileName),
			PickCode: ev.PickCode,
			Sha1:     ev.Sha1,
			IsDir:    isDir,
		}
		changes = append(changes, ch)
		if !isDir && ev.PickCode != "" && ev.FileID != "" {
			cachedPickCodes = append(cachedPickCodes, database.PathPickCode{
				Path:     "id://" + ev.FileID,
				PickCode: ev.PickCode,
			})
		}
	}

	if len(cachedPickCodes) > 0 {
		if store := database.GetStore(); store != nil {
			_ = store.BatchLoadPathPickCodes(cachedPickCodes)
		}
	}

	return &ChangePage{
		Cursor:    strconv.FormatInt(newestID, 10),
		Changes:   changes,
		Truncated: !reached && len(collected) >= behaviorPageSize*behaviorMaxPages,
	}, nil
}
