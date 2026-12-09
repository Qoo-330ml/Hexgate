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
	nodeID  string
	conn    *websocket.Conn
	writeMu sync.Mutex
}

func (c *wsClient) sendJSON(msg hexpoolproto.WSMessage) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return websocket.JSON.Send(c.conn, msg)
}

// wsHub manages live reverse WebSocket tunnels from approved Hexgate nodes.
type wsHub struct {
	mu      sync.RWMutex
	clients map[string]*wsClient
	pending map[string]chan hexpoolproto.WSMessage
}

func newWSHub() *wsHub {
	return &wsHub{
		clients: make(map[string]*wsClient),
		pending: make(map[string]chan hexpoolproto.WSMessage),
	}
}

func (h *wsHub) register(nodeID string, conn *websocket.Conn) *wsClient {
	c := &wsClient{nodeID: nodeID, conn: conn}
	h.mu.Lock()
	if prev, ok := h.clients[nodeID]; ok && prev != nil && prev.conn != nil {
		_ = prev.conn.Close()
	}
	h.clients[nodeID] = c
	h.mu.Unlock()
	return c
}

func (h *wsHub) unregister(nodeID string, c *wsClient) {
	h.mu.Lock()
	if cur, ok := h.clients[nodeID]; ok && cur == c {
		delete(h.clients, nodeID)
	}
	h.mu.Unlock()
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

func (h *wsHub) onlineCount() int {
	h.mu.RLock()
	n := len(h.clients)
	h.mu.RUnlock()
	return n
}

func (h *wsHub) resolveChallenge(msg hexpoolproto.WSMessage) {
	if msg.RequestID == "" {
		return
	}
	h.mu.Lock()
	ch, ok := h.pending[msg.RequestID]
	if ok {
		delete(h.pending, msg.RequestID)
	}
	h.mu.Unlock()
	if ok {
		select {
		case ch <- msg:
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
	h.pending[msg.RequestID] = respCh
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.pending, msg.RequestID)
		h.mu.Unlock()
	}()

	if err := client.sendJSON(msg); err != nil {
		h.unregister(nodeID, client)
		return hexpoolproto.WSMessage{}, err
	}

	select {
	case resp := <-respCh:
		return resp, nil
	case <-ctx.Done():
		return hexpoolproto.WSMessage{}, ctx.Err()
	}
}
