package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	defaultEventBusDebounce  = 120 * time.Millisecond
	defaultEventBusHeartbeat = 25 * time.Second
	eventSubscriberBufSize   = 32
)

// ServerChangeEvent 表示推送给前端 SSE 的领域变更通知。
type ServerChangeEvent struct {
	Topic  string         `json:"topic"`
	Topics []string       `json:"topics"`
	Detail map[string]any `json:"detail,omitempty"`
	TS     int64          `json:"ts"`
}

type eventSubscriber struct {
	id     uint64
	topics map[string]struct{}
	ch     chan ServerChangeEvent
}

// EventBus 提供带防抖合并与非阻塞广播的 SSE 实时变更事件总线。
type EventBus struct {
	mu            sync.Mutex
	nextID        atomic.Uint64
	subscribers   map[uint64]*eventSubscriber
	debounce      time.Duration
	pendingTopics map[string]struct{}
	pendingFirst  string
	pendingDetail map[string]any
	flushTimer    *time.Timer
}

func NewEventBus(debounce time.Duration) *EventBus {
	if debounce < 0 {
		debounce = 0
	}
	return &EventBus{
		subscribers:   make(map[uint64]*eventSubscriber),
		debounce:      debounce,
		pendingTopics: make(map[string]struct{}),
	}
}

var defaultEventBus = NewEventBus(defaultEventBusDebounce)

// PublishServerEvent 向全局 SSE 事件总线发布领域变更通知。
func PublishServerEvent(topic string, detail map[string]any) {
	if defaultEventBus == nil {
		return
	}
	defaultEventBus.Publish(topic, detail)
}

func normalizeEventTopic(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func (b *EventBus) Subscribe(topics []string) (uint64, <-chan ServerChangeEvent, func()) {
	var filter map[string]struct{}
	if len(topics) > 0 {
		filter = make(map[string]struct{}, len(topics))
		for _, t := range topics {
			norm := normalizeEventTopic(t)
			if norm != "" {
				filter[norm] = struct{}{}
			}
		}
		if len(filter) == 0 {
			filter = nil
		}
	}

	sub := &eventSubscriber{
		id:     b.nextID.Add(1),
		topics: filter,
		ch:     make(chan ServerChangeEvent, eventSubscriberBufSize),
	}

	b.mu.Lock()
	b.subscribers[sub.id] = sub
	b.mu.Unlock()

	unsub := func() {
		b.mu.Lock()
		delete(b.subscribers, sub.id)
		b.mu.Unlock()
	}
	return sub.id, sub.ch, unsub
}

func (b *EventBus) Publish(topic string, detail map[string]any) {
	norm := normalizeEventTopic(topic)
	if norm == "" {
		return
	}

	b.mu.Lock()
	if len(b.subscribers) == 0 {
		b.mu.Unlock()
		return
	}
	if b.debounce == 0 {
		ev := ServerChangeEvent{
			Topic:  norm,
			Topics: []string{norm},
			Detail: cloneEventDetail(detail),
			TS:     time.Now().UnixMilli(),
		}
		subs := b.snapshotSubscribersLocked()
		b.mu.Unlock()
		dispatchEventToSubscribers(subs, ev)
		return
	}

	if b.pendingFirst == "" {
		b.pendingFirst = norm
	}
	b.pendingTopics[norm] = struct{}{}
	if len(detail) > 0 {
		if b.pendingDetail == nil {
			b.pendingDetail = make(map[string]any, len(detail))
		}
		for k, v := range detail {
			b.pendingDetail[k] = v
		}
	}
	if b.flushTimer == nil {
		b.flushTimer = time.AfterFunc(b.debounce, b.flushPending)
	}
	b.mu.Unlock()
}

func (b *EventBus) flushPending() {
	b.mu.Lock()
	b.flushTimer = nil
	if len(b.pendingTopics) == 0 {
		b.mu.Unlock()
		return
	}
	topics := make([]string, 0, len(b.pendingTopics))
	for t := range b.pendingTopics {
		topics = append(topics, t)
	}
	sort.Strings(topics)
	primary := b.pendingFirst
	if primary == "" && len(topics) > 0 {
		primary = topics[0]
	}
	ev := ServerChangeEvent{
		Topic:  primary,
		Topics: topics,
		Detail: b.pendingDetail,
		TS:     time.Now().UnixMilli(),
	}
	b.pendingTopics = make(map[string]struct{})
	b.pendingFirst = ""
	b.pendingDetail = nil
	subs := b.snapshotSubscribersLocked()
	b.mu.Unlock()

	dispatchEventToSubscribers(subs, ev)
}

func (b *EventBus) snapshotSubscribersLocked() []*eventSubscriber {
	subs := make([]*eventSubscriber, 0, len(b.subscribers))
	for _, s := range b.subscribers {
		subs = append(subs, s)
	}
	return subs
}

func cloneEventDetail(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func matchesSubscriberTopics(sub *eventSubscriber, topics []string) []string {
	if len(sub.topics) == 0 {
		return topics
	}
	matched := make([]string, 0, len(topics))
	for _, t := range topics {
		if _, ok := sub.topics[t]; ok {
			matched = append(matched, t)
		}
	}
	return matched
}

func dispatchEventToSubscribers(subs []*eventSubscriber, ev ServerChangeEvent) {
	for _, sub := range subs {
		matched := matchesSubscriberTopics(sub, ev.Topics)
		if len(matched) == 0 {
			continue
		}
		out := ev
		if len(matched) != len(ev.Topics) {
			out.Topics = matched
			out.Topic = matched[0]
		}
		select {
		case sub.ch <- out:
		default:
			// 丢弃最旧一条，保证慢客户端不会阻塞广播且始终能收到最新变更通知。
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- out:
			default:
			}
		}
	}
}

func eventTopicsForSystemLogCategory(category string) []string {
	switch normalizeLogCategory(category) {
	case "subscription", "subscriptions", "pt", "source":
		return []string{"logs", "subscriptions", "dashboard"}
	case "organizer", "transfer", "share_transfer", "upload":
		return []string{"logs", "downloads", "dashboard"}
	case "strm":
		return []string{"logs", "strm", "dashboard"}
	case "emby", "playback", "playback_route":
		return []string{"logs", "emby", "playback", "dashboard"}
	case "config":
		return []string{"logs", "config", "dashboard"}
	default:
		return []string{"logs"}
	}
}

func streamServerEvents(c *gin.Context) {
	rawTopics := strings.TrimSpace(c.Query("topics"))
	var topics []string
	if rawTopics != "" {
		for _, part := range strings.Split(rawTopics, ",") {
			if norm := normalizeEventTopic(part); norm != "" {
				topics = append(topics, norm)
			}
		}
	}

	_, ch, unsubscribe := defaultEventBus.Subscribe(topics)
	defer unsubscribe()

	w := c.Writer
	flusher, canFlush := w.(http.Flusher)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	readyPayload, _ := json.Marshal(map[string]any{"ts": time.Now().UnixMilli()})
	_, _ = fmt.Fprintf(w, "event: ready\ndata: %s\n\n", readyPayload)
	if canFlush {
		flusher.Flush()
	}

	ticker := time.NewTicker(defaultEventBusHeartbeat)
	defer ticker.Stop()

	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			payload, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: change\ndata: %s\n\n", payload); err != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
	}
}
