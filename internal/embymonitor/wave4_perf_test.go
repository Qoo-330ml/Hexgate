package embymonitor

import (
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/emby"
)

func TestUpdatePlaybackStateLockFreeAndConverges(t *testing.T) {
	var enrichCalls atomic.Int32
	var m *Monitor

	m = New(gcfgZero(), nil, nil, zap.NewNop().Sugar(), nil, func(state SessionState) PlaybackInfo {
		enrichCalls.Add(1)
		// 在 PlaybackInfoFunc 回调中调用 m.Status()（需要获取 m.mu）：
		// 如果 updatePlaybackState 持锁调用回调，这里会立刻死锁。
		_ = m.Status()
		if state.ItemID == "item-direct" {
			// 模拟直连播放：无网盘驱动信息，应重试最多 3 次后收敛，不再反复查库。
			return PlaybackInfo{Source: "direct", Driver: ""}
		}
		return PlaybackInfo{Source: "strm", Driver: "115-main"}
	})

	// 1. 种子化活跃会话（初始尚未补全 Driver）
	m.mu.Lock()
	m.activeSessions["sess-1"] = SessionState{
		SessionID: "sess-1",
		UserID:    "u1",
		ItemID:    "item-1",
		Media:     "Episode 1",
		StartedAt: time.Now(),
	}
	m.mu.Unlock()

	session := emby.Session{
		ID:       "sess-1",
		UserID:   "u1",
		UserName: "Alice",
		NowPlayingItem: &emby.SessionItem{
			ID:           "item-1",
			Name:         "Episode 1",
			RunTimeTicks: 1000,
		},
		PlayState: emby.PlayState{PositionTicks: 200},
	}

	// 连续 5 次轮询同一个 Item：仅第 1 次调用 enrich，后续全部跳过 DB 补全。
	for i := 0; i < 5; i++ {
		m.updatePlaybackState("sess-1", session)
	}
	if got := enrichCalls.Load(); got != 1 {
		t.Fatalf("enrichCalls for resolved item = %d, want 1", got)
	}
	states := m.Status()
	if len(states) != 1 || states[0].Driver != "115-main" || states[0].Source != "strm" {
		t.Fatalf("unexpected enriched state: %+v", states)
	}

	// 同一会话切集（ItemID 变化）时应重新触发一次补全，并在成功后再次收敛。
	session.NowPlayingItem.ID = "item-2"
	session.NowPlayingItem.Name = "Episode 2"
	for i := 0; i < 4; i++ {
		m.updatePlaybackState("sess-1", session)
	}
	if got := enrichCalls.Load(); got != 2 {
		t.Fatalf("enrichCalls after item switch = %d, want 2", got)
	}

	// 2. 直连会话（无 Driver）：最多尝试 3 次后收敛，避免每 10 秒永久查库。
	m.mu.Lock()
	m.activeSessions["sess-direct"] = SessionState{
		SessionID: "sess-direct",
		UserID:    "u2",
		ItemID:    "item-direct",
		Media:     "Local Movie",
		StartedAt: time.Now(),
	}
	m.mu.Unlock()

	directSession := emby.Session{
		ID:       "sess-direct",
		UserID:   "u2",
		UserName: "Bob",
		NowPlayingItem: &emby.SessionItem{
			ID:           "item-direct",
			Name:         "Local Movie",
			RunTimeTicks: 1000,
		},
		PlayState: emby.PlayState{PositionTicks: 100},
	}

	beforeDirect := enrichCalls.Load()
	for i := 0; i < 8; i++ {
		m.updatePlaybackState("sess-direct", directSession)
	}
	directCalls := enrichCalls.Load() - beforeDirect
	if directCalls != 3 {
		t.Fatalf("direct-play enrichCalls = %d, want capped at 3", directCalls)
	}
}
