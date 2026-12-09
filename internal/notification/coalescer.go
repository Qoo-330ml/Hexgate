package notification

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	defaultCoalesceQuiet   = 5 * time.Second
	defaultCoalesceMaxWait = 15 * time.Second
	coalesceMaxBatchFiles  = 200
	coalesceMaxBatchTitles = 20
)

// ArrivalItem 表示一条待合并通知的入库/整理媒体条目。
type ArrivalItem struct {
	Key       string // 分组键（如剧名/TMDB ID）
	Title     string
	MediaType string
	Episode   string // 如 S01E05
	Image     string
	Link      string
}

type arrivalBatch struct {
	items    []ArrivalItem
	started  time.Time
	timer    *time.Timer
	maxTimer *time.Timer
}

// ArrivalCoalescer 在短时间窗口内把同一部剧的多集入库通知合并为一条推送，
// 超过阈值时自动退化为批量摘要通知（借鉴 movieclaw-plugins/notifyhub/arrivals.py）。
type ArrivalCoalescer struct {
	mu      sync.Mutex
	quiet   time.Duration
	maxWait time.Duration
	batch   *arrivalBatch
	emit    func(Message)
}

func NewArrivalCoalescer(quiet, maxWait time.Duration, emit func(Message)) *ArrivalCoalescer {
	if quiet <= 0 {
		quiet = defaultCoalesceQuiet
	}
	if maxWait <= 0 {
		maxWait = defaultCoalesceMaxWait
	}
	return &ArrivalCoalescer{
		quiet:   quiet,
		maxWait: maxWait,
		emit:    emit,
	}
}

func (c *ArrivalCoalescer) Add(items ...ArrivalItem) {
	if c == nil || c.emit == nil || len(items) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.batch == nil {
		b := &arrivalBatch{
			items:   append([]ArrivalItem(nil), items...),
			started: time.Now(),
		}
		b.timer = time.AfterFunc(c.quiet, func() { c.flushBatch(b) })
		b.maxTimer = time.AfterFunc(c.maxWait, func() { c.flushBatch(b) })
		c.batch = b
		return
	}
	c.batch.items = append(c.batch.items, items...)
	if len(c.batch.items) > coalesceMaxBatchFiles {
		b := c.batch
		c.batch = nil
		if b.timer != nil {
			b.timer.Stop()
		}
		if b.maxTimer != nil {
			b.maxTimer.Stop()
		}
		go c.deliver(b.items)
		return
	}
	if c.batch.timer != nil {
		c.batch.timer.Reset(c.quiet)
	}
}

func (c *ArrivalCoalescer) FlushNow() {
	c.mu.Lock()
	b := c.batch
	c.batch = nil
	if b != nil {
		if b.timer != nil {
			b.timer.Stop()
		}
		if b.maxTimer != nil {
			b.maxTimer.Stop()
		}
	}
	c.mu.Unlock()
	if b != nil {
		c.deliver(b.items)
	}
}

func (c *ArrivalCoalescer) flushBatch(target *arrivalBatch) {
	c.mu.Lock()
	if c.batch != target {
		c.mu.Unlock()
		return
	}
	c.batch = nil
	if target.timer != nil {
		target.timer.Stop()
	}
	if target.maxTimer != nil {
		target.maxTimer.Stop()
	}
	c.mu.Unlock()
	c.deliver(target.items)
}

func (c *ArrivalCoalescer) deliver(items []ArrivalItem) {
	if len(items) == 0 || c.emit == nil {
		return
	}
	type group struct {
		title     string
		mediaType string
		episodes  []string
		count     int
		image     string
		link      string
	}
	order := make([]string, 0)
	groups := make(map[string]*group)
	for _, it := range items {
		k := strings.TrimSpace(it.Key)
		if k == "" {
			k = strings.TrimSpace(it.Title)
		}
		if k == "" {
			k = "_unknown"
		}
		g, ok := groups[k]
		if !ok {
			g = &group{title: it.Title, mediaType: it.MediaType, image: it.Image, link: it.Link}
			groups[k] = g
			order = append(order, k)
		}
		g.count++
		if it.Episode != "" {
			g.episodes = append(g.episodes, it.Episode)
		}
		if g.image == "" && it.Image != "" {
			g.image = it.Image
		}
		if g.link == "" && it.Link != "" {
			g.link = it.Link
		}
	}

	if len(items) > coalesceMaxBatchFiles || len(order) > coalesceMaxBatchTitles {
		c.emit(Message{
			Title:   fmt.Sprintf("媒体入库汇总（%d 部作品 · %d 个文件）", len(order), len(items)),
			Content: fmt.Sprintf("本轮共完成 %d 个媒体文件入库，涉及 %d 部影视作品（为防刷屏已自动合并为摘要通知）。", len(items), len(order)),
		})
		return
	}

	for _, k := range order {
		g := groups[k]
		title := g.title
		if title == "" {
			title = k
		}
		var content string
		if len(g.episodes) > 1 {
			preview := g.episodes
			suffix := ""
			if len(preview) > 5 {
				suffix = fmt.Sprintf(" 等共 %d 集", len(g.episodes))
				preview = preview[:5]
			}
			content = fmt.Sprintf("新增 %d 集：%s%s", g.count, strings.Join(preview, "、"), suffix)
		} else if len(g.episodes) == 1 {
			content = fmt.Sprintf("新增剧集：%s", g.episodes[0])
		} else if g.count > 1 {
			content = fmt.Sprintf("新增 %d 个文件", g.count)
		} else {
			content = "新媒体已整理入库"
		}
		c.emit(Message{
			Title:   "媒体入库｜" + title,
			Content: content,
			Image:   g.image,
			Link:    g.link,
		})
	}
}
