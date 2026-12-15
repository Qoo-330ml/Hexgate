package main

import (
	"sync"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// BindingGeneration returns the monotonically increasing binding generation stored in stateStore.
func (s *stateStore) BindingGeneration() int64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	gen := s.bindingGeneration
	s.mu.RUnlock()
	return gen
}

// SyncBindingGeneration advances the local 115 binding generation if gen is newer.
// When bumped, all cached path->pickcode and guest transfer mappings from previous bindings are purged
// so stale CIDs/pickcodes cannot bleed across 115 accounts.
func (s *stateStore) SyncBindingGeneration(gen int64) (bumped bool, clearedPickCodes int, clearedGuests int) {
	if s == nil || gen <= 0 {
		return false, 0, 0
	}
	s.mu.Lock()
	if s.bindingGeneration == 0 {
		s.bindingGeneration = gen
		s.dirtyBinding = true
		s.mu.Unlock()
		s.Flush()
		return false, 0, 0
	}
	if gen <= s.bindingGeneration {
		s.mu.Unlock()
		return false, 0, 0
	}
	s.bindingGeneration = gen
	clearedPickCodes = len(s.pathPickCodes)
	clearedGuests = len(s.guestFiles)
	s.pathPickCodes = make(map[string]string)
	s.guestFiles = make(map[string]guestFileRecord)
	s.dirtyBinding = true
	s.dirtyPickCode = true
	s.dirtyGuest = true
	s.mu.Unlock()
	s.Flush()
	return true, clearedPickCodes, clearedGuests
}

// applyBindingGeneration synchronizes the plugin's runtime caches against a new binding generation.
func (p *Plugin115) applyBindingGeneration(gen int64) map[string]any {
	if p == nil || p.state == nil {
		return map[string]any{"generation": gen, "bumped": false}
	}
	if gen <= 0 {
		return map[string]any{
			"generation": p.state.BindingGeneration(),
			"bumped":     false,
		}
	}
	bumped, clearedPickCodes, clearedGuests := p.state.SyncBindingGeneration(gen)
	clearedRuntime := 0
	if bumped {
		for _, m := range []*sync.Map{
			&p.downloadCache,
			&p.lastIssuedURL,
			&p.pathFailureCache,
			&p.backgroundRefreshAt,
			&p.coPlayDirCache,
			&p.guestDirCache,
			&p.instantRedirectCache,
			&p.instantSourceCache,
			&p.instantSourceDLCache,
		} {
			m.Range(func(k, _ any) bool {
				m.Delete(k)
				clearedRuntime++
				return true
			})
		}
	}
	return map[string]any{
		"generation":         p.state.BindingGeneration(),
		"bumped":             bumped,
		"cleared_pick_codes": clearedPickCodes,
		"cleared_guests":     clearedGuests,
		"cleared_runtime":    clearedRuntime,
	}
}

func (p *Plugin115) handleSyncBindingGenerationAction(params map[string]any) (*vfsplugin.ActionResponse, error) {
	gen := int64(paramInt(params, "generation"))
	data := p.applyBindingGeneration(gen)
	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: "binding generation synced",
		Data:    data,
	}, nil
}
