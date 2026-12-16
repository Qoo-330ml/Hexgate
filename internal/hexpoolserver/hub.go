package hexpoolserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/net/websocket"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

type wsClient struct {
	nodeID     string
	conn       *websocket.Conn
	writeMu    sync.Mutex
	lastSeenAt time.Time
	pongCh     chan struct{}
}

func (c *wsClient) sendJSON(msg hexpoolproto.WSMessage) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return websocket.JSON.Send(c.conn, msg)
}

type wsPendingChallenge struct {
	nodeID string
	ch     chan hexpoolproto.WSMessage
}

// wsHub manages live reverse WebSocket tunnels from approved Hexgate nodes.
type wsHub struct {
	mu      sync.RWMutex
	clients map[string]*wsClient
	pending map[string]wsPendingChallenge
}

func newWSHub() *wsHub {
	return &wsHub{
		clients: make(map[string]*wsClient),
		pending: make(map[string]wsPendingChallenge),
	}
}

func (h *wsHub) register(nodeID string, conn *websocket.Conn) *wsClient {
	now := time.Now().UTC()
	c := &wsClient{
		nodeID:     nodeID,
		conn:       conn,
		lastSeenAt: now,
		pongCh:     make(chan struct{}, 1),
	}
	h.mu.Lock()
	if prev, ok := h.clients[nodeID]; ok && prev != nil && prev.conn != nil {
		_ = prev.conn.Close()
	}
	h.clients[nodeID] = c
	h.mu.Unlock()
	return c
}

func (h *wsHub) unregister(nodeID string, c *wsClient) time.Time {
	h.mu.Lock()
	var lastSeen time.Time
	if c != nil {
		lastSeen = c.lastSeenAt
	}
	if cur, ok := h.clients[nodeID]; ok && cur == c {
		delete(h.clients, nodeID)
	}
	h.mu.Unlock()
	return lastSeen
}

func (h *wsHub) touch(c *wsClient, at time.Time) {
	if c == nil {
		return
	}
	h.mu.Lock()
	if at.After(c.lastSeenAt) {
		c.lastSeenAt = at
	}
	h.mu.Unlock()
}

func (h *wsHub) notifyPong(c *wsClient, at time.Time) {
	if c == nil {
		return
	}
	h.mu.Lock()
	if at.After(c.lastSeenAt) {
		c.lastSeenAt = at
	}
	h.mu.Unlock()
	select {
	case c.pongCh <- struct{}{}:
	default:
	}
}

func (h *wsHub) disconnect(nodeID string) {
	h.mu.Lock()
	c := h.clients[nodeID]
	delete(h.clients, nodeID)
	h.mu.Unlock()
	if c != nil && c.conn != nil {
		_ = c.conn.Close()
	}
}

func (h *wsHub) isOnline(nodeID string) bool {
	h.mu.RLock()
	_, ok := h.clients[nodeID]
	h.mu.RUnlock()
	return ok
}

func (h *wsHub) onlineNodeIDs() map[string]bool {
	h.mu.RLock()
	out := make(map[string]bool, len(h.clients))
	for id := range h.clients {
		out[id] = true
	}
	h.mu.RUnlock()
	return out
}

func (h *wsHub) onlineSnapshots() map[string]time.Time {
	h.mu.RLock()
	out := make(map[string]time.Time, len(h.clients))
	for id, c := range h.clients {
		if c != nil {
			out[id] = c.lastSeenAt
		}
	}
	h.mu.RUnlock()
	return out
}

func (h *wsHub) snapshotClients() []*wsClient {
	h.mu.RLock()
	out := make([]*wsClient, 0, len(h.clients))
	for _, c := range h.clients {
		if c != nil {
			out = append(out, c)
		}
	}
	h.mu.RUnlock()
	return out
}

var errProbeTimeout = errors.New("probe timeout")

func (h *wsHub) probeClient(ctx context.Context, c *wsClient, timeout time.Duration) (time.Time, error) {
	if c == nil || c.conn == nil {
		return time.Time{}, errors.New("nil ws client")
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	// Drain any stale pong before sending a fresh ping probe.
	select {
	case <-c.pongCh:
	default:
	}

	if err := c.sendJSON(hexpoolproto.WSMessage{
		Type: hexpoolproto.WSTypePing,
		TS:   time.Now().Unix(),
	}); err != nil {
		h.unregister(c.nodeID, c)
		_ = c.conn.Close()
		return time.Time{}, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.pongCh:
		now := time.Now().UTC()
		h.touch(c, now)
		return now, nil
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	case <-timer.C:
		h.unregister(c.nodeID, c)
		_ = c.conn.Close()
		return time.Time{}, errProbeTimeout
	}
}

func (h *wsHub) onlineCount() int {
	h.mu.RLock()
	n := len(h.clients)
	h.mu.RUnlock()
	return n
}

func (h *wsHub) resolveChallenge(senderNodeID string, msg hexpoolproto.WSMessage) {
	if msg.RequestID == "" || senderNodeID == "" {
		return
	}
	h.mu.Lock()
	entry, ok := h.pending[msg.RequestID]
	if ok && entry.nodeID == senderNodeID {
		delete(h.pending, msg.RequestID)
	} else {
		ok = false
	}
	h.mu.Unlock()
	if ok {
		select {
		case entry.ch <- msg:
		default:
		}
	}
}

func (h *wsHub) sendChallenge(ctx context.Context, nodeID string, msg hexpoolproto.WSMessage) (hexpoolproto.WSMessage, error) {
	h.mu.Lock()
	client := h.clients[nodeID]
	if client == nil {
		h.mu.Unlock()
		return hexpoolproto.WSMessage{}, errors.New("node offline")
	}
	respCh := make(chan hexpoolproto.WSMessage, 1)
	h.pending[msg.RequestID] = wsPendingChallenge{nodeID: nodeID, ch: respCh}
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.pending, msg.RequestID)
		h.mu.Unlock()
	}()

	if err := client.sendJSON(msg); err != nil {
		h.unregister(nodeID, client)
		if client.conn != nil {
			_ = client.conn.Close()
		}
		return hexpoolproto.WSMessage{}, err
	}

	select {
	case resp := <-respCh:
		return resp, nil
	case <-ctx.Done():
		return hexpoolproto.WSMessage{}, ctx.Err()
	}
}
