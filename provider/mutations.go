package provider

import (
	"context"
	"crypto/sha256"
	"sync"
)

// mutationGates serializes each connection's read/decide/write sequence. A
// request limiter alone permits concurrent callers to read the same absent play.
// Only digests are retained, and unused gates are removed on release.
type mutationGates struct {
	mu    sync.Mutex
	slots map[[sha256.Size]byte]*mutationSlot
}
type mutationSlot struct {
	ready chan struct{}
	users int
}

func (g *mutationGates) acquire(ctx context.Context, token string) (func(), error) {
	key := sha256.Sum256([]byte(token))
	g.mu.Lock()
	if g.slots == nil {
		g.slots = make(map[[sha256.Size]byte]*mutationSlot)
	}
	slot := g.slots[key]
	if slot == nil {
		slot = &mutationSlot{ready: make(chan struct{}, 1)}
		slot.ready <- struct{}{}
		g.slots[key] = slot
	}
	slot.users++
	g.mu.Unlock()
	forget := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		slot.users--
		if slot.users == 0 {
			delete(g.slots, key)
		}
	}
	select {
	case <-slot.ready:
		return sync.OnceFunc(func() { slot.ready <- struct{}{}; forget() }), nil
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
}
