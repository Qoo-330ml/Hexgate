package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	realtimeScopeConfigured = "configured"
	realtimeScopeAllJoined  = "all_joined"
	realtimeMaxBufferItems  = 200
	realtimeMaxRecentItems  = 20
)

type realtimeEventSummary struct {
	Channel     string `json:"channel"`
	Title       string `json:"title"`
	Provider    string `json:"provider"`
	DownloadURL string `json:"download_url"`
	DetailURL   string `json:"detail_url,omitempty"`
	IsEdit      bool   `json:"is_edit,omitempty"`
	CapturedAt  int64  `json:"captured_at"`
}

type realtimeStatusSnapshot struct {
	Enabled                 bool                   `json:"enabled"`
	Scope                   string                 `json:"scope"`
	State                   string                 `json:"state"` // "disabled" | "connecting" | "connected" | "reconnecting" | "stopped"
	TrackedChannels         int                    `json:"tracked_channels"`
	JoinedTrackedChannels   int                    `json:"joined_tracked_channels,omitempty"`
	UnjoinedTrackedChannels int                    `json:"unjoined_tracked_channels,omitempty"`
	GapRecoveries           int                    `json:"gap_recoveries,omitempty"`
	CapturedMessages        int                    `json:"captured_messages"`
	CapturedItems           int                    `json:"captured_items"`
	BufferedItems           int                    `json:"buffered_items"`
	Reconnects              int                    `json:"reconnects"`
	ConnectedAt             int64                  `json:"connected_at,omitempty"`
	LastEventAt             int64                  `json:"last_event_at,omitempty"`
	LastError               string                 `json:"last_error,omitempty"`
	RecentEvents            []realtimeEventSummary `json:"recent_events,omitempty"`
}

type realtimeMonitor struct {
	enabled bool
	scope   string

	mu              sync.RWMutex
	allowedKeys     map[string]struct{}
	allowedUsers    map[string]struct{}
	allowedIDs      map[int64]struct{}
	trackedChannels map[int64]bool // channelID -> joined
	state           string
	trackedCount    int
	joinedTracked   int
	unjoinedTracked int
	gapRecoveries   int
	capturedMsgs    int
	capturedItems   int
	reconnects      int
	connectedAt     int64
	lastEventAt     int64
	lastError       string

	// Ring-like bounded deduplicated buffer of newest realtime SourceItems for immediate Feed inclusion.
	bufferOrder []string
	bufferByID  map[string]vfsplugin.SourceItem
	recent      []realtimeEventSummary

	history *historyIndexStore

	supMu     sync.Mutex
	supCancel context.CancelFunc
	supDone   chan struct{}
}

func newRealtimeMonitor(enabled bool, scope string, targets []channelTarget, history *historyIndexStore) *realtimeMonitor {
	normScope := normalizeRealtimeScope(scope)
	allowedKeys := make(map[string]struct{}, len(targets))
	allowedUsers := make(map[string]struct{}, len(targets))
	allowedIDs := make(map[int64]struct{}, len(targets))
	for _, t := range targets {
		if t.CanonKey != "" {
			allowedKeys[t.CanonKey] = struct{}{}
		}
		if t.Username != "" {
			allowedUsers[strings.ToLower(t.Username)] = struct{}{}
		}
		if t.ChannelID > 0 {
			allowedIDs[t.ChannelID] = struct{}{}
		}
	}
	state := "disabled"
	if enabled {
		state = "connecting"
	}
	return &realtimeMonitor{
		enabled:      enabled,
		scope:        normScope,
		allowedKeys:  allowedKeys,
		allowedUsers: allowedUsers,
		allowedIDs:   allowedIDs,
		state:        state,
		bufferByID:   make(map[string]vfsplugin.SourceItem),
		history:      history,
	}
}

func normalizeRealtimeScope(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case realtimeScopeAllJoined, "all":
		return realtimeScopeAllJoined
	default:
		return realtimeScopeConfigured
	}
}

func (rm *realtimeMonitor) RegisterResolvedPeer(rp resolvedPeer) {
	if rm == nil {
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rp.channelID > 0 {
		rm.allowedIDs[rp.channelID] = struct{}{}
	}
	if rp.username != "" {
		rm.allowedUsers[strings.ToLower(rp.username)] = struct{}{}
		rm.allowedKeys["public:"+strings.ToLower(rp.username)] = struct{}{}
	}
}

func (rm *realtimeMonitor) setState(state, errMsg string) {
	if rm == nil {
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.state = state
	if state == "connected" {
		rm.connectedAt = time.Now().Unix()
		rm.lastError = ""
	} else if errMsg != "" {
		rm.lastError = errMsg
	}
}

func (rm *realtimeMonitor) incReconnect(errMsg string) {
	if rm == nil {
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.reconnects++
	rm.state = "reconnecting"
	if errMsg != "" {
		rm.lastError = errMsg
	}
}

func (rm *realtimeMonitor) setTrackedCount(n int) {
	if rm == nil {
		return
	}
	rm.mu.Lock()
	rm.trackedCount = n
	rm.mu.Unlock()
}

func (rm *realtimeMonitor) setTrackedChannels(channels map[int64]bool) {
	if rm == nil {
		return
	}
	rm.mu.Lock()
	rm.trackedChannels = make(map[int64]bool, len(channels))
	joined := 0
	unjoined := 0
	for id, isJoined := range channels {
		rm.trackedChannels[id] = isJoined
		if isJoined {
			joined++
		} else {
			unjoined++
		}
	}
	rm.trackedCount = len(rm.trackedChannels)
	rm.joinedTracked = joined
	rm.unjoinedTracked = unjoined
	rm.mu.Unlock()
}

func (rm *realtimeMonitor) markChannelInaccessible(channelID int64) {
	if rm == nil || channelID <= 0 {
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.trackedChannels == nil {
		return
	}
	isJoined, exists := rm.trackedChannels[channelID]
	if !exists {
		return
	}
	delete(rm.trackedChannels, channelID)
	rm.trackedCount = len(rm.trackedChannels)
	if isJoined && rm.joinedTracked > 0 {
		rm.joinedTracked--
	} else if !isJoined && rm.unjoinedTracked > 0 {
		rm.unjoinedTracked--
	}
}

func (rm *realtimeMonitor) BufferItems(items []vfsplugin.SourceItem) {
	if rm == nil || len(items) == 0 {
		return
	}
	rm.mu.Lock()
	for _, it := range items {
		if strings.TrimSpace(it.ExternalID) == "" {
			continue
		}
		if _, exists := rm.bufferByID[it.ExternalID]; !exists {
			rm.bufferOrder = append(rm.bufferOrder, it.ExternalID)
		}
		rm.bufferByID[it.ExternalID] = it
	}
	for len(rm.bufferOrder) > realtimeMaxBufferItems {
		evict := rm.bufferOrder[0]
		rm.bufferOrder = rm.bufferOrder[1:]
		delete(rm.bufferByID, evict)
	}
	rm.mu.Unlock()
}

func (rm *realtimeMonitor) matchesScope(channelKey, username string, channelID int64) bool {
	if rm == nil || !rm.enabled {
		return false
	}
	if rm.scope == realtimeScopeAllJoined {
		return true
	}
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	if channelKey != "" {
		if _, ok := rm.allowedKeys[channelKey]; ok {
			return true
		}
	}
	if username != "" {
		if _, ok := rm.allowedUsers[strings.ToLower(username)]; ok {
			return true
		}
	}
	if channelID > 0 {
		if _, ok := rm.allowedIDs[channelID]; ok {
			return true
		}
	}
	return false
}

// HandleChannelGap processes messages returned inside Telegram's updates.channelDifferenceTooLong
// gap responses (which gotd deliberately does not pass to UpdateHandler). Only newly discovered
// items are counted and pushed into recent events so startup/reconnect gaps do not re-announce old posts.
func (rm *realtimeMonitor) HandleChannelGap(ctx context.Context, gap updates.ChannelGap, peerLookup func(channelID int64) (resolvedPeer, bool)) int {
	if rm == nil || !rm.enabled {
		return 0
	}
	rm.mu.Lock()
	rm.gapRecoveries++
	rm.mu.Unlock()
	if len(gap.Messages) == 0 {
		return 0
	}
	ents := tg.EntitiesFrom(gap.Users, gap.Chats)
	// Telegram returns TooLong messages newest-first; process oldest-to-newest so recent_events stays newest-first.
	total := 0
	for idx := len(gap.Messages) - 1; idx >= 0; idx-- {
		msg, ok := gap.Messages[idx].(*tg.Message)
		if !ok || msg == nil {
			continue
		}
		total += rm.handleTGMessage(ctx, ents, msg, false, true, peerLookup)
	}
	return total
}

// HandleTGMessage parses an incoming MTProto channel/group message (new or edited),
// persists discovered cloud-share items into the local SQLite history index, and
// buffers them for immediate Feed visibility.
func (rm *realtimeMonitor) HandleTGMessage(ctx context.Context, entities tg.Entities, msg *tg.Message, isEdit bool, peerLookup func(channelID int64) (resolvedPeer, bool)) int {
	return rm.handleTGMessage(ctx, entities, msg, isEdit, false, peerLookup)
}

func (rm *realtimeMonitor) handleTGMessage(ctx context.Context, entities tg.Entities, msg *tg.Message, isEdit, onlyNew bool, peerLookup func(channelID int64) (resolvedPeer, bool)) int {
	if rm == nil || !rm.enabled || msg == nil || msg.PeerID == nil {
		return 0
	}

	var channelID int64
	var username, title, channelKey string

	switch p := msg.PeerID.(type) {
	case *tg.PeerChannel:
		channelID = p.ChannelID
		if ch, ok := entities.Channels[p.ChannelID]; ok && ch != nil {
			username = ch.Username
			title = ch.Title
		}
		if (username == "" || title == "") && peerLookup != nil {
			if rp, ok := peerLookup(p.ChannelID); ok {
				if username == "" {
					username = rp.username
				}
				if title == "" {
					title = rp.title
				}
			}
		}
		if username != "" {
			channelKey = "public:" + strings.ToLower(username)
		} else {
			channelKey = fmt.Sprintf("id:%d", channelID)
		}
	case *tg.PeerChat:
		channelID = p.ChatID
		if cg, ok := entities.Chats[p.ChatID]; ok && cg != nil {
			title = cg.Title
		}
		if title == "" && peerLookup != nil {
			if rp, ok := peerLookup(p.ChatID); ok {
				title = rp.title
			}
		}
		channelKey = fmt.Sprintf("id:%d", channelID)
	default:
		// Ignore 1-on-1 private user messages.
		return 0
	}

	if !rm.matchesScope(channelKey, username, channelID) {
		return 0
	}

	label := username
	if label == "" {
		label = title
	}
	if label == "" {
		label = channelKey
	}

	items := parseMTProtoMessages(label, username, channelID, []*tg.Message{msg})
	if len(items) == 0 {
		return 0
	}

	inserted := len(items)
	if rm.history != nil {
		n, err := rm.history.UpsertItemsAndUpdateCursor(ctx, channelKey, label, items, channelCursorUpdate{
			ChannelKey:   channelKey,
			ChannelLabel: label,
			NewestMsgID:  msg.ID,
			ScannedDelta: 1,
		})
		if err == nil {
			inserted = n
		}
	}
	if onlyNew && inserted == 0 {
		return 0
	}

	now := time.Now().Unix()
	rm.mu.Lock()
	var addedItems []vfsplugin.SourceItem
	for _, it := range items {
		_, exists := rm.bufferByID[it.ExternalID]
		if onlyNew && rm.history == nil && exists {
			continue
		}
		if !exists {
			rm.bufferOrder = append(rm.bufferOrder, it.ExternalID)
		}
		rm.bufferByID[it.ExternalID] = it
		addedItems = append(addedItems, it)
	}
	if len(addedItems) == 0 {
		rm.mu.Unlock()
		return 0
	}
	rm.capturedMsgs++
	if onlyNew && rm.history != nil && inserted < len(addedItems) {
		rm.capturedItems += inserted
	} else {
		rm.capturedItems += len(addedItems)
	}
	rm.lastEventAt = now
	for _, it := range addedItems {
		ev := realtimeEventSummary{
			Channel:     label,
			Title:       it.Title,
			Provider:    it.Provider,
			DownloadURL: it.DownloadURL,
			DetailURL:   it.DetailURL,
			IsEdit:      isEdit,
			CapturedAt:  now,
		}
		if len(rm.recent) < realtimeMaxRecentItems {
			rm.recent = append(rm.recent, realtimeEventSummary{})
		}
		copy(rm.recent[1:], rm.recent[:len(rm.recent)-1])
		rm.recent[0] = ev
	}
	for len(rm.bufferOrder) > realtimeMaxBufferItems {
		evict := rm.bufferOrder[0]
		rm.bufferOrder = rm.bufferOrder[1:]
		delete(rm.bufferByID, evict)
	}
	rm.mu.Unlock()
	if onlyNew && rm.history != nil {
		return inserted
	}
	return len(addedItems)
}

func (rm *realtimeMonitor) BufferedItems(allowProviders []string, sinceUnix int64, limit int) []vfsplugin.SourceItem {
	if rm == nil {
		return nil
	}
	allowed := make(map[string]struct{}, len(allowProviders))
	for _, p := range allowProviders {
		if np := normalizeProvider(p); np != "" {
			allowed[np] = struct{}{}
		}
	}

	rm.mu.RLock()
	out := make([]vfsplugin.SourceItem, 0, len(rm.bufferByID))
	for _, it := range rm.bufferByID {
		if sinceUnix > 0 && it.PublishedAt > 0 && it.PublishedAt < sinceUnix {
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[normalizeProvider(it.Provider)]; !ok {
				continue
			}
		}
		out = append(out, it)
	}
	rm.mu.RUnlock()

	sort.SliceStable(out, func(a, b int) bool {
		return out[a].PublishedAt > out[b].PublishedAt
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (rm *realtimeMonitor) Snapshot() realtimeStatusSnapshot {
	if rm == nil {
		return realtimeStatusSnapshot{
			Enabled: false,
			Scope:   realtimeScopeConfigured,
			State:   "disabled",
		}
	}
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	recentCopy := make([]realtimeEventSummary, len(rm.recent))
	copy(recentCopy, rm.recent)
	return realtimeStatusSnapshot{
		Enabled:                 rm.enabled,
		Scope:                   rm.scope,
		State:                   rm.state,
		TrackedChannels:         rm.trackedCount,
		JoinedTrackedChannels:   rm.joinedTracked,
		UnjoinedTrackedChannels: rm.unjoinedTracked,
		GapRecoveries:           rm.gapRecoveries,
		CapturedMessages:        rm.capturedMsgs,
		CapturedItems:           rm.capturedItems,
		BufferedItems:           len(rm.bufferByID),
		Reconnects:              rm.reconnects,
		ConnectedAt:             rm.connectedAt,
		LastEventAt:             rm.lastEventAt,
		LastError:               rm.lastError,
		RecentEvents:            recentCopy,
	}
}

func (rm *realtimeMonitor) StartSupervisor(mgr *mtprotoManager) {
	if rm == nil || !rm.enabled || mgr == nil {
		return
	}
	rm.supMu.Lock()
	if rm.supCancel != nil {
		rm.supMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	rm.supCancel = cancel
	rm.supDone = doneCh
	rm.supMu.Unlock()

	go func() {
		defer close(doneCh)
		backoff := 3 * time.Second
		for {
			if ctx.Err() != nil {
				rm.setState("stopped", "")
				return
			}
			rm.setState("connecting", "")
			_, err := mgr.EnsureAPI(ctx)
			if err != nil {
				if ctx.Err() != nil {
					rm.setState("stopped", "")
					return
				}
				rm.incReconnect(err.Error())
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					rm.setState("stopped", "")
					return
				case <-timer.C:
				}
				if backoff < 60*time.Second {
					backoff *= 2
					if backoff > 60*time.Second {
						backoff = 60 * time.Second
					}
				}
				continue
			}

			backoff = 3 * time.Second
			rm.setState("connected", "")

			// Wait until either the supervisor is stopped or the underlying MTProto run loop exits.
			done := mgr.currentDoneCh()
			if done == nil {
				continue
			}
			select {
			case <-ctx.Done():
				rm.setState("stopped", "")
				return
			case <-done:
				if ctx.Err() != nil {
					rm.setState("stopped", "")
					return
				}
				rm.incReconnect("MTProto 连接断开，准备自动重连")
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					rm.setState("stopped", "")
					return
				case <-timer.C:
				}
			}
		}
	}()
}

func (rm *realtimeMonitor) StopSupervisor(timeout time.Duration) {
	if rm == nil {
		return
	}
	rm.supMu.Lock()
	cancel := rm.supCancel
	done := rm.supDone
	rm.supCancel = nil
	rm.supDone = nil
	rm.supMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(timeout):
		}
	}
	rm.setState("stopped", "")
}
